package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/quangdang46/agents_environment_setup/internal/catalogsrc"
)

// demoConfigManifest is a tool that declares a config file beside its
// manifest, in the shape the setup harness's recording installer can
// install on either platform.
const demoConfigManifest = `name: demo
description: fixture demo
category: utility
provides: [demo]
config:
  - demo.conf
install:
  darwin:
    strategy: go
    go_package: example.com/demo@v1.0.0
  linux:
    strategy: go
    go_package: example.com/demo@v1.0.0
`

const demoConfigBody = "# demo config from the catalog\n"

// M6: writeToolConfigs read config files from App.CatalogRoot — the test
// seam, empty in production — so a released binary warned every declared
// config "unreadable" and copied nothing, while tests that set the seam
// stayed green. The contract is about the catalog the run actually
// loaded: with the catalog resolved through catalogsrc (embedded here),
// the declared config must land under AES_HOME with its bytes intact.
func TestSetupCopiesToolConfigFromEmbeddedCatalog(t *testing.T) {
	// Not parallel: newSetupHarness calls t.Setenv.
	h := newSetupHarness(t, toolSpec{name: "demo", category: "utility"})

	// Production shape: no CatalogRoot seam, the catalog arrives through
	// catalogsrc. The harness's on-disk catalog must play no part.
	h.app.CatalogRoot = ""
	h.app.CatalogSrc = &catalogsrc.Resolver{
		AESHome: h.app.Home,
		Version: "test",
		Embedded: func() (fs.FS, error) {
			return fstest.MapFS{
				"utility/demo/tool.yaml": {Data: []byte(demoConfigManifest)},
				"utility/demo/demo.conf": {Data: []byte(demoConfigBody)},
			}, nil
		},
	}

	// --fixed pins the embedded source; without it the default remote
	// mode would fetch the real release catalog, which has no demo.
	if got, _ := h.run(t, "--fixed", "--only", "demo"); got != ExitOK {
		t.Fatalf("setup exit %d\n%s", got, h.stderr.String())
	}
	if strings.Contains(h.stderr.String(), "unreadable") {
		t.Errorf("setup still calls the declared config unreadable:\n%s", h.stderr.String())
	}
	shipped := filepath.Join(h.app.Home, "config", "demo", "demo.conf")
	body, err := os.ReadFile(shipped)
	if err != nil {
		t.Fatalf("config was not copied to %s: %v", shipped, err)
	}
	if string(body) != demoConfigBody {
		t.Errorf("shipped config is %q, want the embedded catalog's bytes", body)
	}
}

// The same contract against a fetched catalog: the config file travels
// inside catalog.tar.gz, and setup must copy it from the cache root the
// fetch landed in.
func TestSetupCopiesToolConfigFromRemoteCatalog(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "demo", category: "utility"})

	srv := remoteCatalogServer(t, map[string]string{
		"tools/utility/demo/tool.yaml": demoConfigManifest,
		"tools/utility/demo/demo.conf": demoConfigBody,
	})
	h.app.CatalogRoot = ""
	h.app.CatalogSrc = &catalogsrc.Resolver{
		Base:    srv.URL,
		Repo:    "o/r",
		AESHome: h.app.Home,
		Version: "test",
		Embedded: func() (fs.FS, error) {
			return fstest.MapFS{}, nil
		},
		Client: &http.Client{},
	}

	got, sum := h.run(t, "--only", "demo")
	if got != ExitOK {
		t.Fatalf("setup exit %d\n%s", got, h.stderr.String())
	}
	if sum == nil || !strings.HasPrefix(sum.CatalogSource, "remote@") {
		t.Fatalf("catalog source = %+v, want remote@… (the fetch must be what answered)", sum)
	}
	shipped := filepath.Join(h.app.Home, "config", "demo", "demo.conf")
	body, err := os.ReadFile(shipped)
	if err != nil {
		t.Fatalf("config was not copied to %s: %v", shipped, err)
	}
	if string(body) != demoConfigBody {
		t.Errorf("shipped config is %q, want the remote catalog's bytes", body)
	}
}

