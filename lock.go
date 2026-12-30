package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// lockName is the file inside data_dir whose existence means another orc.man
// already has that data dir open. Conversations are append-only logs, so two
// servers writing the same directory is corruption, not a feature.
const lockName = "orc.man.lock"

// errLockHeld is "another running process has this lock right now", as opposed to
// every other way a lock file disappoints: openDataDir turns it into the refusal that
// names the pid, and leaves the file where it is.
var errLockHeld = errors.New("the data dir lock is held by a running process")

// openDataDir creates the data dir 0700 when it is not there and takes the lock
// in it, returning the resolved absolute path it opened and a func that removes
// the lock on clean exit.
//
// A second server on the same data dir refuses to start: the error names the pid
// recorded in the lock rather than this process quietly working on the same
// conversations. What makes it a refusal is the advisory lock the holder still has on
// the file — see holdLock — and not the file's existence, because the file outlives
// the process that wrote it. A container killed after `docker stop`'s ten seconds, an
// OOM kill, a host that rebooted under a mounted data dir all leave the name behind
// with nobody holding it, and the server that then refuses to start is a restart
// waiting for a human to notice a file and remove it. So: a lock somebody holds is a
// refusal, and a lock nobody holds is taken over, loudly, in the log.
//
// The directory is resolved before the lock is taken, because the lock guards a
// directory and not a spelling of it: a symlinked data dir, or a volume mounted
// twice, is one directory and must be one lock. EvalSymlinks leaves a relative path
// relative, so the path is made absolute first and resolved second.
func openDataDir(dir string) (string, func(), error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nothing, fmt.Errorf("data dir %s: %w", dir, err)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", nothing, fmt.Errorf("data dir %s: %w", dir, err)
	}
	opened, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", nothing, fmt.Errorf("data dir %s: %w", dir, err)
	}
	path := filepath.Join(opened, lockName)

	f, abandonedPID, err := takeLock(path)
	if err != nil {
		if errors.Is(err, errLockHeld) {
			return "", nothing, fmt.Errorf(
				"data dir %s is already open: lock %s holds pid %s; if no running orc.man has this "+
					"data dir, remove the lock file",
				opened, path, lockPIDOf(path))
		}
		return "", nothing, err
	}
	if abandonedPID != "" {
		// The line that answers "why did the new container come up when the old one left a
		// lock behind", and the only place a takeover is recorded at all. Without it a
		// reader of `docker logs` cannot tell a lock the previous server released from one
		// this server took off a killed one's file. The pid names the previous holder when
		// the file was left whole enough to say, and is "unknown" when it was not — the
		// same word the refusal uses for the same half-written file.
		log.Printf("orc.man took over data dir lock %s, left behind by pid %s", path, abandonedPID)
	}

	var once sync.Once
	release := func() {
		once.Do(func() {
			// Remove the name, then let the descriptor go. The order is what makes a clean
			// exit invisible: a server starting after this finds no file at all, and one
			// that was waiting on the flock is waiting on an inode nothing will write to.
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				log.Printf("remove lock %s: %v", path, err)
			}
			if err := f.Close(); err != nil {
				log.Printf("close lock %s: %v", path, err)
			}
		})
	}
	return opened, release, nil
}

