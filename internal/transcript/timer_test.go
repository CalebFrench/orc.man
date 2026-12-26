package transcript

import (
	"reflect"
	"strings"
	"testing"

	"orc.man/internal/store"
	"orc.man/internal/timers"
)

// The timer entries a log holds: the set the turn left, the rang the
// scheduler leaves, the cancelled a cancel turn leaves. Seq and id by hand,
// the way the constructors in transcript_test.go do it — the projection
// reads the log it is given and nothing else.

func timerSet(seq int64, eID, timerID, kind, label, deadline, zone, src, content string) store.Entry {
	return store.Entry{
		Seq:             seq,
		ID:              eID,
		Role:            store.RoleTimer,
		Author:          store.AuthorApp,
		Content:         content,
		TimerEvent:      store.TimerSet,
		TimerID:         timerID,
		TimerKind:       kind,
		TimerLabel:      label,
		TimerDeadline:   deadline,
		TimerZone:       zone,
		TimerZoneSource: src,
	}
}

func timerRang(seq int64, eID, timerID, kind, label, content string) store.Entry {
	return store.Entry{
		Seq:        seq,
		ID:         eID,
		Role:       store.RoleTimer,
		Author:     store.AuthorApp,
		Content:    content,
		TimerEvent: store.TimerRang,
		TimerID:    timerID,
		TimerKind:  kind,
		TimerLabel: label,
	}
}

func timerCancel(seq int64, eID, timerID, kind, label, content string) store.Entry {
	return store.Entry{
		Seq:        seq,
		ID:         eID,
		Role:       store.RoleTimer,
		Author:     store.AuthorApp,
		Content:    content,
		TimerEvent: store.TimerCancelled,
		TimerID:    timerID,
		TimerKind:  kind,
		TimerLabel: label,
	}
}

// The reminder word the projection switches on has to be the word the
// scheduler stores; two packages spelling one fact are two chances to spell
// it differently, and a timer whose kind reads as neither word silently
// renders as the wrong tool name forever.
func TestReminderKindWordMatchesTheScheduler(t *testing.T) {
	if timerKindReminder != timers.KindReminder {
		t.Errorf("transcript reads kind %q, the scheduler stores %q", timerKindReminder, timers.KindReminder)
	}
}

