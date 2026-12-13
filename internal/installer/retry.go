package installer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/quangdang46/agents_environment_setup/internal/exec"
)

// retrySchedule is the fixed retry schedule for transient download
// failures, mirroring acfs_curl_with_retry's (0 5 15): the first attempt
// runs immediately, then waits of 5 and 15 seconds. Fixed rather than
// exponential because the schedule is a property of the remote — a CDN or a
// rate limiter recovering — not of the retry count.
//
// It is a const-shaped value passed into retrier, not a package var: the
// earlier version was a var so tests could substitute a zero schedule, and
// two parallel tests writing it tripped the race detector. A schedule the
// tests can change without touching a shared variable is the same thing as
// a global without the sharing.
var retrySchedule = []time.Duration{0, 5 * time.Second, 15 * time.Second}

// sleepContext suspends a backoff wait, honouring cancellation.
func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// retrier carries a schedule and a sleeper so tests build their own without
// touching shared state. The zero value is not usable: NewRetrier fills in
// the production defaults for call sites, and tests name what they need.
//
// Retry never touches a privilege path by construction: the retried unit is
// http.Client.Do plus a body copy. There is no sudo, no Authorize, no
// exec.RunAuthorized in this file. Apt retries live in package.go and obey
// the same boundary from the other side: they repeat only a command whose
// privilege was already established (`sudo -n` or a validated batch), and
// a sudo refusal is classified out before any retry is considered, so a
// retry can never become a second prompt.
type retrier struct {
	delays []time.Duration
	sleep  func(ctx context.Context, d time.Duration) error
	// attemptTimeout bounds ONE attempt (connect through body copy),
	// 0 = unbounded. It exists for small fetches on a client with no
	// timeout of its own: http.DefaultClient never times out, so a
	// stalled keyring fetch (measured on the tailscale keyring during
	// the v0.3.0 public-path acceptance) hung the run instead of
	// failing into the retry schedule. A per-attempt deadline turns
	// that stall into a retryable failure; the parent context still
	// bounds the whole download and its cancellation stays fatal.
	attemptTimeout time.Duration
}

func newRetrier() retrier {
	return retrier{delays: retrySchedule, sleep: sleepContext}
}

// maxRetryAfter caps an upstream Retry-After header: a CDN may ask for
// minutes, and a run must not sleep longer than the schedule's budget
// already accounts for.
const maxRetryAfter = 300 * time.Second

// statusError carries the HTTP status of a completed response plus any
// Retry-After it served, which the retry classifier needs and a plain error
// loses. It exists only inside the retry decision: the text a user sees is
// produced from its fields and asserted on by existing tests.
type statusError struct {
	code   int
	status string
	// after is the parsed Retry-After, 0 when absent or unparsable.
	after time.Duration
}

func (e *statusError) Error() string { return "unexpected status " + e.status }

// doDownloadWithRetry GETs url and streams the response body into dst, which
// is rewound and truncated before every attempt so a partial first attempt
// cannot contaminate a later one.
//
// An attempt is retried only when it failed transiently; the first fatal
// error is returned immediately, wrapped once with the URL. A nil log
// disables the retry lines, and the log is written before the wait so a
// long backoff explains itself.
// doDownloadWithRetry is the production entry point: it runs the shared
// schedule with the shared sleeper. Tests that need a different schedule
// use retrier directly, which is the whole reason the type exists.
func doDownloadWithRetry(ctx context.Context, client *http.Client, url string, dst *os.File, log io.Writer) error {
	return newRetrier().download(ctx, client, url, dst, log)
}

