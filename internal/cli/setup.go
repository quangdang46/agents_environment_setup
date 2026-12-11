package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/quangdang46/agents_environment_setup/internal/envgen"
	"github.com/quangdang46/agents_environment_setup/internal/exec"
	"github.com/quangdang46/agents_environment_setup/internal/installer"
	"github.com/quangdang46/agents_environment_setup/internal/manifest"
	"github.com/quangdang46/agents_environment_setup/internal/progress"
	"github.com/quangdang46/agents_environment_setup/internal/resolver"
	"github.com/quangdang46/agents_environment_setup/internal/state"
	"github.com/quangdang46/agents_environment_setup/internal/verifier"
)

// toolOutcome is what happened to one tool during setup.
type toolOutcome string

const (
	outcomePresent   toolOutcome = "present" // already verified before install
	outcomeInstalled toolOutcome = "installed"
	outcomeSkipped   toolOutcome = "skipped" // not supported on this host
	outcomeFailed    toolOutcome = "failed"
	outcomeDryRun    toolOutcome = "dry-run"
	// outcomeSkippedBlocked is a tool that did not run because a tool it
	// depends on failed. It is not a failure of this tool — running it
	// would have produced a second, misleading failure on top of the
	// real one — but the run is still incomplete, and the resume
	// command names it.
	outcomeSkippedBlocked toolOutcome = "skipped-blocked"
)

// toolResult records one tool's journey through the pipeline.
type toolResult struct {
	Name   string      `json:"name"`
	Status toolOutcome `json:"status"`
	Error  string      `json:"error,omitempty"`
	// NeedsPrivilege marks a tool blocked on a manual privileged step, which
	// is what turns a run's exit code into 5.
	NeedsPrivilege bool `json:"needs_privilege,omitempty"`
	// Command is the exact command a human should run, when one is known.
	Command string `json:"command,omitempty"`
	Version string `json:"version,omitempty"`
	// Strategy is the install strategy that produced this result. It feeds
	// the failure buckets and the dry-run plan, never the resolver.
	Strategy string `json:"strategy,omitempty"`
	// DurationMs is how long setupOne spent on this tool, in milliseconds.
	// It exists so a slow run can say which tools dominate it
	// rather than guessing.
	DurationMs int64 `json:"duration_ms,omitempty"`
	// Warnings are things that went wrong without making the tool's outcome
	// wrong: a backup that could not be taken, a restore that could not
	// complete. They are reported rather than swallowed because each one is
	// the reason a future failure will have nothing to roll back to — silent
	// here means discovered during an outage.
	Warning []string `json:"warnings,omitempty"`
	// Drifted marks a failure caused by drift (state records the tool,
	// the binary is gone). It never serializes; it exists so the resume
	// command can carry --force, without which following the command
	// reproduces the same failure forever.
	Drifted bool `json:"-"`
	// ProbeBroken marks a failure whose version probe ran cleanly
	// and printed no version: the probe or the manifest is wrong,
	// and reinstalling produces the same binary answering the same
	// probe the same way. It never serializes; it exists so the
	// deferred pass cannot retry it into a loop.
	ProbeBroken bool `json:"-"`
	// ProbeFailed marks a failure whose post-install version probe
	// ran and exited non-zero: the installed binary is broken, and
	// reinstalling the same bytes produces the same verdict. It
	// never serializes; it exists so the deferred pass decides
	// from the failure's shape rather than from its error text,
	// whose embedded paths carry digits ("429", "503") that the
	// transient needles read as HTTP statuses.
	ProbeFailed bool `json:"-"`
}

// smokeCheck records one tool's post-install line. It is confirmation, not a
// verdict: install already decided the tool's status, and a smoke line that
// disagrees is at most a warning.
type smokeCheck struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

// summaryOutput is what `aes setup` prints. It is the last thing a user
// reads, so it states plainly what happened and never implies more than did.
type summaryOutput struct {
	DryRun    bool         `json:"dry_run,omitempty"`
	Results   []toolResult `json:"results"`
	Installed int          `json:"installed"`
	Present   int          `json:"present"`
	Skipped   int          `json:"skipped"`
	Failed    int          `json:"failed"`
	// EnvPath is where env.sh landed, or "" when none was written.
	EnvPath string `json:"env_path,omitempty"`
	// NeedsPrivilege is true when a manual privileged step is outstanding.
	NeedsPrivilege bool `json:"needs_privilege,omitempty"`
	// ResumeCommand is the exact command that reinstalls only what failed,
	// derived from the failure set. Present only when something failed.
	ResumeCommand string `json:"resume_command,omitempty"`
	// Smoke holds the post-install pass, one line per tool.
	Smoke []smokeCheck `json:"smoke,omitempty"`
	// LogPath is where the run log landed, or "" when none was written
	// (dry-run never writes one).
	LogPath string `json:"log_path,omitempty"`
	// CatalogSource names the catalog this run resolved against —
	// "remote@<tag>", "embedded@<version>", etc. A run against a fetched
	// catalog is a different promise than one against the compiled-in
	// copy, and the report says which.
	CatalogSource string `json:"catalog_source,omitempty"`
	// CatalogNote explains a catalog fallback, when one happened: the
	// run installed from a substituted catalog, and the summary says
	// so in machine-readable form as well as on stderr.
	CatalogNote string `json:"catalog_note,omitempty"`
	// ElapsedMs is the run's wall time in milliseconds.
	ElapsedMs int64 `json:"elapsed_ms,omitempty"`
	// PrivilegedCommands is every privileged command the run needed,
	// in execution order, printed before any of them ran.
	PrivilegedCommands []string `json:"privileged_commands,omitempty"`
	// SudoNoCache reports that sudo accepted the password but does not
	// cache credentials (timestamp_timeout=0), so privileged commands
	// may have asked again during the run. The machine's policy, named
	// rather than left for the user to infer from repeated prompts.
	SudoNoCache bool `json:"sudo_no_cache,omitempty"`
	// EnvLinked reports whether the shell rc now sources env.sh.
	EnvLinked bool `json:"env_linked,omitempty"`
	// ShellRC is the interactive rc file that was linked, when one was.
	ShellRC string `json:"shell_rc,omitempty"`
	// LoginShellRC is the login startup file that was linked (.profile,
	// .bash_profile or .zprofile) — the file a login shell actually
	// reads, which is not the interactive rc.
	LoginShellRC string `json:"login_shell_rc,omitempty"`
	// FreshShellOK reports the fresh-login-shell smoke: a new login
	// shell, started with an empty environment, finds aes on PATH.
	FreshShellOK bool `json:"fresh_shell_ok,omitempty"`
	// EnvError records an env.sh or shell-link failure. Either one
	// makes the run not-OK: tools installed into a shell that cannot
	// find them are not a finished setup, whatever the installs did.
	EnvError string `json:"env_error,omitempty"`
	// StateError records a failure to write the state file (a full
	// disk, an IO error). The run stops installing when it happens —
	// progress that cannot be recorded is progress the next run
	// cannot resume from — but it still summarises, still writes
	// the environment best-effort, and still emits its one JSON
	// document. Returning the raw error instead exited 1 with no
	// summary at all (R4), which is the one outcome a --json caller
	// cannot act on.
	StateError string `json:"state_error,omitempty"`
	// Interrupted reports that a signal stopped the run. State holds
	// everything verified before the signal; the resume command
	// finishes the rest.
	Interrupted bool          `json:"interrupted,omitempty"`
	OK          bool          `json:"ok"`
	Error       *errorPayload `json:"error,omitempty"`
}

// setupError carries the exit code a finished run should return.
//
// setup continues past a failed tool by design, so the failure cannot be
// returned as an ordinary error at the point it happens — it is accumulated
// and turned into an exit code at the end.
type setupError struct{ code int }

func (e *setupError) Error() string {
	switch e.code {
	case ExitVerifyFailed:
		return "one or more tools did not verify; run 'aes doctor' for detail"
	case ExitNeedsPrivilege:
		return "a privileged step must be run by hand; see the commands above"
	case ExitInterrupted, ExitTerminated:
		return "setup was interrupted; state holds everything verified so far — run the resume command to finish"
	default:
		return "setup did not complete"
	}
}

func (e *setupError) ExitCode() int { return e.code }

