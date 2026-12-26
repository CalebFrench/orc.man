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
	"os/exec"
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
	kind         string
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

func (r *notifyRecorder) notify(conversationID, timerID, kind, text string) {
	r.mu.Lock()
	r.notes = append(r.notes, note{conversationID, timerID, kind, text})
	r.mu.Unlock()
	r.ch <- note{conversationID, timerID, kind, text}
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
	// The documented shape, and the row matches it exactly: a timer now
	// carries its kind — one store for two kinds means the file says which
	// is which on every row — and carries nothing a plain timer has no use
	// for, the reminder-only zone and zone_source staying absent.
	want := map[string]bool{"id": true, "conversation": true, "deadline": true, "label": true, "fired": true, "kind": true}
	for _, k := range keys {
		if !want[k] {
			t.Errorf("the persisted row carries %q, and the documented shape has no such field: %v", k, keys)
		}
		delete(want, k)
	}
	if len(want) != 0 {
		t.Errorf("the persisted row is missing %v", want)
	}
	if got := string(rows[0]["kind"]); got != `"timer"` {
		t.Errorf("a plain timer's row carries kind %s, want \"timer\"", got)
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
	if e.Role != store.RoleTimer || e.Author != store.AuthorApp {
		t.Errorf("the fired entry is a %s by %s, want a timer entry authored app — the front end and the "+
			"projection tell a fired bell from what the assistant types by that role, and old logs' plain "+
			"assistant lines still read without one", e.Role, e.Author)
	}
	if e.TimerEvent != store.TimerRang || e.TimerID != timer.ID {
		t.Errorf("the fired entry carries event %q for timer %q, want rang for %s — the join to its set half",
			string(e.TimerEvent), e.TimerID, timer.ID)
	}
	if e.TimerKind != KindTimer || e.TimerLabel != "kettle" ||
		e.TimerDeadline != timer.Deadline.UTC().Format(time.RFC3339) {
		t.Errorf("the fired entry's envelope = %q/%q/%q, want timer/kettle/%s",
			e.TimerKind, e.TimerLabel, e.TimerDeadline, timer.Deadline.UTC().Format(time.RFC3339))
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

// ---------------------------------------------------------------------------
// Reminders: the same schedule, armed by a named local time. The resolution
// tests below read against real zones and real transition dates —
// America/New_York's fall-back of 2026-11-01, Europe/Berlin's spring-forward
// of 2026-03-29, and each rule's second anchor on the other continent —
// because a DST rule tested against a synthetic zone tests the test. The
// dates are guarded: if tzdata ever moves one, the guard test says so
// instead of the resolution test failing cryptically. No test here sleeps;
// the fake clock turns exactly as it does for timers.

// mustZone loads a real IANA zone or ends the test: a zone that cannot load
// in this environment is an environment failure the reader must see, not a
// rule silently skipped.
func mustZone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("time.LoadLocation(%q): %v — these tests pin real daylight-saving rules and mean nothing without the zone database", name, err)
	}
	return loc
}

func TestResolveZonePrecedenceCallThenDeviceThenUTC(t *testing.T) {
	mustZone(t, "Asia/Tokyo")

	loc, name, src, err := ResolveZone("", "Europe/Berlin")
	if err != nil {
		t.Fatalf("device zone refused: %v", err)
	}
	if src != ZoneFromDevice || name != "Europe/Berlin" || loc.String() != "Europe/Berlin" {
		t.Errorf("no call zone: got %s (%s, %s), want Europe/Berlin from device", loc, name, src)
	}

	_, name, src, err = ResolveZone("Asia/Tokyo", "Europe/Berlin")
	if err != nil {
		t.Fatalf("override refused: %v", err)
	}
	if src != ZoneFromCall || name != "Asia/Tokyo" {
		t.Errorf("call zone did not override the device's: %s from %s, want Asia/Tokyo from override", name, src)
	}

	_, name, src, err = ResolveZone("", "")
	if err != nil {
		t.Fatalf("fallback refused: %v", err)
	}
	if src != ZoneFromUTC || name != "UTC" {
		t.Errorf("no zone anywhere: got %s from %s, want UTC from the fallback", name, src)
	}
}

func TestResolveZoneRefusesAnUnloadableOverrideAndSurvivesAStaleDeviceZone(t *testing.T) {
	// An override the model invented is the model's mistake and must be said
	// back as one: silently falling through to the device zone would let a
	// wrong "Asia/Tokyo" misinterpret the time in Berlin and never mention it.
	if _, _, _, err := ResolveZone("Mars/Olympus_Mons", "Europe/Berlin"); err == nil {
		t.Error("an unloadable override was accepted")
	} else if !strings.Contains(err.Error(), "Mars/Olympus_Mons") {
		t.Errorf("the refusal does not name the bad zone: %v", err)
	}

	// A stored device zone that stopped loading is a tzdata fact that moved,
	// not an error to hand to the model: fall back to UTC, named as UTC.
	_, name, src, err := ResolveZone("", "Nowhere/No_Such_Zone")
	if err != nil {
		t.Fatalf("stale device zone errored instead of falling back: %v", err)
	}
	if src != ZoneFromUTC || name != "UTC" {
		t.Errorf("stale device zone: got %s from %s, want UTC from the fallback", name, src)
	}

	// "Local" is the machine's zone wearing no name, and the machine is not
	// the person: refused in both positions.
	if _, _, _, err := ResolveZone("Local", ""); err == nil {
		t.Error(`"Local" accepted as an override; the server's own zone is never the person's`)
	}
	if _, _, src, err := ResolveZone("", "Local"); err != nil || src != ZoneFromUTC {
		t.Errorf(`"Local" as a stored device zone: got src %q err %v, want the UTC fallback`, src, err)
	}
}

func TestResolveLocalOrdinaryTimeIsItselfInItsZone(t *testing.T) {
	berlin := mustZone(t, "Europe/Berlin")
	// 2026-07-15 14:30 Berlin is CEST (+02:00): 12:30 UTC. Pinned by hand,
	// not computed by the function under test.
	r := ResolveLocal(berlin, time.Date(2026, 7, 15, 14, 30, 0, 0, time.UTC))
	if r.Edge != EdgeNormal {
		t.Errorf("edge = %v, want EdgeNormal", r.Edge)
	}
	if want := time.Date(2026, 7, 15, 12, 30, 0, 0, time.UTC); !r.Instant.Equal(want) {
		t.Errorf("instant = %s, want %s", r.Instant.Format(time.RFC3339), want.Format(time.RFC3339))
	}
}

// 2026-11-01, America/New_York: the clock falls back at 05:00 UTC from 02:00
// EDT to 01:00 EST, so 01:30 appears on a clock face twice — at 05:30 UTC
// and again at 06:30 UTC. The documented rule takes the earlier occurrence:
// a reminder that rings an hour early costs a shrug, one that rings an hour
// late can cost a flight.
func TestResolveLocalAmbiguousFallBackTakesTheEarlierOccurrence(t *testing.T) {
	ny := mustZone(t, "America/New_York")
	first := time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC)
	second := time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC)
	for _, inst := range []time.Time{first, second} {
		if got := inst.In(ny); got.Hour() != 1 || got.Minute() != 30 {
			t.Fatalf("the fall-back moved: %s shows %s in New York, not 01:30 — this test's date needs updating",
				inst.Format(time.RFC3339), got.Format(time.RFC3339))
		}
	}

	r := ResolveLocal(ny, time.Date(2026, 11, 1, 1, 30, 0, 0, time.UTC))
	if r.Edge != EdgeAmbiguous {
		t.Errorf("edge = %v, want EdgeAmbiguous", r.Edge)
	}
	if !r.Instant.Equal(first) {
		t.Errorf("instant = %s, want the earlier occurrence %s",
			r.Instant.Format(time.RFC3339), first.Format(time.RFC3339))
	}
}