func (r retrier) download(ctx context.Context, client *http.Client, url string, dst *os.File, log io.Writer) error {
	var lastErr error
	for i := range r.delays {
		if i > 0 {
			if err := r.sleep(ctx, r.delays[i]); err != nil {
				return fmt.Errorf("download %s: %w", url, err)
			}
		}

		attemptCtx := ctx
		cancel := context.CancelFunc(func() {})
		if r.attemptTimeout > 0 {
			attemptCtx, cancel = context.WithTimeout(ctx, r.attemptTimeout)
		}
		status, err := attemptDownload(attemptCtx, client, url, dst)
		stalled := attemptCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err

		retryable, after := r.classify(err, status)
		if stalled {
			// The attempt's own deadline fired while the run's context
			// is still alive: a stall, not a cancellation. classify
			// reads DeadlineExceeded as fatal because it cannot tell
			// the two apart; here we can.
			retryable, after = true, r.defaultDelay()
		}
		if !retryable || i == len(r.delays)-1 {
			break
		}

		// Retry-After carried on the status error wins when present: the
		// status alone says "retry", and the header says "not yet".
		if se, ok := lastErr.(*statusError); ok && se.after > 0 {
			after = se.after
		}
		logRetry(log, i+1, len(r.delays), err, after)
		if err := r.sleep(ctx, after); err != nil {
			return fmt.Errorf("download %s: %w", url, err)
		}
	}
	return fmt.Errorf("download %s: %w", url, lastErr)
}

// attemptDownload issues one request and streams the body to dst. It returns
// the HTTP status (0 when no response arrived) and the error, if any.
func attemptDownload(ctx context.Context, client *http.Client, url string, dst *os.File) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		// Drain a bounded amount so the connection can be reused, then report
		// the status as an error the classifier can read. The Retry-After
		// header is parsed now, while the response is still held; afterwards
		// the information is gone.
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return resp.StatusCode, &statusError{code: resp.StatusCode, status: resp.Status, after: parseRetryAfter(resp.Header.Get("Retry-After"))}
	}

	if err := rewind(dst); err != nil {
		return 0, err
	}
	// LimitReader's extra byte turns an over-large asset into a clean error
	// rather than a truncated file that would then fail checksum.
	written, err := io.Copy(dst, io.LimitReader(resp.Body, maxAssetBytes+1))
	if err != nil {
		return 0, err
	}
	if written > maxAssetBytes {
		return 0, fmt.Errorf("asset exceeds %d bytes", maxAssetBytes)
	}
	return 0, nil
}

// rewind puts the destination back at a known-empty state for a fresh
// attempt. Truncate alone moves the offset to the new end on some
// platforms, so the seek order matters.
func rewind(f *os.File) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("seek %s: %w", f.Name(), err)
	}
	if err := f.Truncate(0); err != nil {
		return fmt.Errorf("truncate %s: %w", f.Name(), err)
	}
	return nil
}

// classifyDownloadErr decides whether a failed attempt is worth repeating.
// Retryable is the curl set 6|7|28|35|52|56 expressed in Go types — DNS,
// connect, timeout, TLS handshake, empty reply — plus HTTP 429 and 5xx.
//
// Fatal is everything retrying cannot change: 4xx (a 404 is the same 404 in
// fifteen seconds), a cancelled or expired context, and anything that
// arrived intact but wrong. A TLS *verification* failure is fatal on purpose:
// retrying is the wrong reflex when a certificate did not validate, because
// the second answer may be the attacker's.
func classifyDownloadErr(err error, status int) (retryable bool, after time.Duration) {
	return newRetrier().classify(err, status)
}

