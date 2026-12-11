package catalogsrc

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/quangdang46/agents_environment_setup/internal/catalog"
)

// testResolver builds a Resolver pointed at a temp AES_HOME with a tiny
// embedded catalog, so the fallback chain is exercised without the real
// tools/ tree.
func testResolver(t *testing.T, base string) *Resolver {
	t.Helper()
	return &Resolver{
		Base:     base,
		Repo:     "o/r",
		AESHome:  t.TempDir(),
		Version:  "0.0.0-test",
		Embedded: embeddedFixture,
		Client:   &http.Client{Timeout: 0}, // no timeout: httptest is instant
	}
}

// embeddedFixture is a one-tool catalog small enough to assert on.
func embeddedFixture() (fs.FS, error) {
	return fstest.MapFS{
		"utility/demo/tool.yaml": {Data: []byte(demoManifest)},
	}, nil
}

var demoManifest = `name: demo
description: test tool
category: utility
verify:
  command: demo
install:
  linux:
    strategy: github-release
    repository: o/demo
    release_tag: v1.0.0
    binary:
      amd64: demo
    asset:
      amd64: demo.tar.gz
    sha256:
      amd64: "` + strings.Repeat("0", 64) + `"
`

// remoteFixture is an httptest server that mimics the release endpoints:
// latest/download/checksums.txt redirects to a tagged path, which serves
// checksums covering a catalog.tar.gz that unpacks to tools/.
func remoteFixture(t *testing.T, tag string, mutateSums bool) (*httptest.Server, *int) {
	t.Helper()
	catalogBytes := buildCatalogTar(t)
	sum := sha256.Sum256(catalogBytes)
	sumHex := hex.EncodeToString(sum[:])
	if mutateSums {
		sumHex = strings.Repeat("f", 64)
	}

	checksums := fmt.Sprintf("%s  aes-0.0.0-test-linux-amd64.tar.gz\n%s  catalog.tar.gz\n", sumHex, sumHex)
	var assetHits int

	mux := http.NewServeMux()
	mux.HandleFunc("/o/r/releases/latest/download/checksums.txt", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, fmt.Sprintf("/o/r/releases/download/%s/checksums.txt", tag), http.StatusFound)
	})
	mux.HandleFunc(fmt.Sprintf("/o/r/releases/download/%s/checksums.txt", tag), func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, checksums)
	})
	mux.HandleFunc(fmt.Sprintf("/o/r/releases/download/%s/catalog.tar.gz", tag), func(w http.ResponseWriter, r *http.Request) {
		assetHits++
		w.Write(catalogBytes)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &assetHits
}

// buildCatalogTar packs a tools/ tree the way the release workflow does.
func buildCatalogTar(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	files := map[string]string{
		"tools/utility/remoteonly/tool.yaml": "name: remoteonly\ndescription: from the release\ncategory: utility\nverify:\n  command: remoteonly\ninstall:\n  linux:\n    strategy: github-release\n    repository: o/remoteonly\n    release_tag: v2.0.0\n    binary:\n      amd64: remoteonly\n    asset:\n      amd64: r.tar.gz\n    sha256:\n      amd64: \"" + strings.Repeat("1", 64) + "\"\n",
	}
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	// deterministic order
	for i := 0; i < len(names); i++ {
		for j := i + 1; j < len(names); j++ {
			if names[j] < names[i] {
				names[i], names[j] = names[j], names[i]
			}
		}
	}
	for _, name := range names {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(files[name])), Typeflag: tar.TypeReg}); err != nil {
			t.Fatalf("tar header: %v", err)
		}
		if _, err := tw.Write([]byte(files[name])); err != nil {
			t.Fatalf("tar write: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func TestEmbeddedModeMaterialisesAndLoads(t *testing.T) {
	r := testResolver(t, "http://127.0.0.1:1") // unreachable: embedded must not need it
	cat, err := r.Resolve(context.Background(), ModeEmbedded, true)
	if err != nil {
		t.Fatalf("Resolve embedded: %v", err)
	}
	defer cat.Release()
	if cat.Source != "embedded@0.0.0-test" {
		t.Errorf("Source = %q", cat.Source)
	}
	c, err := catalog.Load(cat.Root)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if _, ok := c.ByName("demo"); !ok {
		t.Error("embedded catalog did not contain demo")
	}
	// Second run reuses the materialised copy.
	again, err := r.Resolve(context.Background(), ModeEmbedded, true)
	if err != nil {
		t.Fatalf("second Resolve: %v", err)
	}
	if again.Root != cat.Root {
		t.Errorf("second root %q != first %q", again.Root, cat.Root)
	}
}

func TestRemoteFetchVerifiesAndCaches(t *testing.T) {
	srv, hits := remoteFixture(t, "v9.9.9", false)
	r := testResolver(t, srv.URL)

	cat, err := r.Resolve(context.Background(), ModeRemote, true)
	if err != nil {
		t.Fatalf("Resolve remote: %v", err)
	}
	defer cat.Release()
	if cat.Source != "remote@v9.9.9" {
		t.Errorf("Source = %q, want remote@v9.9.9", cat.Source)
	}
	if cat.Note != "" {
		t.Errorf("unexpected fallback note: %q", cat.Note)
	}
	c, err := catalog.Load(cat.Root)
	if err != nil {
		t.Fatalf("load remote catalog: %v", err)
	}
	if _, ok := c.ByName("remoteonly"); !ok {
		t.Error("remote catalog did not contain remoteonly")
	}
	if *hits != 1 {
		t.Errorf("asset downloaded %d times, want 1", *hits)
	}

	// The cache is per-tag under AES_HOME/catalog.
	if _, err := os.Stat(filepath.Join(r.AESHome, "catalog", "v9.9.9")); err != nil {
		t.Errorf("cache dir missing: %v", err)
	}

	// A second resolve reuses the cache: no second download.
	again, err := r.Resolve(context.Background(), ModeRemote, true)
	if err != nil {
		t.Fatalf("second Resolve: %v", err)
	}
	if again.Source != "remote@v9.9.9" {
		t.Errorf("second Source = %q", again.Source)
	}
	if *hits != 1 {
		t.Errorf("asset downloaded again: %d hits", *hits)
	}
}

func TestRemoteChecksumMismatchFallsBackToEmbedded(t *testing.T) {
	srv, _ := remoteFixture(t, "v9.9.9", true) // sums do not match the bytes
	r := testResolver(t, srv.URL)

	cat, err := r.Resolve(context.Background(), ModeRemote, true)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	defer cat.Release()
	if cat.Source != "embedded@0.0.0-test" {
		t.Errorf("Source = %q, want embedded fallback", cat.Source)
	}
	if !strings.Contains(cat.Note, "checksum mismatch") {
		t.Errorf("Note does not name the checksum failure: %q", cat.Note)
	}
}

func TestRemoteMissingAssetFallsBackToEmbedded(t *testing.T) {
	// A release that predates catalog.tar.gz: checksums lists only binaries.
	mux := http.NewServeMux()
	mux.HandleFunc("/o/r/releases/latest/download/checksums.txt", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/o/r/releases/download/v0.1.0/checksums.txt", http.StatusFound)
	})
	mux.HandleFunc("/o/r/releases/download/v0.1.0/checksums.txt", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "abc123  aes-0.1.0-linux-amd64.tar.gz\n")
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	r := testResolver(t, srv.URL)
	cat, err := r.Resolve(context.Background(), ModeRemote, true)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	defer cat.Release()
	if cat.Source != "embedded@0.0.0-test" {
		t.Errorf("Source = %q, want embedded fallback", cat.Source)
	}
}

