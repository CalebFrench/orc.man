// Package timers is the durable timer scheduler: the set_timer tool's promise
// that a duration outlives the process that heard it.
//
// # The shape on disk
//
// The whole schedule is one JSON array at <data_dir>/timers.json, 0600,
// rewritten whole through a temp file and a rename — the discipline of
// internal/push's VAPID key file and subscription table, for the same reason
// those files have it: the file is the server's memory of timers nobody has
// rung yet, and a torn write there must not become a timer that fires twice
// or never. One element of the array is a Timer, documented at its type:
// id, conversation, deadline, label, fired, kind, and — for a reminder —
// the zone its local time was read in and where that zone came from.
// Timers and reminders share this one file and one schedule: one list, one
// cancel, one fan-out, each row carrying which kind it is. A file that does
// not parse is damage, not a locked door — the schedule starts empty with
// one warning, the bargain sessions.json and push_subscriptions.json
// already strike.
//
// # Why a timer is marked before anything is sent
//
// Firing appends one timer entry to the conversation — role timer, event
// rang, joined by its id to the set entry the turn that armed it left
// behind, and carrying the "timer-up" line naming the label as its content,
// so the entry reads as prose and separates from what the assistant types
// the way the offer separates from what the person types — and then hands
// one notification to the push handoff. A log written before this schema
// holds fired lines as ordinary assistant entries with no set half; they
// read on as the text they are. The timer is marked fired, and
// that mark is on disk, before either happens. A crash after the mark can
// therefore lose a notification; it cannot send a second one, because a
// restart reads fired timers out of the file and never schedules them again.
// A notification a person never saw is better than a timer that rang twice,
// and the transcript entry is the durable half of the promise: the
// conversation says the timer went off whether or not a phone heard it.
//
// # Clocks
//
// Every comparison runs against Now, which a test injects and production
// leaves as time.Now in UTC — the same dial internal/delivery carries. A
// restart resumes a timer against its original deadline rather than a fresh
// duration: a five-minute timer set two minutes before a restart has three
// minutes left, and one whose deadline passed while the server was down
// fires on the start that reads it. Run's first act is a tick for exactly
// that reason, and the tick is what a test drives with its own clock, so no
// test of a five-minute timer sleeps five minutes.
//
// # Conversations that go away
//
// A timer belongs to a conversation, and deleting a conversation removes its
// pending timers (RemoveConversation, which the delete endpoint calls after
// the store). A fire that races the delete anyway loses on the store's own
// per-conversation lock: the append answers ErrNotFound, the timer is
// dropped, and nothing is logged — the delete was the person's decision, and
// a scheduler that recreated the directory or complained about losing the
// race would undo it. The same quiet applies through the push handoff: the
// worker skips a conversation that has gone missing between fire and
// delivery (see internal/push's deliverTimer).
package timers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"orc.man/internal/store"
)

const (
	// MaxDuration is the farthest out a timer may be set: 24 hours. The bound
	// is stated in the tool's schema and in the refusal, so a model that
	// asks for a week hears the number rather than guessing at it. A week of
	// waiting belongs to a scheduler with calendars; this one rings bells.
	MaxDuration = 24 * time.Hour

	// DefaultInterval is how often Run's ticker walks the schedule when
	// Interval is unset. Half a second keeps a fired timer within half a
	// second of its deadline; a walk is an in-memory slice and nothing else,
	// so it costs nothing while there is nothing due.
	DefaultInterval = 500 * time.Millisecond

	// timersFileName is the schedule file inside data_dir.
	timersFileName = "timers.json"

	// timersTempPattern names the rewrite's temp file, in the data dir itself
	// so the rename never crosses a filesystem.
	timersTempPattern = timersFileName + ".tmp-*"
)

