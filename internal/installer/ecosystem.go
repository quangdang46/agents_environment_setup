package installer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/quangdang46/agents_environment_setup/internal/exec"
	"github.com/quangdang46/agents_environment_setup/internal/platform"
)

// Ecosystem installs a tool through a language ecosystem's own installer.
//
// This is a thin adapter, not a reimplementation. AES decides *which* package
// and *whether it is already present*; the ecosystem tool decides how to
// fetch and link it. Rewriting `go install` inside AES would be a worse
// version of the thing, one that stops tracking upstream.
//
// Two properties are asserted rather than assumed, because both are the kind
// of thing that quietly rots:
//
//   - None of these strategies need privilege. They all write to
//     user-owned directories, so RequiresPrivilege is false for every one.
//   - Each requires its base toolchain to be present. If `go` is not on
//     PATH, this installer reports that and stops — it does not go hunting
//     for a toolchain. Declaring the toolchain as a dependency is the
//     resolver's job, and that is what the dependency DAG is for.
type Ecosystem struct {
	// name is the strategy name, used in error messages.
	name string
	// Toolchain is the binary that must already be on PATH.
	Toolchain string
	// Command renders the install command for a pinned package coordinate.
	Command func(coord string) string
	// binDir resolves where this ecosystem writes binaries.
	binDir func(context.Context) (string, error)
	// validate refuses a strategy configuration that cannot install
	// correctly, before any command runs. Nil means always valid.
	validate func() error

	// Host answers "is the toolchain present". Nil means the current host.
	Host *platform.Host
	// HasToolchain overrides the on-PATH check for the toolchain binary,
	// for tests that assert on command CONSTRUCTION: whether uv exists on
	// the CI runner is irrelevant to whether "uv tool install ruff@0.5.0"
	// is the right command. Nil means the real LookPath. The earlier shape
	// had no override, so a runner without uv failed a test that was never
	// about the runner.
	HasToolchain func(bin string) bool
	// Run executes the command. Nil means a timed exec.Run.
	Run func(ctx context.Context, cmd string) (exec.Result, error)
	// probe answers a short local query, such as npm's global prefix. Nil
	// means run it directly. It is separate from Run because it returns
	// stdout as a value rather than a full Result.
	probe func(ctx context.Context, cmd string) (string, error)

	// verbose makes Install log the constructed command before running it.
	// verboseLog receives the line; nil means discard. Both are set from the
	// CLI's --verbose via SetVerboseLog, never from the manifest, so they
	// cannot change what is installed (I8).
	verbose    bool
	verboseLog io.Writer

	// retry carries the backoff schedule for transient network failures.
	// Nil means the production schedule; tests inject a zero schedule so
	// a retry test asserts on attempt counts, not wall time.
	retry *retrier

	// destMu guards the Destination cache. destResolved is true only
	// after binDir produced a non-empty directory without error; an
	// empty or failed probe is never cached (see Destination).
	destMu       sync.Mutex
	destCached   string
	destResolved bool
}

// NewEcosystem builds an Ecosystem with the defaults filled in.
func NewEcosystem(name, toolchain string, command func(string) string, binDir func(context.Context) (string, error)) *Ecosystem {
	return &Ecosystem{name: name, Toolchain: toolchain, Command: command, binDir: binDir}
}

func (e *Ecosystem) host() *platform.Host {
	if e.Host != nil {
		return e.Host
	}
	h, err := platform.Current()
	if err != nil {
		// An unsupported OS still has a PATH; fall back to a bare host so
		// the error the user sees names the toolchain, not the platform.
		return &platform.Host{}
	}
	return h
}

func (e *Ecosystem) run() func(context.Context, string) (exec.Result, error) {
	if e.Run != nil {
		return e.Run
	}
	return func(ctx context.Context, cmd string) (exec.Result, error) {
		return exec.Run(ctx, cmd, exec.Options{Timeout: exec.DefaultTimeout})
	}
}