// The same rule on Europe's fall-back calendar, so what is pinned is the
// rule and not one zone's table: 2026-10-25, London, 01:30 twice, the BST
// reading wins.
func TestResolveLocalAmbiguousOnASecondZone(t *testing.T) {
	london := mustZone(t, "Europe/London")
	// The jump is at 01:00 UTC: before it the clock reads BST, after it GMT.
	if got := time.Date(2026, 10, 25, 0, 30, 0, 0, time.UTC).In(london); got.Hour() != 1 || got.Format("MST") != "BST" {
		t.Fatalf("the fall-back moved: 00:30 UTC shows %s in London, want 01:30 BST before the jump",
			got.Format("15:04 MST"))
	}
	r := ResolveLocal(london, time.Date(2026, 10, 25, 1, 30, 0, 0, time.UTC))
	if r.Edge != EdgeAmbiguous {
		t.Fatalf("edge = %v, want EdgeAmbiguous", r.Edge)
	}
	if want := time.Date(2026, 10, 25, 0, 30, 0, 0, time.UTC); !r.Instant.Equal(want) {
		t.Errorf("instant = %s, want %s (01:30 BST, the first occurrence)",
			r.Instant.Format(time.RFC3339), want.Format(time.RFC3339))
	}
}

// 2026-03-29, Europe/Berlin: the clock springs from 02:00 CET to 03:00 CEST
// at 01:00 UTC, so 02:30 never appears on a clock face. The documented rule
// shifts it forward by the jump: the reminder rings when the clock shows
// 03:30 CEST, which is 01:30 UTC.
func TestResolveLocalNonexistentSpringForwardShiftsForward(t *testing.T) {
	berlin := mustZone(t, "Europe/Berlin")
	jump := time.Date(2026, 3, 29, 1, 0, 0, 0, time.UTC)
	if got := jump.In(berlin); got.Hour() != 3 || got.Minute() != 0 {
		t.Fatalf("the spring-forward moved: %s shows %s in Berlin, not 03:00 — this test's date needs updating",
			jump.Format(time.RFC3339), got.Format(time.RFC3339))
	}

	r := ResolveLocal(berlin, time.Date(2026, 3, 29, 2, 30, 0, 0, time.UTC))
	if r.Edge != EdgeNonexistent {
		t.Errorf("edge = %v, want EdgeNonexistent", r.Edge)
	}
	want := time.Date(2026, 3, 29, 1, 30, 0, 0, time.UTC)
	if !r.Instant.Equal(want) {
		t.Errorf("instant = %s, want %s", r.Instant.Format(time.RFC3339), want.Format(time.RFC3339))
	}
	if got := r.Instant.In(berlin); got.Hour() != 3 || got.Minute() != 30 {
		t.Errorf("the resolved instant shows %s on that night's Berlin clock, want 03:30", got.Format("15:04"))
	}
}

