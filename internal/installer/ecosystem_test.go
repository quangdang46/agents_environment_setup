package installer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/quangdang46/agents_environment_setup/internal/exec"
	"github.com/quangdang46/agents_environment_setup/internal/manifest"
	"github.com/quangdang46/agents_environment_setup/internal/platform"
)

// echoRunner records invocations and returns a canned result. Nothing in
// this file actually installs anything.
type echoRunner struct {
	calls  []string
	stdout string
	err    error
}

func (r *echoRunner) run(_ context.Context, cmd string) (exec.Result, error) {
	r.calls = append(r.calls, cmd)
	return exec.Result{Stdout: r.stdout, ExitCode: 0}, r.err
}

// presentHost reports every binary as present; absentHost reports none.
func presentHost() *platform.Host {
	return &platform.Host{OS: platform.OSLinux, Arch: platform.ArchAMD64}
}
func absentHost() *platform.Host {
	// Has() is a real LookPath, so an empty string is the way to make a
	// binary "absent" without touching the filesystem: a name that cannot
	// resolve. The tests that need absence install a Host whose PATH is
	// emptied via PATH="" in the environment.
	return &platform.Host{OS: platform.OSLinux, Arch: platform.ArchAMD64}
}

func ecoAction(t *testing.T, coord string) Action {
	t.Helper()
	target := manifest.Target{Strategy: manifest.StrategyGo, GoPackage: coord}
	switch {
	case strings.HasPrefix(coord, "npm:"):
		target = manifest.Target{Strategy: manifest.StrategyNPM, NPMPackage: strings.TrimPrefix(coord, "npm:")}
	case strings.HasPrefix(coord, "cargo:"):
		target = manifest.Target{Strategy: manifest.StrategyCargo, CargoName: strings.TrimPrefix(coord, "cargo:")}
	case strings.HasPrefix(coord, "uv:"):
		target = manifest.Target{Strategy: manifest.StrategyUV, UVPackage: strings.TrimPrefix(coord, "uv:")}
	}
	return Action{Tool: "demo", Target: target, Host: presentHost()}
}

// TestEcosystemCommandLine pins the exact command each ecosystem renders.
// These are assertions about a string, which is the whole contract of a thin
// adapter: AES picks the coordinate, the ecosystem does the work.
func TestEcosystemCommandLine(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		build func() *Ecosystem
		coord string
		tool  string
		want  string
	}{
		{
			name:  "go",
			build: NewGoInstaller,
			coord: "github.com/x/y/cmd/z@v1.2.3",
			tool:  "go",
			want:  "go install github.com/x/y/cmd/z@v1.2.3",
		},
		{
			name:  "npm",
			build: func() *Ecosystem { return NewNPMInstaller("/home/test/.aes") },
			coord: "npm:some-cli@2.0.0",
			tool:  "npm",
			// The prefix is AES's own: a bare `npm install -g` writes
			// into npm's global prefix (/usr on a distro node), which
			// an unprivileged user cannot write — retest B-3.
			want: "env NPM_CONFIG_PREFIX='/home/test/.aes' npm install -g some-cli@2.0.0",
		},
		{
			name:  "cargo",
			build: NewCargoInstaller,
			coord: "cargo:ripgrep@14.1.1",
			tool:  "cargo",
			// The version becomes a flag: `cargo install t@v1` is only
			// supported by recent cargo, while --version works everywhere.
			want: "cargo install ripgrep --version 14.1.1",
		},
		{
			name:  "uv",
			build: NewUVInstaller,
			coord: "uv:ruff@0.5.0",
			tool:  "uv",
			want:  "uv tool install ruff@0.5.0",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			e := tc.build()
			e.Host = presentHost()
			// The gate reads the runner's real PATH, so a machine without uv
			// fails a test that is about command construction. The subject
			// here is the constructed command, not the runner, so the gate
			// is pinned present exactly like the runner is pinned to echo.
			e.HasToolchain = func(string) bool { return true }
			rec := &echoRunner{}
			e.Run = rec.run

			a := ecoAction(t, tc.coord)
			a.Tool = "demo"
			if err := e.Install(context.Background(), a); err != nil {
				t.Fatalf("Install: %v", err)
			}
			if len(rec.calls) != 1 || rec.calls[0] != tc.want {
				t.Errorf("ran %v, want exactly [%q]", rec.calls, tc.want)
			}
		})
	}
}

