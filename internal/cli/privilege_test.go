package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/quangdang46/agents_environment_setup/internal/exec"
	"github.com/quangdang46/agents_environment_setup/internal/installer"
	"github.com/quangdang46/agents_environment_setup/internal/manifest"
	"github.com/quangdang46/agents_environment_setup/internal/platform"
)

// aptHarness is a setup harness whose tools install through apt, with a
// fake privileged runner standing in for sudo. The fake records every
// privileged command and what stderr held at the moment it ran, which
// is the only way to assert I14's ordering: the batch printed BEFORE
// the first privileged process exists.
type aptHarness struct {
	app    *App
	home   string
	binDir string
	stdout *bytes.Buffer
	stderr *bytes.Buffer
	pkg    *installer.PackageInstaller

	mu           sync.Mutex
	privileged   []string
	stderrAtCall []string
	credsValid   bool
	// refuseSudo makes every sudo invocation fail the way sudo does
	// when it cannot authenticate.
	refuseSudo bool
	// noCache models sudoers timestamp_timeout=0: `sudo -v` accepts
	// the password but the credential cache never sticks, so every
	// `sudo -n true` fails.
	noCache bool
	// authFail models a wrong password: `sudo -v` fails the way sudo
	// does after its attempts are exhausted.
	authFail bool
}

func newAptHarness(t *testing.T, tools ...string) *aptHarness {
	t.Helper()
	tmp := t.TempDir()
	catRoot := filepath.Join(tmp, "catalog")
	binDir := filepath.Join(tmp, "bin")
	for _, d := range []string{catRoot, binDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	for _, name := range tools {
		dir := filepath.Join(catRoot, "utility", name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		content := "name: " + name + "\ndescription: fixture " + name + "\ncategory: utility\n" +
			"provides: [" + name + "]\n" +
			"install:\n  darwin:\n    strategy: package\n    manager: brew\n    package: " + name + "\n" +
			"  linux:\n    strategy: package\n    manager: apt\n    package: " + name + "\n"
		if err := os.WriteFile(filepath.Join(dir, "tool.yaml"), []byte(content), 0o644); err != nil {
			t.Fatalf("write tool.yaml: %v", err)
		}
	}

	h := &aptHarness{
		home:   filepath.Join(tmp, ".aes"),
		binDir: binDir,
		stdout: &bytes.Buffer{},
		stderr: &bytes.Buffer{},
	}
	h.pkg = &installer.PackageInstaller{
		IsRoot: func() bool { return false },
		RunUnprivileged: func(_ context.Context, cmd string) (exec.Result, error) {
			return exec.Result{ExitCode: 0}, nil
		},
		RunPrivileged: func(_ context.Context, cmd string) (exec.Result, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.privileged = append(h.privileged, cmd)
			h.stderrAtCall = append(h.stderrAtCall, h.stderr.String())
			if h.refuseSudo {
				return exec.Result{ExitCode: 1, Stderr: "sudo: a password is required"},
					errors.New("sudo: a password is required")
			}
			switch {
			case cmd == "sudo -n true":
				if h.credsValid {
					return exec.Result{ExitCode: 0}, nil
				}
				return exec.Result{ExitCode: 1, Stderr: "sudo: a password is required"},
					errors.New("sudo: a password is required")
			case cmd == "sudo -v":
				if h.authFail {
					return exec.Result{ExitCode: 1, Stderr: "sudo: 3 incorrect password attempts"},
						errors.New("sudo: 3 incorrect password attempts")
				}
				if !h.noCache {
					h.credsValid = true
				}
				return exec.Result{ExitCode: 0}, nil
			}
			if strings.Contains(cmd, "install -y") {
				// The package name is the last word; make its binary
				// appear so verification genuinely passes.
				fields := strings.Fields(cmd)
				name := fields[len(fields)-1]
				_ = os.WriteFile(filepath.Join(h.binDir, name),
					[]byte("#!/bin/sh\necho "+name+" 1.0.0\n"), 0o755)
			}
			return exec.Result{ExitCode: 0}, nil
		},
	}
	h.app = &App{
		In:   strings.NewReader(""),
		Out:  h.stdout,
		Err:  h.stderr,
		Home: h.home,
		// The host is constructed, not detected: these tests assert apt
		// behaviour, and on a darwin runner the detected host resolves
		// the same fixtures to brew targets, no privileged batch forms,
		// and every assertion about sudo fails for a reason that has
		// nothing to do with the code under test.
		Host:        &platform.Host{OS: platform.OSLinux, Arch: platform.ArchAMD64, Manager: platform.ManagerApt},
		CatalogRoot: catRoot,
		IsTTY:       func() bool { return true },
	}
	h.app.Registry = installer.NewRegistry(filepath.Join(h.home, "bin"))
	h.app.Registry.Register(manifest.StrategyPackage, h.pkg)
	t.Setenv("HOME", tmp)
	t.Setenv("SHELL", "/bin/bash")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return h
}

func (h *aptHarness) run(t *testing.T, args ...string) (int, *summaryOutput) {
	t.Helper()
	h.stdout.Reset()
	h.stderr.Reset()
	full := append([]string{"setup", "--json"}, args...)
	code := h.app.Run(full)
	var sum summaryOutput
	if err := json.Unmarshal(h.stdout.Bytes(), &sum); err != nil {
		return code, nil
	}
	return code, &sum
}

func (h *aptHarness) privCalls() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.privileged...)
}