// Timer is one scheduled wake-up, and its JSON tags are the persisted shape
// at <data_dir>/timers.json — the whole of what a restart needs to resume
// it, and nothing a resumed process has to re-derive:
//
//   - id: the timer's short id (store.NewID's shape), what set_timer returns,
//     what cancel_timer names, and what a notification carries so a tap can
//     be traced to the bell that rang.
//   - conversation: the conversation the entry lands in when it fires.
//   - deadline: the absolute UTC instant it rings at, stored rather than a
//     duration for exactly that reason — the restart resumes against this
//     instant, not against a fresh copy of the original duration.
//   - label: the short name the model gave the timer, shown in the fired
//     entry ("timer-up: <label>") and in the notification.
//   - fired: the mark set before any side effect, and what makes a crash
//     lose a notification instead of duplicating one. A fired timer leaves
//     the file at the first chance — load drops fired entries and a clean
//     fire prunes its own row — so `fired: true` on disk means a crash
//     between the mark and the prune, and says "do not ring this again".
//   - kind: "timer" or "reminder". One schedule holds both — one list, one
//     cancel, one fan-out — and the fired row has to know which wording it
//     rings in. Empty reads as KindTimer: rows written before reminders
//     existed carry no kind, and a reminder is never stored without one.
//   - zone, zone_source: for a reminder, the zone its local time was read
//     in and where that zone came from (device, override, utc). Stored for
//     display and audit only — the deadline was resolved at creation and
//     nothing re-reads these to re-derive it; the fired line converts the
//     stored instant into this zone for showing, which cannot move it. A
//     plain timer has neither.
type Timer struct {
	ID           string     `json:"id"`
	Conversation string     `json:"conversation"`
	Deadline     time.Time  `json:"deadline"`
	Label        string     `json:"label"`
	Fired        bool       `json:"fired"`
	Kind         string     `json:"kind,omitempty"`
	Zone         string     `json:"zone,omitempty"`
	ZoneSource   ZoneSource `json:"zone_source,omitempty"`
}

// EntryText is the fired timer's line: the label named with the
// transcript's own "timer-up" wording, carried as the content of the rang
// entry and as the body of the notification. Reminders ring in
// ReminderEntryText instead, and EntryTextFor picks between the two by the
// row's kind — one pair of functions owns both wordings so the log, the
// notification and the tests cannot describe the same event three ways.
func EntryText(label string) string {
	return fmt.Sprintf("timer-up: %q", label)
}

// Scheduler keeps the timer schedule of one data dir and rings the ones that
// are due.
//
// A Scheduler is safe for concurrent use: the model-turn handler sets and
// cancels while Run's goroutine ticks, one mutex over all of it. The zero
// value is not usable — call New.
type Scheduler struct {
	// Store is the conversation store a fired timer appends its entry to.
	Store *store.Store

	// Now is the clock deadlines are measured against. Injected so a test
	// can fire a five-minute timer in nanoseconds; nil is time.Now in UTC.
	Now func() time.Time

	// Interval is how often Run walks the schedule; zero is DefaultInterval.
	Interval time.Duration

	// Warn receives the lines only an operator reads: a file that will not
	// parse, a rewrite that will not land, a fired entry an append refused.
	// The races a timer can lose deliberately — a conversation deleted from
	// under it — are not here; they end quietly. Defaults to log.Printf,
	// like every other Warn hook in this binary.
	Warn func(format string, v ...any)

	// Notify is the push handoff: called on the scheduler's goroutine, once
	// per fired row, after the entry is in the log. kind is the fired row's
	// Kind — KindTimer or KindReminder — and it rides along because a push
	// payload must say which kind woke the phone, and parsing that out of the
	// entry's wording would make a sentence a contract. main wires it to
	// push.Notifier.NotifyTimer, which returns without waiting for any
	// network. It may be nil, which is a deployment with no browser push at
	// all: the entry is the promise, and this is its echo.
	Notify func(conversationID, timerID, kind, text string)

	path string // <data_dir>/timers.json

	mu     sync.Mutex
	timers []Timer
	loaded bool // the first touch reads the file; later ones use the cache
}

// New returns the scheduler over st at <dataDir>/timers.json. The file need
// not exist: a server that has never been asked for a timer has an empty
// schedule, not a broken one.
func New(dataDir string, st *store.Store) *Scheduler {
	return &Scheduler{Store: st, path: filepath.Join(dataDir, timersFileName)}
}

func (s *Scheduler) warnf(format string, v ...any) {
	if s.Warn != nil {
		s.Warn(format, v...)
		return
	}
	log.Printf(format, v...)
}