// TestEcosystemRequiresToolchain pins the gating: no toolchain, no run. The
// error must name the toolchain so the catalog can declare it as a
// dependency — the installer deliberately does not go looking for one.
func TestEcosystemRequiresToolchain(t *testing.T) {

	for _, tc := range []struct {
		name  string
		build func() *Ecosystem
		coord string
		tool  string
	}{
		{"go", NewGoInstaller, "github.com/x/y@v1.0.0", "go"},
		{"npm", func() *Ecosystem { return NewNPMInstaller("/home/test/.aes") }, "npm:cli@1.0.0", "npm"},
		{"cargo", NewCargoInstaller, "cargo:crate@1.0.0", "cargo"},
		{"uv", NewUVInstaller, "uv:tool@1.0.0", "uv"},
	} {
		t.Run(tc.name, func(t *testing.T) {

			// An empty PATH makes every toolchain unresolvable, so the gate
			// is exercised without depending on what this machine has.
			t.Setenv("PATH", "")

			e := tc.build()
			e.Host = &platform.Host{OS: platform.OSLinux, Arch: platform.ArchAMD64}
			rec := &echoRunner{}
			e.Run = rec.run

			err := e.Install(context.Background(), ecoAction(t, tc.coord))
			if err == nil {
				t.Fatal("expected an error when the toolchain is absent")
			}
			if !strings.Contains(err.Error(), tc.tool) {
				t.Errorf("error %q does not name the missing toolchain %q", err, tc.tool)
			}
			// The remedy is re-running setup for the toolchain, not
			// declaring a dependency the catalog already declares: the
			// measured failure was the toolchain tool failing earlier in
			// the run, and the old wording sent the user to edit a
			// correct manifest (log 30).
			if strings.Contains(err.Error(), "declare") {
				t.Errorf("error %q still tells the user to declare a dependency", err)
			}
			// The remedy names the catalog tool that provides the
			// toolchain binary: cargo ships as the `rust` tool, so
			// `aes setup cargo` would name a tool that does not exist.
			remedyTool := tc.tool
			if remedyTool == "cargo" {
				remedyTool = "rust"
			}
			if want := "aes setup " + remedyTool; !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not offer the remedy %q", err, want)
			}
			if !strings.Contains(err.Error(), "did not produce a usable binary") {
				t.Errorf("error %q does not say the toolchain produced no usable binary", err)
			}
			if len(rec.calls) != 0 {
				t.Errorf("ran %v without the toolchain present", rec.calls)
			}
		})
	}
}

