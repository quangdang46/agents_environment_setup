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

// PATH shadowing at the command layer: an unrelated binary owns a tool's
// name earlier on PATH (measured 2026-12-11: /opt/hatch/bin/vercel and
// /opt/hatch/bin/tailscale exit 2 on the version probe). The verifier now
// takes its verdict from the first later binary that answers; these tests
// pin what the commands do with that verdict — setup converges instead of
// rolling back a correct install on every run, verify passes while naming
// the impostor, and doctor reports the shadow as a warning with a remedy.

const (
	shadowImpostorScript = "#!/bin/sh\necho \"error: unexpected argument '--version' found\" >&2\nexit 2\n"
	shadowRealScript     = "#!/bin/sh\necho shadowy 2.3.4\n"
)

func writeShadowScript(t *testing.T, dir, script string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	p := filepath.Join(dir, "shadowy")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

// shadowHarness builds a setup harness whose go strategy reports no
// destination — the apt shape, where binaries land in a system directory
// that is already on PATH and binOnPath has nothing to prepend. That is the
// case binOnPath cannot rescue and the verifier's walk exists for.
func shadowHarness(t *testing.T) (h *setupHarness, impostor, realDir string) {
	t.Helper()
	h = newSetupHarness(t,
		toolSpec{name: "shadowy", category: "utility", provides: "shadowy", minVersion: "1.0.0", isDefault: true},
	)
	impostorDir := t.TempDir()
	realDir = t.TempDir()
	impostor = writeShadowScript(t, impostorDir, shadowImpostorScript)
	h.app.Registry.Register(manifest.StrategyGo, installerFunc{
		dest: "",
		fn: func(context.Context, installer.Action) error {
			return os.WriteFile(filepath.Join(realDir, "shadowy"), []byte(shadowRealScript), 0o755)
		},
	})
	t.Setenv("PATH", impostorDir+string(os.PathListSeparator)+realDir+string(os.PathListSeparator)+"/usr/bin:/bin")
	return h, impostor, realDir
}

// The convergence contract: with an impostor ahead of the install
// destination, setup installs once, verifies the binary it placed, records
// state, and the second run finds the tool present without reinstalling.
// Before the walk, post-install verify probed the impostor, rolled the
// install back, and repeated that on every run — exit 0 was unreachable.
func TestSetupConvergesWhenAnImpostorShadowsTheTool(t *testing.T) {
	h, impostor, realDir := shadowHarness(t)
	calls := 0
	h.app.Registry.Register(manifest.StrategyGo, installerFunc{
		dest: "",
		fn: func(context.Context, installer.Action) error {
			calls++
			return os.WriteFile(filepath.Join(realDir, "shadowy"), []byte(shadowRealScript), 0o755)
		},
	})

	// No --non-interactive: root rebuilds the registry under that flag
	// (root.go), discarding the registered test installer, and the real go
	// installer would run instead. The go strategy needs no privilege
	// prompt, so the plain run exercises the same pipeline.
	code, sum := h.run(t, "--only", "shadowy")
	if code != ExitOK {
		t.Fatalf("first run exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, h.stdout.String(), h.stderr.String())
	}
	if sum == nil || len(sum.Results) != 1 {
		t.Fatalf("summary = %+v, want one result", sum)
	}
	res := sum.Results[0]
	if res.Status != outcomeInstalled {
		t.Errorf("first run status = %q, want installed (error: %q)", res.Status, res.Error)
	}
	if res.Version != "2.3.4" {
		t.Errorf("version = %q, want 2.3.4 read from the installed binary, not the impostor", res.Version)
	}
	joined := strings.Join(res.Warning, "; ")
	if !strings.Contains(joined, impostor) {
		t.Errorf("warnings %q do not name the shadowing binary %s; a converged run that hides the shadow leaves the user running the impostor in a plain shell", joined, impostor)
	}
	if _, ok := h.stateEntries(t)["shadowy"]; !ok {
		t.Errorf("no state entry recorded; state is written only for a tool that verified, so this is the convergence defect seen from the other side")
	}

	code, sum = h.run(t, "--only", "shadowy")
	if code != ExitOK {
		t.Fatalf("second run exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, h.stdout.String(), h.stderr.String())
	}
	if sum == nil || len(sum.Results) != 1 || sum.Results[0].Status != outcomePresent {
		t.Errorf("second run = %+v, want present — a shadowed tool that reinstalls every run has not converged", sum)
	}
	if calls != 1 {
		t.Errorf("installer ran %d times across two runs, want 1", calls)
	}
}

func TestVerifyReportsPathShadowAndStillPasses(t *testing.T) {
	h, impostor, realDir := shadowHarness(t)
	real := writeShadowScript(t, realDir, shadowRealScript)

	h.stdout.Reset()
	h.stderr.Reset()
	if code := h.app.Run([]string{"verify", "--json", "shadowy"}); code != ExitOK {
		t.Fatalf("verify exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, h.stdout.String(), h.stderr.String())
	}
	var payload struct {
		Tools []struct {
			Name       string `json:"name"`
			Status     string `json:"status"`
			Version    string `json:"version"`
			Path       string `json:"path"`
			ShadowedBy string `json:"shadowed_by"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(h.stdout.Bytes(), &payload); err != nil {
		t.Fatalf("unparseable verify output: %v\n%s", err, h.stdout.String())
	}
	if len(payload.Tools) != 1 {
		t.Fatalf("tools = %+v, want one row", payload.Tools)
	}
	row := payload.Tools[0]
	if row.Status != "ok" || row.Version != "2.3.4" || row.Path != real {
		t.Errorf("row = %+v, want ok 2.3.4 at %s", row, real)
	}
	if row.ShadowedBy != impostor {
		t.Errorf("shadowed_by = %q, want %q — a CI consumer must be able to tell a shadowed verify from a clean one", row.ShadowedBy, impostor)
	}
	if !strings.Contains(h.stderr.String(), impostor) {
		t.Errorf("stderr does not name the shadowing binary:\n%s", h.stderr.String())
	}
}

func TestDoctorReportsPathShadowingAsWarning(t *testing.T) {
	h, impostor, realDir := shadowHarness(t)
	real := writeShadowScript(t, realDir, shadowRealScript)

	h.stdout.Reset()
	h.stderr.Reset()
	// A warning, not an error: the AES environment works, and doctor exits 0
	// on a healthy machine. The finding exists so the user learns their
	// plain shell runs a different program than the one aes verified.
	if code := h.app.Run([]string{"doctor", "--json"}); code != ExitOK {
		t.Errorf("doctor exit = %d, want 0 for a warning\nstdout:\n%s\nstderr:\n%s", code, h.stdout.String(), h.stderr.String())
	}
	out := h.stdout.String()
	if !strings.Contains(out, `"kind": "path-shadowed"`) {
		t.Errorf("doctor did not report a path shadow:\n%s", out)
	}
	if !strings.Contains(out, impostor) || !strings.Contains(out, real) {
		t.Errorf("finding must name both binaries (impostor %s, real %s):\n%s", impostor, real, out)
	}
	if !strings.Contains(out, "move") && !strings.Contains(out, "remove") {
		t.Errorf("finding carries no remedy:\n%s", out)
	}
	if strings.Contains(out, "aes setup --force") && strings.Contains(out, "path-shadowed") {
		// --force is the drift remedy; suggesting it for a shadow sends the
		// user to reinstall a tool that is already correct.
		for _, line := range strings.Split(out, "\n") {
			if strings.Contains(line, "path-shadowed") && strings.Contains(line, "--force") {
				t.Errorf("path-shadow finding suggests --force, which cannot fix PATH order: %s", line)
			}
		}
	}
}

// binOnPath must mirror env.sh's guarded PATH entries: a destination
// directory already on PATH keeps its position. Unconditional prepending
// reconstructed a resolution order no shell sees and masked real shadowing
// (doctor resolved /usr/bin/tailscale ahead of /opt/hatch/bin/tailscale
// because the npm destination /usr/bin had been moved to the front).
func TestWithBinOnPathLeavesPresentDirectoriesInPlace(t *testing.T) {
	t.Setenv("PATH", "/opt/hatch/bin:/usr/bin:/bin")
	restore := withBinOnPath("/usr/bin")
	if got := os.Getenv("PATH"); got != "/opt/hatch/bin:/usr/bin:/bin" {
		t.Errorf("PATH = %q; a directory already on PATH must not move", got)
	}
	restore()

	restore = withBinOnPath("/home/user/go/bin")
	if got := os.Getenv("PATH"); got != "/home/user/go/bin:/opt/hatch/bin:/usr/bin:/bin" {
		t.Errorf("PATH = %q; an absent directory must be prepended so verify can find its binaries", got)
	}
	restore()
	if got := os.Getenv("PATH"); got != "/opt/hatch/bin:/usr/bin:/bin" {
		t.Errorf("PATH after restore = %q, want the original", got)
	}
}

// The negative control: the same machine without the impostor produces no
// path-shadow finding. A doctor that always says "shadowed" would pass the
// test above.
func TestDoctorIsQuietWithoutPathShadow(t *testing.T) {
	h, _, realDir := shadowHarness(t)
	writeShadowScript(t, realDir, shadowRealScript)
	t.Setenv("PATH", realDir+string(os.PathListSeparator)+"/usr/bin:/bin")

	h.stdout.Reset()
	h.stderr.Reset()
	h.app.Run([]string{"doctor", "--json"})
	if strings.Contains(h.stdout.String(), "path-shadowed") {
		t.Errorf("doctor reported a path shadow where PATH resolves the real binary first:\n%s", h.stdout.String())
	}
}
