package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/quangdang46/agents_environment_setup/internal/exec"
	"github.com/quangdang46/agents_environment_setup/internal/installer"
	"github.com/quangdang46/agents_environment_setup/internal/manifest"
	"github.com/quangdang46/agents_environment_setup/internal/progress"
	"github.com/quangdang46/agents_environment_setup/internal/resolver"
	"github.com/quangdang46/agents_environment_setup/internal/state"
	"github.com/quangdang46/agents_environment_setup/internal/verifier"
)

// This file is the run-level privilege decision: compute every
// privileged command the run will need, print them all, establish sudo
// credentials once, then let the installs proceed without asking again.
//
// The per-tool alternative — print, ask, sudo, repeat twenty times —
// is what made `aes setup` a sequence of interruptions instead of one
// command. The security property does not change: no privileged
// command runs before it has been printed (I14), and interactive runs
// still confirm. What changes is that the confirmation covers the
// whole batch the user just read, not one tool at a time.

// privilegeBatch is the run's privileged work, computed from the
// actions that actually need installing.
type privilegeBatch struct {
	works []installer.AptWork
	// repairDpkg records that `dpkg --audit` found half-configured
	// state, so the batch starts with the repair step.
	repairDpkg bool
	// repairCommands is the repair plan computed for the dpkg
	// state as it stands (reinstalls for reinst-required packages,
	// then configure/fix-broken), spelled without sudo. It is
	// computed once, here, so the printed batch names the actual
	// reinstalls the preamble will run (I14) instead of a static
	// sequence that omits them.
	repairCommands []string
	// commands is every privileged command of the batch in execution
	// order, spelled with sudo: what the user is shown, what the JSON
	// envelope carries, and what a human runs by hand if sudo cannot.
	commands []string
	// noCredentialCache records that sudo accepted the password but
	// does not cache it (timestamp_timeout=0): the keepalive cannot
	// hold, and privileged commands may ask again. The summary says
	// so instead of letting the repeated prompts speak for themselves.
	noCredentialCache bool
}

// sudoNoCacheWarning is the one wording for a sudo that does not cache
// credentials, shared by the authorize-time warning and the summary so
// the two cannot drift into different remedies.
const sudoNoCacheWarning = "sudo on this machine does not cache credentials (timestamp_timeout=0), so privileged commands may ask for your password again despite the one-time check. To restore one-password runs, set timestamp_timeout in sudoers (sudo visudo); aes does not change sudoers."

// buildPrivilegeBatch computes the batch from pre-verified actions.
//
// An action contributes only when it will actually install: a tool
// that already verifies needs no privilege, and a drifted tool
// without --force will fail the drift gate before any installer runs,
// so asking sudo for it would ask for work that never happens. The
// privilege question itself is derived from the strategy (I2) — the
// batch never reads a manifest field for it.
//
// A tool whose apt source cannot be prepared (keyring fetch or digest
// failure) is recorded in errs and left out of the batch: the failure
// is that tool's, reported when its turn comes, and must not stop the
// rest of the run from being authorized.
func buildPrivilegeBatch(ctx context.Context, app *App, rc *runContext, store *state.Store, actions []resolver.Action, pre map[string]verifier.Result, f *Flags) (*privilegeBatch, map[string]error) {
	pkg := app.registry(f).PackageInstaller()
	if pkg == nil {
		return nil, nil
	}
	batch := &privilegeBatch{}
	errs := map[string]error{}
	worksByTool := map[string]installer.AptWork{}

	// computeWork builds one action's privileged work, or reports
	// that the action contributes none (already verified, drift
	// gated, unsupported, or not privileged).
	computeWork := func(a resolver.Action) (installer.AptWork, bool, error) {
		tool, ok := rc.Catalog.ByName(a.Tool)
		if !ok {
			return installer.AptWork{}, false, nil
		}
		target, supported := rc.Host.Target(tool)
		if !supported || !manifest.RequiresPrivilege(target) {
			return installer.AptWork{}, false, nil
		}
		current, seen := pre[a.Tool]
		if seen && current.Status == verifier.StatusOK {
			return installer.AptWork{}, false, nil
		}
		_, recorded := store.Get(a.Tool)
		drifted := recorded && seen && current.Status == verifier.StatusMissing
		if drifted && !f.Force {
			return installer.AptWork{}, false, nil
		}
		action := installer.Action{
			Tool:   a.Tool,
			Name:   installNameOf(tool),
			Target: target,
			Host:   rc.Host,
			Reason: a.Reason,
			Force:  drifted,
			// The batch prints what will run, so it carries the
			// same repair evidence the install will act on.
			BinaryMissing: seen && current.Status == verifier.StatusMissing,
		}
		if f.DryRun {
			return pkg.AptWorkPreview(ctx, action), true, nil
		}
		work, err := pkg.AptWorkFor(ctx, action)
		return work, err == nil, err
	}

	for _, a := range actions {
		work, contributes, err := computeWork(a)
		if err != nil {
			errs[a.Tool] = err
			continue
		}
		if contributes {
			worksByTool[a.Tool] = work
		}
	}

	// One retry for failed staging. Computing a work fetches and
	// verifies the tool's apt-source keyring, and a transient fetch
	// failure (a dropped connection, a mirror hiccup) used to
	// silently shrink the plan: the retest's first fresh attempt
	// printed a batch missing the apt_source steps for several
	// tools, and only the resume plan was complete. The plan the
	// user approves must be the plan that runs, so a staging
	// failure gets exactly one more attempt before the batch is
	// printed — and if it still fails, runSetup names it before
	// any sudo prompt.
	if !f.DryRun {
		for _, a := range actions {
			if _, failed := errs[a.Tool]; !failed {
				continue
			}
			work, contributes, err := computeWork(a)
			if err != nil {
				errs[a.Tool] = err
				continue
			}
			delete(errs, a.Tool)
			if contributes {
				worksByTool[a.Tool] = work
			}
		}
	}

	for _, a := range actions {
		if work, ok := worksByTool[a.Tool]; ok {
			batch.works = append(batch.works, work)
		}
	}
	if len(batch.works) == 0 {
		return batch, errs
	}
	if !f.DryRun && pkg.DpkgNeedsRepair(ctx) {
		batch.repairDpkg = true
		batch.repairCommands = pkg.DpkgRepairPlan(ctx)
	}
	batch.commands = batchCommands(batch)
	return batch, errs
}

