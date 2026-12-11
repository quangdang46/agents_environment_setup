// Package exec runs the external commands AES is built out of.
//
// The single most important thing in this file is the sudo gate. Run refuses
// any command containing sudo and returns a PrivilegeError *without executing
// it*, so escalation can never happen as a side effect of this package (I10).
// The decision of whether to escalate belongs one level up, in the installer:
// print the command, ask, and only then run. This package exists so that
// nobody can accidentally skip that step.
//
// The gate scans for sudo as a command word. It is not a sandbox: a determined
// obfuscation ("S=su; $S ...") would slip past. That is acceptable, because the
// only commands reaching Run are ones AES itself constructed from a validated
// strategy — a tool.yaml cannot inject arbitrary text (I3, no run field). The
// gate is defence in depth for AES's own code, not a jail for hostile input.
// It leans toward refusing: a false positive costs the installer one round trip
// to decide, while a false negative costs an unrequested password prompt. So
// quoted prose that merely mentions "sudo" is refused too, while words that
// contain it as a strict substring ("pseudo", "postgres") are not.
//
// # Shell commands
//
// cmd is a shell command string run through `sh -c`, because that is what a
// package-manager invocation is ("brew install ripgrep" is a pipeline and
// argument list, not an argv). Callers pass strings AES built; they are not a
// general-purpose command interface.
//
// # Timeouts
//
// Every command has one. A hung apt-get must not hang AES forever. Zero means
// DefaultTimeout, sized for an install; version probes should pass VerifyTimeout.
//
// # Killing the whole process group
//
// `sh -c "sleep 30"` does not exec sleep: it forks a grandchild and waits. Go's
// CommandContext kills only the direct child, so the deadline fires, the kill
// lands, and the grandchild survives holding the pipe AES is reading. Wait then
// blocks until that grandchild exits — the timeout is honoured and the caller
// still waits for the full command. Measured on this host: 200ms deadline, 30s
// of blocking, `err=signal: killed` the whole time.
//
// So the child is put in its own process group and the deadline kills the group.
// That is also why WaitDelay is set: it bounds Wait itself, so a child that
// ignores SIGKILL cannot hold the call open either. Both are needed — the group
// kill stops the orphan, WaitDelay stops the hang when there is no group to kill.
package exec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// Timeouts. Install is the slow case; a version probe is bounded but not
// instant.
//
// VerifyTimeout was 5s and that was too tight by a factor of three. `pi
// --version` measures 3.67s unloaded on a developer machine and 5.02s when the
// full race suite is running, so a healthy tool on a loaded machine was
// reported StatusUnknown — a false verdict, and the same class of bug as the
// ANSI one. Fifteen seconds gives roughly 3x headroom over the worst observed
// healthy case.
//
// Raising it is cheap in the direction that matters: a version probe is
// read-only and bounded, so a BROKEN tool still fails its own checks and the
// budget is only spent by a tool that is slow rather than broken. The
// expensive direction — a hung probe — burns the whole allowance either way.
const (
	DefaultTimeout = 10 * time.Minute
	VerifyTimeout  = 15 * time.Second
)

// DefaultOutputLimit caps each output stream. A runaway command must not
// exhaust memory.
const DefaultOutputLimit = 1 << 20 // 1 MiB

// truncationMarker is appended to a stream that hit the cap, so a truncated
// capture is never mistaken for a complete one.
const truncationMarker = "\n[output truncated by aes]\n"

var (
	// ErrFailed is returned when a command ran and exited non-zero. The Result
	// is returned alongside it, populated, so the caller can show the user what
	// the command actually said.
	ErrFailed = errors.New("command failed")

	// ErrTimeout is returned when a command outlived its deadline.
	ErrTimeout = errors.New("command timed out")

	// ErrEmptyCommand is returned for a blank command string.
	ErrEmptyCommand = errors.New("empty command")

	// ErrNeedsPrivilege is what PrivilegeError unwraps to, so callers can test
	// for "this needs sudo" without knowing the concrete type.
	ErrNeedsPrivilege = errors.New("requires elevated privileges")
)

// PrivilegeError reports a command this package refused to run because it
// contains sudo. It is returned instead of running, never alongside it.
type PrivilegeError struct {
	Command string
	// NonInteractive mirrors the caller's mode, so the layer above knows
	// whether it may ask the user or must report and stop.
	NonInteractive bool
}

func (e *PrivilegeError) Error() string {
	return fmt.Sprintf("refusing to run privileged command: %s", e.Command)
}

func (e *PrivilegeError) Unwrap() error { return ErrNeedsPrivilege }

// sudoInvocationRe matches sudo at a command position, with or without a path
// prefix, followed by whitespace.
//
// The optional path matters. sudoRe deliberately matches `/usr/bin/sudo`, so a
// command can arrive on the authorized path in that form — and a rewrite that
// only looked for a literal "sudo " would leave it unrewritten. It would then
// block on a password prompt in --non-interactive mode, which is precisely the
// hang the flag exists to prevent. The prefix is normalised away rather than
// preserved: `/usr/bin/sudo -n` and `sudo -n` are the same program, and one
// form is easier to reason about than two.
// The trailing group also consumes an existing "-n" so the rewrite is
// idempotent: `sudo -n id` must not become `sudo -n -n id`. That bug was in the
// first version of this function and only the direct test caught it, which
// is the argument for testing the rewrite rather than inferring it from
// whether a subprocess ran.
var sudoInvocationRe = regexp.MustCompile("(^|[\\s;&|(`$'\"])((?:[\\w./-]*/)?)sudo(\\s+(?:-n\\s+)?)")

