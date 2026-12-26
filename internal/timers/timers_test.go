// The scheduler, driven by a clock the test owns. Every timer here "fires"
// without a single sleep: the clock is a field, Tick is a call, and a
// five-minute timer is a Set and an Advance and nothing else. What these
// tests refuse to do is equally deliberate — no test waits on Run's ticker,
// because the ticker is DefaultInterval's business and Run's first tick is
// the same Tick every other test drives.
//
// package timers, deliberately: the mark-before-send ordering is simulated by
// calling markFired directly — the only honest way to stand in for a process
// that died between the mark and the notification — and a black-box test
// could not.

package timers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"orc.man/internal/store"
)

// fakeClock is the time.Timer-free clock: the scheduler reads, the test
// turns. Behind a mutex because Run's goroutine and a test's Advance meet in
// the tests that start Run.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// warnRecorder collects the lines the scheduler was asked to say. Tests
// about the quiet losses — a conversation deleted out from under a fire, a
// schedule nobody subscribed to — fail on any line here, which is what "no
// louder than debug" means when the loudest channel a hook has is a line.
type warnRecorder struct {
	mu    sync.Mutex
	lines []string
}

func (r *warnRecorder) logf(format string, v ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, fmt.Sprintf(format, v...))
}

func (r *warnRecorder) drain() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	got := r.lines
	r.lines = nil
	return got
}

type note struct {
	conversation string
	timerID      string
	text         string
}

// notifyRecorder is the push handoff: a channel a test can wait on (a fired
// notification is an event, not a duration), and a list a test can count.
type notifyRecorder struct {
	mu    sync.Mutex
	notes []note
	ch    chan note
}

func newNotifyRecorder() *notifyRecorder {
	return &notifyRecorder{ch: make(chan note, 16)}
}

func (r *notifyRecorder) notify(conversationID, timerID, text string) {
	r.mu.Lock()
	r.notes = append(r.notes, note{conversationID, timerID, text})
	r.mu.Unlock()
	r.ch <- note{conversationID, timerID, text}
}

func (r *notifyRecorder) all() []note {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]note(nil), r.notes...)
}

// testScheduler is the whole rig: a store and a scheduler over one fresh dir,
// a clock at a fixed instant, warnings and notifications into recorders.
type testRig struct {
	dir    string
	store  *store.Store
	sched  *Scheduler
	clock  *fakeClock
	warns  *warnRecorder
	notify *notifyRecorder
}

func newRig(t *testing.T) *testRig {
	t.Helper()
	dir := t.TempDir()
	st := store.New(dir)
	clock := &fakeClock{t: time.Date(2026, 2, 11, 9, 30, 0, 0, time.UTC)}
	r := &testRig{
		dir:    dir,
		store:  st,
		clock:  clock,
		warns:  &warnRecorder{},
		notify: newNotifyRecorder(),
	}
	r.sched = r.scheduler()
	return r
}

// scheduler builds a second scheduler over the same dir and the same clock —
// which is what a restart is to this package: new process, same file, same
// time.
func (r *testRig) scheduler() *Scheduler {
	s := New(r.dir, r.store)
	s.Now = r.clock.Now
	s.Warn = r.warns.logf
	s.Notify = r.notify.notify
	return s
}

// conversation makes a conversation to own a timer, because the scheduler
// appends into the store and the store answers ErrNotFound for a log that
// was never created.
func (r *testRig) conversation(t *testing.T) string {
	t.Helper()
	meta, err := r.store.Create(store.NewConversation{Title: "kitchen 7c4e"})
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	return meta.ID
}

func (r *testRig) file(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(r.dir, timersFileName))
	if err != nil {
		t.Fatalf("read %s: %v", timersFileName, err)
	}
	return b
}