// batchCommands flattens a batch into execution order: the dpkg repair
// first, then every source write, the one index refresh, then the
// installs. The refresh appears once even when several tools declare
// sources — the preamble runs it once, and the printed list must match
// what runs.
func batchCommands(batch *privilegeBatch) []string {
	var out []string
	if batch.repairDpkg {
		// The repair plan comes from the installer, the one place
		// that decides what repairing dpkg runs: the printed batch
		// must name every command the preamble may execute (the
		// reinst-required reinstalls, the configure step, and the
		// --fix-broken step it falls through to), or a privileged
		// command would run that the user was never shown.
		cmds := batch.repairCommands
		if len(cmds) == 0 {
			cmds = installer.DpkgRepairCommands()
		}
		for _, c := range cmds {
			out = append(out, "sudo "+c)
		}
	}
	needsUpdate := len(batch.works) > 0
	// Works sharing one apt source carry the same install pair; the
	// printed plan names each physical write once (retest B-1). The
	// per-tool legacy cleanups differ and all stay.
	seenSource := map[string]bool{}
	for _, w := range batch.works {
		for _, c := range w.SourceCommands {
			if seenSource[c] {
				continue
			}
			seenSource[c] = true
			out = append(out, "sudo "+c)
		}
	}
	if needsUpdate {
		out = append(out, "sudo env DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=a apt-get -o DPkg::Lock::Timeout=120 update")
	}
	for _, w := range batch.works {
		out = append(out, "sudo "+w.InstallCommand)
	}
	return out
}

// authorizeBatch prints the batch and establishes sudo credentials
// once. It returns a stop function for the credential keepalive.
//
// Every path that cannot establish credentials leaves the batch
// unauthorized and returns normally: the installs that need privilege
// then fail individually with their manual commands, the rest of the
// run proceeds, and the exit code is 5. Refusing the whole run because
// sudo is unavailable would punish the tools that never needed it.
//
// The empty batch is the re-run case: nothing to install, nothing to
// ask. A setup that asks for a password to confirm it has no work is
// a setup people stop running.
func authorizeBatch(ctx context.Context, app *App, f *Flags, batch *privilegeBatch, pr *progress.Printer) func() {
	noop := func() {}
	if batch == nil || len(batch.works) == 0 {
		return noop
	}
	pkg := app.registry(f).PackageInstaller()
	if pkg == nil {
		return noop
	}
	defer pkg.CleanupPrepared()

	printPrivilegeBatch(app, batch.commands)
	manual := strings.Join(batch.commands, " && ")

	established := false
	switch {
	case pkg.SudoValid(ctx):
		established = true
	case privilegeMode(f) == installer.ModeNonInteractive:
		pkg.MarkPrivilegeUnavailable("sudo credentials are not available non-interactively")
		pr.Warn("sudo credentials are not available; privileged steps will be reported for a human to run")
	default:
		established = establishSudo(ctx, app, f, pkg, pr)
	}
	if !established {
		// One establishment attempt is all the run gets. Marking
		// privilege unavailable here is what stops every apt tool
		// from prompting on its own after the batch failed —
		// the 15-prompt wrong-password run of retest B-5. The
		// tools report their manual steps and the run exits 5.
		pkg.MarkPrivilegeUnavailable("sudo credentials could not be established")
		return noop
	}

	// Credentials established is not the same as credentials cached.
	// Probe the cache the way the keepalive will: a `sudo -n true`
	// that fails right after a successful `sudo -v` is
	// timestamp_timeout=0, and the honest move is to say so now —
	// before the preamble — not after the third surprise prompt.
	if !pkg.SudoCacheWorks(ctx) {
		batch.noCredentialCache = true
		pr.Warn("%s", sudoNoCacheWarning)
	}

	pkg.Preauthorized = true
	if err := pkg.RunAptPreamble(ctx, batch.works, batch.repairDpkg, manual); err != nil {
		var pe *exec.PrivilegeError
		if errors.As(err, &pe) {
			// Sudo refused mid-preamble (a credential that expired
			// between the check and the work). Privilege is
			// unavailable for the rest of the run: the tools
			// report their manual steps and the run exits 5,
			// rather than each tool asking again.
			pkg.MarkPrivilegeUnavailable("sudo refused during the privileged preamble")
			pr.Warn("sudo refused during the privileged preamble; privileged steps will be reported for a human to run")
			return noop
		}
		// A preamble failure that is not about privilege (the index
		// refresh hit a dead mirror) is retried inside each install,
		// so it is a warning here, not a verdict.
		pr.Warn("privileged preamble: %v", err)
	}
	return pkg.StartKeepalive(ctx)
}

