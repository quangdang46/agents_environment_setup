package installer

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

// testRetrier builds a retrier with a zero schedule and a recorder that
// waits instead of sleeping. Each test gets its own: nothing here touches
// shared state, so parallel tests cannot race each other. The earlier
// version mutated package vars and the race detector caught it in CI.
func testRetrier() (*retrier, *[]time.Duration) {
	var slept []time.Duration
	r := &retrier{
		delays: []time.Duration{0, 0, 0},
		sleep: func(_ context.Context, d time.Duration) error {
			slept = append(slept, d)
			return nil
		},
	}
	return r, &slept
}

// createTempFile opens an empty file at path for the download tests. The
// destination must exist before download runs: it rewinds and rewrites
// rather than creating.
func createTempFile(t *testing.T, path string) (*os.File, error) {
	t.Helper()
	return os.Create(path)
}

func TestDownloadRetriesThenSucceeds(t *testing.T) {
	t.Parallel()
	r, slept := testRetrier()

	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if hits < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte("asset bytes"))
	}))
	defer srv.Close()

	dst := t.TempDir() + "/asset"
	f, err := createTempFile(t, dst)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer f.Close()

	if err := r.download(context.Background(), srv.Client(), srv.URL+"/asset", f, nil); err != nil {
		t.Fatalf("download = %v, want success after retries", err)
	}
	if hits != 3 {
		t.Errorf("hits = %d, want 3 (two failures, then success)", hits)
	}
	if len(*slept) == 0 {
		t.Error("no backoff was waited for between attempts")
	}
}

// A 404 is the same 404 in fifteen seconds. Retrying it only delays the
// answer, and the delay is what makes a user think aes hung.
func TestDownload404DoesNotRetry(t *testing.T) {
	t.Parallel()
	r, _ := testRetrier()

	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	f := t.TempDir() + "/asset"
	file, err := createTempFile(t, f)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer file.Close()

	err = r.download(context.Background(), srv.Client(), srv.URL+"/missing", file, nil)
	if err == nil {
		t.Fatal("error = nil, want a failure")
	}
	if hits != 1 {
		t.Errorf("hits = %d, want exactly 1 for a 404", hits)
	}
	var se *statusError
	if !errors.As(err, &se) || se.code != http.StatusNotFound {
		t.Errorf("error = %v, want a 404 statusError", err)
	}
}

// Retry-After tells us when the upstream is ready. The schedule's own delay
// is a guess; the header is not.
func TestDownloadHonoursRetryAfter(t *testing.T) {
	t.Parallel()
	r, slept := testRetrier()

	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if hits == 1 {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Write([]byte("ok"))
	}))
	defer srv.Close()

	file, err := createTempFile(t, t.TempDir()+"/asset")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer file.Close()

	if err := r.download(context.Background(), srv.Client(), srv.URL, file, nil); err != nil {
		t.Fatalf("download = %v", err)
	}
	if len(*slept) == 0 || (*slept)[0] != 7*time.Second {
		t.Errorf("slept = %v, want [7s] from Retry-After", *slept)
	}
}

// A checksum mismatch means the bytes are intact and the manifest is stale.
// Re-downloading fetches the same wrong bytes three times, which is why
// verifyChecksum sits outside the retry boundary — and this test is what
// keeps it there.
func TestChecksumMismatchIsFatal(t *testing.T) {
	t.Parallel()

	if retryable, _ := classifyDownloadErr(ErrChecksum, 0); retryable {
		t.Error("classifyDownloadErr(ErrChecksum) retryable = true, want false")
	}

	r, _ := testRetrier()
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Write([]byte("not what the manifest says"))
	}))
	defer srv.Close()

	file, err := createTempFile(t, t.TempDir()+"/asset")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer file.Close()
	if err := r.download(context.Background(), srv.Client(), srv.URL, file, nil); err != nil {
		t.Fatalf("download = %v", err)
	}
	hitsBeforeVerify := hits

	// The caller's checksum step runs once, after the download, and is not
	// part of the retried unit.
	if err := verifyChecksum(file.Name(), "00"); err == nil {
		t.Error("verifyChecksum = nil, want ErrChecksum for the wrong bytes")
	}
	if hits != hitsBeforeVerify {
		t.Errorf("hits grew from %d to %d across verify, want verify outside retry", hitsBeforeVerify, hits)
	}
}

// Retrying must not become "wait on a prompt nobody can answer": a cancelled
// context returns promptly rather than running out the schedule.
func TestRetryAbortsOnCancel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r := &retrier{
		delays: []time.Duration{0, 1 * time.Second},
		sleep: func(ctx context.Context, d time.Duration) error {
			return sleepContext(ctx, d)
		},
	}

	err := r.download(ctx, &http.Client{}, "http://127.0.0.1:1/asset", nil, nil)
	if err == nil {
		t.Fatal("error = nil, want a failure")
	}
}