// Install runs the ecosystem's own installer for one tool.
func (e *Ecosystem) Install(ctx context.Context, a Action) error {
	coord, err := e.coordinate(a)
	if err != nil {
		return err
	}
	// Gate before running, not after. A toolchain that is absent is a
	// declaration problem — the catalog should list it as a dependency — and
	// running anyway would produce a confusing shell error instead.
	has := e.HasToolchain
	if has == nil {
		host := e.host()
		has = host.Has
	}
	if !has(e.Toolchain) {
		// The remedy names the toolchain's own setup, not a dependency
		// declaration: the catalog does declare these dependencies, and
		// the measured failure (log 30) was the toolchain tool itself
		// failing earlier in the run — telling the user to declare what
		// is already declared sends them to edit a correct manifest.
		return fmt.Errorf("install %s: strategy %s requires %q on PATH, which is not there; the %s toolchain did not produce a usable binary — re-run 'aes setup %s'",
			a.Tool, e.name, e.Toolchain, e.Toolchain, e.toolchainTool())
	}
	if e.validate != nil {
		if err := e.validate(); err != nil {
			return fmt.Errorf("install %s: %w", a.Tool, err)
		}
	}
	cmd := e.Command(coord)
	if e.verbose {
		fmt.Fprintf(e.log(), "    → %s\n", cmd)
	}
	res, err := e.runWithRetry(ctx, cmd)
	if err != nil {
		// The captured tail goes into the ERROR, not just the log. A bare
		// "command failed with exit code 1" tells a reader nothing they can
		// act on — npm and cargo bury the reason at the end, so "nothing to
		// see" and "cannot find node" arrive as the same one line.
		//
		// This was measured on a from-scratch container run: opencode's
		// install failed transiently and the log recorded only the exit
		// code, so the failure could not be diagnosed or re-checked from it.
		if tail := lastLines(res.Stdout+"\n"+res.Stderr, 20); tail != "" {
			return fmt.Errorf("%w\n%s%s", err, e.failureIndent(), tail)
		}
	}
	return err
}

func (e *Ecosystem) retrier() retrier {
	if e.retry != nil {
		return *e.retry
	}
	return newRetrier()
}

// runWithRetry runs the install command, repeating it while the failure
// looks like a transient network error (M10).
//
// Ecosystem installs fetch from a registry, and a registry hiccup used to
// fail the tool outright — the retry layer covered only github-release
// downloads. The attempt count is the download schedule's, and the waits
// are the schedule's too: the first attempt runs immediately, then the
// schedule's delays separate the retries.
//
// Three failures are never retried here. A timeout already spent the
// full install budget; repeating it in place would triple that spend,
// and the CLI's deferred pass (which IsTransient feeds) is the retry a
// timeout can use. A cancelled context means the run is stopping. A
// deterministic failure — a 404 package, a compile error — reads the
// same on every attempt, so it returns on the first.
func (e *Ecosystem) runWithRetry(ctx context.Context, cmd string) (exec.Result, error) {
	r := e.retrier()
	var res exec.Result
	var err error
	for i := range r.delays {
		if i > 0 {
			if serr := r.sleep(ctx, r.delays[i]); serr != nil {
				return res, serr
			}
		}
		res, err = e.run()(ctx, cmd)
		if err == nil {
			return res, nil
		}
		if i == len(r.delays)-1 || !ecosystemRetryable(ctx, res, err) {
			break
		}
		if e.verbose {
			fmt.Fprintf(e.log(), "    → attempt %d/%d failed (%v), retrying in %s\n",
				i+1, len(r.delays), err, r.delays[i+1])
		}
	}
	return res, err
}

// ecosystemRetryable reports whether a failed ecosystem install is worth
// repeating in place: the output names a transient network failure, and
// the failure is neither a timeout nor a cancellation.
func ecosystemRetryable(ctx context.Context, res exec.Result, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, exec.ErrTimeout) {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		return false
	}
	return ecosystemTransientOutput(res.Stdout + "\n" + res.Stderr + "\n" + err.Error())
}

func (e *Ecosystem) failureIndent() string { return "    " }

