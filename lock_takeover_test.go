// lock_takeover_test.go is about what a takeover leaves behind, which is the part of the lock
// that can be wrong while every "did the second server get in?" test still passes.
//
// The claim a takeover has to keep is narrow and load-bearing: the lock file that names this
// process now is the same file whose advisory lock this process won. Replace the file instead
// of rewriting it and the three come apart — the name moves to a new inode while the winner
// holds the flock on the one it removed, so a starter that arrives at the old inode in the
// moment before it is unlinked serves on a file nothing names, and the next start reads the
// fresh file nobody holds and serves beside it. Two writers on append-only logs is the
// corruption the lock exists to prevent, so these tests read the file itself rather than only
// the pid that the name reports.
//
// Which test is the proof and which is the corroboration, checked by putting a
// remove-and-recreate takeover back into lock.go:
//
//   - TestTakeoverRewritesTheInodeItWonRatherThanReplacingIt fails every run of that build. It holds an open
//     descriptor on the abandoned file across the takeover and reads the pid back through that
//     descriptor, so it asks the inode the flock was won on what it says now. A takeover that
//     replaced the file leaves this descriptor on an inode still naming the dead holder, and
//     that is not something a replacement can talk its way out of.
//   - TestConcurrentStartersOnAnAbandonedLockChooseOne fails there too — starters giving up
//     with `lock … after taking it over: file exists`, and two of them serving one round — but
//     a race is not something to rely on for a failure, and this container's scheduler is not a
//     test fixture. It corroborates; it is not the reason the shape is kept.
//
// An inode *number* is not an instrument here, which is why the deterministic test reads through
// a descriptor instead of comparing numbers: this filesystem hands a freed number straight back
// to the next file created in the same directory — create, unlink, create, and the number comes
// back the same all three times — so a name that was replaced cannot be told from one that was
// rewritten by the number it reports. A descriptor kept open pins the old inode against that
// recycling, and makes the question answerable at all.
//
// Unix only: the advisory lock is what makes the question mean anything — lock_other.go
// refuses an existing lock rather than guess, so there is no takeover here.
//
//go:build unix

package main

import (
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// TestTakeoverRewritesTheInodeItWonRatherThanReplacingIt is the deterministic half: one
// abandoned lock, one starter, and the abandoned file read through a descriptor that was opened
// on it before the takeover began and is still open when it ends.
//
// The mode is asserted in the same breath because rewriting gives up the fresh file's
// permissions for the old one's: a leftover written 0644 keeps 0644 unless the takeover sets
// it, and a lock readable by anyone sitting beside the conversations is a quiet thing to trade
// away for the race.
func TestTakeoverRewritesTheInodeItWonRatherThanReplacingIt(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	stale := filepath.Join(dir, lockName)
	// 0644 rather than 0600, and a longer pid than this process is likely to have: the file
	// a killed server left is nobody's idea of what the next holder will write.
	if err := os.WriteFile(stale, []byte("424242\n"), 0o644); err != nil {
		t.Fatalf("write the abandoned lock: %v", err)
	}
	// The witness. This descriptor is on the inode the dead holder left, and it stays open
	// while the takeover runs, so everything read through it below answers "what does the file
	// whose lock was won say now" — a question the name cannot be moved away from.
	witness, err := os.OpenFile(stale, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open the abandoned lock to watch it: %v", err)
	}
	defer witness.Close()
	captureLog(t)

	_, release, err := openDataDir(dir)
	if err != nil {
		t.Fatalf("openDataDir refused a lock no process holds: %v", err)
	}
	defer release()

	want := strconv.Itoa(os.Getpid())
	if got := lockPID(witness); got != want {
		t.Errorf("the inode that was abandoned reads pid %q after the takeover, want %q. The advisory "+
			"lock was won on this inode, so one still naming somebody else means the takeover removed "+
			"the name and created another file — the ordering in which two servers come to share one "+
			"data dir while each is sure it owns it.", got, want)
	}
	// The whole body, not the first line: a rewrite that truncated nothing would keep the
	// dead holder's digits under this process's and still read as this process to whoever
	// asks, which is exactly the kind of lock that argues with the next reader.
	if _, err := witness.Seek(0, io.SeekStart); err != nil {
		t.Fatalf("seek the abandoned lock: %v", err)
	}
	body, err := io.ReadAll(witness)
	if err != nil {
		t.Fatalf("read the lock back: %v", err)
	}
	if wantBody := want + "\n"; string(body) != wantBody {
		t.Errorf("the lock holds %q after the takeover, want %q and nothing else", body, wantBody)
	}
	info, err := witness.Stat()
	if err != nil {
		t.Fatalf("stat the abandoned lock: %v", err)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		t.Errorf("the takeover left the abandoned file's mode %#o, want nothing readable by group "+
			"or other: rewriting in place inherits what the dead holder's file was", perm)
	}
	// And the name still leads to a lock naming this process, read the way the next server
	// reads it — through the directory, because `lock … holds pid N` in a refusal is the
	// contents of whatever the name leads to, not of the inode somebody happens to hold open.
	if got := lockPIDOf(stale); got != want {
		t.Errorf("%s leads to a lock naming %q after the takeover, want %q", stale, got, want)
	}
}

// TestANameThatVanishesMidTakeoverIsCreatedRatherThanRefused is the other way the name and the
// flock part: not a takeover that moved the name, but a holder that exits while a newcomer is
// halfway to refusing it. release removes the name before it lets the descriptor go, so a start
// whose create said `file exists` — and which has therefore already decided somebody else holds
// this data dir — can arrive one syscall later at a name that is gone. There is nothing to
// refuse then: the answer to a lock that is not there is to create it.
//
// Without that retry the start exits saying `lock /data/orc.man.lock: open
// /data/orc.man.lock: no such file or directory` — a refusal about a file that genuinely is not
// there, naming no pid, carrying none of the held lock's advice, and read in `docker logs` as a
// reason to go and look when starting again was the whole fix.
//
// The window is a syscall wide, so this test does not try to stand inside it. It manufactures
// the traffic around it: starters take the same data dir and hand it straight back, over and
// over, which is the `docker stop; docker start` interleaving at whatever rate the machine can
// produce, and every starter has to have either got the directory or been refused for the one
// reason that deserves refusing.
//
// Exclusivity is not what this asserts: a winner hands the directory back before the next one
// is turned away, so a later starter serving is not two servers sharing it, and
// TestConcurrentStartersOnAnAbandonedLockChooseOne is the one holding that line. The shape of
// the answer a loser gets is what is measured here, because that shape is what a person reads.
func TestANameThatVanishesMidTakeoverIsCreatedRatherThanRefused(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	captureLog(t)

	// Wide rather than deep. The chance of a release landing in one start's gap is a
	// small-percentage thing per attempt, and the retry has to outlast a run of them, so what
	// the round count buys is attempts: the fault this guards shows up on the first hit, while
	// a run long enough to make the first hit certain is also long enough to say the retry held.
	const (
		starters = 3
		rounds   = 3000
	)
	for round := 1; round <= rounds; round++ {
		var wg sync.WaitGroup
		errs := make([]error, starters)
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, release, err := openDataDir(dir)
				if err != nil {
					errs[i] = err
					return
				}
				// Straight back: the removal a releasing holder performs is the event under
				// test, and the sooner every winner performs it, the more often the newcomers
				// meet it.
				release()
			}()
		}
		wg.Wait()

		for i, err := range errs {
			if err == nil {
				continue
			}
			if !strings.Contains(err.Error(), "already open") {
				t.Fatalf("round %d: starter %d gave up with %q. A start either serves or is refused "+
					"as already open: a lock whose name went away between this start's create and its "+
					"open is a lock to create, not a disappointment to report.", round, i, err)
			}
		}
	}
}