func TestParseRetryAfter(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   string
		want time.Duration
	}{
		{in: "5", want: 5 * time.Second},
		{in: "", want: 0},
		{in: "0", want: 0},
		{in: "-3", want: 0},
		{in: "garbage", want: 0},
		{in: "Wed, 21 Oct 2015 07:28:00 GMT", want: 0},
		{in: "99999", want: maxRetryAfter},
	}
	for _, tc := range cases {
		if got := parseRetryAfter(tc.in); got != tc.want {
			t.Errorf("parseRetryAfter(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// Transport-level failures are retryable; that is the curl 6|7|28|35|52|56
// set in Go types. A verification failure is not: retrying is the wrong
// reflex when a certificate did not validate.
func TestClassifyTransportErrors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "dns", err: &net.DNSError{Err: "no such host"}, want: true},
		{name: "unexpected eof", err: io.ErrUnexpectedEOF, want: true},
		{name: "generic", err: errors.New("boom"), want: false},
		{name: "cancelled", err: context.Canceled, want: false},
		{name: "deadline", err: context.DeadlineExceeded, want: false},
		{name: "checksum", err: ErrChecksum, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, _ := classifyDownloadErr(tc.err, 0)
			if got != tc.want {
				t.Errorf("classifyDownloadErr(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// HTTP/2 stream resets match none of the typed transport checks, so a CDN
// resetting a stream mid-download read as fatal (M10). The spellings are
// Go's own: http2.StreamError renders "http2: stream error: stream ID n;
// INTERNAL_ERROR; received from peer", and a GOAWAY surfaces through the
// http2 transport error text.
func TestClassifyHTTP2StreamErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"stream internal error", errors.New("http2: stream error: stream ID 1; INTERNAL_ERROR; received from peer"), true},
		{"goaway", errors.New("http2: GOAWAY received"), true},
		{"wrapped stream error", errors.New("Get \"https://example.com/a\": http2: stream error"), true},
		{"stream error under a cancelled context stays fatal", context.Canceled, false},
		{"checksum stays fatal", ErrChecksum, false},
		{"unrelated text stays fatal", errors.New("boom"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got, _ := classifyDownloadErr(tc.err, 0); got != tc.want {
				t.Errorf("classifyDownloadErr(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
	// A status error must not be rescued by the string match: 404 is fatal
	// even though the classifier now reads error text.
	if got, _ := classifyDownloadErr(&statusError{code: http.StatusNotFound, status: "404 Not Found"}, http.StatusNotFound); got {
		t.Error("404 classified retryable after the http2 string match, want fatal")
	}
}

// IsTransient feeds the CLI's deferred pass. It must recognise ecosystem
// network failures and timeouts — the deferred pass is the retry a
// timed-out install can use, even though Install does not retry one in
// place — and still reject deterministic failures.
func TestIsTransientCoversEcosystemAndTimeouts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"npm network", errors.New("npm ERR! network socket hang up"), true},
		{"npm etimedout", errors.New("npm ERR! code ETIMEDOUT"), true},
		{"go spurious network", errors.New("spurious network error"), true},
		{"cargo download", errors.New("failed to download `serde`"), true},
		{"registry 503", errors.New("503 Service Unavailable"), true},
		{"apt lock", errors.New("could not get lock /var/lib/dpkg/lock"), true},
		{"exec timeout", errors.New("command timed out after 10m0s: npm install -g x"), true},
		{"timed out", errors.New("i/o timeout"), true},
		{"404 package", errors.New("npm ERR! 404 Not Found"), false},
		{"compile error", errors.New("error[E0308]: mismatched types"), false},
		// C-4: broken dpkg state is deterministic. The apt command
		// line carries DPkg::Lock::Timeout and the output carries
		// apt's internal error; neither makes it a network hiccup
		// a deferred retry can outwait.
		{"apt internal error", errors.New("command failed with exit code 100: env DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=120 install -y --reinstall golang-1.22-go\nE: Internal Error, No file name for golang-1.22-go:amd64"), false},
		{"dpkg reinst-required", errors.New("dpkg: dependency problems prevent configuration of golang-1.22-go: Package golang-1.22-src is not installed"), false},
		{"nil", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := IsTransient(tc.err); got != tc.want {
				t.Errorf("IsTransient(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// 5xx and 429 say "retry"; 4xx say "the answer will not change".
func TestClassifyStatusCodes(t *testing.T) {
	t.Parallel()
	retryable := []int{
		http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout,
	}
	for _, code := range retryable {
		if got, _ := classifyDownloadErr(&statusError{code: code, status: http.StatusText(code)}, code); !got {
			t.Errorf("status %d classified fatal, want retryable", code)
		}
	}

	fatal := []int{
		http.StatusBadRequest,
		http.StatusUnauthorized,
		http.StatusForbidden,
		http.StatusNotFound,
		http.StatusGone,
	}
	for _, code := range fatal {
		if got, _ := classifyDownloadErr(&statusError{code: code, status: http.StatusText(code)}, code); got {
			t.Errorf("status %d classified retryable, want fatal", code)
		}
	}
}

// A stalled attempt (server accepts, then never answers) must hit the
// per-attempt deadline and retry, not hang on a client with no timeout
// of its own — the tailscale keyring stall of issue #82. The parent
// context stays alive throughout: only the attempt's deadline fires.
func TestDownloadStalledAttemptTimesOutAndRetries(t *testing.T) {
	t.Parallel()
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		hits++
		if hits == 1 {
			<-req.Context().Done() // stall until the attempt deadline cancels us
			return
		}
		_, _ = w.Write([]byte("keyring-bytes"))
	}))
	defer srv.Close()

	r, _ := testRetrier()
	r.attemptTimeout = 100 * time.Millisecond
	f, err := createTempFile(t, t.TempDir()+"/keyring.gpg")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := r.download(context.Background(), srv.Client(), srv.URL+"/gpg", f, nil); err != nil {
		t.Fatalf("download after a stalled attempt: %v", err)
	}
	if hits != 2 {
		t.Errorf("server hit %d times, want 2 (stall, then retry)", hits)
	}
	// download leaves the offset at EOF; rewind before reading back.
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "keyring-bytes" {
		t.Errorf("downloaded %q, want the retry's body", got)
	}
}
