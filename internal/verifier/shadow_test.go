package verifier

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quangdang46/agents_environment_setup/internal/manifest"
)

// PATH shadowing: an unrelated binary with a tool's name sits earlier on PATH
// than the binary AES installed (measured 2026-12-11: /opt/hatch/bin/vercel
// and /opt/hatch/bin/tailscale, platform CLIs whose version probes exit 2).
// Verify resolved the impostor, probed it, and reported unknown+ProbeFailed
// forever — so setup's post-install verify rolled back a correct install on
// every run and the tool could never converge.
//
// The contract these tests pin: when the PATH-resolved binary is a HOST
// binary (outside the AES bin directory) whose probe ran and exited non-zero,
// Verify walks the remaining same-named binaries on PATH and takes its
// verdict from the first one that answers the probe with a version. The
// impostor is reported in ShadowedBy, not silently stepped over. The two
// hard boundaries from the Layer 1 fix hold: an AES-installed binary whose
// probe fails is never rescued by a copy later on PATH, and a probe that
// exits 0 without printing a version (the slb shape) never starts the walk.

const shadowBin = "aes-shadow-probe"

const (
	// The impostor shape measured on the sandbox VM: a usage error, exit 2.
	scriptImpostor = "#!/bin/sh\necho \"error: unexpected argument '--version' found\" >&2\nexit 2\n"
	scriptReal     = "#!/bin/sh\necho aes-shadow-probe 2.3.4\n"
	scriptStale    = "#!/bin/sh\necho aes-shadow-probe 0.9.0\n"
	// slb's shape: exits 0, prints an error, no version.
	scriptSlb = "#!/bin/sh\necho \"Error: unknown flag: --version\"\nexit 0\n"
	// An interpreter refusing a bundle it cannot parse (pi on node 18).
	scriptRefusal = "#!/bin/sh\necho \"SyntaxError: The requested module 'node:module' does not provide an export named 'enableCompileCache'\" >&2\nexit 1\n"
)