// TestConcurrentStartersOnAnAbandonedLockChooseOne is the same property as it happens: a lock
// nobody holds is in the way, several starters arrive at once, and exactly one of them ends up
// serving. Every one that does not is refused the way a held lock refuses — the words `already
// open` — rather than by some other disappointment on the way to the file, which a reader of
// the log would take for the lock and a reader of the code would go chasing elsewhere.
//
// Rounds, because the ordering only gets exercised when a takeover is in progress while
// somebody else walks up. This did catch the replaced-file version of the takeover — starters
// giving up with `lock … after taking it over: file exists`, which is the name and the flock
// parting — but a race is not something to rely on for a failure, and the deterministic test
// above is the proof; this is the corroboration.
func TestConcurrentStartersOnAnAbandonedLockChooseOne(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	stale := filepath.Join(dir, lockName)
	captureLog(t)

	const (
		starters = 8
		rounds   = 25
	)
	for round := 1; round <= rounds; round++ {
		if err := os.WriteFile(stale, []byte("4242\n"), 0o600); err != nil {
			t.Fatalf("write the abandoned lock: %v", err)
		}

		var wg sync.WaitGroup
		errs := make([]error, starters)
		releases := make([]func(), starters)
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, release, err := openDataDir(dir)
				if err != nil {
					// Nothing to hand back: the refusal took nothing. The release a refused
					// start gets is `nothing` for exactly that reason.
					errs[i] = err
					releases[i] = nothing
					return
				}
				// Held rather than released: a starter that gave the directory back early lets
				// the next one in for a reason that has nothing to do with the race, and the
				// count below would be a measurement of scheduling.
				releases[i] = release
			}()
		}
		wg.Wait()

		won := 0
		for i, err := range errs {
			if err == nil {
				won++
				continue
			}
			if !strings.Contains(err.Error(), "already open") {
				t.Errorf("starter %d gave up with %q, want the refusal that says the data dir is "+
					"already open", i, err)
			}
			releases[i]()
		}
		if won != 1 {
			// Let the winners go before failing, or the data dir stays locked for every test
			// that shares this temporary directory.
			for _, release := range releases {
				release()
			}
			t.Fatalf("%d of %d starters served the same data dir in one round; two writers on "+
				"append-only conversations is the corruption the lock is for", won, starters)
		}
		for _, release := range releases {
			release()
		}

		// A clean winner leaves nothing behind for the next round to explain: the name is
		// gone, which is what makes the round's stale lock the only state carried forward.
		if _, err := os.Stat(stale); !os.IsNotExist(err) {
			t.Fatalf("round %d left %s behind (err %v), so the next round is not testing an "+
				"abandoned lock", round, stale, err)
		}
	}
}
