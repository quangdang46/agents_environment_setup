package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// C-2 (retest round 2): setup installed its whole selection (63/63)
// and the one-command still exited 6, because bare `aes verify`
// judged the entire catalog — tools setup correctly does not install
// on this platform (proven only elsewhere, default:false,
// tested:false) reported missing. The bare gate must be passable by
// a perfect setup run: bare verify judges the platform's default
// setup selection, and only --all audits the whole catalog.
func TestVerifyBareScopesDefaultSelection(t *testing.T) {
	h := newSetupHarness(t,
		toolSpec{name: "demo", category: "utility", isDefault: true, testedOn: "linux/amd64"},
		toolSpec{name: "elsewhere", category: "utility", isDefault: true, testedOn: "darwin/arm64"},
		toolSpec{name: "optout", category: "utility", testedOn: "linux/amd64"},
		toolSpec{name: "unproven", category: "utility", testedFalse: true},
	)
	if got, _ := h.run(t); got != ExitOK {
		t.Fatalf("setup exit %d\n%s", got, h.stderr.String())
	}

	// Bare verify: the selection setup installed is demo alone, and
	// it verifies — exit 0, scope naming exactly the selection.
	h.stdout.Reset()
	if code := h.app.Run([]string{"verify", "--json"}); code != ExitOK {
		t.Fatalf("bare verify exit %d, want %d\n%s", code, ExitOK, h.stdout.String())
	}
	var out listOutput
	if err := json.Unmarshal(h.stdout.Bytes(), &out); err != nil {
		t.Fatalf("parse verify JSON: %v", err)
	}
	if !out.Scoped || len(out.Scope) != 1 || out.Scope[0] != "demo" {
		t.Errorf("bare verify scope = %v (scoped=%v), want [demo]", out.Scope, out.Scoped)
	}
	if len(out.Tools) != 1 || out.Tools[0].Name != "demo" {
		t.Errorf("bare verify rows = %+v, want only demo", out.Tools)
	}

	// --default spells the same scope explicitly.
	h.stdout.Reset()
	if code := h.app.Run([]string{"verify", "--json", "--default"}); code != ExitOK {
		t.Errorf("verify --default exit %d, want %d", code, ExitOK)
	}

	// --all audits the whole catalog: the three out-of-selection
	// tools are missing and the gate fails, naming them.
	h.stdout.Reset()
	if code := h.app.Run([]string{"verify", "--json", "--all"}); code != ExitVerifyFailed {
		t.Fatalf("verify --all exit %d, want %d", code, ExitVerifyFailed)
	}
	out = listOutput{}
	if err := json.Unmarshal(h.stdout.Bytes(), &out); err != nil {
		t.Fatalf("parse verify --all JSON: %v", err)
	}
	if out.Scoped {
		t.Error("verify --all JSON says scoped; --all is the whole-catalog audit")
	}
	if len(out.Tools) != 4 {
		t.Errorf("verify --all rows = %+v, want all 4 tools", out.Tools)
	}
	if out.Error == nil || !strings.Contains(out.Error.Error, "elsewhere") ||
		!strings.Contains(out.Error.Error, "optout") || !strings.Contains(out.Error.Error, "unproven") {
		t.Errorf("verify --all error = %+v, want it to name the three missing tools", out.Error)
	}

	// A selection tool gone missing still fails the bare gate,
	// naming it: the narrower scope is not a weaker gate.
	if err := os.Remove(filepath.Join(h.binDir, "demo")); err != nil {
		t.Fatal(err)
	}
	h.stdout.Reset()
	if code := h.app.Run([]string{"verify", "--json"}); code != ExitVerifyFailed {
		t.Fatalf("bare verify with demo missing exit %d, want %d", code, ExitVerifyFailed)
	}
	out = listOutput{}
	if err := json.Unmarshal(h.stdout.Bytes(), &out); err != nil {
		t.Fatalf("parse verify JSON: %v", err)
	}
	if out.Error == nil || !strings.Contains(out.Error.Error, "demo") {
		t.Errorf("bare verify error = %+v, want it to name demo", out.Error)
	}

	// Scope spellings do not combine.
	for _, args := range [][]string{
		{"verify", "--all", "--default"},
		{"verify", "--all", "demo"},
		{"verify", "--all", "--only", "demo"},
		{"verify", "--default", "--exclude", "demo"},
	} {
		if code := h.app.Run(args); code != ExitUsage {
			t.Errorf("%v exit %d, want %d", args, code, ExitUsage)
		}
	}
}

// Bare doctor judges the default selection plus tracked tools: a
// tool an explicit setup installed stays visible to drift detection,
// while untracked out-of-selection tools are not findings. --default
// asserts the selection alone (bootstrap phase 6's spelling), so a
// previous run's drift cannot fail this run's assertion.
func TestDoctorBareScopeIncludesTrackedTools(t *testing.T) {
	h := newSetupHarness(t,
		toolSpec{name: "demo", category: "utility", isDefault: true, testedOn: "linux/amd64"},
		toolSpec{name: "extra", category: "utility", testedOn: "linux/amd64"},
		toolSpec{name: "elsewhere", category: "utility", isDefault: true, testedOn: "darwin/arm64"},
	)
	if got, _ := h.run(t, "--only", "extra"); got != ExitOK {
		t.Fatalf("setup exit %d\n%s", got, h.stderr.String())
	}
	// extra's binary vanishes: tracked drift outside the default
	// selection.
	if err := os.Remove(filepath.Join(h.binDir, "extra")); err != nil {
		t.Fatal(err)
	}

	// Bare doctor sees the drift: extra is tracked.
	h.stdout.Reset()
	if code := h.app.Run([]string{"doctor", "--json"}); code != ExitVerifyFailed {
		t.Fatalf("bare doctor exit %d, want %d (extra drifted)\n%s", code, ExitVerifyFailed, h.stdout.String())
	}
	var rep doctorReport
	if err := json.Unmarshal(h.stdout.Bytes(), &rep); err != nil {
		t.Fatalf("parse doctor JSON: %v", err)
	}
	scope := map[string]bool{}
	for _, n := range rep.Scope {
		scope[n] = true
	}
	if !scope["demo"] || !scope["extra"] {
		t.Errorf("bare doctor scope = %v, want demo (selection) + extra (tracked)", rep.Scope)
	}
	if scope["elsewhere"] {
		t.Errorf("bare doctor scope = %v, want elsewhere (unproven here, untracked) out", rep.Scope)
	}
	found := false
	for _, f := range rep.Findings {
		if f.Tool == "extra" && f.Kind == driftDrifted {
			found = true
		}
		if f.Tool == "elsewhere" {
			t.Errorf("bare doctor reported out-of-scope finding: %+v", f)
		}
	}
	if !found {
		t.Errorf("bare doctor missed extra's drift: %+v", rep.Findings)
	}

	// --default asserts the selection alone: demo is missing (never
	// installed — setup ran --only extra), but missing-untracked is
	// not drift, and extra's drift is out of scope. Doctor is clean.
	h.stdout.Reset()
	if code := h.app.Run([]string{"doctor", "--json", "--default"}); code != ExitOK {
		t.Errorf("doctor --default exit %d, want %d\n%s", code, ExitOK, h.stdout.String())
	}
}
