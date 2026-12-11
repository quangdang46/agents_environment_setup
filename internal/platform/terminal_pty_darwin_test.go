//go:build darwin

package platform

import (
	"bytes"
	"os"
	"syscall"
	"testing"
	"unsafe"
)

// openPtySlave opens a pty pair and returns the slave side — the
// side a process's stdin/stdout//dev/tty actually is. The master
// side is not interchangeable: TIOCGETA fails on a darwin master
// fd, so a test that asks about /dev/ptmx asserts a property of
// the wrong end of the pair (and IsTerminal is only ever asked
// about slave-side files in production). The grant/unlock/name
// sequence is grantpt/unlockpt/ptsname spelled as ioctls, since
// the stdlib has no pty package and this test needs no new
// dependency to ask the kernel three questions.
func openPtySlave(t *testing.T) *os.File {
	t.Helper()

	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("no /dev/ptmx on this machine: %v", err)
	}
	t.Cleanup(func() { master.Close() })

	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(),
		uintptr(syscall.TIOCPTYGRANT), 0); errno != 0 {
		t.Skipf("TIOCPTYGRANT on /dev/ptmx: %v", errno)
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(),
		uintptr(syscall.TIOCPTYUNLK), 0); errno != 0 {
		t.Skipf("TIOCPTYUNLK on /dev/ptmx: %v", errno)
	}
	var name [128]byte
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(),
		uintptr(syscall.TIOCPTYGNAME), uintptr(unsafe.Pointer(&name[0]))); errno != 0 {
		t.Skipf("TIOCPTYGNAME on /dev/ptmx: %v", errno)
	}
	slaveName := string(name[:bytes.IndexByte(name[:], 0)])

	slave, err := os.OpenFile(slaveName, os.O_RDWR, 0)
	if err != nil {
		t.Skipf("open pty slave %s: %v", slaveName, err)
	}
	t.Cleanup(func() { slave.Close() })
	return slave
}
