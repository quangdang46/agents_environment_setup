package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"time"

	"github.com/quangdang46/agents_environment_setup/internal/exec"
	"github.com/quangdang46/agents_environment_setup/internal/installer"
	"github.com/quangdang46/agents_environment_setup/internal/manifest"
	"github.com/quangdang46/agents_environment_setup/internal/platform"
	"github.com/quangdang46/agents_environment_setup/internal/state"
)

// setupHarness runs `aes setup` against a temporary catalog with an injected
// installer, so no test installs anything real.
type setupHarness struct {
	app    *App
	stdout *bytes.Buffer
	stderr *bytes.Buffer
	home   string

	// binDir is prepended to PATH. A recording installer writes a real
	// executable there, which is what lets the post-install verify pass for
	// real rather than being stubbed — verify is the ground truth and a
	// stubbed one would test nothing.
	binDir string

	mu    sync.Mutex
	calls []string
	// installErr, when set, makes every install fail with it.
	installErr error
	// privErr, when set, makes every install return a PrivilegeError.
	privErr error
	// breakInstall makes the next install write a binary that exits non-zero
	// on --version: the thing an ecosystem installer can leave behind, and the
	// only failure the rollback exists to repair.
	breakInstall bool
	// installVersion is what a non-broken install writes. Empty means the
	// default 9.9.9; a lower one produces a tool that is present but below the
	// declared minimum, which is the OTHER wrong answer a rollback must not
	// treat as broken.
	installVersion string
	// noBinaryTools are the tools whose install succeeds without writing a
	// binary, which is what a cask installing an app bundle looks like from
	// aes's side. Keyed by tool name so a spec's choice cannot leak into
	// another tool in the same catalog.
	noBinaryTools map[string]bool
	// installHook, when set, runs inside install before the binary is
	// written: the seam for a test that needs the machine to change
	// mid-install (a state file that becomes unwritable, say).
	installHook func(tool string)
}

// toolSpec describes one catalog entry.
type toolSpec struct {
	name     string
	category string
	// provides is the binary verify looks for. A value that does not resolve
	// makes the tool an install candidate; a real one makes it already
	// present.
	provides string
	// minVersion, when set, makes the tool stale if its version is lower.
	minVersion string
	// isDefault marks the tool `default: true`, which is the catalog's way of
	// saying "installed when no tool is named".
	isDefault bool
	// testedOn, when set, emits `tested: true` with this single
	// tested_on entry — the proven-elsewhere shape the resolver
	// skips on hosts the entry does not name.
	testedOn string
	// testedFalse emits `tested: false` explicitly.
	testedFalse bool
	// strategyName overrides the install strategy, defaulting to go.
	strategyName string
	// noBinary makes the recording installer succeed WITHOUT writing the
	// binary into binDir, which is what a cask that installs an app bundle
	// looks like from aes's side: the strategy works, nothing lands on PATH.
	// Without this the link tests would pass for the wrong reason — the
	// installer would have put a binary there and the link would be idle.
	noBinary bool
	// linkTarget, when set, is an absolute path the target declares in
	// `links:` under the tool's own name. The file is created by the harness,
	// like an app bundle some other installer placed.
	linkTarget string
	// deps names tools this one depends on, emitted as `dependencies:`.
	deps []string
	// companion, when set, declares a second provides entry with its
	// own version probe (companionMin is its floor, "" for none). The
	// recording installer does not write it; tests place companion
	// binaries themselves, like the shadowing fixtures do.
	companion    string
	companionMin string
}

func newSetupHarness(t *testing.T, specs ...toolSpec) *setupHarness {
	t.Helper()

	tmp := t.TempDir()
	catRoot := filepath.Join(tmp, "catalog")
	binDir := filepath.Join(tmp, "bin")
	for _, d := range []string{catRoot, binDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	for _, s := range specs {
		// The installer creates a binary named after whatever `provides`
		// names, because that is what Verify looks for. Defaulting to the
		// tool name keeps the two in step.
		if s.provides == "" {
			s.provides = s.name
		}
		dir := filepath.Join(catRoot, s.category, s.name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		verify := ""
		if s.minVersion != "" {
			// verify.command is a BARE BINARY, resolved with LookPath — the
			// arguments belong in verify.version.command. This fixture wrote
			// "tool --version" into the command field, which can never resolve,
			// so every test that set minVersion would have reported the tool
			// missing. Nothing used this path, which is why it went unnoticed.
			verify = "verify:\n  command: " + s.provides +
				"\n  version:\n    command: " + s.provides +
				" --version\n    min: \"" + s.minVersion + "\"\n"
		}
		provides := "provides: [" + s.provides + "]\n"
		if s.companion != "" {
			provides = "provides:\n  - " + s.provides + "\n  - name: " + s.companion +
				"\n    version:\n      command: " + s.companion + " --version\n"
			if s.companionMin != "" {
				provides += "      min: \"" + s.companionMin + "\"\n"
			}
		}
		content := "name: " + s.name + "\ndescription: fixture " + s.name + "\ncategory: " + s.category +
			"\n" + provides + verify
		if len(s.deps) > 0 {
			content += "dependencies: [" + strings.Join(s.deps, ", ") + "]\n"
		}
		if s.isDefault {
			content += "default: true\n"
		}
		if s.testedOn != "" {
			content += "tested: true\ntested_on:\n  - " + s.testedOn + "\n"
		}
		if s.testedFalse {
			content += "tested: false\n"
		}
		if s.linkTarget != "" {
			// Declared on BOTH platforms, because the harness must assert the
			// same thing wherever the suite runs: a darwin-only declaration
			// would make the test pass vacuously on the linux CI runners.
			content += "install:\n  darwin:\n    strategy: go\n    go_package: example.com/" + s.name + "@v1.0.0\n" +
				"    links:\n      " + s.provides + ": " + s.linkTarget + "\n" +
				"  linux:\n    strategy: go\n    go_package: example.com/" + s.name + "@v1.0.0\n" +
				"    links:\n      " + s.provides + ": " + s.linkTarget + "\n"
		} else if s.strategyName == manifest.StrategyNPM {
			content += "install:\n  darwin:\n    strategy: npm\n    npm_package: " + s.name + "@1.0.0\n" +
				"  linux:\n    strategy: npm\n    npm_package: " + s.name + "@1.0.0\n"
		} else {
			content += "install:\n  darwin:\n    strategy: go\n    go_package: example.com/" + s.name + "@v1.0.0\n" +
				"  linux:\n    strategy: go\n    go_package: example.com/" + s.name + "@v1.0.0\n"
		}
		if err := os.WriteFile(filepath.Join(dir, "tool.yaml"), []byte(content), 0o644); err != nil {
			t.Fatalf("write tool.yaml: %v", err)
		}
	}

	h := &setupHarness{
		stdout:        &bytes.Buffer{},
		stderr:        &bytes.Buffer{},
		home:          filepath.Join(tmp, ".aes"),
		binDir:        binDir,
		noBinaryTools: map[string]bool{},
	}
	for _, s := range specs {
		if s.noBinary {
			h.noBinaryTools[s.name] = true
		}
	}
	h.app = &App{
		In:   strings.NewReader(""),
		Out:  h.stdout,
		Err:  h.stderr,
		Home: h.home,
		// Constructed, not detected, so the suite asserts the same
		// thing on every runner: the fixtures declare both platforms,
		// and a detected host would let the darwin and linux legs
		// silently test different resolutions.
		Host:        &platform.Host{OS: platform.OSLinux, Arch: platform.ArchAMD64, Manager: platform.ManagerApt},
		CatalogRoot: catRoot,
		IsTTY:       func() bool { return false },
	}
	h.app.Registry = installer.NewRegistry(filepath.Join(h.app.Home, "bin"))

	// The recording installer replaces the go strategy. Recording the
	// strategy is how "install runs the resolved strategy" is asserted: a
	// switch on the tool name would show up here as the wrong name.
	h.app.Registry.Register(manifest.StrategyGo, installerFunc{fn: h.install, dest: binDir})

	// Point HOME and SHELL at the temp tree. `aes setup` links the user's
	// shell rc, and shellRCPath resolves through $HOME and $SHELL — so
	// without this every setup test appended a block to the DEVELOPER'S real
	// ~/.zshrc, pointing at a /tmp directory that no longer exists. It was
	// invisible because the file keeps working: the guard means a missing
	// env.sh is a no-op, and a broken PATH line is not an error a test looks
	// for. Found by a test writing to the real file, not by reading this
	// code — which is the argument for the guard above existing.
	t.Setenv("HOME", tmp)
	t.Setenv("SHELL", "/bin/bash")

	return h
}

// installerFunc adapts a func to installer.Installer, and reports a
// destination the way the real Ecosystem installer does.
//
// The destination is not decoration: `aes` resolves an action's binary path
// through it, and the rollback path retains that path's predecessor. A fake
// that omitted Destiner would make the whole mechanism untestable — it would
// look like rollback was never wired up, when in fact the fixture had nowhere
// to put a binary.
type installerFunc struct {
	fn   func(ctx context.Context, a installer.Action) error
	dest string
}

func (f installerFunc) Install(ctx context.Context, a installer.Action) error { return f.fn(ctx, a) }
func (f installerFunc) Destination(context.Context) string                    { return f.dest }

// install records the call and, unless told otherwise, makes the tool's
// binary appear by writing an executable into binDir.
func (h *setupHarness) install(ctx context.Context, a installer.Action) error {
	h.mu.Lock()
	h.calls = append(h.calls, a.Tool)
	privErr, installErr := h.privErr, h.installErr
	h.mu.Unlock()

	if privErr != nil {
		return privErr
	}
	if installErr != nil {
		return installErr
	}
	if h.installHook != nil {
		h.installHook(a.Tool)
	}
	// A real executable, so the post-install Verify genuinely passes.
	// The filename is the action's Name — the manifest's own spelling
	// of the binary (installNameOf) — not the tool name: a fixture
	// whose provides differs from its name (a tool called npm whose
	// binary must not collide with the host's) installs under the
	// name verify will look for, exactly as a real installer does.
	binName := a.Name
	if binName == "" {
		binName = a.Tool
	}
	bin := filepath.Join(h.binDir, binName)
	h.mu.Lock()
	broken := h.breakInstall
	h.breakInstall = false
	skip := h.noBinaryTools[a.Tool]
	h.mu.Unlock()
	if skip {
		// The strategy succeeded and left nothing on PATH, which is what a
		// cask installing an app bundle does. The declared link is the only
		// way verify can find this tool.
		return nil
	}
	if broken {
		return os.WriteFile(bin, []byte("#!/bin/sh\nexit 1\n"), 0o755)
	}
	version := "9.9.9"
	if h.installVersion != "" {
		version = h.installVersion
	}
	return os.WriteFile(bin, []byte("#!/bin/sh\necho "+a.Tool+" "+version+"\n"), 0o755)
}

func (h *setupHarness) invocations() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.calls...)
}

