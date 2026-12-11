package installer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/quangdang46/agents_environment_setup/internal/exec"
	"github.com/quangdang46/agents_environment_setup/internal/manifest"
	"github.com/quangdang46/agents_environment_setup/internal/platform"
)

// recorder captures what the installer actually tried to run, split by which
// runner it reached. Asserting on this rather than on an error value is the
// point: a test that only checked the error would still pass if the command
// had already been executed.
type recorder struct {
	unprivileged []string
	privileged   []string
	authAsked    []string
	privErr      error
	unprivErr    error
}

func (r *recorder) installers() (unpriv, priv func(context.Context, string) (exec.Result, error)) {
	unpriv = func(_ context.Context, cmd string) (exec.Result, error) {
		r.unprivileged = append(r.unprivileged, cmd)
		return exec.Result{ExitCode: 0}, r.unprivErr
	}
	priv = func(_ context.Context, cmd string) (exec.Result, error) {
		r.privileged = append(r.privileged, cmd)
		return exec.Result{ExitCode: 0}, r.privErr
	}
	return unpriv, priv
}

// The exact apt spellings the installer runs. The environment pin and
// the lock timeout are part of the contract: a one-command run cannot
// answer debconf dialogs, and a busy dpkg lock is not a broken machine.
const (
	aptUpdateCmd = "env DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=a apt-get -o DPkg::Lock::Timeout=120 update"
	aptInstallJQ = "env DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=a apt-get -o DPkg::Lock::Timeout=120 install -y jq"
)

// findCall returns the first recorded command containing substr.
func findCall(calls []string, substr string) string {
	for _, c := range calls {
		if strings.Contains(c, substr) {
			return c
		}
	}
	return ""
}

func pkgAction(manager, pkg string) Action {
	return Action{
		Tool: "jq",
		Target: manifest.Target{
			Strategy: manifest.StrategyPackage,
			Manager:  manager,
			Package:  pkg,
		},
		Host: &platform.Host{OS: platform.OSLinux, Arch: platform.ArchAMD64},
	}
}

// A failed apt install must carry dpkg's OWN words, because dpkg's reason is
// the whole diagnosis.
//
// Measured 2026-10-21 on the Layer 2 container proof: `aes setup --force` on
// git-lfs reported "command failed with exit code 100" and nothing else.
// dpkg's line was "old git-lfs package pre-removal script subprocess returned
// error exit status 1" — the package's pre-removal script needs the very
// binary the reinstall is restoring. A user cannot tell that apart from "the
// network was down" without dpkg's line.
func TestAptFailureCarriesDpkgOwnOutput(t *testing.T) {
	t.Parallel()

	dpkg := "dpkg: error processing archive git-lfs_3.4.1-1ubuntu0.4_amd64.deb (--unpack):\n" +
		" new git-lfs package pre-removal script subprocess returned error exit status 1"

	p := &PackageInstaller{
		RunUnprivileged: func(_ context.Context, cmd string) (exec.Result, error) {
			return exec.Result{ExitCode: 100, Stderr: dpkg}, exec.ErrFailed
		},
		IsRoot: func() bool { return true },
		Out:    io.Discard,
	}

	err := p.Install(context.Background(), pkgAction(manifest.ManagerApt, "git-lfs"))
	if err == nil {
		t.Fatal("expected an error from a failing apt install")
	}
	if !strings.Contains(err.Error(), "pre-removal script subprocess returned error exit status 1") {
		t.Errorf("error does not carry dpkg's own explanation:\n%v", err)
	}
}

// A successful install must not carry anything: the detail is for failures,
// and a line of noise on a green run is a line nobody reads.
func TestAptSuccessCarriesNoFailureDetail(t *testing.T) {
	t.Parallel()

	p := &PackageInstaller{
		RunUnprivileged: func(_ context.Context, cmd string) (exec.Result, error) {
			return exec.Result{ExitCode: 0}, nil
		},
		IsRoot: func() bool { return true },
		Out:    io.Discard,
	}

	if err := p.Install(context.Background(), pkgAction(manifest.ManagerApt, "jq")); err != nil {
		t.Fatalf("Install: %v", err)
	}
}

func TestBrewNeverEscalates(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	unpriv, priv := rec.installers()

	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		RunPrivileged:   priv,
		IsRoot:          func() bool { return false },
		Out:             io.Discard,
	}

	if err := p.Install(context.Background(), pkgAction(manifest.ManagerBrew, "jq")); err != nil {
		t.Fatalf("Install: %v", err)
	}

	if len(rec.unprivileged) != 1 || rec.unprivileged[0] != "brew install jq" {
		t.Errorf("unprivileged calls = %v, want [\"brew install jq\"]", rec.unprivileged)
	}
	if len(rec.privileged) != 0 {
		t.Errorf("privileged runner was reached for brew: %v", rec.privileged)
	}
	if rec.authAsked != nil {
		t.Errorf("brew asked for authorization: %v", rec.authAsked)
	}
}

// TestAptInteractiveWithoutConfirmationDoesNotRun is invariant I14 in test
// form: the command is printed, but nothing runs.
func TestAptInteractiveWithoutConfirmationDoesNotRun(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	unpriv, priv := rec.installers()

	var out strings.Builder
	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		RunPrivileged:   priv,
		IsRoot:          func() bool { return false },
		In:              strings.NewReader(""), // EOF: nobody answered
		Out:             &out,
	}

	err := p.Install(context.Background(), pkgAction(manifest.ManagerApt, "jq"))
	if err == nil {
		t.Fatal("expected an error when confirmation is absent")
	}
	if !errors.Is(err, exec.ErrNeedsPrivilege) {
		t.Errorf("error = %v, want a PrivilegeError", err)
	}
	if len(rec.privileged) != 0 {
		t.Fatalf("privileged runner ran %v despite no confirmation — this is the bug this test exists for", rec.privileged)
	}
	// The command must still have been printed: the user has to be able to
	// see what was declined.
	if !strings.Contains(out.String(), "install -y jq") {
		t.Errorf("command was not printed; output was:\n%s", out.String())
	}
}

func TestAptInteractiveDeclined(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	unpriv, priv := rec.installers()

	var out strings.Builder
	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		RunPrivileged:   priv,
		IsRoot:          func() bool { return false },
		In:              strings.NewReader("n\n"),
		Out:             &out,
	}

	if err := p.Install(context.Background(), pkgAction(manifest.ManagerApt, "jq")); !errors.Is(err, exec.ErrNeedsPrivilege) {
		t.Errorf("error = %v, want a PrivilegeError", err)
	}
	if len(rec.privileged) != 0 {
		t.Errorf("privileged runner ran %v after an explicit no", rec.privileged)
	}
}

