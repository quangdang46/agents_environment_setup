//go:build !unix

package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// lockSetup is the non-unix fallback: an O_EXCL create stands in for
// flock. It cannot tell a live holder from a crashed one, so the wait
// is short and the error names the file for a human to remove.
func lockSetup(home string) (func(), error) {
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, fmt.Errorf("aes: create %s: %w", home, err)
	}
	path := filepath.Join(home, ".setup.lock")
	deadline := time.Now().Add(5 * time.Second)
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			f.Close()
			return func() { os.Remove(path) }, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("aes: another aes setup is already running (lock %s); wait for it to finish, then re-run", path)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
