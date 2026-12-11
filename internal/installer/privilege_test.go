package installer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/quangdang46/agents_environment_setup/internal/exec"
	"github.com/quangdang46/agents_environment_setup/internal/manifest"
)

// --yes means "I am at a terminal, don't ask me". The commands are
// still printed first (I14); what --yes suppresses is only the
// question. Before the mode was threaded through, --yes reached
// nothing and every apt tool asked anyway.
func TestYesModePrintsButNeverPrompts(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	unpriv, priv := rec.installers()
	reads := 0
	var out bytes.Buffer
	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		RunPrivileged:   priv,
		Mode:            ModeYes,
		IsRoot:          func() bool { return false },
		In: readerFunc(func([]byte) (int, error) {
			reads++
			return 0, io.EOF
		}),
		Out: &out,
	}

	if err := p.Install(context.Background(), pkgAction(manifest.ManagerApt, "jq")); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if reads != 0 {
		t.Errorf("--yes read stdin %d times; it must not ask", reads)
	}
	if !strings.Contains(out.String(), "install -y jq") {
		t.Errorf("--yes did not print the command before running it:\n%s", out.String())
	}
	install := findCall(rec.privileged, "install -y jq")
	if !strings.HasPrefix(install, "sudo ") || strings.HasPrefix(install, "sudo -n ") {
		t.Errorf("privileged install = %q, want plain sudo under --yes (the password prompt is sudo's own, once)", install)
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// B4: an interactive confirmation read from a pipe that is open and
// silent blocks forever. The installer must refuse before reading
// when its input cannot be a terminal, and report the command
// instead of hanging.
func TestAuthorizeRefusesSilentPipeInsteadOfHanging(t *testing.T) {
	t.Parallel()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	defer r.Close()
	defer w.Close() // held open and silent: the hang shape

	rec := &recorder{}
	unpriv, priv := rec.installers()
	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		RunPrivileged:   priv,
		Mode:            ModeInteractive,
		IsRoot:          func() bool { return false },
		In:              r,
		Out:             io.Discard,
	}

	done := make(chan error, 1)
	go func() { done <- p.Install(context.Background(), pkgAction(manifest.ManagerApt, "jq")) }()
	select {
	case err := <-done:
		var pe *exec.PrivilegeError
		if !errors.As(err, &pe) {
			t.Fatalf("error = %v, want a PrivilegeError", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Install blocked reading a silent pipe — the B4 hang")
	}
	if len(rec.privileged) != 0 {
		t.Errorf("privileged runner ran %v without confirmation", rec.privileged)
	}
}

// The index refresh happens once per run, however many apt tools the
// run installs. Per-tool refreshes of the same index are pure cost,
// and skipping the refresh entirely is what made fresh machines fail
// with "Unable to locate package" for packages that exist.
func TestAptUpdateRunsOncePerRun(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	unpriv, priv := rec.installers()
	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		RunPrivileged:   priv,
		IsRoot:          func() bool { return true },
		Out:             io.Discard,
	}
	for _, pkg := range []string{"jq", "bat", "tmux"} {
		if err := p.Install(context.Background(), pkgAction(manifest.ManagerApt, pkg)); err != nil {
			t.Fatalf("Install %s: %v", pkg, err)
		}
	}
	updates := 0
	for _, c := range rec.unprivileged {
		if strings.Contains(c, " update") {
			updates++
		}
	}
	if updates != 1 {
		t.Errorf("apt-get update ran %d times for 3 installs, want 1: %v", updates, rec.unprivileged)
	}
}

// A transient apt failure (a mirror hiccup, a lock that outlived its
// timeout) retries once; the same failure is not dressed as a
// privilege problem.
func TestAptTransientFailureRetriesOnce(t *testing.T) {
	// Not parallel: collapses the shared retry delays.
	prev := aptRetryDelays
	aptRetryDelays = []time.Duration{0, 0, 0}
	defer func() { aptRetryDelays = prev }()

	installs := 0
	p := &PackageInstaller{
		IsRoot: func() bool { return true },
		Out:    io.Discard,
		RunUnprivileged: func(_ context.Context, cmd string) (exec.Result, error) {
			if strings.Contains(cmd, "install -y") {
				installs++
				if installs == 1 {
					return exec.Result{ExitCode: 100, Stderr: "E: Failed to fetch http://archive.ubuntu.com 502 Bad Gateway"},
						exec.ErrFailed
				}
			}
			return exec.Result{ExitCode: 0}, nil
		},
	}
	if err := p.Install(context.Background(), pkgAction(manifest.ManagerApt, "jq")); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if installs != 2 {
		t.Errorf("install attempts = %d, want 2 (first try + one retry)", installs)
	}
}

// B6: with working sudo, an apt failure is an apt failure. Mapping it
// to a PrivilegeError (exit 5) tells the user to run by hand a
// command that fails identically by hand, and hides dpkg's diagnosis.
func TestAptFailureWithWorkingSudoIsNotAPrivilegeError(t *testing.T) {
	t.Parallel()

	p := &PackageInstaller{
		IsRoot:         func() bool { return false },
		NonInteractive: true,
		Out:            io.Discard,
		RunUnprivileged: func(context.Context, string) (exec.Result, error) {
			return exec.Result{ExitCode: 0}, nil
		},
		RunPrivileged: func(_ context.Context, cmd string) (exec.Result, error) {
			if strings.Contains(cmd, "install -y") {
				return exec.Result{ExitCode: 100, Stderr: "E: Unable to locate package jq"}, exec.ErrFailed
			}
			return exec.Result{ExitCode: 0}, nil
		},
	}
	err := p.Install(context.Background(), pkgAction(manifest.ManagerApt, "jq"))
	if err == nil {
		t.Fatal("expected the apt failure")
	}
	var pe *exec.PrivilegeError
	if errors.As(err, &pe) {
		t.Errorf("apt failure reported as PrivilegeError %v; exit 5 would misdiagnose it", err)
	}
	if !strings.Contains(err.Error(), "Unable to locate package") {
		t.Errorf("error = %v, want dpkg's own diagnosis", err)
	}
}

// The keepalive refreshes credentials while a run is in flight and
// stops when told to.
func TestSudoKeepaliveRefreshesAndStops(t *testing.T) {
	t.Parallel()

	var muCount int
	done := make(chan struct{}, 64)
	p := &PackageInstaller{
		IsRoot:            func() bool { return false },
		KeepaliveInterval: 5 * time.Millisecond,
		Out:               io.Discard,
		RunPrivileged: func(_ context.Context, cmd string) (exec.Result, error) {
			if cmd == "sudo -n true" {
				muCount++
				done <- struct{}{}
			}
			return exec.Result{ExitCode: 0}, nil
		},
	}
	stop := p.StartKeepalive(context.Background())
	for i := 0; i < 3; i++ {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("keepalive tick %d never arrived", i)
		}
	}
	stop()
	before := muCount
	time.Sleep(30 * time.Millisecond)
	if muCount != before {
		t.Errorf("keepalive kept running after stop: %d -> %d", before, muCount)
	}
}