func writeShadowBinary(t *testing.T, dir, script string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	p := filepath.Join(dir, shadowBin)
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

func shadowTool(min string) *manifest.Tool {
	return &manifest.Tool{
		Name: "shadowprobe",
		Verify: &manifest.Verify{
			Command: shadowBin,
			Version: &manifest.VersionCheck{
				Command: shadowBin + " --version",
				Min:     manifest.Floor{Default: min},
			},
		},
	}
}

// shadowMachine lays out dirs in PATH order and returns the Target to verify
// against. PATH is exactly the given dirs plus the system dirs the scripts
// need; the ambient PATH is not consulted, so the test cannot pass by
// accident on a machine that happens to carry the tool.
func shadowMachine(t *testing.T, dirs ...string) Target {
	t.Helper()
	path := strings.Join(append(dirs, "/usr/bin", "/bin"), string(os.PathListSeparator))
	t.Setenv("PATH", path)
	return Target{AESHome: t.TempDir()}
}

func TestShadowedToolVerifiesAgainstTheWorkingBinary(t *testing.T) {
	impostorDir := t.TempDir()
	realDir := t.TempDir()
	impostor := writeShadowBinary(t, impostorDir, scriptImpostor)
	real := writeShadowBinary(t, realDir, scriptReal)
	tgt := shadowMachine(t, impostorDir, realDir)

	got := VerifyIn(tgt, shadowTool("1.0"))
	if got.Status != StatusOK {
		t.Errorf("Status = %q, want ok — the working binary at %s answers the probe; "+
			"reporting the impostor's failure is what made setup roll back correct installs forever", got.Status, real)
	}
	if got.Version != "2.3.4" {
		t.Errorf("Version = %q, want 2.3.4 (the working binary's version)", got.Version)
	}
	if got.Path != real {
		t.Errorf("Path = %q, want %q — Path is the binary the verdict came from", got.Path, real)
	}
	if got.ShadowedBy != impostor {
		t.Errorf("ShadowedBy = %q, want %q — the impostor must be named, not silently stepped over", got.ShadowedBy, impostor)
	}
	if got.ShadowedProbeError == "" {
		t.Errorf("ShadowedProbeError is empty; the diagnosis needs the impostor's probe failure")
	}
	if got.ProbeFailed {
		t.Errorf("ProbeFailed = true after a successful rescue; setup would roll back a working install")
	}
}

func TestShadowedStaleToolIsStaleNotUnknown(t *testing.T) {
	impostorDir := t.TempDir()
	realDir := t.TempDir()
	impostor := writeShadowBinary(t, impostorDir, scriptImpostor)
	writeShadowBinary(t, realDir, scriptStale)
	tgt := shadowMachine(t, impostorDir, realDir)

	got := VerifyIn(tgt, shadowTool("1.0"))
	if got.Status != StatusStale {
		t.Errorf("Status = %q, want stale — the real tool is present and below the floor; "+
			"unknown would hide an actionable verdict behind the impostor", got.Status)
	}
	if got.Version != "0.9.0" {
		t.Errorf("Version = %q, want 0.9.0", got.Version)
	}
	if got.ShadowedBy != impostor {
		t.Errorf("ShadowedBy = %q, want %q", got.ShadowedBy, impostor)
	}
}

// The AES-bin boundary: a binary AES installed whose probe fails is AES's own
// claim failing. A working copy later on PATH must not rescue it, or a broken
// AES install would verify against a stranger's binary and state would record
// a success AES never produced.
func TestAESBinProbeFailureIsNeverRescued(t *testing.T) {
	realDir := t.TempDir()
	writeShadowBinary(t, realDir, scriptReal)
	tgt := shadowMachine(t, realDir)
	broken := writeShadowBinary(t, filepath.Join(tgt.AESHome, "bin"), scriptImpostor)

	got := VerifyIn(tgt, shadowTool("1.0"))
	if got.Status != StatusUnknown {
		t.Errorf("Status = %q, want unknown — the AES-installed binary is broken and that is the verdict", got.Status)
	}
	if !got.ProbeFailed {
		t.Errorf("ProbeFailed = false; setup needs it to roll back the broken AES install")
	}
	if got.Path != broken {
		t.Errorf("Path = %q, want %q", got.Path, broken)
	}
	if got.ShadowedBy != "" {
		t.Errorf("ShadowedBy = %q; an AES-bin failure is not shadowing and must not be reported as one", got.ShadowedBy)
	}
}

// The slb boundary: a probe that exits 0 without printing a version means the
// probe or the manifest is wrong, and walking past it would mask exactly the
// defect that shape exists to expose.
func TestExitZeroNoVersionNeverStartsTheWalk(t *testing.T) {
	slbDir := t.TempDir()
	realDir := t.TempDir()
	writeShadowBinary(t, slbDir, scriptSlb)
	writeShadowBinary(t, realDir, scriptReal)
	tgt := shadowMachine(t, slbDir, realDir)

	got := VerifyIn(tgt, shadowTool("1.0"))
	if got.Status != StatusUnknown {
		t.Errorf("Status = %q, want unknown — exit 0 with no version is a broken probe, not a shadow", got.Status)
	}
	if got.ShadowedBy != "" {
		t.Errorf("ShadowedBy = %q; the walk must not start on the slb shape", got.ShadowedBy)
	}
	if got.Version != "" {
		t.Errorf("Version = %q; a version was read from a binary the walk should never have probed", got.Version)
	}
}

// A runtime refusal means the binary IS the tool and the interpreter is too
// old. Walking to another copy would probe the same interpreter and, worse,
// could verify against a copy whose bundle happens to parse — hiding the
// environment fact the refusal exists to report.
func TestRuntimeRefusalNeverStartsTheWalk(t *testing.T) {
	refusalDir := t.TempDir()
	realDir := t.TempDir()
	writeShadowBinary(t, refusalDir, scriptRefusal)
	writeShadowBinary(t, realDir, scriptReal)
	tgt := shadowMachine(t, refusalDir, realDir)

	got := VerifyIn(tgt, shadowTool("1.0"))
	if got.Status != StatusUnknown {
		t.Errorf("Status = %q, want unknown", got.Status)
	}
	if got.ProbeFailed {
		t.Errorf("ProbeFailed = true for a runtime refusal; rolling back cannot fix an interpreter")
	}
	if got.ShadowedBy != "" {
		t.Errorf("ShadowedBy = %q; a refusal is not shadowing", got.ShadowedBy)
	}
}

// With no working copy anywhere, nothing is rescued and nothing is claimed:
// the verdict is the impostor's own failure, and ShadowedBy stays empty
// because shadowing was never proven.
func TestImpostorAloneKeepsTheOriginalVerdict(t *testing.T) {
	impostorDir := t.TempDir()
	writeShadowBinary(t, impostorDir, scriptImpostor)
	tgt := shadowMachine(t, impostorDir)

	got := VerifyIn(tgt, shadowTool("1.0"))
	if got.Status != StatusUnknown {
		t.Errorf("Status = %q, want unknown", got.Status)
	}
	if !got.ProbeFailed {
		t.Errorf("ProbeFailed = false; the only binary present does not run")
	}
	if got.ShadowedBy != "" {
		t.Errorf("ShadowedBy = %q; shadowing is a claim about a second binary, and there is none", got.ShadowedBy)
	}
}

// The walk continues past candidates that do not answer: an exit-0-no-version
// binary between the impostor and the real tool does not stop the rescue, and
// ShadowedBy still names the binary PATH actually resolves — the first one.
func TestWalkContinuesPastNonAnsweringCandidates(t *testing.T) {
	impostorDir := t.TempDir()
	slbDir := t.TempDir()
	realDir := t.TempDir()
	impostor := writeShadowBinary(t, impostorDir, scriptImpostor)
	writeShadowBinary(t, slbDir, scriptSlb)
	real := writeShadowBinary(t, realDir, scriptReal)
	tgt := shadowMachine(t, impostorDir, slbDir, realDir)

	got := VerifyIn(tgt, shadowTool("1.0"))
	if got.Status != StatusOK || got.Path != real {
		t.Errorf("Status = %q Path = %q, want ok at %q", got.Status, got.Path, real)
	}
	if got.ShadowedBy != impostor {
		t.Errorf("ShadowedBy = %q, want %q (the binary PATH resolves first)", got.ShadowedBy, impostor)
	}
}

// With no declared minimum, presence was the only claim — but the version is
// still reported when it can be read, and an impostor's probe failure must
// not leave the tool's version permanently unreadable.
func TestShadowRescueWithoutAFloor(t *testing.T) {
	impostorDir := t.TempDir()
	realDir := t.TempDir()
	writeShadowBinary(t, impostorDir, scriptImpostor)
	writeShadowBinary(t, realDir, scriptReal)
	tgt := shadowMachine(t, impostorDir, realDir)

	got := VerifyIn(tgt, shadowTool(""))
	if got.Status != StatusOK {
		t.Errorf("Status = %q, want ok", got.Status)
	}
	if got.Version != "2.3.4" {
		t.Errorf("Version = %q, want 2.3.4 read from the working binary", got.Version)
	}
	if got.ShadowedBy == "" {
		t.Errorf("ShadowedBy is empty; the impostor still shadows the name in a plain shell")
	}
}

// The rescuing candidate is judged by the same extraction rule as the
// primary probe: a version on stderr answers. A walk that read stdout only
// would step over a working java-shaped binary behind an impostor and keep
// the impostor's verdict.
func TestShadowRescueReadsVersionFromStderr(t *testing.T) {
	impostorDir := t.TempDir()
	realDir := t.TempDir()
	impostor := writeShadowBinary(t, impostorDir, scriptImpostor)
	real := writeShadowBinary(t, realDir, "#!/bin/sh\necho aes-shadow-probe 2.3.4 >&2\n")
	tgt := shadowMachine(t, impostorDir, realDir)

	got := VerifyIn(tgt, shadowTool("1.0"))
	if got.Status != StatusOK {
		t.Errorf("Status = %q, want ok — the working binary answers on stderr", got.Status)
	}
	if got.Version != "2.3.4" || got.Path != real || got.ShadowedBy != impostor {
		t.Errorf("Version = %q Path = %q ShadowedBy = %q, want 2.3.4 at %q shadowed by %q",
			got.Version, got.Path, got.ShadowedBy, real, impostor)
	}
}

// The walk trigger, pinned directly: a timeout (ProbeFailed false) and an
// AES-bin path must both refuse the walk, whatever the other fields say.
func TestShadowWalkWarrantedClassification(t *testing.T) {
	tgt := Target{AESHome: "/home/user/.aes"}
	for _, tc := range []struct {
		name string
		res  Result
		want bool
	}{
		{"host probe failure", Result{Status: StatusUnknown, ProbeFailed: true, Path: "/opt/hatch/bin/vercel"}, true},
		{"aes-bin probe failure", Result{Status: StatusUnknown, ProbeFailed: true, Path: "/home/user/.aes/bin/vercel"}, false},
		{"timeout shape", Result{Status: StatusUnknown, ProbeFailed: false, Path: "/opt/hatch/bin/vercel"}, false},
		{"exit zero no version", Result{Status: StatusUnknown, ProbeFailed: false, Path: "/usr/bin/slb"}, false},
		{"ok", Result{Status: StatusOK, ProbeFailed: false, Path: "/usr/bin/rg"}, false},
		{"no path", Result{Status: StatusUnknown, ProbeFailed: true}, false},
	} {
		if got := shadowWalkWarranted(tgt, tc.res); got != tc.want {
			t.Errorf("%s: shadowWalkWarranted = %v, want %v", tc.name, got, tc.want)
		}
	}
}