// runSetup is the North Star: one command from nothing to a complete,
// verified environment, exiting 0 only when that is actually true.
//
// The order below is the contract, not an implementation detail. In
// particular, state is written only for tools that passed a post-install
// verification, and the pre-install verification is what makes a re-run
// resume rather than restart.
func runSetup(ctx context.Context, app *App, f *Flags, extra any, args []string) error {
	// Positional arguments name tools, exactly as --only does:
	// `aes setup jq` is the spelling a user reaches for first, and a
	// setup that silently ignored it installed the whole default set
	// instead — the worst possible reading of a narrow request. A name
	// that is also excluded is a contradiction the resolver reports as
	// a usage error.
	if len(args) > 0 {
		only := make([]string, 0, len(f.Only)+len(args))
		only = append(only, f.Only...)
		only = append(only, args...)
		f.Only = only
	}

	// One setup at a time per AES_HOME. The lock is held for the whole
	// run; a dry run changes nothing and takes none.
	if !f.DryRun {
		release, err := acquireSetupLock(app.Home)
		if err != nil {
			return err
		}
		defer release()
	}

	rc, err := app.resolve(f)
	if err != nil {
		// A catalog or manifest failure aborts immediately: nothing can
		// proceed, and a partial run would install an arbitrary subset.
		return err
	}
	actions, err := rc.actions()
	if err != nil {
		return err
	}

	// Every directory this run may install into goes on PATH, not only
	// $AES_HOME/bin.
	//
	// $AES_HOME/bin is where the github-release strategy puts binaries, and
	// prepending it is what made a release tool's install visible to the
	// verifier in the same run. The other strategies write somewhere else —
	// `go install` writes $GOBIN or $GOPATH/bin, cargo writes
	// ~/.cargo/bin, uv and npm have their own — and none of those is on
	// PATH until the user sources env.sh.
	//
	// Measured 2026-10-22 on srps, whose darwin target is `go install`: the
	// install succeeded and the binary landed in $HOME/go/bin/sysmoni, and
	// the run then reported "installed but verification says missing"
	// because the verifier's LookPath could not see that directory. On a
	// developer's machine the bug is invisible — ~/go/bin is already on
	// their PATH — and it appears exactly where HOME is not the developer's:
	// a sandbox, a CI runner, or anyone who points HOME elsewhere.
	//
	// The directories are asked of the registry rather than derived here
	// again. Two computations of the same fact is the shape this project has
	// paid for four times; envgen asks the same registry the same question
	// when it writes env.sh, so the two cannot disagree about where a
	// strategy puts its binaries.
	//
	// Scoped to setup, and deliberately not applied to every command: env.sh
	// is the mechanism by which aes puts these directories on PATH, and
	// silently amending the user's PATH from a program whose whole job is
	// modifying a machine would be the wrong kind of helpful. This is narrower
	// — the run knows where it just put things, so it looks there.
	//
	// The sweep is not one-shot. A strategy's destination can be
	// unresolvable at the start of the run and resolvable an hour
	// later: on a machine with no npm yet, `npm prefix -g` has no
	// answer until the node tool installs mid-run, and a PATH built
	// only from the first sweep then cannot see the npm bin
	// directory the npm tools install into — their post-install
	// verifies report missing on a custom npm prefix (M8). So the
	// run re-asks after every install (refreshPaths) and adds any
	// directory that has since appeared.
	run := &setupRun{app: app, rc: rc, f: f, pathDirs: map[string]bool{}}
	for _, a := range actions {
		seen := false
		for _, s := range run.strategies {
			if s == a.Strategy {
				seen = true
				break
			}
		}
		if !seen {
			run.strategies = append(run.strategies, a.Strategy)
		}
	}
	run.refreshPaths(ctx)
	defer run.restorePaths()

	// A selection that resolves to nothing is a failure, not a quiet success.
	//
	// It is deliberately NOT a usage error. `aes setup --only git` on a machine
	// where git is proven only on linux/arm64 is a well-formed command naming a
	// real tool; exit 2 is documented as "invalid usage / bad flags" and an
	// agent acting on that code rewrites the invocation, which cannot help,
	// because the invocation was never wrong. The spec's exit table has no code
	// for "you asked for something this machine has not verified", and 1 is
	// the honest one: the run could not proceed.
	//
	// The message names what was asked for and what this host is, because the
	// resolver comment claims "doctor can say why the tool is absent" — which
	// leaves a user with a refusal and no explanation until they go looking.
	if len(actions) == 0 {
		return fmt.Errorf("nothing to install: %s",
			explainEmptySelection(f, rc))
	}

	// state is a cache, opened once. A corrupt file is an error here and
	// aborts the run — treating corruption as "nothing installed" is what
	// causes a reinstall storm.
	store, err := openState(app)
	if err != nil {
		return err
	}

	// The run log is observability, never state: it is opened after the
	// state so a corrupt state aborts before anything is created, and it is
	// never read back. A dry run creates no log at all.
	var logPath string
	restoreErr, restoreErrOK := openRunLog(app, f, &logPath)
	if restoreErrOK {
		defer restoreErr()
	}

	pr := progress.New(app.Err, progress.Options{Verbose: f.Verbose, TTY: app.tty(), Quiet: f.Quiet})
	setInstallerVerbosity(app, rc, actions, f, pr)

	pr.Section("aes setup %s — %d tools", Version, len(actions))
	if logPath != "" {
		pr.Info("→ logging to %s", logPath)
	}

	// Pre-verify everything once. The results decide the privilege
	// batch (a tool that already verifies needs no sudo) and are
	// reused by the install loop, so no tool is probed twice.
	run.store = store
	run.pr = pr
	run.pre = preVerify(ctx, app, rc, actions)

	// The privilege batch: every privileged command of the run,
	// computed before any install, printed as one list, authorized
	// once. A re-run with nothing to install computes an empty batch
	// and asks for nothing.
	batch, batchErrs := buildPrivilegeBatch(ctx, app, rc, store, actions, run.pre, f)
	run.batchErr = batchErrs
	// A staging failure that survived the batch's retry is named
	// now, before the batch is printed and sudo is asked: the
	// privileged plan excludes these tools, they will fail with
	// the staging error, and the user should learn that from one
	// clear line rather than from a plan that quietly omits work
	// (retest observation under #65).
	if len(batchErrs) > 0 {
		names := make([]string, 0, len(batchErrs))
		for name := range batchErrs {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			pr.Warn("could not prepare %s (%v); the privileged plan excludes it and it will fail — fix the cause and re-run", name, batchErrs[name])
		}
	}

	if f.DryRun {
		printDryRunPlan(app, actions, rc, f.JSON || f.JSONFile != "")
		if batch != nil && len(batch.commands) > 0 {
			out := app.Out
			if f.JSON {
				out = app.Err
			}
			fmt.Fprintln(out, "\nprivileged commands this run would execute:")
			for i, c := range batch.commands {
				fmt.Fprintf(out, "  %d. %s\n", i+1, c)
			}
		}
	} else {
		stopKeepalive := authorizeBatch(ctx, app, f, batch, pr)
		defer stopKeepalive()
	}
	pr.Section("Installing %d tools", len(actions))

	runStart := time.Now()
	results := make([]toolResult, 0, len(actions))
	interrupted := false
	for i, a := range actions {
		if ctx.Err() != nil {
			interrupted = true
			break
		}
		pr.Step(i+1, len(actions), "Installing %s", a.Tool)
		if dep, message := blockedDependencyDetail(rc, a.Tool, results); dep != "" {
			res := toolResult{
				Name:   a.Tool,
				Status: outcomeSkippedBlocked,
				Error:  message,
			}
			reportToolOutcome(pr, res)
			results = append(results, res)
			continue
		}
		// The spinner announces work that is actually about to start. It is
		// raised by onInstallStart from inside setupOneInner, immediately
		// before the installer runs, so a tool that is already present —
		// which is most of a re-run — never gets told it is being
		// installed.
		res := setupOneTimed(ctx, run, a)
		results = append(results, res)
		if res.Status == outcomeInstalled {
			// The install may have made a strategy's destination
			// resolvable for the first time (node brings npm's
			// prefix with it). Re-ask before the next tool's
			// verify goes looking there.
			run.refreshPaths(ctx)
		}
		if err := run.saveProgress(res); err != nil {
			// The state file could not be written — a full disk or
			// another IO failure. Installing further tools would
			// produce progress the next run cannot resume from, so
			// the install loop stops here, as it does on a signal.
			// Unlike a signal this is not an interruption: the run
			// still summarises, still writes the environment
			// best-effort, and reports the failure in the summary
			// (state_error, exit 6) instead of returning the raw
			// error, which exited 1 with no JSON document at all.
			pr.Warn("stopping: %v", err)
			break
		}
	}

	// Deferred pass: failures that look transient (a lock held by
	// another process, a network hiccup) get one more attempt now
	// that the rest of the run has had time to change the conditions,
	// and tools blocked by a dependency that has since succeeded run
	// for the first time. Everything else keeps its first verdict:
	// retrying a deterministic failure only reprints it. A state
	// write failure skips the pass for the same reason it stopped
	// the loop: its results could not be recorded either.
	if !interrupted && !f.DryRun && run.stateErr == "" {
		results = run.deferredPass(ctx, actions, results)
		if ctx.Err() != nil {
			interrupted = true
		}
	}

	sum := summarise(results)
	sum.StateError = run.stateErr
	sum.DryRun = f.DryRun
	sum.CatalogSource = rc.CatalogSource
	sum.CatalogNote = rc.CatalogNote
	sum.ElapsedMs = time.Since(runStart).Milliseconds()
	sum.LogPath = logPath
	sum.Interrupted = interrupted
	if batch != nil {
		sum.PrivilegedCommands = batch.commands
		sum.SudoNoCache = batch.noCredentialCache
	}

	// The smoke pass re-verifies every installed-or-present tool and prints
	// one styled line each. It is confirmation, never a second verdict: a
	// failure here cannot change a status the install already decided, and
	// is at most a warning (doctor will surface it as drift next run).
	if !f.DryRun && !f.NoSmokeTest && !interrupted && sum.StateError == "" {
		pr.Section("Smoke test")
		sum.Smoke = runSmoke(ctx, app, rc, pr, results)
	}

	// The resume command is derived here, once, and consumed by both the
	// JSON envelope and the human report — a value computed in two places
	// will eventually disagree with itself. It names every tool the run
	// did not finish: failed, blocked, and — after an interrupt — the
	// ones never reached.
	resumeNames := unfinishedToolNames(actions, results)
	if len(resumeNames) > 0 {
		sum.ResumeCommand = buildResumeCmd(f, resumeNames, sum.NeedsPrivilege, anyDrifted(results))
	}

	// Persist the cache. Progress was already saved after each verified
	// tool; this final save covers entries recorded without an install
	// (present tools) and is a no-op when nothing changed. A failure
	// here is reported in the summary, not returned raw: the summary
	// is the one document a --json caller is waiting for, and a full
	// disk is exactly when it matters most.
	if !f.DryRun {
		if _, err := store.SaveIfChanged(); err != nil {
			msg := fmt.Sprintf("aes: could not write state: %v", err)
			if sum.StateError == "" {
				sum.StateError = msg
			}
			fmt.Fprintln(app.Err, msg)
		}
	}

	// 8: generate the environment. A failure here is a failed run, not
	// a warning: the tools may be installed, but a shell that cannot
	// find them is not a finished setup, and exit 0 would claim it is.
	if !f.DryRun {
		envPath, envErr := writeEnv(app, rc, results)
		if envErr != nil {
			sum.EnvError = fmt.Sprintf("could not write the environment file: %v", envErr)
			fmt.Fprintf(app.Err, "aes: %s\n", sum.EnvError)
		} else {
			sum.EnvPath = envPath
		}
	}

	// 9: link the shell rc, so a new shell gets PATH and shortcuts with no
	// further step.
	//
	// This changes the spec's invariant 5 ("no shell modification by
	// default") — deliberately, and on the user's explicit instruction, not
	// quietly. The old opt-in shape meant `aes setup` ended one command
	// short of a working environment, and every extra manual step is a place
	// a beginner fails. The link is guarded and backed up: it sources
	// generated files, never inlines content into the rc, and a second run
	// is a no-op.
	//
	// An unsupported shell is the one link failure that stays a
	// warning: aes refuses to guess an rc file, the environment file
	// exists, and the user can source it by hand — the summary says
	// exactly that. Every other link failure means the new shell will
	// not find the tools, which is a failed setup.
	if !f.DryRun && sum.EnvPath != "" {
		linked, linkErr := linkShellRC(app, sum.EnvPath)
		switch {
		case errors.Is(linkErr, ErrUnsupportedShell):
			fmt.Fprintf(app.Err, "aes: warning: could not link the shell rc: %v\n     Source %s from your shell's startup file to use the installed tools.\n", linkErr, sum.EnvPath)
		case linkErr != nil:
			sum.EnvError = fmt.Sprintf("could not link the shell rc: %v", linkErr)
			fmt.Fprintf(app.Err, "aes: %s\n", sum.EnvError)
		default:
			sum.EnvLinked = true
			if len(linked) > 0 {
				sum.ShellRC = linked[0]
			}
			if len(linked) > 1 {
				sum.LoginShellRC = linked[1]
			}
		}
	}

	// Fresh-shell smoke: prove the environment a NEW login shell gets
	// actually works, by starting one with an empty environment and
	// asking it to find aes. The in-process smoke above cannot see
	// this class of failure — it runs with the PATH setup already
	// arranged — and a login shell that cannot find the tools is the
	// difference between "installed" and "usable". A failure here is
	// a failed setup (exit 6): the one command promised a working
	// environment, not a directory of binaries.
	if !f.DryRun && sum.EnvLinked {
		ok, detail := freshShellSmoke(ctx, app)
		sum.FreshShellOK = ok
		if !ok {
			sum.EnvError = "fresh login shell check failed: " + detail
			fmt.Fprintf(app.Err, "aes: %s\n", sum.EnvError)
		}
	}

	sum.OK = sum.Failed == 0 && !sum.NeedsPrivilege && sum.EnvError == "" && sum.StateError == "" && !interrupted &&
		len(resumeNames) == 0
	code := ExitOK
	switch {
	case interrupted:
		code = app.interruptExitCode()
	case sum.StateError != "":
		// A state write failure outranks a privilege step: running
		// the printed sudo command cannot fix a disk that will not
		// take the state file, and exit 5 would send the user to
		// do exactly that.
		code = ExitVerifyFailed
	case sum.NeedsPrivilege:
		code = ExitNeedsPrivilege
	case !sum.OK:
		code = ExitVerifyFailed
	}
	if !sum.OK {
		sum.Error = newErrorPayload((&setupError{code: code}).Error(), code)
	}
	if f.JSONFile != "" {
		if err := writeJSONFile(f.JSONFile, sum); err != nil {
			// The envelope could not be written (the same full
			// disk, one step later). The human summary goes to
			// stderr so the run still reports what it did, and
			// the exit code is 6 rather than the raw error's 1.
			fmt.Fprintf(app.Err, "aes: could not write the JSON summary file: %v\n", err)
			printSummaryTo(app.Err, sum)
			return &setupError{code: ExitVerifyFailed}
		}
		printSummary(app, sum)
	} else if f.JSON {
		if err := writeJSON(app.Out, sum); err != nil {
			// stdout would not take the document. stderr gets the
			// human summary instead, so the run's outcome is still
			// stated somewhere a reader can find it.
			fmt.Fprintf(app.Err, "aes: could not write the JSON summary: %v\n", err)
			printSummaryTo(app.Err, sum)
			return &setupError{code: ExitVerifyFailed}
		}
	} else {
		printSummary(app, sum)
	}

	if !sum.OK {
		return &setupError{code: code}
	}
	return nil
}