// ValidateSudo establishes credentials with one `sudo -v` when the
// cache is cold, and does nothing when it is already warm.
func TestValidateSudoOnce(t *testing.T) {
	t.Parallel()

	var calls []string
	valid := false
	p := &PackageInstaller{
		IsRoot: func() bool { return false },
		Mode:   ModeYes,
		Out:    io.Discard,
		RunPrivileged: func(_ context.Context, cmd string) (exec.Result, error) {
			calls = append(calls, cmd)
			if cmd == "sudo -n true" && !valid {
				return exec.Result{ExitCode: 1, Stderr: "sudo: a password is required"}, exec.ErrFailed
			}
			if cmd == "sudo -v" {
				valid = true
			}
			return exec.Result{ExitCode: 0}, nil
		},
	}
	if err := p.ValidateSudo(context.Background()); err != nil {
		t.Fatalf("ValidateSudo: %v", err)
	}
	// Second call: credentials are warm, no second sudo -v.
	if err := p.ValidateSudo(context.Background()); err != nil {
		t.Fatalf("ValidateSudo (warm): %v", err)
	}
	vCount := 0
	for _, c := range calls {
		if c == "sudo -v" {
			vCount++
		}
	}
	if vCount != 1 {
		t.Errorf("sudo -v ran %d times, want 1: %v", vCount, calls)
	}
}