// run executes aes setup and returns the exit code and parsed summary.
func (h *setupHarness) run(t *testing.T, args ...string) (int, *summaryOutput) {
	t.Helper()
	// Reset the captured streams: a second run in the same test would
	// otherwise append its JSON to the first, and Unmarshal would fail on
	// the combined stream.
	h.stdout.Reset()
	h.stderr.Reset()
	// PATH must contain binDir so verify sees what install produced.
	t.Setenv("PATH", h.binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	full := append([]string{"setup", "--json"}, args...)
	code := h.app.Run(full)
	var sum summaryOutput
	if err := json.Unmarshal(h.stdout.Bytes(), &sum); err != nil {
		return code, nil
	}
	return code, &sum
}

func (h *setupHarness) summaryText() string { return h.stdout.String() }

// timeoutAfterSeconds keeps the no-block test from hanging the suite.
func timeoutAfterSeconds(n int) <-chan time.Time { return time.After(time.Duration(n) * time.Second) }

// stateEntries reads the state file the run wrote.
func (h *setupHarness) stateEntries(t *testing.T) map[string]state.Installed {
	t.Helper()
	store, err := state.Open(filepath.Join(h.home, "state.json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		t.Fatalf("open state: %v", err)
	}
	return store.Installed()
}

// treeSnapshot lists a tree with sizes, so any filesystem change shows.
// Named distinctly from root_test.go's snapshot; same job, different harness.
func treeSnapshot(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		b.WriteString(rel + " " + itoa(info.Size()) + "\n")
		return nil
	})
	return b.String()
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// ---------------------------------------------------------------- assertions

// Naming no tool means "the defaults": `aes setup` with no flags resolves the
// catalog's `default: true` tools, which is the North Star. The catalog
// decides this, and a tool the manifest marks default must be installed
// without being asked for by name.
func TestSetupWithNoFlagsInstallsTheCatalogDefaults(t *testing.T) {
	h := newSetupHarness(t,
		toolSpec{name: "wanted", category: "utility", provides: "wanted", isDefault: true},
		toolSpec{name: "optin", category: "utility", provides: "optin"},
	)

	code, sum := h.run(t, "--dry-run")
	if code != ExitOK {
		t.Fatalf("exit = %d, want 0\n%s", code, h.stderr.String())
	}
	if sum == nil {
		t.Fatalf("no summary emitted:\n%s", h.stdout.String())
	}
	var names []string
	for _, r := range sum.Results {
		names = append(names, r.Name)
	}
	sort.Strings(names)
	if len(names) != 1 || names[0] != "wanted" {
		t.Errorf("resolved %v, want [wanted]", names)
	}
}

// Assertion 2: `setup --dry-run` prints actions and changes NO file. The
// snapshot covers the whole ~/.aes tree, not just state.json — an earlier
// version of this idea only checked state and would have missed env.sh.
func TestSetupDryRunChangesNothing(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "demo", category: "utility", provides: "demo"})

	before := treeSnapshot(t, filepath.Dir(h.home))
	code, sum := h.run(t, "--only", "demo", "--dry-run")
	if code != ExitOK {
		t.Fatalf("exit = %d, want 0\n%s", code, h.summaryText())
	}
	if !sum.DryRun {
		t.Error("summary does not report dry-run")
	}
	after := treeSnapshot(t, filepath.Dir(h.home))
	if before != after {
		t.Errorf("--dry-run changed the filesystem:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if calls := h.invocations(); len(calls) != 0 {
		t.Errorf("installer ran %v during a dry run", calls)
	}
}