// setupRun carries one setup invocation's shared state through the
// per-tool pipeline: the pre-verified results the batch was computed
// from, and the per-tool batch errors (an apt source that could not
// be prepared) that surface when the tool's turn comes.
type setupRun struct {
	app      *App
	rc       *runContext
	store    *state.Store
	f        *Flags
	pr       *progress.Printer
	pre      map[string]verifier.Result
	batchErr map[string]error
	// stateErr is the first state write failure of the run, in the
	// form the summary reports it. The first one is kept: later
	// failures are the same disk saying the same thing.
	stateErr string
	// strategies is every install strategy this run uses, in first
	// -seen order: the set refreshPaths re-asks for destinations.
	strategies []string
	// pathDirs records the directories already put on PATH, so a
	// refresh adds only what is new; pathRestores undoes them, in
	// reverse, when the run ends.
	pathDirs     map[string]bool
	pathRestores []func()
}

// refreshPaths re-asks the registry where this run's strategies
// install and puts any newly resolvable directory on PATH. It runs
// once before the install loop and again after every install: a
// destination that did not exist at the start (npm's prefix before
// node is installed) exists by the time the tools that need it run.
func (r *setupRun) refreshPaths(ctx context.Context) {
	for _, dir := range destinationDirs(ctx, r.app, r.strategies) {
		if dir == "" || r.pathDirs[dir] {
			continue
		}
		r.pathDirs[dir] = true
		r.pathRestores = append(r.pathRestores, withBinOnPath(dir))
	}
}

// restorePaths undoes refreshPaths' PATH changes, newest first.
func (r *setupRun) restorePaths() {
	for i := len(r.pathRestores) - 1; i >= 0; i-- {
		r.pathRestores[i]()
	}
}

// saveProgress persists state after a tool verified, so an interrupted
// run keeps the progress it already proved. Only installed/present
// results changed the store; everything else writes nothing.
func (r *setupRun) saveProgress(res toolResult) error {
	if r.f.DryRun {
		return nil
	}
	if res.Status != outcomeInstalled && res.Status != outcomePresent {
		return nil
	}
	if _, err := r.store.SaveIfChanged(); err != nil {
		werr := fmt.Errorf("aes: could not write state: %w", err)
		if r.stateErr == "" {
			r.stateErr = werr.Error()
		}
		return werr
	}
	return nil
}

// blockedDependency returns the first dependency of tool that failed
// (or was itself blocked) in results so far, or "".
func blockedDependency(rc *runContext, tool string, results []toolResult) string {
	dep, _ := blockedDependencyDetail(rc, tool, results)
	return dep
}

// blockedDependencyDetail is blockedDependency plus the sentence the
// summary shows for the blocked tool. Naming only the dependency was
// the R8 defect: six npm tools each reported a dependency problem
// while the one fact a reader needed — why npm itself failed — sat
// in a different row of the same table. The message therefore
// carries the root failure's first line, traced through any
// dependency that was itself blocked, so the cause is stated once,
// where it happened, and repeated where it lands.
func blockedDependencyDetail(rc *runContext, tool string, results []toolResult) (string, string) {
	t, ok := rc.Catalog.ByName(tool)
	if !ok {
		return "", ""
	}
	byName := make(map[string]toolResult, len(results))
	for _, r := range results {
		byName[r.Name] = r
	}
	for _, dep := range t.Dependencies {
		res, seen := byName[dep]
		if !seen || (res.Status != outcomeFailed && res.Status != outcomeSkippedBlocked) {
			continue
		}
		rootName, reason := rootFailure(rc, dep, byName, map[string]bool{})
		if rootName == dep {
			return dep, fmt.Sprintf("not run: %s, which it depends on, failed: %s", dep, reason)
		}
		return dep, fmt.Sprintf("not run: %s, which it depends on, was blocked because %s failed: %s", dep, rootName, reason)
	}
	return "", ""
}

