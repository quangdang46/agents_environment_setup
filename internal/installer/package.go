package installer

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	osexec "os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/quangdang46/agents_environment_setup/internal/exec"
	"github.com/quangdang46/agents_environment_setup/internal/manifest"
)

// defaultKeyringsDir is where apt reads installed repository keys from. It is
// a constant because it is not a choice: `signed-by=` points at it.
const defaultKeyringsDir = "/usr/share/keyrings"

// PrivilegeMode is how this run resolves the privilege question. It mirrors
// the flag semantics in the spec: the three modes are distinct statements,
// and collapsing any two of them is how a CI job ends up waiting on a
// prompt nobody will answer.
type PrivilegeMode int

const (
	// ModeInteractive prints each privileged command and asks before
	// running it. It needs a terminal to ask on.
	ModeInteractive PrivilegeMode = iota
	// ModeYes prints every privileged command and runs it without asking
	// again: the user said "I am at a terminal, don't ask me". The
	// commands are still printed first (I14) and sudo still asks for the
	// password itself, once.
	ModeYes
	// ModeNonInteractive never reads input. Privilege resolves through
	// `sudo -n`; when that cannot work, the commands are printed for a
	// human to run and the run exits 5.
	ModeNonInteractive
)

// aptEnvPrefix pins apt's environment on every apt command aes runs.
//
// DEBIAN_FRONTEND=noninteractive stops maintainer scripts from opening
// debconf dialogs nobody can answer under a one-command run.
// NEEDRESTART_MODE=a stops needrestart from asking which services to
// restart after a library upgrade — the same hang in a different costume.
// The prefix rides inside the command string (via `env`) rather than the
// process environment because sudo strips the environment it inherits,
// and a variable that sudo dropped is a variable that was never set.
const aptEnvPrefix = "env DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=a "

// aptLockOption bounds how long apt waits for the dpkg lock instead of
// failing the instant another package process holds it. A fresh machine
// often has unattended-upgrades or cloud-init holding the lock for a
// minute; failing there reports a broken install for a machine that was
// merely busy.
const aptLockOption = "-o DPkg::Lock::Timeout=120"

// aptRetryDelays paces retries of transient apt failures (a mirror
// hiccup, a lock that outlived its timeout). It is a variable so tests
// can collapse it to zeros; production waits are seconds, not minutes,
// because the deferred end-of-run pass is the longer retry.
var aptRetryDelays = []time.Duration{0, 5 * time.Second, 15 * time.Second}

// shaRe is a 64-character hex digest, lowercase.
var shaRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// PackageInstaller installs a tool through a system package manager.
//
// It carries the privilege model the spec locks in, and the model is the
// whole reason this file exists. The tension is real: the North Star says
// "one command, zero manual install", the security model says "never
// auto-sudo", and on Ubuntu those collide.
//
// The resolution is that the risk in sudo is not sudo — it is *who chose the
// command*. Silent sudo plus a hostile tool.yaml means a bad actor gets your
// password. Sudo that prints the command and asks means you see exactly what
// is about to run before you type anything.
//
// So: never run silently, but never refuse outright. Refusing outright would
// break the North Star on any machine where apt needs root.
//
//	brew                → no privilege, runs directly
//	package + apt       → sudo
//	  interactive:       print, confirm, run
//	  non-interactive:   sudo -n (never blocks); on failure print, stop,
//	                     return PrivilegeError — the CLI maps that to exit 5
//
// # Two runners, and why
//
// exec.Run refuses any command containing sudo, without executing it. That
// gate is correct and stays. But it means an *authorized* command cannot go
// through exec.Run, so this type has two runners:
//
//   - RunUnprivileged — no escalation, delegates to exec.Run. The gate applies.
//   - RunPrivileged   — the one path that may invoke sudo, reachable only
//     after the command has been printed and Authorize has agreed.
//
// Splitting them keeps the capability visible in the type rather than
// smuggled through a flag, and makes the tests assert on which one was
// reached. A test that only checked the error value would pass even if the
// command had already run.
type PackageInstaller struct {
	// RunUnprivileged runs a command needing no escalation. Defaults to
	// exec.Run, which refuses anything containing sudo.
	RunUnprivileged func(ctx context.Context, cmd string) (exec.Result, error)

	// RunPrivileged runs a command that has already been printed and
	// authorized. It is the only path that may invoke sudo. Defaults to a
	// runner that executes directly, because by the time it is reached the
	// gate has deliberately been passed.
	RunPrivileged func(ctx context.Context, cmd string) (exec.Result, error)

	// Authorize decides whether a printed command may proceed. It is called
	// only AFTER the command has been printed, never before. Nil means
	// confirm on stdin.
	Authorize func(ctx context.Context, command string) error

	// NonInteractive suppresses prompting. The command is attempted with
	// sudo -n so it can never block on a password.
	//
	// It predates Mode and is kept as the legacy spelling of
	// ModeNonInteractive; mode() resolves the two so no caller has to
	// know which one a given construction site used.
	NonInteractive bool

	// Mode is the privilege mode for this run. The CLI sets it from the
	// flags; ModeInteractive (the zero value) is the default.
	Mode PrivilegeMode

	// TTY, when set, is the terminal privileged interaction happens on:
	// `sudo -v` reads its password from it, and the interactive
	// confirmation reads its answer from it. The CLI opens /dev/tty and
	// hands it here because under `curl | sh` the process's own stdin
	// is the script pipe, and a prompt read from the pipe consumes
	// script bytes instead of an answer.
	TTY *os.File

	// Preauthorized records that the caller already printed every
	// privileged command this run will execute and established sudo
	// credentials once (see ValidateSudo). With it set, apt commands run
	// under `sudo -n` without asking again — asking per tool after the
	// batch was approved would be asking the same person the same
	// question twenty times.
	Preauthorized bool

	// KeepaliveInterval paces the sudo credential refresh while a run is
	// in flight. Zero means 60s.
	KeepaliveInterval time.Duration

	// KeyringsDir is where a declared apt source's keyring is installed.
	// Defaults to /usr/share/keyrings, which is the path apt reads and the
	// one a non-root machine cannot write to. It is a field rather than a
	// constant so a test can point it at a read-only directory and observe the
	// failure the way a non-root user would, without needing root to do it.
	KeyringsDir string

	// In is read for the interactive confirmation. Defaults to os.Stdin.
	// EOF or a non-affirmative answer means no.
	In io.Reader

	// Out receives the printed command and the prompt. Defaults to os.Stderr.
	// Commands are always printed, even on success, so the user can see what
	// was run after the fact.
	Out io.Writer

	// IsRoot reports whether the process is already root, in which case apt
	// needs no sudo at all. This is the normal case inside a container and
	// it is why the sandbox tests do not need a password.
	IsRoot func() bool

	// verbose makes Install log the exact command before running it, for
	// --verbose. It is set from the CLI post-resolution via SetVerboseLog,
	// never from the manifest, so it cannot change what is installed (I8).
	verbose bool

	// reader is the one buffered reader confirmations are read through.
	// Building a fresh bufio.Reader per prompt discards whatever the
	// previous one buffered past the newline, so a piped "y\ny\n" lost
	// its second answer. One reader for the run keeps both.
	reader    *bufio.Reader
	readerSrc io.Reader

	// aptUpdated records that this run already refreshed the apt index.
	// The refresh happens once per run, not once per tool: twenty
	// refreshes of the same index buy nothing and cost a minute.
	aptUpdated bool

	// sourcesDone records tools whose declared apt source has already
	// been installed by the batch preamble, so installApt does not
	// prepare it a second time.
	sourcesDone map[string]bool

	// prepared holds apt-source files fetched and verified ahead of the
	// privilege decision, waiting for their privileged install commands
	// to run. Fetching and verifying need no elevation; only the final
	// `install` into system paths does.
	prepared map[string]*preparedAptSource
}