// The dpkg repair step leads the preamble when the audit found
// half-configured state: installing into a broken dpkg state fails
// every tool for a reason none of them caused.
func TestRunAptPreambleRepairsDpkgFirst(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	unpriv, priv := rec.installers()
	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		RunPrivileged:   priv,
		Preauthorized:   true,
		IsRoot:          func() bool { return false },
		Out:             io.Discard,
	}
	works := []AptWork{{Tool: "jq", InstallCommand: aptInstallJQ}}
	if err := p.RunAptPreamble(context.Background(), works, true, "sudo dpkg --configure -a"); err != nil {
		t.Fatalf("RunAptPreamble: %v", err)
	}
	if len(rec.privileged) == 0 || !strings.Contains(rec.privileged[0], "dpkg --configure -a") {
		t.Errorf("privileged = %v, want the dpkg repair first", rec.privileged)
	}
	if n := countPriv(rec.privileged, " update"); n != 1 {
		t.Errorf("update ran %d times in the preamble, want 1", n)
	}
}

// SudoCacheWorks is the probe that tells sudo-once apart from a
// timestamp_timeout=0 machine: the password is accepted, the cache
// never sticks, and `sudo -n true` fails immediately after `sudo -v`
// succeeded. Root trivially "caches" — there is no password to repeat.
func TestSudoCacheWorksDetectsTimestampTimeoutZero(t *testing.T) {
	t.Parallel()

	noCache := &PackageInstaller{
		IsRoot: func() bool { return false },
		RunPrivileged: func(_ context.Context, cmd string) (exec.Result, error) {
			if cmd == "sudo -n true" {
				return exec.Result{ExitCode: 1, Stderr: "sudo: a password is required"},
					errors.New("sudo: a password is required")
			}
			return exec.Result{ExitCode: 0}, nil
		},
	}
	if err := noCache.ValidateSudo(context.Background()); err != nil {
		t.Fatalf("ValidateSudo on a no-cache sudo: %v (the password itself is fine)", err)
	}
	if noCache.SudoCacheWorks(context.Background()) {
		t.Error("SudoCacheWorks = true, want false when sudo -n true fails right after sudo -v")
	}

	caching := &PackageInstaller{
		IsRoot: func() bool { return false },
		RunPrivileged: func(_ context.Context, cmd string) (exec.Result, error) {
			return exec.Result{ExitCode: 0}, nil
		},
	}
	if !caching.SudoCacheWorks(context.Background()) {
		t.Error("SudoCacheWorks = false, want true when sudo -n true succeeds")
	}

	root := &PackageInstaller{IsRoot: func() bool { return true }}
	if !root.SudoCacheWorks(context.Background()) {
		t.Error("SudoCacheWorks = false for root, want true")
	}
}

func countPriv(calls []string, substr string) int {
	n := 0
	for _, c := range calls {
		if strings.Contains(c, substr) {
			n++
		}
	}
	return n
}

// ---------------------------------------------------------------------------
// R10: an apt command killed by its deadline mid-transaction leaves
// dpkg interrupted, and every apt tool after it fails until someone
// repairs the state. Measured on the clean-machine full run: the npm
// install was killed at the old 10-minute ceiling mid-unpack, and
// seven later apt tools plus the whole rerun failed with "dpkg was
// interrupted". The repair has to happen inside the run, between the
// failed attempt and exactly one retry.

// interruptedDpkgOutput is apt's own diagnosis of the state a killed
// apt leaves behind.
const interruptedDpkgOutput = "E: dpkg was interrupted, you must manually run 'dpkg --configure -a' to correct the problem"

// callIndex returns the index of the first call containing substr, or -1.
func callIndex(calls []string, substr string) int {
	for i, c := range calls {
		if strings.Contains(c, substr) {
			return i
		}
	}
	return -1
}

func countCalls(calls []string, substr string) int {
	n := 0
	for _, c := range calls {
		if strings.Contains(c, substr) {
			n++
		}
	}
	return n
}