func countContaining(calls []string, substr string) int {
	n := 0
	for _, c := range calls {
		if strings.Contains(c, substr) {
			n++
		}
	}
	return n
}

// The one-command contract for privilege: every privileged command is
// printed first, sudo is validated exactly once, the index refreshes
// exactly once, and --yes asks no per-tool questions.
func TestSetupYesPrintsBatchAndValidatesSudoOnce(t *testing.T) {
	h := newAptHarness(t, "fixjq", "fixbat")
	tty, err := os.CreateTemp(t.TempDir(), "tty")
	if err != nil {
		t.Fatalf("tty: %v", err)
	}
	defer tty.Close()
	h.app.TTYFile = tty

	code, sum := h.run(t, "--yes", "--only", "fixjq", "--only", "fixbat")
	if code != ExitOK {
		t.Fatalf("exit = %d, want 0\nstderr:\n%s", code, h.stderr.String())
	}
	if sum == nil || !sum.OK {
		t.Fatalf("summary = %+v, want ok", sum)
	}

	calls := h.privCalls()
	if n := countContaining(calls, "sudo -v"); n != 1 {
		t.Errorf("sudo -v ran %d times, want exactly 1: %v", n, calls)
	}
	if n := countContaining(calls, " update"); n != 1 {
		t.Errorf("apt-get update ran %d times, want exactly 1: %v", n, calls)
	}
	// Ordering (I14): at the moment the first privileged command ran,
	// stderr already held the whole batch.
	h.mu.Lock()
	firstStderr := ""
	if len(h.stderrAtCall) > 0 {
		firstStderr = h.stderrAtCall[0]
	}
	h.mu.Unlock()
	for _, want := range []string{"install -y fixjq", "install -y fixbat", "update"} {
		if !strings.Contains(firstStderr, want) {
			t.Errorf("batch was not fully printed before the first privileged command ran; missing %q in:\n%s", want, firstStderr)
		}
	}
	// --yes suppresses the question, never the printing.
	if strings.Contains(h.stderr.String(), "Run these privileged commands?") {
		t.Error("--yes still asked for confirmation")
	}
	// The envelope carries the batch for a wrapper to read.
	if len(sum.PrivilegedCommands) != 3 {
		t.Errorf("PrivilegedCommands = %v, want update + 2 installs", sum.PrivilegedCommands)
	}
}

// A re-run with nothing to install asks for nothing: no sudo, no
// password, no privileged process at all.
func TestSetupRerunAsksForNoSudo(t *testing.T) {
	h := newAptHarness(t, "fixjq")
	tty, err := os.CreateTemp(t.TempDir(), "tty")
	if err != nil {
		t.Fatalf("tty: %v", err)
	}
	defer tty.Close()
	h.app.TTYFile = tty

	if code, _ := h.run(t, "--yes", "--only", "fixjq"); code != ExitOK {
		t.Fatalf("first run exit = %d\n%s", code, h.stderr.String())
	}
	h.mu.Lock()
	h.privileged = nil
	h.mu.Unlock()

	code, sum := h.run(t, "--yes", "--only", "fixjq")
	if code != ExitOK {
		t.Fatalf("re-run exit = %d, want 0\n%s", code, h.stderr.String())
	}
	if calls := h.privCalls(); len(calls) != 0 {
		t.Errorf("re-run spawned privileged commands %v; an empty batch must ask for nothing", calls)
	}
	if sum == nil || sum.Present != 1 {
		t.Errorf("re-run summary = %+v, want the tool present", sum)
	}
}

// Interactive mode confirms the batch once. Declining runs no
// privileged install and exits 5 with the commands reported.
func TestSetupInteractiveDeclineExits5(t *testing.T) {
	h := newAptHarness(t, "fixjq")
	tty, err := os.CreateTemp(t.TempDir(), "tty")
	if err != nil {
		t.Fatalf("tty: %v", err)
	}
	defer tty.Close()
	if _, err := tty.WriteString("n\n"); err != nil {
		t.Fatalf("tty write: %v", err)
	}
	if _, err := tty.Seek(0, 0); err != nil {
		t.Fatalf("tty seek: %v", err)
	}
	h.app.TTYFile = tty

	code, sum := h.run(t, "--only", "fixjq")
	if code != ExitNeedsPrivilege {
		t.Fatalf("exit = %d, want 5\nstderr:\n%s", code, h.stderr.String())
	}
	if n := countContaining(h.privCalls(), "install -y"); n != 0 {
		t.Errorf("a privileged install ran after the user declined: %v", h.privCalls())
	}
	if sum == nil || !sum.NeedsPrivilege {
		t.Errorf("summary = %+v, want needs_privilege", sum)
	}
}