// Set answers with the id and the absolute UTC deadline, and the file holds
// the documented row: the five fields the type documents, at the instant the
// clock said plus the duration, 0600, and no temp file left behind.
func TestSetReturnsIdAndAbsoluteDeadline(t *testing.T) {
	r := newRig(t)
	conv := r.conversation(t)

	timer, err := r.sched.Set(conv, "kettle", 5*time.Minute)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	if timer.ID == "" {
		t.Error("Set returned no id for the tool result to hand back")
	}
	if want := r.clock.Now().UTC().Add(5 * time.Minute); !timer.Deadline.Equal(want) {
		t.Errorf("deadline = %s, want %s", timer.Deadline, want)
	}
	if timer.Deadline.Location().String() != "UTC" {
		t.Errorf("deadline carries location %s, want UTC", timer.Deadline.Location())
	}

	info, err := os.Stat(filepath.Join(r.dir, timersFileName))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("%s mode = %o, want 600: the file is the server's memory and nobody else's business",
			timersFileName, info.Mode().Perm())
	}
	leftovers, _ := filepath.Glob(filepath.Join(r.dir, timersTempPattern))
	if len(leftovers) != 0 {
		t.Errorf("temp files survived the rewrite: %v", leftovers)
	}

	var rows []map[string]json.RawMessage
	if err := json.Unmarshal(r.file(t), &rows); err != nil {
		t.Fatalf("the file is not the JSON array the package documents: %v\n%s", err, r.file(t))
	}
	if len(rows) != 1 {
		t.Fatalf("%d rows, want 1", len(rows))
	}
	var keys []string
	for k := range rows[0] {
		keys = append(keys, k)
	}
	want := map[string]bool{"id": true, "conversation": true, "deadline": true, "label": true, "fired": true}
	for _, k := range keys {
		if !want[k] {
			t.Errorf("the persisted row carries %q, and the documented shape has no such field: %v", k, keys)
		}
		delete(want, k)
	}
	if len(want) != 0 {
		t.Errorf("the persisted row is missing %v", want)
	}
}

// The two refusals name their bound, because the tool result is the only
// place a model learns the bound and a person reading the transcript
// deserves to learn why their week-long timer is not in the list.
func TestSetRefusesTheBoundsAndNamesThem(t *testing.T) {
	r := newRig(t)
	conv := r.conversation(t)

	for _, tc := range []struct {
		name string
		d    time.Duration
		want string
	}{
		{"zero", 0, "greater than 0"},
		{"negative", -30 * time.Second, "greater than 0"},
		{"a week", 7 * 24 * time.Hour, "24h0m0s"},
		{"one second past", MaxDuration + time.Second, "24h0m0s"},
	} {
		_, err := r.sched.Set(conv, tc.name, tc.d)
		if err == nil {
			t.Errorf("Set(%s) succeeded, want the refusal", tc.d)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Set(%s) refused with %q, want it to name %q", tc.d, err, tc.want)
		}
	}
	if left := r.sched.List(conv); len(left) != 0 {
		t.Errorf("the refused Sets left %d timers pending", len(left))
	}

	// Exactly at the bound is still inside it.
	if _, err := r.sched.Set(conv, "exactly", MaxDuration); err != nil {
		t.Errorf("Set at the bound: %v", err)
	}
}