func TestAptInteractiveConfirmedRuns(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	unpriv, priv := rec.installers()

	var out strings.Builder
	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		RunPrivileged:   priv,
		IsRoot:          func() bool { return false },
		In:              strings.NewReader("y\n"),
		Out:             &out,
	}

	if err := p.Install(context.Background(), pkgAction(manifest.ManagerApt, "jq")); err != nil {
		t.Fatalf("Install: %v", err)
	}

	// The index refresh runs once, before the install, both under the
	// one confirmation.
	want := []string{"sudo " + aptUpdateCmd, "sudo " + aptInstallJQ}
	if len(rec.privileged) != len(want) || rec.privileged[0] != want[0] || rec.privileged[1] != want[1] {
		t.Errorf("privileged calls = %v, want %v", rec.privileged, want)
	}
	// Printed before running — the ordering is the guarantee.
	if strings.Index(out.String(), "install -y jq") < 0 {
		t.Errorf("command was not printed; output was:\n%s", out.String())
	}
}

func TestAptNonInteractiveUsesSudoDashN(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	unpriv, priv := rec.installers()

	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		RunPrivileged:   priv,
		NonInteractive:  true,
		IsRoot:          func() bool { return false },
		Out:             io.Discard,
	}

	if err := p.Install(context.Background(), pkgAction(manifest.ManagerApt, "jq")); err != nil {
		t.Fatalf("Install: %v", err)
	}

	want := []string{"sudo -n " + aptUpdateCmd, "sudo -n " + aptInstallJQ}
	if len(rec.privileged) != len(want) || rec.privileged[0] != want[0] || rec.privileged[1] != want[1] {
		t.Errorf("privileged calls = %v, want %v", rec.privileged, want)
	}
	if rec.authAsked != nil {
		t.Errorf("non-interactive mode prompted: %v", rec.authAsked)
	}
}

// TestAptNonInteractiveFailureDoesNotRetryOrHang pins term 2: a failing
// sudo -n stops the run. Exactly one attempt, and the command is printed so
// the user can finish it by hand.
func TestAptNonInteractiveFailureDoesNotRetryOrHang(t *testing.T) {
	t.Parallel()

	rec := &recorder{privErr: errors.New("sudo: a password is required")}
	unpriv, priv := rec.installers()

	var out strings.Builder
	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		RunPrivileged:   priv,
		NonInteractive:  true,
		IsRoot:          func() bool { return false },
		Out:             &out,
	}

	done := make(chan error, 1)
	go func() { done <- p.Install(context.Background(), pkgAction(manifest.ManagerApt, "jq")) }()

	select {
	case err := <-done:
		if !errors.Is(err, exec.ErrNeedsPrivilege) {
			t.Errorf("error = %v, want a PrivilegeError (the CLI maps this to exit 5)", err)
		}
		var pe *exec.PrivilegeError
		if !errors.As(err, &pe) {
			t.Fatalf("error = %v, want *exec.PrivilegeError", err)
		}
		if !pe.NonInteractive {
			t.Error("PrivilegeError.NonInteractive = false, want true")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Install blocked — non-interactive mode must never wait for a password")
	}

	// Exactly one attempt: a retry loop is how this hangs in CI.
	if len(rec.privileged) != 1 {
		t.Errorf("privileged runner called %d times, want exactly 1 (no retry loop)", len(rec.privileged))
	}
	if !strings.Contains(out.String(), "install -y jq") {
		t.Errorf("the manual command was not printed; output was:\n%s", out.String())
	}
}

func TestAptAsRootNeedsNoSudo(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	unpriv, priv := rec.installers()

	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		RunPrivileged:   priv,
		IsRoot:          func() bool { return true },
		Out:             io.Discard,
	}

	if err := p.Install(context.Background(), pkgAction(manifest.ManagerApt, "jq")); err != nil {
		t.Fatalf("Install: %v", err)
	}

	// Already root: no escalation question, so no sudo anywhere. This is the
	// container path that makes the sandbox tests work without a password.
	if len(rec.privileged) != 0 {
		t.Errorf("privileged calls = %v, want none: as root there is no escalation", rec.privileged)
	}
	want := []string{aptUpdateCmd, aptInstallJQ}
	if len(rec.unprivileged) != len(want) || rec.unprivileged[0] != want[0] || rec.unprivileged[1] != want[1] {
		t.Errorf("unprivileged calls = %v, want %v with no sudo", rec.unprivileged, want)
	}
	for _, c := range rec.unprivileged {
		if strings.Contains(c, "sudo") {
			t.Errorf("command %q escalates despite already being root", c)
		}
	}
}

// A forced install is a repair, and apt cannot be asked to repair with the
// command a first install uses.
//
// dpkg records "jq installed" from its own database, not from the filesystem.
// Deleting /usr/bin/jq without telling dpkg leaves the two disagreeing, and
// `apt-get install -y jq` then answers "jq is already the newest version",
// exits 0, and restores nothing. `--force` promises to correct exactly that
// disagreement, so with the first-install command it is a promise the strategy
// cannot keep: the run succeeds, the binary is still missing, and the tool is
// still broken.
//
// Measured in a fresh ubuntu:24.04 container, which is where this was found:
//
//	rm -f /usr/bin/jq
//	apt-get install -y jq             -> "already the newest version", still gone
//	apt-get install -y --reinstall jq -> /usr/bin/jq restored, 67512 bytes
func TestAptForceReinstallsRatherThanTrustingDpkg(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	unpriv, priv := rec.installers()

	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		RunPrivileged:   priv,
		IsRoot:          func() bool { return true },
		Out:             io.Discard,
	}

	action := pkgAction(manifest.ManagerApt, "jq")
	action.Force = true
	if err := p.Install(context.Background(), action); err != nil {
		t.Fatalf("Install: %v", err)
	}

	// Already root means the command carries no sudo, so it runs on the
	// UNprivileged path. Asserting on which runner it took is not a detail:
	// a command that needs no elevation has no business claiming an
	// Authorization, and routing it through the privileged runner would make
	// the gate mean nothing the first time it was handed something true.
	if len(rec.privileged) != 0 {
		t.Errorf("privileged calls = %v, want none: as root there is no escalation",
			rec.privileged)
	}
	// The repair asks dpkg which package owns the binary before it reinstalls
	// (see TestAptForceReinstallsThePackageThatOwnsTheBinary), so the
	// install command is the one that starts with apt-get, not simply the
	// first command run.
	install := findCall(rec.unprivileged, "install -y")
	if install == "" {
		t.Fatalf("no apt install among %v", rec.unprivileged)
	}
	if !strings.Contains(install, "--reinstall") {
		t.Errorf("forced apt command = %q, want --reinstall.\n"+
			"Without it apt trusts dpkg's database, reports the package as already "+
			"newest, and leaves a deleted binary deleted -- so --force repairs nothing",
			install)
	}
}