// Non-interactive with unusable sudo: exit 5, and the manual commands
// are in the envelope — the run reports instead of hanging.
func TestSetupNonInteractiveSudoRefusalExits5(t *testing.T) {
	h := newAptHarness(t, "fixjq")
	h.refuseSudo = true
	h.app.IsTTY = func() bool { return false }

	code, sum := h.run(t, "--non-interactive", "--only", "fixjq")
	if code != ExitNeedsPrivilege {
		t.Fatalf("exit = %d, want 5\nstderr:\n%s", code, h.stderr.String())
	}
	if sum == nil || len(sum.Results) != 1 || !sum.Results[0].NeedsPrivilege {
		t.Fatalf("summary = %+v, want one needs_privilege result", sum)
	}
	if !strings.Contains(sum.Results[0].Command, "install -y fixjq") {
		t.Errorf("result command = %q, want the manual install command", sum.Results[0].Command)
	}
}

// M1: a positional tool name is a selection, not decoration.
func TestSetupPositionalArgActsAsOnly(t *testing.T) {
	h := newSetupHarness(t,
		toolSpec{name: "demo", category: "utility"},
		toolSpec{name: "other", category: "utility"},
	)
	code := h.app.Run([]string{"setup", "--json", "demo"})
	if code != ExitOK {
		t.Fatalf("exit = %d\n%s", code, h.stderr.String())
	}
	var sum summaryOutput
	if err := json.Unmarshal(h.stdout.Bytes(), &sum); err != nil {
		t.Fatalf("parse summary: %v", err)
	}
	if len(sum.Results) != 1 || sum.Results[0].Name != "demo" {
		t.Errorf("results = %+v, want only demo installed", sum.Results)
	}
}

// M1's contradiction: naming a tool positionally and excluding it is
// a usage error.
func TestSetupPositionalExcludeConflictIsUsage(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "demo", category: "utility"})
	code := h.app.Run([]string{"setup", "demo", "--exclude", "demo"})
	if code != ExitUsage {
		t.Errorf("exit = %d, want 2 (usage)\n%s", code, h.stderr.String())
	}
}

// M2: drift without --force exits 6, and the resume command carries
// --force — following it must repair, not loop.
func TestSetupDriftResumeCommandCarriesForce(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "tool", category: "utility", provides: "tool", minVersion: "1.0.0"})
	if code, _ := h.run(t, "--only", "tool"); code != ExitOK {
		t.Fatalf("install exit = %d\n%s", code, h.stderr.String())
	}
	if err := os.Remove(filepath.Join(h.binDir, "tool")); err != nil {
		t.Fatalf("remove binary: %v", err)
	}
	code, sum := h.run(t, "--only", "tool")
	if code != ExitVerifyFailed {
		t.Fatalf("drift run exit = %d, want 6\n%s", code, h.stderr.String())
	}
	if sum == nil || !strings.Contains(sum.ResumeCommand, "--force") {
		t.Errorf("resume command = %q, want it to carry --force", sum.ResumeCommand)
	}
	// And following it repairs.
	if code, _ := h.run(t, "--only", "tool", "--force"); code != ExitOK {
		t.Errorf("repair exit = %d, want 0\n%s", code, h.stderr.String())
	}
}

// M3: state reaches disk after each verified tool, so an interrupted
// run keeps its progress. The assertion reads the file, not memory.
func TestSetupInterruptKeepsVerifiedProgress(t *testing.T) {
	h := newSetupHarness(t,
		toolSpec{name: "aaa", category: "utility"},
		toolSpec{name: "bbb", category: "utility"},
	)
	ctx, cancel := context.WithCancel(context.Background())
	h.app.Context = ctx
	h.app.Registry.Register(manifest.StrategyGo, installerFunc{
		dest: h.binDir,
		fn: func(ctx context.Context, a installer.Action) error {
			if a.Tool == "bbb" {
				cancel()
				return ctx.Err()
			}
			return h.install(ctx, a)
		},
	})

	code, sum := h.run(t, "--only", "aaa", "--only", "bbb")
	if code != ExitInterrupted {
		t.Fatalf("exit = %d, want 130\n%s", code, h.stderr.String())
	}
	if sum == nil || !sum.Interrupted {
		t.Fatalf("summary = %+v, want interrupted", sum)
	}
	if !strings.Contains(sum.ResumeCommand, "bbb") {
		t.Errorf("resume command = %q, want it to name the unfinished tool", sum.ResumeCommand)
	}
	entries := h.stateEntries(t)
	if _, ok := entries["aaa"]; !ok {
		t.Errorf("state.json does not record aaa after the interrupt: %v", entries)
	}
}