func (r retrier) classify(err error, status int) (retryable bool, after time.Duration) {
	def := r.defaultDelay()
	if err == nil {
		return false, 0
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false, 0
	}
	if errors.Is(err, ErrChecksum) {
		return false, 0
	}

	// A completed response is the most specific signal available, so it is
	// consulted before the transport-level errors below.
	if se, ok := err.(*statusError); ok && se.code == status {
		switch {
		case se.code == http.StatusTooManyRequests || (se.code >= 500 && se.code <= 599):
			return true, def
		default:
			return false, 0
		}
	}

	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true, def
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return true, def
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ETIMEDOUT) {
		return true, def
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true, def
	}

	// HTTP/2 stream resets from a CDN. Go surfaces these as
	// http2.StreamError / http2.GoAwayError wrapped in *url.Error; they
	// match none of the typed checks above (not a net.Error timeout, not
	// a syscall errno), so a GitHub CDN resetting a stream mid-body read
	// as fatal and the download was never retried (M10). The string
	// match runs last, after the fatal context/checksum checks and the
	// typed checks, so it can only rescue errors nothing else claimed.
	// INTERNAL_ERROR and GOAWAY are the peer saying "this stream/connection
	// is over", which a fresh connection answers.
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{"http2", "stream error", "internal_error", "goaway"} {
		if strings.Contains(msg, needle) {
			return true, def
		}
	}

	// Unclassified, therefore fatal. An unknown error repeated three times is
	// three copies of the same wrong answer to show the user.
	return false, 0
}

func (r retrier) defaultDelay() time.Duration {
	if len(r.delays) > 1 {
		return r.delays[1]
	}
	return 0
}

// parseRetryAfter reads a Retry-After header as delta-seconds, capped at
// maxRetryAfter. Only the delta-seconds form is honoured: the HTTP-date form
// is legal but a CDN sending it is asking for a client to compare clocks,
// and the schedule's own delay is a better answer than a wrong clock.
// Absent, unparsable and negative values return 0, and the caller falls back
// to the schedule.
func parseRetryAfter(v string) time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || secs <= 0 {
		return 0
	}
	d := time.Duration(secs) * time.Second
	if d > maxRetryAfter {
		return maxRetryAfter
	}
	return d
}

// aptTransientNeedles are output fragments that mark an apt failure as
// worth repeating: the machine was busy or the network hiccuped, and
// neither fact is changed by the user running the same command by hand.
// The list is deliberately narrow — an unclassified failure repeated is
// just the same wrong answer three times.
var aptTransientNeedles = []string{
	"failed to fetch",
	"temporary failure resolving",
	"could not resolve",
	"connection timed out",
	"connection reset",
	"network is unreachable",
	"could not get lock",
	"unable to lock",
	"dpkg frontend lock",
	"hash sum mismatch",
	"502 bad gateway",
	"503 service unavailable",
	"429 too many",
	"connection refused",
	"i/o timeout",
}

// aptTransientOutput reports whether apt/dpkg output describes a
// transient failure.
func aptTransientOutput(out string) bool {
	lower := strings.ToLower(out)
	for _, n := range aptTransientNeedles {
		if strings.Contains(lower, n) {
			return true
		}
	}
	return false
}

// ecosystemTransientNeedles are output fragments that mark an ecosystem
// install failure (npm/go/cargo/uv) as a network hiccup rather than a
// property of the package. They are the spellings those tools actually
// emit: npm's ERR! network / ETIMEDOUT / ECONNRESET family, Go's
// "spurious network error" and dial errors, cargo's "failed to download"
// and "error sending request", uv's fetch failures, plus the bare HTTP
// statuses a registry answers when it is the thing having a bad minute.
//
// Deterministic failures match none of these on purpose: a 404 package,
// a compile error, a version conflict all read the same on retry, and
// repeating them only delays the answer.
var ecosystemTransientNeedles = []string{
	"network",
	"etimedout",
	"econnreset",
	"econnrefused",
	"enotfound",
	"eai_again",
	"socket hang up",
	"fetch failed",
	"i/o timeout",
	"connection reset",
	"connection refused",
	"temporary failure",
	"failed to fetch",
	"failed to download",
	"spurious network error",
	"error sending request",
	"unexpected eof",
	"tls handshake",
	"502",
	"503",
	"429",
	"no such host",
}

// ecosystemTransientOutput reports whether ecosystem install output
// describes a transient network failure.
func ecosystemTransientOutput(out string) bool {
	lower := strings.ToLower(out)
	for _, n := range ecosystemTransientNeedles {
		if strings.Contains(lower, n) {
			return true
		}
	}
	return false
}