// mode resolves the effective privilege mode from Mode and the legacy
// NonInteractive field.
func (p *PackageInstaller) mode() PrivilegeMode {
	if p.Mode != ModeInteractive {
		return p.Mode
	}
	if p.NonInteractive {
		return ModeNonInteractive
	}
	return ModeInteractive
}

// ModeOf reports the effective privilege mode. It exists for the CLI,
// which must make the same mode decision the installer will.
func (p *PackageInstaller) ModeOf() PrivilegeMode { return p.mode() }

// defaultPrivilegeTimeout bounds a privileged install. It matches the
// unprivileged default: a hung apt-get must not hang AES forever.
const defaultPrivilegeTimeout = exec.DefaultTimeout

func (p *PackageInstaller) out() io.Writer {
	if p.Out != nil {
		return p.Out
	}
	return os.Stderr
}

func (p *PackageInstaller) root() bool {
	if p.IsRoot != nil {
		return p.IsRoot()
	}
	return os.Geteuid() == 0
}

// SetVerboseLog routes verbose detail for --verbose. It satisfies the CLI's
// verboseLogger seam.
//
// Out is shared deliberately: the privilege prompts already go to p.Out, and
// a separate log stream would put the prompts and the detail of the command
// they belong to in different places.
func (p *PackageInstaller) SetVerboseLog(verbose bool, w io.Writer) {
	p.verbose = verbose
	if w != nil && p.Out == nil {
		p.Out = w
	}
}

// detail logs one verbose line. It is a no-op unless --verbose asked, so a
// caller can log unconditionally.
func (p *PackageInstaller) detail(format string, args ...any) {
	if !p.verbose {
		return
	}
	fmt.Fprintf(p.out(), "    → "+format+"\n", args...)
}

func (p *PackageInstaller) unprivileged() func(context.Context, string) (exec.Result, error) {
	if p.RunUnprivileged != nil {
		return p.RunUnprivileged
	}
	return func(ctx context.Context, cmd string) (exec.Result, error) {
		return exec.Run(ctx, cmd, exec.Options{Timeout: defaultPrivilegeTimeout})
	}
}

// privileged executes a command that has already been printed and authorized.
//
// The default is exec.RunAuthorized rather than a local copy of the mechanism.
// That function exists in exec precisely to be the one place a privileged
// command is spawned, and a second implementation here made that untrue: the
// spec claims one place constructs a privileged command, and while this copy
// existed there were two — with the one in exec unreachable, so its
// Authorization gate guarded nothing at all.
//
// An injected RunPrivileged short-circuits the gate, which is the point of
// injection: these tests are about the installer's DECISIONS, and exec has its
// own tests for what RunAuthorized does once given a decision.
func (p *PackageInstaller) privileged() func(context.Context, string, exec.Authorization) (exec.Result, error) {
	if p.RunPrivileged != nil {
		return func(ctx context.Context, cmd string, _ exec.Authorization) (exec.Result, error) {
			return p.RunPrivileged(ctx, cmd)
		}
	}
	return func(ctx context.Context, cmd string, auth exec.Authorization) (exec.Result, error) {
		return exec.RunAuthorized(ctx, cmd, exec.Options{Timeout: defaultPrivilegeTimeout}, auth)
	}
}

// privilegedOpts is privileged() with caller-supplied exec options. It
// exists for `sudo -v`, whose password prompt must read from the
// terminal file rather than the process's stdin.
func (p *PackageInstaller) privilegedOpts(ctx context.Context, cmd string, auth exec.Authorization, opts exec.Options) (exec.Result, error) {
	if p.RunPrivileged != nil {
		return p.RunPrivileged(ctx, cmd)
	}
	if opts.Timeout <= 0 {
		opts.Timeout = defaultPrivilegeTimeout
	}
	return exec.RunAuthorized(ctx, cmd, opts, auth)
}

// sudoAuth is the Authorization for a privileged command in this run's
// mode. NonInteractive is set whenever the command must not prompt:
// non-interactive mode, or a preauthorized batch whose credentials were
// established once by ValidateSudo and are kept alive by the keepalive.
func (p *PackageInstaller) sudoAuth(reason string) exec.Authorization {
	return exec.Authorization{
		Confirmed:      true,
		NonInteractive: p.mode() == ModeNonInteractive || p.Preauthorized,
		Reason:         reason,
	}
}

// sudoPrefix is how a privileged command is spelled in this run's mode.
func (p *PackageInstaller) sudoPrefix() string {
	if p.mode() == ModeNonInteractive || p.Preauthorized {
		return "sudo -n "
	}
	return "sudo "
}

// SudoValid reports whether sudo credentials are usable right now without
// a password prompt: root, a NOPASSWD rule, or a live credential cache.
func (p *PackageInstaller) SudoValid(ctx context.Context) bool {
	if p.root() {
		return true
	}
	_, err := p.privileged()(ctx, "sudo -n true", exec.Authorization{
		Confirmed:      true,
		NonInteractive: true,
		Reason:         "check sudo credentials",
	})
	return err == nil
}

// ValidateSudo establishes sudo credentials once for the whole run.
//
// The caller prints every privileged command first (I14); this only
// proves the password. `sudo -v` reads from p.TTY when one was opened,
// so the prompt works even when the process's stdin is a pipe. In
// non-interactive mode there is nothing to validate with: credentials
// either already work or the run reports the commands for a human.
//
// A wrong password is a PrivilegeError, not a retry loop: sudo itself
// allows its own attempts, and when it gives up the honest answer is
// exit 5 with the commands printed.
func (p *PackageInstaller) ValidateSudo(ctx context.Context) error {
	if p.SudoValid(ctx) {
		return nil
	}
	if p.mode() == ModeNonInteractive {
		return &exec.PrivilegeError{Command: "sudo -v", NonInteractive: true}
	}
	opts := exec.Options{Timeout: defaultPrivilegeTimeout}
	if p.TTY != nil {
		opts.StdinFile = p.TTY
	}
	res, err := p.privilegedOpts(ctx, "sudo -v", exec.Authorization{
		Confirmed: true,
		Reason:    "establish sudo credentials for the printed commands",
	}, opts)
	if err != nil {
		return &exec.PrivilegeError{Command: "sudo -v", NonInteractive: false}
	}
	_ = res
	return nil
}

// SudoCacheWorks reports whether sudo credentials, once established,
// are actually cached: `sudo -n true` succeeds without a prompt. It is
// the probe that separates "sudo-once" from a machine whose sudoers
// sets `timestamp_timeout=0`, where `sudo -v` succeeds and the very
// next command asks again. The probe runs with the same TTY stdin
// ValidateSudo used, because tty_tickets keys the cache to the
// terminal: probing without it would report a working cache as
// absent on machines that key by tty.
func (p *PackageInstaller) SudoCacheWorks(ctx context.Context) bool {
	if p.root() {
		return true
	}
	opts := exec.Options{Timeout: defaultPrivilegeTimeout}
	if p.TTY != nil {
		opts.StdinFile = p.TTY
	}
	_, err := p.privilegedOpts(ctx, "sudo -n true", exec.Authorization{
		Confirmed:      true,
		NonInteractive: true,
		Reason:         "check whether sudo caches credentials",
	}, opts)
	return err == nil
}