// takeLock takes the lock at path, and reports the pid found in a lock it had to take over:
// empty in the ordinary case, where there was no file to take over, and "unknown" when the
// file was there but died mid-write before naming anyone.
//
// A takeover rewrites the pid into the file whose advisory lock it just won, and never
// removes the name. That ordering is what keeps two starters out of one data dir: the lock
// is the advisory lock on an inode, so a takeover that deleted the name and created a fresh
// file would be holding a flock behind a name that no longer leads to it, and a starter
// arriving in that moment — one that opened the old file, found nothing holding it and is on
// its way to locking it — finds the fresh file unheld, and serves. Two of them, each sure it
// is alone, writing the same append-only logs. One name, one inode, one flock: rewriting is
// the only ordering in which the three cannot come apart.
//
// The name can also be gone by the time it is looked for, and that is not an answer to hand
// back. A holder that is exiting removes the name in exactly the moment between this start's
// create — which found a file, so somebody has this data dir — and its open — which found
// nothing. Both were true of one path, microseconds apart, and the reply to a name that is not
// there is to create it, so the attempt is gone back to, a bounded number of times. The
// alternative is a start that exits saying `lock /data/orc.man.lock: open
// /data/orc.man.lock: no such file or directory`: no pid, none of the held lock's advice, and
// nothing to act on except starting again — which is what starting again would have done by
// itself. A name that keeps vanishing, past the retries, is a data dir being pulled out from
// under the server, and the plain error is the honest one for that.
func takeLock(path string) (*os.File, string, error) {
	for attempt := 0; ; attempt++ {
		f, err := createLock(path)
		if err == nil {
			return f, "", nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, "", fmt.Errorf("lock %s: %w", path, err)
		}

		// The file exists, which is not the same as someone having it.
		claimed, pid, err := abandonedLock(path)
		if err == nil {
			// From here the advisory lock is ours, so everything done below is done with nobody
			// else able to be inside this inode: rewriting its contents and its mode cannot step
			// on a running server, and cannot be stepped on by one arriving now.
			if err := reclaimLock(claimed); err != nil {
				claimed.Close()
				return nil, "", fmt.Errorf("lock %s after taking it over: %w", path, err)
			}
			return claimed, pid, nil
		}
		if errors.Is(err, fs.ErrNotExist) && attempt < lockGoneRetries {
			continue
		}
		return nil, "", err
	}
}

// lockGoneRetries is how many times takeLock goes back to creating a lock whose name vanished
// between the create that found it and the open that looked for it. Two covers the one cause
// that happens — a holder exiting while a newcomer is halfway to refusing it — and a restart
// policy is not a reason to keep walking into a data dir that is not there.
const lockGoneRetries = 2

// reclaimLock makes an inode whose advisory lock this process has just won say so: this
// process's pid over whatever the dead holder wrote, and mode 0600.
//
// The mode is set here and not inherited, because rewriting in place keeps the file that was
// left behind — including whatever permissions it happened to have. A file created by
// `touch`, or by a server built before the lock was private, would otherwise stay readable
// beside the conversations it guards, and nothing about the takeover would show it.
func reclaimLock(f *os.File) error {
	if err := f.Chmod(0o600); err != nil {
		return err
	}
	return writePID(f)
}

// createLock creates the lock file, takes the advisory lock on it and writes this
// process's pid into it. The descriptor comes back open and locked: the lock is the
// advisory one and it lives as long as the descriptor, which is the whole reason the
// pid in the file is a report about the holder rather than the mechanism itself.
//
// Nothing here removes the name when it goes wrong. A file this process created but could
// not lock is not its to delete: between the create and the flock another starter may have
// opened the same file, found nothing holding it and claimed it — in which case the name
// belongs to that server and removing it would hand the data dir to whoever arrived next.
// An unlocked, unclaimed file is left where it is, and the next start reads it the way it
// reads any other abandoned one. Removal belongs to release alone, which runs only while
// this process holds the lock.
func createLock(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := holdLock(f); err != nil {
		f.Close()
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	if err := writePID(f); err != nil {
		f.Close()
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return f, nil
}

// writePID writes this process's pid at the start of an open lock file, over whatever was
// there. Both ways into a lock come through it — a file freshly created, and a file taken
// over — so the answer to "whose is this" is written the same way in both, and truncating
// first is what keeps the tail of a longer dead pid under a shorter live one.
func writePID(f *os.File) error {
	if err := f.Truncate(0); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	_, err := fmt.Fprintf(f, "%d\n", os.Getpid())
	return err
}

// lockPID reports the pid written in the lock file, or "unknown" when it cannot be
// read or holds nothing: the server that wrote it died mid-write. It reads through the
// descriptor that holds the lock, so the answer is about the file that was locked.
func lockPID(f *os.File) string {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "unknown"
	}
	body, err := io.ReadAll(f)
	if err != nil {
		return "unknown"
	}
	line, _, _ := strings.Cut(string(body), "\n")
	if line = strings.TrimSpace(line); line != "" {
		return line
	}
	return "unknown"
}

// lockPIDOf reads the pid out of a lock this process did not take, for the refusal
// that names it. A file that cannot be read reports "unknown" the same way.
func lockPIDOf(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return "unknown"
	}
	defer f.Close()
	return lockPID(f)
}

func nothing() {}