// B5: an env.sh that cannot be written fails the run. Exit 0 here
// would claim a finished setup whose shell cannot find the tools.
func TestSetupEnvWriteFailureExits6(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "demo", category: "utility"})
	if err := os.MkdirAll(h.home, 0o755); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	// A foreign env.sh: no ownership header, so envgen refuses it.
	if err := os.WriteFile(filepath.Join(h.home, "env.sh"), []byte("# mine, do not touch\n"), 0o644); err != nil {
		t.Fatalf("write foreign env.sh: %v", err)
	}
	code, sum := h.run(t, "--only", "demo")
	if code != ExitVerifyFailed {
		t.Fatalf("exit = %d, want 6\n%s", code, h.stderr.String())
	}
	if sum == nil || sum.EnvError == "" {
		t.Errorf("summary = %+v, want env_error recorded", sum)
	}
	if sum.OK {
		t.Error("summary claims ok despite the env failure")
	}
}

// --json-file: the envelope lands in the file, stdout stays human.
func TestSetupJSONFile(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "demo", category: "utility"})
	path := filepath.Join(t.TempDir(), "result.json")
	code := h.app.Run([]string{"setup", "--json-file", path, "--only", "demo"})
	if code != ExitOK {
		t.Fatalf("exit = %d\n%s", code, h.stderr.String())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read json file: %v", err)
	}
	var sum summaryOutput
	if err := json.Unmarshal(data, &sum); err != nil {
		t.Fatalf("json file does not parse: %v", err)
	}
	if !sum.OK || sum.Installed != 1 {
		t.Errorf("file summary = %+v, want ok with 1 installed", sum)
	}
	if strings.HasPrefix(strings.TrimSpace(h.stdout.String()), "{") {
		t.Errorf("stdout holds JSON under --json-file; it must stay human:\n%s", h.stdout.String())
	}
}

// A tool whose dependency failed does not run: running it would stack
// a second, misleading failure on the real one. It reports
// skipped-blocked, the run exits 6, and the resume command names it.
func TestSetupBlockedByFailedDependency(t *testing.T) {
	h := newSetupHarness(t,
		toolSpec{name: "base", category: "utility"},
		toolSpec{name: "top", category: "utility", deps: []string{"base"}},
	)
	h.app.Registry.Register(manifest.StrategyGo, installerFunc{
		dest: h.binDir,
		fn: func(ctx context.Context, a installer.Action) error {
			if a.Tool == "base" {
				return errors.New("base exploded")
			}
			return h.install(ctx, a)
		},
	})
	code, sum := h.run(t, "--only", "top")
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
	if byName["base"].Status != outcomeFailed {
		t.Errorf("base status = %s, want failed", byName["base"].Status)
	}
	if byName["top"].Status != outcomeSkippedBlocked {
		t.Errorf("top status = %s, want skipped-blocked (it must not run on a failed dependency)", byName["top"].Status)
	}
	if !strings.Contains(sum.ResumeCommand, "top") {
		t.Errorf("resume command = %q, want it to name the blocked tool", sum.ResumeCommand)
	}
	for _, c := range h.invocations() {
		if c == "top" {
			t.Error("the blocked tool's installer ran")
		}
	}
}

// A transient failure gets one deferred retry at the end of the run,
// after the rest of the work has had time to change the conditions.
func TestSetupDeferredRetryRecoversTransientFailure(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "flaky", category: "utility"})
	attempts := 0
	h.app.Registry.Register(manifest.StrategyGo, installerFunc{
		dest: h.binDir,
		fn: func(ctx context.Context, a installer.Action) error {
			attempts++
			if attempts == 1 {
				return errors.New("download failed: connection reset by peer")
			}
			return h.install(ctx, a)
		},
	})
	code, sum := h.run(t, "--only", "flaky")
	if code != ExitOK {
		t.Fatalf("exit = %d, want 0 after the deferred retry\n%s", code, h.stderr.String())
	}
	if attempts != 2 {
		t.Errorf("installer attempts = %d, want 2 (first try + deferred retry)", attempts)
	}
	if sum == nil || sum.Installed != 1 {
		t.Errorf("summary = %+v, want the tool installed", sum)
	}
}

// plantAes puts a fake aes binary where the bootstrap installs the
// real one, so the fresh-shell check has something to find.
func plantAes(t *testing.T, h *setupHarness) string {
	t.Helper()
	bin := filepath.Join(h.home, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatalf("mkdir aes bin: %v", err)
	}
	path := filepath.Join(bin, "aes")
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho aes 0.0.0-test\n"), 0o755); err != nil {
		t.Fatalf("plant aes: %v", err)
	}
	return path
}

// freshLogin runs a login shell with an empty environment — the exact
// assertion the one-command promise is judged by.
func freshLogin(t *testing.T, home, shell string) string {
	t.Helper()
	out, err := osexec.Command("env", "-i", "HOME="+home, shell, "-lc", "command -v aes").Output()
	if err != nil {
		t.Fatalf("fresh %s login shell cannot find aes: %v (output %q)", shell, err, out)
	}
	return strings.TrimSpace(string(out))
}

