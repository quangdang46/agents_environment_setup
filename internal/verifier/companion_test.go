package verifier

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/quangdang46/agents_environment_setup/internal/manifest"
)

// Companion binaries (issue #43): a provides entry other than the
// primary used to be presence-checked only, so a companion the primary
// shells out to at runtime could be shadowed or broken while verify
// reported ok. A companion with a declared probe is now judged by the
// same rules as the primary — probe, floor, shadowing walk, hard
// boundaries — and the tool's verdict aggregates it.

const (
	companionMain   = "aes-companion-main"
	companionHelper = "aes-companion-helper"
)

func writeNamedBinary(t *testing.T, dir, name, script string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

func versionScript(name, version string) string {
	return "#!/bin/sh\necho " + name + " " + version + "\n"
}

// companionTool declares a primary with a probe and one companion whose
// probe carries the given minimum ("" for no floor, and a nil probe
// when probe is false).
func companionTool(probe bool, companionMin string) *manifest.Tool {
	tool := &manifest.Tool{
		Name: "companionprobe",
		Verify: &manifest.Verify{
			Command: companionMain,
			Version: &manifest.VersionCheck{
				Command: companionMain + " --version",
				Min:     manifest.Floor{Default: "1.0"},
			},
		},
		Provides: []manifest.Provide{{Name: companionMain}, {Name: companionHelper}},
	}
	if probe {
		tool.Provides[1].Version = &manifest.VersionCheck{
			Command: companionHelper + " --version",
			Min:     manifest.Floor{Default: companionMin},
		}
	}
	return tool
}

func companionOf(t *testing.T, res Result) CompanionResult {
	t.Helper()
	if len(res.Companions) != 1 {
		t.Fatalf("Companions = %+v, want exactly the helper", res.Companions)
	}
	return res.Companions[0]
}

// The core of #43: the primary answers its probe, the companion does
// not run at all. Presence alone used to call this ok; the tool the
// user runs would fail the first time the primary shells out.
func TestBrokenCompanionFailsTheTool(t *testing.T) {
	dir := t.TempDir()
	writeNamedBinary(t, dir, companionMain, versionScript(companionMain, "2.0.0"))
	writeNamedBinary(t, dir, companionHelper, scriptImpostor)
	tgt := shadowMachine(t, dir)

	got := VerifyIn(tgt, companionTool(true, ""))
	if got.Status != StatusUnknown {
		t.Errorf("Status = %q, want unknown — the companion does not run, so the tool does not work", got.Status)
	}
	if !got.ProbeFailed {
		t.Errorf("ProbeFailed = false; setup must treat a broken companion as a broken install")
	}
	if got.Version != "2.0.0" {
		t.Errorf("Version = %q, want the primary's 2.0.0 still reported", got.Version)
	}
	c := companionOf(t, got)
	if c.Name != companionHelper || c.Status != StatusUnknown || !c.ProbeFailed {
		t.Errorf("companion = %+v, want helper unknown+probeFailed", c)
	}
	if c.ProbeError == "" {
		t.Errorf("companion ProbeError is empty; the diagnosis needs the helper's probe failure")
	}
}

// A companion shadowed by an impostor is rescued by the same walk the
// primary gets, and the impostor is named on the companion — the
// acceptance shape of #43.
func TestShadowedCompanionRescuesAndIsNamed(t *testing.T) {
	impostorDir := t.TempDir()
	realDir := t.TempDir()
	writeNamedBinary(t, impostorDir, companionMain, versionScript(companionMain, "2.0.0"))
	impostor := writeNamedBinary(t, impostorDir, companionHelper, scriptImpostor)
	real := writeNamedBinary(t, realDir, companionHelper, versionScript(companionHelper, "3.1.0"))
	tgt := shadowMachine(t, impostorDir, realDir)

	got := VerifyIn(tgt, companionTool(true, ""))
	if got.Status != StatusOK {
		t.Errorf("Status = %q, want ok — the real companion answers behind the impostor", got.Status)
	}
	c := companionOf(t, got)
	if c.ShadowedBy != impostor {
		t.Errorf("companion ShadowedBy = %q, want %q", c.ShadowedBy, impostor)
	}
	if c.Path != real || c.Version != "3.1.0" {
		t.Errorf("companion Path/Version = %q/%q, want %q/3.1.0", c.Path, c.Version, real)
	}
	if c.ProbeFailed || got.ProbeFailed {
		t.Errorf("ProbeFailed survived a companion rescue; setup would roll back a working install")
	}
}

// Primary and companion shadowed at once: both walks run, both
// impostors are named, the tool converges.
func TestPrimaryAndCompanionBothRescue(t *testing.T) {
	impostorDir := t.TempDir()
	realDir := t.TempDir()
	mainImpostor := writeNamedBinary(t, impostorDir, companionMain, scriptImpostor)
	helperImpostor := writeNamedBinary(t, impostorDir, companionHelper, scriptImpostor)
	writeNamedBinary(t, realDir, companionMain, versionScript(companionMain, "2.0.0"))
	writeNamedBinary(t, realDir, companionHelper, versionScript(companionHelper, "3.1.0"))
	tgt := shadowMachine(t, impostorDir, realDir)

	got := VerifyIn(tgt, companionTool(true, ""))
	if got.Status != StatusOK {
		t.Errorf("Status = %q, want ok", got.Status)
	}
	if got.ShadowedBy != mainImpostor {
		t.Errorf("ShadowedBy = %q, want %q", got.ShadowedBy, mainImpostor)
	}
	if c := companionOf(t, got); c.ShadowedBy != helperImpostor {
		t.Errorf("companion ShadowedBy = %q, want %q", c.ShadowedBy, helperImpostor)
	}
}

func TestStaleCompanionMakesToolStale(t *testing.T) {
	dir := t.TempDir()
	writeNamedBinary(t, dir, companionMain, versionScript(companionMain, "2.0.0"))
	writeNamedBinary(t, dir, companionHelper, versionScript(companionHelper, "0.5.0"))
	tgt := shadowMachine(t, dir)

	got := VerifyIn(tgt, companionTool(true, "1.0"))
	if got.Status != StatusStale {
		t.Errorf("Status = %q, want stale — the companion is below its declared floor", got.Status)
	}
	if c := companionOf(t, got); c.Status != StatusStale || c.Version != "0.5.0" {
		t.Errorf("companion = %+v, want stale at 0.5.0", c)
	}
}

// The slb shape on a companion: probe exits 0, prints no version. That
// is a broken probe, not a broken binary — unknown with no probe
// failure, which is the shape setup's probe-broken refusal keys on.
func TestCompanionExitZeroNoVersionIsUnknownNotBroken(t *testing.T) {
	dir := t.TempDir()
	writeNamedBinary(t, dir, companionMain, versionScript(companionMain, "2.0.0"))
	writeNamedBinary(t, dir, companionHelper, scriptSlb)
	tgt := shadowMachine(t, dir)

	got := VerifyIn(tgt, companionTool(true, ""))
	if got.Status != StatusUnknown {
		t.Errorf("Status = %q, want unknown", got.Status)
	}
	if got.ProbeFailed {
		t.Errorf("ProbeFailed = true for an exit-0 probe; rolling back cannot fix a probe's wording")
	}
	c := companionOf(t, got)
	if c.Status != StatusUnknown || c.ProbeFailed || c.ProbeError != "" || c.Version != "" {
		t.Errorf("companion = %+v, want clean-probe unknown", c)
	}
}

// A companion with no declared probe stays presence-only — and says
// so, so no consumer mistakes existence for a probe that ran.
func TestPresenceOnlyCompanionReportsPresenceOnly(t *testing.T) {
	dir := t.TempDir()
	writeNamedBinary(t, dir, companionMain, versionScript(companionMain, "2.0.0"))
	helper := writeNamedBinary(t, dir, companionHelper, scriptImpostor)
	tgt := shadowMachine(t, dir)

	got := VerifyIn(tgt, companionTool(false, ""))
	if got.Status != StatusOK {
		t.Errorf("Status = %q, want ok — presence was the only claim for this companion", got.Status)
	}
	c := companionOf(t, got)
	if !c.PresenceOnly {
		t.Errorf("companion PresenceOnly = false; the result must not imply a probe ran")
	}
	if c.Path != helper || c.Status != StatusOK {
		t.Errorf("companion = %+v, want ok at %q", c, helper)
	}
}

// The AES-bin boundary applies per binary: a companion AES installed
// whose probe fails is AES's own claim failing, never rescued by a
// host copy later on PATH.
func TestAESBinCompanionFailureIsNeverRescued(t *testing.T) {
	realDir := t.TempDir()
	writeNamedBinary(t, realDir, companionMain, versionScript(companionMain, "2.0.0"))
	writeNamedBinary(t, realDir, companionHelper, versionScript(companionHelper, "3.1.0"))
	tgt := shadowMachine(t, realDir)
	broken := writeNamedBinary(t, filepath.Join(tgt.AESHome, "bin"), companionHelper, scriptImpostor)

	got := VerifyIn(tgt, companionTool(true, ""))
	if got.Status != StatusUnknown || !got.ProbeFailed {
		t.Errorf("Status/ProbeFailed = %q/%v, want unknown/true — the AES-installed companion is broken", got.Status, got.ProbeFailed)
	}
	c := companionOf(t, got)
	if c.Path != broken || c.ShadowedBy != "" {
		t.Errorf("companion Path/ShadowedBy = %q/%q, want %q and no shadow claim", c.Path, c.ShadowedBy, broken)
	}
}

func TestMissingCompanionIsMissingAndNamed(t *testing.T) {
	dir := t.TempDir()
	writeNamedBinary(t, dir, companionMain, versionScript(companionMain, "2.0.0"))
	tgt := shadowMachine(t, dir)

	got := VerifyIn(tgt, companionTool(true, ""))
	if got.Status != StatusMissing {
		t.Errorf("Status = %q, want missing", got.Status)
	}
	if c := companionOf(t, got); c.Status != StatusMissing {
		t.Errorf("companion Status = %q, want missing — the report must name which binary is gone", c.Status)
	}
	if got.Path == "" {
		t.Errorf("Path is empty; the primary resolved and the report should still say where")
	}
}

// The walk budget (#44): hanging candidates draw from one deadline.
// The first hang consumes it, the rest are reported unread, and the
// walk returns in bounded time instead of one timeout per candidate.
func TestWalkBudgetBoundsHangingCandidates(t *testing.T) {
	hangDir1 := t.TempDir()
	hangDir2 := t.TempDir()
	realDir := t.TempDir()
	resolved := writeShadowBinary(t, t.TempDir(), scriptImpostor)
	hang1 := writeShadowBinary(t, hangDir1, "#!/bin/sh\nexec sleep 5\n")
	hang2 := writeShadowBinary(t, hangDir2, "#!/bin/sh\nexec sleep 5\n")
	real := writeShadowBinary(t, realDir, scriptReal)
	tgt := shadowMachine(t, filepath.Dir(resolved), hangDir1, hangDir2, realDir)

	budget := &walkBudget{deadline: time.Now().Add(400 * time.Millisecond)}
	start := time.Now()
	_, _, ok, unread := walkShadow(context.Background(), tgt, shadowBin+" --version",
		[]string{resolved, hang1, hang2, real}, budget)
	elapsed := time.Since(start)

	if ok {
		t.Errorf("walk rescued through hanging candidates; the budget should have stopped it")
	}
	if elapsed > 2*time.Second {
		t.Errorf("walk took %v; one shared budget must bound it near 400ms, not one timeout per candidate", elapsed)
	}
	if len(unread) != 2 || unread[0] != hang2 || unread[1] != real {
		t.Errorf("unread = %v, want [%s %s] — candidates never probed must be named", unread, hang2, real)
	}
}

// The budget is shared across walks, not per walk: a first walk that
// spends it leaves the second walk nothing to probe with, and the
// second walk reports its candidates unread instead of starting a
// fresh timeout of its own.
func TestWalkBudgetIsSharedAcrossWalks(t *testing.T) {
	hangDir := t.TempDir()
	realDir := t.TempDir()
	resolved := writeShadowBinary(t, t.TempDir(), scriptImpostor)
	hang := writeShadowBinary(t, hangDir, "#!/bin/sh\nexec sleep 5\n")
	real := writeShadowBinary(t, realDir, scriptReal)
	tgt := shadowMachine(t, filepath.Dir(resolved), hangDir, realDir)

	budget := &walkBudget{deadline: time.Now().Add(300 * time.Millisecond)}
	if _, _, ok, _ := walkShadow(context.Background(), tgt, shadowBin+" --version",
		[]string{resolved, hang}, budget); ok {
		t.Fatalf("first walk rescued through a hanging candidate")
	}
	start := time.Now()
	_, _, ok, unread := walkShadow(context.Background(), tgt, shadowBin+" --version",
		[]string{resolved, real}, budget)
	if ok {
		t.Errorf("second walk rescued with a spent budget; each walk must not mint its own timeout")
	}
	if len(unread) != 1 || unread[0] != real {
		t.Errorf("unread = %v, want [%s]", unread, real)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Errorf("second walk took %v with a spent budget; it should report unread immediately", elapsed)
	}
}