// D-1 (retest round 3): a dry run's probes are ordinary commands, and an
// ordinary command may write cache/state directories into HOME on mere
// invocation — `vault version` creates ~/.cache/snowflake, which is the
// one change retest round 3 measured in an otherwise untouched HOME. The
// fixture binary reproduces that shape: its version probe creates
// $HOME/.cache/snowflake before printing. A dry run must leave the whole
// HOME tree identical, empty directories included, while still reporting
// the tool present — purity bought by not probing would be a plan that
// lies about the machine.
func TestSetupDryRunProbeWritesStayOutOfHome(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "cachey", category: "utility", provides: "cachey", minVersion: "1.0"})
	script := "#!/bin/sh\nmkdir -p \"$HOME/.cache/snowflake\"\necho \"cachey 1.0.0\"\n"
	if err := os.WriteFile(filepath.Join(h.binDir, "cachey"), []byte(script), 0o755); err != nil {
		t.Fatalf("write fixture binary: %v", err)
	}

	before := treeSnapshot(t, filepath.Dir(h.home))
	code, sum := h.run(t, "--only", "cachey", "--dry-run")
	if code != ExitOK {
		t.Fatalf("exit = %d, want 0\n%s", code, h.summaryText())
	}
	if sum == nil || len(sum.Results) != 1 || sum.Results[0].Status != "present" {
		t.Fatalf("dry-run did not probe cachey as present: %+v", sum)
	}
	after := treeSnapshot(t, filepath.Dir(h.home))
	if before != after {
		t.Errorf("--dry-run probe changed HOME:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(h.home), ".cache", "snowflake")); !os.IsNotExist(err) {
		t.Errorf("probe cache directory reached HOME (stat err = %v)", err)
	}
}

// Assertions 3 and 4: the resolved strategy is the one that runs, and a
// passing verify is what writes state.
func TestSetupInstallsAndRecords(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "demo", category: "utility", provides: "demo"})

	code, sum := h.run(t, "--only", "demo")
	if code != ExitOK {
		t.Fatalf("exit = %d, want 0\n%s", code, h.stderr.String())
	}
	if calls := h.invocations(); len(calls) != 1 || calls[0] != "demo" {
		t.Errorf("installer calls = %v, want [demo] — the resolved strategy must be the one that runs", calls)
	}
	if sum.Installed != 1 {
		t.Errorf("Installed = %d, want 1", sum.Installed)
	}
	// State is written only because verify passed.
	entries := h.stateEntries(t)
	if _, ok := entries["demo"]; !ok {
		t.Errorf("state has no entry for demo: %+v", entries)
	}
	if got := entries["demo"].Strategy; got != manifest.StrategyGo {
		t.Errorf("state strategy = %q, want %q", got, manifest.StrategyGo)
	}
}

// Assertion 5: idempotence. A second run must call the installer zero times —
// this is the resume property the whole design turns on.
func TestSetupIsIdempotent(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "demo", category: "utility", provides: "demo"})

	if code, _ := h.run(t, "--only", "demo"); code != ExitOK {
		t.Fatalf("first run: exit %d\n%s", code, h.stderr.String())
	}
	if calls := h.invocations(); len(calls) != 1 {
		t.Fatalf("first run made %d install calls, want 1", len(calls))
	}

	code, sum := h.run(t, "--only", "demo")
	if code != ExitOK {
		t.Fatalf("second run: exit %d\n%s", code, h.stderr.String())
	}
	// The load-bearing assertion.
	if calls := h.invocations(); len(calls) != 1 {
		t.Errorf("second run made %d install calls, want 0 more (total %v) — a re-run must resume, not restart", len(calls)-1, calls)
	}
	if sum.Installed != 0 {
		t.Errorf("second run reported %d installs, want 0", sum.Installed)
	}
	if sum.Present != 1 {
		t.Errorf("second run reported %d present, want 1", sum.Present)
	}
}

// Assertion 7: a corrupt manifest aborts with exit 3 and the installer is
// never called. A partial run here would install an arbitrary subset.
func TestCorruptManifestAbortsBeforeInstalling(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "demo", category: "utility", provides: "demo"})

	bad := filepath.Join(h.app.CatalogRoot, "utility", "broken", "tool.yaml")
	if err := os.MkdirAll(filepath.Dir(bad), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(bad, []byte("name: broken\ndescription: no install\nprovides: [broken]\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	code, _ := h.run(t, "--only", "demo")
	if code != ExitInvalidCatalog {
		t.Errorf("exit = %d, want %d for an invalid manifest", code, ExitInvalidCatalog)
	}
	if calls := h.invocations(); len(calls) != 0 {
		t.Errorf("installer ran %v despite an invalid catalog", calls)
	}
}

// Assertion 10: a tool that installs but does not verify gets NO state entry
// and is reported as failed. A state entry claiming success is exactly the
// drift doctor exists to clean up.
func TestInstallWithoutVerifyWritesNoState(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "ghost", category: "utility", provides: "ghost"})

	// The installer "succeeds" but writes nothing, so verify still fails.
	h.mu.Lock()
	h.installErr = nil
	h.mu.Unlock()
	h.app.Registry.Register(manifest.StrategyGo, installerFunc{
		fn: func(context.Context, installer.Action) error {
			h.mu.Lock()
			h.calls = append(h.calls, "ghost")
			h.mu.Unlock()
			return nil // claims success, installs nothing
		},
		dest: h.binDir,
	})

	code, sum := h.run(t, "--only", "ghost")
	if code != ExitVerifyFailed {
		t.Errorf("exit = %d, want %d", code, ExitVerifyFailed)
	}
	if sum.Failed != 1 {
		t.Errorf("Failed = %d, want 1", sum.Failed)
	}
	if entries := h.stateEntries(t); len(entries) != 0 {
		t.Errorf("state written for a tool that did not verify: %+v", entries)
	}
}

// Assertion 11: failure containment. One tool failing must not stop the rest.
func TestFailureIsContained(t *testing.T) {
	h := newSetupHarness(t,
		toolSpec{name: "good", category: "utility", provides: "good"},
		toolSpec{name: "bad", category: "utility", provides: "bad"},
	)

	h.app.Registry.Register(manifest.StrategyGo, installerFunc{
		fn: func(ctx context.Context, a installer.Action) error {
			h.mu.Lock()
			h.calls = append(h.calls, a.Tool)
			h.mu.Unlock()
			if a.Tool == "bad" {
				return errors.New("network unreachable")
			}
			return os.WriteFile(filepath.Join(h.binDir, a.Tool), []byte("#!/bin/sh\necho "+a.Tool+" 9.9.9\n"), 0o755)
		},
		dest: h.binDir,
	})

	code, sum := h.run(t, "--only", "good", "--only", "bad")
	if code != ExitVerifyFailed {
		t.Errorf("exit = %d, want %d", code, ExitVerifyFailed)
	}
	// The whole point: the healthy tool still installed.
	if sum.Installed != 1 {
		t.Errorf("Installed = %d, want 1 (a failing tool must not abort the run)", sum.Installed)
	}
	if sum.Failed != 1 {
		t.Errorf("Failed = %d, want 1", sum.Failed)
	}
	entries := h.stateEntries(t)
	if _, ok := entries["good"]; !ok {
		t.Errorf("the healthy tool has no state entry: %+v", entries)
	}
	if _, ok := entries["bad"]; ok {
		t.Error("the failed tool has a state entry")
	}
}

// Assertions 9 and 12: a privilege-requiring install reports a manual step
// and exits 5, naming the exact command. The command must be printed rather
// than merely described.
func TestPrivilegeStepIsReported(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "apt-tool", category: "utility", provides: "apt-tool"})

	h.app.Registry.Register(manifest.StrategyGo, installerFunc{
		fn: func(context.Context, installer.Action) error {
			return &exec.PrivilegeError{Command: "sudo apt-get install -y jq", NonInteractive: true}
		},
		dest: h.binDir,
	})

	code, sum := h.run(t, "--only", "apt-tool")
	if code != ExitNeedsPrivilege {
		t.Errorf("exit = %d, want %d", code, ExitNeedsPrivilege)
	}
	if !sum.NeedsPrivilege {
		t.Error("summary does not flag NeedsPrivilege")
	}
	found := false
	for _, r := range sum.Results {
		if r.NeedsPrivilege && r.Command == "sudo apt-get install -y jq" {
			found = true
		}
	}
	if !found {
		t.Errorf("summary does not carry the exact command: %+v", sum.Results)
	}
	if entries := h.stateEntries(t); len(entries) != 0 {
		t.Errorf("state written for a tool needing a manual step: %+v", entries)
	}
}