// A bare HOME has no .profile, and a login shell reads .profile, not
// .bashrc. Linking only the interactive rc left `bash -lc` unable to
// find aes after a setup that reported success. The link must create
// the login file, and a fresh login shell must find aes through it.
func TestSetupBareHomeLoginShellFindsAes(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "demo", category: "utility"})
	home := filepath.Dir(h.home)
	aesPath := plantAes(t, h)

	if _, err := os.Stat(filepath.Join(home, ".profile")); !os.IsNotExist(err) {
		t.Fatalf("fixture HOME is not bare: .profile exists")
	}
	code, sum := h.run(t, "--only", "demo")
	if code != ExitOK {
		t.Fatalf("exit = %d\n%s", code, h.stderr.String())
	}
	if sum == nil || !sum.FreshShellOK {
		t.Fatalf("summary = %+v, want fresh_shell_ok", sum)
	}
	if sum.LoginShellRC != filepath.Join(home, ".profile") {
		t.Errorf("login_shell_rc = %q, want %q", sum.LoginShellRC, filepath.Join(home, ".profile"))
	}
	if got := freshLogin(t, home, "bash"); got != aesPath {
		t.Errorf("fresh login shell found aes at %q, want %q", got, aesPath)
	}

	// Idempotent: a second run appends no second block anywhere.
	if code, _ := h.run(t, "--only", "demo"); code != ExitOK {
		t.Fatalf("second run exit = %d\n%s", code, h.stderr.String())
	}
	for _, rc := range []string{".bashrc", ".profile"} {
		body, err := os.ReadFile(filepath.Join(home, rc))
		if err != nil {
			t.Fatalf("read %s: %v", rc, err)
		}
		if n := strings.Count(string(body), shellBlockStart); n != 1 {
			t.Errorf("%s holds %d aes blocks after two setups, want 1", rc, n)
		}
	}
}

// bash reads ONE login file: .bash_profile before .profile. When the
// user already has .bash_profile, the link belongs there — a block in
// .profile would sit in a file bash never opens — and the user's own
// content stays untouched.
func TestSetupBashProfilePreferredOverProfile(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "demo", category: "utility"})
	home := filepath.Dir(h.home)
	aesPath := plantAes(t, h)
	if err := os.WriteFile(filepath.Join(home, ".bash_profile"), []byte("# user content\nexport EDITOR=vim\n"), 0o644); err != nil {
		t.Fatalf("write .bash_profile: %v", err)
	}
	code, sum := h.run(t, "--only", "demo")
	if code != ExitOK {
		t.Fatalf("exit = %d\n%s", code, h.stderr.String())
	}
	if sum == nil || sum.LoginShellRC != filepath.Join(home, ".bash_profile") {
		t.Fatalf("login_shell_rc = %q, want .bash_profile", sum.LoginShellRC)
	}
	body, err := os.ReadFile(filepath.Join(home, ".bash_profile"))
	if err != nil {
		t.Fatalf("read .bash_profile: %v", err)
	}
	if !strings.Contains(string(body), "export EDITOR=vim") {
		t.Errorf("user content lost from .bash_profile:\n%s", body)
	}
	if got := freshLogin(t, home, "bash"); got != aesPath {
		t.Errorf("fresh login shell found aes at %q, want %q", got, aesPath)
	}
}

// The zsh half of the same contract: .zprofile is what `zsh -lc`
// reads.
func TestSetupZshLoginShellFindsAes(t *testing.T) {
	zsh, err := osexec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh not installed on this host")
	}
	h := newSetupHarness(t, toolSpec{name: "demo", category: "utility"})
	t.Setenv("SHELL", zsh)
	home := filepath.Dir(h.home)
	aesPath := plantAes(t, h)

	code, sum := h.run(t, "--only", "demo")
	if code != ExitOK {
		t.Fatalf("exit = %d\n%s", code, h.stderr.String())
	}
	if sum == nil || sum.LoginShellRC != filepath.Join(home, ".zprofile") {
		t.Fatalf("login_shell_rc = %q, want .zprofile", sum.LoginShellRC)
	}
	if got := freshLogin(t, home, zsh); got != aesPath {
		t.Errorf("fresh zsh login shell found aes at %q, want %q", got, aesPath)
	}
}

