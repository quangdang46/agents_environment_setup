//go:build !linux && !darwin

package cli

import (
	"os"
	"testing"
)

// openPtySlave: aes supports no terminals on this platform
// (platform.IsTerminal is false there), so there is no slave side
// to ask about.
func openPtySlave(t *testing.T) *os.File {
	t.Helper()
	t.Skip("no pty support on this platform")
	return nil
}
