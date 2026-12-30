//go:build !unix

package main

import (
	"fmt"
	"os"
)

// holdLock is the non-unix answer: no advisory lock is taken, so the lock file alone
// is the lock — which is what it was before flock, including the part where a lock left
// by a killed process keeps the next server down until a human removes the file.
// Nothing in this repository's deployment runs here (the image is scratch on linux), so
// the alternative — a takeover with no kernel lock to prove the holder is gone — is not
// offered: it would delete a live server's lock.
func holdLock(f *os.File) error { return nil }

// abandonedLock refuses every existing lock here, for the reason above: with no way to
// ask the kernel whether the holder lives, an existing file has to be treated as a
// running server's.
func abandonedLock(path string) (*os.File, string, error) {
	return nil, "", fmt.Errorf("lock %s: %w", path, errLockHeld)
}