// rootFailure traces a failed-or-blocked tool back to the tool that
// actually failed and returns its name with a one-line reason. A
// blocked tool's own error already repeats the root cause, but
// tracing the graph keeps the reason the original failure's words
// rather than a copy of a copy, and it stays correct if the blocked
// message's wording changes.
func rootFailure(rc *runContext, name string, byName map[string]toolResult, visited map[string]bool) (string, string) {
	res, ok := byName[name]
	if !ok || visited[name] {
		return name, "failed"
	}
	visited[name] = true
	if res.Status == outcomeFailed {
		return name, failureReason(res)
	}
	if t, ok := rc.Catalog.ByName(name); ok {
		for _, dep := range t.Dependencies {
			depRes, seen := byName[dep]
			if seen && (depRes.Status == outcomeFailed || depRes.Status == outcomeSkippedBlocked) {
				return rootFailure(rc, dep, byName, visited)
			}
		}
	}
	// Blocked, but no failed dependency is on record (the dependency
	// list changed under the run): the tool's own message is the
	// best evidence left.
	return name, failureReason(res)
}

// failureReason is the first line of a failure's error, shortened to
// the length a summary row can carry. A failure with no recorded
// error still owes the reader a reason-shaped sentence.
func failureReason(res toolResult) string {
	if reason := firstLine(res.Error); reason != "" {
		return reason
	}
	if res.NeedsPrivilege {
		return "needs a privileged step"
	}
	return "failed without a recorded reason"
}

// deferredPass retries transient failures once and runs tools whose
// blocking dependency has since succeeded. It walks in action order
// and replaces results in place.
func (r *setupRun) deferredPass(ctx context.Context, actions []resolver.Action, results []toolResult) []toolResult {
	byName := map[string]int{}
	for i, res := range results {
		byName[res.Name] = i
	}
	for _, a := range actions {
		if ctx.Err() != nil {
			break
		}
		i, ok := byName[a.Tool]
		if !ok {
			continue
		}
		res := results[i]
		retry := false
		switch res.Status {
		case outcomeFailed:
			// A probe that ran and exited non-zero is a verdict
			// about the binary, not a hiccup: the same install
			// answers it the same way, so the text needles below
			// never get to call it transient. They match against
			// error text that embeds absolute paths, where a temp
			// directory's digits read as an HTTP 429.
			retry = !res.NeedsPrivilege && !res.Drifted && !res.ProbeBroken && !res.ProbeFailed &&
				(installer.IsTransient(errors.New(res.Error)) || isNetworkError(res.Error))
		case outcomeSkippedBlocked:
			retry = blockedDependency(r.rc, a.Tool, results) == ""
		}
		if !retry {
			continue
		}
		r.pr.Info("retrying %s", a.Tool)
		// A retry re-verifies from scratch: the pre-run snapshot is
		// exactly what the first attempt may have changed.
		delete(r.pre, a.Tool)
		results[i] = setupOneTimed(ctx, r, a)
		if results[i].Status == outcomeInstalled {
			r.refreshPaths(ctx)
		}
		if err := r.saveProgress(results[i]); err != nil {
			// The retry verified but its progress cannot be
			// recorded; further retries would meet the same
			// disk. The failure is in r.stateErr for the summary.
			break
		}
	}
	return results
}

// unfinishedToolNames lists every tool the run did not finish: failed,
// blocked, or never reached. The resume command is built from it.
func unfinishedToolNames(actions []resolver.Action, results []toolResult) []string {
	done := map[string]bool{}
	var out []string
	for _, r := range results {
		done[r.Name] = true
		if r.Status == outcomeFailed || r.Status == outcomeSkippedBlocked {
			out = append(out, r.Name)
		}
	}
	for _, a := range actions {
		if !done[a.Tool] {
			out = append(out, a.Tool)
		}
	}
	return out
}

// anyDrifted reports whether any failure was caused by drift, which is
// what puts --force on the resume command.
func anyDrifted(results []toolResult) bool {
	for _, r := range results {
		if r.Drifted {
			return true
		}
	}
	return false
}

// explainEmptySelection says WHY a selection resolved to nothing, in terms the
// user can act on.
//
// The previous message was "the resolved selection named no tools on this
// platform" — which names neither the tools nor the platform and offers no
// remedy, so a user who typed `aes setup --only git` and got a refusal had to
// go and run `aes doctor` to find out why. The commonest cause is a tool
// proven on another platform, and that case has a remedy worth naming.
func explainEmptySelection(f *Flags, rc *runContext) string {
	here := rc.Host.Key() + "/" + rc.Host.Arch

	if len(f.Only) == 0 {
		return "the default selection resolved to no tools on this platform " +
			"(" + here + "). `aes list` shows which tools this host can install; " +
			"pass --only to choose explicitly."
	}

	// Name the tools that were dropped for being unproven HERE, which is the
	// case where --allow-unproven is the answer. Anything else (no install
	// target for this OS, say) is named as the general case rather than
	// guessing which it was.
	var unprovenHere, other []string
	for _, name := range f.Only {
		tool, ok := rc.Catalog.ByName(name)
		switch {
		case !ok:
			other = append(other, name)
		case tool.Tested && !rc.Host.ProvenOn(tool):
			unprovenHere = append(unprovenHere, name)
		default:
			other = append(other, name)
		}
	}

	parts := []string{"no tool in this selection can be installed on " + here}
	if len(unprovenHere) > 0 {
		parts = append(parts, "proven only on "+
			strings.Join(provenElsewhere(rc, unprovenHere), ", ")+
			", not on this host: "+strings.Join(unprovenHere, ", ")+
			" — re-run with --allow-unproven to install them anyway")
	}
	if len(other) > 0 {
		parts = append(parts, "not installable here: "+strings.Join(other, ", "))
	}
	return strings.Join(parts, "; ")
}

// provenElsewhere is the set of platforms the named tools WERE proven on,
// which is the thing the user has to weigh against --allow-unproven.
func provenElsewhere(rc *runContext, names []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, name := range names {
		tool, ok := rc.Catalog.ByName(name)
		if !ok {
			continue
		}
		for _, where := range tool.TestedOn {
			if !seen[where] {
				seen[where] = true
				out = append(out, where)
			}
		}
	}
	sort.Strings(out)
	return out
}

// setupOneTimed wraps setupOneInner with wall-clock timing and progress
// reporting. The body keeps its return sites untouched: timing and
// presentation are the wrapper's job, threaded at the boundary rather than
// through every exit. The line a user sees is derived from the outcome, so a
// new outcome tomorrow gets some line rather than silence.
func setupOneTimed(ctx context.Context, run *setupRun, a resolver.Action) toolResult {
	start := time.Now()
	res := setupOneInner(ctx, run, a, func() {
		run.pr.Spin("installing %s", a.Tool)
	})
	res.DurationMs = time.Since(start).Milliseconds()
	reportToolOutcome(run.pr, res)
	return res
}

// reportToolOutcome prints the one line a tool's outcome deserves. The
// detail stays in the summary: this line answers "what happened", the table
// answers "why".
func reportToolOutcome(pr *progress.Printer, res toolResult) {
	elapsed := formatDuration(time.Duration(res.DurationMs) * time.Millisecond)
	switch res.Status {
	case outcomePresent:
		pr.Success("%s already present (%s)", res.Name, displayVersion(res.Version))
	case outcomeInstalled:
		pr.Success("%s installed (%s, %s)", res.Name, displayVersion(res.Version), elapsed)
	case outcomeSkipped:
		pr.Success("%s skipped (not supported here)", res.Name)
	case outcomeSkippedBlocked:
		pr.Warn("%s skipped: %s", res.Name, firstLine(res.Error))
	case outcomeDryRun:
		// The dry-run plan already named this tool; the loop stays silent so
		// the preview is the thing a reader remembers.
	case outcomeFailed:
		if res.NeedsPrivilege {
			pr.Fail("%s failed: needs a privileged step", res.Name)
		} else if res.Error != "" {
			pr.Fail("%s failed: %s", res.Name, firstLine(res.Error))
		} else {
			pr.Fail("%s failed", res.Name)
		}
	}
	for _, w := range res.Warning {
		pr.Warn("%s: %s", res.Name, w)
	}
}

// formatDuration renders a duration the way a human reads a run: seconds
// with one decimal below a minute, minutes above.
func formatDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	m := int(d.Minutes())
	s := int(d.Seconds()) % 60
	return fmt.Sprintf("%dm%ds", m, s)
}

// displayVersion guards against an empty version reading as "(..)".
func displayVersion(v string) string {
	if v == "" {
		return "unknown version"
	}
	return "v" + strings.TrimPrefix(v, "v")
}

// firstLine keeps a failure line to its first sentence: the full error is in
// the summary table, where wrapping is expected.
func firstLine(s string) string {
	if i := strings.Index(s, "\n"); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimSpace(s)
	if len(s) > 120 {
		s = s[:117] + "..."
	}
	return s
}