// The same rule on the American spring-forward calendar: 2026-03-08, New
// York, 02:30 never happened, resolves to 03:30 EDT — 07:30 UTC.
func TestResolveLocalNonexistentOnASecondZone(t *testing.T) {
	ny := mustZone(t, "America/New_York")
	if got := time.Date(2026, 3, 8, 7, 0, 0, 0, time.UTC).In(ny); got.Hour() != 3 {
		t.Fatalf("the spring-forward moved: 07:00 UTC shows %s in New York, want 03:00 EDT after the jump", got.Format("15:04"))
	}
	r := ResolveLocal(ny, time.Date(2026, 3, 8, 2, 30, 0, 0, time.UTC))
	if r.Edge != EdgeNonexistent {
		t.Fatalf("edge = %v, want EdgeNonexistent", r.Edge)
	}
	if want := time.Date(2026, 3, 8, 7, 30, 0, 0, time.UTC); !r.Instant.Equal(want) {
		t.Errorf("instant = %s, want %s", r.Instant.Format(time.RFC3339), want.Format(time.RFC3339))
	}
}

// UTC is the fallback zone and can have no edges at all: every wall time
// there is exactly one instant.
func TestResolveLocalUTCHasNoEdges(t *testing.T) {
	r := ResolveLocal(time.UTC, time.Date(2026, 11, 1, 1, 30, 0, 0, time.UTC))
	if r.Edge != EdgeNormal || !r.Instant.Equal(time.Date(2026, 11, 1, 1, 30, 0, 0, time.UTC)) {
		t.Errorf("UTC produced %s (edge %v); a zone with no transitions cannot have edge cases",
			r.Instant.Format(time.RFC3339), r.Edge)
	}
}

func TestParseReminderWallClockShapes(t *testing.T) {
	for _, in := range []string{"2026-11-27T09:00", " 2026-11-27T09:00 ", "2026-11-27T09:00:30"} {
		got, err := ParseReminderWallClock(in)
		if err != nil {
			t.Errorf("%q refused: %v", in, err)
			continue
		}
		if got.Year() != 2026 || got.Month() != 11 || got.Day() != 27 || got.Hour() != 9 {
			t.Errorf("%q read as %v", in, got)
		}
	}
	for _, in := range []string{"", "2026-11-27", "09:00", "2026-11-27 09:00",
		"2026-11-27T09:00Z", "2026-11-27T09:00+01:00", "27.11.2026 09:00"} {
		if got, err := ParseReminderWallClock(in); err == nil {
			t.Errorf("%q accepted as %v; an instant or a malformed shape must be refused, not honoured", in, got)
		}
	}
}

// SetReminder is Set with a resolved instant in place of a duration: the
// same arm path onto the same file, with kind, zone and zone source stored
// beside the instant — the instant resolved once at creation, the zone and
// source kept only to say later how it was read.
func TestSetReminderStoresTheKindTheZoneAndItsSource(t *testing.T) {
	r := newRig(t)
	conv := r.conversation(t)
	deadline := r.clock.Now().Add(90 * time.Minute)

	rem, err := r.sched.SetReminder(conv, "call the embassy", deadline, "Europe/Berlin", ZoneFromCall)
	if err != nil {
		t.Fatalf("SetReminder: %v", err)
	}
	if rem.Kind != KindReminder || rem.Zone != "Europe/Berlin" || rem.ZoneSource != ZoneFromCall {
		t.Errorf("row = %+v, want kind reminder, Europe/Berlin from the call", rem)
	}
	if !rem.Deadline.Equal(deadline.Truncate(time.Millisecond)) {
		t.Errorf("deadline %s, want the resolved instant %s", rem.Deadline, deadline)
	}

	// The row on disk carries the kind and the source in the words the file
	// documents: one file for both kinds means the file says which is which.
	var onDisk []map[string]any
	if err := json.Unmarshal(r.file(t), &onDisk); err != nil {
		t.Fatalf("the file does not parse: %v\n%s", err, r.file(t))
	}
	if len(onDisk) != 1 || onDisk[0]["kind"] != "reminder" ||
		onDisk[0]["zone"] != "Europe/Berlin" || onDisk[0]["zone_source"] != "override" {
		t.Errorf("stored row = %v, want kind reminder, zone Europe/Berlin, zone_source override", onDisk[0])
	}

	// And Set, beside it, is explicitly the other kind now.
	if tr, err := r.sched.Set(conv, "kettle", 5*time.Minute); err != nil || tr.Kind != KindTimer {
		t.Errorf("Set after SetReminder: %+v, %v", tr, err)
	}
}