// Firing is the whole promise in one walk: the entry lands in the log as an
// ordinary assistant turn naming the label, the handoff hears exactly the
// same line, and the row is gone from the file — pruned, so neither this
// process nor the next one rings it again.
func TestFiringAppendsTheLineNotifiesAndPrunes(t *testing.T) {
	r := newRig(t)
	conv := r.conversation(t)

	timer, err := r.sched.Set(conv, "kettle", 5*time.Minute)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}

	r.clock.Advance(4*time.Minute + 59*time.Second)
	r.sched.Tick(context.Background())
	if got := r.notify.all(); len(got) != 0 {
		t.Fatalf("a timer fired a second before its deadline")
	}

	r.clock.Advance(time.Second)
	r.sched.Tick(context.Background())

	got := r.notify.all()
	if len(got) != 1 {
		t.Fatalf("%d notifications, want exactly 1", len(got))
	}
	if got[0].conversation != conv || got[0].timerID != timer.ID {
		t.Errorf("notification = %+v, want this conversation and timer %s", got[0], timer.ID)
	}
	if got[0].text != `timer-up: "kettle"` {
		t.Errorf("notification text = %q, want the transcript's own fired line", got[0].text)
	}

	entries := mustEntries(t, r, conv)
	if len(entries) != 1 {
		t.Fatalf("%d entries, want the one fired line", len(entries))
	}
	e := entries[0]
	if e.Role != store.RoleAssistant || e.Author != store.AuthorApp {
		t.Errorf("the fired entry is a %s by %s, want an assistant entry authored app", e.Role, e.Author)
	}
	if e.Content != got[0].text {
		t.Errorf("the entry says %q while the notification says %q; one event must not get two sentences",
			e.Content, got[0].text)
	}

	// Pruned: the file holds no row, and the second Tick rings nothing.
	if strings.Contains(string(r.file(t)), timer.ID) {
		t.Errorf("the fired timer is still in the file:\n%s", r.file(t))
	}
	r.sched.Tick(context.Background())
	if len(r.notify.all()) != 1 {
		t.Errorf("a second Tick re-fired the pruned timer")
	}
	if len(mustEntries(t, r, conv)) != 1 {
		t.Errorf("a second Tick appended a second fired line")
	}
	if warns := r.warns.drain(); len(warns) != 0 {
		t.Errorf("a clean fire said things: %v", warns)
	}
}

func mustEntries(t *testing.T, r *testRig, conv string) []store.Entry {
	t.Helper()
	entries, err := r.store.Read(conv)
	if err != nil {
		t.Fatalf("read %s: %v", conv, err)
	}
	return entries
}

// A restart resumes, and resumes against the deadline in the file, not a
// fresh copy of the duration: two minutes of a five-minute timer spent
// before the restart are two minutes gone, and a deadline that passed while
// the server was down rings on the start that reads it.
func TestRestartResumesAgainstTheOriginalDeadline(t *testing.T) {
	r := newRig(t)
	conv := r.conversation(t)

	timer, err := r.sched.Set(conv, "pasta", 5*time.Minute)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}

	r.clock.Advance(2 * time.Minute)
	rest := r.scheduler() // the new process, over the same file and clock

	rest.Tick(context.Background())
	if len(r.notify.all()) != 0 {
		t.Fatal("the restart re-armed the timer for a fresh five minutes: it fired two minutes early")
	}
	if list := rest.List(conv); len(list) != 1 || list[0].Deadline != timer.Deadline {
		t.Fatalf("the restart resumed %+v, want the original deadline %s", list, timer.Deadline)
	}

	r.clock.Advance(3 * time.Minute)
	rest.Tick(context.Background())
	if len(r.notify.all()) != 1 {
		t.Fatalf("%d notifications at the original deadline, want 1", len(r.notify.all()))
	}
}

// The mark goes before the append and the notification, so the one crash
// window the design accepts is the one the file shows: a timer marked fired
// and never pruned comes back as nothing owed. The notification was lost;
// no second one ever goes out.
func TestMarkedFiredRestartNeverRingsAgain(t *testing.T) {
	r := newRig(t)
	conv := r.conversation(t)

	timer, err := r.sched.Set(conv, "bread", 10*time.Minute)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	r.clock.Advance(10 * time.Minute)

	// The crash, simulated exactly: the mark landed; the process died before
	// the append, the notify and the prune could.
	if !r.sched.markFired(timer.ID) {
		t.Fatal("markFired said this timer was not pending")
	}
	if !strings.Contains(string(r.file(t)), `"fired": true`) {
		t.Fatalf("the mark did not reach the file:\n%s", r.file(t))
	}

	rest := r.scheduler()
	rest.Tick(context.Background())
	if got := r.notify.all(); len(got) != 0 {
		t.Errorf("a marked-fired timer rang anyway: %+v", got)
	}
	if entries := mustEntries(t, r, conv); len(entries) != 0 {
		t.Errorf("a marked-fired timer appended a second event nobody rang: %+v", entries)
	}
	// And it is pruned at the load: the fired row is not kept and skipped, it
	// is gone, so the file cannot be edited back into ringing.
	if strings.Contains(string(r.file(t)), timer.ID) {
		t.Errorf("the fired row survived the restart's load:\n%s", r.file(t))
	}
}

