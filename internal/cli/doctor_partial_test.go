package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quangdang46/agents_environment_setup/internal/envgen"
)

// R3: a setup run killed mid-flight (SIGTERM) left binaries in
// ~/.aes/bin with no state.json and no env.sh, and doctor called the
// machine healthy (ok:true, exit 0) — the installed tool was merely
// "unmanaged" info. A binary sitting in AES's own bin directory is a
// trace of an aes run, not of some other installer, so doctor must
// read it as a partial install: an error whose remedy is to finish
// the run with `aes setup`.

// writeAESBinBinary drops a fake executable into app.Home/bin under the
// name the verifier resolves for the tool — the on-disk trace an
// interrupted setup leaves behind.
func writeAESBinBinary(t *testing.T, h *setupHarness, name string) {
	t.Helper()
	binDir := filepath.Join(h.app.Home, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\necho " + name + " 9.9.9\n"
	if err := os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// linkEnvFixture writes an aes-owned env.sh and links both bash
// startup files, the state a finished setup leaves behind.
func linkEnvFixture(t *testing.T, h *setupHarness) {
	t.Helper()
	if err := os.MkdirAll(h.app.Home, 0o755); err != nil {
		t.Fatal(err)
	}
	envPath := filepath.Join(h.app.Home, "env.sh")
	if err := os.WriteFile(envPath, []byte(envgen.Header+"export PATH=\"x:$PATH\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".bashrc", ".profile"} {
		block := shellBlockStart + "\n[ -f '" + envPath + "' ] && . '" + envPath + "'\n" + shellBlockEnd + "\n"
		if err := os.WriteFile(filepath.Join(home, name), []byte(block), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func recordStateEntry(t *testing.T, h *setupHarness, name string) {
	t.Helper()
	store, err := openState(h.app)
	if err != nil {
		t.Fatal(err)
	}
	store.Set(name, stateInstalledFixture())
	if _, err := store.SaveIfChanged(); err != nil {
		t.Fatal(err)
	}
}

func runDoctorJSON(t *testing.T, h *setupHarness, args ...string) (int, doctorReport) {
	t.Helper()
	h.stdout.Reset()
	code := h.app.Run(append([]string{"doctor", "--json"}, args...))
	var rep doctorReport
	if err := json.Unmarshal(h.stdout.Bytes(), &rep); err != nil {
		t.Fatalf("parse doctor JSON: %v\n%s", err, h.stdout.String())
	}
	return code, rep
}

func partialFindings(rep doctorReport) []finding {
	var out []finding
	for _, f := range rep.Findings {
		if f.Kind == driftPartialInstall {
			out = append(out, f)
		}
	}
	return out
}

// The R3 shape itself: binary in the AES bin, no state, no env.sh.
// Doctor must error (exit 6), name the tool, and point at `aes setup`
// — and the tool must not ALSO be waved through as unmanaged info.
func TestDoctorPartialInstallIsError(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "demo", category: "utility"})
	writeAESBinBinary(t, h, "demo")

	code, rep := runDoctorJSON(t, h)
	if code != ExitVerifyFailed {
		t.Fatalf("doctor exit %d, want %d\n%s", code, ExitVerifyFailed, h.stdout.String())
	}
	if rep.OK {
		t.Errorf("doctor ok:true on a partial install: %+v", rep.Findings)
	}
	partials := partialFindings(rep)
	if len(partials) == 0 {
		t.Fatalf("no partial-install finding: %+v", rep.Findings)
	}
	envMissing, untracked := false, false
	for _, f := range partials {
		if f.Severity != "error" {
			t.Errorf("partial-install severity = %q, want error", f.Severity)
		}
		if !strings.Contains(f.Message, "aes setup") {
			t.Errorf("partial-install message lacks the remedy: %q", f.Message)
		}
		if !strings.Contains(f.Message, "demo") {
			t.Errorf("partial-install message does not name the tool: %q", f.Message)
		}
		if strings.Contains(f.Message, "env.sh") {
			envMissing = true
		}
		if strings.Contains(f.Message, "does not track") {
			untracked = true
		}
	}
	if !envMissing {
		t.Errorf("no partial-install finding names the missing env.sh: %+v", partials)
	}
	if !untracked {
		t.Errorf("no partial-install finding names the untracked binary: %+v", partials)
	}
	for _, f := range rep.Findings {
		if f.Kind == driftUnmanaged && f.Tool == "demo" {
			t.Errorf("AES-bin binary still reported as unmanaged info: %+v", f)
		}
	}
}

// A machine aes has never run on — no AES binaries, no state, no
// env.sh — is not a partial install. Doctor stays ok.
func TestDoctorPristineHomeHasNoPartialInstall(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "demo", category: "utility"})

	code, rep := runDoctorJSON(t, h)
	if code != ExitOK {
		t.Fatalf("doctor exit %d on a pristine home, want %d\n%s", code, ExitOK, h.stdout.String())
	}
	if !rep.OK {
		t.Errorf("doctor ok:false on a pristine home: %+v", rep.Findings)
	}
	if got := partialFindings(rep); len(got) != 0 {
		t.Errorf("pristine home reported partial-install findings: %+v", got)
	}
}

// The finished shape — AES binary, state entry, env.sh linked — is
// what bootstrap phase 6 asserts after a successful setup. It must
// not trip the partial check.
func TestDoctorCompleteInstallHasNoPartialInstall(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "demo", category: "utility"})
	writeAESBinBinary(t, h, "demo")
	recordStateEntry(t, h, "demo")
	linkEnvFixture(t, h)

	code, rep := runDoctorJSON(t, h)
	if code != ExitOK {
		t.Fatalf("doctor exit %d on a complete install, want %d\n%s", code, ExitOK, h.stdout.String())
	}
	if got := partialFindings(rep); len(got) != 0 {
		t.Errorf("complete install reported partial-install findings: %+v", got)
	}
}