// setupOneInner runs the install half of the pipeline for a single action
// and returns its outcome. It never aborts the run: containment is the point.
func setupOneInner(ctx context.Context, run *setupRun, a resolver.Action, onStart func()) toolResult {
	app, rc, store, f := run.app, run.rc, run.store, run.f
	res := toolResult{Name: a.Tool}

	// An action whose tool does not apply to this host is skipped, which is
	// normal rather than an error (I12). The resolver already filters these,
	// so reaching here means a manifest changed under us.
	tool, ok := rc.Catalog.ByName(a.Tool)
	if !ok {
		res.Status, res.Error = outcomeFailed, "tool is not in the catalog"
		return res
	}
	target, supported := rc.Host.Target(tool)
	if !supported {
		res.Status = outcomeSkipped
		return res
	}
	// The strategy is recorded for the failure buckets and the dry-run plan.
	// It is reporting, read from the same Target the installer receives, and
	// never branches on a tool name.
	res.Strategy = target.Strategy

	// 4: verify the CURRENT state, before installing anything. This is what
	// makes a re-run resume: a tool that already verifies is not an install
	// candidate, so a run that died at tool 27 does not redo 1-26.
	//
	// The decision is made from verify, never from state.json. State is a
	// cache and can disagree with reality in either direction.
	current, preSeen := run.pre[a.Tool]
	if !preSeen {
		current = verifier.VerifyIn(verifier.Target{Host: rc.Host, AESHome: app.Home}, tool)
	}
	res.Version = current.Version
	if current.Status == verifier.StatusOK {
		res.Status = outcomePresent
		// Present and verified, but the name resolves to an impostor in a
		// shell that has not sourced env.sh. The run converges — the tool
		// aes is responsible for works — and the warning is what stops the
		// convergence from reading as "nothing is wrong anywhere".
		res.Warning = append(res.Warning, resultWarnings(tool.Name, current)...)
		// A tool that verifies is recorded even if state forgot it, so the
		// cache converges toward the truth.
		if !f.DryRun {
			recordInstalled(store, tool, target, current.Version)
		}
		return res
	}

	// A version probe that ran cleanly — exit 0, no probe error —
	// and printed no version is a broken probe or a broken
	// manifest, not a broken install (M9). The binary is present
	// and runs; what is wrong is the question aes asked it.
	// Reinstalling the same binary makes it answer the same probe
	// the same way, so the old path — install, verify unknown,
	// fail, reinstall next run — never converged and never
	// recorded state.
	//
	// The refusal is scoped to binaries AES is responsible for:
	// one under $AES_HOME/bin, or one state records. A same-named
	// host binary aes never installed may be a different program
	// entirely, and installing over it is the ordinary first
	// install. A probe that errored (a timeout, an exec refusal)
	// also keeps the old behaviour: it says nothing reliable
	// about the probe's wording. --force overrides, for the user
	// who has fixed the manifest and wants the reinstall anyway.
	if current.Status == verifier.StatusUnknown && !current.ProbeFailed && !f.Force {
		_, inState := store.Get(a.Tool)
		responsible := func(path string) bool {
			return inState || pathUnderAESBin(app.Home, path)
		}
		if name, path, probe, ok := probeBrokenBinary(tool, current, responsible); ok {
			res.Status = outcomeFailed
			res.ProbeBroken = true
			if name == "" {
				res.Error = fmt.Sprintf("binary present at %s but its version probe (%s) exited 0 without printing a version; the probe or the manifest is wrong and reinstalling cannot fix it", path, probe)
			} else {
				res.Error = fmt.Sprintf("companion binary %s present at %s but its version probe (%s) exited 0 without printing a version; the probe or the manifest is wrong and reinstalling cannot fix it", name, path, probe)
			}
			return res
		}
	}

	// Stale and drifted both mean the action is needed, but --force governs
	// whether a *drift* may be corrected silently.
	//
	// Drift is state-records-it AND binary-gone. A binary that is
	// simply absent on a machine that never recorded it is a first
	// install, not drift — deriving "repair" from absence alone made
	// every first apt install a --reinstall.
	_, recorded := store.Get(a.Tool)
	drifted := recorded && current.Status == verifier.StatusMissing
	// The drift gate does not depend on the output mode: --json is a
	// rendering choice, and a run that repairs drift under --json but
	// refuses without it has two behaviours for one command. Without
	// --force the spec's answer is report and exit 6; the resume
	// command carries --force so following it repairs.
	if drifted && !f.Force {
		res.Status = outcomeFailed
		res.Drifted = true
		res.Error = "state records it as installed but the binary is gone; re-run with --force"
		return res
	}

	// A batch error (an apt source whose keyring could not be fetched
	// or verified) is this tool's failure, surfaced now that its turn
	// has come. Installing anyway would ask apt for a package from a
	// repository that was never added.
	if berr := run.batchErr[a.Tool]; berr != nil {
		res.Status, res.Error = outcomeFailed, berr.Error()
		return res
	}

	if f.DryRun {
		res.Status = outcomeDryRun
		return res
	}

	// 5: install through the registry, resolved by strategy. A privilege
	// failure is not a tool failure: it means a human has to act, which is
	// exit 5 and a printed command.
	inst, err := app.registryFor(target.Strategy)
	if err != nil {
		res.Status, res.Error = outcomeFailed, err.Error()
		return res
	}
	// Retain the predecessor before anything can replace the binary in place.
	//
	// The strategies differ in how badly they need this. github-release
	// verifies the checksum BEFORE extracting, so a corrupt download never
	// becomes a working install. go install, npm -g, cargo install and uv
	// REPLACE the file, and if the result crashes we have destroyed a working
	// install with no way back. Retaining is a no-op on a first install, so
	// the cost is one file copy on a reinstall and nothing otherwise.
	prevPath := ""
	if dest, ok := app.registry(f).DestinationFor(ctx, target.Strategy); ok && dest != "" {
		binPath := filepath.Join(dest, installNameOf(tool))
		if err := installer.Retain(binPath); err != nil {
			// Failing to retain is worth saying out loud but is not a reason to
			// refuse an install: the user still gets the tool they asked for,
			// and the alternative is turning a backup problem into an outage.
			res.Warning = append(res.Warning, "could not retain the previous binary: "+err.Error())
		} else {
			prevPath = binPath
		}
	}

	// Announce real work, immediately before it starts. Everything above is
	// verification, which is fast and not worth a spinner; a tool that is
	// already present returns before ever reaching here.
	if onStart != nil {
		onStart()
	}
	installErr := inst.Install(ctx, installer.Action{
		Tool: a.Tool,
		// The installed filename comes from the manifest's own verify.command,
		// so the installer and the verifier are reading the same declaration
		// rather than each deriving a name independently. Deriving it twice is
		// how yq ended up installed as yq_darwin_arm64 and unrunnable.
		Name:   installNameOf(tool),
		Target: target,
		Host:   rc.Host,
		Reason: a.Reason,
		// Force is derived from `drifted`, NOT from the --force flag. The flag
		// only decides whether a drift may be corrected; what makes this a
		// repair is that the verifier saw no binary.
		//
		// The distinction matters for package strategies, where the two
		// commands are different. When the binary is gone but the package
		// manager still has the package registered, `apt-get install -y` is
		// a no-op that reports the newest version and restores nothing — so
		// the install has to be told to re-extract. Deriving Force from the
		// flag instead would reinstall every tool on the machine whenever
		// anyone passed --force for one of them.
		Force: drifted,
		// The observed fact, independent of the state cache: dpkg
		// may hold the package on a machine whose state never
		// recorded the tool, and only the installer can ask dpkg.
		BinaryMissing: current.Status == verifier.StatusMissing,
	})
	if installErr != nil {
		var pe *exec.PrivilegeError
		if errors.As(installErr, &pe) {
			res.Status = outcomeFailed
			res.NeedsPrivilege = true
			res.Command = pe.Command
			res.Error = "needs a privileged step"
			return res
		}
		res.Status, res.Error = outcomeFailed, installErr.Error()
		return res
	}

	// 6: materialise any links the target declares, BEFORE the second verify.
	//
	// The order is the whole reason this step exists. A strategy can succeed
	// and still leave nothing the verifier can resolve — the macOS `hex` cask
	// installs Hex.app and creates no bin entry — so verifying before the link
	// is created would report a working install as missing, and the run would
	// then refuse to record it. Measured 2026-11-04.
	//
	// A failure here is a tool failure, not a warning: the install produced
	// something the manifest says is unlinkable, and the user's binary is
	// exactly as unusable as if the install had failed.
	if len(target.Links) > 0 {
		if _, lerr := installer.EnsureLinks(filepath.Join(app.Home, "bin"), target.Links); lerr != nil {
			res.Status, res.Error = outcomeFailed, lerr.Error()
			return res
		}
	}

	// 7: verify AGAIN. This gates the state write: a tool that installed but
	// does not verify gets no state entry, because a state entry claiming
	// success is exactly the drift doctor exists to clean up.
	after := verifier.VerifyIn(verifier.Target{Host: rc.Host, AESHome: app.Home}, tool)
	if after.Status != verifier.StatusOK {
		// A probe that ran and exited non-zero means the binary is BROKEN, not
		// merely unreadable, and the difference decides what happens to the
		// predecessor. StatusUnknown covers both cases; ProbeFailed is what
		// tells them apart.
		//
		// A timeout never sets it. A slow binary is not a broken one, and
		// reverting a working install over a slow probe is how a repair turns
		// into damage — which is the failure this whole mechanism exists to
		// prevent, arriving by the opposite route.
		// Which binary does not run decides the wording: when the
		// primary answered and a companion's probe failed, "the
		// installed binary" would send the reader to the wrong file.
		brokenDesc := "the installed binary"
		if c, ok := brokenCompanion(after); ok {
			brokenDesc = fmt.Sprintf("companion %s", c.Name)
		}
		if prevPath != "" {
			if after.ProbeFailed {
				if restored, rerr := installer.Restore(prevPath); rerr != nil {
					res.Warning = append(res.Warning, "could not restore the previous binary: "+rerr.Error())
					// Nothing came back, so the report says so rather than
					// implying a rollback that did not happen. A failure that
					// claims a restore sends the next reader looking for a
					// backup that was never written.
					res.Error = brokenDesc + " does not run, and the previous one could not be restored"
				} else if restored {
					res.Error = brokenDesc + " does not run; the previous one has been restored"
					// Deliberately not "working": the predecessor may well be a
					// stale build, since that is the state in which an ecosystem
					// install overwrites a file at all. Calling it working
					// would be a claim nobody checked.
					res.Warning = append(res.Warning,
						brokenDesc+" does not run, so the previous one was put back "+
							"(it may be older than what was just installed); reinstall once the cause is fixed")
				} else {
					res.Warning = append(res.Warning,
						brokenDesc+" does not run and there was no previous one to restore")
				}
			} else {
				// OK, stale, or unknown-but-running: the new binary is not
				// broken, so the predecessor has served its purpose. Leaving it
				// would leave a stale copy nobody can distinguish from truth.
				if derr := installer.Discard(prevPath); derr != nil {
					res.Warning = append(res.Warning, "could not remove the retained binary: "+derr.Error())
				}
			}
		}
		res.Status = outcomeFailed
		res.Version = after.Version
		res.ProbeFailed = after.ProbeFailed
		if res.Error == "" {
			// A binary that cannot be executed at all is a different fact
			// from one that runs and prints the wrong version, and the
			// difference decides what the user does next.
			//
			// "installed but verification says unknown" names none of that.
			// The binary is real, the environment is the refusal, and
			// `aes doctor` will keep reporting it until the environment
			// changes.
			switch {
			case brokenDesc != "the installed binary":
				// The primary answered; a companion did not. Name it and
				// its probe failure — "verification says unknown" would
				// leave the reader probing the wrong binary.
				c, _ := brokenCompanion(after)
				res.Error = fmt.Sprintf("installed but companion %s does not run (%s at %s)",
					c.Name, probeErrorSummary(c.ProbeError), c.Path)
			case after.ProbeError != "" && after.Path != "":
				// The refusal is the environment's, and it has two shapes
				// worth naming, because they have different fixes.
				//
				// Measured on ubuntu:24.04 in a container: vault installs
				// cleanly through apt and then fails to exec with EPERM
				// ("Operation not permitted", rc 126). The cause is NOT a
				// seccomp profile, which is what this message used to say.
				// It is a FILE CAPABILITY: the .deb records cap_setgid on
				// the binary, dpkg's linux-capabilities trigger applies it
				// once setcap is on the machine, and the kernel then refuses
				// to exec a file whose capability the process cannot be
				// granted. Whether that happens depends on what else got
				// installed first — docker.io drags in libcap2-bin, and
				// after that the trigger can do its job. Installed on its
				// own, the same .deb has no capability applied and the same
				// binary runs.
				//
				// So the honest message names the shape and not a guess:
				// the binary is present and the environment refuses to run
				// it, and the reader can tell the two apart by looking.
				hint := "the refusal is from the environment: the binary is present " +
					"and the sandbox will not run it (a Linux file capability the " +
					"container cannot grant is the usual cause — `setcap -r <path>` " +
					"removes it; a seccomp profile blocking a syscall it needs is the other)"
				// A runtime the binary cannot parse is a different refusal
				// from a runtime that refuses to run it, and the interpreter's
				// version is the one thing a reader can act on.
				//
				// Measured on ubuntu:24.04: pi 1.2.0 installs fine and then
				// dies with "node:module does not provide an export named
				// 'enableCompileCache'" — a node 22 symbol on a node 18 host,
				// because apt's nodejs is what AES's node tool installs. The
				// generic text would have blamed the machine; naming the
				// runtime sends the reader to the real constraint.
				if verifier.LooksLikeRuntimeRefusal(after.ProbeError) {
					hint = "this binary needs a newer interpreter than the one on PATH " +
						"(node/rust/python versions are checked by `aes verify <tool> --json`)"
				}
				res.Error = fmt.Sprintf(
					"installed to %s but it could not be run (%s) — the binary is present, so %s",
					after.Path, after.ProbeError, hint)
			default:
				if c, ok := staleCompanion(after); ok && after.Status == verifier.StatusStale {
					res.Error = fmt.Sprintf("installed but companion %s is below its declared minimum (%s at %s)",
						c.Name, c.Version, c.Path)
				} else {
					res.Error = fmt.Sprintf("installed but verification says %s", after.Status)
				}
			}
		}
		return res
	}
	if prevPath != "" {
		// Verified working: the retained copy is now dead weight.
		if derr := installer.Discard(prevPath); derr != nil {
			res.Warning = append(res.Warning, "could not remove the retained binary: "+derr.Error())
		}
	}

	// 7: state, only now.
	res.Status = outcomeInstalled
	res.Version = after.Version
	// The install verified against the binaries aes just placed, and a
	// same-named impostor may still own a name earlier on PATH. Naming
	// it here is the difference between a converged run and a user who
	// opens a fresh shell, runs the impostor, and concludes setup lied.
	res.Warning = append(res.Warning, resultWarnings(tool.Name, after)...)
	recordInstalled(store, tool, target, after.Version)
	return res
}