// Run's first act is a tick, so "fire overdue timers once on start" is the
// start itself: a timer whose deadline passed while the server was down
// rings as the process comes up, once, without the ticker's first interval
// elapsing. The test waits on the notification arriving, not on a duration —
// the deadline arithmetic is the fake clock's.
func TestOverdueTimerFiresOnceOnStart(t *testing.T) {
	r := newRig(t)
	conv := r.conversation(t)

	if _, err := r.sched.Set(conv, "pour-over", time.Hour); err != nil {
		t.Fatalf("Set: %v", err)
	}
	r.clock.Advance(2 * time.Hour) // the outage: the deadline passed while down

	rest := r.scheduler()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		rest.Run(ctx)
	}()

	select {
	case n := <-r.notify.ch:
		if n.text != `timer-up: "pour-over"` {
			t.Errorf("the start rang %q", n.text)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("an overdue timer did not fire on start")
	}

	// Once: the ticker has not even had its interval yet. The notification is
	// received, and the prune that follows it on the Run goroutine is waited
	// for as an event — the wait is on the file reaching its final state, not
	// on any timer duration.
	entries := mustEntries(t, r, conv)
	if len(entries) != 1 {
		t.Errorf("%d entries after the overdue fire, want the one fired line", len(entries))
	}
	deadline := time.Now().Add(2 * time.Second)
	for strings.Contains(string(r.file(t)), "pour-over") {
		if time.Now().After(deadline) {
			t.Fatalf("the fired row survived the start's fire:\n%s", r.file(t))
		}
		time.Sleep(2 * time.Millisecond)
	}
	cancel()
	<-done

	if got := len(r.notify.all()); got != 1 {
		t.Errorf("%d notifications across the whole start, want the overdue timer's one", got)
	}
}

// Cancel is the tool's other half: a pending timer is taken out of the file
// and returned, and the two states that are not pending — never set, and
// fired in the window before its prune — are errors naming the id, which is
// what lets the model tell a stopped timer from a rung one.
func TestCancelPendingReturnsItAndRefusesTheRestByName(t *testing.T) {
	r := newRig(t)
	conv := r.conversation(t)

	_, err := r.sched.Cancel("tim_missing")
	if err == nil || !strings.Contains(err.Error(), "tim_missing") {
		t.Errorf("cancelling an id never set = %v, want an error naming tim_missing", err)
	}

	timer, err := r.sched.Set(conv, "risotto", 20*time.Minute)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	got, err := r.sched.Cancel(timer.ID)
	if err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if got.ID != timer.ID || got.Label != "risotto" {
		t.Errorf("Cancel returned %+v, want the risotto timer", got)
	}
	if len(r.sched.List(conv)) != 0 {
		t.Error("the cancelled timer is still listed as pending")
	}
	if strings.Contains(string(r.file(t)), timer.ID) {
		t.Errorf("the cancelled row survived in the file:\n%s", r.file(t))
	}

	// The fired-but-not-yet-pruned window: marked, so not cancellable, and
	// the error says which of the two states it is.
	second, err := r.sched.Set(conv, "egg", time.Minute)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	r.clock.Advance(time.Minute)
	r.sched.markFired(second.ID) // the window, held open on purpose
	if _, err := r.sched.Cancel(second.ID); err == nil ||
		!strings.Contains(err.Error(), second.ID) || !strings.Contains(err.Error(), "already fired") {
		t.Errorf("cancelling a fired timer = %v, want an error naming %s and saying already fired",
			err, second.ID)
	}
}