// A timer is in the log the way a choice is in it: the round-trip renders
// closed, the pending one reads from the set entry alone, and the fired one
// is emitted where it rang. These are the whole projection each log makes.
func TestProjectTimerEntries(t *testing.T) {
	const (
		kettleID  = "kt3f2m7qxa"
		vetID     = "vt3f2m7qxb"
		kettleArg = `{"label":"kettle","deadline_utc":"2026-03-27T09:00:00Z"}`
		vetArg    = `{"label":"call the vet","deadline_utc":"2026-02-11T09:35:00Z","zone":"Europe/Berlin","zone_source":"device"}`
		setLine   = "timer set: id " + kettleID + `, label "kettle", rings at 2026-03-27T09:00:00Z UTC.`
		rangLine  = `timer-up: "kettle"`
	)
	cases := []projectCase{
		{
			name: "a pending set is a closed call the scheduler answered",
			entries: []store.Entry{
				turn(1, "user", "boil water in ten minutes"),
				timerSet(2, "e2", kettleID, "timer", "kettle", "2026-03-27T09:00:00Z", "", "", setLine),
				turn(3, "assistant", "Done — the kettle timer is running."),
			},
			want: []Message{
				msg("user", "boil water in ten minutes"),
				call("timer_"+kettleID, SetTimer, kettleArg),
				result("timer_"+kettleID, SetTimer, setLine),
				msg("assistant", "Done — the kettle timer is running."),
			},
		},
		{
			name: "a fired timer's round-trip sits where it rang, closed by the fired line",
			entries: []store.Entry{
				timerSet(1, "e1", kettleID, "timer", "kettle", "2026-03-27T09:00:00Z", "", "", setLine),
				turn(2, "user", "anything else pending?"),
				timerRang(3, "e3", kettleID, "timer", "kettle", rangLine),
			},
			want: []Message{
				// Nothing at the set: the round-trip is emitted once, at the
				// rang — the way an answered offer is emitted at the answer.
				msg("user", "anything else pending?"),
				call("timer_"+kettleID, SetTimer, kettleArg),
				result("timer_"+kettleID, SetTimer, rangLine),
			},
		},
		{
			name: "a pending reminder is set_reminder, with the zone it was read in",
			entries: []store.Entry{
				timerSet(1, "e1", vetID, "reminder", "call the vet", "2026-02-11T09:35:00Z",
					"Europe/Berlin", "device", "reminder set: id "+vetID),
			},
			want: []Message{
				call("timer_"+vetID, SetReminder, vetArg),
				result("timer_"+vetID, SetReminder, "reminder set: id "+vetID),
			},
		},
		{
			name: "a cancelled timer is its own closed call, whatever it was set as",
			entries: []store.Entry{
				timerSet(1, "e1", kettleID, "timer", "kettle", "2026-03-27T09:00:00Z", "", "", setLine),
				timerCancel(2, "e2", kettleID, "timer", "kettle",
					"timer "+kettleID+" cancelled: it had been set to ring at 2026-03-27T09:00:00Z UTC with label \"kettle\"."),
			},
			want: []Message{
				call("timer_"+kettleID, SetTimer, kettleArg),
				result("timer_"+kettleID, SetTimer, setLine),
				call("cancel_"+kettleID, CancelTimer, `{"timer_id":"`+kettleID+`"}`),
				result("cancel_"+kettleID, CancelTimer,
					"timer "+kettleID+" cancelled: it had been set to ring at 2026-03-27T09:00:00Z UTC with label \"kettle\"."),
			},
		},
		{
			name: "a rang with no set half reads as the assistant text it is",
			entries: []store.Entry{
				timerRang(1, "e1", "zz3f2m7qxc", "timer", "ghost", rangLine),
			},
			want: []Message{
				msg("assistant", rangLine),
			},
		},
		{
			name: "a second set of one id never opens a second call on the id",
			entries: []store.Entry{
				timerSet(1, "e1", kettleID, "timer", "kettle", "2026-03-27T09:00:00Z", "", "", setLine),
				timerSet(2, "e2", kettleID, "timer", "kettle", "2026-03-27T09:00:00Z", "", "", "timer set again"),
			},
			want: []Message{
				call("timer_"+kettleID, SetTimer, kettleArg),
				result("timer_"+kettleID, SetTimer, setLine),
				msg("assistant", "timer set again"),
			},
		},
		{
			// The shape old logs hold: a plain assistant fired line, no set,
			// no envelope. It is what every timer that rang before this
			// schema left behind, and it reads on unchanged.
			name: "the old plain timer-up line is still an ordinary assistant turn",
			entries: []store.Entry{
				turn(1, "assistant", rangLine),
			},
			want: []Message{msg("assistant", rangLine)},
		},
		{
			name: "a timer entry with no timer_id is refused",
			entries: []store.Entry{
				timerSet(1, "e1", "", "timer", "kettle", "2026-03-27T09:00:00Z", "", "", setLine),
			},
			wantErr: caseError{`e1`, "seq 1", "no timer_id"},
		},
		{
			name: "a timer entry naming no event this schema knows is refused",
			entries: []store.Entry{{
				Seq: 1, ID: "e1", Role: store.RoleTimer, Author: store.AuthorApp,
				Content: "nonsense", TimerEvent: "exploded", TimerID: kettleID,
			}},
			wantErr: caseError{`e1`, "exploded"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Project(tc.entries)
			if tc.wantErr != nil {
				if err == nil {
					t.Fatalf("Project accepted an unreadable log: %+v", got)
				}
				for _, want := range tc.wantErr {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("the error %q does not name %q", err, want)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("Project: %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("%d messages, want %d:\n got %+v\nwant %+v", len(got), len(tc.want), got, tc.want)
			}
			for i := range got {
				if !reflect.DeepEqual(got[i], tc.want[i]) {
					t.Errorf("message %d = %+v, want %+v", i, got[i], tc.want[i])
				}
			}
		})
	}
}

// One invariant the timer round-trips must keep, checked against the timer
// log shapes with the same guard the offer table runs — no call open, the
// result naming the call and its function, one call per message, no call id
// twice. A log with a set and no rang, a rang with no set, two of either:
// each must still project to round-trips the guard passes, so no rule gets
// to break the invariant on its own.
func TestTimerProjectionsNeverLeaveACallOpen(t *testing.T) {
	logs := [][]store.Entry{
		{timerSet(1, "e1", kettleTestID, "timer", "k", "2026-03-27T09:00:00Z", "", "", "set")},
		{
			timerSet(1, "e1", kettleTestID, "timer", "k", "2026-03-27T09:00:00Z", "", "", "set"),
			timerRang(2, "e2", kettleTestID, "timer", "k", `timer-up: "k"`),
		},
		{timerRang(1, "e1", kettleTestID, "timer", "k", `timer-up: "k"`)},
		{
			timerSet(1, "e1", kettleTestID, "reminder", "k", "2026-03-27T09:00:00Z", "Europe/Berlin", "device", "set"),
			timerCancel(2, "e2", kettleTestID, "reminder", "k", "cancelled"),
		},
		{
			timerSet(1, "e1", kettleTestID, "timer", "k", "2026-03-27T09:00:00Z", "", "", "set"),
			timerSet(2, "e2", kettleTestID, "timer", "k", "2026-03-27T09:00:00Z", "", "", "set again"),
			timerRang(3, "e3", kettleTestID, "timer", "k", `timer-up: "k"`),
			timerRang(4, "e4", kettleTestID, "timer", "k", `timer-up: "k" again`),
		},
	}
	for i, entries := range logs {
		msgs, err := Project(entries)
		if err != nil {
			t.Fatalf("log %d: Project: %v", i, err)
		}
		assertClosedRoundTrips(t, msgs)
	}
}

const kettleTestID = "kt3f2m7qxa"