// timestamp_timeout=0 defeats sudo-once by the machine's own policy:
// `sudo -v` succeeds and the next command asks again. The run must say
// so — in the summary JSON and on stderr, with the remedy — instead of
// letting repeated prompts contradict the one-password promise in
// silence. aes reports the policy; it does not change sudoers.
func TestSetupReportsSudoThatDoesNotCache(t *testing.T) {
	h := newAptHarness(t, "fixjq")
	h.noCache = true
	tty, err := os.CreateTemp(t.TempDir(), "tty")
	if err != nil {
		t.Fatalf("tty: %v", err)
	}
	defer tty.Close()
	h.app.TTYFile = tty

	code, sum := h.run(t, "--yes", "--only", "fixjq")
	if code != ExitOK {
		t.Fatalf("exit = %d, want 0 (the fake sudo still runs commands)\nstderr:\n%s", code, h.stderr.String())
	}
	if sum == nil || !sum.SudoNoCache {
		t.Fatalf("summary = %+v, want sudo_no_cache set", sum)
	}
	for _, want := range []string{"timestamp_timeout=0", "sudo visudo", "does not change sudoers"} {
		if !strings.Contains(h.stderr.String(), want) {
			t.Errorf("stderr does not mention %q:\n%s", want, h.stderr.String())
		}
	}
}

// The control case: a sudo whose cache sticks earns no warning. A
// detector that fires on healthy machines teaches users to ignore it.
func TestSetupSilentWhenSudoCaches(t *testing.T) {
	h := newAptHarness(t, "fixjq")
	tty, err := os.CreateTemp(t.TempDir(), "tty")
	if err != nil {
		t.Fatalf("tty: %v", err)
	}
	defer tty.Close()
	h.app.TTYFile = tty

	code, sum := h.run(t, "--yes", "--only", "fixjq")
	if code != ExitOK {
		t.Fatalf("exit = %d, want 0\nstderr:\n%s", code, h.stderr.String())
	}
	if sum == nil || sum.SudoNoCache {
		t.Fatalf("summary = %+v, want sudo_no_cache unset on a caching sudo", sum)
	}
	if strings.Contains(h.stderr.String(), "timestamp_timeout") {
		t.Errorf("healthy sudo drew the no-cache warning:\n%s", h.stderr.String())
	}
}

// Two setups cannot interleave on one AES_HOME.
func TestSetupLockRefusesConcurrentRun(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "demo", category: "utility"})
	release, err := lockSetup(h.home)
	if err != nil {
		t.Fatalf("lock: %v", err)
	}
	defer release()
	code, _ := h.run(t, "--only", "demo")
	if code == ExitOK {
		t.Fatal("a second setup ran while the lock was held")
	}
	if !strings.Contains(h.stderr.String(), "another aes setup") {
		t.Errorf("stderr does not explain the lock:\n%s", h.stderr.String())
	}
}

// The batch's repair lines come from the installer's own repair
// sequence: the printed batch must name every privileged command
// the preamble may run, including the --fix-broken step the
// configure step can fall through to. A hardcoded configure line
// here would leave that second command running unprinted.
func TestBatchCommandsPrintsTheFullDpkgRepairSequence(t *testing.T) {
	t.Parallel()

	batch := &privilegeBatch{
		repairDpkg: true,
		works:      []installer.AptWork{{Tool: "jq", InstallCommand: "env DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=a apt-get -o DPkg::Lock::Timeout=120 install -y jq"}},
	}
	cmds := batchCommands(batch)

	repair := installer.DpkgRepairCommands()
	if len(cmds) < len(repair) {
		t.Fatalf("batchCommands = %v, want the repair sequence first", cmds)
	}
	for i, c := range repair {
		if cmds[i] != "sudo "+c {
			t.Errorf("batchCommands[%d] = %q, want %q (the installer's repair sequence, under sudo)", i, cmds[i], "sudo "+c)
		}
	}
	// The repair leads, then the one index refresh, then the install.
	joined := strings.Join(cmds, "\n")
	if strings.Index(joined, "--fix-broken") > strings.Index(joined, " update") {
		t.Errorf("batchCommands = %v, want the whole repair sequence before the index refresh", cmds)
	}
}

// C-4: when the repair plan carries reinst-required reinstalls, the
// printed batch names them — under sudo, before configure — because
// the preamble runs exactly those commands and no privileged
// command runs unprinted (I14).
func TestBatchCommandsPrintsReinstRequiredReinstalls(t *testing.T) {
	t.Parallel()

	reinstall := "env DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=a apt-get -o DPkg::Lock::Timeout=120 install -y --reinstall golang-1.22-src"
	batch := &privilegeBatch{
		repairDpkg:     true,
		repairCommands: append([]string{reinstall}, installer.DpkgRepairCommands()...),
		works:          []installer.AptWork{{Tool: "go", InstallCommand: "apt-get install -y golang-go"}},
	}
	cmds := batchCommands(batch)
	if len(cmds) == 0 || cmds[0] != "sudo "+reinstall {
		t.Fatalf("batchCommands = %v, want the reinst-required reinstall first, under sudo", cmds)
	}
	joined := strings.Join(cmds, "\n")
	if strings.Index(joined, "--reinstall golang-1.22-src") > strings.Index(joined, "dpkg --configure -a") {
		t.Errorf("batchCommands = %v, want the reinstall before configure", cmds)
	}
}