// A forced repair must reinstall the package that OWNS the binary, not only
// the one the manifest names.
//
// Measured 2026-10-21 on the Layer 2 container proof: `cargo` does not own
// /usr/bin/rustc (the `rustc` package does), `gnupg` does not own
// /usr/bin/gpg (the `gpg` package does), and `postgresql-18` does not own
// /usr/bin/psql (`postgresql-client-18` does). A first install works for all
// three, because the named package pulls the owner in as a dependency. A
// forced repair does not: --reinstall re-extracts the packages it is given
// and nothing else, so the binary the user lost is never restored and the
// repair reports success on a machine where the tool is still broken.
func TestAptForceReinstallsThePackageThatOwnsTheBinary(t *testing.T) {
	t.Parallel()

	var rec []string
	p := &PackageInstaller{
		RunUnprivileged: func(_ context.Context, cmd string) (exec.Result, error) {
			rec = append(rec, cmd)
			if strings.HasPrefix(cmd, "dpkg -S") {
				// dpkg answers with the package and the path it owns.
				return exec.Result{Stdout: "rustc: /usr/bin/rustc\n"}, nil
			}
			return exec.Result{ExitCode: 0}, nil
		},
		IsRoot: func() bool { return true },
		Out:    io.Discard,
	}

	action := pkgAction(manifest.ManagerApt, "cargo")
	action.Name = "rustc"
	action.Force = true
	if err := p.Install(context.Background(), action); err != nil {
		t.Fatalf("Install: %v", err)
	}

	install := findCall(rec, "install -y")
	if install == "" {
		t.Fatalf("no apt install among %v", rec)
	}
	if !strings.Contains(install, "rustc") {
		t.Errorf("forced apt command = %q, want it to name rustc.\n"+
			"The rustc package owns /usr/bin/rustc; reinstalling cargo alone restores "+
			"nothing and the repair reports success on a machine where the tool is still broken",
			install)
	}
	if !strings.Contains(install, "cargo") {
		t.Errorf("forced apt command = %q, want it to name the manifest's package too", install)
	}
}

// The negative control for the lookup itself: an ordinary FIRST install must
// not ask dpkg anything. The dependency chain brings the owner in, so the
// question is only worth asking when repairing.
func TestAptFirstInstallDoesNotAskDpkgWhoOwnsTheBinary(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	unpriv, priv := rec.installers()

	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		RunPrivileged:   priv,
		IsRoot:          func() bool { return true },
		Out:             io.Discard,
	}

	if err := p.Install(context.Background(), pkgAction(manifest.ManagerApt, "jq")); err != nil {
		t.Fatalf("Install: %v", err)
	}
	// The refresh and the install — and no owner lookup anywhere.
	if len(rec.unprivileged) != 2 {
		t.Fatalf("unprivileged calls = %v, want the update and the install", rec.unprivileged)
	}
	for _, c := range rec.unprivileged {
		if strings.Contains(c, "dpkg -S") {
			t.Errorf("a first install ran %q; the owner lookup is for a repair only", c)
		}
	}
}

// The negative control: the ordinary first install must NOT carry --reinstall.
// Adding it unconditionally would re-unpack every package on every setup run,
// which is slower and rewrites files that were fine.
func TestAptWithoutForceDoesNotReinstall(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	unpriv, priv := rec.installers()

	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		RunPrivileged:   priv,
		IsRoot:          func() bool { return true },
		Out:             io.Discard,
	}

	if err := p.Install(context.Background(), pkgAction(manifest.ManagerApt, "jq")); err != nil {
		t.Fatalf("Install: %v", err)
	}
	install := findCall(rec.unprivileged, "install -y")
	if install == "" {
		t.Fatalf("no apt install among %v", rec.unprivileged)
	}
	if strings.Contains(install, "--reinstall") {
		t.Errorf("a first install ran %q; --reinstall is for a repair only", install)
	}
}

// The privilege model has to survive the new flag. A forced apt install on a
// non-root machine must still go through the printed-and-confirmed path, and
// must still use `sudo -n` when nobody can answer.
func TestAptForceRespectsThePrivilegeModel(t *testing.T) {
	t.Parallel()

	t.Run("interactive is confirmed before anything runs", func(t *testing.T) {
		rec := &recorder{}
		unpriv, priv := rec.installers()
		var out bytes.Buffer
		p := &PackageInstaller{
			RunUnprivileged: unpriv,
			RunPrivileged:   priv,
			IsRoot:          func() bool { return false },
			In:              strings.NewReader("y\n"),
			Out:             &out,
		}
		action := pkgAction(manifest.ManagerApt, "jq")
		action.Force = true
		if err := p.Install(context.Background(), action); err != nil {
			t.Fatalf("Install: %v", err)
		}
		install := findCall(rec.privileged, "install -y")
		if install == "" || !strings.HasPrefix(install, "sudo ") {
			t.Fatalf("privileged = %v, want a confirmed sudo apt install", rec.privileged)
		}
		if !strings.Contains(install, "--reinstall") {
			t.Errorf("forced command %q lost --reinstall on the escalated path", install)
		}
		// The command is printed before the question, so what is about to run
		// is visible before anyone types anything.
		if !strings.Contains(out.String(), "--reinstall") {
			t.Errorf("the printed command does not mention --reinstall:\n%s", out.String())
		}
	})

	t.Run("non-interactive still uses sudo -n", func(t *testing.T) {
		rec := &recorder{}
		unpriv, priv := rec.installers()
		p := &PackageInstaller{
			RunUnprivileged: unpriv,
			RunPrivileged:   priv,
			IsRoot:          func() bool { return false },
			NonInteractive:  true,
			Out:             io.Discard,
		}
		action := pkgAction(manifest.ManagerApt, "jq")
		action.Force = true
		if err := p.Install(context.Background(), action); err != nil {
			t.Fatalf("Install: %v", err)
		}
		install := findCall(rec.privileged, "install -y")
		if !strings.HasPrefix(install, "sudo -n ") {
			t.Errorf("non-interactive command = %q, want it to start with `sudo -n`", install)
		}
		if !strings.Contains(install, "--reinstall") {
			t.Errorf("forced command %q lost --reinstall on the sudo -n path", install)
		}
	})
}

