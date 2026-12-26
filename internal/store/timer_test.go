package store

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
)

// A timer entry is stored the way a choice is stored: an ordinary line in
// log.jsonl whose envelope — event, id, kind, label, deadline, zone — is
// what joins its halves and what the projection and the front end read.
// These tests put entries through Append and take them back the long way:
// through a second Store over the same root (a restart), and through the
// raw bytes of the log itself, because a field a round-trip test reads back
// from memory was never proven to be on disk under the name the next reader
// will ask for.
func TestTimerEntriesRoundTripThroughTheLog(t *testing.T) {
	st, root := newStore(t)
	m := mustCreate(t, st, "kettle")

	set := mustAppend(t, st, m.ID, Entry{
		Role:          RoleTimer,
		Author:        AuthorApp,
		Content:       `timer set: id kt3f2m7qxa, label "kettle", rings at 2026-03-27T09:00:00Z UTC.`,
		TimerEvent:    TimerSet,
		TimerID:       "kt3f2m7qxa",
		TimerKind:     "timer",
		TimerLabel:    "kettle",
		TimerDeadline: "2026-03-27T09:00:00Z",
	})
	rang := mustAppend(t, st, m.ID, Entry{
		Role:       RoleTimer,
		Author:     AuthorApp,
		Content:    `timer-up: "kettle"`,
		TimerEvent: TimerRang,
		TimerID:    "kt3f2m7qxa",
		TimerKind:  "timer",
		TimerLabel: "kettle",
	})
	if _, err := st.Append(m.ID, Entry{
		Role: RoleUser, Author: AuthorApp, Content: "thanks",
	}); err != nil {
		t.Fatalf("an ordinary entry under a timer entry: %v", err)
	}

	// A restart: a fresh Store over the same root reads the envelope back —
	// the join survives, and each half keeps its event.
	again := New(root)
	entries := readAll(t, again, m.ID)
	if len(entries) != 3 {
		t.Fatalf("%d entries, want the set, the rang and the thanks", len(entries))
	}
	if entries[0].Seq >= entries[1].Seq || entries[1].Seq >= entries[2].Seq {
		t.Errorf("the timer entries did not take their place in the log's order: %d, %d, %d",
			entries[0].Seq, entries[1].Seq, entries[2].Seq)
	}
	got := entries[0]
	if got.ID != set.ID || got.TimerEvent != TimerSet || got.TimerID != "kt3f2m7qxa" ||
		got.TimerKind != "timer" || got.TimerLabel != "kettle" ||
		got.TimerDeadline != "2026-03-27T09:00:00Z" {
		t.Errorf("the set entry came back as %+v, want the envelope it went in with", got)
	}
	if entries[1].ID != rang.ID || entries[1].TimerEvent != TimerRang ||
		entries[1].TimerID != "kt3f2m7qxa" || entries[1].Content != `timer-up: "kettle"` {
		t.Errorf("the rang entry came back as %+v, want the join and the fired line intact", entries[1])
	}
	if entries[2].TimerEvent != "" {
		t.Errorf("the person's message carries timer event %q, want none — only timer entries pay the envelope",
			string(entries[2].TimerEvent))
	}

	// The raw bytes, under the names the next reader will ask for. A field
	// renamed in Go while keeping its json tag is fine; the tag itself
	// drifting is what this line is for.
	raw, err := os.ReadFile(logPath(root, m.ID))
	if err != nil {
		t.Fatalf("read the log: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("%d lines, want 3", len(lines))
	}
	var onDisk map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &onDisk); err != nil {
		t.Fatalf("the set line does not decode: %v", err)
	}
	for field, want := range map[string]string{
		"role":           "timer",
		"timer_event":    "set",
		"timer_id":       "kt3f2m7qxa",
		"timer_kind":     "timer",
		"timer_label":    "kettle",
		"timer_deadline": "2026-03-27T09:00:00Z",
	} {
		if v, _ := onDisk[field].(string); v != want {
			t.Errorf("log.jsonl says %s=%v, want %q", field, onDisk[field], want)
		}
	}
	// An entry with no zone leaves no zone key to invent a meaning for.
	if _, present := onDisk["timer_zone"]; present {
		t.Errorf("a countdown's line carries timer_zone anyway: %s", lines[0])
	}
}

// A reminder's zone rides with its entries — and an entry that cannot be
// joined or drawn is refused where it stands: the event is one of three and
// the id is there, or Append says ErrInvalidEntry and the log does not move.
func TestTimerEntriesAreHeldToTheirEnvelope(t *testing.T) {
	st, root := newStore(t)
	m := mustCreate(t, st, "refusals")

	bad := []struct {
		name string
		e    Entry
	}{
		{name: "no event at all",
			e: Entry{Role: RoleTimer, Author: AuthorApp, Content: "x", TimerID: "t1"}},
		{name: "an event this schema does not know",
			e: Entry{Role: RoleTimer, Author: AuthorApp, Content: "x", TimerEvent: "exploded", TimerID: "t1"}},
		{name: "no timer id to join on",
			e: Entry{Role: RoleTimer, Author: AuthorApp, Content: "x", TimerEvent: TimerSet}},
	}
	before := len(readAll(t, st, m.ID))
	for _, tc := range bad {
		if _, err := st.Append(m.ID, tc.e); !errors.Is(err, ErrInvalidEntry) {
			t.Errorf("%s: Append err = %v, want ErrInvalidEntry", tc.name, err)
		}
	}
	if got := len(readAll(t, st, m.ID)); got != before {
		t.Errorf("%d entries after %d refusals, want the log unmoved", got, len(bad))
	}

	// A refusal must not spend a seq either: the meta's counter and the
	// log's tail agree as if nothing had been asked.
	after := mustAppend(t, st, m.ID, Entry{
		Role: RoleTimer, Author: AuthorApp, Content: "reminder set",
		TimerEvent: TimerSet, TimerID: "z1", TimerKind: "reminder",
		TimerLabel: "vet", TimerDeadline: "2026-02-11T09:35:00Z",
		TimerZone: "Europe/Berlin", TimerZoneSource: "device",
	})
	if after.Seq != int64(before) {
		t.Errorf("the first entry after the refusals took seq %d, want %d — a refusal spends nothing",
			after.Seq, before)
	}
	if after.TimerZone != "Europe/Berlin" || after.TimerZoneSource != "device" {
		t.Errorf("the reminder's zone = %q/%q, want Europe/Berlin/device",
			after.TimerZone, after.TimerZoneSource)
	}
	if raw, err := os.ReadFile(logPath(root, m.ID)); err != nil ||
		!strings.Contains(string(raw), `"timer_zone":"Europe/Berlin"`) {
		t.Errorf("the reminder's zone is not on disk under timer_zone: %s, %v", raw, err)
	}
}