func (s *Scheduler) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now().UTC()
}

func (s *Scheduler) interval() time.Duration {
	if s.Interval > 0 {
		return s.Interval
	}
	return DefaultInterval
}

// Set schedules label to ring in conversationID d from the clock's now, and
// returns the timer as stored — id and absolute deadline included, because
// the tool result hands both back to the model.
//
// The two refusals are the bounds, and each names itself: a duration at or
// below zero rings nothing, and anything past MaxDuration is outside what
// this scheduler promises to remember.
func (s *Scheduler) Set(conversationID, label string, d time.Duration) (Timer, error) {
	if label == "" {
		return Timer{}, errors.New("set_timer: a timer needs a label to ring with")
	}
	if d <= 0 {
		return Timer{}, fmt.Errorf("set_timer: the duration has to be greater than 0 seconds, got %s", d)
	}
	if d > MaxDuration {
		return Timer{}, fmt.Errorf("set_timer: %s is past the %s limit for how far out a timer may be set", d, MaxDuration)
	}

	t := Timer{
		ID:           store.NewID(),
		Conversation: conversationID,
		Deadline:     s.now().UTC().Add(d).Truncate(time.Millisecond),
		Label:        label,
		Kind:         KindTimer,
	}
	return s.arm(t)
}

// arm appends an already-built row and puts it on disk, taking the row back
// out of memory if the write fails: what the tool result promised is either
// scheduled everywhere or nowhere. Set and SetReminder both end here, so
// the two kinds cannot drift on how a row lands.
func (s *Scheduler) arm(t Timer) (Timer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.load()
	s.timers = append(s.timers, t)
	if err := s.write(); err != nil {
		s.timers = s.timers[:len(s.timers)-1]
		return Timer{}, err
	}
	return t, nil
}

// Cancel removes the pending timer with this id and returns it. An id that
// is not pending — never set, already fired, already cancelled, already
// deleted along with its conversation — is an error naming the id, which is
// what lets the model (and the person reading its tool result) tell a timer
// it stopped from one that rang on its own.
func (s *Scheduler) Cancel(id string) (Timer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.load()
	for i := range s.timers {
		if s.timers[i].ID != id {
			continue
		}
		if s.timers[i].Fired {
			return Timer{}, fmt.Errorf("cancel_timer: timer %q has already fired", id)
		}
		t := s.timers[i]
		s.timers = append(s.timers[:i], s.timers[i+1:]...)
		if err := s.write(); err != nil {
			return Timer{}, err
		}
		return t, nil
	}
	return Timer{}, fmt.Errorf("cancel_timer: no pending timer %q", id)
}

// List returns the pending timers of one conversation, soonest deadline
// first. Fired and cancelled timers are not pending, and are not here.
func (s *Scheduler) List(conversationID string) []Timer {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.load()
	return pendingOf(s.timers, conversationID)
}

// RemoveConversation drops every timer of one conversation, pending or not,
// and reports how many went. The delete endpoint calls it after the store
// has removed the conversation, so "deleting a conversation removes its
// pending timers" is true of the file and not just of the next fire.
func (s *Scheduler) RemoveConversation(conversationID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.load()
	kept := s.timers[:0:0]
	for _, t := range s.timers {
		if t.Conversation != conversationID {
			kept = append(kept, t)
		}
	}
	removed := len(s.timers) - len(kept)
	if removed == 0 {
		return 0
	}
	s.timers = kept
	if err := s.write(); err != nil {
		s.warnf("timers: drop conversation %s: %v", conversationID, err)
	}
	return removed
}

// Run rings due timers until ctx ends. It ticks once before the first wait,
// which is the whole of "resume pending timers across restart" and "fire
// overdue timers once on start": the load reads the schedule as it is, and
// the first walk rings everything whose deadline has already passed.
func (s *Scheduler) Run(ctx context.Context) {
	s.Tick(ctx)
	ticker := time.NewTicker(s.interval())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.Tick(ctx)
		}
	}
}