// Assertion 6: corrupt state is an error, never "nothing installed". Reading
// it as empty is what causes a reinstall storm.
func TestCorruptStateAbortsSetup(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "demo", category: "utility", provides: "demo"})

	if err := os.MkdirAll(h.home, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(h.home, "state.json"), []byte("{ truncated"), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}

	code, _ := h.run(t, "--only", "demo")
	if code != ExitInvalidCatalog {
		t.Errorf("exit = %d, want %d", code, ExitInvalidCatalog)
	}
	if calls := h.invocations(); len(calls) != 0 {
		t.Errorf("installer ran %v despite corrupt state — that is the reinstall storm", calls)
	}
}

// An already-present tool is not an install candidate, which is what makes a
// resumed run cheap.
func TestAlreadyPresentSkipsInstall(t *testing.T) {
	// provides "sh" resolves on any POSIX machine, so verify says present.
	h := newSetupHarness(t, toolSpec{name: "present", category: "shell", provides: "sh"})

	code, sum := h.run(t, "--only", "present")
	if code != ExitOK {
		t.Fatalf("exit = %d, want 0\n%s", code, h.stderr.String())
	}
	if calls := h.invocations(); len(calls) != 0 {
		t.Errorf("installer ran %v for an already-present tool", calls)
	}
	if sum.Present != 1 {
		t.Errorf("Present = %d, want 1", sum.Present)
	}
	// A tool that verifies is recorded even if state forgot it, so the cache
	// converges toward the truth rather than staying permanently behind.
	if entries := h.stateEntries(t); len(entries) == 0 {
		t.Error("an already-present tool was not recorded; state never converges")
	}
}

// setup never blocks waiting for input, in any flag combination.
func TestSetupNeverBlocks(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "demo", category: "utility", provides: "demo"})

	done := make(chan int, 1)
	go func() {
		t.Setenv("PATH", h.binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		done <- h.app.Run([]string{"setup", "--only", "demo", "--yes"})
	}()

	select {
	case <-done:
	case <-timeoutAfterSeconds(10):
		t.Fatal("aes setup blocked; it must never wait on input")
	}
}

// eu4, end to end: an ecosystem install replaces an existing binary with one
// that does not run, and the previous one comes back.
//
// The sequence is the whole failure, and getting it right took a correction.
// The obvious version of this test — install, delete the binary, install again
// — cannot work: deleting it means there is no predecessor to retain, and
// `aes` correctly reports that rather than inventing one. An ecosystem install
// only overwrites a file that is ALREADY there, and the only state in which
// setup installs over a present file is when that file is STALE. So the
// predecessor being protected here is a stale build, not a good one.
//
// That is the honest shape of the defect, and it is why restoring it is still
// right: the alternative on offer is a binary that does not run at all, and a
// stale one beats that on every axis.
//
// github-release cannot reach this state — it verifies the checksum before
// extracting. The strategies that replace a file in place can, which is why
// the fixture registers one of those.
func TestBrokenInstallRestoresThePreviousBinary(t *testing.T) {
	h := newSetupHarness(t, toolSpec{
		name: "tool", category: "utility", provides: "tool", minVersion: "1.0.0",
	})

	if code, sum := h.run(t, "--only", "tool"); code != ExitOK {
		t.Fatalf("first install: exit = %d, want 0 (%v)", code, sum)
	}
	bin := filepath.Join(h.binDir, "tool")

	// Age the installed binary in place, the way a machine does between runs.
	// It is now present but below the declared minimum, so the next setup is an
	// install candidate and the ecosystem will write over it.
	const stale = "#!/bin/sh\necho tool 0.5.0\n"
	if err := os.WriteFile(bin, []byte(stale), 0o755); err != nil {
		t.Fatalf("age the binary: %v", err)
	}

	h.mu.Lock()
	h.breakInstall = true
	h.mu.Unlock()

	code, sum := h.run(t, "--only", "tool")
	if code == ExitOK {
		t.Fatal("an install that produced a non-running binary exited 0")
	}
	if sum == nil {
		t.Fatal("no summary")
	}

	after, err := os.ReadFile(bin)
	if err != nil {
		t.Fatalf("eu4: the binary is gone entirely; a working install was destroyed. %v", err)
	}
	if string(after) == "#!/bin/sh\nexit 1\n" {
		t.Error("eu4: the broken binary is still in place; the predecessor was not restored")
	}
	if string(after) != stale {
		t.Errorf("eu4: the restored binary is %q, want the predecessor %q", after, stale)
	}
	if _, err := os.Stat(installer.PrevPath(bin)); !os.IsNotExist(err) {
		t.Error("eu4: a .prev survived the restore")
	}
	// And the failure is reported rather than swallowed.
	if !strings.Contains(strings.Join(sum.Results[0].Warning, " "), "put back") {
		t.Errorf("the run did not say the previous binary was restored: %v", sum.Results[0].Warning)
	}
}

// A probe that came back OK must not leave a .prev behind. A tool that is
// never reinstalled would otherwise carry a stale copy of itself indefinitely,
// with nothing in the directory saying which file is the truth.
func TestSuccessfulInstallLeavesNoRetainedBinary(t *testing.T) {
	h := newSetupHarness(t, toolSpec{
		name: "tool", category: "utility", provides: "tool", minVersion: "1.0.0",
	})
	if code, sum := h.run(t, "--only", "tool"); code != ExitOK {
		t.Fatalf("install: exit = %d, want 0 (%v)", code, sum)
	}
	// A second install with the binary removed retains, then discards.
	// Removing the binary behind state's back is drift, and drift is
	// repaired under --force (without it setup reports and exits 6) —
	// so the repair run carries the flag, as the resume command would.
	bin := filepath.Join(h.binDir, "tool")
	if err := os.Remove(bin); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if code, sum := h.run(t, "--only", "tool", "--force"); code != ExitOK {
		t.Fatalf("reinstall: exit = %d, want 0 (%v)", code, sum)
	}
	if _, err := os.Stat(installer.PrevPath(bin)); !os.IsNotExist(err) {
		t.Error("a .prev survived a successful reinstall; a stale copy is indistinguishable from a fresh one")
	}
}

// The first install has no predecessor. That must not be reported as a failed
// restore — there was simply nothing to put back, which is a different and much
// less alarming fact.
func TestFirstInstallThatBreaksHasNothingToRestore(t *testing.T) {
	h := newSetupHarness(t, toolSpec{
		name: "tool", category: "utility", provides: "tool", minVersion: "1.0.0",
	})
	h.mu.Lock()
	h.breakInstall = true
	h.mu.Unlock()

	code, sum := h.run(t, "--only", "tool")
	if code == ExitOK {
		t.Fatal("a broken first install exited 0")
	}
	warnings := strings.Join(sum.Results[0].Warning, " ")
	if !strings.Contains(warnings, "no previous one") {
		t.Errorf("warnings = %q, want them to say there was no previous binary rather than implying a failed restore", warnings)
	}
}