// TestEcosystemDestination feeds envgen. A go tool that installed into
// ~/go/bin is installed and not runnable unless that directory reaches PATH.
func TestEcosystemDestination(t *testing.T) {

	home := t.TempDir()
	t.Setenv("HOME", home)

	t.Run("go honours GOBIN", func(t *testing.T) {
		t.Setenv("GOBIN", filepath.Join(home, "custom-gobin"))
		if got, want := GoBinDir(), filepath.Join(home, "custom-gobin"); got != want {
			t.Errorf("GoBinDir() = %q, want %q", got, want)
		}
	})

	t.Run("go falls back to GOPATH then home", func(t *testing.T) {
		os.Unsetenv("GOBIN")
		t.Setenv("GOPATH", filepath.Join(home, "gopath"))
		if got, want := GoBinDir(), filepath.Join(home, "gopath", "bin"); got != want {
			t.Errorf("GoBinDir() = %q, want %q", got, want)
		}
		os.Unsetenv("GOPATH")
		if got, want := GoBinDir(), filepath.Join(home, "go", "bin"); got != want {
			t.Errorf("GoBinDir() = %q, want %q", got, want)
		}
	})

	t.Run("cargo honours CARGO_HOME", func(t *testing.T) {
		t.Setenv("CARGO_HOME", filepath.Join(home, "cargo-home"))
		if got, want := CargoBinDir(), filepath.Join(home, "cargo-home", "bin"); got != want {
			t.Errorf("CargoBinDir() = %q, want %q", got, want)
		}
		os.Unsetenv("CARGO_HOME")
		if got, want := CargoBinDir(), filepath.Join(home, ".cargo", "bin"); got != want {
			t.Errorf("CargoBinDir() = %q, want %q", got, want)
		}
	})

	t.Run("uv honours UV_TOOL_BIN_DIR", func(t *testing.T) {
		t.Setenv("UV_TOOL_BIN_DIR", filepath.Join(home, "uvbin"))
		if got, want := UVBinDir(), filepath.Join(home, "uvbin"); got != want {
			t.Errorf("UVBinDir() = %q, want %q", got, want)
		}
		os.Unsetenv("UV_TOOL_BIN_DIR")
		if got, want := UVBinDir(), filepath.Join(home, ".local", "bin"); got != want {
			t.Errorf("UVBinDir() = %q, want %q", got, want)
		}
	})
}

// npm installs into the AES-owned prefix, never into npm's global
// prefix. A bare `npm install -g` on a distro node writes under
// /usr/lib/node_modules, which an unprivileged user cannot write:
// every npm tool failed with EACCES on a clean machine (retest B-3).
// The fake runner stands in for that unwritable /usr: it refuses any
// command that does not carry the AES prefix, and installs into the
// prefix when it does.
func TestNPMInstallsIntoAESPrefix(t *testing.T) {
	t.Parallel()

	prefix := t.TempDir()
	inst := NewNPMInstaller(prefix)
	inst.Host = presentHost()
	inst.Run = func(_ context.Context, cmd string) (exec.Result, error) {
		if !strings.Contains(cmd, "NPM_CONFIG_PREFIX="+exec.ShellQuote(prefix)) {
			return exec.Result{ExitCode: 243}, errors.New("npm error EACCES: permission denied, mkdir '/usr/lib/node_modules/wrangler'")
		}
		bin := filepath.Join(prefix, "bin")
		if err := os.MkdirAll(bin, 0o755); err != nil {
			return exec.Result{}, err
		}
		if err := os.WriteFile(filepath.Join(bin, "wrangler"), []byte("#!/bin/sh\n"), 0o755); err != nil {
			return exec.Result{}, err
		}
		return exec.Result{ExitCode: 0}, nil
	}

	if err := inst.Install(context.Background(), ecoAction(t, "npm:wrangler@4.172.1")); err != nil {
		t.Fatalf("Install into the AES prefix: %v", err)
	}
	if _, err := os.Stat(filepath.Join(prefix, "bin", "wrangler")); err != nil {
		t.Errorf("the binary did not land in the AES prefix bin: %v", err)
	}
	dest := inst.Destination(context.Background())
	if want := filepath.Join(prefix, "bin"); dest != want {
		t.Errorf("Destination() = %q, want %q (the prefix bin env.sh already puts on PATH)", dest, want)
	}
}

// Without an AES prefix the npm strategy refuses rather than falling
// back to npm's global prefix: the fallback is the EACCES bug.
func TestNPMWithoutPrefixRefuses(t *testing.T) {
	t.Parallel()

	inst := NewNPMInstaller("")
	inst.Host = presentHost()
	ran := false
	inst.Run = func(context.Context, string) (exec.Result, error) {
		ran = true
		return exec.Result{}, nil
	}
	if err := inst.Install(context.Background(), ecoAction(t, "npm:wrangler@4.172.1")); err == nil {
		t.Fatal("npm installed with no AES prefix")
	}
	if ran {
		t.Error("the install command ran despite the missing prefix")
	}
}