// Tick fires every pending timer whose deadline has arrived, at most one
// walk. Exported so a test drives the whole schedule with its own clock and
// never sleeps; Run is what production calls.
func (s *Scheduler) Tick(_ context.Context) {
	now := s.now()
	s.mu.Lock()
	s.load()
	var due []Timer
	for _, t := range s.timers {
		if !t.Fired && !t.Deadline.After(now) {
			due = append(due, t)
		}
	}
	s.mu.Unlock()

	for _, t := range due {
		s.fire(t)
	}
}

// fire rings one timer: mark, append, notify, prune — in that order, and
// the order is the point.
//
// The mark goes first and is on disk before the entry is, so the window that
// can lose a notification (crash between mark and notify) is the only window
// there is, and it cannot duplicate one. The append is the durable half of
// the promise; the notify is its echo. The prune removes the marked row so
// the file holds only what is still owed — and if the prune's write fails,
// the row stays marked, so even the next restart reads it as fired and says
// nothing twice.
func (s *Scheduler) fire(t Timer) {
	if !s.markFired(t.ID) {
		// Cancelled or removed while this fire was in flight. The person
		// spoke first; the timer does not ring.
		return
	}

	text := EntryTextFor(t, s.now())
	if _, err := s.Store.Append(t.Conversation, store.Entry{
		// The fired moment is a timer event, not something the assistant
		// typed: the role and envelope are what the front end reads to draw
		// an event card and what joins this line to the set entry the timer
		// call left in the log. The content stays the human-readable fired
		// line — the same words the notification carries — so an old client
		// or a person reading the raw log loses nothing.
		Role:            store.RoleTimer,
		Author:          store.AuthorApp,
		Content:         text,
		TimerEvent:      store.TimerRang,
		TimerID:         t.ID,
		TimerKind:       t.Kind,
		TimerLabel:      t.Label,
		TimerDeadline:   t.Deadline.UTC().Format(time.RFC3339),
		TimerZone:       t.Zone,
		TimerZoneSource: string(t.ZoneSource),
	}); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// The conversation was deleted between the deadline and this
			// fire. Drop the timer and say nothing: re-creating the
			// directory or logging about the race would undo the delete.
			s.drop(t.ID)
			return
		}
		// Marked fired, entry not written, so no notification either: the
		// one failure mode that costs a person their bell. It is loud
		// because it is not the race above — it is the store refusing a
		// conversation that should be there.
		s.warnf("timer %s in conversation %s: could not append the fired entry: %v; no notification was sent",
			t.ID, t.Conversation, err)
		return
	}

	if s.Notify != nil {
		s.Notify(t.Conversation, t.ID, t.Kind, text)
	}

	if err := s.prune(t.ID); err != nil {
		s.warnf("timers: prune fired timer %s: %v", t.ID, err)
	}
}

// markFired sets the fired mark on the still-pending timer with this id and
// puts that mark on disk, reporting whether this caller was the one that
// marked it. A write failure keeps the in-memory mark — this process will
// not ring it again either way — and is logged rather than swallowed: on a
// restart the row still reads pending, which is the notification-retry case
// the ordering above accepts.
func (s *Scheduler) markFired(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.load()
	for i := range s.timers {
		if s.timers[i].ID != id || s.timers[i].Fired {
			continue
		}
		s.timers[i].Fired = true
		if err := s.write(); err != nil {
			s.warnf("timers: mark %s fired: %v", id, err)
		}
		return true
	}
	return false
}

// prune removes the timer with this id once it is no longer owed anything.
func (s *Scheduler) prune(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.load()
	for i := range s.timers {
		if s.timers[i].ID != id {
			continue
		}
		s.timers = append(s.timers[:i], s.timers[i+1:]...)
		return s.write()
	}
	return nil
}

// drop removes the timer with this id whatever its state, for the paths
// where the timer's conversation has gone and the row is a promise to nobody.
func (s *Scheduler) drop(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.load()
	for i := range s.timers {
		if s.timers[i].ID != id {
			continue
		}
		s.timers = append(s.timers[:i], s.timers[i+1:]...)
		if err := s.write(); err != nil {
			s.warnf("timers: drop %s: %v", id, err)
		}
		return
	}
}