// aptStateNeedles are fragments of apt/dpkg state failures: the
// package database itself is broken (reinst-required packages,
// half-configured state, apt's internal error over that state).
// They are deterministic — the same command against the same dpkg
// state fails identically — so no retry schedule fixes them; the
// dpkg repair does.
var aptStateNeedles = []string{
	"internal error",
	"no file name for",
	"reinst-required",
	"must be reinstalled",
	"in a mess",
	"dpkg: error",
	"dependency problems prevent configuration",
	"not fully installed",
	"was interrupted",
	"must manually run",
	"half-configured",
}

// AptStateOutput reports whether output describes broken apt/dpkg
// state rather than a transient failure. It is exported so the
// CLI's failure buckets classify with the same needles the retry
// layer uses: the retest's iHR failure was bucketed
// "network/download — likely transient" because its error text
// carried the apt command's own DPkg::Lock::Timeout option, and a
// bucket that sends the user to re-run against broken dpkg state
// is a wrong remedy wearing a label (retest C-4).
func AptStateOutput(out string) bool {
	lower := strings.ToLower(out)
	for _, n := range aptStateNeedles {
		if strings.Contains(lower, n) {
			return true
		}
	}
	return false
}

// IsTransient reports whether an install error looks transient — a lock
// held by another process, a network failure — and therefore worth one
// more attempt later in the run. The CLI's deferred pass uses it to
// decide what to retry after the first sweep.
//
// The ecosystem needles and the timeout spellings belong here even
// though Ecosystem.Install does not retry a timeout in place: the
// deferred pass is a later, fresh attempt after other tools have run,
// which is exactly the retry a timed-out install can use. Keeping the
// needles in one place means the in-place retry and the deferred pass
// cannot drift into disagreeing about what "transient" means.
func IsTransient(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	if AptStateOutput(s) {
		return false
	}
	if aptTransientOutput(s) || ecosystemTransientOutput(s) {
		return true
	}
	lower := strings.ToLower(s)
	return strings.Contains(lower, "timed out") || strings.Contains(lower, "command timed out")
}

// sudoRefusalNeedles are fragments of sudo's own refusal messages. They
// are matched against the combined output of a failed privileged
// command: sudo writes its diagnosis to stderr, and the command it
// refused never ran, so its output cannot contain these by accident.
var sudoRefusalNeedles = []string{
	"sudo: a password is required",
	"sudo: a terminal is required",
	"sudo: no tty present",
	"sudo: incorrect password",
	"sudo: 3 incorrect password attempts",
	"sudo: sorry, try again",
	"is not in the sudoers file",
	"is not allowed to execute",
	"sudo: you are not permitted",
}

// sudoRefused reports whether a failed privileged command failed
// because sudo refused, as opposed to the command itself failing. The
// distinction decides exit 5 versus exit 6: only a refusal is fixed by
// the user running the command by hand.
func sudoRefused(res exec.Result) bool {
	return sudoRefusedText(res.Stdout + "\n" + res.Stderr)
}

// sudoRefusedText is sudoRefused over raw output text. Callers check
// the error's text too: the runner's Result carries sudo's stderr,
// but an error that already wrapped that output is the same evidence.
func sudoRefusedText(out string) bool {
	lower := strings.ToLower(out)
	for _, n := range sudoRefusalNeedles {
		if strings.Contains(lower, n) {
			return true
		}
	}
	return false
}

// logRetry records one retried attempt. It is deliberately quiet on success:
// the line exists so a slow run explains why it is still going.
func logRetry(log io.Writer, attempt, total int, err error, after time.Duration) {
	if log == nil {
		return
	}
	fmt.Fprintf(log, "    → attempt %d/%d failed (%v), retrying in %s\n", attempt, total, err, after.Round(time.Second))
}
