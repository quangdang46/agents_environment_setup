package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quangdang46/agents_environment_setup/internal/installer"
	"github.com/quangdang46/agents_environment_setup/internal/manifest"
)

// Companion binaries at the command layer (#43): a provides entry with
// its own probe is verified like the primary, and the commands must
// surface WHICH binary decided the verdict — in verify JSON, in
// doctor findings, and in setup's failure wording. A companion that
// does not run is a broken install, not a footnote to a working
// primary.

const (
	companionHelperName = "shadowy-helper"
	companionRealScript = "#!/bin/sh\necho shadowy-helper 3.1.0\n"
	companionSlbScript  = "#!/bin/sh\necho \"Error: unknown flag: --version\"\nexit 0\n"
)

func writeCompanionScript(t *testing.T, dir, script string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	p := filepath.Join(dir, companionHelperName)
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

// companionHarness mirrors shadowHarness for a tool with a probed
// companion: the go strategy reports no destination, binaries land in
// realDir on PATH, and an impostor directory can be placed ahead of
// it. The installer writes both binaries unless overridden.
func companionHarness(t *testing.T) (h *setupHarness, impostorDir, realDir string) {
	t.Helper()
	h = newSetupHarness(t,
		toolSpec{name: "shadowy", category: "utility", provides: "shadowy", minVersion: "1.0.0", isDefault: true,
			companion: companionHelperName},
	)
	impostorDir = t.TempDir()
	realDir = t.TempDir()
	h.app.Registry.Register(manifest.StrategyGo, installerFunc{
		dest: "",
		fn: func(context.Context, installer.Action) error {
			if err := os.WriteFile(filepath.Join(realDir, "shadowy"), []byte(shadowRealScript), 0o755); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(realDir, companionHelperName), []byte(companionRealScript), 0o755)
		},
	})
	t.Setenv("PATH", impostorDir+string(os.PathListSeparator)+realDir+string(os.PathListSeparator)+"/usr/bin:/bin")
	return h, impostorDir, realDir
}