// A deadline kill during an install repairs dpkg and retries the
// install once, in that order — the repair between the two attempts
// is the whole mechanism.
func TestInstallTimeoutRepairsDpkgAndRetriesOnce(t *testing.T) {
	t.Parallel()

	var calls []string
	installs := 0
	p := &PackageInstaller{
		IsRoot: func() bool { return true },
		Out:    io.Discard,
		RunUnprivileged: func(_ context.Context, cmd string) (exec.Result, error) {
			calls = append(calls, cmd)
			if strings.Contains(cmd, "install -y") && !strings.Contains(cmd, "--fix-broken") {
				installs++
				if installs == 1 {
					return exec.Result{ExitCode: -1},
						fmt.Errorf("%w after 30m0s: %s", exec.ErrTimeout, cmd)
				}
			}
			return exec.Result{ExitCode: 0}, nil
		},
	}
	if err := p.Install(context.Background(), pkgAction(manifest.ManagerApt, "npm")); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if installs != 2 {
		t.Fatalf("install attempts = %d, want 2 (killed attempt + one retry): %v", installs, calls)
	}
	first := callIndex(calls, "install -y")
	repair := callIndex(calls, "dpkg --configure -a")
	if repair < 0 {
		t.Fatalf("no dpkg repair ran: %v", calls)
	}
	second := -1
	for i := repair + 1; i < len(calls); i++ {
		if strings.Contains(calls[i], "install -y") {
			second = i
			break
		}
	}
	if !(first < repair && repair < second) {
		t.Errorf("call order = %v, want install, then repair, then the retried install", calls)
	}
}

// An install that finds dpkg already interrupted (an earlier kill,
// another tool's crash) repairs and retries the same way: the
// diagnosis in the output, not only a timeout of this command,
// triggers the repair.
func TestInstallInterruptedOutputRepairsAndRetries(t *testing.T) {
	t.Parallel()

	var calls []string
	installs := 0
	p := &PackageInstaller{
		IsRoot: func() bool { return true },
		Out:    io.Discard,
		RunUnprivileged: func(_ context.Context, cmd string) (exec.Result, error) {
			calls = append(calls, cmd)
			if strings.Contains(cmd, "install -y") && !strings.Contains(cmd, "--fix-broken") {
				installs++
				if installs == 1 {
					return exec.Result{ExitCode: 100, Stderr: interruptedDpkgOutput}, exec.ErrFailed
				}
			}
			return exec.Result{ExitCode: 0}, nil
		},
	}
	if err := p.Install(context.Background(), pkgAction(manifest.ManagerApt, "tmux")); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if installs != 2 {
		t.Errorf("install attempts = %d, want 2: %v", installs, calls)
	}
	if n := countCalls(calls, "dpkg --configure -a"); n != 1 {
		t.Errorf("dpkg repair ran %d times, want 1: %v", n, calls)
	}
}

// When the repair itself cannot finish, the install reports its
// original failure with the repair's diagnosis attached — and stops.
// A repair loop would repeat a state dpkg already said it cannot
// fix, and a second install attempt would fail identically.
func TestInstallRepairFailureReturnsOriginalWithoutLooping(t *testing.T) {
	t.Parallel()

	var calls []string
	p := &PackageInstaller{
		IsRoot: func() bool { return true },
		Out:    io.Discard,
		RunUnprivileged: func(_ context.Context, cmd string) (exec.Result, error) {
			calls = append(calls, cmd)
			switch {
			case strings.Contains(cmd, "--fix-broken"):
				return exec.Result{ExitCode: 100, Stderr: "E: Unable to correct problems, you have held broken packages"}, exec.ErrFailed
			case strings.Contains(cmd, "dpkg --configure -a"):
				return exec.Result{ExitCode: 1, Stderr: "dpkg: error processing package node-es-abstract (--configure): package is in a very bad inconsistent state"}, exec.ErrFailed
			case strings.Contains(cmd, "install -y"):
				return exec.Result{ExitCode: -1},
					fmt.Errorf("%w after 30m0s: %s", exec.ErrTimeout, cmd)
			}
			return exec.Result{ExitCode: 0}, nil
		},
	}
	err := p.Install(context.Background(), pkgAction(manifest.ManagerApt, "npm"))
	if err == nil {
		t.Fatal("expected the install to fail when the repair cannot finish")
	}
	if !errors.Is(err, exec.ErrTimeout) {
		t.Errorf("error = %v, want the original timeout as the headline", err)
	}
	if !strings.Contains(err.Error(), "dpkg repair also failed") ||
		!strings.Contains(err.Error(), "held broken packages") {
		t.Errorf("error = %v, want the repair's own diagnosis attached", err)
	}
	if n := countCalls(calls, "install -y"); n != 2 {
		// One killed install + the fix-broken command, which also
		// spells "install -y". A retried install would make 3.
		t.Errorf("install-shaped commands = %d, want 2 (the killed install and --fix-broken, no retry): %v", n, calls)
	}
	if n := countCalls(calls, "dpkg --configure -a"); n != 1 {
		t.Errorf("configure ran %d times, want 1 (no repair loop): %v", n, calls)
	}
	if n := countCalls(calls, "--fix-broken"); n != 1 {
		t.Errorf("--fix-broken ran %d times, want 1: %v", n, calls)
	}
}