// StartKeepalive refreshes the sudo credential cache on an interval
// until the returned stop function is called, so a long run does not
// stop halfway through to ask for a password it already proved. The
// refresh is `sudo -n true`: silent, and a failure is not fatal here —
// the next privileged command will surface it with its own context.
//
// A sudoers `timestamp_timeout=0` defeats the refresh by design; the
// run then asks per command, which is the machine's stated policy, not
// a failure of this mechanism. The run says so out loud (see
// SudoCacheWorks) rather than letting the user wonder why the
// one-password promise did not hold.
func (p *PackageInstaller) StartKeepalive(ctx context.Context) func() {
	if p.root() {
		return func() {}
	}
	interval := p.KeepaliveInterval
	if interval <= 0 {
		interval = 60 * time.Second
	}
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				_, _ = p.privileged()(ctx, "sudo -n true", exec.Authorization{
					Confirmed:      true,
					NonInteractive: true,
					Reason:         "keep sudo credentials alive",
				})
			}
		}
	}()
	return func() {
		close(done)
		<-finished
	}
}

// Install dispatches on the target's manager. It never dispatches on the
// tool name (invariant I1).
func (p *PackageInstaller) Install(ctx context.Context, a Action) error {
	pkg := a.Target.Package
	if strings.TrimSpace(pkg) == "" {
		return fmt.Errorf("install %s: strategy %s requires a package", a.Tool, manifest.StrategyPackage)
	}

	switch a.Target.Manager {
	case manifest.ManagerBrew:
		// brew never needs root. No prompt, no sudo, no ceremony.
		//
		// `reinstall` rather than `install` when forcing, for the same reason
		// apt needs --reinstall below: brew also keeps its own record of what
		// it installed, and a binary deleted behind its back leaves that record
		// saying everything is fine.
		verb := "install"
		if a.Force {
			verb = "reinstall"
		}
		_, err := p.unprivileged()(ctx, "brew "+verb+" "+pkg)
		return err
	case manifest.ManagerApt:
		return p.installApt(ctx, a)
	default:
		// manifest validation already rejects this, but the installer is
		// reachable from anywhere and must not fall through to a default.
		return fmt.Errorf("install %s: unknown package manager %q (valid: %s, %s)",
			a.Tool, a.Target.Manager, manifest.ManagerBrew, manifest.ManagerApt)
	}
}

// installApt implements the privilege model for apt.
func (p *PackageInstaller) installApt(ctx context.Context, a Action) error {

	// A declared apt source must exist BEFORE apt is asked for the package.
	//
	// postgresql-18 is absent from noble's index and only present if the PGDG
	// repository has been added. Skipping this step produced the exact bug the
	// comment above warns about, one layer up: `apt-get install -y
	// postgresql-18` said "Unable to locate package", and because that came out
	// of the privileged path it was reported as a privileged failure — an
	// escalation the user had no reason to expect for a package that simply
	// had not been declared.
	//
	// It is also a privileged step, and it used to run before the privilege
	// check below. On a non-root machine every write to /usr/share/keyrings
	// failed with EACCES, the failure was discarded, and the run then reported
	// "installed but verification says stale" — a wrong diagnosis for a
	// package that was never installed, and one that sends the user to look at
	// the version floor. Measured 2026-09-30 on vault: the keyring was never
	// written, apt served 2.0.1 from the distro index, and the tool reported
	// stale against a 2.1.1 floor.
	//
	// So it is routed through the same privilege decision as the install it
	// exists to prepare for.

	// --reinstall is what makes a forced run a repair rather than a no-op.
	//
	// dpkg's idea of what is installed comes from its own database, not from
	// the filesystem. Delete /usr/bin/jq without telling dpkg and the two
	// disagree: `apt-get install -y jq` prints "already the newest version",
	// exits 0, and restores nothing at all. So a --force that used the
	// first-install command would report success while leaving the tool
	// broken — a run that repairs nothing and says it did.
	//
	// It is omitted otherwise. --reinstall re-unpacks every file of the
	// package, so putting it on ordinary installs would rewrite files that
	// were already correct on every setup run.
	// The install command and the apt-source preparation are computed
	// together, once: AptWorkFor is the one place that decides what
	// this tool's privileged work is, and the batch the CLI authorized
	// was built from the same call.
	//
	// The apt source has to exist before apt is asked for the package, and
	// preparing it is itself a privileged step: it writes a keyring to
	// /usr/share/keyrings and a line to /etc/apt/sources.list.d. It used to run
	// before the privilege check below, with its failures printed and
	// discarded, so on a non-root machine the repository was never added and
	// apt served whatever the distro index happened to carry. Measured
	// 2026-09-30 on vault: the tool then reported "installed but verification
	// says stale" against a 2.1.1 floor, which sends the user to look at a
	// version number when the real fact is that nothing was installed.
	//
	// The fetch and the digest check need no elevation and happen inside
	// AptWorkFor; the writes into system paths are privileged commands
	// that run only after the same privilege decision as the install
	// itself.
	work, err := p.AptWorkFor(ctx, a)
	if err != nil {
		return err
	}
	base, owners := work.InstallCommand, work.owners
	var sourceCmds []string
	if !p.sourcesDone[a.Tool] {
		sourceCmds = work.SourceCommands
		if len(sourceCmds) > 0 {
			defer p.discardPrepared(a.Tool)
		}
	}

	// A repair has to put the file back before dpkg is allowed to touch it.
	//
	// The restore is fetched here, after the apt source is prepared, because a
	// package from a declared third-party repository is only in the index once
	// that repository has been added. It runs before the privilege decision
	// because fetching an archive into a temp directory needs no elevation.
	//
	// The extract itself is part of the privileged command, so the user sees
	// one command and approves one command: the whole repair, in the order it
	// has to happen. Splitting it into two privileged steps would ask the
	// same person to approve the same repair twice.
	if a.Force {
		restore, cleanup := p.aptArchiveRestore(ctx, owners)
		defer cleanup()
		if restore != "" {
			base = "sh -c " + exec.ShellQuote(restore+base)
		}
	}

	// manual is the full command sequence a human would run by hand if
	// escalation cannot happen automatically: source writes, the index
	// refresh they require, then the install. A PrivilegeError that named
	// only the install would send the user into an exit-5 loop, because
	// running it changes nothing about the missing repository.
	manual := manualAptCommand(sourceCmds, base)

	// Already root: no escalation question arises. Containers and CI images
	// land here, and it is why `aes test` needs no password.
	//
	// The commands carry no sudo, so they go down the UNprivileged path.
	// Routing a command that needs no elevation through the privileged runner
	// would have it claim an Authorization it never earned, and the gate would
	// stop meaning anything the first time it was passed something true.
	if p.root() {
		if err := p.runSourceCommands(ctx, a.Tool, sourceCmds, manual); err != nil {
			return err
		}
		if err := p.EnsureAptUpdate(ctx, manual); err != nil {
			return err
		}
		// The transient retry applies here too: a mirror hiccup does
		// not care whether the process is root.
		for attempt := 0; ; attempt++ {
			res, err := p.unprivileged()(ctx, base)
			if err == nil {
				return nil
			}
			if attempt == 0 && aptTransientOutput(res.Stdout+"\n"+res.Stderr) {
				p.detail("apt install of %s failed transiently; retrying once", a.Tool)
				continue
			}
			return fmt.Errorf("install %s: %w%s", a.Tool, err, aptFailureDetail(res))
		}
	}

	if p.Preauthorized || p.mode() == ModeNonInteractive {
		// The batch was printed and approved (or nobody is there to ask):
		// run under sudo -n. A refusal is classified by runApt — only a
		// real privilege denial becomes a PrivilegeError; an apt failure
		// keeps its own diagnosis.
		if p.Preauthorized {
			p.printf("aes: running privileged command: sudo %s\n", base)
		}
		if err := p.runSourceCommands(ctx, a.Tool, sourceCmds, manual); err != nil {
			return p.printManualOnPrivilege(a.Tool, manual, err)
		}
		if err := p.EnsureAptUpdate(ctx, manual); err != nil {
			return p.printManualOnPrivilege(a.Tool, manual, err)
		}
		return p.runApt(ctx, a.Tool, p.sudoPrefix()+base, manual, p.sudoAuth("apt install"))
	}

	// Interactive or --yes. Print first — the user sees the exact commands
	// before being asked, and before anything can run. --yes suppresses
	// the question, never the printing (I14).
	shown := append(append([]string{}, sourceCmds...), aptUpdateCommand(), base)
	p.printPrivilegeBox(a.Tool, "sudo "+strings.Join(shown, " && sudo "))
	if err := p.authorize(base); err != nil {
		// authorize names only the install; widen it to the full manual
		// sequence so the printed remedy actually remedies.
		if pe, ok := err.(*exec.PrivilegeError); ok {
			pe.Command = manual
		}
		return err
	}
	if err := p.runSourceCommands(ctx, a.Tool, sourceCmds, manual); err != nil {
		return err
	}
	if err := p.EnsureAptUpdate(ctx, manual); err != nil {
		return err
	}
	// Reached only because the commands were printed and then agreed to,
	// which is the whole content of Confirmed.
	return p.runApt(ctx, a.Tool, "sudo "+base, manual, p.sudoAuth("apt install (confirmed by the user)"))
}