// The over-correction, and the one that matters most here.
//
// A tool that installs to a version BELOW its minimum is a wrong answer, but it
// is not a broken one: the binary runs, and rolling back would replace it with
// something even older. Every other bug in this bead is about restoring too
// little; this is about restoring too much, and it is the direction that
// quietly reverts a user's upgrade.
func TestStaleInstallIsNotRolledBack(t *testing.T) {
	h := newSetupHarness(t, toolSpec{
		name: "tool", category: "utility", provides: "tool", minVersion: "1.0.0",
	})
	if code, sum := h.run(t, "--only", "tool"); code != ExitOK {
		t.Fatalf("first install: exit = %d, want 0 (%v)", code, sum)
	}
	bin := filepath.Join(h.binDir, "tool")

	// Age it so the next setup is an install candidate with a predecessor.
	const stale = "#!/bin/sh\necho tool 0.5.0\n"
	if err := os.WriteFile(bin, []byte(stale), 0o755); err != nil {
		t.Fatalf("age: %v", err)
	}
	// The reinstall produces a DIFFERENT stale version: present, runs, below
	// the minimum. A rollback would replace this with the 0.5.0 predecessor.
	h.mu.Lock()
	h.installVersion = "0.6.0"
	h.mu.Unlock()

	code, sum := h.run(t, "--only", "tool")
	if code != ExitVerifyFailed {
		t.Fatalf("exit = %d, want %d — a stale tool is still a failed verification", code, ExitVerifyFailed)
	}
	after, err := os.ReadFile(bin)
	if err != nil {
		t.Fatalf("binary gone: %v", err)
	}
	if !strings.Contains(string(after), "0.6.0") {
		t.Errorf("the reinstall produced %q; a STALE install was rolled back to %q. "+
			"Stale is wrong, but the binary runs, and reverting a working upgrade "+
			"to an older one is worse than leaving it stale", after, stale)
	}
	if _, err := os.Stat(installer.PrevPath(bin)); !os.IsNotExist(err) {
		t.Error("a .prev survived a stale install; the predecessor should be discarded there too")
	}
	_ = sum
}

// A successful reinstall over a predecessor must clear it. The earlier version
// of this test deleted the binary first, which meant Retain had nothing to
// retain — so no .prev was ever created and the assertion passed without
// anything having happened.
func TestSuccessfulReinstallClearsTheRetainedBinary(t *testing.T) {
	h := newSetupHarness(t, toolSpec{
		name: "tool", category: "utility", provides: "tool", minVersion: "1.0.0",
	})
	if code, sum := h.run(t, "--only", "tool"); code != ExitOK {
		t.Fatalf("first install: exit = %d, want 0 (%v)", code, sum)
	}
	bin := filepath.Join(h.binDir, "tool")

	// Age it so the next run genuinely retains a predecessor before replacing.
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho tool 0.5.0\n"), 0o755); err != nil {
		t.Fatalf("age: %v", err)
	}
	if code, sum := h.run(t, "--only", "tool"); code != ExitOK {
		t.Fatalf("reinstall: exit = %d, want 0 (%v)", code, sum)
	}
	if _, err := os.Stat(installer.PrevPath(bin)); !os.IsNotExist(err) {
		t.Error("a .prev survived a successful reinstall; a stale copy of the binary is " +
			"indistinguishable from a current one to anyone reading the directory")
	}
}

// A strategy's own bin directory must be on PATH for the run that installs
// it, not only $AES_HOME/bin.
//
// Measured 2026-10-22 on srps, whose darwin target is `go install`: the
// install succeeded — $HOME/go/bin/sysmoni was on disk, 5.8 MB — and the run
// then reported "installed but verification says missing", because
// runSetup prepended only $AES_HOME/bin and the verifier's LookPath could
// not see the directory the go toolchain writes to.
//
// It is invisible on a developer's machine, where ~/go/bin is already on
// PATH. It appears wherever HOME is not the developer's: a sandbox, a CI
// runner, or anyone who redirects HOME. The macOS proof run found it; a
// sweep on this desk would not have.
//
// The assertion is about what the verifier can SEE during setup, which is
// the contract. Asserting on the installer's destination value instead
// would pass for a run that never put it on PATH — the value was always
// right; PATH was what was missing.
func TestSetupSeesTheStrategysOwnBinDirDuringTheRun(t *testing.T) {
	// A destination outside $AES_HOME/bin, which is what every ecosystem
	// strategy has: go writes $GOPATH/bin, cargo ~/.cargo/bin, uv its own.
	// The harness's default dest is inside binDir, so this has to be its
	// own tree — a test that reused binDir would prove nothing about the
	// strategies whose directory is elsewhere, which is all of them.
	h := newSetupHarness(t,
		toolSpec{name: "ecosys", category: "utility", provides: "ecosys", isDefault: true},
	)

	ecoBin := filepath.Join(t.TempDir(), "ecosystem", "bin")
	h.app.Registry.Register(manifest.StrategyGo, installerFunc{
		fn: func(_ context.Context, a installer.Action) error {
			// Install where the real strategy installs, not where the
			// harness's default fake does.
			if err := os.MkdirAll(ecoBin, 0o755); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(ecoBin, a.Tool),
				[]byte("#!/bin/sh\necho "+a.Tool+" 9.9.9\n"), 0o755)
		},
		dest: ecoBin,
	})

	code, sum := h.run(t)
	if code != ExitOK {
		t.Fatalf("exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, h.stdout.String(), h.stderr.String())
	}
	if sum == nil {
		t.Fatalf("no summary:\n%s", h.stdout.String())
	}
	for _, r := range sum.Results {
		if r.Name != "ecosys" {
			continue
		}
		// The contract: a tool this run installed must not be reported as
		// installed-but-missing. That combination is the exact defect —
		// the binary existed and the run could not find it.
		if r.Error != "" && strings.Contains(r.Error, "verification") {
			t.Errorf("run reported %q for a tool it just installed.\n"+
				"The strategy's bin directory (%s) has to be on PATH for the run, "+
				"or a successful install is reported as a failure", r.Error, ecoBin)
		}
	}
	if uploaded := h.stateEntries(t); uploaded["ecosys"].Strategy != manifest.StrategyGo {
		t.Errorf("state entry = %+v, want the go strategy recorded.\n"+
			"State is only written for a tool that verified, so a missing entry "+
			"is the same defect seen from the other side", uploaded["ecosys"])
	}
}

// `aes verify` is a separate process from the setup that installed the tool,
// so it has to reconstruct where each strategy put its binary. It used to look
// only in $AES_HOME/bin, which meant a tool a previous `aes setup` had
// installed through the go strategy verified as missing.
//
// Measured 2026-10-23 on the darwin proof run, and it is the second half of
// the same defect: setup was taught to put every strategy's directory on PATH,
// install passed, and verification of the very same tool still said missing.
// Fixing one half moves the failure one step later rather than away.
func TestVerifyFindsAToolInItsStrategysBinDir(t *testing.T) {
	h := newSetupHarness(t,
		toolSpec{name: "ecosys", category: "utility", provides: "ecosys", isDefault: true},
	)

	// Where the go strategy really installs, and NOT where the harness's fake
	// does. The tool is placed by hand: this test is about verify's search
	// path, not about installing.
	ecoBin := filepath.Join(t.TempDir(), "ecosystem", "bin")
	if err := os.MkdirAll(ecoBin, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ecoBin, "ecosys"),
		[]byte("#!/bin/sh\necho ecosys 9.9.9\n"), 0o755); err != nil {
		t.Fatalf("write binary: %v", err)
	}
	h.app.Registry.Register(manifest.StrategyGo, installerFunc{
		fn:   func(context.Context, installer.Action) error { return nil },
		dest: ecoBin,
	})

	// A clean PATH, so the only way verify can find it is through the
	// strategy's directory. Leaving the ambient PATH in place would let the
	// test pass on a machine that happens to have the tool — the reason the
	// proof runs on a runner and not on a desk.
	t.Setenv("PATH", "/usr/bin:/bin")
	h.stdout.Reset()
	h.stderr.Reset()
	if code := h.app.Run([]string{"verify", "--json", "ecosys"}); code != ExitOK {
		t.Fatalf("exit = %d, want 0\nstdout:\n%s\nstderr:\n%s",
			code, h.stdout.String(), h.stderr.String())
	}
	var payload struct {
		Tools []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(h.stdout.Bytes(), &payload); err != nil {
		t.Fatalf("unparseable verify output: %v\n%s", err, h.stdout.String())
	}
	for _, entry := range payload.Tools {
		if entry.Name == "ecosys" && entry.Status != "ok" {
			t.Errorf("verify says %q for a tool living in %s.\n"+
				"Verify is a separate process from the install, so it has to ask each "+
				"strategy's registry entry where its binaries go", entry.Status, ecoBin)
		}
	}
}