// The privileged path repairs through the same mode-respecting step:
// non-interactive means the repair also runs under sudo -n, never a
// fresh prompt.
func TestPrivilegedInstallRepairsAndRetriesUnderSudoDashN(t *testing.T) {
	t.Parallel()

	var calls []string
	installs := 0
	p := &PackageInstaller{
		IsRoot:         func() bool { return false },
		NonInteractive: true,
		Out:            io.Discard,
		RunUnprivileged: func(context.Context, string) (exec.Result, error) {
			return exec.Result{ExitCode: 0}, nil
		},
		RunPrivileged: func(_ context.Context, cmd string) (exec.Result, error) {
			calls = append(calls, cmd)
			if strings.Contains(cmd, "install -y") && !strings.Contains(cmd, "--fix-broken") {
				installs++
				if installs == 1 {
					return exec.Result{ExitCode: 100, Stderr: interruptedDpkgOutput}, exec.ErrFailed
				}
			}
			return exec.Result{ExitCode: 0}, nil
		},
	}
	if err := p.Install(context.Background(), pkgAction(manifest.ManagerApt, "zsh")); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if installs != 2 {
		t.Fatalf("install attempts = %d, want 2: %v", installs, calls)
	}
	repair := ""
	for _, c := range calls {
		if strings.Contains(c, "dpkg --configure -a") {
			repair = c
		}
	}
	if repair == "" {
		t.Fatalf("no repair among privileged calls %v", calls)
	}
	if !strings.HasPrefix(repair, "sudo -n ") {
		t.Errorf("repair = %q, want it under sudo -n in non-interactive mode", repair)
	}
}

// A sudo refusal is classified before any repair or retry, even when
// the output also mentions interrupted dpkg: the refusal is the
// failure a human fixes by running the command, and a retry here
// would be a second password prompt wearing a repair's clothes.
func TestSudoRefusalIsNotRepairedOrRetried(t *testing.T) {
	t.Parallel()

	var calls []string
	p := &PackageInstaller{
		IsRoot:         func() bool { return false },
		NonInteractive: true,
		Out:            io.Discard,
		RunUnprivileged: func(context.Context, string) (exec.Result, error) {
			return exec.Result{ExitCode: 0}, nil
		},
		RunPrivileged: func(_ context.Context, cmd string) (exec.Result, error) {
			calls = append(calls, cmd)
			if strings.Contains(cmd, "install -y") {
				return exec.Result{ExitCode: 1, Stderr: "sudo: a password is required\n" + interruptedDpkgOutput},
					errors.New("sudo: a password is required")
			}
			return exec.Result{ExitCode: 0}, nil
		},
	}
	err := p.Install(context.Background(), pkgAction(manifest.ManagerApt, "jq"))
	var pe *exec.PrivilegeError
	if !errors.As(err, &pe) {
		t.Fatalf("error = %v, want a PrivilegeError", err)
	}
	if n := countCalls(calls, "install -y"); n != 1 {
		t.Errorf("install ran %d times, want 1 (no retry after a refusal): %v", n, calls)
	}
	if n := countCalls(calls, "dpkg --configure -a"); n != 0 {
		t.Errorf("repair ran %d times after a sudo refusal, want 0: %v", n, calls)
	}
}

// The index refresh gets the same self-repair: an update that finds
// interrupted dpkg state repairs it and refreshes once more, instead
// of failing every tool in the run at the preamble.
func TestEnsureAptUpdateRepairsInterruptedDpkg(t *testing.T) {
	t.Parallel()

	var calls []string
	updates := 0
	p := &PackageInstaller{
		IsRoot: func() bool { return true },
		Out:    io.Discard,
		RunUnprivileged: func(_ context.Context, cmd string) (exec.Result, error) {
			calls = append(calls, cmd)
			if strings.Contains(cmd, " update") {
				updates++
				if updates == 1 {
					return exec.Result{ExitCode: 100, Stderr: interruptedDpkgOutput}, exec.ErrFailed
				}
			}
			return exec.Result{ExitCode: 0}, nil
		},
	}
	if err := p.EnsureAptUpdate(context.Background(), "sudo apt-get update"); err != nil {
		t.Fatalf("EnsureAptUpdate: %v", err)
	}
	if updates != 2 {
		t.Errorf("update ran %d times, want 2 (failed attempt + post-repair retry): %v", updates, calls)
	}
	if n := countCalls(calls, "dpkg --configure -a"); n != 1 {
		t.Errorf("repair ran %d times, want 1: %v", n, calls)
	}
	if !p.aptUpdated {
		t.Error("aptUpdated = false after a successful post-repair refresh")
	}
}

