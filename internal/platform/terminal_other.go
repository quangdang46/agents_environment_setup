//go:build !linux && !darwin

package platform

import "os"

// IsTerminal reports whether f is an interactive terminal. On
// platforms without a termios ioctl aes knows how to ask, the
// answer is no: refusing interactive flows (exit 2, or the
// non-interactive path) is safe, while guessing yes from
// ModeCharDevice is how /dev/null counted as a terminal (retest
// B-7).
func IsTerminal(f *os.File) bool {
	return false
}
