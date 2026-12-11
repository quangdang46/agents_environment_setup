package platform

import (
	"os"
	"path/filepath"
	"testing"
)

// /dev/null is a character device but not a terminal. The old
// ModeCharDevice check said otherwise, so `aes setup --yes
// </dev/null` ran instead of refusing with exit 2 (retest B-7).
func TestIsTerminalRejectsDevNullFilesAndPipes(t *testing.T) {
	t.Parallel()

	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open /dev/null: %v", err)
	}
	defer devNull.Close()
	if IsTerminal(devNull) {
		t.Error("IsTerminal(/dev/null) = true, want false")
	}

	regular, err := os.Create(filepath.Join(t.TempDir(), "file"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer regular.Close()
	if IsTerminal(regular) {
		t.Error("IsTerminal(regular file) = true, want false")
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	defer r.Close()
	defer w.Close()
	if IsTerminal(r) || IsTerminal(w) {
		t.Error("IsTerminal(pipe) = true, want false")
	}

	if IsTerminal(nil) {
		t.Error("IsTerminal(nil) = true, want false")
	}
}

// A pty slave is a terminal: the ioctl must say so, or every
// interactive flow breaks on real terminals too. The slave side
// is the one under test because it is the side production asks
// about (stdin, stdout, /dev/tty); the master side answers
// differently on darwin, where TIOCGETA fails on /dev/ptmx, and
// asserting on it tested the wrong end of the pair.
func TestIsTerminalAcceptsPty(t *testing.T) {
	t.Parallel()

	slave := openPtySlave(t)
	if !IsTerminal(slave) {
		t.Errorf("IsTerminal(pty slave %s) = false, want true", slave.Name())
	}
}