// aptInstallCommand builds the apt install command for an action, and the
// set of packages that own the tool's binary (the archive-restore set).
//
// The command carries the environment pin and the lock timeout on every
// invocation: a one-command run cannot answer debconf dialogs, and a
// lock held by unattended-upgrades for a minute is a busy machine, not a
// broken one.
func (p *PackageInstaller) aptInstallCommand(ctx context.Context, a Action) (string, []string) {
	pkg := a.Target.Package
	base := aptEnvPrefix + "apt-get " + aptLockOption + " install -y"
	// pkgs is every package the command names, in the order it names them:
	// the owner of the binary first, then the package the manifest names.
	//
	// It is a list rather than a fragment of the command string because the
	// same set is needed twice — once for the reinstall and once for the
	// archive restore below — and two computations of the same set would
	// eventually disagree about which package owns the file.
	pkgs := []string{}
	// owners is the set of packages that own the tool's binary, and it is the
	// set the archive restore touches.
	//
	// It is a separate list from pkgs because the two are not the same. The
	// reinstall names the manifest's package too, but that package did not
	// lose anything: the file that went missing is the tool's binary, and
	// dpkg says which package owns it. Restoring files that were never lost
	// is how a repair touches a machine it had no business touching.
	owners := []string{}
	if a.Force {
		base += " --reinstall"
		// The owner of the binary goes alongside the named package, because
		// --reinstall re-extracts the packages it is given and nothing else.
		//
		// The package a manifest names is often not the package that ships
		// the file the verifier looks at. Measured 2026-10-21 on the Layer 2
		// container proof: `cargo` does not own /usr/bin/rustc (the `rustc`
		// package does), `gnupg` does not own /usr/bin/gpg (the `gpg`
		// package does), and `postgresql-18` does not own /usr/bin/psql
		// (`postgresql-client-18` does).
		//
		// A FIRST install works for all three, because the named package
		// pulls the owner in as a dependency. A FORCED REPAIR does not: the
		// reinstall restores the named package's own files, the binary the
		// user lost lives in another package, and nothing puts it back. The
		// repair then reports "installed but verification says missing" on a
		// machine where the tool is still broken — the worst outcome,
		// because it says the work was done.
		if owner := p.ownerPackage(ctx, a.Name); owner != "" {
			owners = strings.Fields(owner)
			for _, o := range owners {
				if o != pkg {
					pkgs = append(pkgs, o)
				}
			}
		}
	}
	pkgs = append(pkgs, pkg)
	base += " " + strings.Join(pkgs, " ")
	return base, owners
}

// aptUpdateCommand is the one index refresh a run performs.
func aptUpdateCommand() string {
	return aptEnvPrefix + "apt-get " + aptLockOption + " update"
}

// dpkgRepairCommand finishes any half-configured package state dpkg is
// carrying. It runs before installs when `dpkg --audit` reports trouble:
// an interrupted earlier transaction otherwise makes every subsequent
// install fail with dpkg's complaint about a package aes never touched.
const dpkgRepairCommand = "env DEBIAN_FRONTEND=noninteractive dpkg --configure -a"

// manualAptCommand joins the privileged steps for one tool into the
// single command sequence a human runs by hand: source writes, the
// index refresh, the install — each under sudo, in the order they must
// happen.
func manualAptCommand(sourceCmds []string, install string) string {
	parts := make([]string, 0, len(sourceCmds)+2)
	for _, c := range sourceCmds {
		parts = append(parts, "sudo "+c)
	}
	if len(sourceCmds) > 0 {
		parts = append(parts, "sudo "+aptUpdateCommand())
	}
	parts = append(parts, "sudo "+install)
	return strings.Join(parts, " && ")
}

// printManualOnPrivilege prints the hand-run command sequence when a
// step failed for privilege reasons, so the user's next move is in
// front of them whichever step refused. Other errors pass through
// untouched: their own diagnosis is the message.
func (p *PackageInstaller) printManualOnPrivilege(tool, manual string, err error) error {
	var pe *exec.PrivilegeError
	if errors.As(err, &pe) {
		p.printf("aes: could not install %s automatically. Run this yourself:\n\n    %s\n\n", tool, manual)
	}
	return err
}

// runPrivilegedStep runs one privileged command (spelled without sudo)
// through the path this run's mode dictates: unprivileged as root, the
// privileged runner otherwise. manual names the full hand-run sequence
// for a PrivilegeError.
func (p *PackageInstaller) runPrivilegedStep(ctx context.Context, cmd, manual string) (exec.Result, error) {
	if p.root() {
		return p.unprivileged()(ctx, cmd)
	}
	res, err := p.privileged()(ctx, p.sudoPrefix()+cmd, p.sudoAuth("apt privileged step"))
	if err != nil && (sudoRefused(res) || sudoRefusedText(err.Error())) {
		return res, &exec.PrivilegeError{Command: manual, NonInteractive: p.mode() == ModeNonInteractive}
	}
	return res, err
}

// runSourceCommands executes a tool's prepared apt-source writes and
// marks the source installed. The writes are privileged steps like any
// other: they run only here, after the privilege decision, never while
// the source is merely being prepared.
func (p *PackageInstaller) runSourceCommands(ctx context.Context, tool string, cmds []string, manual string) error {
	for _, cmd := range cmds {
		res, err := p.runPrivilegedStep(ctx, cmd, manual)
		if err != nil {
			if _, ok := err.(*exec.PrivilegeError); ok {
				return err
			}
			return fmt.Errorf("install %s: add apt source: %w%s", tool, err, aptFailureDetail(res))
		}
	}
	if len(cmds) > 0 {
		if p.sourcesDone == nil {
			p.sourcesDone = map[string]bool{}
		}
		p.sourcesDone[tool] = true
		p.discardPrepared(tool)
	}
	return nil
}

