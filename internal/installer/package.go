package installer

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/quangdang46/agents_environment_setup/internal/exec"
	"github.com/quangdang46/agents_environment_setup/internal/manifest"
	"github.com/quangdang46/agents_environment_setup/internal/platform"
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

	// PrivilegeUnavailable records that sudo cannot be used for the
	// rest of this run: authentication failed, the user declined the
	// batch, no terminal exists to ask on, or sudo refused a command.
	// It is sticky on purpose. The retest measured what non-sticky
	// looks like: one wrong password at the batch `sudo -v`, then
	// every apt tool prompted on its own — 15 prompts — and the run
	// exited 6 as though apt had failed (B-5). With the flag set,
	// each remaining apt tool reports its manual step immediately
	// and the run exits 5: one establishment attempt, one clear
	// message, no re-asking.
	PrivilegeUnavailable bool
	// PrivilegeUnavailableReason names why, for the run's narration.
	PrivilegeUnavailableReason string

	// KeepaliveInterval paces the sudo credential refresh while a run is
	// in flight. Zero means 60s.
	KeepaliveInterval time.Duration

	// KeyringsDir is where a declared apt source's keyring is installed.
	// Defaults to /usr/share/keyrings, which is the path apt reads and the
	// one a non-root machine cannot write to. It is a field rather than a
	// constant so a test can point it at a read-only directory and observe the
	// failure the way a non-root user would, without needing root to do it.
	KeyringsDir string

	// HTTPClient fetches declared apt-source keyrings. Nil means
	// http.DefaultClient. It is a field so a test can serve a
	// keyring over a local TLS server the default client would
	// (correctly) refuse to trust.
	HTTPClient *http.Client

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

	// sourcesDone records apt-source identities whose shared source has
	// already been installed by the batch preamble, so installApt does
	// not install the same physical source a second time. It is keyed
	// by source identity, not by tool: node and npm declare the same
	// repository, and the repository exists once or not at all.
	sourcesDone map[string]bool

	// prepared holds apt-source files fetched and verified ahead of the
	// privilege decision, waiting for their privileged install commands
	// to run, keyed by source identity. Fetching and verifying need no
	// elevation; only the final `install` into system paths does.
	prepared map[string]*preparedAptSource

	// sourceRepos records which source identity each repository line
	// (URL + suite) was first declared with, and by which tool. The
	// same repository declared again with a different keyring is a
	// contradiction apt rejects at update time; refusing it while the
	// plan is computed keeps one bad declaration from failing every
	// apt tool in the run.
	sourceRepos map[string]aptSourceRepoOwner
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