// ---------------------------------------------------------------- links

// A strategy can succeed and leave NOTHING the verifier can resolve. The
// measured case is the macOS `hex` cask: it installs /Applications/Hex.app and
// creates no bin entry, so `verify.command: hex` reported the tool missing
// immediately after a successful install (2026-11-04).
//
// The fix is a declared symlink in $AES_HOME/bin, and the ORDER is the
// contract: the link has to exist before the post-install verify, or the run
// reports a working install as missing and refuses to record it.
func TestSetupCreatesDeclaredLinksBeforeVerifying(t *testing.T) {
	// The target lives where an app bundle would, outside the harness bin dir.
	appBin := filepath.Join(t.TempDir(), "App.app", "Contents", "MacOS", "apptool")
	if err := os.MkdirAll(filepath.Dir(appBin), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(appBin, []byte("#!/bin/sh\necho apptool 9.9.9\n"), 0o755); err != nil {
		t.Fatalf("write bundle binary: %v", err)
	}
	h := newSetupHarness(t, toolSpec{
		name:       "apptool",
		category:   "utility",
		provides:   "apptool",
		noBinary:   true,
		linkTarget: appBin,
	})

	code, sum := h.run(t, "--only", "apptool")
	if code != ExitOK {
		t.Fatalf("exit = %d, want 0\nstdout:\n%s\nstderr:\n%s",
			code, h.stdout.String(), h.stderr.String())
	}
	if sum == nil || len(sum.Results) != 1 || sum.Results[0].Status != outcomeInstalled {
		t.Fatalf("result = %+v, want one installed tool", sum)
	}

	link := filepath.Join(h.home, "bin", "apptool")
	target, err := os.Readlink(link)
	if err != nil {
		t.Fatalf("%s is not a symlink: %v\n"+
			"A target that declares links must have them created, or verify can never "+
			"find a binary the strategy did not put on PATH", link, err)
	}
	if target != appBin {
		t.Errorf("link points at %q, want %q", target, appBin)
	}
	// The link must be a symlink, never a copy: the measured hex binary is
	// SIGKILLed when its bytes are relocated (exit 137), and only the link
	// runs.
	if info, err := os.Lstat(link); err == nil && info.Mode()&os.ModeSymlink == 0 {
		t.Error("the link is a regular file; relocating the bytes is what breaks a bundle binary")
	}
}

// A link naming a file that the install never produced is a failure, not a
// warning: the user's binary is as unusable as if the install had failed, and
// a symlink to nothing is a broken command on PATH.
func TestSetupFailsWhenALinkTargetIsMissing(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist", "apptool")
	h := newSetupHarness(t, toolSpec{
		name:       "apptool",
		category:   "utility",
		provides:   "apptool",
		noBinary:   true,
		linkTarget: missing,
	})

	code, sum := h.run(t, "--only", "apptool")
	if code == ExitOK {
		t.Fatalf("exit = 0, want a failure\nstdout:\n%s", h.stdout.String())
	}
	if sum != nil && len(sum.Results) == 1 {
		if sum.Results[0].Status != outcomeFailed {
			t.Errorf("status = %q, want %q", sum.Results[0].Status, outcomeFailed)
		}
		if !strings.Contains(sum.Results[0].Error, "link target does not exist") {
			t.Errorf("error = %q, want it to name the missing link target", sum.Results[0].Error)
		}
	}
	// Nothing must be recorded for a tool that cannot verify.
	if _, tracked := h.stateEntries(t)["apptool"]; tracked {
		t.Error("a tool whose link target is missing was recorded as installed")
	}
}

// A dry run writes no links. The declared link is a filesystem change like any
// other, and a preview that creates it is not a preview.
func TestSetupDryRunCreatesNoLinks(t *testing.T) {
	appBin := filepath.Join(t.TempDir(), "App.app", "Contents", "MacOS", "apptool")
	if err := os.MkdirAll(filepath.Dir(appBin), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(appBin, []byte("#!/bin/sh\necho apptool 9.9.9\n"), 0o755); err != nil {
		t.Fatalf("write: %v", err)
	}
	h := newSetupHarness(t, toolSpec{
		name: "apptool", category: "utility", provides: "apptool",
		noBinary: true, linkTarget: appBin,
	})

	if code, _ := h.run(t, "--only", "apptool", "--dry-run"); code != ExitOK {
		t.Fatalf("exit = %d, want 0\n%s", code, h.stderr.String())
	}
	if _, err := os.Lstat(filepath.Join(h.home, "bin", "apptool")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("--dry-run created a link (err = %v)", err)
	}
}

// R8 (#55): a blocked tool's message names the root cause, not just
// the dependency. On the clean-machine run npm failed and six npm
// tools each said "declare npm as a dependency" — npm WAS declared;
// the sentence blamed the manifest for an apt failure. The blocked
// message now carries the failed dependency's own first error line,
// traced through a dependency that was itself blocked.
func TestSetupBlockedMessageNamesTheRootCause(t *testing.T) {
	// provides names binaries no host carries: a tool literally
	// named npm would verify as present against the host's real npm
	// and never reach its installer.
	h := newSetupHarness(t,
		toolSpec{name: "npm", category: "utility", provides: "aes-test-npm-bin"},
		toolSpec{name: "claude", category: "utility", provides: "aes-test-claude-bin", deps: []string{"npm"}},
		toolSpec{name: "wrapper", category: "utility", provides: "aes-test-wrapper-bin", deps: []string{"claude"}},
	)
	h.app.Registry.Register(manifest.StrategyGo, installerFunc{
		dest: h.binDir,
		fn: func(ctx context.Context, a installer.Action) error {
			if a.Tool == "npm" {
				return errors.New("apt-get install npm exploded: mirror unreachable xyz\nsecond line detail")
			}
			return h.install(ctx, a)
		},
	})
	code, sum := h.run(t, "--only", "wrapper")
	if code != ExitVerifyFailed {
		t.Fatalf("exit = %d, want 6\n%s", code, h.stderr.String())
	}
	if sum == nil {
		t.Fatal("no summary")
	}
	byName := map[string]toolResult{}
	for _, r := range sum.Results {
		byName[r.Name] = r
	}
	claude := byName["claude"]
	if claude.Status != outcomeSkippedBlocked {
		t.Fatalf("claude status = %s, want skipped-blocked", claude.Status)
	}
	if !strings.Contains(claude.Error, "npm") || !strings.Contains(claude.Error, "mirror unreachable xyz") {
		t.Errorf("claude error = %q, want it to name npm and npm's root cause", claude.Error)
	}
	if strings.Contains(claude.Error, "declare") {
		t.Errorf("claude error = %q, must not blame the manifest (npm was declared)", claude.Error)
	}
	if strings.Contains(claude.Error, "second line") {
		t.Errorf("claude error = %q, want only the first line of the root cause", claude.Error)
	}
	// The transitive case traces past the blocked dependency to the
	// tool that actually failed.
	wrapper := byName["wrapper"]
	if wrapper.Status != outcomeSkippedBlocked {
		t.Fatalf("wrapper status = %s, want skipped-blocked", wrapper.Status)
	}
	if !strings.Contains(wrapper.Error, "npm") || !strings.Contains(wrapper.Error, "mirror unreachable xyz") {
		t.Errorf("wrapper error = %q, want the root cause traced through claude to npm", wrapper.Error)
	}
	for _, c := range h.invocations() {
		if c == "claude" || c == "wrapper" {
			t.Errorf("blocked tool %s was installed", c)
		}
	}
}

// R4 (#56): a state write failure mid-run (the full-disk case) must
// still produce the run's one JSON document, with state_error set
// and exit 6. The old path returned the raw save error: exit 1 and
// no summary at all, on exactly the run a caller most needs to read.
// The install loop stops at the failure — progress that cannot be
// recorded is progress the next run cannot resume from — and the
// resume command names the tools never reached.
func TestSetupStateWriteFailureStillEmitsOneJSONDocument(t *testing.T) {
	h := newSetupHarness(t,
		toolSpec{name: "first", category: "utility", provides: "aes-test-first-bin"},
		toolSpec{name: "second", category: "utility", provides: "aes-test-second-bin"},
	)
	// The state file becomes a directory during the first install:
	// openState already succeeded, and SaveIfChanged now fails for
	// real (the atomic rename cannot land on a directory) — the
	// same shape as a disk that fills mid-run.
	h.installHook = func(tool string) {
		if tool == "first" {
			if err := os.MkdirAll(filepath.Join(h.home, "state.json"), 0o755); err != nil {
				t.Errorf("mkdir state.json: %v", err)
			}
		}
	}
	code, sum := h.run(t, "--only", "first", "--only", "second")
	if code != ExitVerifyFailed {
		t.Fatalf("exit = %d, want 6 (not the raw error's 1)\nstdout:\n%s\nstderr:\n%s", code, h.stdout.String(), h.stderr.String())
	}
	if sum == nil {
		t.Fatalf("stdout is not one JSON document:\n%s", h.stdout.String())
	}
	// Exactly one document: a second decode must hit EOF.
	dec := json.NewDecoder(strings.NewReader(h.stdout.String()))
	var first summaryOutput
	if err := dec.Decode(&first); err != nil {
		t.Fatalf("decode summary: %v", err)
	}
	var extra any
	if err := dec.Decode(&extra); err == nil {
		t.Errorf("stdout holds a second JSON document: %v", extra)
	}
	if sum.OK {
		t.Error("ok = true, want false when the state could not be written")
	}
	if sum.StateError == "" {
		t.Error("state_error is empty, want the state write failure recorded")
	}
	if calls := h.invocations(); len(calls) != 1 || calls[0] != "first" {
		t.Errorf("installer calls = %v, want [first] (the loop stops at the state failure)", calls)
	}
	if !strings.Contains(sum.ResumeCommand, "second") {
		t.Errorf("resume command = %q, want it to name the tool never reached", sum.ResumeCommand)
	}
}

// The same IO failure one step later: the JSON envelope itself
// cannot be written. The human summary goes to stderr and the exit
// code is 6, not the raw error's 1.
func TestSetupJSONFileWriteFailureReportsOnStderr(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "gadget", category: "utility", provides: "aes-test-gadget-bin"})
	// The JSON file path is an existing directory: the atomic rename
	// cannot land on it.
	jsonPath := filepath.Join(t.TempDir(), "summary.json")
	if err := os.MkdirAll(jsonPath, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	h.stdout.Reset()
	h.stderr.Reset()
	t.Setenv("PATH", h.binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	code := h.app.Run([]string{"setup", "--json-file", jsonPath, "--only", "gadget"})
	if code != ExitVerifyFailed {
		t.Fatalf("exit = %d, want 6\nstderr:\n%s", code, h.stderr.String())
	}
	if !strings.Contains(h.stderr.String(), "installed 1") {
		t.Errorf("stderr does not carry the human summary:\n%s", h.stderr.String())
	}
}

// failWriter refuses every write, the stdout a full disk leaves
// behind.
type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("no space left on device") }

// stdout itself refuses the JSON document: stderr gets the human
// summary and the exit code is 6.
func TestSetupJSONWriteFailureReportsOnStderr(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "gadget", category: "utility", provides: "aes-test-gadget-bin"})
	h.app.Out = failWriter{}
	h.stderr.Reset()
	t.Setenv("PATH", h.binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	code := h.app.Run([]string{"setup", "--json", "--only", "gadget"})
	if code != ExitVerifyFailed {
		t.Fatalf("exit = %d, want 6\nstderr:\n%s", code, h.stderr.String())
	}
	if !strings.Contains(h.stderr.String(), "installed 1") {
		t.Errorf("stderr does not carry the human summary:\n%s", h.stderr.String())
	}
}