// The repair sequence: configure first; --fix-broken only when
// configure fails or still reports broken state. A clean configure
// is the whole repair.
func TestRepairDpkgSequence(t *testing.T) {
	t.Parallel()

	run := func(t *testing.T, configure func() (exec.Result, error), fixBroken func() (exec.Result, error)) ([]string, error) {
		t.Helper()
		var calls []string
		p := &PackageInstaller{
			IsRoot: func() bool { return true },
			Out:    io.Discard,
			RunUnprivileged: func(_ context.Context, cmd string) (exec.Result, error) {
				// Detection reads (reinst-required query, audit) are
				// not repair steps: answer them clean and keep them
				// out of the step list the assertions judge.
				if strings.HasPrefix(cmd, "dpkg-query") || cmd == "dpkg --audit" {
					return exec.Result{ExitCode: 0}, nil
				}
				calls = append(calls, cmd)
				if strings.Contains(cmd, "--fix-broken") {
					return fixBroken()
				}
				return configure()
			},
		}
		err := p.RepairDpkg(context.Background(), "sudo dpkg --configure -a")
		return calls, err
	}
	ok := func() (exec.Result, error) { return exec.Result{ExitCode: 0}, nil }

	t.Run("clean configure is the whole repair", func(t *testing.T) {
		calls, err := run(t, ok, ok)
		if err != nil {
			t.Fatalf("RepairDpkg: %v", err)
		}
		if len(calls) != 1 || !strings.Contains(calls[0], "dpkg --configure -a") {
			t.Errorf("calls = %v, want only the configure step", calls)
		}
	})

	t.Run("configure still reporting broken state falls through to fix-broken", func(t *testing.T) {
		calls, err := run(t, func() (exec.Result, error) {
			return exec.Result{ExitCode: 0, Stderr: "package node-es-abstract is not configured yet"}, nil
		}, ok)
		if err != nil {
			t.Fatalf("RepairDpkg: %v", err)
		}
		if len(calls) != 2 || !strings.Contains(calls[1], "--fix-broken") {
			t.Errorf("calls = %v, want configure then --fix-broken", calls)
		}
	})

	t.Run("failed configure falls through to fix-broken", func(t *testing.T) {
		calls, err := run(t, func() (exec.Result, error) {
			return exec.Result{ExitCode: 1, Stderr: "dpkg: error processing package x (--configure)"}, exec.ErrFailed
		}, ok)
		if err != nil {
			t.Fatalf("RepairDpkg: %v", err)
		}
		if len(calls) != 2 || !strings.Contains(calls[1], "--fix-broken") {
			t.Errorf("calls = %v, want configure then --fix-broken", calls)
		}
	})

	t.Run("both steps failing reports both diagnoses", func(t *testing.T) {
		_, err := run(t, func() (exec.Result, error) {
			return exec.Result{ExitCode: 1, Stderr: "dpkg: error processing package x (--configure)"}, exec.ErrFailed
		}, func() (exec.Result, error) {
			return exec.Result{ExitCode: 100, Stderr: "E: Unable to correct problems"}, exec.ErrFailed
		})
		if err == nil {
			t.Fatal("expected the repair to fail")
		}
		if !strings.Contains(err.Error(), "error processing package x") ||
			!strings.Contains(err.Error(), "Unable to correct problems") {
			t.Errorf("error = %v, want both steps' diagnoses", err)
		}
	})
}