// M7: a fetched catalog that fails to LOAD used to kill every command
// with exit 3 — one release newer than the binary's schema took down
// `aes list` itself. The fallback chain covers load failures now: the
// embedded catalog answers, the note goes to stderr, and the JSON
// envelope carries catalog_note so a machine consumer sees the
// substitution without parsing prose.
func TestRemoteCatalogLoadFailureFallsBackToEmbedded(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "demo", category: "utility"})

	srv := remoteCatalogServer(t, map[string]string{
		// Syntactically invalid YAML: fetch and checksum succeed, Load
		// is what fails — the exact seam M7 is about.
		"tools/utility/demo/tool.yaml": "name: [unclosed\n",
	})
	h.app.CatalogRoot = ""
	h.app.CatalogSrc = &catalogsrc.Resolver{
		Base:    srv.URL,
		Repo:    "o/r",
		AESHome: h.app.Home,
		Version: "test",
		Embedded: func() (fs.FS, error) {
			return fstest.MapFS{
				"utility/demo/tool.yaml": {Data: []byte(demoConfigManifest)},
			}, nil
		},
		Client: &http.Client{},
	}

	code := h.app.Run([]string{"list", "--json"})
	if code != ExitOK {
		t.Fatalf("list exit %d, want %d (embedded fallback)\nstderr:\n%s", code, ExitOK, h.stderr.String())
	}
	var out listOutput
	if err := json.Unmarshal(h.stdout.Bytes(), &out); err != nil {
		t.Fatalf("parse list JSON: %v\n%s", err, h.stdout.String())
	}
	if !strings.HasPrefix(out.Catalog, "embedded@") {
		t.Errorf("catalog = %q, want embedded@… after the remote load failure", out.Catalog)
	}
	if !strings.Contains(out.CatalogNote, "failed to load") {
		t.Errorf("catalog_note = %q, want it to name the load failure", out.CatalogNote)
	}
	if !strings.Contains(h.stderr.String(), "aes: note:") {
		t.Errorf("stderr carries no fallback note:\n%s", h.stderr.String())
	}
	found := false
	for _, row := range out.Tools {
		if row.Name == "demo" {
			found = true
		}
	}
	if !found {
		t.Errorf("embedded catalog's demo tool missing from list output: %+v", out.Tools)
	}
}

// The fallback is for fetched catalogs only. A checkout/override catalog
// that fails to load is the developer's own manifest error and stays
// exit 3 — substituting the embedded catalog would hide the very error
// being edited against.
func TestOverrideCatalogLoadFailureStaysExit3(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "demo", category: "utility"})
	// Corrupt the override catalog the harness points at.
	bad := filepath.Join(h.app.CatalogRoot, "utility", "demo", "tool.yaml")
	if err := os.WriteFile(bad, []byte("name: [unclosed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code := h.app.Run([]string{"list", "--json"}); code != ExitInvalidCatalog {
		t.Errorf("list exit %d, want %d for a corrupt override catalog", code, ExitInvalidCatalog)
	}
}

// remoteCatalogServer mimics the release endpoints catalogsrc fetches:
// latest/download/checksums.txt redirects to a tagged path serving sums
// for a catalog.tar.gz packed from files.
func remoteCatalogServer(t *testing.T, files map[string]string) *httptest.Server {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatalf("tar header: %v", err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatalf("tar write: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	catalogBytes := buf.Bytes()
	sum := sha256.Sum256(catalogBytes)
	checksums := fmt.Sprintf("%s  catalog.tar.gz\n", hex.EncodeToString(sum[:]))

	mux := http.NewServeMux()
	mux.HandleFunc("/o/r/releases/latest/download/checksums.txt", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/o/r/releases/download/v9.9.9/checksums.txt", http.StatusFound)
	})
	mux.HandleFunc("/o/r/releases/download/v9.9.9/checksums.txt", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, checksums)
	})
	mux.HandleFunc("/o/r/releases/download/v9.9.9/catalog.tar.gz", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(catalogBytes)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}