// dynamicDestInstaller is installerFunc with a destination that can
// change between calls: the npm destination before npm exists is
// the empty string, and after node installs it is a real directory.
type dynamicDestInstaller struct {
	fn   func(ctx context.Context, a installer.Action) error
	dest func() string
}

func (d dynamicDestInstaller) Install(ctx context.Context, a installer.Action) error {
	return d.fn(ctx, a)
}
func (d dynamicDestInstaller) Destination(context.Context) string { return d.dest() }

// M8: the npm destination is unresolvable at the start of the run
// (no npm on the machine yet) and becomes resolvable when the node
// tool installs mid-run. Setup must re-ask and put the npm bin
// directory on PATH, or the npm tool's post-install verify reports
// missing for a binary that is exactly where npm put it — the
// custom-prefix machine's failure.
func TestSetupRefreshesPathWhenADestinationAppearsMidRun(t *testing.T) {
	h := newSetupHarness(t,
		toolSpec{name: "node", category: "utility", provides: "aes-test-node-bin"},
		toolSpec{name: "claude", category: "utility", provides: "aes-test-claude-bin", strategyName: manifest.StrategyNPM, deps: []string{"node"}},
	)
	npmDir := filepath.Join(t.TempDir(), "npm-global", "bin")
	if err := os.MkdirAll(npmDir, 0o755); err != nil {
		t.Fatalf("mkdir npm dir: %v", err)
	}
	nodeInstalled := false
	destCalls := 0
	h.installHook = func(tool string) {
		if tool == "node" {
			nodeInstalled = true
		}
	}
	h.app.Registry.Register(manifest.StrategyNPM, dynamicDestInstaller{
		dest: func() string {
			destCalls++
			if !nodeInstalled {
				return ""
			}
			return npmDir
		},
		fn: func(ctx context.Context, a installer.Action) error {
			h.mu.Lock()
			h.calls = append(h.calls, a.Tool)
			h.mu.Unlock()
			return os.WriteFile(filepath.Join(npmDir, a.Name), []byte("#!/bin/sh\necho "+a.Tool+" 9.9.9\n"), 0o755)
		},
	})
	// npmDir is deliberately NOT on PATH: only the mid-run refresh
	// can put it there. h.run prepends binDir (the go destination),
	// which is where node lands.
	code, sum := h.run(t, "--only", "claude")
	if code != ExitOK {
		t.Fatalf("exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, h.stdout.String(), h.stderr.String())
	}
	if sum == nil {
		t.Fatal("no summary")
	}
	byName := map[string]toolResult{}
	for _, r := range sum.Results {
		byName[r.Name] = r
	}
	if byName["node"].Status != outcomeInstalled {
		t.Errorf("node status = %s, want installed", byName["node"].Status)
	}
	if byName["claude"].Status != outcomeInstalled {
		t.Errorf("claude status = %s (%s), want installed: its binary is in the npm dir the refresh must add to PATH", byName["claude"].Status, byName["claude"].Error)
	}
	if destCalls < 2 {
		t.Errorf("npm destination asked %d time(s), want it re-asked after node installed", destCalls)
	}
}

// M9: a binary AES installed whose version probe exits 0 printing
// no version is a broken probe/manifest, not a broken install.
// Setup must say so and stop — the old path reinstalled it on every
// run, verified unknown, failed, and never recorded state, forever.
// --force is the user's override after fixing the manifest.
func TestSetupProbeBrokenAESBinaryDoesNotReinstall(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "gadget", category: "utility", provides: "aes-test-gadget-bin", minVersion: "1.0"})
	aesBin := filepath.Join(h.home, "bin", "aes-test-gadget-bin")
	if err := os.MkdirAll(filepath.Dir(aesBin), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// Prints no digits at all: the probe runs cleanly (exit 0) and
	// yields no version.
	if err := os.WriteFile(aesBin, []byte("#!/bin/sh\necho hello from gadget\n"), 0o755); err != nil {
		t.Fatalf("write binary: %v", err)
	}

	code, sum := h.run(t, "--only", "gadget")
	if code != ExitVerifyFailed {
		t.Fatalf("exit = %d, want 6\n%s", code, h.stderr.String())
	}
	if sum == nil || len(sum.Results) != 1 {
		t.Fatalf("summary = %+v, want one result", sum)
	}
	res := sum.Results[0]
	if res.Status != outcomeFailed {
		t.Errorf("status = %s, want failed", res.Status)
	}
	if !strings.Contains(res.Error, aesBin) || !strings.Contains(res.Error, "aes-test-gadget-bin --version") {
		t.Errorf("error = %q, want it to name the binary path and the probe command", res.Error)
	}
	if !strings.Contains(res.Error, "reinstalling cannot fix it") {
		t.Errorf("error = %q, want it to say reinstalling cannot fix it", res.Error)
	}
	if calls := h.invocations(); len(calls) != 0 {
		t.Errorf("installer calls = %v, want none", calls)
	}
	if entries := h.stateEntries(t); entries["gadget"].Strategy != "" {
		t.Errorf("state recorded gadget (%+v); a probe-broken tool writes no state", entries["gadget"])
	}

	// A second run reaches the same verdict without installing:
	// no loop.
	if code, _ := h.run(t, "--only", "gadget"); code != ExitVerifyFailed {
		t.Fatalf("second run exit = %d, want 6", code)
	}
	if calls := h.invocations(); len(calls) != 0 {
		t.Errorf("installer calls after second run = %v, want none", calls)
	}

	// --force is the override: the installer runs.
	h.run(t, "--only", "gadget", "--force")
	if calls := h.invocations(); len(calls) != 1 || calls[0] != "gadget" {
		t.Errorf("installer calls after --force = %v, want [gadget]", calls)
	}
}

