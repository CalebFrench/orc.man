// restart_test.go is the deploy's own moment: the old process is gone, the data dir is
// there with its conversations and a lock file naming a pid that no longer exists, and the
// binary coming up behind it has to open it anyway.
//
// On the box the killing is docker's doing: a container that has not stopped inside the
// ten seconds a restart gives it is SIGKILLed, the lock file survives exactly as the
// running server left it, and the replacement gets the same mounts. What that looks like
// in code is a second process against the same directory, so that is what this is — a
// server started, a conversation opened through its own API, the process killed without a
// word of cleanup, and a new one asked to serve the same data dir and to say which build
// it is while doing it.
//
// The conversation is opened through the API rather than written into the store by hand so
// that the thing the restart has to show is a thing the running server wrote.
//
// Unix only, because that is where the data dir has an advisory lock at all: where nothing
// backs the claim, lock_other.go refuses an existing lock rather than guess, and there is
// no restart-after-a-kill story to test.
//
//go:build unix

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRestartAfterAKillOpensWhatWasOpen(t *testing.T) {
	if testing.Short() {
		t.Skip("running and killing two servers, and -short means something fast")
	}
	bin, _ := buildShippedBinary(t)
	clearEnv(t)

	dir := filepath.Join(t.TempDir(), "data")
	cfg := configWith(t, dir, freeAddr(t))
	args := configArgs(t, cfg)

	first := startBinary(t, bin, cfg.Server.Listen, args, filepath.Join(t.TempDir(), "first.log"))
	id := first.create(t, "open when it died")

	// Kill it. Nothing runs after this on the dying process's behalf, which is the point:
	// the lock file keeps the name of a pid that is already gone.
	first.kill(t)
	dead := first.cmd.Process.Pid
	if got := lockFilePID(t, dir); got != dead {
		t.Fatalf("the lock left behind names pid %d, want the server that just died (%d)", got, dead)
	}
	// The kernel, not the file, is what says the pid is gone. A pid that answers signal 0
	// would be a server this test failed to kill, and the restart below would mean nothing.
	if live, err := processAlive(dead); err != nil {
		t.Skipf("this system gives no way to tell a live pid from an abandoned one (%v), which is "+
			"the whole thing a takeover leans on", err)
	} else if live {
		t.Fatalf("pid %d is still a live process, so this proves nothing about a stale lock", dead)
	}

	// The replacement gets the same config the first one had, port included: on the box the
	// restarted container is published on the same port, and the dead server's listening
	// socket is gone with it. It starts, it takes the lock over, and it says so.
	second := startBinary(t, bin, cfg.Server.Listen, args, filepath.Join(t.TempDir(), "second.log"))

	takeover := second.awaitLog(t, "took over")
	if !strings.Contains(takeover, strconv.Itoa(dead)) {
		t.Errorf("the takeover line is %q, want it to name pid %d: the line is what tells a "+
			"reader which server stopped holding the directory", takeover, dead)
	}

	if ids := second.openConversations(t); !slices.Contains(ids, id) {
		t.Errorf("after the restart the server lists %v, which does not include the "+
			"conversation %s that was open when it died", ids, id)
	}

	// And the stamp is in the same log a person reads for the takeover, which is the whole
	// reason the version line is logged as well: the restart and the build are answered by
	// one `docker logs`.
	if line := second.awaitLog(t, "orc.man commit="); line == "" {
		t.Error("the restarted server logged no version line")
	}

	second.stop(t)
}

// lockFilePID is the pid the data dir's lock file names — read straight off the file, the
// way the operator does when a start refuses, because what the file says is the evidence
// the takeover is making moot.
func lockFilePID(t *testing.T, dir string) int {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(dir, lockName))
	if err != nil {
		t.Fatalf("read the lock left in %s: %v", dir, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(body)))
	if err != nil {
		t.Fatalf("the lock in %s says %q, which names no pid: %v", dir, body, err)
	}
	return pid
}

// runToRefusal runs the binary expecting it to give up, and returns everything it said.
// It gives up the deadline as well as the exit status: a process that took the lock it was
// not entitled to does not exit at all, it serves, and a test waiting on its output would
// wait until the package timeout with nothing printed about why.
func runToRefusal(t *testing.T, bin string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	body, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("%s was still running 10s after a start that should have refused the data dir:\n%s",
			bin, body)
	}
	if err == nil {
		t.Fatalf("%s served a data dir another server holds:\n%s", bin, body)
	}
	return string(body)
}

// processAlive answers whether a pid is a live process by asking the kernel whether it
// would take a signal — signal 0, which is the question without the sending. A pid the
// kernel does not know is the abandoned lock this is about; a pid that answers is a server
// the lock has to keep out. EPERM is the second case: somebody else's process, and alive.
func processAlive(pid int) (bool, error) {
	err := syscall.Kill(pid, 0)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, syscall.ESRCH):
		return false, nil
	case errors.Is(err, syscall.EPERM):
		return true, nil
	default:
		return false, err
	}
}

// TestSecondServerRefusesWhileTheFirstHoldsTheLock is the other side of the same file: a
// live server's lock is not stale, and the newcomer has to say so rather than serve a
// second writer into the same transcripts. This is the case the takeover must not eat.
func TestSecondServerRefusesWhileTheFirstHoldsTheLock(t *testing.T) {
	if testing.Short() {
		t.Skip("running two servers, and -short means something fast")
	}
	bin, _ := buildShippedBinary(t)
	clearEnv(t)

	dir := filepath.Join(t.TempDir(), "data")
	cfg := configWith(t, dir, freeAddr(t))

	first := startBinary(t, bin, cfg.Server.Listen, configArgs(t, cfg), filepath.Join(t.TempDir(), "first.log"))
	id := first.create(t, "held by the first")

	// The newcomer gets its own port. A shared port would stop it for a reason that has
	// nothing to do with the lock — and a build with the lock gone would fail to start on
	// `bind: address already in use`, exit non-zero, and look like a refusal to a test that
	// only asked whether the process gave up. Here the only thing between it and serving
	// two writers into one set of transcripts is the lock.
	second := configWith(t, dir, freeAddr(t))
	text := runToRefusal(t, bin, configArgs(t, second)...)

	if !strings.Contains(text, "already open") {
		t.Errorf("the second start said %q, want the refusal that says the data dir is already "+
			"open — not some other reason to give up", text)
	}
	if strings.Contains(text, "took over") {
		t.Errorf("the second start took the lock off a server that is running: %q", text)
	}
	if !strings.Contains(text, strconv.Itoa(first.cmd.Process.Pid)) {
		t.Errorf("the refusal is %q, want it to name the pid holding the lock (%d)", text, first.cmd.Process.Pid)
	}

	// The lock the running server holds survived the attempt, still naming it. A takeover
	// would have removed and rewritten this file even where it wrote the same number back,
	// and the descriptor holding it is the thing no longer behind that name.
	if got := lockFilePID(t, dir); got != first.cmd.Process.Pid {
		t.Errorf("after the refusal the lock names pid %d, want the running server (%d)", got, first.cmd.Process.Pid)
	}

	// And the first server is none the worse for it: same conversation, still listed.
	if ids := first.openConversations(t); !slices.Contains(ids, id) {
		t.Errorf("after a refused second start the running server lists %v, want the conversation "+
			"%s it already had", ids, id)
	}
}