// The printed batch must not name the same physical apt source twice:
// two tools sharing one repository produce one keyring write and one
// list write in the plan the user approves (retest B-1).
func TestBatchCommandsDedupeSharedAptSource(t *testing.T) {
	t.Parallel()

	shared := []string{
		"rm -f -- /etc/apt/sources.list.d/node.list /usr/share/keyrings/node-archive-keyring.gpg",
		"install -D -m 644 /tmp/k.gpg /usr/share/keyrings/aes-apt-source-x.gpg",
		"install -D -m 644 /tmp/s.list /etc/apt/sources.list.d/aes-apt-source-x.list",
	}
	batch := &privilegeBatch{works: []installer.AptWork{
		{Tool: "node", SourceID: "x", SourceCommands: shared, InstallCommand: "apt-get install -y nodejs"},
		{Tool: "npm", SourceID: "x", SourceCommands: []string{
			"rm -f -- /etc/apt/sources.list.d/npm.list /usr/share/keyrings/npm-archive-keyring.gpg",
			shared[1], shared[2],
		}, InstallCommand: "apt-get install -y nodejs"},
	}}
	cmds := batchCommands(batch)
	keyrings, lists := 0, 0
	for _, c := range cmds {
		if strings.Contains(c, "aes-apt-source-x.gpg") {
			keyrings++
		}
		if strings.Contains(c, "aes-apt-source-x.list") {
			lists++
		}
	}
	if keyrings != 1 || lists != 1 {
		t.Errorf("batch names the shared keyring %d times and list %d times, want 1 each: %v", keyrings, lists, cmds)
	}
}

// A wrong sudo password ends the privileged half of the run at the
// one establishment attempt: exit 5, no per-tool re-prompts, no
// privileged command executed. The retest measured the opposite —
// the batch `sudo -v` failed, then every apt tool prompted on its
// own (15 prompts), the deferred pass prompted again, and the run
// exited 6 as if apt itself had failed (B-5).
func TestSetupWrongSudoPasswordExits5Once(t *testing.T) {
	h := newAptHarness(t, "fixjq", "fixbat")
	h.authFail = true
	tty, err := os.CreateTemp(t.TempDir(), "tty")
	if err != nil {
		t.Fatalf("tty: %v", err)
	}
	defer tty.Close()
	h.app.TTYFile = tty

	code, sum := h.run(t, "--yes", "--only", "fixjq", "--only", "fixbat")
	if code != ExitNeedsPrivilege {
		t.Fatalf("exit = %d, want 5 (a human step is outstanding)\nstderr:\n%s", code, h.stderr.String())
	}
	if sum == nil || !sum.NeedsPrivilege {
		t.Fatalf("summary = %+v, want needs_privilege", sum)
	}
	calls := h.privCalls()
	if n := countContaining(calls, "sudo -v"); n != 1 {
		t.Errorf("sudo -v ran %d times, want exactly 1 establishment attempt: %v", n, calls)
	}
	if n := countContaining(calls, "apt-get"); n != 0 {
		t.Errorf("%d apt-get commands ran after authentication failed, want 0: %v", n, calls)
	}
	// Nothing may run after the failed establishment: the calls
	// before `sudo -v` are the validity probes that lead to it.
	for i, c := range calls {
		if c == "sudo -v" && i != len(calls)-1 {
			t.Errorf("privileged calls continued after the failed sudo -v: %v", calls)
		}
	}
	if !strings.Contains(h.stderr.String(), "sudo authentication failed") {
		t.Errorf("stderr does not name the authentication failure:\n%s", h.stderr.String())
	}
	for _, r := range sum.Results {
		if !r.NeedsPrivilege {
			t.Errorf("tool %s = %+v, want needs_privilege", r.Name, r)
		}
	}
}