// EnsureAptUpdate refreshes the apt index once per run.
//
// A fresh machine's index is empty or stale, and installing against it
// fails with "Unable to locate package" for packages that exist — the
// failure reads as a broken catalog when the machine simply never
// refreshed. One refresh per run is enough; per-tool refreshes of the
// same index are pure cost. Transient failures (a mirror hiccup, a lock
// outliving its timeout) retry on the short schedule; a sudo refusal is
// a PrivilegeError naming manual.
func (p *PackageInstaller) EnsureAptUpdate(ctx context.Context, manual string) error {
	if p.aptUpdated {
		return nil
	}
	cmd := aptUpdateCommand()
	var res exec.Result
	var err error
	for attempt, delay := range aptRetryDelays {
		if delay > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		}
		res, err = p.runPrivilegedStep(ctx, cmd, manual)
		if err == nil {
			p.aptUpdated = true
			return nil
		}
		if _, ok := err.(*exec.PrivilegeError); ok {
			return err
		}
		if !aptTransientOutput(res.Stdout+"\n"+res.Stderr) || attempt == len(aptRetryDelays)-1 {
			break
		}
		p.detail("apt-get update failed transiently; retrying")
	}
	return fmt.Errorf("apt-get update: %w%s", err, aptFailureDetail(res))
}

// DpkgNeedsRepair reports whether `dpkg --audit` finds half-configured
// state. The audit itself needs no privilege.
func (p *PackageInstaller) DpkgNeedsRepair(ctx context.Context) bool {
	res, err := p.unprivileged()(ctx, "dpkg --audit")
	if err != nil {
		return false
	}
	return strings.TrimSpace(res.Stdout) != ""
}

// RepairDpkg runs the dpkg repair step as a privileged command.
func (p *PackageInstaller) RepairDpkg(ctx context.Context, manual string) error {
	res, err := p.runPrivilegedStep(ctx, dpkgRepairCommand, manual)
	if err != nil {
		if _, ok := err.(*exec.PrivilegeError); ok {
			return err
		}
		return fmt.Errorf("dpkg --configure -a: %w%s", err, aptFailureDetail(res))
	}
	return nil
}

// runApt executes an apt install command and classifies its failure.
//
// The classification is the contract: only a real privilege denial —
// sudo refusing — becomes a PrivilegeError (exit 5, "run this
// yourself"). An apt failure with working sudo (a package that does not
// exist, a dpkg script error) keeps its own diagnosis and exits 6.
// Mapping every non-interactive apt failure to exit 5 told users to run
// by hand a command that would fail identically by hand, and hid the
// real error behind a privilege story.
//
// A transient failure (lock contention, a network hiccup) retries once
// here; the CLI's deferred end-of-run pass is the longer retry.
func (p *PackageInstaller) runApt(ctx context.Context, tool, cmd, manual string, auth exec.Authorization) error {
	for attempt := 0; ; attempt++ {
		res, err := p.privileged()(ctx, cmd, auth)
		if err == nil {
			return nil
		}
		if sudoRefused(res) || sudoRefusedText(err.Error()) {
			p.printf("aes: could not install %s automatically. Run this yourself:\n\n    %s\n\n", tool, manual)
			return &exec.PrivilegeError{Command: manual, NonInteractive: p.mode() == ModeNonInteractive}
		}
		if attempt == 0 && aptTransientOutput(res.Stdout+"\n"+res.Stderr) {
			p.detail("apt install of %s failed transiently; retrying once", tool)
			if d := aptRetryDelays[len(aptRetryDelays)-1]; d > 0 {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(d):
				}
			}
			continue
		}
		return fmt.Errorf("install %s: %w%s", tool, err, aptFailureDetail(res))
	}
}

// ownerPackage returns the apt packages that own the file named name, joined
// for a command line, or "" when dpkg does not know one.
//
// dpkg is the authority on which package ships which file, and it is one
// command away. The answer also survives the file being deleted: a package's
// file list is dpkg's own record, not the filesystem's, so `dpkg -S` still
// names the owner of a binary that is no longer there. That is what makes
// this usable for a REPAIR, where the whole point is that the file is gone.
//
// The pattern is a glob, because dpkg matches paths rather than names, and a
// glob can hit files whose name merely ENDS with the binary's name — so every
// hit is checked for an exact base-name match before its package is believed.
func (p *PackageInstaller) ownerPackage(ctx context.Context, name string) string {
	if name == "" {
		return ""
	}
	res, _ := p.unprivileged()(ctx, "dpkg -S "+exec.ShellQuote("*/"+name))
	seen := map[string]bool{}
	var owners []string
	for _, line := range strings.Split(res.Stdout, "\n") {
		i := strings.Index(line, ": ")
		if i < 0 {
			continue
		}
		path := strings.TrimSpace(line[i+2:])
		if filepath.Base(path) != name {
			continue
		}
		// When several packages own the same file, dpkg prints them
		// as one comma-separated list: "pkg1, pkg2: /path". The
		// whole left side is not one package name — taking it as
		// one produced `apt-get install -y --reinstall dpkg-dev,
		// docker.io zsh`, and apt answered "Unable to locate
		// package dpkg-dev,". So the list is split into its names,
		// each name must be shell-safe on its own (a name that is
		// not cannot ride unquoted into the install command), and
		// duplicates collapse. The join back is with spaces: the
		// result is a command line, where packages are separated
		// by spaces and a comma is part of a name that does not
		// exist.
		for _, pkg := range strings.Split(line[:i], ",") {
			pkg = strings.TrimSpace(pkg)
			if pkg == "" || seen[pkg] || !shellSafeWord.MatchString(pkg) {
				continue
			}
			seen[pkg] = true
			owners = append(owners, pkg)
		}
	}
	return strings.Join(owners, " ")
}