// I14 — "sudo never runs silently" — is an ORDERING claim, and ordering is the
// only part of it that is not a mechanism. The command must reach the user
// BEFORE a privileged process exists; everything else about the confirmation
// flow is just how that is achieved.
//
// Nothing tested the ordering. authorize() was exercised, and the code did
// print first, but "it printed first" is not the same claim as "it printed
// before the process was spawned", and a refactor that moved the print after
// the call would have kept every other test in this file green.
//
// The check is made inside the privileged runner, because that is the only
// moment the ordering can be observed: by the time Install returns, both
// things have happened and their order is unrecoverable.
func TestPrivilegedCommandIsPrintedBeforeAnythingRuns(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	// The exact string the user is shown, which is the sudo form — not `base`,
	// which is what actually gets executed.
	const shown = "sudo " + aptInstallJQ

	var sawPrint bool
	var ranWithoutPrinting bool
	var order []string

	p := &PackageInstaller{
		IsRoot:          func() bool { return false },
		In:              strings.NewReader("y\n"),
		Out:             &out,
		RunUnprivileged: func(context.Context, string) (exec.Result, error) { return exec.Result{}, nil },
		RunPrivileged: func(_ context.Context, cmd string) (exec.Result, error) {
			order = append(order, "run")
			sawPrint = strings.Contains(out.String(), shown)
			if !sawPrint {
				ranWithoutPrinting = true
			}
			return exec.Result{}, nil
		},
	}

	if err := p.Install(context.Background(), pkgAction(manifest.ManagerApt, "jq")); err != nil {
		t.Fatalf("Install: %v", err)
	}

	if ranWithoutPrinting {
		t.Errorf("a privileged process was spawned before the command reached the user.\n"+
			"order=%v\nprinted so far: %q\n"+
			"I14 is that the user sees what is about to run; a process that exists "+
			"before the print is a command that already ran, whatever it does next",
			order, out.String())
	}
	if !sawPrint {
		t.Error("the printed output never contained the command that was run")
	}
}

// The negative control, and the reason the first test is not vacuous: when the
// answer is no, nothing runs at all. An ordering test that passes because the
// privileged path was never reached proves nothing about order.
func TestNothingRunsWhenConfirmationIsDeclined(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	spawned := false

	p := &PackageInstaller{
		IsRoot:          func() bool { return false },
		In:              strings.NewReader("n\n"),
		Out:             &out,
		RunUnprivileged: func(context.Context, string) (exec.Result, error) { return exec.Result{}, nil },
		RunPrivileged: func(context.Context, string) (exec.Result, error) {
			spawned = true
			return exec.Result{}, nil
		},
	}

	err := p.Install(context.Background(), pkgAction(manifest.ManagerApt, "jq"))
	if err == nil {
		t.Fatal("declining the confirmation still reported success")
	}
	if spawned {
		t.Error("a privileged process ran after the user said no")
	}
	// Printed before the question, so the user could see what they refused.
	if !strings.Contains(out.String(), "install -y jq") {
		t.Errorf("the command was not shown to the user before asking:\n%s", out.String())
	}
}

func TestUnknownManagerIsNotDefaulted(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	unpriv, priv := rec.installers()

	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		RunPrivileged:   priv,
		IsRoot:          func() bool { return false },
		Out:             io.Discard,
	}

	err := p.Install(context.Background(), pkgAction("port", "jq"))
	if err == nil {
		t.Fatal("expected an error for an unknown manager")
	}
	if len(rec.privileged) != 0 || len(rec.unprivileged) != 0 {
		t.Errorf("a command ran for an unknown manager: %v %v", rec.unprivileged, rec.privileged)
	}
}

func TestMissingPackageIsRejected(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	unpriv, priv := rec.installers()

	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		RunPrivileged:   priv,
		IsRoot:          func() bool { return false },
		Out:             io.Discard,
	}

	if err := p.Install(context.Background(), pkgAction(manifest.ManagerBrew, "  ")); err == nil {
		t.Fatal("expected an error for a blank package name")
	}
	if len(rec.unprivileged) != 0 {
		t.Errorf("ran %v for a blank package", rec.unprivileged)
	}
}

func TestInjectedAuthorizeIsConsulted(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	unpriv, priv := rec.installers()

	var asked []string
	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		RunPrivileged:   priv,
		Authorize: func(_ context.Context, command string) error {
			asked = append(asked, command)
			return nil
		},
		IsRoot: func() bool { return false },
		Out:    io.Discard,
	}

	if err := p.Install(context.Background(), pkgAction(manifest.ManagerApt, "jq")); err != nil {
		t.Fatalf("Install: %v", err)
	}
	// Authorize receives the command without the sudo prefix: it is the
	// thing being authorized, not the wrapper.
	if len(asked) != 1 || asked[0] != aptInstallJQ {
		t.Errorf("Authorize saw %v, want [%q]", asked, aptInstallJQ)
	}
}

// The regression this guarded is now exec's, not ours. A truncated apt-get
// transcript once dropped the truncation marker, so a log shown to a user
// about to type a password read as complete when it was not. The mechanism that
// appends the marker now lives in internal/exec alongside the 1 MiB cap, and
// exec_test.go asserts both directions: a capped stream ends with the marker,
// and a complete one does not carry it. Deleting the local cappedWriter removes
// the second implementation rather than the coverage.

// ---------------------------------------------------------------------------
// The archive restore
//
// dpkg runs a package's maintainer scripts BEFORE it unpacks the new files,
// and a script that needs the very binary the reinstall is restoring fails
// when that binary is the thing the user lost. git-lfs's pre-removal script
// is `git lfs uninstall --skip-repo --system`.
//
// Measured 2026-10-22 in a fresh ubuntu:24.04 container:
//
//	rm -f /usr/bin/git-lfs
//	apt-get install -y --reinstall git-lfs
//	dpkg: warning: old git-lfs package pre-removal script subprocess returned error exit status 1
//	dpkg: trying script from the new package instead ...
//	dpkg: error processing archive .../git-lfs_3.4.1-1ubuntu0.4_amd64.deb (--unpack):
//	 new git-lfs package pre-removal script subprocess returned error exit status 1
//	E: Sub-process /usr/bin/dpkg returned an error code (1)
//
// The binary is never put back. --reinstall cannot fix this on its own; the
// file has to be on disk before dpkg starts. The package's own archive is
// where it comes from, and the archive is not in apt's cache afterwards —
// apt removes it when the transaction ends, and the failed transaction ends
// with /var/cache/apt/archives empty.