// newAptSourceHarness is an aptHarness whose single tool declares a
// third-party apt source served by srvURL. failFirst makes the
// keyring fetch fail that many times before succeeding — the
// transient staging failure of the retest observation.
func newAptSourceHarness(t *testing.T, srv *httptest.Server, sumHex string) *aptHarness {
	t.Helper()
	tmp := t.TempDir()
	catRoot := filepath.Join(tmp, "catalog")
	binDir := filepath.Join(tmp, "bin")
	dir := filepath.Join(catRoot, "utility", "fixnode")
	for _, d := range []string{dir, binDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	content := "name: fixnode\ndescription: fixture fixnode\ncategory: utility\n" +
		"provides: [fixnode]\n" +
		"install:\n  darwin:\n    strategy: package\n    manager: brew\n    package: fixnode\n" +
		"  linux:\n    strategy: package\n    manager: apt\n    package: fixnode\n" +
		"    apt_source:\n      url: https://deb.example.test/node nodistro main\n" +
		"      keyring_url: " + srv.URL + "/gpg\n" +
		"      keyring_sha256: " + sumHex + "\n"
	if err := os.WriteFile(filepath.Join(dir, "tool.yaml"), []byte(content), 0o644); err != nil {
		t.Fatalf("write tool.yaml: %v", err)
	}

	h := &aptHarness{
		home:   filepath.Join(tmp, ".aes"),
		binDir: binDir,
		stdout: &bytes.Buffer{},
		stderr: &bytes.Buffer{},
	}
	h.pkg = &installer.PackageInstaller{
		IsRoot:     func() bool { return false },
		HTTPClient: srv.Client(),
		RunUnprivileged: func(_ context.Context, cmd string) (exec.Result, error) {
			return exec.Result{ExitCode: 0}, nil
		},
		RunPrivileged: func(_ context.Context, cmd string) (exec.Result, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.privileged = append(h.privileged, cmd)
			h.stderrAtCall = append(h.stderrAtCall, h.stderr.String())
			switch {
			case cmd == "sudo -n true":
				if h.credsValid {
					return exec.Result{ExitCode: 0}, nil
				}
				return exec.Result{ExitCode: 1, Stderr: "sudo: a password is required"},
					errors.New("sudo: a password is required")
			case cmd == "sudo -v":
				h.credsValid = true
				return exec.Result{ExitCode: 0}, nil
			}
			if strings.Contains(cmd, "install -y") {
				fields := strings.Fields(cmd)
				name := fields[len(fields)-1]
				_ = os.WriteFile(filepath.Join(h.binDir, name),
					[]byte("#!/bin/sh\necho "+name+" 1.0.0\n"), 0o755)
			}
			return exec.Result{ExitCode: 0}, nil
		},
	}
	h.app = &App{
		In:          strings.NewReader(""),
		Out:         h.stdout,
		Err:         h.stderr,
		Home:        h.home,
		Host:        &platform.Host{OS: platform.OSLinux, Arch: platform.ArchAMD64, Manager: platform.ManagerApt},
		CatalogRoot: catRoot,
		IsTTY:       func() bool { return true },
	}
	h.app.Registry = installer.NewRegistry(filepath.Join(h.home, "bin"))
	h.app.Registry.Register(manifest.StrategyPackage, h.pkg)
	t.Setenv("HOME", tmp)
	t.Setenv("SHELL", "/bin/bash")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return h
}

// A transient keyring-fetch failure must not silently shrink the
// privilege plan. The retest's first fresh attempt printed a plan
// missing the apt_source steps for several tools and only the
// resume plan was complete (observation under #65): the batch
// retries a failed staging once, so one dropped fetch cannot
// produce a plan the user approves that is not the plan that runs.
func TestStagingTransientFailureStillCompletesPlan(t *testing.T) {
	keyring := append([]byte{0x99}, []byte("fake-binary-keyring")...)
	sum := sha256.Sum256(keyring)
	hits := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if hits == 1 {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(keyring)
	}))
	t.Cleanup(srv.Close)

	h := newAptSourceHarness(t, srv, hex.EncodeToString(sum[:]))
	tty, err := os.CreateTemp(t.TempDir(), "tty")
	if err != nil {
		t.Fatalf("tty: %v", err)
	}
	defer tty.Close()
	h.app.TTYFile = tty

	code, sumOut := h.run(t, "--yes", "--only", "fixnode")
	if code != ExitOK {
		t.Fatalf("exit = %d, want 0 after the staging retry\nstderr:\n%s", code, h.stderr.String())
	}
	if sumOut == nil || !sumOut.OK {
		t.Fatalf("summary = %+v, want ok", sumOut)
	}
	if hits < 2 {
		t.Errorf("keyring fetched %d times, want a retry after the transient 404", hits)
	}
	if n := countContaining(h.privCalls(), "aes-apt-source-"); n == 0 {
		t.Errorf("the shared apt source was never installed: %v", h.privCalls())
	}
}

// A staging failure that does not clear is named before any sudo
// prompt: the plan excludes the tool, the user is told so up front,
// and the tool fails with the staging error rather than a surprise
// mid-run.
func TestStagingPermanentFailureWarnsBeforeSudo(t *testing.T) {
	keyring := append([]byte{0x99}, []byte("fake-binary-keyring")...)
	sum := sha256.Sum256(keyring)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	h := newAptSourceHarness(t, srv, hex.EncodeToString(sum[:]))
	tty, err := os.CreateTemp(t.TempDir(), "tty")
	if err != nil {
		t.Fatalf("tty: %v", err)
	}
	defer tty.Close()
	h.app.TTYFile = tty

	code, _ := h.run(t, "--yes", "--only", "fixnode")
	if code == ExitOK {
		t.Fatalf("exit = 0 with an unfetchable keyring\nstderr:\n%s", h.stderr.String())
	}
	if !strings.Contains(h.stderr.String(), "privileged plan excludes") {
		t.Errorf("stderr does not warn that the plan excludes the tool:\n%s", h.stderr.String())
	}
	if n := countContaining(h.privCalls(), "sudo -v"); n != 0 {
		t.Errorf("sudo was asked %d times for a plan with no work in it", n)
	}
}
