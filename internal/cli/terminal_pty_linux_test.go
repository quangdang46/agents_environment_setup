//go:build linux

package cli

import (
	"fmt"
	"os"
	"syscall"
	"testing"
	"unsafe"
)

// openPtySlave opens a pty pair and returns the slave side — the
// side a process's stdin/stdout//dev/tty actually is. Mirrors the
// platform package's helper: the master side is not interchangeable
// (on darwin TIOCGETA fails on a master fd), and IsTerminal is only
// ever asked about slave-side files in production.
func openPtySlave(t *testing.T) *os.File {
	t.Helper()

	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("no /dev/ptmx on this machine: %v", err)
	}
	t.Cleanup(func() { master.Close() })

	var ptn uint
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(),
		uintptr(syscall.TIOCGPTN), uintptr(unsafe.Pointer(&ptn))); errno != 0 {
		t.Skipf("TIOCGPTN on /dev/ptmx: %v", errno)
	}
	unlock := 0
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(),
		uintptr(syscall.TIOCSPTLCK), uintptr(unsafe.Pointer(&unlock))); errno != 0 {
		t.Skipf("TIOCSPTLCK on /dev/ptmx: %v", errno)
	}

	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", ptn), os.O_RDWR, 0)
	if err != nil {
		t.Skipf("open pty slave /dev/pts/%d: %v", ptn, err)
	}
	t.Cleanup(func() { slave.Close() })
	return slave
}