// The same unreadable probe on a binary AES never installed — not
// under $AES_HOME/bin, not in state — is an ordinary first install:
// the host binary may be a different program entirely.
func TestSetupProbeBrokenHostBinaryStillInstalls(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "gadget", category: "utility", provides: "aes-test-gadget-bin", minVersion: "1.0"})
	if err := os.WriteFile(filepath.Join(h.binDir, "aes-test-gadget-bin"), []byte("#!/bin/sh\necho hello from gadget\n"), 0o755); err != nil {
		t.Fatalf("write binary: %v", err)
	}
	code, sum := h.run(t, "--only", "gadget")
	if code != ExitOK {
		t.Fatalf("exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, h.stdout.String(), h.stderr.String())
	}
	if sum == nil || len(sum.Results) != 1 || sum.Results[0].Status != outcomeInstalled {
		t.Errorf("summary = %+v, want gadget installed over the host binary", sum)
	}
	if calls := h.invocations(); len(calls) != 1 {
		t.Errorf("installer calls = %v, want [gadget]", calls)
	}
}

// A host binary state records is AES's responsibility even outside
// $AES_HOME/bin: the probe-broken refusal applies.
func TestSetupProbeBrokenStateRecordedBinaryDoesNotReinstall(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "gadget", category: "utility", provides: "aes-test-gadget-bin", minVersion: "1.0"})
	if err := os.WriteFile(filepath.Join(h.binDir, "aes-test-gadget-bin"), []byte("#!/bin/sh\necho hello from gadget\n"), 0o755); err != nil {
		t.Fatalf("write binary: %v", err)
	}
	if err := os.MkdirAll(h.home, 0o755); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	store, err := state.Open(filepath.Join(h.home, "state.json"))
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	store.Set("gadget", state.Installed{Strategy: manifest.StrategyGo, Version: "1.2.3"})
	if err := store.Save(); err != nil {
		t.Fatalf("save state: %v", err)
	}
	code, sum := h.run(t, "--only", "gadget")
	if code != ExitVerifyFailed {
		t.Fatalf("exit = %d, want 6\n%s", code, h.stderr.String())
	}
	if sum == nil || len(sum.Results) != 1 || !strings.Contains(sum.Results[0].Error, "reinstalling cannot fix it") {
		t.Errorf("summary = %+v, want the probe-broken refusal", sum)
	}
	if calls := h.invocations(); len(calls) != 0 {
		t.Errorf("installer calls = %v, want none", calls)
	}
}

// A probe that FAILS (non-zero exit) is not the probe-broken case:
// it says the binary is broken, and reinstalling is the repair.
// The old behaviour stands.
func TestSetupProbeFailedAESBinaryStillReinstalls(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "gadget", category: "utility", provides: "aes-test-gadget-bin", minVersion: "1.0"})
	aesBin := filepath.Join(h.home, "bin", "aes-test-gadget-bin")
	if err := os.MkdirAll(filepath.Dir(aesBin), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(aesBin, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatalf("write binary: %v", err)
	}
	h.run(t, "--only", "gadget")
	if calls := h.invocations(); len(calls) != 1 || calls[0] != "gadget" {
		t.Errorf("installer calls = %v, want [gadget]: a failed probe is a broken binary, and reinstall is its repair", calls)
	}
}

// The deferred pass classifies failures by matching transient
// needles ("429", "503", ...) against the error text — and the
// post-install verify error embeds the binary's absolute path.
// Digits in that path (a temp dir's random suffix, a binary named
// ...429) therefore read as an HTTP status, and a deterministic
// broken binary got a second, identical reinstall. The binary
// name here carries the digits on purpose, so the collision is
// deterministic rather than a one-in-forty temp path: a probe
// that ran and exited non-zero is a verdict about the binary,
// and no retry of the same install changes it.
func TestSetupProbeFailedDoesNotRetryOnPathDigits(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "gadget", category: "utility", provides: "aes-test-gadget-bin429", minVersion: "1.0"})
	aesBin := filepath.Join(h.home, "bin", "aes-test-gadget-bin429")
	if err := os.MkdirAll(filepath.Dir(aesBin), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(aesBin, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatalf("write binary: %v", err)
	}
	_, sum := h.run(t, "--only", "gadget")
	if calls := h.invocations(); len(calls) != 1 || calls[0] != "gadget" {
		t.Errorf("installer calls = %v, want [gadget]: digits in the error's path are not a transient failure", calls)
	}
	if sum == nil || len(sum.Results) != 1 || sum.Results[0].Status != outcomeFailed {
		t.Errorf("summary = %+v, want gadget failed once, honestly", sum)
	}
}