func TestVerifyReportsShadowedCompanion(t *testing.T) {
	h, impostorDir, realDir := companionHarness(t)
	writeShadowScript(t, realDir, shadowRealScript)
	impostor := writeCompanionScript(t, impostorDir, shadowImpostorScript)
	real := writeCompanionScript(t, realDir, companionRealScript)

	h.stdout.Reset()
	h.stderr.Reset()
	if code := h.app.Run([]string{"verify", "--json", "shadowy"}); code != ExitOK {
		t.Fatalf("verify exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, h.stdout.String(), h.stderr.String())
	}
	var payload struct {
		Tools []struct {
			Name       string `json:"name"`
			Status     string `json:"status"`
			Companions []struct {
				Name       string `json:"name"`
				Status     string `json:"status"`
				Version    string `json:"version"`
				Path       string `json:"path"`
				ShadowedBy string `json:"shadowed_by"`
			} `json:"companions"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(h.stdout.Bytes(), &payload); err != nil {
		t.Fatalf("unparseable verify output: %v\n%s", err, h.stdout.String())
	}
	if len(payload.Tools) != 1 || len(payload.Tools[0].Companions) != 1 {
		t.Fatalf("tools = %+v, want one row with one companion", payload.Tools)
	}
	row := payload.Tools[0]
	if row.Status != "ok" {
		t.Errorf("status = %q, want ok — the real companion answers behind the impostor", row.Status)
	}
	c := row.Companions[0]
	if c.Name != companionHelperName || c.ShadowedBy != impostor || c.Path != real || c.Version != "3.1.0" {
		t.Errorf("companion = %+v, want helper 3.1.0 at %s shadowed by %s", c, real, impostor)
	}
	if !strings.Contains(h.stderr.String(), impostor) || !strings.Contains(h.stderr.String(), "companion "+companionHelperName) {
		t.Errorf("stderr does not name the companion's shadowing binary:\n%s", h.stderr.String())
	}
}

func TestDoctorReportsBrokenCompanionAsUnknown(t *testing.T) {
	h, impostorDir, realDir := companionHarness(t)
	writeShadowScript(t, realDir, shadowRealScript)
	writeCompanionScript(t, impostorDir, shadowImpostorScript)
	// No real companion anywhere: the helper does not run.

	h.stdout.Reset()
	h.stderr.Reset()
	h.app.Run([]string{"doctor", "--json"})
	out := h.stdout.String()
	if !strings.Contains(out, "companion "+companionHelperName) {
		t.Errorf("doctor did not name the broken companion:\n%s", out)
	}
	if !strings.Contains(out, `"kind": "unknown"`) {
		t.Errorf("doctor did not report the companion as unknown:\n%s", out)
	}
	// The primary read fine; a primary-flavoured unknown finding would
	// send the reader to probe the wrong binary.
	if strings.Contains(out, "declares a minimum but its version could not be read") {
		t.Errorf("doctor blamed the primary's version for a companion failure:\n%s", out)
	}
}

// Setup converges with a shadowed companion exactly as with a
// shadowed primary: install once, verify the binaries it placed,
// record state, second run present — with the companion's impostor
// named in the warning.
func TestSetupConvergesWithShadowedCompanion(t *testing.T) {
	h, impostorDir, realDir := companionHarness(t)
	impostor := writeCompanionScript(t, impostorDir, shadowImpostorScript)
	calls := 0
	h.app.Registry.Register(manifest.StrategyGo, installerFunc{
		dest: "",
		fn: func(context.Context, installer.Action) error {
			calls++
			if err := os.WriteFile(filepath.Join(realDir, "shadowy"), []byte(shadowRealScript), 0o755); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(realDir, companionHelperName), []byte(companionRealScript), 0o755)
		},
	})

	code, sum := h.run(t, "--only", "shadowy")
	if code != ExitOK {
		t.Fatalf("first run exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, h.stdout.String(), h.stderr.String())
	}
	res := sum.Results[0]
	if res.Status != outcomeInstalled {
		t.Errorf("first run status = %q, want installed (error: %q)", res.Status, res.Error)
	}
	joined := strings.Join(res.Warning, "; ")
	if !strings.Contains(joined, impostor) || !strings.Contains(joined, "companion "+companionHelperName) {
		t.Errorf("warnings %q do not name the companion's shadowing binary %s", joined, impostor)
	}
	if _, ok := h.stateEntries(t)["shadowy"]; !ok {
		t.Errorf("no state entry recorded for a converged companion-shadowed install")
	}

	code, sum = h.run(t, "--only", "shadowy")
	if code != ExitOK || sum.Results[0].Status != outcomePresent {
		t.Errorf("second run exit/status = %d/%q, want 0/present", code, sum.Results[0].Status)
	}
	if calls != 1 {
		t.Errorf("installer ran %d times across two runs, want 1", calls)
	}
}

// A companion that does not run after install fails the tool, names
// itself in the error, and records no state — the primary answering
// its probe must not paper over it.
func TestSetupFailsWhenCompanionDoesNotRun(t *testing.T) {
	h, _, realDir := companionHarness(t)
	h.app.Registry.Register(manifest.StrategyGo, installerFunc{
		dest: "",
		fn: func(context.Context, installer.Action) error {
			if err := os.WriteFile(filepath.Join(realDir, "shadowy"), []byte(shadowRealScript), 0o755); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(realDir, companionHelperName), []byte(shadowImpostorScript), 0o755)
		},
	})

	code, sum := h.run(t, "--only", "shadowy")
	if code == ExitOK {
		t.Fatalf("setup exit = 0 with a companion that does not run\nstdout:\n%s", h.stdout.String())
	}
	res := sum.Results[0]
	if res.Status != outcomeFailed {
		t.Errorf("status = %q, want failed", res.Status)
	}
	if !strings.Contains(res.Error, "companion "+companionHelperName) {
		t.Errorf("error %q does not name the companion that does not run", res.Error)
	}
	if _, ok := h.stateEntries(t)["shadowy"]; ok {
		t.Errorf("state recorded for a tool whose companion does not run")
	}
}

// The M9 loop, companion edition: a companion whose probe exits 0
// without printing a version is a broken probe, and reinstalling the
// same companion cannot fix it. The second run must refuse with
// ProbeBroken instead of reinstalling forever.
func TestSetupRefusesProbeBrokenCompanionLoop(t *testing.T) {
	h, _, _ := companionHarness(t)
	aesBin := filepath.Join(h.home, "bin")
	calls := 0
	h.app.Registry.Register(manifest.StrategyGo, installerFunc{
		dest: aesBin,
		fn: func(context.Context, installer.Action) error {
			calls++
			if err := os.MkdirAll(aesBin, 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(aesBin, "shadowy"), []byte(shadowRealScript), 0o755); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(aesBin, companionHelperName), []byte(companionSlbScript), 0o755)
		},
	})
	// The AES bin directory must be searchable for the companion to
	// resolve there; the verifier also checks it directly.
	t.Setenv("PATH", aesBin+string(os.PathListSeparator)+"/usr/bin:/bin")

	code, _ := h.run(t, "--only", "shadowy")
	if code == ExitOK {
		t.Fatalf("first run exit = 0 with a probe-broken companion")
	}
	code, sum := h.run(t, "--only", "shadowy")
	if code == ExitOK {
		t.Fatalf("second run exit = 0 with a probe-broken companion")
	}
	res := sum.Results[0]
	if res.Status != outcomeFailed {
		t.Errorf("second run status = %q, want failed", res.Status)
	}
	if !strings.Contains(res.Error, "companion binary "+companionHelperName) ||
		!strings.Contains(res.Error, companionHelperName+" --version") ||
		!strings.Contains(res.Error, "reinstalling cannot fix it") {
		t.Errorf("error %q must name the probe-broken companion, its probe, and why reinstalling cannot fix it", res.Error)
	}
	if calls != 1 {
		t.Errorf("installer ran %d times, want 1 — reinstalling cannot fix a probe's wording", calls)
	}
}