// shellSafeWord matches a string that can appear unquoted in a shell command.
//
// The narrowness is the point. Package names, versions, and the file names apt
// writes all fit; a space, a quote, a dollar or a semicolon does not. A string
// that does not match is quoted by the caller or refused outright — a manifest
// is data (I3), and data that reaches a shell has to be inert.
var shellSafeWord = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9+._:~@%/-]*$`)

// shellSafePath is shellSafeWord for an absolute path.
//
// It is a separate pattern because the two are used on different things and
// one regex for both would have to allow a leading slash in a package name —
// where a slash is not a package name at all.
var shellSafePath = regexp.MustCompile(`^/[A-Za-z0-9][A-Za-z0-9+._:~@%/-]*$`)

// aptArchiveRestore returns a shell fragment that restores the given packages'
// files from their own archives, and a cleanup that removes the downloaded
// archives. The fragment is "" when no restore is possible.
//
// # Why it exists
//
// Measured 2026-10-22, in a fresh ubuntu:24.04 container:
//
//	apt-get install -y --reinstall git-lfs
//	dpkg: warning: old git-lfs package pre-removal script subprocess returned error exit status 1
//	dpkg: trying script from the new package instead ...
//	dpkg: error processing archive .../git-lfs_3.4.1-1ubuntu0.4_amd64.deb (--unpack):
//	 new git-lfs package pre-removal script subprocess returned error exit status 1
//	E: Sub-process /usr/bin/dpkg returned an error code (1)
//
// dpkg runs a package's maintainer scripts BEFORE it unpacks the new files.
// git-lfs's pre-removal script is `git lfs uninstall --skip-repo --system`,
// which needs the very binary the reinstall is restoring — so the binary has
// to be on disk before dpkg starts, and the unpack aborts without it. The file
// is never put back, and the repair reports success on a machine where the
// tool is still broken.
//
// The fix is the package's own archive: put the file back first, then let dpkg
// do the reinstall as usual. Measured, same container, same drift:
//
//	apt-get download git-lfs
//	dpkg-deb --fsys-tarfile git-lfs_*.deb | tar -C / --skip-old-files -xf -
//	apt-get install -y --reinstall git-lfs
//	-> Unpacking git-lfs (3.4.1-1ubuntu0.4) over (3.4.1-1ubuntu0.4)
//	-> Setting up git-lfs (3.4.1-1ubuntu0.4)
//	-> git-lfs/3.4.1
//
// The archive is not in apt's cache to be found: apt removes it once the
// transaction ends, and the failed transaction ends with the file still
// absent from /var/cache/apt/archives. So it is fetched.
//
// # Why it restores only what is MISSING
//
// `--skip-old-files` is the whole point. dpkg's own reinstall re-extracts the
// package's files but leaves a conffile the administrator edited alone, and a
// repair that reverted /etc/bash.bashrc would be damage, not repair. Measured
// conffiles among this catalog's apt packages: `git` owns
// /etc/bash_completion.d/git-prompt and `bash` owns /etc/bash.bashrc and
// three files under /etc/skel — so there is something to protect.
//
// The archive is streamed rather than extracted over the root for the same
// reason: `dpkg-deb --extract` writes every file the package ships, including
// the ones the administrator changed.
//
// "" is not a failure. The caller falls back to the plain reinstall, which is
// what every other package tool needs. The restore exists for the packages
// whose maintainer scripts need the file being restored, and a package whose
// archive cannot be fetched is a package whose reinstall is already broken —
// that failure is reported by the reinstall, with dpkg's own explanation.
func (p *PackageInstaller) aptArchiveRestore(ctx context.Context, owners []string) (string, func()) {
	noop := func() {}
	if len(owners) == 0 {
		return "", noop
	}

	// Every name that reaches a shell has to be safe to reach one.
	for _, pkg := range owners {
		if !shellSafeWord.MatchString(pkg) {
			p.detail("not restoring %s from its archive: the package name is not shell-safe", pkg)
			return "", noop
		}
	}

	dir, err := os.MkdirTemp("", "aes-apt-restore-")
	if err != nil {
		return "", noop
	}
	cleanup := func() { os.RemoveAll(dir) }
	if !shellSafePath.MatchString(dir) {
		p.detail("not restoring from an archive: the temp directory is not shell-safe")
		return "", cleanup
	}

	var b strings.Builder
	for _, pkg := range owners {
		// One directory per package, so the archive that lands in it is
		// unambiguously that package's. A single shared directory would leave
		// the mapping from file to package to be guessed from a file name.
		into := filepath.Join(dir, pkg)
		if err := os.MkdirAll(into, 0o700); err != nil {
			continue
		}
		// The fetch is unprivileged and happens before the privilege decision:
		// it only reads from the index and writes into a temp directory. The
		// restore that follows is part of the privileged command.
		cmd := "cd " + into + " && apt-get download " + pkg
		res, err := p.unprivileged()(ctx, cmd)
		if err != nil {
			// The repair still has a chance: the plain reinstall is what the
			// caller falls back to, and dpkg's own explanation of why it
			// failed is more use than this one.
			p.detail("could not fetch the archive for %s: %v%s", pkg, err, aptFailureDetail(res))
			continue
		}
		for _, deb := range debArchives(into) {
			b.WriteString("dpkg-deb --fsys-tarfile " + deb + " | tar -C / --skip-old-files -xf - && ")
		}
	}
	if b.Len() == 0 {
		p.detail("no package archive was fetched for a repair")
		return "", cleanup
	}
	return b.String(), cleanup
}

// debArchives lists the .deb files in dir, in a stable order.
//
// A file whose name is not shell-safe is skipped rather than quoted: it is
// the only thing in this path that came off a network, and a name that does
// not fit the pattern is a reason to use no archive at all rather than a
// reason to build a cleverer quoting rule.
func debArchives(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".deb") {
			continue
		}
		full := filepath.Join(dir, name)
		if !shellSafePath.MatchString(full) {
			continue
		}
		out = append(out, full)
	}
	sort.Strings(out)
	return out
}

// aptFailureDetail is dpkg's own explanation of a failed install.
//
// The captured tail goes into the ERROR, not just the log, and for the same
// reason the ecosystem installer does it: a bare "command failed with exit
// code 100" tells a reader nothing they can act on. dpkg's reason is the
// whole diagnosis.
//
// Measured 2026-10-21, on the Layer 2 container proof: `aes setup --force`
// on git-lfs reported "exit code 100" and nothing else. dpkg's own line was
// "old git-lfs package pre-removal script subprocess returned error exit
// status 1" — the package's pre-removal script runs `git lfs uninstall`,
// which needs the very binary the reinstall is restoring, so dpkg aborts the
// unpack. That is a different problem with a different fix from "the network
// was down", and the user cannot tell them apart without dpkg's line.
func aptFailureDetail(res exec.Result) string {
	// Both streams, and the reason is specific: dpkg writes its diagnosis
	// ("old git-lfs package pre-removal script subprocess returned error
	// exit status 1") to stdout, while apt's own closing line ("E:
	// Sub-process /usr/bin/dpkg returned an error code (1)") goes to stderr.
	// Taking stderr alone keeps the summary and drops the reason; taking
	// stdout alone keeps the reason and drops the summary. The tail of both
	// is the only view that has both.
	tail := lastLines(res.Stdout+"\n"+res.Stderr, 20)
	if tail == "" {
		return ""
	}
	return "\n    " + strings.ReplaceAll(tail, "\n", "\n    ")
}

// authorize asks the user to confirm a printed command.
//
// Anything other than an explicit yes is a no. An EOF — which is what a
// closed or non-interactive stdin looks like — is a no, so a command can
// never run merely because nobody answered (I14).
//
// --yes answers the question in advance: the command was printed, and
// the user already said not to ask. What --yes never suppresses is the
// printing, which happens before this is called.
//
// An input that cannot be a terminal is refused before any read: a
// pipe held open by a parent process blocks ReadString forever, and a
// hang is the one answer worse than a no. The refusal is a
// PrivilegeError, so the run reports the command and exits 5 instead
// of waiting for input that cannot come.
func (p *PackageInstaller) authorize(command string) error {
	if p.mode() == ModeYes {
		return nil
	}
	if p.Authorize != nil {
		return p.Authorize(context.Background(), command)
	}
	in := p.confirmInput()
	if f, ok := in.(*os.File); ok && !isTerminalFile(f) {
		p.printf("aes: no terminal to confirm on; not running: sudo %s\n", command)
		return &exec.PrivilegeError{Command: "sudo " + command, NonInteractive: false}
	}
	p.printf("Run it now? [y/N] ")
	answer, err := p.sharedReader(in).ReadString('\n')
	if err != nil && answer == "" {
		// EOF with nothing read: no confirmation was given.
		p.printf("\nnot confirmed\n")
		return &exec.PrivilegeError{Command: "sudo " + command, NonInteractive: false}
	}
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return nil
	default:
		return &exec.PrivilegeError{Command: "sudo " + command, NonInteractive: false}
	}
}

// confirmInput is where confirmations are read from: the opened
// terminal when the caller provided one, else the configured input,
// else stdin.
func (p *PackageInstaller) confirmInput() io.Reader {
	if p.TTY != nil {
		return p.TTY
	}
	if p.In != nil {
		return p.In
	}
	return os.Stdin
}

// sharedReader returns the one buffered reader for in, building it on
// first use. A fresh reader per prompt would discard whatever the
// previous one buffered past its newline.
func (p *PackageInstaller) sharedReader(in io.Reader) *bufio.Reader {
	if p.reader == nil || p.readerSrc != in {
		p.reader = bufio.NewReader(in)
		p.readerSrc = in
	}
	return p.reader
}

// isTerminalFile reports whether f is a character device a person
// could type on. A pipe or a regular file is not: reading a
// confirmation from either is either a hang or an answer nobody gave.
func isTerminalFile(f *os.File) bool {
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

func (p *PackageInstaller) printf(format string, args ...any) {
	fmt.Fprintf(p.out(), format, args...)
}

// printPrivilegeBox draws the command a user must approve inside a box.
//
// The box is drawn here rather than through internal/progress because this
// package must not reach upward for a sibling: the layering rule is
// one-directional, and a rendering dependency in an installer would make
// every strategy depend on a terminal concern it does not have.
//
// The width tracks the content so a short command does not get a 60-column
// frame. Degrading to plain text when the stream is not a terminal is the
// caller's business — box characters in a log file read worse, but the
// command is still there, which is the part that matters.
func (p *PackageInstaller) printPrivilegeBox(tool, command string) {
	w := p.out()
	title := tool + " needs elevated privileges"
	width := len([]rune(command)) + 4
	if len(title)+6 > width {
		width = len(title) + 6
	}

	fmt.Fprintf(w, "\n╭─ %s ", title)
	for i := len(title) + 4; i <= width; i++ {
		fmt.Fprint(w, "─")
	}
	fmt.Fprintln(w, "╮")
	fmt.Fprintf(w, "│  %s", command)
	for i := 0; i < width-len([]rune(command))-2; i++ {
		fmt.Fprint(w, " ")
	}
	fmt.Fprintln(w, "│")
	fmt.Fprint(w, "╰")
	for i := 0; i < width+1; i++ {
		fmt.Fprint(w, "─")
	}
	fmt.Fprintln(w, "╯")
}

// prepareAptSource installs a tool's declared apt source, if it declares one.
//
// The keyring and the sources list are written to the standard system
// locations, which requires root. That is fine: this only runs when a manifest
// has explicitly declared a third-party repository, and the caller is already
// on the privileged path by the time it matters. A manifest that declares no
// source is a no-op, so ordinary distro packages are untouched.
//
// The key is verified against the digest in the manifest before it is trusted.
// A keyring is what makes apt accept packages from a repository at all, so an
// unverified one is not a lesser risk than an unverified binary — it is the
// thing that decides which binaries are acceptable.
// dearmorKeyring converts an armored (ASCII) GPG keyring to the binary form
// apt's signed-by= expects. It returns the input unchanged if gpg is not
// available or the input is already binary, so a repository that publishes a
// binary keyring keeps working and a missing gpg degrades to the previous
// behaviour rather than failing the install.
func dearmorKeyring(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	// A binary keyring starts with the OpenPGP packet tag 0x99 (secret key
	// packet, long form). An armored one starts with "-----BEGIN PGP".
	if len(data) > 0 && data[0] == 0x99 {
		return data, nil
	}
	if _, err := osexec.LookPath("gpg"); err != nil {
		// The bytes are ARMORED and apt's signed-by= needs the binary form.
		// Writing the armored bytes anyway produces the one failure this
		// whole function exists to prevent: apt reports
		//
		//   NO_PUBKEY FC9CA96ACA026560 ... is not signed
		//
		// for a key that is sitting in the file, and the message points at the
		// key rather than at the format. Measured 2026-09-30 in a clean
		// ubuntu:24.04 with only ca-certificates, curl and git: gpg is not
		// installed, the keyring was written armored, and `vault` reported
		// NO_PUBKEY for a key the manifest had already verified.
		//
		// So this is an error, not a best-effort pass-through. The remedy is
		// one package, and saying so is more use than a keyring that cannot
		// work.
		return nil, fmt.Errorf("the repository key is armored and needs gpg to convert it, "+
			"and gpg is not installed (apt-get install -y gnupg): %w", err)
	}
	// gpg does not write the dearmored keyring to stdout in a way a caller can
	// capture reliably, so it is written to a file and read back. Measured on
	// gpg 2.4.4: `--dearmor --output -` produced an empty stdout, and
	// `--to-stdout` (the more memorable spelling) is not an option at all — gpg
	// answers "invalid option". Both failures surface as a zero-length keyring,
	// which reads as a corrupt download rather than a wrong flag.
	dearmored := path + ".dearmored"
	if err := osexec.Command("gpg", "--batch", "--yes",
		"--dearmor", "--output", dearmored, path).Run(); err != nil {
		return nil, fmt.Errorf("gpg --dearmor: %w", err)
	}
	out, err := os.ReadFile(dearmored)
	os.Remove(dearmored)
	if err != nil {
		return nil, fmt.Errorf("read dearmored keyring: %w", err)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("gpg --dearmor produced no output")
	}
	return out, nil
}

// AptWork is the privileged work one apt action needs, computed before
// any of it runs: the apt-source writes (when the tool declares a
// source) and the install command, each spelled without sudo. The CLI
// gathers the AptWork of every action that needs installing, prints the
// whole batch, and establishes sudo credentials once — so the user sees
// every privileged command of the run before the first one executes.
type AptWork struct {
	Tool string
	// SourceCommands install the declared apt source: the keyring and
	// the sources list, into their system paths.
	SourceCommands []string
	// InstallCommand is the apt install itself.
	InstallCommand string
	// owners is the set of packages that own the tool's binary, for
	// the archive restore a forced repair performs. It is computed
	// once, with the install command, so the two cannot disagree
	// about which package owns the file.
	owners []string
}

// Commands returns every privileged command of this work in execution
// order, without sudo prefixes: source writes, the index refresh they
// require, the install.
func (w AptWork) Commands() []string {
	out := make([]string, 0, len(w.SourceCommands)+2)
	out = append(out, w.SourceCommands...)
	if len(w.SourceCommands) > 0 {
		out = append(out, aptUpdateCommand())
	}
	out = append(out, w.InstallCommand)
	return out
}

// preparedAptSource is a fetched, verified apt source waiting for its
// privileged install commands to run. The files live in a temp
// directory: nothing has touched a system path yet.
type preparedAptSource struct {
	keyringFile string // dearmored keyring bytes, ready to install
	sourcesFile string // the sources.list line, ready to install
	keyringDst  string
	sourcesDst  string
	cleanup     func()
}

// AptWorkFor computes the privileged work for an apt action. Computing
// it fetches and verifies a declared apt source's keyring — work that
// needs no elevation — but writes nothing to a system path. The writes
// are returned as commands for the caller to authorize and run.
//
// It is idempotent within a run: a second call for the same tool
// returns the same prepared source rather than fetching again.
func (p *PackageInstaller) AptWorkFor(ctx context.Context, a Action) (AptWork, error) {
	install, owners := p.aptInstallCommand(ctx, a)
	work := AptWork{Tool: a.Tool, InstallCommand: install, owners: owners}
	src := a.Target.AptSource
	if src == nil || strings.TrimSpace(src.KeyringURL) == "" {
		return work, nil
	}
	if !shaRe.MatchString(src.KeyringSHA256) {
		// A malformed digest is a manifest error, not a runtime one. Refuse
		// rather than fetch a key we cannot check.
		return work, fmt.Errorf("aes: %s declares apt_source.keyring_sha256 %q, which is not 64 hex characters",
			a.Tool, src.KeyringSHA256)
	}
	prep, err := p.prepareAptSourceFiles(ctx, a)
	if err != nil {
		return work, err
	}
	work.SourceCommands = []string{
		"install -D -m 644 " + prep.keyringFile + " " + prep.keyringDst,
		"install -D -m 644 " + prep.sourcesFile + " " + prep.sourcesDst,
	}
	return work, nil
}

// AptWorkPreview is AptWorkFor without the fetch: the same commands,
// with the not-yet-fetched keyring files named as placeholders. It
// exists for --dry-run, which must print the privileged commands a run
// would execute without touching the network to learn them. The
// destinations are real; only the temp sources are placeholders, and
// nothing runs them.
func (p *PackageInstaller) AptWorkPreview(ctx context.Context, a Action) AptWork {
	install, _ := p.aptInstallCommand(ctx, a)
	work := AptWork{Tool: a.Tool, InstallCommand: install}
	src := a.Target.AptSource
	if src == nil || strings.TrimSpace(src.KeyringURL) == "" {
		return work
	}
	dir := p.KeyringsDir
	if dir == "" {
		dir = defaultKeyringsDir
	}
	work.SourceCommands = []string{
		"install -D -m 644 <fetched-keyring> " + filepath.Join(dir, a.Tool+"-archive-keyring.gpg"),
		"install -D -m 644 <fetched-source> /etc/apt/sources.list.d/" + a.Tool + ".list",
	}
	return work
}

// prepareAptSourceFiles fetches, verifies and dearmors a declared apt
// source's keyring into a temp directory and renders its sources line
// beside it. No system path is touched: the keyring apt will read does
// not exist until a privileged `install` command puts it there, after
// the privilege decision.
//
// The key is verified against the digest in the manifest before it is
// trusted. A keyring is what makes apt accept packages from a
// repository at all, so an unverified one is not a lesser risk than an
// unverified binary — it is the thing that decides which binaries are
// acceptable.
func (p *PackageInstaller) prepareAptSourceFiles(ctx context.Context, a Action) (*preparedAptSource, error) {
	if prep, ok := p.prepared[a.Tool]; ok {
		return prep, nil
	}
	src := a.Target.AptSource
	dir := p.KeyringsDir
	if dir == "" {
		dir = defaultKeyringsDir
	}
	keyringDst := filepath.Join(dir, a.Tool+"-archive-keyring.gpg")
	sourcesDst := "/etc/apt/sources.list.d/" + a.Tool + ".list"
	if !shellSafePath.MatchString(keyringDst) || !shellSafePath.MatchString(sourcesDst) {
		return nil, fmt.Errorf("aes: %s: apt source destination is not shell-safe", a.Tool)
	}

	tmpDir, err := os.MkdirTemp("", "aes-apt-source-")
	if err != nil {
		return nil, fmt.Errorf("aes: %s: create temp dir for apt source: %w", a.Tool, err)
	}
	cleanup := func() { os.RemoveAll(tmpDir) }
	if !shellSafePath.MatchString(tmpDir) {
		cleanup()
		return nil, fmt.Errorf("aes: %s: temp dir for apt source is not shell-safe", a.Tool)
	}

	keyringFile := filepath.Join(tmpDir, "keyring.gpg")
	f, err := os.Create(keyringFile)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("aes: %s: create temp keyring: %w", a.Tool, err)
	}
	if err := downloadFile(ctx, src.KeyringURL, f); err != nil {
		f.Close()
		cleanup()
		return nil, fmt.Errorf("aes: %s: fetch the apt keyring: %w", a.Tool, err)
	}
	f.Close()

	// The digest is checked against the bytes as DOWNLOADED, before any
	// conversion. The manifest pins what came off the wire; a keyring
	// rewritten into a different encoding on the way in would be a
	// manifest claim about bytes the user never saw.
	if err := verifyFile(keyringFile, src.KeyringSHA256); err != nil {
		cleanup()
		return nil, fmt.Errorf("aes: %s: verify the apt keyring: %w", a.Tool, err)
	}
	// apt's signed-by= needs a BINARY keyring. A repository that publishes
	// the armored form (postgresql.org does: ACCC4CF8.asc) written verbatim
	// makes apt report NO_PUBKEY for a key that is right there in the
	// file — the failure looks like a missing key rather than a format
	// mismatch. gpg --dearmor converts; the key material is the same,
	// only the envelope changes.
	dearmored, err := dearmorKeyring(keyringFile)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("aes: %s: dearmor the apt keyring: %w", a.Tool, err)
	}
	if err := os.WriteFile(keyringFile, dearmored, 0o644); err != nil {
		cleanup()
		return nil, fmt.Errorf("aes: %s: write the dearmored keyring: %w", a.Tool, err)
	}

	sourcesFile := filepath.Join(tmpDir, "source.list")
	line := fmt.Sprintf("deb [signed-by=%s] %s\n", keyringDst, src.URL)
	if err := os.WriteFile(sourcesFile, []byte(line), 0o644); err != nil {
		cleanup()
		return nil, fmt.Errorf("aes: %s: write the apt sources list: %w", a.Tool, err)
	}

	prep := &preparedAptSource{
		keyringFile: keyringFile,
		sourcesFile: sourcesFile,
		keyringDst:  keyringDst,
		sourcesDst:  sourcesDst,
		cleanup:     cleanup,
	}
	if p.prepared == nil {
		p.prepared = map[string]*preparedAptSource{}
	}
	p.prepared[a.Tool] = prep
	return prep, nil
}

// discardPrepared removes a tool's prepared apt-source files.
func (p *PackageInstaller) discardPrepared(tool string) {
	if prep, ok := p.prepared[tool]; ok {
		prep.cleanup()
		delete(p.prepared, tool)
	}
}

// CleanupPrepared removes every prepared apt-source temp file. The CLI
// calls it at the end of a run; a source already installed has been
// discarded by then, so this only reaps work that never ran.
func (p *PackageInstaller) CleanupPrepared() {
	for tool := range p.prepared {
		p.discardPrepared(tool)
	}
}

// RunAptPreamble executes the privileged preamble of a batch: the dpkg
// repair when one is needed, every tool's apt-source writes, then the
// one index refresh. It runs after the caller has printed the batch and
// established credentials, and it marks each source installed so the
// per-tool installs that follow do not prepare it again.
//
// manual is the full hand-run sequence for the batch, named in a
// PrivilegeError if sudo refuses mid-preamble.
func (p *PackageInstaller) RunAptPreamble(ctx context.Context, works []AptWork, repairDpkg bool, manual string) error {
	if repairDpkg {
		if err := p.RepairDpkg(ctx, manual); err != nil {
			return err
		}
	}
	for _, w := range works {
		if len(w.SourceCommands) == 0 || p.sourcesDone[w.Tool] {
			continue
		}
		if err := p.runSourceCommands(ctx, w.Tool, w.SourceCommands, manual); err != nil {
			return err
		}
	}
	return p.EnsureAptUpdate(ctx, manual)
}

// downloadFile streams url to dest, refusing to write more than maxAssetBytes.
//
// Like the github-release path, transient network failures are retried on
// the fixed schedule in retry.go. The retried unit is the unprivileged HTTP
// fetch only: this function runs before any sudo decision, so a retry here
// cannot re-invoke a privilege path and does not conflict with the no-retry
// rule on apt-get itself. Verification stays outside the boundary: the
// caller checks the keyring digest after this returns.
func downloadFile(ctx context.Context, url string, dest *os.File) error {
	return doDownloadWithRetry(ctx, http.DefaultClient, url, dest, nil)
}

// verifyFile checks the sha256 of path against want, which must be lowercase hex.
func verifyFile(path, want string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != want {
		return fmt.Errorf("sha256 mismatch: expected %s, got %s", want, got)
	}
	return nil
}
