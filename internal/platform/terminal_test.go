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
// interactive flow breaks on real terminals too.
func TestIsTerminalAcceptsPty(t *testing.T) {
	t.Parallel()

	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("no /dev/ptmx on this machine: %v", err)
	}
	defer master.Close()
	if !IsTerminal(master) {
		t.Error("IsTerminal(/dev/ptmx) = false, want true")
	}
}
