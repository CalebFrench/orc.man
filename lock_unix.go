//go:build unix

package main

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// holdLock takes the kernel's advisory lock on an open lock file, or reports
// errLockHeld when somebody else holds it.
//
// flock is the mechanism precisely because the kernel forgets it the moment the
// holding process is gone — killed after `docker stop` ran out of patience, killed for
// its memory, or a container removed while its data dir stayed mounted. A lock file on
// its own cannot tell any of that from a running server.
//
// LOCK_EX follows the open file description and not the process, so two openDataDir
// calls in one process are two would-be servers as far as this is concerned — which is
// what makes the test that a second server refuses mean something.
func holdLock(f *os.File) error {
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return errLockHeld
		}
		return err
	}
	return nil
}

// abandonedLock opens an existing lock file and takes its advisory lock, which succeeds
// only when no running process holds it. The opened file — locked, and with the pid it
// wrote reported — comes back for the caller to rewrite with the lock in hand (see
// reclaimLock), never to remove: the descriptor is the claim, so the name has to go on
// pointing at the inode this flock is on or the next starter reads a file nobody holds.
// A concurrent starter therefore sees a held lock rather than a second abandoned one, and a
// lock somebody holds comes back as errLockHeld with the file left where it is.
//
// What this cannot see is a holder on another machine sharing the same volume: an
// advisory lock travels only as far as the filesystem lets it, and a data dir shared
// between hosts is a thing to stop doing rather than a thing to detect here. The pid in
// the file is what a human reads when that is the situation.
func abandonedLock(path string) (*os.File, string, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		return nil, "", fmt.Errorf("lock %s: %w", path, err)
	}
	pid := lockPID(f)
	if err := holdLock(f); err != nil {
		f.Close()
		if errors.Is(err, errLockHeld) {
			return nil, "", err
		}
		return nil, "", fmt.Errorf("lock %s: %w", path, err)
	}
	return f, pid, nil
}