// Untracked alone (env finished, state never recorded the tool) is
// still a partial install: the binary is aes's, the record is not.
func TestDoctorUntrackedAESBinBinaryIsPartialInstall(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "demo", category: "utility"})
	writeAESBinBinary(t, h, "demo")
	linkEnvFixture(t, h)

	code, rep := runDoctorJSON(t, h)
	if code != ExitVerifyFailed {
		t.Fatalf("doctor exit %d, want %d\n%s", code, ExitVerifyFailed, h.stdout.String())
	}
	partials := partialFindings(rep)
	if len(partials) != 1 {
		t.Fatalf("partial-install findings = %+v, want exactly the untracked one", partials)
	}
	if !strings.Contains(partials[0].Message, "does not track") {
		t.Errorf("finding does not name the untracked binary: %q", partials[0].Message)
	}
}

// Missing env.sh alone (state recorded the tool, the env step never
// landed) is a partial install too.
func TestDoctorMissingEnvWithAESBinariesIsPartialInstall(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "demo", category: "utility"})
	writeAESBinBinary(t, h, "demo")
	recordStateEntry(t, h, "demo")

	code, rep := runDoctorJSON(t, h)
	if code != ExitVerifyFailed {
		t.Fatalf("doctor exit %d, want %d\n%s", code, ExitVerifyFailed, h.stdout.String())
	}
	partials := partialFindings(rep)
	if len(partials) != 1 {
		t.Fatalf("partial-install findings = %+v, want exactly the env one", partials)
	}
	if !strings.Contains(partials[0].Message, "env.sh") {
		t.Errorf("finding does not name the missing env.sh: %q", partials[0].Message)
	}
}

// A tool present only through the system PATH is the user's own
// install: info unmanaged, never a partial-install error.
func TestDoctorSystemPathBinaryStaysUnmanaged(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "demo", category: "utility"})
	// h.binDir is on PATH (the harness registry destination) but is
	// NOT app.Home/bin: the system-install shape.
	script := "#!/bin/sh\necho demo 9.9.9\n"
	if err := os.WriteFile(filepath.Join(h.binDir, "demo"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	code, rep := runDoctorJSON(t, h)
	if code != ExitOK {
		t.Fatalf("doctor exit %d, want %d\n%s", code, ExitOK, h.stdout.String())
	}
	if got := partialFindings(rep); len(got) != 0 {
		t.Errorf("system-PATH binary reported as partial install: %+v", got)
	}
	found := false
	for _, f := range rep.Findings {
		if f.Kind == driftUnmanaged && f.Tool == "demo" && f.Severity == "info" {
			found = true
		}
	}
	if !found {
		t.Errorf("system-PATH binary lost its unmanaged info finding: %+v", rep.Findings)
	}
}

// Scoped doctor judges only its selection: a partial install outside
// the scope is not its finding, and the same machine scoped to the
// affected tool still errors.
func TestDoctorScopedPartialInstallRespectsScope(t *testing.T) {
	h := newSetupHarness(t,
		toolSpec{name: "demo", category: "utility"},
		toolSpec{name: "other", category: "utility"},
	)
	writeAESBinBinary(t, h, "demo")

	code, rep := runDoctorJSON(t, h, "--only", "other")
	if code != ExitOK {
		t.Fatalf("scoped doctor exit %d, want %d\n%s", code, ExitOK, h.stdout.String())
	}
	if got := partialFindings(rep); len(got) != 0 {
		t.Errorf("scoped doctor reported out-of-scope partial install: %+v", got)
	}

	code, rep = runDoctorJSON(t, h, "--only", "demo")
	if code != ExitVerifyFailed {
		t.Fatalf("doctor scoped to demo exit %d, want %d\n%s", code, ExitVerifyFailed, h.stdout.String())
	}
	if got := partialFindings(rep); len(got) == 0 {
		t.Errorf("doctor scoped to demo missed the partial install: %+v", rep.Findings)
	}
}