// List is the pending set of one conversation, soonest first: a model asked
// "what is still running" hears what has not rung, in the order it will
// ring.
func TestListIsPendingOnlyAndSoonestFirst(t *testing.T) {
	r := newRig(t)
	conv := r.conversation(t)
	other := r.conversation(t)

	// Out of order on purpose: 30m first, then 5m, then 10m.
	if _, err := r.sched.Set(conv, "roast", 30*time.Minute); err != nil {
		t.Fatal(err)
	}
	short, err := r.sched.Set(conv, "kettle", 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.sched.Set(conv, "pasta", 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := r.sched.Set(other, "elsewhere", time.Minute); err != nil {
		t.Fatal(err)
	}

	list := r.sched.List(conv)
	if len(list) != 3 {
		t.Fatalf("%d pending, want 3: another conversation's timer belongs to another conversation", len(list))
	}
	if list[0].Label != "kettle" || list[1].Label != "pasta" || list[2].Label != "roast" {
		t.Errorf("soonest-first order broken: %+v", list)
	}
	if list[0].ID != short.ID {
		t.Error("the kettle row lost its id through List")
	}

	// Fire the soonest; the list closes over it.
	r.clock.Advance(5 * time.Minute)
	r.sched.Tick(context.Background())
	list = r.sched.List(conv)
	if len(list) != 2 || list[0].Label != "pasta" {
		t.Errorf("after the kettle fired, List = %+v, want pasta then roast", list)
	}
}

// Deleting a conversation removes its pending timers — from the file, not
// just from the next fire. The endpoint calls this after the store; the
// scheduler keeps no other half of the promise.
func TestRemoveConversationDropsItsRows(t *testing.T) {
	r := newRig(t)
	mine := r.conversation(t)
	theirs := r.conversation(t)

	if _, err := r.sched.Set(mine, "mine", time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := r.sched.Set(mine, "mine too", time.Hour); err != nil {
		t.Fatal(err)
	}
	keep, err := r.sched.Set(theirs, "keep", time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	if n := r.sched.RemoveConversation(mine); n != 2 {
		t.Errorf("RemoveConversation removed %d, want 2", n)
	}
	if len(r.sched.List(mine)) != 0 {
		t.Error("mine still has pending timers")
	}
	list := r.sched.List(theirs)
	if len(list) != 1 || list[0].ID != keep.ID {
		t.Errorf("another conversation's timer changed: %+v", list)
	}
	if n := r.sched.RemoveConversation("conv_gone"); n != 0 {
		t.Errorf("removing a conversation with no timers removed %d", n)
	}
}

// The race the fire can lose: the conversation was deleted between the
// deadline and this fire. The store says ErrNotFound, and the scheduler's
// answer is silence — no resurrected directory, no notification, no line.
// The delete was the person's decision; losing the race is obeying it.
func TestFireIntoADeletedConversationIsQuiet(t *testing.T) {
	r := newRig(t)
	conv := r.conversation(t)

	timer, err := r.sched.Set(conv, "kettle", 5*time.Minute)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}

	// Deleted out from under the scheduler — Store.Delete direct, the way a
	// fire races it rather than the way the delete endpoint sequences it.
	if err := r.store.Delete(conv); err != nil {
		t.Fatalf("delete: %v", err)
	}

	r.clock.Advance(5 * time.Minute)
	r.sched.Tick(context.Background())

	if got := r.notify.all(); len(got) != 0 {
		t.Errorf("a timer notified into a deleted conversation: %+v", got)
	}
	if _, err := r.store.Read(conv); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("reading the deleted conversation = %v, want ErrNotFound: the fire must not recreate it", err)
	}
	if _, err := os.Stat(filepath.Join(r.dir, conv)); !os.IsNotExist(err) {
		t.Errorf("the deleted conversation's directory is back (stat err %v): the append resurrected it", err)
	}
	if warns := r.warns.drain(); len(warns) != 0 {
		t.Errorf("a timer that lost the race with a delete said things: %v", warns)
	}
	if strings.Contains(string(r.file(t)), timer.ID) {
		t.Errorf("the timer of a deleted conversation is still owed:\n%s", r.file(t))
	}
}

// The fire raced the other way is answered too: the cancel lands after the
// tick picked its due list but before the fire ran. The mark refuses to mark
// what is gone, so the cancelled timer neither appends nor notifies.
func TestCancelRacingAFireWins(t *testing.T) {
	r := newRig(t)
	conv := r.conversation(t)

	timer, err := r.sched.Set(conv, "kettle", time.Minute)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	r.clock.Advance(time.Minute)

	// The snapshot the fire would be working from, then the cancel, then the
	// fire of the stale snapshot — the interleaving one goroutine per actor
	// can really produce.
	due := Timer{ID: timer.ID}
	if _, err := r.sched.Cancel(timer.ID); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	r.sched.fire(due)

	if len(r.notify.all()) != 0 {
		t.Errorf("a cancelled timer rang: %+v", r.notify.all())
	}
	if entries := mustEntries(t, r, conv); len(entries) != 0 {
		t.Errorf("a cancelled timer appended %d entries", len(entries))
	}
}

// A file that is not what write could have written is damage, not a locked
// door: the schedule starts empty with one warning naming the file, the
// bargain sessions.json and push_subscriptions.json strike. A file with
// fired rows is not damage — the rows are dropped on the way in, so the
// pruned state survives even a hand edit that clears the mark.
func TestCorruptFileStartsEmptyWithOneWarning(t *testing.T) {
	r := newRig(t)
	if err := os.WriteFile(filepath.Join(r.dir, timersFileName), []byte(`{"not":"an array"`), 0o600); err != nil {
		t.Fatal(err)
	}
	r.warns.drain()

	rest := r.scheduler()
	if n := len(rest.List("anything")); n != 0 {
		t.Errorf("%d timers out of a corrupt file", n)
	}
	lines := r.warns.drain()
	if len(lines) != 1 || !strings.Contains(lines[0], timersFileName) {
		t.Errorf("warnings = %v, want exactly one naming %s", lines, timersFileName)
	}

	// A hand-cleared mark does not buy a ringing timer back either.
	conv := r.conversation(t)
	timer, err := r.sched.Set(conv, "bread", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	row := `[{` + fmt.Sprintf(`"id":%q,"conversation":%q,"deadline":%q,"label":"bread","fired":false`,
		timer.ID, conv, timer.Deadline.Format(time.RFC3339Nano)) + `}]`
	// (The mark's absence is not the crash state; write fired:true and check
	// the load drops it, which is the same rule TestMarkedFiredRestart makes
	// with the real mark.)
	if err := os.WriteFile(filepath.Join(r.dir, timersFileName),
		[]byte(strings.Replace(row, `"fired":false`, `"fired":true`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	restored := r.scheduler()
	if n := len(restored.List(conv)); n != 0 {
		t.Errorf("a fired row survived the load as pending: %d", n)
	}
	restored.Tick(context.Background())
	if got := r.notify.all(); len(got) != 0 {
		t.Errorf("the hand-edited fired row rang: %+v", got)
	}
}

// EntryText is one wording for one event: the log line, the notification and
// this test read the same function, so the ticket's "the same sentence" is
// true by construction rather than by two files agreeing.
func TestEntryTextNamesTheLabelInTheTimerUpForm(t *testing.T) {
	if got := EntryText("kettle"); got != `timer-up: "kettle"` {
		t.Errorf("EntryText = %q, want timer-up: \"kettle\"", got)
	}
}