// A mid-run repair is contingent work the privilege batch could not
// list — the timeout that made it necessary had not happened when
// the batch was printed. I14 still holds: each repair command is
// printed immediately before it runs, so the runner must observe
// the announcement already in the output when it is invoked.
func TestRepairDpkgPrintsCommandsBeforeRunning(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	var printedAtCall []bool
	p := &PackageInstaller{
		IsRoot: func() bool { return true },
		Out:    &out,
		RunUnprivileged: func(_ context.Context, cmd string) (exec.Result, error) {
			// Detection reads run unprivileged and unprinted; only
			// repair steps carry the print-before-run contract.
			if strings.HasPrefix(cmd, "dpkg-query") || cmd == "dpkg --audit" {
				return exec.Result{ExitCode: 0}, nil
			}
			printedAtCall = append(printedAtCall,
				strings.Contains(out.String(), "running repair command: "+cmd))
			if strings.Contains(cmd, "--fix-broken") {
				return exec.Result{ExitCode: 0}, nil
			}
			return exec.Result{ExitCode: 0, Stderr: "package x is not configured yet"}, nil
		},
	}
	if err := p.RepairDpkg(context.Background(), "sudo dpkg --configure -a"); err != nil {
		t.Fatalf("RepairDpkg: %v", err)
	}
	if len(printedAtCall) != 2 {
		t.Fatalf("repair ran %d steps, want 2 (configure + fix-broken)", len(printedAtCall))
	}
	for i, printed := range printedAtCall {
		if !printed {
			t.Errorf("repair step %d ran before its command was printed; output:\n%s", i, out.String())
		}
	}
}

// The exported repair list is what the CLI prints in the privilege
// batch, so its shape is a contract: configure first, then the
// fix-broken step carrying the same env pin and lock timeout as
// every other apt command.
func TestDpkgRepairCommandsShape(t *testing.T) {
	t.Parallel()

	cmds := DpkgRepairCommands()
	if len(cmds) != 2 {
		t.Fatalf("DpkgRepairCommands = %v, want 2 commands", cmds)
	}
	if cmds[0] != "env DEBIAN_FRONTEND=noninteractive dpkg --configure -a" {
		t.Errorf("first repair command = %q", cmds[0])
	}
	want := "env DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=a apt-get -o DPkg::Lock::Timeout=120 install -y --fix-broken"
	if cmds[1] != want {
		t.Errorf("second repair command = %q, want %q", cmds[1], want)
	}
}

// C-4 (retest round 2): dpkg killed mid-unpack leaves a package
// reinst-required (iHR). Configure cannot pass it (its dependent
// reports the package "not installed") and --fix-broken dies on
// apt's internal error; reinstalling the flagged package is the
// one move that clears the state. The repair must therefore
// reinstall each reinst-required package BEFORE configure, and
// converge without a human.
func TestRepairDpkgReinstRequired(t *testing.T) {
	t.Parallel()

	srcReinstalled := false
	var steps []string
	p := &PackageInstaller{
		IsRoot: func() bool { return true },
		Out:    io.Discard,
		RunUnprivileged: func(_ context.Context, cmd string) (exec.Result, error) {
			switch {
			case strings.HasPrefix(cmd, "dpkg-query"):
				if srcReinstalled {
					return exec.Result{Stdout: "ii  golang-1.22-src\nii  golang-1.22-go\n"}, nil
				}
				return exec.Result{Stdout: "iHR golang-1.22-src\niU  golang-1.22-go\n"}, nil
			case cmd == "dpkg --audit":
				if srcReinstalled {
					return exec.Result{ExitCode: 0}, nil
				}
				return exec.Result{Stdout: "The following packages are in a mess due to serious problems during\ninstallation.  They must be reinstalled for them (and any packages\nthat depend on them) to function properly:\n golang-1.22-src      Go programming language - source files\n"}, nil
			case strings.Contains(cmd, "--reinstall golang-1.22-src"):
				steps = append(steps, "reinstall-src")
				srcReinstalled = true
				return exec.Result{ExitCode: 0}, nil
			case strings.Contains(cmd, "--fix-broken"):
				steps = append(steps, "fix-broken")
				if !srcReinstalled {
					return exec.Result{ExitCode: 100, Stderr: "E: Internal Error, No file name for golang-1.22-go:amd64"}, exec.ErrFailed
				}
				return exec.Result{ExitCode: 0}, nil
			case strings.Contains(cmd, "dpkg --configure -a"):
				steps = append(steps, "configure")
				if !srcReinstalled {
					return exec.Result{ExitCode: 1, Stderr: "dpkg: dependency problems prevent configuration of golang-1.22-go:\n golang-1.22-go depends on golang-1.22-src; however:\n  Package golang-1.22-src is not installed."}, exec.ErrFailed
				}
				return exec.Result{ExitCode: 0}, nil
			}
			return exec.Result{ExitCode: 0}, nil
		},
	}
	if err := p.RepairDpkg(context.Background(), "sudo dpkg --configure -a"); err != nil {
		t.Fatalf("RepairDpkg on iHR state: %v", err)
	}
	if len(steps) != 2 || steps[0] != "reinstall-src" || steps[1] != "configure" {
		t.Errorf("repair steps = %v, want [reinstall-src configure] (reinstall first, then configure converges)", steps)
	}
}