// probeBrokenBinary finds the binary whose clean probe printed no
// version — the M9 shape — among the primary and the companions. It
// returns the companion's name ("" for the primary), the binary's
// path, and the probe command that proved nothing.
//
// The shape is per binary: exit 0, no probe error, no version read.
// A companion in that shape blocks convergence exactly as a primary
// does, and reinstalling the same companion answers the same probe
// the same way, so setup must refuse the loop for it too. The
// responsibility scoping matches the primary's: only a binary AES is
// responsible for (state-recorded tool, or under $AES_HOME/bin)
// counts; a host binary aes never installed may be a different
// program, and installing over it is the ordinary first install.
func probeBrokenBinary(tool *manifest.Tool, res verifier.Result, responsible func(path string) bool) (name, path, probe string, ok bool) {
	if res.ProbeError == "" && res.Version == "" && res.Path != "" && responsible(res.Path) {
		if tool.Verify != nil && tool.Verify.Version != nil {
			probe = tool.Verify.Version.Command
		}
		return "", res.Path, probe, true
	}
	for _, c := range res.Companions {
		if c.Status != verifier.StatusUnknown || c.ProbeFailed || c.ProbeError != "" || c.Version != "" || c.Path == "" {
			continue
		}
		if !responsible(c.Path) {
			continue
		}
		for _, p := range tool.Provides {
			if p.Name == c.Name && p.Version != nil {
				probe = p.Version.Command
			}
		}
		return c.Name, c.Path, probe, true
	}
	return "", "", "", false
}

// brokenCompanion returns the first companion whose probe failed while
// the primary's probe did not error — the case where the companion,
// not the primary, is the binary that does not run, and failure
// messages must name it rather than "the installed binary".
func brokenCompanion(res verifier.Result) (verifier.CompanionResult, bool) {
	if res.ProbeError != "" {
		return verifier.CompanionResult{}, false
	}
	for _, c := range res.Companions {
		if c.ProbeFailed {
			return c, true
		}
	}
	return verifier.CompanionResult{}, false
}

// staleCompanion returns the first companion below its declared
// minimum, for post-install failure wording.
func staleCompanion(res verifier.Result) (verifier.CompanionResult, bool) {
	for _, c := range res.Companions {
		if c.Status == verifier.StatusStale {
			return c, true
		}
	}
	return verifier.CompanionResult{}, false
}