// TestRegistryDestinationFor is the seam envgen consumes.
func TestRegistryDestinationFor(t *testing.T) {

	home := t.TempDir()
	t.Setenv("HOME", home)
	os.Unsetenv("GOBIN")
	os.Unsetenv("GOPATH")

	r := NewRegistry(t.TempDir())
	ctx := context.Background()

	t.Run("go reports its bin directory", func(t *testing.T) {
		got, ok := r.DestinationFor(ctx, manifest.StrategyGo)
		if !ok {
			t.Fatal("go should contribute a destination")
		}
		if want := filepath.Join(home, "go", "bin"); got != want {
			t.Errorf("DestinationFor(go) = %q, want %q", got, want)
		}
	})

	t.Run("package managers contribute nothing", func(t *testing.T) {
		// brew and apt already put their binaries on PATH.
		if got, ok := r.DestinationFor(ctx, manifest.StrategyPackage); ok {
			t.Errorf("DestinationFor(package) = %q, want no destination", got)
		}
	})

	t.Run("an unknown strategy contributes nothing", func(t *testing.T) {
		if got, ok := r.DestinationFor(ctx, "nope"); ok {
			t.Errorf("DestinationFor(nope) = %q, want no destination", got)
		}
	})
}

func TestEcosystemRejectsUnpinnedCoordinate(t *testing.T) {
	t.Parallel()

	// manifest rejects an unpinned coordinate at load, so reaching this means
	// the Target was hand-built. The installer must not paper over it.
	e := NewGoInstaller()
	e.Host = presentHost()
	rec := &echoRunner{}
	e.Run = rec.run

	a := Action{
		Tool:   "demo",
		Target: manifest.Target{Strategy: manifest.StrategyGo, GoPackage: "github.com/x/y"},
		Host:   presentHost(),
	}
	err := e.Install(context.Background(), a)
	if err == nil {
		t.Fatal("expected an error for an unpinned coordinate")
	}
	if len(rec.calls) != 0 {
		t.Errorf("ran %v for an unpinned coordinate", rec.calls)
	}
}

func TestEcosystemSurfacesRunnerFailure(t *testing.T) {
	t.Parallel()

	e := NewGoInstaller()
	e.Host = presentHost()
	boom := errors.New("network unreachable")
	e.Run = (&echoRunner{err: boom}).run
	// "network" is transient, so Install retries; the zero schedule keeps
	// the assertion about the surfaced error, not the wall clock.
	e.retry = &retrier{delays: []time.Duration{0, 0, 0}, sleep: func(context.Context, time.Duration) error { return nil }}

	// The ecosystem's own error must reach the user: a failed install that
	// swallows "network unreachable" is useless.
	err := e.Install(context.Background(), ecoAction(t, "github.com/x/y@v1.0.0"))
	if !errors.Is(err, boom) {
		t.Errorf("error = %v, want the runner's error to be surfaced", err)
	}
}

