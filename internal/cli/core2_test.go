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
	"github.com/quangdang46/agents_environment_setup/internal/state"
)

// stateInstalledFixture is a state record for a tool whose binary does
// not exist: the drift shape doctor exists to catch.
func stateInstalledFixture() state.Installed {
	return state.Installed{Strategy: "go", Version: "9.9.9"}
}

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

// Scoped verify asserts one selection, not the whole catalog: bootstrap
// phase 6 runs it against what the setup run just installed, and an
// out-of-scope missing tool must not turn that verdict red. The JSON
// envelope says scoped, so the exit 0 cannot be misread as whole-catalog.
func TestVerifyScopedOnlyIgnoresOutOfScopeFailure(t *testing.T) {
	h := newSetupHarness(t,
		toolSpec{name: "demo", category: "utility"},
		toolSpec{name: "broken", category: "utility", isDefault: true},
	)
	if got, _ := h.run(t, "--only", "demo"); got != ExitOK {
		t.Fatalf("setup exit %d\n%s", got, h.stderr.String())
	}

	// Bare: broken is in the default selection and missing, so
	// verify fails.
	h.stdout.Reset()
	if code := h.app.Run([]string{"verify", "--json"}); code != ExitVerifyFailed {
		t.Fatalf("bare verify exit %d, want %d", code, ExitVerifyFailed)
	}

	// Scoped to demo: the same machine verifies clean.
	h.stdout.Reset()
	h.stderr.Reset()
	if code := h.app.Run([]string{"verify", "--json", "--only", "demo"}); code != ExitOK {
		t.Fatalf("scoped verify exit %d, want %d\n%s", code, ExitOK, h.stderr.String())
	}
	var out listOutput
	if err := json.Unmarshal(h.stdout.Bytes(), &out); err != nil {
		t.Fatalf("parse verify JSON: %v", err)
	}
	if !out.Scoped {
		t.Error("scoped verify JSON does not say scoped")
	}
	if len(out.Scope) != 1 || out.Scope[0] != "demo" {
		t.Errorf("scope = %v, want [demo]", out.Scope)
	}
	if len(out.Tools) != 1 || out.Tools[0].Name != "demo" {
		t.Errorf("scoped verify rows = %+v, want only demo", out.Tools)
	}

	// --exclude alone scopes to the default set minus the exclusion:
	// broken is the only default, so the scope is empty and clean.
	h.stdout.Reset()
	if code := h.app.Run([]string{"verify", "--json", "--exclude", "broken"}); code != ExitOK {
		t.Fatalf("exclude-scoped verify exit %d, want %d", code, ExitOK)
	}
	out = listOutput{}
	if err := json.Unmarshal(h.stdout.Bytes(), &out); err != nil {
		t.Fatalf("parse verify JSON: %v", err)
	}
	if !out.Scoped || len(out.Scope) != 0 {
		t.Errorf("exclude scope = %v (scoped=%v), want empty scope", out.Scope, out.Scoped)
	}

	// Two spellings of the scope in one invocation is a usage error,
	// not a silently narrower gate.
	if code := h.app.Run([]string{"verify", "demo", "--only", "demo"}); code != ExitUsage {
		t.Errorf("verify with names and --only exit %d, want %d", code, ExitUsage)
	}
	if code := h.app.Run([]string{"verify", "demo", "--exclude", "demo"}); code != ExitUsage {
		t.Errorf("verify naming and excluding demo exit %d, want %d", code, ExitUsage)
	}
}