// fakeApt answers the two commands a forced apt repair makes before it
// installs: dpkg's "which package owns this file", and the archive fetch.
//
// The owner answer is what gates the restore. dpkg still recording the
// binary's owner is exactly the condition under which dpkg will run the
// package's pre-removal script — and that script is what fails when the file
// it needs is the file the user lost.
//
// The fetch writes a plausible archive into the temp directory the command
// names. The command carries the directory rather than relying on a working
// directory, because the installer runs commands through `sh -c` and never
// changes its own working directory — a download that landed in the wrong
// place would be a silent no-op rather than a failure.
func fakeApt(t *testing.T, owner, archiveName string, err error) func(context.Context, string) (exec.Result, error) {
	t.Helper()
	return func(_ context.Context, cmd string) (exec.Result, error) {
		if strings.HasPrefix(cmd, "dpkg -S") {
			if owner == "" {
				return exec.Result{ExitCode: 1, Stderr: "dpkg-query: no path found matching pattern"}, nil
			}
			// dpkg answers with the package and the path it owns, and the
			// owner lookup only believes a path whose base name is the binary
			// it asked about — so the answer has to carry that name.
			name := dpkgGlobName(cmd)
			return exec.Result{ExitCode: 0, Stdout: owner + ": /usr/bin/" + name + "\n"}, nil
		}
		if !strings.Contains(cmd, "apt-get download") {
			return exec.Result{ExitCode: 0}, nil
		}
		if err != nil {
			return exec.Result{ExitCode: 100, Stderr: "E: Unable to locate package"}, err
		}
		fields := strings.Fields(cmd)
		if len(fields) < 2 || fields[0] != "cd" {
			t.Errorf("download command %q does not name a directory to download into", cmd)
			return exec.Result{ExitCode: 0}, nil
		}
		if err := os.WriteFile(filepath.Join(fields[1], archiveName), []byte("archive"), 0o644); err != nil {
			t.Errorf("write fake archive: %v", err)
		}
		return exec.Result{ExitCode: 0}, nil
	}
}

// dpkgGlobName reads the binary name out of a `dpkg -S '*/<name>'` command.
func dpkgGlobName(cmd string) string {
	i := strings.Index(cmd, "*/")
	if i < 0 {
		return ""
	}
	name := cmd[i+2:]
	name = strings.Trim(name, "'\"")
	return name
}

// The restore has to put back the file that is MISSING and nothing else.
//
// dpkg's own reinstall re-extracts a package's files but leaves a conffile the
// administrator edited alone; a repair that reverted /etc/bash.bashrc would be
// damage, not repair. `--skip-old-files` is what keeps the restore to the
// files that are actually gone, and it is the difference between restoring the
// drift and overwriting the machine.
//
// Measured conffiles among this catalog's apt packages: `git` owns
// /etc/bash_completion.d/git-prompt and `bash` owns /etc/bash.bashrc plus
// three files under /etc/skel.
func TestAptForceRestoresOnlyTheMissingFiles(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	unpriv := func(ctx context.Context, cmd string) (exec.Result, error) {
		rec.unprivileged = append(rec.unprivileged, cmd)
		return fakeApt(t, "git-lfs", "git-lfs_3.4.1-1ubuntu0.4_amd64.deb", nil)(ctx, cmd)
	}

	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		IsRoot:          func() bool { return true },
		Out:             io.Discard,
	}

	action := pkgAction(manifest.ManagerApt, "git-lfs")
	// The installed name is what the owner lookup asks dpkg about, and the
	// CLI always sets it from the manifest's verify.command.
	action.Name = "git-lfs"
	action.Force = true
	if err := p.Install(context.Background(), action); err != nil {
		t.Fatalf("Install: %v", err)
	}

	install := findCall(rec.unprivileged, "install -y")
	if install == "" {
		t.Fatalf("no apt install among %v", rec.unprivileged)
	}
	if !strings.Contains(install, "--skip-old-files") {
		t.Errorf("forced repair = %q, want it to skip the files that are already there.\n"+
			"A restore that overwrites existing files reverts a conffile the administrator "+
			"edited, which is damage rather than repair", install)
	}
}

// The restore names the package that owns the binary, and only that package.
//
// The manifest's package did not lose anything — the file that went missing is
// the tool's binary, and dpkg says which package owns it. Restoring the
// manifest's package too would put back files that were never lost, and for
// `postgres18` that would mean writing over /etc/postgresql/18/main.
func TestAptForceRestoresTheOwnerPackageNotTheNamedOne(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	unpriv := func(ctx context.Context, cmd string) (exec.Result, error) {
		rec.unprivileged = append(rec.unprivileged, cmd)
		return fakeApt(t, "postgresql-client-18", "postgresql-client-18_18.0-1_amd64.deb", nil)(ctx, cmd)
	}

	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		IsRoot:          func() bool { return true },
		Out:             io.Discard,
	}

	action := pkgAction(manifest.ManagerApt, "postgresql-18")
	action.Name = "psql"
	action.Force = true
	if err := p.Install(context.Background(), action); err != nil {
		t.Fatalf("Install: %v", err)
	}

	restore := ""
	for _, cmd := range rec.unprivileged {
		if strings.Contains(cmd, "dpkg-deb --fsys-tarfile") {
			restore = cmd
		}
	}
	if restore == "" {
		t.Fatalf("no restore among %v", rec.unprivileged)
	}
	if !strings.Contains(restore, "postgresql-client-18") {
		t.Errorf("restore = %q, want it to restore the package that owns the binary", restore)
	}
	if strings.Contains(restore, "postgresql-18_") {
		t.Errorf("restore = %q, want it NOT to restore the package the manifest names.\n"+
			"That package lost nothing, and writing its files back over / would revert "+
			"the server's configuration", restore)
	}
}