// M10: a transient network failure is retried in place; a deterministic
// one is not. Before this, one registry hiccup failed the tool and the
// only remedy was re-running the whole setup.
func TestEcosystemRetriesTransientNetworkFailure(t *testing.T) {
	t.Parallel()

	zeroRetry := func(e *Ecosystem) {
		e.retry = &retrier{delays: []time.Duration{0, 0, 0}, sleep: func(context.Context, time.Duration) error { return nil }}
	}

	t.Run("network fails twice then succeeds", func(t *testing.T) {
		t.Parallel()
		e := NewNPMInstaller("/home/test/.aes")
		e.Host = presentHost()
		e.HasToolchain = func(string) bool { return true }
		zeroRetry(e)
		calls := 0
		e.Run = func(context.Context, string) (exec.Result, error) {
			calls++
			if calls < 3 {
				return exec.Result{Stderr: "npm ERR! network socket hang up", ExitCode: 1},
					errors.New("command failed with exit code 1")
			}
			return exec.Result{ExitCode: 0}, nil
		}
		if err := e.Install(context.Background(), ecoAction(t, "npm:cli@1.0.0")); err != nil {
			t.Fatalf("Install = %v, want success after retries", err)
		}
		if calls != 3 {
			t.Errorf("ran %d times, want 3 (two transient failures, then success)", calls)
		}
	})

	t.Run("404 package is not retried", func(t *testing.T) {
		t.Parallel()
		e := NewNPMInstaller("/home/test/.aes")
		e.Host = presentHost()
		e.HasToolchain = func(string) bool { return true }
		zeroRetry(e)
		calls := 0
		e.Run = func(context.Context, string) (exec.Result, error) {
			calls++
			return exec.Result{Stderr: "npm ERR! 404 Not Found - GET https://registry.npmjs.org/nope", ExitCode: 1},
				errors.New("command failed with exit code 1")
		}
		if err := e.Install(context.Background(), ecoAction(t, "npm:nope@1.0.0")); err == nil {
			t.Fatal("Install = nil, want the 404 to surface")
		}
		if calls != 1 {
			t.Errorf("ran %d times, want exactly 1: a 404 is the same 404 on retry", calls)
		}
	})

	t.Run("compile error is not retried", func(t *testing.T) {
		t.Parallel()
		e := NewCargoInstaller()
		e.Host = presentHost()
		e.HasToolchain = func(string) bool { return true }
		zeroRetry(e)
		calls := 0
		e.Run = func(context.Context, string) (exec.Result, error) {
			calls++
			return exec.Result{Stderr: "error[E0308]: mismatched types", ExitCode: 101},
				errors.New("command failed with exit code 101")
		}
		if err := e.Install(context.Background(), ecoAction(t, "cargo:crate@1.0.0")); err == nil {
			t.Fatal("Install = nil, want the compile error to surface")
		}
		if calls != 1 {
			t.Errorf("ran %d times, want exactly 1 for a deterministic failure", calls)
		}
	})

	t.Run("timeout is not retried in place", func(t *testing.T) {
		t.Parallel()
		e := NewGoInstaller()
		e.Host = presentHost()
		e.HasToolchain = func(string) bool { return true }
		zeroRetry(e)
		calls := 0
		e.Run = func(context.Context, string) (exec.Result, error) {
			calls++
			return exec.Result{}, exec.ErrTimeout
		}
		if err := e.Install(context.Background(), ecoAction(t, "github.com/x/y@v1.0.0")); !errors.Is(err, exec.ErrTimeout) {
			t.Fatalf("Install = %v, want ErrTimeout surfaced", err)
		}
		if calls != 1 {
			t.Errorf("ran %d times, want exactly 1: the deferred pass owns timeout retries", calls)
		}
	})

	t.Run("transient failure exhausts the schedule and surfaces", func(t *testing.T) {
		t.Parallel()
		e := NewUVInstaller()
		e.Host = presentHost()
		e.HasToolchain = func(string) bool { return true }
		zeroRetry(e)
		calls := 0
		e.Run = func(context.Context, string) (exec.Result, error) {
			calls++
			return exec.Result{Stderr: "error sending request: connection reset", ExitCode: 1},
				errors.New("command failed with exit code 1")
		}
		err := e.Install(context.Background(), ecoAction(t, "uv:tool@1.0.0"))
		if err == nil {
			t.Fatal("Install = nil, want the transient failure to surface after the schedule")
		}
		if calls != 3 {
			t.Errorf("ran %d times, want 3 (the schedule's attempts)", calls)
		}
		if !strings.Contains(err.Error(), "connection reset") {
			t.Errorf("error %q lost the captured tail", err)
		}
	})
}

