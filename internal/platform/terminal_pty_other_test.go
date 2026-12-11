//go:build !linux && !darwin

package platform

import (
	"os"
	"testing"
)

// openPtySlave has no implementation off linux/darwin: aes
// supports neither platform's terminals there (IsTerminal
// answers false), so there is no pty contract to assert.
func openPtySlave(t *testing.T) *os.File {
	t.Helper()
	t.Skip("no pty helper on this platform")
	return nil
}