// A forced repair must put the file back BEFORE dpkg is asked to reinstall
// it. The order is the whole point: the extract that comes second is
// worthless, because dpkg has already aborted.
func TestAptForceRestoresTheArchiveBeforeReinstalling(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	unpriv := func(ctx context.Context, cmd string) (exec.Result, error) {
		rec.unprivileged = append(rec.unprivileged, cmd)
		return fakeApt(t, "git-lfs", "git-lfs_3.4.1-1ubuntu0.4_amd64.deb", nil)(ctx, cmd)
	}

	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		IsRoot:          func() bool { return true },
		Out:             io.Discard,
	}

	action := pkgAction(manifest.ManagerApt, "git-lfs")
	// The installed name is what the owner lookup asks dpkg about, and the
	// CLI always sets it from the manifest's verify.command.
	action.Name = "git-lfs"
	action.Force = true
	if err := p.Install(context.Background(), action); err != nil {
		t.Fatalf("Install: %v", err)
	}

	install := findCall(rec.unprivileged, "install -y")
	if install == "" {
		t.Fatalf("no apt install among %v", rec.unprivileged)
	}
	restore := strings.Index(install, "dpkg-deb --fsys-tarfile")
	reinstall := strings.Index(install, "install -y")
	if restore < 0 {
		t.Fatalf("forced repair = %q, want it to restore the package's files.\n"+
			"dpkg runs a package's maintainer scripts before it unpacks the new files, "+
			"and git-lfs's pre-removal script needs the very binary the reinstall is "+
			"restoring — so the file has to be back before dpkg starts, or the unpack "+
			"aborts and the binary is never restored", install)
	}
	if restore > reinstall {
		t.Errorf("forced repair = %q, want the restore BEFORE the reinstall.\n"+
			"In this order dpkg has already aborted by the time the file is put back", install)
	}
	if !strings.Contains(install, "--reinstall") {
		t.Errorf("forced repair = %q, want --reinstall", install)
	}
}

// The restore is part of the SAME privileged command, so the user approves one
// repair rather than being asked to approve the same repair twice.
func TestAptForceRestoresInsideOnePrivilegedCommand(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	unpriv := func(ctx context.Context, cmd string) (exec.Result, error) {
		rec.unprivileged = append(rec.unprivileged, cmd)
		return fakeApt(t, "git-lfs", "git-lfs_3.4.1-1ubuntu0.4_amd64.deb", nil)(ctx, cmd)
	}
	priv := func(_ context.Context, cmd string) (exec.Result, error) {
		rec.privileged = append(rec.privileged, cmd)
		return exec.Result{ExitCode: 0}, nil
	}

	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		RunPrivileged:   priv,
		Authorize:       func(_ context.Context, _ string) error { return nil },
		IsRoot:          func() bool { return false },
		Out:             io.Discard,
	}

	action := pkgAction(manifest.ManagerApt, "git-lfs")
	// The installed name is what the owner lookup asks dpkg about, and the
	// CLI always sets it from the manifest's verify.command.
	action.Name = "git-lfs"
	action.Force = true
	if err := p.Install(context.Background(), action); err != nil {
		t.Fatalf("Install: %v", err)
	}
	// The index refresh is its own privileged step; the repair itself —
	// restore plus reinstall — is one command, so the user approves one
	// repair rather than the same repair twice.
	cmd := findCall(rec.privileged, "dpkg-deb --fsys-tarfile")
	if cmd == "" {
		t.Fatalf("no restore among privileged calls %v", rec.privileged)
	}
	if !strings.Contains(cmd, "dpkg-deb --fsys-tarfile") {
		t.Errorf("privileged command = %q, want it to restore the files", cmd)
	}
	if !strings.Contains(cmd, "install -y --reinstall git-lfs") {
		t.Errorf("privileged command = %q, want it to reinstall git-lfs in the same command as the restore", cmd)
	}
}

// A FIRST install must not restore anything. Nothing is missing, so there is
// nothing to put back, and an archive fetch on every ordinary install would
// make the common case pay for the rare one.
func TestAptFirstInstallDoesNotFetchAnArchive(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	unpriv, priv := rec.installers()

	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		RunPrivileged:   priv,
		IsRoot:          func() bool { return true },
		Out:             io.Discard,
	}

	if err := p.Install(context.Background(), pkgAction(manifest.ManagerApt, "git-lfs")); err != nil {
		t.Fatalf("Install: %v", err)
	}
	for _, cmd := range rec.unprivileged {
		if strings.Contains(cmd, "apt-get download") {
			t.Errorf("a first install fetched an archive: %q.\n"+
				"Nothing is missing on a first install; the fetch exists for a repair", cmd)
		}
	}
}

// An archive that cannot be fetched is not a failed repair — it is a repair
// that falls back to the command that already worked for every other package
// tool. The failure that matters is still reported, by the reinstall, with
// dpkg's own explanation.
func TestAptForceFallsBackWhenTheArchiveCannotBeFetched(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	unpriv := func(ctx context.Context, cmd string) (exec.Result, error) {
		rec.unprivileged = append(rec.unprivileged, cmd)
		return fakeApt(t, "git-lfs", "", errors.New("network is down"))(ctx, cmd)
	}

	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		IsRoot:          func() bool { return true },
		Out:             io.Discard,
	}

	action := pkgAction(manifest.ManagerApt, "git-lfs")
	// The installed name is what the owner lookup asks dpkg about, and the
	// CLI always sets it from the manifest's verify.command.
	action.Name = "git-lfs"
	action.Force = true
	if err := p.Install(context.Background(), action); err != nil {
		t.Fatalf("Install: %v", err)
	}

	install := findCall(rec.unprivileged, "install -y")
	if install == "" {
		t.Fatalf("no apt install among %v", rec.unprivileged)
	}
	if strings.Contains(install, "dpkg-deb --extract") {
		t.Errorf("repair = %q, want the plain reinstall.\n"+
			"With no archive there is nothing to restore, and a command that names a "+
			"file that does not exist would fail for a new reason", install)
	}
	if !strings.Contains(install, "--reinstall") {
		t.Errorf("repair = %q, want --reinstall even without an archive", install)
	}
}