// Scoped doctor ignores drift outside the selection and still reports
// drift inside it: phase 6 asserts the installed selection's health,
// not the whole machine's.
func TestDoctorScopedIgnoresOutOfScopeDrift(t *testing.T) {
	h := newSetupHarness(t,
		toolSpec{name: "demo", category: "utility"},
		toolSpec{name: "broken", category: "utility"},
	)
	if got, _ := h.run(t, "--only", "demo"); got != ExitOK {
		t.Fatalf("setup exit %d\n%s", got, h.stderr.String())
	}
	// Record broken as installed while its binary does not exist: drift.
	store, err := openState(h.app)
	if err != nil {
		t.Fatal(err)
	}
	store.Set("broken", stateInstalledFixture())
	if _, err := store.SaveIfChanged(); err != nil {
		t.Fatal(err)
	}

	// Bare doctor judges tracked tools, so broken's drift fails it.
	h.stdout.Reset()
	if code := h.app.Run([]string{"doctor", "--json"}); code != ExitVerifyFailed {
		t.Fatalf("bare doctor exit %d, want %d (broken drifted)", code, ExitVerifyFailed)
	}

	h.stdout.Reset()
	if code := h.app.Run([]string{"doctor", "--json", "--only", "demo"}); code != ExitOK {
		t.Fatalf("scoped doctor exit %d, want %d\n%s", code, ExitOK, h.stdout.String())
	}
	var rep doctorReport
	if err := json.Unmarshal(h.stdout.Bytes(), &rep); err != nil {
		t.Fatalf("parse doctor JSON: %v", err)
	}
	if !rep.Scoped || len(rep.Scope) != 1 || rep.Scope[0] != "demo" {
		t.Errorf("doctor scope = %v (scoped=%v), want [demo]", rep.Scope, rep.Scoped)
	}
	for _, f := range rep.Findings {
		if f.Tool == "broken" {
			t.Errorf("scoped doctor reported out-of-scope finding: %+v", f)
		}
	}

	// Inside the scope, the same drift is still an error.
	h.stdout.Reset()
	if code := h.app.Run([]string{"doctor", "--json", "--only", "broken"}); code != ExitVerifyFailed {
		t.Errorf("doctor scoped to broken exit %d, want %d", code, ExitVerifyFailed)
	}
}

// env.sh written but sourced by no startup file is a doctor ERROR: every
// tool can verify while a new terminal finds none of them, which is the
// one sense of "setup finished" the user experiences.
func TestDoctorEnvNotLinkedIsError(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "demo", category: "utility"})
	if got, _ := h.run(t, "--only", "demo"); got != ExitOK {
		t.Fatalf("setup exit %d\n%s", got, h.stderr.String())
	}

	// Healthy first: setup linked the rc files, doctor is clean of
	// env-not-linked findings.
	h.stdout.Reset()
	if code := h.app.Run([]string{"doctor", "--json"}); code != ExitOK {
		t.Fatalf("doctor exit %d on a linked machine, want %d\n%s", code, ExitOK, h.stdout.String())
	}

	// Strip the aes block from every startup file setup linked.
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	// Both shells' files: setup links bash and zsh startup files
	// regardless of the account shell, so stripping only bash's
	// leaves a partially linked machine (a warning, correctly).
	for _, name := range []string{".bashrc", ".profile", ".bash_profile", ".bash_login", ".zshrc", ".zprofile"} {
		p := filepath.Join(home, name)
		data, rerr := os.ReadFile(p)
		if rerr != nil {
			continue
		}
		stripped := strings.ReplaceAll(string(data), shellBlockStart, "# block removed by test")
		if err := os.WriteFile(p, []byte(stripped), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	h.stdout.Reset()
	if code := h.app.Run([]string{"doctor", "--json"}); code != ExitVerifyFailed {
		t.Fatalf("doctor exit %d with env unlinked, want %d\n%s", code, ExitVerifyFailed, h.stdout.String())
	}
	var rep doctorReport
	if err := json.Unmarshal(h.stdout.Bytes(), &rep); err != nil {
		t.Fatalf("parse doctor JSON: %v", err)
	}
	found := false
	for _, f := range rep.Findings {
		if f.Kind == driftEnvNotLinked {
			found = true
			if f.Severity != "error" {
				t.Errorf("env-not-linked severity = %q, want error", f.Severity)
			}
			if !strings.Contains(f.Message, "aes env --write --link-shell") {
				t.Errorf("env-not-linked message lacks the remedy: %q", f.Message)
			}
		}
	}
	if !found {
		t.Errorf("no env-not-linked finding in doctor output: %+v", rep.Findings)
	}

	// Relink and the error clears.
	if code := h.app.Run([]string{"env", "--write", "--link-shell"}); code != ExitOK {
		t.Fatalf("env relink exit %d\n%s", code, h.stderr.String())
	}
	h.stdout.Reset()
	if code := h.app.Run([]string{"doctor", "--json"}); code != ExitOK {
		t.Errorf("doctor exit %d after relink, want %d\n%s", code, ExitOK, h.stdout.String())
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