// M8: an empty destination answer must not be cached. Setup asks for
// destinations before the toolchain exists — npm is installed by the same
// run that later needs npm's bin dir on PATH. The sync.Once cache made
// the first empty answer permanent, so the run could install npm, then
// verify npm tools as missing for want of a directory it had asked about
// too early and never asked again.
func TestDestinationDoesNotCacheEmptyOrFailedProbe(t *testing.T) {
	t.Parallel()

	t.Run("error then success", func(t *testing.T) {
		t.Parallel()
		calls := 0
		e := NewEcosystem("npm", "npm", func(string) string { return "" },
			func(context.Context) (string, error) {
				calls++
				if calls == 1 {
					return "", errors.New("npm: command not found")
				}
				return "/opt/npm/bin", nil
			})
		if got := e.Destination(context.Background()); got != "" {
			t.Errorf("first Destination = %q, want \"\" while npm is absent", got)
		}
		if got := e.Destination(context.Background()); got != "/opt/npm/bin" {
			t.Errorf("second Destination = %q, want /opt/npm/bin — the empty first answer was cached", got)
		}
		if got := e.Destination(context.Background()); got != "/opt/npm/bin" {
			t.Errorf("third Destination = %q, want the cached /opt/npm/bin", got)
		}
		if calls != 2 {
			t.Errorf("binDir probed %d times, want 2 (fail, succeed, then cached)", calls)
		}
	})

	t.Run("empty then success", func(t *testing.T) {
		t.Parallel()
		calls := 0
		e := NewEcosystem("npm", "npm", func(string) string { return "" },
			func(context.Context) (string, error) {
				calls++
				if calls == 1 {
					return "", nil // NPMBinDir's shape when the probe fails
				}
				return "/opt/npm/bin", nil
			})
		if got := e.Destination(context.Background()); got != "" {
			t.Errorf("first Destination = %q, want \"\"", got)
		}
		if got := e.Destination(context.Background()); got != "/opt/npm/bin" {
			t.Errorf("second Destination = %q, want /opt/npm/bin — an empty nil-error answer was cached", got)
		}
		if calls != 2 {
			t.Errorf("binDir probed %d times, want 2", calls)
		}
	})

	t.Run("concurrent callers share one resolved answer", func(t *testing.T) {
		t.Parallel()
		e := NewEcosystem("go", "go", func(string) string { return "" },
			func(context.Context) (string, error) { return "/opt/go/bin", nil })
		done := make(chan string, 8)
		for range 8 {
			go func() { done <- e.Destination(context.Background()) }()
		}
		for range 8 {
			if got := <-done; got != "/opt/go/bin" {
				t.Errorf("concurrent Destination = %q, want /opt/go/bin", got)
			}
		}
	})
}

// destinationFor reports ok=false for an unresolvable destination, not
// ("", true): callers add the directory to PATH, and an empty PATH entry
// means the current directory to a shell.
func TestDestinationForEmptyIsNotOK(t *testing.T) {
	t.Parallel()

	empty := NewEcosystem("npm", "npm", func(string) string { return "" },
		func(context.Context) (string, error) { return "", nil })
	if dir, ok := destinationFor(context.Background(), empty); ok || dir != "" {
		t.Errorf("destinationFor(empty) = (%q, %v), want (\"\", false)", dir, ok)
	}

	full := NewEcosystem("go", "go", func(string) string { return "" },
		func(context.Context) (string, error) { return "/opt/go/bin", nil })
	if dir, ok := destinationFor(context.Background(), full); !ok || dir != "/opt/go/bin" {
		t.Errorf("destinationFor(full) = (%q, %v), want (/opt/go/bin, true)", dir, ok)
	}
}

// The npm destination needs no probe: the prefix is AES's own, so
// Destination answers from the prefix alone and cannot stall on a
// hung npm the way the old `npm prefix -g` query could.
func TestNPMDestinationNeedsNoProbe(t *testing.T) {
	t.Parallel()

	inst := NewNPMInstaller("/home/test/.aes")
	inst.Run = func(context.Context, string) (exec.Result, error) {
		select {} // a hung npm must not matter: nothing may run it
	}
	dest := inst.Destination(context.Background())
	if want := filepath.Join("/home/test/.aes", "bin"); dest != want {
		t.Errorf("Destination() = %q, want %q", dest, want)
	}
}