// toolchainTool is the catalog tool that provides the toolchain
// binary, for remedies that name a setup command. The binary and
// the tool share a name except for cargo, which the catalog ships
// as the `rust` tool — a remedy saying `aes setup cargo` would name
// a tool that does not exist.
func (e *Ecosystem) toolchainTool() string {
	if e.Toolchain == "cargo" {
		return "rust"
	}
	return e.Toolchain
}

// SetVerboseLog enables command logging for --verbose. It satisfies the
// CLI's verboseLogger seam so verbosity is set post-resolution and cannot
// change the resolved actions (I8).
func (e *Ecosystem) SetVerboseLog(verbose bool, w io.Writer) {
	e.verbose = verbose
	e.verboseLog = w
}

func (e *Ecosystem) log() io.Writer {
	if e.verboseLog == nil {
		return io.Discard
	}
	return e.verboseLog
}

// lastLines returns the last n non-empty lines of s, for failure detail.
func lastLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	kept := make([]string, 0, n)
	for i := len(lines) - 1; i >= 0 && len(kept) < n; i-- {
		if strings.TrimSpace(lines[i]) == "" {
			continue
		}
		kept = append([]string{lines[i]}, kept...)
	}
	return strings.Join(kept, "\n")
}

// coordinate returns the pinned package coordinate for the action.
//
// The split at the final '@' mirrors manifest's own rule, so a coordinate
// that loaded successfully always renders here.
func (e *Ecosystem) coordinate(a Action) (string, error) {
	raw := a.Target.PackageCoordinate()
	if raw == "" {
		return "", fmt.Errorf("install %s: strategy %s requires a package", a.Tool, e.name)
	}
	i := strings.LastIndex(raw, "@")
	if i <= 0 || i == len(raw)-1 {
		// manifest rejects this at load; reaching it means the target was
		// built by hand rather than parsed.
		return "", fmt.Errorf("install %s: %q must pin a version as name@version", a.Tool, raw)
	}
	return raw, nil
}

// Destination reports the directory this ecosystem writes binaries into, so
// envgen can put it on PATH.
//
// It is the whole reason this file returns a value rather than just running
// commands: a go-installed tool that nobody added to PATH installed
// successfully and is not runnable — a broken setup wearing a success message.
func (e *Ecosystem) Destination(ctx context.Context) string {
	e.destMu.Lock()
	defer e.destMu.Unlock()
	if e.destResolved {
		return e.destCached
	}
	if e.binDir == nil {
		return ""
	}
	dir, err := e.binDir(ctx)
	if err != nil || dir == "" {
		// Deliberately not cached. The probe runs before the toolchain
		// necessarily exists: setup asks for every strategy's destination
		// up front to build PATH, on a machine where npm may only be
		// installed minutes later by the same run. Caching that first
		// empty answer (the sync.Once shape this replaced) made the
		// empty result permanent for the process, so npm tools installed
		// later in the run verified as missing whenever npm's prefix was
		// not already on the system PATH (M8). An empty answer is a fact
		// about now, not about the run; the next call probes again.
		return ""
	}
	e.destCached = dir
	e.destResolved = true
	return dir
}

// Destiner is implemented by installers that place binaries somewhere AES
// must add to PATH. Strategies that do not (brew and apt, whose binaries are
// already reachable through the package manager) simply do not implement it.
type Destiner interface {
	Destination(ctx context.Context) string
}

// destinationFor is the shared lookup behind Registry.DestinationFor.
//
// An empty directory reports ok=false, the same answer as a strategy with
// no destination at all: every caller treats "" as "contributes nothing"
// (setup's retain step checks dest != "", binOnPathForStrategies skips
// empty dirs, envgen's pathEntries skips !ok and ""), so reporting
// ("", true) only invited a caller to add an empty PATH entry — which a
// shell reads as the current directory.
func destinationFor(ctx context.Context, inst Installer) (string, bool) {
	d, ok := inst.(Destiner)
	if !ok {
		return "", false
	}
	dir := d.Destination(ctx)
	if dir == "" {
		return "", false
	}
	return dir, true
}