func TestSetReminderRefusals(t *testing.T) {
	r := newRig(t)
	now := r.clock.Now()

	for name, call := range map[string]func() error{
		"empty label": func() error {
			_, err := r.sched.SetReminder("c", "", now.Add(time.Hour), "UTC", ZoneFromUTC)
			return err
		},
		"unloadable zone": func() error {
			_, err := r.sched.SetReminder("c", "x", now.Add(time.Hour), "Mars/Olympus_Mons", ZoneFromCall)
			return err
		},
		"Local zone": func() error {
			_, err := r.sched.SetReminder("c", "x", now.Add(time.Hour), "Local", ZoneFromCall)
			return err
		},
		"unknown source": func() error {
			_, err := r.sched.SetReminder("c", "x", now.Add(time.Hour), "UTC", ZoneSource("vibes"))
			return err
		},
		"zero instant": func() error {
			_, err := r.sched.SetReminder("c", "x", time.Time{}, "UTC", ZoneFromUTC)
			return err
		},
	} {
		if err := call(); err == nil {
			t.Errorf("%s: accepted", name)
		} else if !strings.HasPrefix(err.Error(), "set_reminder:") {
			t.Errorf("%s: error does not name the tool: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(r.dir, timersFileName)); err == nil {
		t.Error("a refusal wrote the file")
	}
	if got := r.warns.drain(); len(got) != 0 {
		t.Errorf("a clean refusal warned: %v", got)
	}
}

// The past rule at its stated bound: ReminderPastGrace of lateness still
// rings — as the next occurrence, and late — and one millisecond further is
// refused. The refusal names the instant it refused, which is what lets the
// model correct a wrong reading instead of asking the person to guess which
// zone went wrong.
func TestSetReminderPastBoundIsTheStatedGraceAndRefusesNamingTheInstant(t *testing.T) {
	r := newRig(t)
	now := r.clock.Now()

	edge := now.Add(-ReminderPastGrace)
	if _, err := r.sched.SetReminder("c", "just made it", edge, "UTC", ZoneFromUTC); err != nil {
		t.Errorf("an instant exactly %s old refused: %v", ReminderPastGrace, err)
	}

	missed := now.Add(-ReminderPastGrace - time.Millisecond)
	_, err := r.sched.SetReminder("c", "too late", missed, "UTC", ZoneFromUTC)
	if err == nil {
		t.Fatalf("an instant %s+1ms old accepted", ReminderPastGrace)
	}
	if !strings.Contains(err.Error(), "in the past") ||
		!strings.Contains(err.Error(), missed.Format(time.RFC3339)) {
		t.Errorf("the refusal does not name the instant it refused: %v", err)
	}

	var onDisk []map[string]any
	if err := json.Unmarshal(r.file(t), &onDisk); err != nil {
		t.Fatalf("the file does not parse: %v", err)
	}
	if len(onDisk) != 1 {
		t.Errorf("the refusal wrote a row: %v", onDisk)
	}
}

// The horizon rule, same shape: the stated day out is accepted, further is
// refused naming the horizon, and nothing near it is truncated.
func TestSetReminderHorizonIsStatedAndEnforcedNotTruncated(t *testing.T) {
	r := newRig(t)
	now := r.clock.Now()

	if _, err := r.sched.SetReminder("c", "next year's self", now.Add(MaxReminderHorizon), "UTC", ZoneFromUTC); err != nil {
		t.Errorf("exactly the horizon out refused: %v", err)
	}
	_, err := r.sched.SetReminder("c", "beyond", now.Add(MaxReminderHorizon+time.Second), "UTC", ZoneFromUTC)
	if err == nil {
		t.Fatal("past the horizon accepted")
	}
	if !strings.Contains(err.Error(), "365") || !strings.Contains(err.Error(), "not set") {
		t.Errorf("the refusal does not name the horizon or say nothing was set: %v", err)
	}
}

// The life of one reminder through the rules that matter at the end: set
// across Berlin's spring-forward on a device zone, it waits out a restart,
// rings on time when its moment comes (no lateness claimed that was not
// earned), and rings late — saying so — after an outage carried it past its
// deadline. The reminder's own wording each time: the word reminder, the
// label, and the time as the zone the person set it in would show it.
func TestReminderRingsInItsZoneOnTimeAndLateAndSurvivesRestarts(t *testing.T) {
	berlin := mustZone(t, "Europe/Berlin")
	r := newRig(t)
	conv := r.conversation(t)
	now := r.clock.Now() // 2026-02-11 09:30 UTC, winter: Berlin is CET (+01:00)

	// An on-time reminder one hour out, and one across the spring-forward —
	// the person said 02:30, which never happened; ResolveLocal moved it to
	// 03:30 CEST, 01:30 UTC on 2026-03-29.
	train, err := r.sched.SetReminder(conv, "train", now.Add(time.Hour), "Europe/Berlin", ZoneFromDevice)
	if err != nil {
		t.Fatalf("SetReminder train: %v", err)
	}
	resolved := ResolveLocal(berlin, time.Date(2026, 3, 29, 2, 30, 0, 0, time.UTC))
	if resolved.Edge != EdgeNonexistent {
		t.Fatalf("the fixture is no longer across a gap: edge %v", resolved.Edge)
	}
	embassy, err := r.sched.SetReminder(conv, "call the embassy", resolved.Instant, "Europe/Berlin", ZoneFromDevice)
	if err != nil {
		t.Fatalf("SetReminder embassy: %v", err)
	}

	// A process that comes up before the first deadline: nothing rings, both
	// rows are still pending against the stored instants — future reminders
	// stay scheduled, exactly as timers do.
	rest := r.scheduler()
	rest.Tick(context.Background())
	if got := len(r.notify.all()); got != 0 {
		t.Errorf("a process that merely read the file fired %d things", got)
	}
	list := rest.List(conv)
	if len(list) != 2 || list[0].ID != train.ID || !list[0].Deadline.Equal(train.Deadline) ||
		list[1].Deadline.Equal(embassy.Deadline) == false {
		t.Fatalf("after a pre-deadline restart, List = %+v, want both reminders at their stored instants", list)
	}

	// On time, to the tick: rings with the Berlin wall time and no claim of
	// lateness. 10:30 UTC is 11:30 CET.
	r.clock.Advance(time.Hour)
	r.sched.Tick(context.Background())
	if got := len(r.notify.all()); got != 1 {
		t.Fatalf("after the train's deadline passed, %d notifications, want 1", got)
	}
	wantOnTime := `reminder-up: "train" (set for 2026-02-11 11:30 Europe/Berlin)`
	n := r.notify.all()[0]
	if n.text != wantOnTime || n.conversation != conv || n.timerID != train.ID {
		t.Errorf("the train rang as %+v, want %q for %s", n, wantOnTime, train.ID)
	}
	if n.kind != KindReminder {
		t.Errorf("the handoff to push carried kind %q, want %q: the payload says what woke the phone because this row said so", n.kind, KindReminder)
	}
	if entries := mustEntries(t, r, conv); len(entries) != 1 || entries[0].Content != wantOnTime {
		t.Errorf("entries = %q, want the one on-time reminder line", contents(entries))
	}

	// The outage: the clock jumps past the embassy deadline. A new process
	// starting now rings it once, late, and says how late — 30 minutes past
	// what Berlin's clock showed as 03:30.
	r.clock.Advance(embassy.Deadline.Sub(r.clock.Now()) + 30*time.Minute)
	late := r.scheduler()
	late.Tick(context.Background())
	if got := len(r.notify.all()); got != 2 {
		t.Fatalf("the overdue reminder fired %d notifications in, want the second one", got)
	}
	wantLate := `reminder-up: "call the embassy" (set for 2026-03-29 03:30 Europe/Berlin, fired 30m late)`
	n = r.notify.all()[1]
	if n.text != wantLate || n.timerID != embassy.ID || n.kind != KindReminder {
		t.Errorf("the embassy reminder rang as %+v, want %q as a reminder", n, wantLate)
	}
	entries := mustEntries(t, r, conv)
	if len(entries) != 2 || entries[1].Content != wantLate {
		t.Errorf("entries = %q, want the late reminder line second", contents(entries))
	}

	// And once means once: a third process rings nothing further, and the
	// file has pruned both rows.
	third := r.scheduler()
	third.Tick(context.Background())
	if got := len(r.notify.all()); got != 2 {
		t.Errorf("%d notifications after a third start, want the two that already rang", got)
	}
	if strings.Contains(string(r.file(t)), "embassy") {
		t.Errorf("the fired reminder survived its prune:\n%s", r.file(t))
	}
}

// One list, one cancel, both kinds: a conversation holding a timer and a
// reminder sees both from List in deadline order, each row carrying its
// kind, and Cancel stops either by id through the same path.
func TestListAndCancelCoverBothKinds(t *testing.T) {
	r := newRig(t)
	conv := r.conversation(t)
	now := r.clock.Now()

	tr, err := r.sched.Set(conv, "kettle", time.Hour)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	rem, err := r.sched.SetReminder(conv, "train", now.Add(30*time.Minute), "Europe/Berlin", ZoneFromDevice)
	if err != nil {
		t.Fatalf("SetReminder: %v", err)
	}

	list := r.sched.List(conv)
	if len(list) != 2 || list[0].ID != rem.ID || list[1].ID != tr.ID {
		t.Fatalf("List = %+v, want the reminder (earlier) then the timer", list)
	}
	if list[0].Kind != KindReminder || list[1].Kind != KindTimer {
		t.Errorf("the list does not carry the kind: %s then %s", list[0].Kind, list[1].Kind)
	}

	got, err := r.sched.Cancel(rem.ID)
	if err != nil || got.ID != rem.ID || got.Kind != KindReminder {
		t.Fatalf("cancelling a reminder: %+v, %v", got, err)
	}
	list = r.sched.List(conv)
	if len(list) != 1 || list[0].ID != tr.ID {
		t.Errorf("after cancelling the reminder, List = %+v, want only the timer", list)
	}
	if _, err := r.sched.Cancel(tr.ID); err != nil {
		t.Fatalf("cancelling the timer: %v", err)
	}
	if list := r.sched.List(conv); len(list) != 0 {
		t.Errorf("after cancelling both, List = %+v, want empty", list)
	}
	// The shared refusal wording is the timer's, unchanged: the model knows
	// it from set_timer's world and a reminder id is refused in the same
	// words for the same reasons.
	if _, err := r.sched.Cancel(rem.ID); err == nil || !strings.Contains(err.Error(), rem.ID) {
		t.Errorf("cancelling a cancelled reminder = %v, want the by-name refusal", err)
	}
}

// EntryTextFor is the wording picker: a row of no kind at all — a file
// written before reminders existed — still rings as a timer, a reminder
// rings as itself with and without the lateness clause, and a stored zone
// that no longer loads shows the instant in UTC rather than failing or
// lying.
func TestEntryTextForPicksByKindAndSurvivesARottenZone(t *testing.T) {
	berlin := mustZone(t, "Europe/Berlin")
	deadline := time.Date(2026, 7, 15, 12, 30, 0, 0, time.UTC)

	if got := EntryTextFor(Timer{Label: "kettle"}, deadline); got != `timer-up: "kettle"` {
		t.Errorf("kindless row = %q, want the timer wording", got)
	}
	if got := EntryTextFor(Timer{Label: "kettle", Kind: KindTimer}, deadline); got != `timer-up: "kettle"` {
		t.Errorf("timer row = %q, want the timer wording", got)
	}
	want := `reminder-up: "train" (set for 2026-07-15 14:30 Europe/Berlin)`
	row := Timer{Label: "train", Kind: KindReminder, Deadline: deadline, Zone: berlin.String()}
	if got := EntryTextFor(row, deadline.Add(20*time.Second)); got != want {
		t.Errorf("reminder row, ringing on time = %q, want %q", got, want)
	}
	if got := EntryTextFor(row, deadline.Add(2*time.Hour+10*time.Minute)); got !=
		`reminder-up: "train" (set for 2026-07-15 14:30 Europe/Berlin, fired 2h10m late)` {
		t.Errorf("late reminder = %q, want the 2h10m wording", got)
	}
	if got := EntryTextFor(row, deadline.Add(26*time.Hour)); got !=
		`reminder-up: "train" (set for 2026-07-15 14:30 Europe/Berlin, fired 1d2h late)` {
		t.Errorf("day-scale lateness = %q, want the 1d2h wording", got)
	}
	// The zone rotted (a tzdata fact moved under a stored row): the instant
	// is still true, so show it in UTC and say UTC.
	if got := EntryTextFor(Timer{Label: "train", Kind: KindReminder, Deadline: deadline, Zone: "Nowhere/No_Such"}, deadline); got !=
		`reminder-up: "train" (set for 2026-07-15 12:30 UTC)` {
		t.Errorf("rotten zone rendered %q, want the honest UTC rendering", got)
	}
}

// A file that pre-dates reminders loads unchanged and rings unchanged: every
// row is a timer, the wording is the timer's, the fire is the fire. This is
// the compatibility half of "reminders and timers share one durable store".
func TestPreReminderFileStillRingsAsTimers(t *testing.T) {
	r := newRig(t)
	conv := r.conversation(t)

	pre := `[{"id":"t1","conversation":"` + conv + `","deadline":"2026-02-11T09:30:00Z","label":"kettle","fired":false}]`
	if err := os.WriteFile(filepath.Join(r.dir, timersFileName), []byte(pre), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	r.sched.Tick(context.Background())

	if got := r.notify.all(); len(got) != 1 || got[0].text != `timer-up: "kettle"` {
		t.Errorf("a pre-reminder timer rang as %v, want the timer wording", got)
	}
	if entries := mustEntries(t, r, conv); len(entries) != 1 || entries[0].Content != `timer-up: "kettle"` {
		t.Errorf("entries = %q, want the one timer line", contents(entries))
	}
	if got := r.warns.drain(); len(got) != 0 {
		t.Errorf("a pre-reminder file warned: %v", got)
	}
}

// A row of a kind neither timer nor reminder is damage the same way a torn
// file is: start over with a warning, and never ring something the schedule
// cannot classify.
func TestUnknownKindStartsOverLikeDamage(t *testing.T) {
	r := newRig(t)

	body := `[{"id":"t1","conversation":"conv1","deadline":"2026-02-11T10:00:00Z","label":"x","fired":false,"kind":"alarm"}]`
	if err := os.WriteFile(filepath.Join(r.dir, timersFileName), []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if list := r.sched.List("conv1"); len(list) != 0 {
		t.Errorf("an unclassifiable kind scheduled something: %+v", list)
	}
	if got := r.warns.drain(); len(got) == 0 {
		t.Error(`a row of kind "alarm" loaded without a warning`)
	}
}

// ---------------------------------------------------------------------------
// "An instant is an instant": a reminder whose deadline was resolved at
// creation rings at exactly that instant, whatever zone the firing process
// runs under and whatever the stored zone field says afterwards. The
// process-zone half cannot be tested by setting TZ here — Go freezes
// time.Local at init, before any test can move it — so the test re-executes
// the test binary as a child whose TZ is a deliberate contradiction
// (Asia/Tokyo, +09:00 all year, no DST) and lets that child run the
// scheduler over the same files. A child fails by exiting non-zero, which
// fails the parent; the parent then verifies out of band that the child
// really rang, so the pair cannot pass by the child doing nothing.

const (
	// childEnvDir and its companions hand the re-executed child the rig to
	// resume: the data dir, the conversation, the reminder row, and the
	// instant the parent resolved at creation.
	childEnvDir      = "ORC_TIMERS_CHILD_DIR"
	childEnvConv     = "ORC_TIMERS_CHILD_CONV"
	childEnvID       = "ORC_TIMERS_CHILD_ID"
	childEnvDeadline = "ORC_TIMERS_CHILD_DEADLINE"
)

func TestReminderSetUnderOneProcessZoneRingsAtThatInstantUnderAnother(t *testing.T) {
	if dir := os.Getenv(childEnvDir); dir != "" {
		runFiringUnderForeignZone(t, dir, os.Getenv(childEnvConv), os.Getenv(childEnvID), os.Getenv(childEnvDeadline))
		return
	}

	r := newRig(t)
	conv := r.conversation(t)
	berlin := mustZone(t, "Europe/Berlin")

	// The fixture is the one the file already pins by hand: 2026-03-29
	// 02:30 in Berlin — the missing hour — resolved once, at creation, to
	// 01:30 UTC. That instant, not the wall time, is what the Tokyo-zone
	// child below must ring: a process that consulted its own zone for the
	// 02:30 would ring 17:30 UTC the day before, and one that re-read the
	// stored zone as a deadline would ring 16:30 UTC the same day.
	resolved := ResolveLocal(berlin, time.Date(2026, 3, 29, 2, 30, 0, 0, time.UTC))
	if resolved.Edge != EdgeNonexistent {
		t.Fatalf("the fixture is no longer across the gap: edge %v", resolved.Edge)
	}
	rem, err := r.sched.SetReminder(conv, "call the embassy", resolved.Instant, "Europe/Berlin", ZoneFromDevice)
	if err != nil {
		t.Fatalf("SetReminder: %v", err)
	}
	if want := time.Date(2026, 3, 29, 1, 30, 0, 0, time.UTC); !rem.Deadline.Equal(want) {
		t.Fatalf("the created reminder holds %s, want %s", rem.Deadline, want)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run", "^"+t.Name()+"$")
	// The contradiction. The child's machine zone is Tokyo while the row's
	// zone is Berlin and its deadline speaks in UTC; "Local" is refused
	// everywhere a zone is resolved, and here it must not bend the fire
	// either.
	cmd.Env = append(os.Environ(),
		"TZ=Asia/Tokyo",
		childEnvDir+"="+r.dir,
		childEnvConv+"="+conv,
		childEnvID+"="+rem.ID,
		childEnvDeadline+"="+rem.Deadline.UTC().Format(time.RFC3339Nano),
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the Tokyo-zone child failed: %v\n%s", err, out)
	}

	// The child's word is not enough: the parent re-reads the files and
	// finds the row pruned and the fired line in the log, so a child that
	// rang nothing could not have passed.
	if strings.Contains(string(r.file(t)), rem.ID) {
		t.Errorf("the fired reminder survived in the file after the child's tick:\n%s", r.file(t))
	}
	entries := mustEntries(t, r, conv)
	want := `reminder-up: "call the embassy" (set for 2026-03-29 03:30 Europe/Berlin)`
	if len(entries) != 1 || entries[0].Content != want {
		t.Errorf("the log holds %q, want the one Berlin reading of the stored instant %q", contents(entries), want)
	}
	if warns := r.warns.drain(); len(warns) != 0 {
		t.Errorf("the parent's half of the run said things: %v", warns)
	}
}

// runFiringUnderForeignZone is the child side: a fresh scheduler over the
// parent's data dir, in a process whose TZ is Tokyo. Its assertions are the
// criterion — the stored instant is what rings, nothing re-derived — and
// its failure is the parent's failure.
func runFiringUnderForeignZone(t *testing.T, dir, conv, id, at string) {
	// The setup proof first: if TZ did not reach this process, everything
	// below is just another same-zone restart and passes for nothing.
	if got := time.Local.String(); got != "Asia/Tokyo" {
		t.Fatalf("the child's local zone is %s (TZ=%q): the parent's TZ did not take effect, so this run proves nothing",
			got, os.Getenv("TZ"))
	}
	deadline, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		t.Fatalf("parse deadline %q: %v", at, err)
	}
	// The contradiction made visible: the stored instant reads 10:30 on a
	// Tokyo clock, while the Berlin wall time that created it (02:30) would
	// be a different instant entirely in this zone. Neither reading may
	// move the deadline.
	if got := deadline.In(time.Local).Format("2006-01-02 15:04"); got != "2026-03-29 10:30" {
		t.Fatalf("fixture drift: the stored instant reads %s in Tokyo, want 2026-03-29 10:30", got)
	}

	clock := &fakeClock{t: deadline.Add(-time.Second)}
	notified := newNotifyRecorder()
	warns := &warnRecorder{}
	s := New(dir, store.New(dir))
	s.Now = clock.Now
	s.Warn = warns.logf
	s.Notify = notified.notify

	list := s.List(conv)
	if len(list) != 1 || list[0].ID != id || !list[0].Deadline.Equal(deadline) {
		t.Fatalf("the Tokyo-zone process resumed %+v, want %s at %s", list, id, deadline)
	}

	// A second before the instant: nothing rings. The deadline is the
	// stored instant, not a zone-shifted approximation of it, so no zone
	// this process speaks can make the bell early.
	s.Tick(context.Background())
	if got := len(notified.all()); got != 0 {
		t.Fatalf("the reminder rang a second before the stored instant under a foreign process zone: %+v", notified.all())
	}

	clock.Advance(time.Second)
	s.Tick(context.Background())
	got := notified.all()
	if len(got) != 1 {
		t.Fatalf("%d notifications at the stored instant, want 1", len(got))
	}
	want := `reminder-up: "call the embassy" (set for 2026-03-29 03:30 Europe/Berlin)`
	if got[0].text != want || got[0].timerID != id || got[0].kind != KindReminder {
		t.Errorf("the child rang %+v, want %q as a reminder — the display zone is the stored one, never the process's", got[0], want)
	}
	if n := len(s.List(conv)); n != 0 {
		t.Errorf("%d rows still pending after the fire", n)
	}
	if lines := warns.drain(); len(lines) != 0 {
		t.Errorf("the child's fire said things: %v", lines)
	}
}

// The other half of "an instant is an instant": change the stored zone
// after creation — to another perfectly loadable zone, which is the
// interesting direction; a rotted one already has its display test — and
// the deadline does not move by a nanosecond. The fire walks the original
// instant, and only the face of the fired line changes: 01:30 UTC read as
// Berlin said 03:30 and reads as Tokyo says 10:30. Display follows the zone;
// the deadline follows creation.
func TestStoredZoneChangedAfterCreationNeverMovesTheInstant(t *testing.T) {
	r := newRig(t)
	conv := r.conversation(t)
	berlin := mustZone(t, "Europe/Berlin")
	resolved := ResolveLocal(berlin, time.Date(2026, 3, 29, 2, 30, 0, 0, time.UTC))
	if resolved.Edge != EdgeNonexistent {
		t.Fatalf("the fixture is no longer across the gap: edge %v", resolved.Edge)
	}
	rem, err := r.sched.SetReminder(conv, "call the embassy", resolved.Instant, "Europe/Berlin", ZoneFromDevice)
	if err != nil {
		t.Fatalf("SetReminder: %v", err)
	}

	onDisk := string(r.file(t))
	if !strings.Contains(onDisk, `"zone": "Europe/Berlin"`) {
		t.Fatalf("the stored row does not name Berlin:\n%s", onDisk)
	}
	if err := os.WriteFile(filepath.Join(r.dir, timersFileName),
		[]byte(strings.ReplaceAll(onDisk, `"Europe/Berlin"`, `"Asia/Tokyo"`)), 0o600); err != nil {
		t.Fatalf("rewrite: %v", err)
	}

	rest := r.scheduler()
	list := rest.List(conv)
	if len(list) != 1 || list[0].Zone != "Asia/Tokyo" || !list[0].Deadline.Equal(rem.Deadline) {
		t.Fatalf("after rewriting the zone, List = %+v, want the same instant %s displayed in Asia/Tokyo",
			list, rem.Deadline)
	}

	// Step the clock up to the original deadline from a second out: the
	// rewritten zone cannot pull the fire earlier or push it later.
	r.clock.Advance(rem.Deadline.Add(-time.Second).Sub(r.clock.Now()))
	rest.Tick(context.Background())
	if got := len(r.notify.all()); got != 0 {
		t.Fatalf("the reminder rang a second before its original instant: %+v", r.notify.all())
	}
	r.clock.Advance(time.Second)
	rest.Tick(context.Background())
	got := r.notify.all()
	if len(got) != 1 {
		t.Fatalf("%d notifications at the original instant, want 1", len(got))
	}
	want := `reminder-up: "call the embassy" (set for 2026-03-29 10:30 Asia/Tokyo)`
	if got[0].text != want || got[0].kind != KindReminder {
		t.Errorf("the rewritten reminder rang %+v, want %q — the same instant, a new face", got[0], want)
	}
}

// contents words entries for failure messages: the reader wants the content,
// not a struct dump.
func contents(entries []store.Entry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Content)
	}
	return out
}