// pendingOf is the pending timers of one conversation in deadline order;
// one helper so List and every test read the same rule.
func pendingOf(all []Timer, conversationID string) []Timer {
	out := make([]Timer, 0, len(all))
	for _, t := range all {
		if !t.Fired && t.Conversation == conversationID {
			out = append(out, t)
		}
	}
	slices.SortFunc(out, func(a, b Timer) int { return a.Deadline.Compare(b.Deadline) })
	return out
}

// load reads the file into the cache, once. A missing file is the empty
// schedule. A file that is not what write could have written is damage, not
// a locked door: empty with one warning naming the file, the bargain
// sessions.json and push_subscriptions.json strike — the next Set rewrites
// the whole file anyway. Fired rows are dropped on the way in rather than
// kept and skipped: "prune or mark fired timers so they do not fire again"
// is this line's half, and it is also what a file edited by hand to clear
// the mark cannot survive past a restart.
func (s *Scheduler) load() {
	if s.loaded {
		return
	}
	s.loaded = true

	b, err := os.ReadFile(s.path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			s.warnf("read timers: %v", err)
		}
		return
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var all []Timer
	if err := dec.Decode(&all); err != nil {
		s.warnf("start over on %s: %v", s.path, err)
		s.timers = nil
		return
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		s.warnf("start over on %s: holds more than the one JSON array it should", s.path)
		s.timers = nil
		return
	}
	pending := make([]Timer, 0, len(all))
	droppedFired := 0
	for i, t := range all {
		if t.ID == "" || t.Conversation == "" || t.Deadline.IsZero() {
			s.warnf("start over on %s: entry %d is not a whole timer", s.path, i)
			s.timers = nil
			return
		}
		switch t.Kind {
		case KindReminder:
			// A reminder keeps its kind, zone and source as written.
		case "", KindTimer:
			// "" is a row written before reminders existed: a timer, and it
			// stays one — the pre-reminder file is not damage.
			t.Kind = KindTimer
		default:
			s.warnf("start over on %s: entry %d is of kind %q, which is neither timer nor reminder", s.path, i, t.Kind)
			s.timers = nil
			return
		}
		if t.Fired {
			droppedFired++
			continue
		}
		pending = append(pending, t)
	}
	s.timers = pending
	// The drop is persisted, not just applied: "prune fired timers" finishes
	// at the first touch of the file after a crash, and a hand edit cannot
	// clear the mark on a row that is no longer there.
	if droppedFired > 0 {
		if err := s.write(); err != nil {
			// The rows stay dropped in memory, so this process will not ring
			// them; the file still says fired, so no other process will want
			// to either. Nothing rings twice; the leftovers are cosmetic.
			s.warnf("timers: prune fired rows on load: %v", err)
		}
	}
}

// write replaces the file atomically: temp file in the data dir (0600 from
// os.CreateTemp whatever the umask, carried onto the result by the rename),
// fsync, rename, fsync of the directory — the same four steps as every other
// table this binary keeps, copied per package on purpose as in auth, authz
// and push. Called with s.mu held, so one rewrite is in flight at a time and
// the rename is the only moment the file is ever in a different state.
func (s *Scheduler) write() error {
	if s.timers == nil {
		s.timers = []Timer{}
	}
	b, err := json.MarshalIndent(s.timers, "", "  ")
	if err != nil {
		return fmt.Errorf("encode timers: %w", err)
	}
	b = append(b, '\n')

	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create data dir for %s: %w", s.path, err)
	}
	tmp, err := os.CreateTemp(dir, timersTempPattern)
	if err != nil {
		return fmt.Errorf("create timers temp: %w", err)
	}
	tmpName := tmp.Name()

	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return fmt.Errorf("write timers temp: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return fmt.Errorf("sync timers temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("close timers temp: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("rename timers %s: %w", s.path, err)
	}
	syncDir(dir)
	return nil
}

// syncDir flushes a directory entry so a rename survives a crash. Best
// effort, and copied per package on purpose, as in auth, authz and push.
func syncDir(dir string) {
	f, err := os.Open(dir)
	if err != nil {
		return
	}
	defer f.Close()
	_ = f.Sync()
}