// pathUnderAESBin reports whether p is a binary inside
// $AES_HOME/bin — a binary AES installed, as opposed to a same-named
// host binary. Both sides are symlink-resolved before the Rel
// comparison, so a bin directory reached through a symlinked home
// still matches; the verifier makes the same comparison for its
// shadowing walk, and the two must agree about what "AES's binary"
// means.
func pathUnderAESBin(home, p string) bool {
	binDir := filepath.Join(home, "bin")
	if resolved, err := filepath.EvalSymlinks(binDir); err == nil {
		binDir = resolved
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		p = resolved
	}
	rel, err := filepath.Rel(binDir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// recordInstalled writes the entry for a tool that is present and verified.
//
// installed_at is PRESERVED when the entry already describes the same
// strategy. Stamping time.Now() unconditionally made the field mean "when aes
// last looked at this", not "when it was installed", and it rewrote
// state.json on every run even when nothing had changed — so a plain `aes
// setup` on an up-to-date machine dirtied a file it had no reason to touch.
// The Layer 2 idempotence check caught it by diffing the sandbox.
//
// When the strategy changes the entry is a different install, so the stamp
// moves. That is the one case where the old value is genuinely wrong.
func recordInstalled(store *state.Store, tool *manifest.Tool, target manifest.Target, version string) {
	installedAt := time.Now().UTC().Format(time.RFC3339)
	if prev, ok := store.Get(tool.Name); ok &&
		prev.Strategy == target.Strategy && prev.InstalledAt != "" {
		installedAt = prev.InstalledAt
	}
	store.Set(tool.Name, state.Installed{
		Strategy:    target.Strategy,
		Privileged:  manifest.RequiresPrivilege(target),
		Version:     version,
		InstalledAt: installedAt,
	})
}

// registryFor resolves a strategy, tolerating an app with no registry so
// tests can supply their own.
func (a *App) registryFor(strategy string) (installer.Installer, error) {
	if a.Registry == nil {
		return nil, fmt.Errorf("no installer registry configured")
	}
	return a.Registry.Get(strategy)
}

// writeEnv generates the environment file for everything that is now
// installed or already present.
func writeEnv(app *App, rc *runContext, results []toolResult) (string, error) {
	envTools := make([]envgen.Tool, 0, len(results))
	for _, r := range results {
		if r.Status != outcomeInstalled && r.Status != outcomePresent {
			continue
		}
		tool, ok := rc.Catalog.ByName(r.Name)
		if !ok {
			continue
		}
		// Aliases travel from the manifest to the generated file here. The
		// catalog owns the declaration; envgen owns the rendering; this line
		// is the only place the two meet.
		envTools = append(envTools, envgen.Tool{
			Name:     r.Name,
			Strategy: strategyFor(rc, tool),
			Aliases:  tool.Aliases,
		})
	}
	path := filepath.Join(app.Home, "env.sh")
	if err := envgen.Write(path, envTools, app.Home); err != nil {
		return "", err
	}
	// The aliases file is written alongside env.sh, every time env.sh is
	// written. Two generated files at the same moment, from the same tools,
	// or the shortcut a user types lags what the environment declares.
	aliasesPath := filepath.Join(app.Home, envgen.AliasesFileName)
	if err := envgen.WriteAliases(aliasesPath, envTools); err != nil {
		return "", err
	}
	writeToolConfigs(app, rc, results)
	return path, nil
}

// writeToolConfigs copies each installed tool's declared config files into
// ~/.aes/config/<tool>/, then activates the one that has an obvious activation
// path.
//
// Two properties are the whole design:
//
//   - The copy always lands under AES_HOME. Activation is separate and
//     conditional: ~/.tmux.conf is symlinked ONLY when it does not already
//     exist. ACFS does exactly this, and it is the difference between a
//     config that helps and one that overwrites work a user did.
//   - A tool with no config declares none, which is nearly all of them.
//
// Failures are reported and skipped, never fatal: the tools are installed,
// and refusing to finish over a config file leaves the user worse off.
func writeToolConfigs(app *App, rc *runContext, results []toolResult) {
	configDir := filepath.Join(app.Home, "config")
	for _, r := range results {
		if r.Status != outcomeInstalled && r.Status != outcomePresent {
			continue
		}
		tool, ok := rc.Catalog.ByName(r.Name)
		if !ok || (len(tool.Config) == 0 && len(tool.Settings) == 0) {
			continue
		}
		// The source is beside tool.yaml: <category>/<name>/<file>, under
		// the root this run actually loaded the catalog from. Reading it
		// from App.CatalogRoot — the test seam, empty in production —
		// made every declared config "unreadable" outside tests (M6).
		srcDir := filepath.Join(rc.CatalogRoot, tool.Category, tool.Name)
		dstDir := filepath.Join(configDir, tool.Name)
		for _, name := range tool.Config {
			src := filepath.Join(srcDir, name)
			data, err := os.ReadFile(src)
			if err != nil {
				fmt.Fprintf(app.Err, "aes: warning: %s declares config %q but %s is unreadable: %v\n",
					tool.Name, name, src, err)
				continue
			}
			if err := os.MkdirAll(dstDir, 0o755); err != nil {
				fmt.Fprintf(app.Err, "aes: warning: could not create %s: %v\n", dstDir, err)
				continue
			}
			dst := filepath.Join(dstDir, name)
			// Not atomic: this is a static asset copied from the same binary
			// that declared it, and a partial write is fixed by the next run.
			if err := os.WriteFile(dst, data, 0o644); err != nil {
				fmt.Fprintf(app.Err, "aes: warning: could not write %s: %v\n", dst, err)
				continue
			}
			activateConfig(app, tool.Name, name, dst)
		}
		// Settings are merged, never copied. The user's file is theirs.
		for _, s := range tool.Settings {
			mergeSetting(app, tool.Name, s)
		}
	}
}

// mergeSetting writes one key into a tool's own config file, only when the
// key is absent.
//
// The contract is ACFS's, and it is the one that makes writing outside
// ~/.aes safe:
//
//   - A symlink is resolved before writing. A dotfiles-managed symlink must
//     be edited in place; replacing it with a regular file orphans the
//     user's dotfiles repo.
//   - The write is atomic: temp file beside the destination, then rename. A
//     crash mid-write must not leave a truncated JSON file.
//   - A key is written only when absent. A value the user set deliberately
//     survives, which is the whole difference between a merge and a copy.
//
// Failures are reported and skipped, never fatal: the tool is installed,
// and refusing to finish over a settings file leaves the user worse off.
func mergeSetting(app *App, tool string, s manifest.Setting) {
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintf(app.Err, "aes: warning: cannot merge %s settings: %v\n", tool, err)
		return
	}
	dst := filepath.Join(home, s.Path)

	// Resolve a symlink to its target, and refuse to follow one that points
	// outside the user's home. A symlink into /etc or /tmp is not a file the
	// user owns, and writing through it would write there.
	if target, err := os.Readlink(dst); err == nil {
		resolved := target
		if !filepath.IsAbs(resolved) {
			resolved = filepath.Join(filepath.Dir(dst), resolved)
		}
		if !strings.HasPrefix(resolved, home+string(os.PathSeparator)) {
			fmt.Fprintf(app.Err, "aes: %s is a symlink to %s, outside the home; left untouched\n", dst, target)
			return
		}
		dst = resolved
	}

	existing, err := os.ReadFile(dst)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(app.Err, "aes: warning: cannot read %s: %v\n", dst, err)
		return
	}

	var doc map[string]any
	if len(existing) > 0 {
		if err := json.Unmarshal(existing, &doc); err != nil {
			// Not JSON, or not an object. Refusing beats guessing: a
			// settings file that will not parse is a file the user should
			// look at, and silently replacing it is not a recovery.
			fmt.Fprintf(app.Err, "aes: %s is not a JSON object; left untouched "+
				"(aes would merge %d key(s) into it)\n", dst, len(s.Merge))
			return
		}
	} else {
		doc = map[string]any{}
	}

	changed := false
	for k, v := range s.Merge {
		if _, present := doc[k]; present {
			continue
		}
		doc[k] = v
		changed = true
	}
	if !changed {
		return
	}

	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		fmt.Fprintf(app.Err, "aes: warning: cannot encode merged settings: %v\n", err)
		return
	}
	out = append(out, '\n')

	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		fmt.Fprintf(app.Err, "aes: warning: cannot create %s: %v\n", dir, err)
		return
	}
	tmp, err := os.CreateTemp(dir, ".settings-*.json.tmp")
	if err != nil {
		fmt.Fprintf(app.Err, "aes: warning: cannot create temp file in %s: %v\n", dir, err)
		return
	}
	tmpName := tmp.Name()
	defer func() { tmp.Close(); os.Remove(tmpName) }()

	if _, err := tmp.Write(out); err != nil {
		fmt.Fprintf(app.Err, "aes: warning: cannot write %s: %v\n", tmpName, err)
		return
	}
	if err := tmp.Chmod(0o600); err != nil {
		fmt.Fprintf(app.Err, "aes: warning: cannot chmod %s: %v\n", tmpName, err)
		return
	}
	if err := tmp.Sync(); err != nil {
		fmt.Fprintf(app.Err, "aes: warning: cannot sync %s: %v\n", tmpName, err)
		return
	}
	if err := tmp.Close(); err != nil {
		fmt.Fprintf(app.Err, "aes: warning: cannot close %s: %v\n", tmpName, err)
		return
	}
	if err := os.Rename(tmpName, dst); err != nil {
		fmt.Fprintf(app.Err, "aes: warning: cannot install %s: %v\n", dst, err)
		return
	}
	fmt.Fprintf(app.Err, "aes: merged %d setting(s) into %s\n", len(s.Merge), dst)
}

// activateConfig points a tool's config at its well-known path, but ONLY when
// nothing is there.
//
// The `-e` test is deliberate: an existing file OR an existing symlink both
// count as "the user has an opinion", and `-e` catches the broken-symlink
// case that `-f` would silently overwrite. This is the rule that makes it
// safe for aes to ship a config at all.
func activateConfig(app *App, tool, name, src string) {
	target, ok := configActivation[tool]
	if !ok {
		// No known path: the copy is the deliverable, and the user links it
		// themselves. Saying so is better than a config that quietly does
		// nothing.
		fmt.Fprintf(app.Err, "aes: wrote %s (link it yourself to use it)\n", src)
		return
	}
	dst := filepath.Join(os.Getenv("HOME"), target)
	if _, err := os.Lstat(dst); err == nil {
		fmt.Fprintf(app.Err, "aes: %s already exists; left untouched (aes ships %s)\n", dst, src)
		return
	}
	if err := os.Symlink(src, dst); err != nil {
		fmt.Fprintf(app.Err, "aes: warning: could not link %s: %v\n", dst, err)
		return
	}
	fmt.Fprintf(app.Err, "aes: %s now symlinked to %s\n", dst, src)
}