// R6 (measured on the clean-machine full run): when several packages
// own one file, `dpkg -S` prints them as a comma-separated list —
// "dpkg-dev, docker.io: /usr/bin/zsh". Taking the whole left side as
// one package name produced `apt-get install -y --reinstall
// dpkg-dev, docker.io zsh`, and apt answered "Unable to locate
// package dpkg-dev,". The owner list must be split into its names.
func TestOwnerPackageSplitsCommaSeparatedOwners(t *testing.T) {
	t.Parallel()

	p := &PackageInstaller{
		RunUnprivileged: func(_ context.Context, cmd string) (exec.Result, error) {
			if !strings.HasPrefix(cmd, "dpkg -S") {
				return exec.Result{ExitCode: 0}, nil
			}
			return exec.Result{Stdout: "dpkg-dev, docker.io, dpkg-dev, evil;pkg: /usr/bin/zsh\n" +
				"systemd: /usr/bin/other\n"}, nil
		},
		Out: io.Discard,
	}

	// Split on commas, deduplicated, the shell-unsafe name dropped,
	// and the line whose path is not the binary asked about ignored.
	if got := p.ownerPackage(context.Background(), "zsh"); got != "dpkg-dev docker.io" {
		t.Errorf("ownerPackage = %q, want %q", got, "dpkg-dev docker.io")
	}
}

// The command the R6 bug produced must be runnable verbatim: every
// token a package name apt can locate, in the executed install
// command and in the manual remedy printed for a human alike.
func TestAptForceReinstallCommandHasNoCommaPackageNames(t *testing.T) {
	t.Parallel()

	var calls []string
	p := &PackageInstaller{
		RunUnprivileged: func(_ context.Context, cmd string) (exec.Result, error) {
			calls = append(calls, cmd)
			if strings.HasPrefix(cmd, "dpkg -S") {
				return exec.Result{Stdout: "dpkg-dev, docker.io: /usr/bin/zsh\n"}, nil
			}
			return exec.Result{ExitCode: 0}, nil
		},
		IsRoot: func() bool { return true },
		Out:    io.Discard,
	}

	action := pkgAction(manifest.ManagerApt, "zsh")
	action.Tool = "zsh"
	action.Name = "zsh"
	action.Force = true

	work, err := p.AptWorkFor(context.Background(), action)
	if err != nil {
		t.Fatalf("AptWorkFor: %v", err)
	}
	if !strings.Contains(work.InstallCommand, "dpkg-dev docker.io zsh") {
		t.Errorf("InstallCommand = %q, want it to name %q", work.InstallCommand, "dpkg-dev docker.io zsh")
	}
	if strings.Contains(work.InstallCommand, "dpkg-dev,") {
		t.Errorf("InstallCommand = %q, want no comma-carrying package token", work.InstallCommand)
	}
	// Three named packages (two owners + zsh) scale the deadline.
	if got := work.timeout(); got != 40*time.Minute {
		t.Errorf("install timeout = %s, want 40m for 3 packages", got)
	}

	manual := manualAptCommand(work.SourceCommands, work.InstallCommand)
	for _, tok := range strings.Fields(manual) {
		if strings.Contains(tok, ",") {
			t.Errorf("manual remedy %q carries the comma token %q; run verbatim it fails the same way", manual, tok)
		}
	}

	if err := p.Install(context.Background(), action); err != nil {
		t.Fatalf("Install: %v", err)
	}
	install := findCall(calls, "install -y")
	if install == "" {
		t.Fatalf("no apt install among %v", calls)
	}
	if strings.Contains(install, "dpkg-dev,") || !strings.Contains(install, "dpkg-dev docker.io zsh") {
		t.Errorf("executed install = %q, want the owners as separate space-separated packages", install)
	}
}

// The apt deadline scales with the packages named and stops at the
// cap: a one-package install gets the measured base budget, and no
// install — however many owners a repair names — waits past 90m.
func TestAptTimeoutForScalesAndCaps(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		n    int
		want time.Duration
	}{
		{0, 30 * time.Minute},
		{1, 30 * time.Minute},
		{2, 35 * time.Minute},
		{3, 40 * time.Minute},
		{13, 90 * time.Minute},
		{100, 90 * time.Minute},
	} {
		if got := aptTimeoutFor(tc.n); got != tc.want {
			t.Errorf("aptTimeoutFor(%d) = %s, want %s", tc.n, got, tc.want)
		}
	}
}

// M10, brew half: a transient brew failure (a dropped connection,
// another brew process holding the lock) retries once instead of
// failing the tool for the whole run; a failure retrying cannot fix
// does not retry.
func TestBrewTransientFailureRetriesOnce(t *testing.T) {
	t.Parallel()

	t.Run("network hiccup retries and succeeds", func(t *testing.T) {
		calls := 0
		p := &PackageInstaller{
			RunUnprivileged: func(_ context.Context, cmd string) (exec.Result, error) {
				calls++
				if calls == 1 {
					return exec.Result{ExitCode: 1, Stderr: "curl: (56) Connection reset by peer"}, exec.ErrFailed
				}
				return exec.Result{ExitCode: 0}, nil
			},
			IsRoot: func() bool { return false },
			Out:    io.Discard,
		}
		if err := p.Install(context.Background(), pkgAction(manifest.ManagerBrew, "jq")); err != nil {
			t.Fatalf("Install: %v", err)
		}
		if calls != 2 {
			t.Errorf("brew ran %d times, want 2 (first try + one retry)", calls)
		}
	})

	t.Run("brew lock retries", func(t *testing.T) {
		calls := 0
		p := &PackageInstaller{
			RunUnprivileged: func(_ context.Context, cmd string) (exec.Result, error) {
				calls++
				if calls == 1 {
					return exec.Result{ExitCode: 1, Stderr: "Error: Another active Homebrew process is already in progress"}, exec.ErrFailed
				}
				return exec.Result{ExitCode: 0}, nil
			},
			IsRoot: func() bool { return false },
			Out:    io.Discard,
		}
		if err := p.Install(context.Background(), pkgAction(manifest.ManagerBrew, "jq")); err != nil {
			t.Fatalf("Install: %v", err)
		}
		if calls != 2 {
			t.Errorf("brew ran %d times, want 2", calls)
		}
	})

	t.Run("fatal failure does not retry", func(t *testing.T) {
		calls := 0
		p := &PackageInstaller{
			RunUnprivileged: func(_ context.Context, cmd string) (exec.Result, error) {
				calls++
				return exec.Result{ExitCode: 1, Stderr: "Error: No available formula with the name \"jq\""}, exec.ErrFailed
			},
			IsRoot: func() bool { return false },
			Out:    io.Discard,
		}
		if err := p.Install(context.Background(), pkgAction(manifest.ManagerBrew, "jq")); err == nil {
			t.Fatal("expected the brew failure")
		}
		if calls != 1 {
			t.Errorf("brew ran %d times, want 1: a missing formula is the same missing formula on a retry", calls)
		}
	})
}