// MarkPrivilegeUnavailable makes sudo refusal sticky for the rest
// of the run. The first reason wins: it is the one the user acted
// on, and later refusals are consequences of it.
func (p *PackageInstaller) MarkPrivilegeUnavailable(reason string) {
	if p.PrivilegeUnavailable {
		return
	}
	p.PrivilegeUnavailable = true
	p.PrivilegeUnavailableReason = reason
	p.Preauthorized = false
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

// aptTimeoutFor is the deadline for one apt command that names nPkgs
// packages: 30 minutes for the first, 5 more per additional package,
// capped at 90 minutes.
//
// The numbers are measured, not guessed (real clean-machine run,
// 2026-12-11). The old shared 10-minute deadline killed `apt-get
// install npm` mid-unpack — npm on noble unpacks hundreds of node-*
// packages over a slow mirror — and the kill left dpkg interrupted,
// which then failed every later apt tool in the run and every rerun.
// The slowest successful apt installs measured were ~170s (tailscale,
// including its index refresh) and 163s (vault). 30 minutes is ~3x the
// old ceiling that proved too small and ~10x the slowest measured
// success, so a healthy install finishes far inside it while a truly
// hung apt still cannot hang aes forever. The per-package growth
// covers multi-package reinstalls (owner + named package), and the
// 90-minute cap keeps the worst case bounded.
func aptTimeoutFor(nPkgs int) time.Duration {
	if nPkgs < 1 {
		nPkgs = 1
	}
	d := 30*time.Minute + 5*time.Minute*time.Duration(nPkgs-1)
	if d > 90*time.Minute {
		d = 90 * time.Minute
	}
	return d
}

// aptBaseTimeout is the deadline for apt commands that name no
// package set of their own: the index refresh and the dpkg repair
// steps.
const aptBaseTimeout = 30 * time.Minute

func (p *PackageInstaller) unprivileged() func(context.Context, string) (exec.Result, error) {
	return p.unprivilegedT(defaultPrivilegeTimeout)
}

// unprivilegedT is unprivileged with a caller-chosen deadline. The
// timeout reaches only the default runner, through exec.Options: an
// injected RunUnprivileged still receives just the command, exactly
// as before, so tests assert on commands rather than deadlines.
func (p *PackageInstaller) unprivilegedT(timeout time.Duration) func(context.Context, string) (exec.Result, error) {
	if p.RunUnprivileged != nil {
		return p.RunUnprivileged
	}
	return func(ctx context.Context, cmd string) (exec.Result, error) {
		return exec.Run(ctx, cmd, exec.Options{Timeout: timeout})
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
	return p.privilegedT(defaultPrivilegeTimeout)
}

// privilegedT is privileged with a caller-chosen deadline, for the
// apt commands whose measured duration outgrew the shared default
// (see aptTimeoutFor). As with unprivilegedT, an injected
// RunPrivileged receives the command unchanged; the deadline applies
// only through the default runner's exec.Options. The sudo
// credential paths (sudo -v, SudoValid, the keepalive) deliberately
// stay on privileged() and its default deadline: proving a password
// is not an install and must not inherit an install-sized budget.
func (p *PackageInstaller) privilegedT(timeout time.Duration) func(context.Context, string, exec.Authorization) (exec.Result, error) {
	if p.RunPrivileged != nil {
		return func(ctx context.Context, cmd string, _ exec.Authorization) (exec.Result, error) {
			return p.RunPrivileged(ctx, cmd)
		}
	}
	return func(ctx context.Context, cmd string, auth exec.Authorization) (exec.Result, error) {
		return exec.RunAuthorized(ctx, cmd, exec.Options{Timeout: timeout}, auth)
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
		// A transient brew failure (a network hiccup, another brew
		// process holding its lock) retries once, the same courtesy
		// the apt path already extends: before this, only
		// github-release downloads and apt installs retried, so one
		// dropped connection failed a brew tool for the whole run.
		// The classifier is aptTransientOutput over the command's
		// output plus the error text, not IsTransient(err) alone:
		// the error a failed brew returns is an opaque exit code,
		// and the words that mark the failure transient ("connection
		// reset", "could not resolve") live in brew's own output.
		// The needles are generic network/lock phrases brew emits
		// too; brew's lock wording gets one local addition.
		for attempt := 0; ; attempt++ {
			res, err := p.unprivileged()(ctx, "brew "+verb+" "+pkg)
			if err == nil {
				return nil
			}
			if attempt == 0 && brewTransientOutput(res.Stdout+"\n"+res.Stderr+"\n"+err.Error()) {
				p.detail("brew %s of %s failed transiently; retrying once", verb, a.Tool)
				continue
			}
			return err
		}
	case manifest.ManagerApt:
		return p.installApt(ctx, a)
	default:
		// manifest validation already rejects this, but the installer is
		// reachable from anywhere and must not fall through to a default.
		return fmt.Errorf("install %s: unknown package manager %q (valid: %s, %s)",
			a.Tool, a.Target.Manager, manifest.ManagerBrew, manifest.ManagerApt)
	}
}

// brewTransientOutput reports whether a failed brew command's output
// describes a transient failure. It reuses the apt needle list — the
// network phrases are the same words — and adds brew's own lock
// message, which no apt output contains.
func brewTransientOutput(out string) bool {
	if aptTransientOutput(out) {
		return true
	}
	lower := strings.ToLower(out)
	return strings.Contains(lower, "another active homebrew process") ||
		strings.Contains(lower, "already in progress")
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
	// The shared source is installed once per identity. When the batch
	// preamble already installed it, this tool's remaining source work
	// is only removing its own legacy per-tool files; the install pair
	// must not run again.
	sourceCmds := work.SourceCommands
	if work.SourceID != "" && p.sourcesDone[work.SourceID] {
		sourceCmds = nil
		if work.legacyCleanup != "" {
			sourceCmds = []string{work.legacyCleanup}
		}
	} else if work.SourceID != "" {
		defer p.discardPrepared(work.SourceID)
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
	if work.repair && !p.PrivilegeUnavailable {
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
	// The manual remedy always names the full source sequence, even
	// when this run only needs the legacy cleanup: a human running it
	// by hand starts from whatever state the machine is in, not from
	// this run's preamble.
	manual := manualAptCommand(work.SourceCommands, base)

	if p.PrivilegeUnavailable && !p.root() {
		return &exec.PrivilegeError{Command: manual, NonInteractive: p.mode() == ModeNonInteractive}
	}

	// Already root: no escalation question arises. Containers and CI images
	// land here, and it is why `aes test` needs no password.
	//
	// The commands carry no sudo, so they go down the UNprivileged path.
	// Routing a command that needs no elevation through the privileged runner
	// would have it claim an Authorization it never earned, and the gate would
	// stop meaning anything the first time it was passed something true.
	if p.root() {
		if err := p.runSourceCommands(ctx, work, sourceCmds, manual); err != nil {
			return err
		}
		if err := p.EnsureAptUpdate(ctx, manual); err != nil {
			return err
		}
		// The transient retry applies here too: a mirror hiccup does
		// not care whether the process is root. Neither does the
		// repair+retry: a deadline kill mid-unpack interrupts dpkg
		// whoever ran apt, and the repair runs through the same
		// privileged step (unprivileged as root) as everywhere else.
		transientRetried := false
		repairRetried := false
		for {
			res, err := p.unprivilegedT(work.timeout())(ctx, base)
			if err == nil {
				return nil
			}
			if !repairRetried && needsDpkgRepair(err, res) {
				repairRetried = true
				p.detail("apt install of %s left or found interrupted dpkg state; repairing and retrying once", a.Tool)
				if rerr := p.RepairDpkg(ctx, manual); rerr != nil {
					return fmt.Errorf("install %s: %w%s (dpkg repair also failed: %v)", a.Tool, err, aptFailureDetail(res), rerr)
				}
				continue
			}
			if !transientRetried && aptTransientOutput(res.Stdout+"\n"+res.Stderr) {
				transientRetried = true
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
		if err := p.runSourceCommands(ctx, work, sourceCmds, manual); err != nil {
			return p.printManualOnPrivilege(a.Tool, manual, err)
		}
		if err := p.EnsureAptUpdate(ctx, manual); err != nil {
			return p.printManualOnPrivilege(a.Tool, manual, err)
		}
		return p.runApt(ctx, a.Tool, p.sudoPrefix()+base, manual, p.sudoAuth("apt install"), work.timeout())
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
	if err := p.runSourceCommands(ctx, work, sourceCmds, manual); err != nil {
		return err
	}
	if err := p.EnsureAptUpdate(ctx, manual); err != nil {
		return err
	}
	// Reached only because the commands were printed and then agreed to,
	// which is the whole content of Confirmed.
	return p.runApt(ctx, a.Tool, "sudo "+base, manual, p.sudoAuth("apt install (confirmed by the user)"), work.timeout())
}

// aptInstallCommand builds the apt install command for an action, the
// set of packages that own the tool's binary (the archive-restore
// set), and the deadline the install runs under.
//
// The command carries the environment pin and the lock timeout on every
// invocation: a one-command run cannot answer debconf dialogs, and a
// lock held by unattended-upgrades for a minute is a busy machine, not a
// broken one.
//
// The deadline is computed here, from the same package list the
// command names, so the timeout and the command cannot disagree
// about how much work the install is (see aptTimeoutFor). The
// repair verdict is computed here too, from dpkg's own record, so
// the command and the archive restore cannot disagree about
// whether this is a re-extraction.
func (p *PackageInstaller) aptInstallCommand(ctx context.Context, a Action) (string, []string, bool, time.Duration) {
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

	// A repair is a re-extraction, and two different facts call for
	// one. Force is the caller's decision: state recorded the tool,
	// the binary is gone, --force said correct it. BinaryMissing
	// with the package still in dpkg's database is the same physical
	// situation with no state record behind it — the binary was
	// deleted out from under dpkg on a machine aes never recorded.
	// A plain `apt-get install -y` is a no-op there ("already the
	// newest version"), the install reports success, and
	// verification still says missing: plain setup and --force both
	// failed to converge in the retest (B-6). dpkg's own record is
	// the evidence, so the decision reads it directly instead of
	// trusting the state cache to have noticed.
	repair := a.Force
	if repair || a.BinaryMissing {
		if owner := p.ownerPackage(ctx, a.Name); owner != "" {
			owners = strings.Fields(owner)
			repair = true
		} else if a.BinaryMissing && p.dpkgPackageInstalled(ctx, pkg) {
			repair = true
		}
	}
	if repair {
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
		// pulls the owner in as a dependency. A REPAIR does not: the
		// reinstall restores the named package's own files, the binary the
		// user lost lives in another package, and nothing puts it back. The
		// repair then reports "installed but verification says missing" on a
		// machine where the tool is still broken — the worst outcome,
		// because it says the work was done.
		for _, o := range owners {
			if o != pkg {
				pkgs = append(pkgs, o)
			}
		}
	}
	pkgs = append(pkgs, pkg)
	base += " " + strings.Join(pkgs, " ")
	return base, owners, repair, aptTimeoutFor(len(pkgs))
}

// dpkgPackageInstalled reports whether dpkg's database records pkg
// as installed, whatever the filesystem currently holds. It is the
// evidence that separates "first install" from "the package is
// there but its files are not".
func (p *PackageInstaller) dpkgPackageInstalled(ctx context.Context, pkg string) bool {
	if pkg == "" {
		return false
	}
	res, err := p.unprivileged()(ctx, "dpkg-query -W -f='${Status}' "+exec.ShellQuote(pkg))
	if err != nil {
		return false
	}
	return strings.Contains(res.Stdout, "install ok installed")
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

// dpkgFixBrokenCommand is the second half of the repair: configure
// alone cannot always finish — a package left with unmet dependencies
// by an interrupted transaction needs apt to resolve them, which is
// what --fix-broken does. It carries the same environment pin and
// lock timeout as every other apt command aes runs.
const dpkgFixBrokenCommand = aptEnvPrefix + "apt-get " + aptLockOption + " install -y --fix-broken"

// DpkgRepairCommands is the base dpkg repair sequence, in execution
// order, spelled without sudo: configure everything half-configured,
// then let apt fix whatever dependency state remains.
//
// It is exported so the CLI's privilege batch prints exactly the
// commands RepairDpkg may run, from this one source. A batch that
// printed only the configure step would leave the fix-broken step
// running unprinted — and no privileged command runs before it has
// been printed (I14). The second command runs only when the first
// fails or still reports broken state; printing both is what makes
// running either of them authorized.
//
// The base sequence is not the whole repair when dpkg carries
// reinst-required packages: DpkgRepairPlan prepends a reinstall per
// such package (see reinstRequiredPackages).
func DpkgRepairCommands() []string {
	return []string{dpkgRepairCommand, dpkgFixBrokenCommand}
}

// dpkgReinstallCommand reinstalls one package by name: the repair
// for a reinst-required (iHR) package, whose files dpkg no longer
// trusts. One package per command, deliberately: measured on the
// retest's iHR state, a combined reinstall that also pulled a NEW
// package died on apt's "Internal Error, No file name for
// golang-1.22-go:amd64", while reinstalling the single
// reinst-required package cleaned dpkg immediately.
func dpkgReinstallCommand(pkg string) string {
	return aptEnvPrefix + "apt-get " + aptLockOption + " install -y --reinstall " + pkg
}

// dpkgQueryReinstCommand lists every package with its status
// abbreviation. The abbreviation's third character is dpkg's error
// flag: R means reinst-required — the state a dpkg killed mid-unpack
// leaves behind (iHR: desired install, half-configured, R).
const dpkgQueryReinstCommand = "dpkg-query -W -f='${db:Status-Abbrev} ${Package}\\n'"

// parseReinstRequiredQuery extracts reinst-required package names
// from dpkg-query status-abbreviation output. Names are filtered to
// shell-safe words and deduplicated: they are spelled into a
// privileged command, so a name dpkg would never print must not
// reach the shell.
func parseReinstRequiredQuery(out string) []string {
	var pkgs []string
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		abbrev, pkg := fields[0], fields[1]
		if len(abbrev) < 3 || abbrev[2] != 'R' {
			continue
		}
		if seen[pkg] || !shellSafeWord.MatchString(pkg) {
			continue
		}
		seen[pkg] = true
		pkgs = append(pkgs, pkg)
	}
	sort.Strings(pkgs)
	return pkgs
}

// parseReinstRequiredAudit extracts reinst-required package names
// from `dpkg --audit` output: the "in a mess … must be reinstalled"
// section lists one package per indented line. It is the fallback
// when dpkg-query itself cannot answer.
func parseReinstRequiredAudit(out string) []string {
	var pkgs []string
	seen := map[string]bool{}
	inSection := false
	for _, line := range strings.Split(out, "\n") {
		lower := strings.ToLower(line)
		if strings.Contains(lower, "in a mess") || strings.Contains(lower, "must be reinstalled") {
			inSection = true
			continue
		}
		if !inSection {
			continue
		}
		if strings.TrimSpace(line) == "" {
			if len(pkgs) > 0 {
				break
			}
			continue
		}
		if !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		pkg := fields[0]
		if seen[pkg] || !shellSafeWord.MatchString(pkg) {
			continue
		}
		seen[pkg] = true
		pkgs = append(pkgs, pkg)
	}
	sort.Strings(pkgs)
	return pkgs
}

// reinstRequiredPackages names the packages dpkg flags
// reinst-required. dpkg-query answers first; when it errors without
// naming any, the audit's own section is the fallback. Detection
// needs no privilege.
func (p *PackageInstaller) reinstRequiredPackages(ctx context.Context) []string {
	res, err := p.unprivileged()(ctx, dpkgQueryReinstCommand)
	if pkgs := parseReinstRequiredQuery(res.Stdout); len(pkgs) > 0 {
		return pkgs
	}
	if err == nil {
		return nil
	}
	res, _ = p.unprivileged()(ctx, "dpkg --audit")
	return parseReinstRequiredAudit(res.Stdout + "\n" + res.Stderr)
}

// DpkgRepairPlan is the full repair sequence for the dpkg state as
// it stands now: one reinstall per reinst-required package, then
// the base configure/fix-broken sequence. The CLI's privilege batch
// prints this plan before asking for sudo (I14), and RepairDpkg
// executes it — one computation, so the printed repair and the run
// repair cannot disagree about the reinstalls.
func (p *PackageInstaller) DpkgRepairPlan(ctx context.Context) []string {
	cmds := make([]string, 0, 4)
	for _, pkg := range p.reinstRequiredPackages(ctx) {
		cmds = append(cmds, dpkgReinstallCommand(pkg))
	}
	return append(cmds, DpkgRepairCommands()...)
}

// dpkgInterruptedNeedles are output fragments that mark dpkg state as
// interrupted or half-configured: the state an apt process killed
// mid-transaction leaves behind, and the state in which every later
// apt command fails until someone repairs it. The phrases are
// dpkg's and apt's own, matched case-insensitively.
var dpkgInterruptedNeedles = []string{
	"was interrupted",
	"must manually run",
	"dpkg --configure -a",
	"half-configured",
	"is not configured yet",
	// The reinst-required family: a dpkg killed mid-unpack leaves
	// packages flagged R, apt then refuses with its internal error,
	// and configure reports the dependency it cannot satisfy. All
	// three spellings mean "repair before retrying" (retest C-4).
	"reinst-required",
	"must be reinstalled",
	"in a mess",
	"no file name for",
	"internal error",
	"not fully installed",
	"dependency problems prevent configuration",
}

// dpkgInterruptedOutput reports whether output describes interrupted
// or half-configured dpkg state.
func dpkgInterruptedOutput(out string) bool {
	lower := strings.ToLower(out)
	for _, n := range dpkgInterruptedNeedles {
		if strings.Contains(lower, n) {
			return true
		}
	}
	return false
}

// needsDpkgRepair reports whether a failed apt command left (or
// found) dpkg state that must be repaired before the command can
// succeed: the command was killed by its deadline — which can land
// mid-unpack, exactly how the state is created — or its output
// carries dpkg's interrupted/half-configured diagnosis.
func needsDpkgRepair(err error, res exec.Result) bool {
	if errors.Is(err, exec.ErrTimeout) {
		return true
	}
	if dpkgInterruptedOutput(res.Stdout + "\n" + res.Stderr) {
		return true
	}
	return err != nil && dpkgInterruptedOutput(err.Error())
}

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
	return p.runPrivilegedStepT(ctx, cmd, manual, defaultPrivilegeTimeout)
}

// runPrivilegedStepT is runPrivilegedStep with a caller-chosen
// deadline, for the apt steps that carry the apt timeout (the index
// refresh and the repair sequence). Root still runs unprivileged —
// the deadline changes, the privilege decision does not.
func (p *PackageInstaller) runPrivilegedStepT(ctx context.Context, cmd, manual string, timeout time.Duration) (exec.Result, error) {
	if p.root() {
		return p.unprivilegedT(timeout)(ctx, cmd)
	}
	res, err := p.privilegedT(timeout)(ctx, p.sudoPrefix()+cmd, p.sudoAuth("apt privileged step"))
	if err != nil && (sudoRefused(res) || sudoRefusedText(err.Error())) {
		p.MarkPrivilegeUnavailable("sudo refused a privileged command")
		return res, &exec.PrivilegeError{Command: manual, NonInteractive: p.mode() == ModeNonInteractive}
	}
	return res, err
}

// runSourceCommands executes one work's apt-source commands and marks
// the shared source installed when the install pair actually ran. The
// writes are privileged steps like any other: they run only here,
// after the privilege decision, never while the source is merely
// being prepared.
func (p *PackageInstaller) runSourceCommands(ctx context.Context, work AptWork, cmds []string, manual string) error {
	installed := false
	for _, cmd := range cmds {
		res, err := p.runPrivilegedStep(ctx, cmd, manual)
		if err != nil {
			if _, ok := err.(*exec.PrivilegeError); ok {
				return err
			}
			return fmt.Errorf("install %s: add apt source: %w%s", work.Tool, err, aptFailureDetail(res))
		}
		if work.keyringDst != "" && strings.HasSuffix(cmd, " "+work.keyringDst) {
			installed = true
		}
	}
	if installed && work.SourceID != "" {
		if p.sourcesDone == nil {
			p.sourcesDone = map[string]bool{}
		}
		p.sourcesDone[work.SourceID] = true
		p.discardPrepared(work.SourceID)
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
	// Two independent retry paths, each bounded: the transient
	// schedule (a mirror hiccup) and one repair+retry when the
	// failure says dpkg is interrupted. The repair path is not a
	// longer transient retry — repeating the refresh against a
	// broken dpkg state fails identically until the state is
	// repaired, so the repair has to happen between the attempts.
	repaired := false
	transientAttempt := 0
	for {
		res, err = p.runPrivilegedStepT(ctx, cmd, manual, aptBaseTimeout)
		if err == nil {
			p.aptUpdated = true
			return nil
		}
		if _, ok := err.(*exec.PrivilegeError); ok {
			return err
		}
		if !repaired && needsDpkgRepair(err, res) {
			repaired = true
			p.detail("apt-get update found interrupted dpkg state; repairing and retrying once")
			if rerr := p.RepairDpkg(ctx, manual); rerr != nil {
				if _, ok := rerr.(*exec.PrivilegeError); ok {
					return rerr
				}
				return fmt.Errorf("apt-get update: %w%s (dpkg repair also failed: %v)", err, aptFailureDetail(res), rerr)
			}
			continue
		}
		if aptTransientOutput(res.Stdout+"\n"+res.Stderr) && transientAttempt < len(aptRetryDelays)-1 {
			transientAttempt++
			p.detail("apt-get update failed transiently; retrying")
			if delay := aptRetryDelays[transientAttempt]; delay > 0 {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(delay):
				}
			}
			continue
		}
		break
	}
	return fmt.Errorf("apt-get update: %w%s", err, aptFailureDetail(res))
}

// DpkgNeedsRepair reports whether dpkg is carrying half-configured
// or interrupted state that a repair must finish before installs
// can proceed. The audit itself needs no privilege.
//
// An audit that ERRORS is evidence too, not a clean bill: on a
// machine whose dpkg was interrupted, `dpkg --audit` itself can fail
// while printing the interrupted diagnosis, and reading that error
// as "no repair needed" is how a rerun walked straight back into
// the same cascade. So the audit's output and error text are checked
// for the interrupted markers as well as its stdout.
func (p *PackageInstaller) DpkgNeedsRepair(ctx context.Context) bool {
	res, err := p.unprivileged()(ctx, "dpkg --audit")
	if strings.TrimSpace(res.Stdout) != "" {
		return true
	}
	if dpkgInterruptedOutput(res.Stdout + "\n" + res.Stderr) {
		return true
	}
	return err != nil && dpkgInterruptedOutput(err.Error())
}

// RepairDpkg runs the dpkg repair plan (see DpkgRepairPlan) as
// privileged commands: reinstall each reinst-required package, then
// configure everything half-configured, and when that fails or
// still reports broken state, let apt fix the remaining dependency
// state with --fix-broken.
//
// The reinstalls come first because configure cannot pass a
// reinst-required package: dpkg killed mid-unpack leaves the
// package flagged R and its dependents unconfigurable ("Package
// golang-1.22-src is not installed"), and --fix-broken dies on the
// same state with apt's internal error. Reinstalling the flagged
// package is the one move that clears it (retest C-4).
//
// Configure alone is not always the whole repair either: an
// interrupted transaction can leave a package whose dependencies
// were never satisfied, and `dpkg --configure -a` reports that
// package and stops. --fix-broken is apt's own resolver for exactly
// that state. Running it only when configure did not finish cleanly
// keeps the common case — a plain half-configured package — to the
// one command that fixes it.
func (p *PackageInstaller) RepairDpkg(ctx context.Context, manual string) error {
	plan := p.DpkgRepairPlan(ctx)
	reinstalls := plan[:len(plan)-2]
	configureCmd, fixBrokenCmd := plan[len(plan)-2], plan[len(plan)-1]
	// Print before running (I14). The batch preamble prints the
	// plan up front when repair is known to be needed, but a
	// mid-run repair is contingent work the batch could not list —
	// the timeout that made it necessary had not happened yet. The
	// print therefore happens here, at the moment of execution, so
	// no repair command ever runs unprinted; in the preamble case
	// the line repeats what the batch already showed, which is the
	// honest record of what ran.
	var reinstallErr error
	var reinstallDetail string
	for _, cmd := range reinstalls {
		p.printRepairCommand(cmd)
		res, err := p.runPrivilegedStepT(ctx, cmd, manual, aptBaseTimeout)
		if err != nil {
			if _, ok := err.(*exec.PrivilegeError); ok {
				return err
			}
			if reinstallErr == nil {
				reinstallErr = err
				reinstallDetail = aptFailureDetail(res)
			}
		}
	}
	p.printRepairCommand(configureCmd)
	res, err := p.runPrivilegedStepT(ctx, configureCmd, manual, aptBaseTimeout)
	if err != nil {
		if _, ok := err.(*exec.PrivilegeError); ok {
			return err
		}
	} else if !dpkgInterruptedOutput(res.Stdout + "\n" + res.Stderr) {
		// Configure is clean. A failed reinstall that configure
		// nevertheless absorbed is not a failed repair — the audit
		// is the verdict, and a clean audit means dpkg converged.
		if reinstallErr == nil || !p.DpkgNeedsRepair(ctx) {
			return nil
		}
	}
	// Configure failed, or succeeded while still reporting broken
	// state: finish the repair with apt's resolver.
	configureErr := err
	configureDetail := aptFailureDetail(res)
	p.printRepairCommand(fixBrokenCmd)
	res, err = p.runPrivilegedStepT(ctx, fixBrokenCmd, manual, aptBaseTimeout)
	if err != nil {
		if _, ok := err.(*exec.PrivilegeError); ok {
			return err
		}
		var parts []string
		if reinstallErr != nil {
			parts = append(parts, fmt.Sprintf("reinstall reinst-required packages: %v%s", reinstallErr, reinstallDetail))
		}
		if configureErr != nil {
			parts = append(parts, fmt.Sprintf("dpkg --configure -a: %v%s", configureErr, configureDetail))
		}
		parts = append(parts, fmt.Sprintf("apt-get install --fix-broken: %v%s", err, aptFailureDetail(res)))
		return errors.New(strings.Join(parts, "; "))
	}
	if p.DpkgNeedsRepair(ctx) {
		return errors.New("dpkg repair did not converge: dpkg --audit still reports broken state after the repair sequence")
	}
	return nil
}

// printRepairCommand announces one repair command immediately before
// it runs, spelled the way it will execute: bare as root, under the
// run's sudo prefix otherwise.
func (p *PackageInstaller) printRepairCommand(cmd string) {
	if p.root() {
		p.printf("aes: running repair command: %s\n", cmd)
		return
	}
	p.printf("aes: running repair command: %s%s\n", p.sudoPrefix(), cmd)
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
// here; the CLI's deferred end-of-run pass is the longer retry. A
// failure that left or found interrupted dpkg state — including this
// command's own deadline expiring mid-transaction — runs the dpkg
// repair sequence and retries once, so one slow tool cannot poison
// every apt tool after it.
func (p *PackageInstaller) runApt(ctx context.Context, tool, cmd, manual string, auth exec.Authorization, timeout time.Duration) error {
	// Two independent retry paths, each at most once: the transient
	// retry for a busy machine or a network hiccup, and the
	// repair+retry for interrupted dpkg state. The repair path
	// exists because a deadline kill can land mid-unpack (measured:
	// the npm install killed at the old 10-minute ceiling), and
	// from that moment every apt command fails with dpkg's
	// interrupted diagnosis until someone runs the repair — a plain
	// retry repeats the failure, and leaving the repair to the user
	// fails the whole rest of the run for one tool's slowness.
	//
	// A sudo refusal is classified before either path: it is a
	// PrivilegeError, and a retry must never become a second
	// password prompt.
	transientRetried := false
	repairRetried := false
	for {
		res, err := p.privilegedT(timeout)(ctx, cmd, auth)
		if err == nil {
			return nil
		}
		if sudoRefused(res) || sudoRefusedText(err.Error()) {
			p.MarkPrivilegeUnavailable("sudo refused a privileged command")
			p.printf("aes: could not install %s automatically. Run this yourself:\n\n    %s\n\n", tool, manual)
			return &exec.PrivilegeError{Command: manual, NonInteractive: p.mode() == ModeNonInteractive}
		}
		if !repairRetried && needsDpkgRepair(err, res) {
			repairRetried = true
			p.detail("apt install of %s left or found interrupted dpkg state; repairing and retrying once", tool)
			if rerr := p.RepairDpkg(ctx, manual); rerr != nil {
				if _, ok := rerr.(*exec.PrivilegeError); ok {
					p.printf("aes: could not install %s automatically. Run this yourself:\n\n    %s\n\n", tool, manual)
					return rerr
				}
				// The original failure stays the headline — it is
				// why this install failed — with the repair's own
				// diagnosis attached, and no second retry: a repair
				// that could not finish will not finish on a loop.
				return fmt.Errorf("install %s: %w%s (dpkg repair also failed: %v)", tool, err, aptFailureDetail(res), rerr)
			}
			continue
		}
		if !transientRetried && aptTransientOutput(res.Stdout+"\n"+res.Stderr) {
			transientRetried = true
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
		p.MarkPrivilegeUnavailable("no terminal to confirm privileged steps on")
		return &exec.PrivilegeError{Command: "sudo " + command, NonInteractive: false}
	}
	p.printf("Run it now? [y/N] ")
	answer, err := p.sharedReader(in).ReadString('\n')
	if err != nil && answer == "" {
		// EOF with nothing read: no confirmation was given.
		p.printf("\nnot confirmed\n")
		p.MarkPrivilegeUnavailable("privileged steps were not confirmed")
		return &exec.PrivilegeError{Command: "sudo " + command, NonInteractive: false}
	}
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return nil
	default:
		p.MarkPrivilegeUnavailable("privileged steps were not confirmed")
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

// isTerminalFile reports whether f is a terminal a person could
// type on, by the kernel's answer (platform.IsTerminal). A pipe, a
// regular file and /dev/null are not: reading a confirmation from
// any of them is either a hang or an answer nobody gave, and
// ModeCharDevice cannot tell /dev/null from a tty (retest B-7).
func isTerminalFile(f *os.File) bool {
	return platform.IsTerminal(f)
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
// dearmorKeyring converts an armored (ASCII) GPG keyring to the binary
// form apt's signed-by= expects, in Go. It used to shell out to
// gpg --dearmor, but staging a keyring happens before the privilege
// decision — before gnupg can have been installed — so on a clean
// machine the first apt-source tool failed with "gpg is not
// installed" and only a rerun, after another tool had pulled gnupg
// in, succeeded (retest B-2). The conversion is base64 plus a
// CRC-24; nothing about it needs an external program, and depending
// on install order for it was the bug.
func dearmorKeyring(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return dearmorKeyringBytes(data)
}

// dearmorKeyringBytes decodes ASCII-armored OpenPGP key material to
// its binary form. A binary keyring (first byte an OpenPGP packet
// tag, high bit set) passes through unchanged. Anything else is an
// error, never a best-effort pass-through: writing armored bytes
// where apt expects binary produces NO_PUBKEY for a key that is
// sitting in the file, a failure that points at the key rather than
// at the format.
func dearmorKeyringBytes(data []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("the repository keyring is empty")
	}
	if !bytes.HasPrefix(trimmed, []byte("-----BEGIN PGP")) {
		if trimmed[0]&0x80 != 0 {
			return data, nil
		}
		return nil, fmt.Errorf("the repository keyring is neither an armored PGP block nor a binary OpenPGP keyring")
	}

	var out []byte
	rest := trimmed
	blocks := 0
	for {
		begin := bytes.Index(rest, []byte("-----BEGIN PGP"))
		if begin < 0 {
			break
		}
		rest = rest[begin:]
		block, consumed, err := decodeArmorBlock(rest)
		if err != nil {
			return nil, err
		}
		out = append(out, block...)
		blocks++
		rest = rest[consumed:]
	}
	if blocks == 0 || len(out) == 0 {
		return nil, fmt.Errorf("the repository keyring contains no decodable PGP block")
	}
	return out, nil
}

// decodeArmorBlock decodes one ASCII armor block starting at the
// "-----BEGIN" line of data, returning the decoded bytes and how
// many bytes of data the block consumed. Armor headers (Key: Value
// lines before the blank line) are skipped; the base64 body may
// wrap; a trailing "=XXXX" line is the CRC-24 of the decoded bytes
// and is verified when present.
func decodeArmorBlock(data []byte) ([]byte, int, error) {
	lines := strings.Split(string(data), "\n")
	consumed := 0
	i := 0
	advance := func() string {
		line := strings.TrimRight(lines[i], "\r")
		consumed += len(lines[i]) + 1
		i++
		return line
	}
	if i >= len(lines) || !strings.HasPrefix(lines[i], "-----BEGIN PGP") {
		return nil, 0, fmt.Errorf("armored keyring does not start with a PGP header")
	}
	advance()
	// Armor headers run until the first blank line.
	for i < len(lines) {
		line := advance()
		if strings.TrimSpace(line) == "" {
			break
		}
	}
	var body strings.Builder
	var crcLine string
	ended := false
	for i < len(lines) {
		line := strings.TrimSpace(advance())
		if strings.HasPrefix(line, "-----END PGP") {
			ended = true
			break
		}
		if strings.HasPrefix(line, "=") {
			crcLine = line[1:]
			continue
		}
		body.WriteString(line)
	}
	if !ended {
		return nil, 0, fmt.Errorf("armored keyring block has no END line")
	}
	decoded, err := base64.StdEncoding.DecodeString(body.String())
	if err != nil {
		return nil, 0, fmt.Errorf("armored keyring body is not valid base64: %w", err)
	}
	if crcLine != "" {
		want, err := base64.StdEncoding.DecodeString(crcLine)
		if err != nil || len(want) != 3 {
			return nil, 0, fmt.Errorf("armored keyring checksum line is malformed")
		}
		got := crc24(decoded)
		if byte(got>>16) != want[0] || byte(got>>8) != want[1] || byte(got) != want[2] {
			return nil, 0, fmt.Errorf("armored keyring checksum mismatch: the downloaded key material is damaged")
		}
	}
	if consumed > len(data) {
		consumed = len(data)
	}
	return decoded, consumed, nil
}

// crc24 is the OpenPGP CRC-24 (RFC 4880 §6.1): polynomial 0x1864CFB,
// initial value 0xB704CE.
func crc24(data []byte) uint32 {
	crc := uint32(0xB704CE)
	for _, c := range data {
		crc ^= uint32(c) << 16
		for i := 0; i < 8; i++ {
			crc <<= 1
			if crc&0x1000000 != 0 {
				crc ^= 0x1864CFB
			}
		}
	}
	return crc & 0xFFFFFF
}

// AptWork is the privileged work one apt action needs, computed before
// any of it runs: the apt-source writes (when the tool declares a
// source) and the install command, each spelled without sudo. The CLI
// gathers the AptWork of every action that needs installing, prints the
// whole batch, and establishes sudo credentials once — so the user sees
// every privileged command of the run before the first one executes.
type AptWork struct {
	Tool string
	// SourceID identifies the physical apt source this work declares:
	// one repository (URL + suite) with one keyring. Two tools
	// declaring the same source share an ID, and the source is
	// installed once under destinations derived from the ID — never
	// once per tool under tool-named files, which is how apt came to
	// refuse the whole sources set over conflicting Signed-By values
	// (retest B-1). Empty when the tool declares no source.
	SourceID string
	// SourceCommands install the declared apt source: the legacy
	// cleanup, the keyring and the sources list, into their system
	// paths. Works sharing a SourceID carry the same install pair;
	// execution dedupes it.
	SourceCommands []string
	// InstallCommand is the apt install itself.
	InstallCommand string
	// owners is the set of packages that own the tool's binary, for
	// the archive restore a forced repair performs. It is computed
	// once, with the install command, so the two cannot disagree
	// about which package owns the file.
	owners []string
	// installTimeout is the deadline InstallCommand runs under,
	// scaled to the packages it names (see aptTimeoutFor). It is
	// computed with the command so a printed batch and the run
	// that executes it share one budget. Zero (a hand-built
	// AptWork in a test) falls back to the base apt timeout.
	installTimeout time.Duration
	// repair records that the install is a re-extraction (--reinstall)
	// rather than a first install, so the archive restore runs.
	repair bool
	// legacyCleanup removes this tool's per-tool source files from
	// the pre-dedupe naming, so a machine that ran the broken
	// version converges instead of keeping a conflicting list.
	legacyCleanup string
	// keyringDst and sourcesDst are the shared destinations, kept so
	// execution can tell the install pair from the cleanup.
	keyringDst string
	sourcesDst string
}

// timeout is the deadline for this work's install command.
func (w AptWork) timeout() time.Duration {
	if w.installTimeout > 0 {
		return w.installTimeout
	}
	return aptBaseTimeout
}

// aptSourceRepoOwner records the first declaration of a repository.
type aptSourceRepoOwner struct {
	id   string
	tool string
}

// aptSourceIdentity derives the identity of a declared apt source and
// the repository key it belongs to. The identity covers the
// repository line (URL + suite + components, whitespace-normalized),
// the keyring location and the pinned keyring digest: two
// declarations with the same identity are the same physical source,
// and two with the same repository key but different identities are a
// contradiction.
func aptSourceIdentity(src *manifest.AptSource) (id, repoKey string) {
	repoKey = strings.Join(strings.Fields(src.URL), " ")
	material := repoKey + "\n" + strings.TrimSpace(src.KeyringURL) + "\n" +
		strings.ToLower(strings.TrimSpace(src.KeyringSHA256))
	sum := sha256.Sum256([]byte(material))
	return hex.EncodeToString(sum[:16]), repoKey
}

// aptSourceDestinations returns the shared system paths for a source
// identity: one keyring and one list, named for the source rather
// than for whichever tool happened to declare it first.
func aptSourceDestinations(keyringsDir, id string) (keyringDst, sourcesDst string) {
	return filepath.Join(keyringsDir, "aes-apt-source-"+id+".gpg"),
		"/etc/apt/sources.list.d/aes-apt-source-" + id + ".list"
}

// legacyAptSourceCleanup is the command removing a tool's per-tool
// source files from the pre-dedupe naming. The list goes first in
// the same rm invocation's argument order is irrelevant — both files
// disappear before the index refresh runs.
func legacyAptSourceCleanup(keyringsDir, tool string) string {
	return "rm -f -- /etc/apt/sources.list.d/" + tool + ".list " +
		filepath.Join(keyringsDir, tool+"-archive-keyring.gpg")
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
	id          string // source identity this preparation belongs to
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
	install, owners, repair, timeout := p.aptInstallCommand(ctx, a)
	work := AptWork{Tool: a.Tool, InstallCommand: install, owners: owners, repair: repair, installTimeout: timeout}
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
	id, repoKey := aptSourceIdentity(src)
	if p.sourceRepos == nil {
		p.sourceRepos = map[string]aptSourceRepoOwner{}
	}
	if owner, seen := p.sourceRepos[repoKey]; seen && owner.id != id {
		return work, fmt.Errorf("aes: %s declares a conflicting apt source for %q: "+
			"%s already declared the same repository with a different keyring, "+
			"and apt refuses a repository signed by two different keys",
			a.Tool, repoKey, owner.tool)
	}
	p.sourceRepos[repoKey] = aptSourceRepoOwner{id: id, tool: a.Tool}
	prep, err := p.prepareAptSourceFiles(ctx, a, id)
	if err != nil {
		return work, err
	}
	dir := p.KeyringsDir
	if dir == "" {
		dir = defaultKeyringsDir
	}
	work.SourceID = id
	work.keyringDst, work.sourcesDst = prep.keyringDst, prep.sourcesDst
	work.legacyCleanup = legacyAptSourceCleanup(dir, a.Tool)
	work.SourceCommands = []string{
		work.legacyCleanup,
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
	install, _, repair, timeout := p.aptInstallCommand(ctx, a)
	work := AptWork{Tool: a.Tool, InstallCommand: install, repair: repair, installTimeout: timeout}
	src := a.Target.AptSource
	if src == nil || strings.TrimSpace(src.KeyringURL) == "" {
		return work
	}
	dir := p.KeyringsDir
	if dir == "" {
		dir = defaultKeyringsDir
	}
	id, _ := aptSourceIdentity(src)
	keyringDst, sourcesDst := aptSourceDestinations(dir, id)
	work.SourceID = id
	work.keyringDst, work.sourcesDst = keyringDst, sourcesDst
	work.legacyCleanup = legacyAptSourceCleanup(dir, a.Tool)
	work.SourceCommands = []string{
		work.legacyCleanup,
		"install -D -m 644 <fetched-keyring> " + keyringDst,
		"install -D -m 644 <fetched-source> " + sourcesDst,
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
func (p *PackageInstaller) prepareAptSourceFiles(ctx context.Context, a Action, id string) (*preparedAptSource, error) {
	if prep, ok := p.prepared[id]; ok {
		return prep, nil
	}
	src := a.Target.AptSource
	dir := p.KeyringsDir
	if dir == "" {
		dir = defaultKeyringsDir
	}
	keyringDst, sourcesDst := aptSourceDestinations(dir, id)
	if !shellSafePath.MatchString(keyringDst) || !shellSafePath.MatchString(sourcesDst) ||
		!shellSafePath.MatchString(filepath.Join(dir, a.Tool+"-archive-keyring.gpg")) ||
		!shellSafePath.MatchString("/etc/apt/sources.list.d/"+a.Tool+".list") {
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
	if err := p.downloadKeyring(ctx, src.KeyringURL, f); err != nil {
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
	// mismatch. dearmorKeyring converts in Go; the key material is
	// the same, only the envelope changes.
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
		id:          id,
		keyringFile: keyringFile,
		sourcesFile: sourcesFile,
		keyringDst:  keyringDst,
		sourcesDst:  sourcesDst,
		cleanup:     cleanup,
	}
	if p.prepared == nil {
		p.prepared = map[string]*preparedAptSource{}
	}
	p.prepared[id] = prep
	return prep, nil
}

// discardPrepared removes a source identity's prepared apt-source files.
func (p *PackageInstaller) discardPrepared(id string) {
	if prep, ok := p.prepared[id]; ok {
		prep.cleanup()
		delete(p.prepared, id)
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
	executed := map[string]bool{}
	for _, w := range works {
		if len(w.SourceCommands) == 0 {
			continue
		}
		// Works sharing a source identity carry the same install
		// pair; it runs once. The per-tool legacy cleanup differs
		// and still runs for every tool, so files left by the old
		// per-tool naming are removed before the index refresh.
		cmds := w.SourceCommands
		if w.SourceID != "" && p.sourcesDone[w.SourceID] {
			cmds = nil
			if w.legacyCleanup != "" {
				cmds = []string{w.legacyCleanup}
			}
		}
		var pending []string
		for _, cmd := range cmds {
			if !executed[cmd] {
				pending = append(pending, cmd)
			}
		}
		if len(pending) == 0 {
			continue
		}
		if err := p.runSourceCommands(ctx, w, pending, manual); err != nil {
			return err
		}
		for _, cmd := range pending {
			executed[cmd] = true
		}
	}
	return p.EnsureAptUpdate(ctx, manual)
}

// downloadKeyring streams url to dest, refusing to write more than maxAssetBytes.
//
// Like the github-release path, transient network failures are retried on
// the fixed schedule in retry.go. The retried unit is the unprivileged HTTP
// fetch only: this function runs before any sudo decision, so a retry here
// cannot re-invoke a privilege path and does not conflict with the no-retry
// rule on apt-get itself. Verification stays outside the boundary: the
// caller checks the keyring digest after this returns.
// keyringFetchTimeout bounds one keyring fetch attempt. A keyring is a
// few kilobytes; 30s is generous for any working connection and short
// enough that a stall costs one retry slot, not the run. Without it the
// fetch rode http.DefaultClient, which has no timeout at all, and a
// stalled tailscale keyring fetch failed the whole v0.3.0 public-path
// acceptance run (issue #82) where a retry would have resumed cleanly.
const keyringFetchTimeout = 30 * time.Second

func (p *PackageInstaller) downloadKeyring(ctx context.Context, url string, dest *os.File) error {
	client := p.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	r := retrier{delays: retrySchedule, sleep: sleepContext, attemptTimeout: keyringFetchTimeout}
	return r.download(ctx, client, url, dest, p.out())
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
