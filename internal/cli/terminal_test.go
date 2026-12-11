package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/quangdang46/agents_environment_setup/internal/platform"
)

// C-3 (retest round 2): the platform package learned to ask the
// kernel (TCGETS/TIOCGETA) whether a file is a terminal, but the
// CLI kept its own ModeCharDevice check — and App.tty(), the path
// --yes validation takes, called the CLI copy. /dev/null is a
// character device, so `aes setup --yes </dev/null` installed for
// real and exited 0 instead of refusing with exit 2. The CLI check
// now delegates; these tests pin the CLI surface, not just the
// platform one.
func TestCLIIsTerminalRejectsDevNullFilesAndPipes(t *testing.T) {
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()
	if IsTerminal(devNull) {
		t.Error("IsTerminal(/dev/null) = true, want false")
	}

	regular, err := os.Create(filepath.Join(t.TempDir(), "regular"))
	if err != nil {
		t.Fatal(err)
	}
	defer regular.Close()
	if IsTerminal(regular) {
		t.Error("IsTerminal(regular file) = true, want false")
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	if IsTerminal(r) || IsTerminal(w) {
		t.Error("IsTerminal(pipe) = true, want false")
	}
	if IsTerminal(nil) {
		t.Error("IsTerminal(nil) = true, want false")
	}

	// The CLI answer is the platform answer, file for file: a
	// second computation is how C-3 happened.
	for _, f := range []*os.File{devNull, regular, r, w} {
		if got, want := IsTerminal(f), platform.IsTerminal(f); got != want {
			t.Errorf("IsTerminal(%s) = %v, platform says %v", f.Name(), got, want)
		}
	}
}

func TestCLIIsTerminalAcceptsPtySlave(t *testing.T) {
	slave := openPtySlave(t)
	if !IsTerminal(slave) {
		t.Errorf("IsTerminal(pty slave %s) = false, want true", slave.Name())
	}
}

// The contract --yes exists for: with stdin on /dev/null the run is
// a usage error and installs nothing. The harness App carries an
// IsTTY seam; this test clears it so the real detection — os.Stdin
// swapped for /dev/null — is what answers.
func TestSetupYesWithDevNullStdinIsUsageError(t *testing.T) {
	// Not parallel: os.Stdin is process-global.
	h := newSetupHarness(t, toolSpec{name: "demo", category: "utility", isDefault: true})
	h.app.IsTTY = nil

	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()
	oldStdin := os.Stdin
	os.Stdin = devNull
	defer func() { os.Stdin = oldStdin }()

	if code := h.app.Run([]string{"setup", "--yes", "--only", "demo"}); code != ExitUsage {
		t.Fatalf("setup --yes </dev/null exit %d, want %d\n%s", code, ExitUsage, h.stderr.String())
	}
	if _, err := os.Stat(filepath.Join(h.binDir, "demo")); !os.IsNotExist(err) {
		t.Errorf("setup --yes </dev/null installed demo (stat err = %v); a usage error must not mutate", err)
	}
	if len(h.calls) != 0 {
		t.Errorf("installer ran %v on a usage error, want no calls", h.calls)
	}
}