// Once privilege is unavailable — authentication failed, the user
// declined, sudo refused — every later apt install reports the
// manual step immediately instead of asking again. The retest
// counted 15 prompts after one wrong password because each tool
// re-ran its own privilege path (B-5).
func TestPrivilegeUnavailableStopsEveryAptTool(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	unpriv, priv := rec.installers()
	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		RunPrivileged:   priv,
		IsRoot:          func() bool { return false },
		Mode:            ModeYes,
		Out:             io.Discard,
	}
	p.MarkPrivilegeUnavailable("sudo authentication failed")

	for _, tool := range []string{"jq", "tmux"} {
		a := pkgAction(manifest.ManagerApt, tool)
		a.Tool = tool
		err := p.Install(context.Background(), a)
		var pe *exec.PrivilegeError
		if !errors.As(err, &pe) {
			t.Fatalf("install %s: error = %v, want a PrivilegeError naming the manual step", tool, err)
		}
		if !strings.Contains(pe.Command, "install -y "+tool) {
			t.Errorf("install %s: manual command %q does not name the install", tool, pe.Command)
		}
	}
	if len(rec.privileged) != 0 {
		t.Errorf("privileged commands ran after privilege was marked unavailable: %v", rec.privileged)
	}
}

// A sudo refusal during one tool's install is sticky: the next tool
// must not prompt again.
func TestSudoRefusalIsSticky(t *testing.T) {
	t.Parallel()

	rec := &recorder{privErr: errors.New("sudo: a password is required")}
	unpriv, priv := rec.installers()
	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		RunPrivileged:   priv,
		IsRoot:          func() bool { return false },
		Mode:            ModeYes,
		Out:             io.Discard,
	}
	a := pkgAction(manifest.ManagerApt, "jq")
	if err := p.Install(context.Background(), a); err == nil {
		t.Fatal("install succeeded against a refusing sudo")
	}
	callsAfterFirst := len(rec.privileged)
	b := pkgAction(manifest.ManagerApt, "tmux")
	b.Tool = "tmux"
	err := p.Install(context.Background(), b)
	var pe *exec.PrivilegeError
	if !errors.As(err, &pe) {
		t.Fatalf("second install: error = %v, want a PrivilegeError", err)
	}
	if len(rec.privileged) != callsAfterFirst {
		t.Errorf("the second tool invoked sudo again (%d -> %d calls); a refusal must be sticky",
			callsAfterFirst, len(rec.privileged))
	}
}

// dpkg can record a package as installed while its binary is gone —
// deleted out from under dpkg. A plain `apt-get install -y` is then
// a no-op that reports the newest version and restores nothing, so
// the install "succeeds" and verification still says missing, on
// plain setup and on --force alike when state never recorded the
// tool (retest B-6). The repair decision must come from dpkg's
// reality: package recorded + binary missing means --reinstall.
func TestAptRepairWhenDpkgHasPackageButBinaryMissing(t *testing.T) {
	t.Parallel()

	mk := func(dpkgS string, queryOK bool) *PackageInstaller {
		rec := &recorder{}
		_, priv := rec.installers()
		return &PackageInstaller{
			RunUnprivileged: func(_ context.Context, cmd string) (exec.Result, error) {
				switch {
				case strings.HasPrefix(cmd, "dpkg -S"):
					return exec.Result{Stdout: dpkgS}, nil
				case strings.HasPrefix(cmd, "dpkg-query"):
					if queryOK {
						return exec.Result{Stdout: "install ok installed"}, nil
					}
					return exec.Result{ExitCode: 1}, errors.New("no packages found")
				default:
					return exec.Result{ExitCode: 0}, nil
				}
			},
			RunPrivileged: priv,
			IsRoot:        func() bool { return false },
			Preauthorized: true,
			Out:           io.Discard,
		}
	}

	t.Run("owner package recorded, binary missing: reinstall", func(t *testing.T) {
		t.Parallel()
		p := mk("jq: /usr/bin/jq\n", true)
		a := pkgAction(manifest.ManagerApt, "jq")
		a.BinaryMissing = true
		work, err := p.AptWorkFor(context.Background(), a)
		if err != nil {
			t.Fatalf("AptWorkFor: %v", err)
		}
		if !strings.Contains(work.InstallCommand, "--reinstall") {
			t.Errorf("InstallCommand = %q, want --reinstall (dpkg has the package, the binary is gone)", work.InstallCommand)
		}
		if !strings.HasSuffix(work.InstallCommand, " jq") {
			t.Errorf("InstallCommand = %q, want it to name jq", work.InstallCommand)
		}
	})

	t.Run("owner differs from named package: both named", func(t *testing.T) {
		t.Parallel()
		p := mk("gpg: /usr/bin/gpg\n", true)
		a := pkgAction(manifest.ManagerApt, "gnupg")
		a.Tool = "gnupg"
		a.Name = "gpg"
		a.BinaryMissing = true
		work, err := p.AptWorkFor(context.Background(), a)
		if err != nil {
			t.Fatalf("AptWorkFor: %v", err)
		}
		if !strings.Contains(work.InstallCommand, "--reinstall gpg gnupg") {
			t.Errorf("InstallCommand = %q, want --reinstall naming owner gpg and package gnupg", work.InstallCommand)
		}
	})

	t.Run("package absent from dpkg: plain first install", func(t *testing.T) {
		t.Parallel()
		p := mk("", false)
		a := pkgAction(manifest.ManagerApt, "jq")
		a.BinaryMissing = true
		work, err := p.AptWorkFor(context.Background(), a)
		if err != nil {
			t.Fatalf("AptWorkFor: %v", err)
		}
		if strings.Contains(work.InstallCommand, "--reinstall") {
			t.Errorf("InstallCommand = %q, want a plain first install", work.InstallCommand)
		}
	})

	t.Run("binary present but stale: plain upgrade", func(t *testing.T) {
		t.Parallel()
		p := mk("jq: /usr/bin/jq\n", true)
		a := pkgAction(manifest.ManagerApt, "jq")
		work, err := p.AptWorkFor(context.Background(), a)
		if err != nil {
			t.Fatalf("AptWorkFor: %v", err)
		}
		if strings.Contains(work.InstallCommand, "--reinstall") {
			t.Errorf("InstallCommand = %q, want a plain upgrade for a present binary", work.InstallCommand)
		}
	})
}
