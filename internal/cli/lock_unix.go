//go:build unix

package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// lockSetup takes an exclusive flock on $AES_HOME/.setup.lock.
//
// flock is the right primitive here: the kernel releases it when the
// holder exits for any reason, including SIGKILL, so a crashed run
// never leaves a stale lock for the next one to trip over. The wait is
// bounded — a second setup that cannot start within a few seconds is
// told so, with the lock file named, rather than queueing silently
// behind a run that may take twenty minutes.
func lockSetup(home string) (func(), error) {
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, fmt.Errorf("aes: create %s: %w", home, err)
	}
	path := filepath.Join(home, ".setup.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("aes: open setup lock %s: %w", path, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, fmt.Errorf("aes: another aes setup is already running (lock %s); wait for it to finish, then re-run", path)
		}
		time.Sleep(100 * time.Millisecond)
	}
	return func() {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}