// WithNonInteractiveSudo rewrites every sudo invocation in cmd to use -n, so
// the command fails immediately instead of blocking on a password nobody is
// there to type. It is exported so the rewrite can be tested directly rather
// than inferred from whether a subprocess happened to run.
func WithNonInteractiveSudo(cmd string) string {
	return sudoInvocationRe.ReplaceAllString(cmd, "${1}sudo -n ")
}

// Authorization is the evidence that a privileged command was printed and
// agreed to.
//
// It is a struct rather than a bool so that it greps. A bare `true` at a call
// site is indistinguishable from a plausible-looking argument, whereas
// `Authorization{Confirmed: true}` names what was confirmed, and grep for this
// type finds every place in the codebase that is allowed to escalate.
type Authorization struct {
	// Confirmed records that the command was printed to the user and they
	// agreed, or that non-interactive `sudo -n` is in force. It is a promise
	// from the caller, not proof — which is the same trust level as any API,
	// and the reason the type exists is to make the promise visible.
	Confirmed bool
	// NonInteractive mirrors the caller's mode, so the command can be rewritten
	// to `sudo -n` rather than left to block on a password nobody will type.
	NonInteractive bool
	// Reason is recorded for diagnostics: which policy produced this, e.g.
	// "apt install". It never affects behaviour.
	Reason string
}

// ErrUnauthorized is returned when RunAuthorized is called without evidence
// that the command was authorized. It is a programming error, not a runtime
// condition: the whole point of the gate is that no unapproved privileged
// command runs.
var ErrUnauthorized = errors.New("privileged command was not authorized")

// RunAuthorized executes a command that contains sudo, and is the ONLY way in
// this package to do so.
//
// It lives beside the refusal it bypasses rather than in the caller's package,
// for two reasons. There is one place that constructs a privileged command, so
// `grep -n sudo internal/exec/exec.go` shows both the thing that forbids it and
// the one thing permitted to, and the invariant is auditable in one screen. And
// the mechanism — timeout, 1 MiB output cap, shell invocation, Result assembly
// — is identical to the unprivileged path, so duplicating it would give a
// changed timeout default two places to be forgotten in.
//
// The DECISION to escalate does not move here. Printing the command, asking,
// or trying `sudo -n` when nobody is there to ask all stay in the installer;
// this function only executes what that decision produced.
func RunAuthorized(ctx context.Context, cmd string, opts Options, auth Authorization) (Result, error) {
	if !auth.Confirmed {
		return Result{}, fmt.Errorf("%w: %s", ErrUnauthorized, cmd)
	}
	if strings.TrimSpace(cmd) == "" {
		return Result{}, ErrEmptyCommand
	}
	if !sudoRe.MatchString(cmd) {
		// Not privileged after all. Running it through Run keeps one code path
		// and means a caller that authorized "just in case" is not silently
		// using the privileged route.
		return Run(ctx, cmd, opts)
	}
	// Non-interactive must never block on a password prompt: `sudo -n` fails
	// immediately instead, and the caller reports rather than waiting.
	if auth.NonInteractive {
		cmd = WithNonInteractiveSudo(cmd)
	}
	opts.NonInteractive = auth.NonInteractive
	return run(ctx, cmd, opts)
}

// Options controls a single Run.
type Options struct {
	// Dir is the working directory. Empty means inherit.
	Dir string
	// Timeout bounds the whole run. Zero means DefaultTimeout.
	Timeout time.Duration
	// Stdin is written to the process's standard input, then closed.
	Stdin string
	// StdinFile, when set, is the process's standard input directly. It
	// exists for `sudo -v`: the password prompt must read from the
	// terminal, and under `curl | sh` the process's own stdin is the
	// script pipe, so the caller opens /dev/tty and hands the file here.
	// StdinFile takes precedence over Stdin.
	StdinFile *os.File
	// Env replaces the environment. Nil inherits os.Environ().
	Env []string
	// NonInteractive is recorded on any PrivilegeError. It does not change
	// this package's behaviour — Run refuses either way — it only tells the
	// caller how to proceed.
	NonInteractive bool
	// OutputLimit caps stdout and stderr separately. Zero means
	// DefaultOutputLimit.
	OutputLimit int
}

// Result is the outcome of a run. It is returned even on error, so a failed
// install can show the user what the package manager said.
type Result struct {
	Stdout   string
	Stderr   string
	ExitCode int
	Duration time.Duration
}

// sudoRe matches sudo at a command position: at the start of the string, or
// after a shell separator, optionally as a full path. \b keeps "pseudo" and
// "sudoku" from matching, and requires a real token boundary.
//
// RE2 has no lookahead, so trailing-word cases are handled by \b rather than a
// negative assertion.
var sudoRe = regexp.MustCompile("(?:^|[\\s;&|(`$])(?:[\\w./-]*/)?sudo\\b")