// establishSudo runs the interactive half of sudo-once: open the
// terminal, confirm the printed batch (interactive mode only; --yes
// already answered), then `sudo -v` once on that terminal.
func establishSudo(ctx context.Context, app *App, f *Flags, pkg *installer.PackageInstaller, pr *progress.Printer) bool {
	tty, err := app.openTTY()
	if err != nil {
		// No terminal to ask on. This is the B4 case: report rather
		// than block. The batch was printed above; the installs that
		// need it will fail with the same commands and exit 5.
		pkg.MarkPrivilegeUnavailable("no terminal available to confirm privileged steps")
		pr.Warn("no terminal available to confirm privileged steps; they will be reported for a human to run")
		return false
	}
	if app.TTYFile == nil {
		defer tty.Close()
	}
	pkg.TTY = tty

	if privilegeMode(f) == installer.ModeInteractive {
		fmt.Fprint(app.Err, "Run these privileged commands? [y/N] ")
		answer, rerr := bufio.NewReader(tty).ReadString('\n')
		if rerr != nil && answer == "" {
			fmt.Fprintln(app.Err, "\nnot confirmed")
			pkg.MarkPrivilegeUnavailable("privileged commands were not confirmed")
			return false
		}
		switch strings.ToLower(strings.TrimSpace(answer)) {
		case "y", "yes":
		default:
			pkg.MarkPrivilegeUnavailable("privileged commands were not confirmed")
			pr.Warn("privileged commands not confirmed; they will be reported for a human to run")
			return false
		}
	}

	fmt.Fprintln(app.Err, "aes: sudo needs your password once for the commands above.")
	if err := pkg.ValidateSudo(ctx); err != nil {
		pkg.MarkPrivilegeUnavailable("sudo authentication failed")
		pr.Warn("sudo authentication failed; privileged steps will be reported for a human to run and will not prompt again")
		return false
	}
	return true
}

// printPrivilegeBatch shows every privileged command before any of
// them runs (I14). It goes to stderr like the rest of the run's
// narration, so --json keeps stdout a single document.
func printPrivilegeBatch(app *App, commands []string) {
	fmt.Fprintln(app.Err, "\naes: this run needs elevated privileges for the following commands:")
	for i, c := range commands {
		fmt.Fprintf(app.Err, "  %d. %s\n", i+1, c)
	}
	fmt.Fprintln(app.Err)
}

// preVerify verifies every action's tool before anything installs, so
// the privilege batch is computed from reality rather than from state,
// and the install loop reuses the same results instead of probing
// twice. Probes run in a small pool: they are read-only, and sixty
// sequential version probes are the slowest part of a re-run.
func preVerify(ctx context.Context, app *App, rc *runContext, actions []resolver.Action) map[string]verifier.Result {
	results := make(map[string]verifier.Result, len(actions))
	type job struct {
		name string
		res  verifier.Result
	}
	jobs := make(chan string)
	out := make(chan job)
	workers := 8
	if len(actions) < workers {
		workers = len(actions)
	}
	if workers == 0 {
		return results
	}
	for i := 0; i < workers; i++ {
		go func() {
			for name := range jobs {
				tool, ok := rc.Catalog.ByName(name)
				if !ok {
					out <- job{name, verifier.Result{Status: verifier.StatusMissing}}
					continue
				}
				out <- job{name, verifier.VerifyIn(rc.target(), tool)}
			}
		}()
	}
	go func() {
		for _, a := range actions {
			jobs <- a.Tool
		}
		close(jobs)
	}()
	for range actions {
		j := <-out
		results[j.name] = j.res
	}
	return results
}

// acquireSetupLock takes the per-AES_HOME setup lock, waiting briefly
// for a concurrent run to finish. Two setups mutating one environment
// interleave state writes and installer runs in ways neither can see;
// the second one waits, then either proceeds on the first one's
// results or reports that the lock never freed.
func acquireSetupLock(home string) (func(), error) {
	return lockSetup(home)
}