// The plan the batch prints must name the reinstalls: one command
// per reinst-required package, before configure. Detection reads
// dpkg-query's R flag, with the audit section as fallback.
func TestDpkgRepairPlanNamesReinstalls(t *testing.T) {
	t.Parallel()

	p := &PackageInstaller{
		Out: io.Discard,
		RunUnprivileged: func(_ context.Context, cmd string) (exec.Result, error) {
			if strings.HasPrefix(cmd, "dpkg-query") {
				return exec.Result{Stdout: "iHR golang-1.22-src\nii  jq\niHR golang-1.22-src\nrc  oldpkg\n"}, nil
			}
			return exec.Result{ExitCode: 0}, nil
		},
	}
	plan := p.DpkgRepairPlan(context.Background())
	if len(plan) != 3 {
		t.Fatalf("plan = %v, want [reinstall configure fix-broken]", plan)
	}
	want := "env DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=a apt-get -o DPkg::Lock::Timeout=120 install -y --reinstall golang-1.22-src"
	if plan[0] != want {
		t.Errorf("plan[0] = %q, want %q", plan[0], want)
	}
	if plan[1] != dpkgRepairCommand || plan[2] != dpkgFixBrokenCommand {
		t.Errorf("plan tail = %v, want the base sequence", plan[1:])
	}
}

func TestParseReinstRequired(t *testing.T) {
	t.Parallel()

	query := "iHR golang-1.22-src\nii  jq\niU  golang-1.22-go\nrc  oldpkg\niFR halfpkg\n"
	if got := parseReinstRequiredQuery(query); len(got) != 2 || got[0] != "golang-1.22-src" || got[1] != "halfpkg" {
		t.Errorf("parseReinstRequiredQuery = %v, want [golang-1.22-src halfpkg]", got)
	}
	audit := "The following packages are in a mess due to serious problems during\ninstallation.  They must be reinstalled for them (and any packages\nthat depend on them) to function properly:\n golang-1.22-src      Go programming language - source files\n\nThe following packages have been triggered, but the trigger processing\n has not yet been done:\n libc-bin\n"
	if got := parseReinstRequiredAudit(audit); len(got) != 1 || got[0] != "golang-1.22-src" {
		t.Errorf("parseReinstRequiredAudit = %v, want [golang-1.22-src]", got)
	}
}

// An audit that errors while printing the interrupted diagnosis is
// evidence of broken state, not a clean bill: reading err as "no
// repair needed" is how a rerun walked back into the cascade.
func TestDpkgNeedsRepair(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		res  exec.Result
		err  error
		want bool
	}{
		{"clean audit", exec.Result{ExitCode: 0}, nil, false},
		{"audit lists half-configured packages", exec.Result{Stdout: "The following packages are only half configured:\n node-es-abstract\n"}, nil, true},
		{"audit errors with the interrupted diagnosis", exec.Result{ExitCode: 100, Stderr: interruptedDpkgOutput}, exec.ErrFailed, true},
		{"audit error text carries the marker", exec.Result{ExitCode: 100}, errors.New("dpkg was interrupted"), true},
		{"audit fails without any marker", exec.Result{ExitCode: 1, Stderr: "dpkg: error: cannot open audit file"}, exec.ErrFailed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &PackageInstaller{
				Out: io.Discard,
				RunUnprivileged: func(_ context.Context, cmd string) (exec.Result, error) {
					if cmd != "dpkg --audit" {
						t.Errorf("unexpected command %q", cmd)
					}
					return tc.res, tc.err
				},
			}
			if got := p.DpkgNeedsRepair(context.Background()); got != tc.want {
				t.Errorf("DpkgNeedsRepair = %v, want %v", got, tc.want)
			}
		})
	}
}
