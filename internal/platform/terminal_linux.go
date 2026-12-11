//go:build linux

package platform

import (
	"os"
	"syscall"
	"unsafe"
)

// IsTerminal reports whether f is an interactive terminal, by asking
// the kernel: a TCGETS ioctl succeeds only on a tty. The previous
// check — ModeCharDevice — also matches /dev/null, so
// `aes setup --yes </dev/null` counted as interactive and ran
// instead of refusing with exit 2 (retest B-7). A character device
// is not a terminal; only the ioctl knows the difference.
func IsTerminal(f *os.File) bool {
	if f == nil {
		return false
	}
	var buf [128]byte
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(),
		uintptr(syscall.TCGETS), uintptr(unsafe.Pointer(&buf[0])))
	return errno == 0
}