// Run executes cmd through the shell, subject to the sudo gate.
//
// It returns a PrivilegeError, and executes nothing, if cmd contains sudo.
// Otherwise it returns a populated Result plus an error describing how the
// command failed: ErrTimeout when it ran out of time, ErrFailed when it exited
// non-zero.
func Run(ctx context.Context, cmd string, opts Options) (Result, error) {
	if strings.TrimSpace(cmd) == "" {
		return Result{}, ErrEmptyCommand
	}

	// The gate. Before anything is spawned, and before any output is produced.
	if sudoRe.MatchString(cmd) {
		return Result{}, &PrivilegeError{Command: cmd, NonInteractive: opts.NonInteractive}
	}
	return run(ctx, cmd, opts)
}

// run is the mechanism, with no policy: timeout, output cap, shell, Result.
// Run and RunAuthorized are the only two ways to reach it, and both are in this
// file, so there is exactly one implementation of the parts that are easy to
// get subtly wrong twice.
func run(ctx context.Context, cmd string, opts Options) (Result, error) {
	if strings.TrimSpace(cmd) == "" {
		return Result{}, ErrEmptyCommand
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	limit := opts.OutputLimit
	if limit <= 0 {
		limit = DefaultOutputLimit
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	shell := exec.CommandContext(runCtx, "sh", "-c", cmd)
	shell.Dir = opts.Dir
	shell.Env = opts.Env
	if shell.Env == nil {
		shell.Env = os.Environ()
	}

	// Bound the run two ways, because either alone leaves a hole. The group kill
	// is what makes the deadline mean anything for a command that forked (see
	// the package comment); WaitDelay is what bounds Wait when there is no
	// process group to kill, or when a child outlives SIGKILL.
	isolate(shell)
	shell.WaitDelay = waitDelay

	var stdout, stderr cappedBuffer
	stdout.limit = limit
	stderr.limit = limit
	shell.Stdout = &stdout
	shell.Stderr = &stderr

	if opts.StdinFile != nil {
		shell.Stdin = opts.StdinFile
	} else if opts.Stdin != "" {
		shell.Stdin = strings.NewReader(opts.Stdin)
	}

	started := time.Now()
	err := shell.Run()
	elapsed := time.Since(started)

	result := Result{
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		ExitCode: shell.ProcessState.ExitCode(),
		Duration: elapsed,
	}

	// A deadline kill surfaces as "signal: killed", which tells the user
	// nothing. Name the timeout instead: that is the actionable half.
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return result, fmt.Errorf("%w after %s: %s", ErrTimeout, formatDuration(timeout), cmd)
	}
	if err != nil {
		return result, fmt.Errorf("%w with exit code %d: %s", ErrFailed, result.ExitCode, cmd)
	}
	return result, nil
}

// waitDelay bounds Wait itself. It is deliberately longer than any timeout AES
// passes: it exists so that a child which ignores SIGKILL cannot hold the call
// open after the deadline, not to shorten a legitimate run. A version probe
// (VerifyTimeout, 15s) that is killed at its deadline therefore returns within
// roughly VerifyTimeout + waitDelay, and an install within DefaultTimeout +
// waitDelay.
const waitDelay = 2 * time.Second

// ShellQuote renders s as a single POSIX shell word.
//
// It existed as three byte-identical copies — in internal/sandbox,
// internal/envgen and internal/cli — and that is the shape every duplicate
// computation in this repo has taken: a quoting fix or a hardening applied to
// one copy silently leaves the other two generating differently-quoted shell
// that consumes the same env.sh and PATH values. Compute it once.
//
// The algorithm is the only one that has no edge case on POSIX sh: close the
// quote, emit an escaped quote, reopen. No character is interpreted, so a path
// containing a space, a newline, a backslash or `$(...)` survives intact.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// formatDuration renders a duration for an error message. Sub-second deadlines
// keep their precision, because rounding 200ms to "0s" would make the message
// useless.
func formatDuration(d time.Duration) string {
	if d < time.Second {
		return d.Round(time.Millisecond).String()
	}
	return d.Round(time.Second).String()
}

// cappedBuffer collects up to limit bytes and then discards the rest. Writes
// past the cap are reported as fully consumed rather than as an error: a real
// io.Writer returning an error here would give the child a SIGPIPE and turn a
// chatty command into a failed one.
type cappedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if remaining := c.limit - c.buf.Len(); remaining > 0 {
		if len(p) <= remaining {
			c.buf.Write(p)
		} else {
			c.buf.Write(p[:remaining])
			c.truncated = true
		}
	} else if len(p) > 0 {
		c.truncated = true
	}
	return len(p), nil
}

// String is the captured output, with a marker appended if anything was
// dropped, so a truncated capture never reads as a complete one.
func (c *cappedBuffer) String() string {
	if !c.truncated {
		return c.buf.String()
	}
	return c.buf.String() + truncationMarker
}

var _ io.Writer = (*cappedBuffer)(nil)