// configActivation is the ONE place a tool's config gets a well-known path.
// A map rather than logic: a tool that needs activation logic to install a
// config is a tool whose config is doing more than a config file should, and
// it belongs in the catalog review rather than in a switch statement here.
var configActivation = map[string]string{
	"tmux": ".tmux.conf",
}

func summarise(results []toolResult) summaryOutput {
	sum := summaryOutput{Results: results}
	for _, r := range results {
		switch r.Status {
		case outcomeInstalled:
			sum.Installed++
		case outcomePresent:
			sum.Present++
		case outcomeSkipped, outcomeSkippedBlocked:
			sum.Skipped++
		case outcomeFailed:
			sum.Failed++
		case outcomeDryRun:
			sum.Skipped++
		}
		if r.NeedsPrivilege {
			sum.NeedsPrivilege = true
		}
	}
	sort.SliceStable(sum.Results, func(i, j int) bool { return sum.Results[i].Name < sum.Results[j].Name })
	return sum
}

// printSummary states plainly what happened. It never implies more success
// than occurred, and it prints the exact command when a human has to act.
func printSummary(app *App, sum summaryOutput) {
	printSummaryTo(app.Out, sum)
}

// printSummaryTo is printSummary for a chosen stream. The JSON write
// failures route here with stderr: stdout would not take the document,
// and the summary is still owed to whoever is reading.
func printSummaryTo(w io.Writer, sum summaryOutput) {
	if sum.DryRun {
		fmt.Fprintln(w, "dry run — nothing was installed and nothing was changed")
	} else {
		// Elapsed goes in the counts line rather than its own footer: a slow
		// run is a number a reader looks for first, and one line saying
		// everything beats two lines half-saying it.
		fmt.Fprintf(w, "installed %d · already present %d · skipped %d · failed %d  (%s)\n",
			sum.Installed, sum.Present, sum.Skipped, sum.Failed, formatDuration(time.Duration(sum.ElapsedMs)*time.Millisecond))
	}

	cells := make([][]string, 0, len(sum.Results))
	for _, r := range sum.Results {
		// A warning is the tool's story in a way Error is not: the tool failed
		// for one reason, and the warnings say what else went wrong around it.
		// They go in the same cell so a human running without --json sees
		// them at all — the field used to be JSON-only, while its own comment
		// claimed they were reported rather than swallowed, which is a comment
		// describing behaviour the code did not have.
		detail := r.Error
		if len(r.Warning) > 0 {
			if detail != "" {
				detail += " "
			}
			detail += "(" + strings.Join(r.Warning, "; ") + ")"
		}
		cells = append(cells, []string{r.Name, string(r.Status), formatDuration(time.Duration(r.DurationMs) * time.Millisecond), detail})
	}
	_ = table(w, []string{"TOOL", "STATUS", "TIME", "DETAIL"}, cells)

	if sum.StateError != "" {
		fmt.Fprintf(w, "\nstate: %s\n", sum.StateError)
	}
	if sum.EnvError != "" {
		fmt.Fprintf(w, "\nenvironment: %s\n", sum.EnvError)
	}

	if sum.EnvPath != "" {
		fmt.Fprintf(w, "\nenvironment: %s\n", sum.EnvPath)
		fmt.Fprintf(w, "activate it with:  . %s\n", sum.EnvPath)
	}

	if sum.SudoNoCache {
		fmt.Fprintf(w, "\nnote: %s\n", sudoNoCacheWarning)
	}

	// A manual step is printed before the run exits, because exit 5 means
	// the user has to do something and the whole point is telling them what.
	for _, r := range sum.Results {
		if r.NeedsPrivilege && r.Command != "" {
			fmt.Fprintf(w, "\n%s needs a privileged step. Run this yourself:\n\n    %s\n", r.Name, r.Command)
		}
	}

	if sum.Failed > 0 {
		fmt.Fprintf(w, "\n%d tool(s) did not verify. Run 'aes doctor' for detail.\n", sum.Failed)
	}
	// The resume command is printed whenever the run left tools
	// unfinished, not only when one failed: a run stopped by a state
	// write failure has unfinished tools and no failures, and the
	// command that finishes them is the point of the report.
	if sum.Failed > 0 || sum.ResumeCommand != "" {
		printFailureReport(w, sum)
	}
	if sum.LogPath != "" {
		fmt.Fprintf(w, "\nfull run log: %s\n", sum.LogPath)
	}
}

// printFailureReport says what kind of failure each tool hit and the exact
// command that reinstalls just those. Both are derived from the same results
// the summary printed, and the resume command's --only names come from the
// failed set alone — never widened, so the hint cannot install something the
// run did not resolve.
func printFailureReport(w io.Writer, sum summaryOutput) {
	for _, b := range failureBuckets(sum.Results) {
		fmt.Fprintf(w, "\n  %s (%d): %s\n", b.Name, len(b.Tools), strings.Join(b.Tools, ", "))
	}
	if sum.ResumeCommand != "" {
		fmt.Fprintf(w, "\nto resume only what failed (re-verifies everything, reinstalls just these):\n\n    %s\n", sum.ResumeCommand)
	}
}

// withBinOnPath prepends dir to PATH for the duration of a run and returns a
// function restoring the previous value.
//
// WARNING: this mutates process-global state. Go's race detector does NOT
// instrument os.Setenv, so a test that runs in parallel with one of these
// commands will not be reported — the failure is a wrong PATH, not a data race.
//
// No test that calls t.Parallel() may reach a command using this. That is
// enforced by TestNoParallelTestReachesPathMutation, not by the compiler, and
// nothing else in the type system would notice.
func withBinOnPath(dir string) func() {
	old, had := os.LookupEnv("PATH")
	// A directory already on PATH is left where it is. env.sh's PATH entries
	// are guarded the same way (`case ":$PATH:"`), so prepending here would
	// reconstruct a resolution order no shell ever sees — and would mask
	// PATH shadowing: with the npm destination /usr/bin unconditionally
	// prepended, doctor resolved /usr/bin/tailscale ahead of the impostor
	// at /opt/hatch/bin/tailscale and reported no shadow, while every shell
	// on the machine resolves the impostor first. Presence does not need
	// the prepend (the directory is already searchable); only absent
	// directories do.
	for _, p := range filepath.SplitList(old) {
		if p == dir {
			return func() {}
		}
	}
	if err := os.Setenv("PATH", dir+string(os.PathListSeparator)+old); err != nil {
		return func() {}
	}
	return func() {
		if had {
			os.Setenv("PATH", old)
			return
		}
		os.Unsetenv("PATH")
	}
}

// destinationDirs is every directory the named strategies install
// into, $AES_HOME/bin first, deduplicated, as the registry reports
// them right now. It is the one computation behind both the
// one-shot PATH sweep (binOnPathForStrategies, for verify/doctor)
// and setup's mid-run refresh (refreshPaths): two computations of
// "where does this strategy put its binaries" is the shape this
// project has paid for four times.
//
// $AES_HOME/bin is unconditional: it is the directory the release
// strategy owns, and a run that installs nothing from that strategy
// still verifies tools that live there. A caller with no registry
// is a test double, not a reason to stop looking where aes
// installs, so the AES bin directory is returned even then.
//
// A directory is skipped when the registry reports it cannot be
// resolved (npm without a reachable npm, say). An empty string on
// PATH is worse than a missing one: it means the current directory
// to some shells, so a tool "found" there is whatever the user
// happens to be standing in.
func destinationDirs(ctx context.Context, app *App, strategies []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(dir string) {
		if dir == "" || seen[dir] {
			return
		}
		seen[dir] = true
		out = append(out, dir)
	}
	add(filepath.Join(app.Home, "bin"))
	if app.Registry == nil {
		return out
	}
	for _, strategy := range strategies {
		dir, ok := app.Registry.DestinationFor(ctx, strategy)
		if !ok {
			continue
		}
		add(dir)
	}
	return out
}

// binOnPathForStrategies prepends every destination the named
// strategies install into, and returns the restore functions. It
// serves the callers that know the strategies but not a resolved
// action list — `aes verify` has no actions, because it installs
// nothing, and it still has to find what a previous run installed.
//
// Setup and verify both need this because the same defect had two
// halves. `aes setup` could not see a go-install tool for the
// length of its own run, and `aes verify` — a separate process,
// verifying what that run left behind — could not see it either.
// Fixing one and not the other moves the failure one step later
// rather than away, which is what the darwin proof showed on its
// second run: install passed, and verification of the same tool
// still reported missing.
//
// Setup itself sweeps through refreshPaths instead, which re-asks
// mid-run; the directories come from destinationDirs either way.
func binOnPathForStrategies(app *App, strategies []string) []func() {
	var out []func()
	for _, dir := range destinationDirs(context.Background(), app, strategies) {
		out = append(out, withBinOnPath(dir))
	}
	return out
}

// installNameOf is the filename a tool is installed as, read from the one place
// the manifest states it. verify.command is that place: it is what the verifier
// resolves on PATH, so installing under the same string makes it impossible for
// the two to disagree.
func installNameOf(tool *manifest.Tool) string {
	if tool.Verify != nil && tool.Verify.Command != "" {
		return tool.Verify.Command
	}
	if len(tool.Provides) > 0 {
		return tool.Provides[0].Name
	}
	return tool.Name
}
