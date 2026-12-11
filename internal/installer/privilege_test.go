package installer

import (
	"bytes"
	"context"
	"errors"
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