func TestRemoteFailureUsesNewestCached(t *testing.T) {
	// Seed two cached tags, then take the server away.
	r := testResolver(t, "http://127.0.0.1:1")
	for _, tag := range []string{"v1.0.0", "v2.0.0"} {
		dir := filepath.Join(r.AESHome, "catalog", tag)
		if err := os.MkdirAll(filepath.Join(dir, "utility"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "utility", "x"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cat, err := r.Resolve(context.Background(), ModeRemote, true)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	defer cat.Release()
	if cat.Source != "cache@v2.0.0" {
		t.Errorf("Source = %q, want cache@v2.0.0 (semver, not lexical)", cat.Source)
	}
	if cat.Note == "" {
		t.Error("fallback used the cache silently")
	}
}

func TestDryRunDoesNotPersistCache(t *testing.T) {
	srv, _ := remoteFixture(t, "v9.9.9", false)
	r := testResolver(t, srv.URL)

	cat, err := r.Resolve(context.Background(), ModeRemote, false)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	// Load first, then release — the same order the CLI uses.
	if _, err := catalog.Load(cat.Root); err != nil {
		t.Fatalf("load: %v", err)
	}
	cat.Release()

	if cat.Source != "remote@v9.9.9" {
		t.Errorf("Source = %q", cat.Source)
	}
	entries, err := os.ReadDir(filepath.Join(r.AESHome, "catalog"))
	if err == nil && len(entries) > 0 {
		t.Errorf("dry-run persisted cache entries: %v", entries)
	}
	// The temp dir must be gone after Release.
	if cat.Root != "" {
		if _, err := os.Stat(cat.Root); !os.IsNotExist(err) {
			t.Errorf("staging dir %q still exists after Release", cat.Root)
		}
	}
}

func TestCheckoutWinsOverRemote(t *testing.T) {
	// A source checkout is the catalog being edited; remote must not
	// override it.
	dir := t.TempDir()
	tools := filepath.Join(dir, "tools")
	if err := os.MkdirAll(filepath.Join(tools, "utility"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tools, "utility", "x"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv, hits := remoteFixture(t, "v9.9.9", false)
	r := testResolver(t, srv.URL)
	r.Checkout = func() string { return tools }

	cat, err := r.Resolve(context.Background(), ModeRemote, true)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	defer cat.Release()
	if cat.Source != "checkout" || cat.Root != tools {
		t.Errorf("got %q %q, want checkout %q", cat.Source, cat.Root, tools)
	}
	if *hits != 0 {
		t.Error("checkout mode still hit the network")
	}
}

func TestFindRepoRootRequiresTools(t *testing.T) {
	dir := t.TempDir()
	// A go.mod alone is not a checkout: any Go project has one, and only a
	// populated tools/ makes it aes's own source tree.
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module github.com/quangdang46/agents_environment_setup\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	chdir(t, dir)
	if got := FindRepoRoot(); got != "" {
		t.Errorf("FindRepoRoot = %q for a bare go.mod, want \"\"", got)
	}
	if err := os.MkdirAll(filepath.Join(dir, "tools"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tools", "x"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(dir, "tools")
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		want = filepath.Join(resolved, "tools")
	}
	if got := FindRepoRoot(); got != want {
		t.Errorf("FindRepoRoot = %q, want %q", got, want)
	}
}

// A user's own Go project with a tools/ directory is not an aes checkout,
// however catalog-shaped its tools/ looks. The old "go.mod + populated
// tools/" test hijacked the catalog of an installed aes run inside such a
// project; the module path is the identity that separates the two.
func TestFindRepoRootRejectsForeignModule(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/someones/project\n\ngo 1.26\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Even a tools/ tree carrying parseable tool.yaml files must not
	// qualify: the hijack is about whose catalog it is, not its shape.
	toolDir := filepath.Join(dir, "tools", "utility", "demo")
	if err := os.MkdirAll(toolDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(toolDir, "tool.yaml"), []byte(demoManifest), 0o644); err != nil {
		t.Fatal(err)
	}
	chdir(t, dir)
	if got := FindRepoRoot(); got != "" {
		t.Errorf("FindRepoRoot = %q inside a foreign Go project, want \"\" (catalog hijack)", got)
	}
	// From a subdirectory too: the walk up must stop at the foreign
	// go.mod, not continue past it.
	sub := filepath.Join(dir, "internal", "thing")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	chdir(t, sub)
	if got := FindRepoRoot(); got != "" {
		t.Errorf("FindRepoRoot = %q from a foreign project's subdirectory, want \"\"", got)
	}
}

func TestModulePathOf(t *testing.T) {
	cases := map[string]string{
		"module github.com/quangdang46/agents_environment_setup\n\ngo 1.26.4\n": "github.com/quangdang46/agents_environment_setup",
		"// comment\nmodule example.com/x // trailing\n":                        "example.com/x",
		"go 1.26\n": "",
		"":          "",
	}
	for in, want := range cases {
		if got := modulePathOf([]byte(in)); got != want {
			t.Errorf("modulePathOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTagFromPath(t *testing.T) {
	cases := map[string]string{
		"/o/r/releases/download/v1.2.3/checksums.txt":  "v1.2.3",
		"/o/r/releases/latest/download/checksums.txt":  "",
		"/o/r/releases/download/v1.2.3/catalog.tar.gz": "v1.2.3",
		"/anything/else": "",
	}
	for in, want := range cases {
		if got := tagFromPath(in); got != want {
			t.Errorf("tagFromPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestValidTag(t *testing.T) {
	for _, ok := range []string{"v0.1.1", "0.1.1", "v1.0.0-rc.1", "release+build"} {
		if !validTag(ok) {
			t.Errorf("validTag(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", "a/b", "..", "v1 space", "semi;colon"} {
		if validTag(bad) {
			t.Errorf("validTag(%q) = true", bad)
		}
	}
}

func TestParseSums(t *testing.T) {
	sums, err := parseSums("abc123  aes-1.0.0-linux-amd64.tar.gz\ndef456 *catalog.tar.gz\n\n# comment\n")
	if err != nil {
		t.Fatalf("parseSums: %v", err)
	}
	if sums["catalog.tar.gz"] != "def456" {
		t.Errorf("catalog sum = %q", sums["catalog.tar.gz"])
	}
	if _, err := parseSums("not a sum line\n"); err == nil {
		t.Error("malformed line accepted")
	}
}

// chdir moves into dir for the duration of the test.
func chdir(t *testing.T, dir string) {
	t.Helper()
	prev, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("chdir %s: %v", dir, err)
	}
	t.Cleanup(func() { _ = os.Chdir(prev) })
}

// A dry run must change nothing (I6) — including the embedded
// catalog. Materialising it into AES_HOME wrote ~70 files under
// ~/.aes/share on a `--dry-run` (retest B-9); a non-persisting
// resolve stages into a temp directory that Release removes.
func TestEmbeddedDryRunWritesNothingToAESHome(t *testing.T) {
	r := testResolver(t, "http://127.0.0.1:1")

	cat, err := r.Resolve(context.Background(), ModeEmbedded, false)
	if err != nil {
		t.Fatalf("Resolve embedded dry-run: %v", err)
	}
	if _, err := catalog.Load(cat.Root); err != nil {
		t.Fatalf("load: %v", err)
	}
	root := cat.Root
	cat.Release()

	if entries, err := os.ReadDir(r.AESHome); err == nil && len(entries) > 0 {
		t.Errorf("dry-run wrote into AES_HOME: %v", entries)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Errorf("temp catalog %q still exists after Release", root)
	}
}

// A persisting resolve still materialises into AES_HOME, and a
// later dry run reads that copy without rewriting it.
func TestEmbeddedPersistThenDryRunReuses(t *testing.T) {
	r := testResolver(t, "http://127.0.0.1:1")

	cat, err := r.Resolve(context.Background(), ModeEmbedded, true)
	if err != nil {
		t.Fatalf("Resolve embedded: %v", err)
	}
	cat.Release()
	if !strings.HasPrefix(cat.Root, r.AESHome) {
		t.Fatalf("persisting root = %q, want under AES_HOME", cat.Root)
	}

	dry, err := r.Resolve(context.Background(), ModeEmbedded, false)
	if err != nil {
		t.Fatalf("Resolve embedded dry-run: %v", err)
	}
	defer dry.Release()
	if dry.Root != cat.Root {
		t.Errorf("dry-run root = %q, want the materialised copy %q", dry.Root, cat.Root)
	}
}
