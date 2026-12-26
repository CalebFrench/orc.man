// Reminders: the same schedule, armed by a named date instead of a
// duration. "remind me on the 27th at 09:00 to file the expense report"
// reaches the server as a local wall-clock time plus — maybe — a zone, and
// this file is where that pair becomes the one absolute instant the
// Scheduler stores. Everything else a reminder shares with a timer: the
// file, the mark-before-send ordering, the restart rules, the fan-out.
//
// # A date is a local thing and a deadline is not
//
// "09:00" names nothing until a zone says which 09:00, and the model is the
// one reading a person's words, so the contract has to be tight enough that
// a wrong zone cannot pass quietly:
//
//   - the zone arrives from the person's page (internal/server records the
//     browser's Intl-resolved zone on the conversation with every message),
//     which is the zone their phone's clock already shows;
//   - the model may override it explicitly when the conversation makes that
//     right — "my flight lands in Tokyo, remind me 9am there" — and the
//     override is reported as an override;
//   - with neither, the fallback is UTC, named as UTC, and the tool result
//     tells the model to confirm the time with the person. The server never
//     falls back to its own machine's zone: fwd1's TZ is whatever the box
//     happens to be in, which is not the person's.
//
// ResolveZone keeps that precedence in one function and returns which of
// the three supplied the zone, because the source has to survive to the
// tool result rather than be flattened away. ResolveLocal then turns the
// wall-clock fields and the zone into an instant — at creation, once, never
// reinterpreted — and says whether the local time sat on a daylight-saving
// edge, where a documented rule picks one of the two candidate instants
// (or names the instant the missing hour jumped past). The zone and its
// source are stored on the row beside the instant for display and audit:
// after creation, the instant is the truth and the zone only says how to
// show it.

package timers

import (
	"fmt"
	"strings"
	"time"

	"orc.man/internal/store"
)

const (
	// Kinds a schedule row can have. The kind is stored, so one file, one
	// scheduler and one list carry both, and a fired row knows which entry
	// wording and which notification body belong to it.
	KindTimer    = "timer"
	KindReminder = "reminder"

	// MaxReminderHorizon is the farthest out a reminder may be set: 365
	// days. The tool description states the same number and the server
	// enforces it, so a request past the horizon is refused rather than
	// quietly truncated — a reminder that rings on the wrong day is worse
	// than one that refuses to be set. One year, not a day less: the
	// person who says "this day next year" means it, and the zone database
	// reaches that far without guessing.
	MaxReminderHorizon = 365 * 24 * time.Hour

	// ReminderPastGrace is the stated number under which a resolved instant
	// in the past is still accepted, as "the next occurrence": the model
	// reads a system prompt whose clock moves by the whole minute, so a
	// reminder meant for *right now* can resolve to a minute or two ago
	// through no error of anyone's. Five minutes covers that wobble; past
	// it, "in the past" really means yesterday-meant or a wrong zone, and
	// the refusal sends the model back to ask. The bound is this constant,
	// compared deliberately at the door of SetReminder — not an accident of
	// Before vs After.
	ReminderPastGrace = 5 * time.Minute

	// reminderWallLayouts are the accepted shapes of the model's local
	// time: a date and a wall-clock time with no offset, with and without
	// seconds. An offset or a Z in the string is refused, not honoured:
	// the model sends the wall-clock time the person said and the server
	// supplies the zone, so an instant smuggled in through an offset would
	// be the model's arithmetic where the ticket wants a rule.
	reminderWallLayout        = "2006-01-02T15:04"
	reminderWallLayoutSeconds = "2006-01-02T15:04:05"

	// reminderDisplayLayout is how a stored zone and instant are shown
	// back to a person: minute precision, no seconds — a reminder's
	// resolution is a minute, whatever arithmetic truncated it.
	reminderDisplayLayout = "2006-01-02 15:04"

	// edgeScanWindow bounds the offsets a zone is asked to show while
	// resolving a wall-clock time: any real zone's offset is within 26
	// hours of UTC, and sampling hourly across ±26 hours of the candidate
	// instant is every offset the zone can exhibit at a time that could
	// resolve there — no real zone moves its clock twice inside one hour.
	edgeScanWindow = 26 * time.Hour
	edgeScanStep   = time.Hour
)

// ZoneSource names where the zone a reminder was resolved in came from. It
// is stored on the row and it is reported in the tool result, because
// "which 9am" is the question a person can still correct while it costs
// nothing — and only a sentence that says where the zone came from lets
// them.
type ZoneSource string

const (
	// ZoneFromDevice: the IANA zone the person's page reported with their
	// messages — the device's own zone, which is the default.
	ZoneFromDevice ZoneSource = "device"
	// ZoneFromCall: the model named a zone in the call, overriding the
	// device's. The source string is "override" so the result reads as
	// what it is: visible, never silent.
	ZoneFromCall ZoneSource = "override"
	// ZoneFromUTC: neither the call nor the conversation carried a zone —
	// an API-only or source conversation a browser never spoke to. UTC is
	// the fallback, named, and the model is told in the same result to
	// confirm the time with the person.
	ZoneFromUTC ZoneSource = "utc"
)

// ResolveZone applies the precedence — call zone, else device zone, else
// UTC — in this one place, and returns the zone's name, its location, and
// which of the three supplied it, because the reporting requirement means
// the source has to survive to the tool result rather than be flattened
// into "some zone".
//
// A call zone that does not load is refused, loudly and by name: a model
// that hands over "Mars/Olympus_Mons" or a misspelled "Europe/Berlim" must
// hear that it was the zone that was wrong, not watch the reminder quietly
// resolve against the device's — the override exists to say "a different
// place is meant", and silently not honouring it is the silent
// misinterpretation this whole file is here to prevent.
//
// A device zone that does not load is not the person's fault twice over:
// the server only records loadable zones (internal/server checks before
// storing), so one that stops loading is a tzdata fact changing underneath
// a stored preference, and the safe reading is the fallback — UTC, named,
// with the confirmation sentence the fallback carries.
//
// "Local" is refused in both positions: it is the machine's zone, and the
// machine's zone is exactly the thing this precedence exists to avoid.
func ResolveZone(callZone, deviceZone string) (*time.Location, string, ZoneSource, error) {
	if z := strings.TrimSpace(callZone); z != "" {
		loc, err := loadZone(z)
		if err != nil {
			return nil, "", "", fmt.Errorf("set_reminder: %q is not a timezone this server knows; pass an IANA name like Europe/Berlin, or leave it out to use the person's device zone", z)
		}
		return loc, z, ZoneFromCall, nil
	}
	if z := strings.TrimSpace(deviceZone); z != "" {
		if loc, err := loadZone(z); err == nil {
			return loc, z, ZoneFromDevice, nil
		}
	}
	return time.UTC, "UTC", ZoneFromUTC, nil
}

// loadZone is LoadLocation with "Local" refused: every caller of this
// package resolves zones for a person who is not the machine, and time's
// own sentinel for "whatever TZ says" must never be the answer.
func loadZone(name string) (*time.Location, error) {
	if name == "" || name == "Local" {
		return nil, fmt.Errorf("timezone %q is not a named zone", name)
	}
	return time.LoadLocation(name)
}

// ZoneIsLoadable says whether a name is a zone this package could resolve
// for a person — the same yes-or-no loadZone draws, offered so a caller
// storing a reported zone (internal/server, from the browser's own claim)
// asks the one rule instead of re-implementing it and quietly disagreeing
// about "Local".
func ZoneIsLoadable(name string) bool {
	_, err := loadZone(name)
	return err == nil
}

// ParseReminderWallClock reads the model's local date and time —
// "2026-11-27T09:00", seconds optional — into wall-clock fields. The result
// carries no location: it is the time as the person said it, and
// ResolveLocal is what gives it a zone. An offset or a Z is refused rather
// than honoured; see reminderWallLayout's comment.
func ParseReminderWallClock(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	for _, layout := range []string{reminderWallLayoutSeconds, reminderWallLayout} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("set_reminder: %q is not a local date and time; want the shape 2026-11-27T09:00, with no UTC offset — the server supplies the zone", s)
}

// Edge says whether a wall-clock time sat on a daylight-saving edge in its
// zone when it was resolved.
type Edge int

const (
	// EdgeNormal: the wall-clock time happens exactly once in the zone.
	EdgeNormal Edge = iota
	// EdgeAmbiguous: the clock fell back over it, so it happens twice.
	EdgeAmbiguous
	// EdgeNonexistent: the clock sprang forward past it, so it never
	// showed on a clock face.
	EdgeNonexistent
)

// Resolved is an instant the server resolved from (wall-clock, zone) at
// creation time, plus the edge story of the local time it came from — the
// note the tool result carries so a reminder set on the repeated hour or
// the missing one says so out loud instead of being an hour off in silence.
type Resolved struct {
	Instant time.Time
	Edge    Edge
}

// ResolveLocal turns a wall-clock time and a zone into the absolute instant
// the scheduler will store, applying the documented rule at the two
// daylight-saving edges. The resolution happens once, here, at creation:
// what is stored after this is an instant, and nothing later — not the
// stored zone, not the process's TZ, not the machine's clock — re-opens it.
//
// The rule, and the reason for each half:
//
//   - Ambiguous (fall-back, the hour that happens twice) resolves to the
//     EARLIER occurrence: the reminder rings at the first clock reading of
//     that time. A reminder is a promise to not forget something, and of
//     the two candidate instants the earlier one is the one that cannot
//     make the person late — an hour too early costs a shrug, an hour too
//     late can cost a flight. Example, real zone and real date:
//     2026-11-01 01:30 in America/New_York happens twice — at 05:30 UTC
//     (EDT, offset -04:00) and again at 06:30 UTC (EST, offset -05:00) —
//     and resolves to 2026-11-01T05:30:00Z.
//   - Nonexistent (spring-forward, the missing hour) resolves to the first
//     instant AFTER the jump, read with the offset that was in effect
//     BEFORE it: the wall-clock time is shifted forward by the size of the
//     jump, so 2026-03-29 02:30 in Europe/Berlin — a time that never
//     appeared on a clock face that night, when 02:00 CET became 03:00
//     CEST — resolves to 2026-03-29T01:30:00Z, which that night's clock
//     showed as 03:30. Waking someone at the instant 02:30 "would have
//     been" means waking them inside the hour the zone deleted; landing
//     after the jump, at what the clock actually read, is the time a
//     person standing in that zone can check against their wall.
//
// Both rules match what Go's own time.Date picks for these inputs — the
// reason this spells them out rather than leans on the stdlib's sentence is
// that the sentence has to be in this repository for a test to pin it.
//
// The candidate mechanics: an instant reading as wall in loc is exactly an
// instant cand whose own offset o satisfies cand + o = "wall as if UTC"
// (converting cand into loc shifts its fields by its offset, and only an
// offset equal to the one subtracted puts the wall fields back). So the
// search is: collect every offset the zone displays anywhere across ±26
// hours of "wall as if UTC" — any real zone's offset is inside ±26 hours,
// and no real zone moves its clock twice inside one hour, which is what an
// hourly walk guarantees to see every offset the window can exhibit — and
// for each, test the instant wall minus that offset. A self-consistent
// offset is a valid reading; one is ordinary, two is the overlap, and the
// offsets straddling a spring-forward leave zero, which is the gap.
func ResolveLocal(loc *time.Location, wall time.Time) Resolved {
	if loc == nil {
		loc = time.UTC
	}
	asUTC := time.Date(wall.Year(), wall.Month(), wall.Day(),
		wall.Hour(), wall.Minute(), wall.Second(), 0, time.UTC)

	// The offsets this zone shows somewhere in the window, deduplicated —
	// the walk sees each of them many times and every distinct one is
	// worth exactly one candidate instant.
	seen := map[int]bool{}
	var valid, all []time.Time
	for step := -edgeScanWindow; step <= edgeScanWindow; step += edgeScanStep {
		_, off := asUTC.Add(step).In(loc).Zone()
		if seen[off] {
			continue
		}
		seen[off] = true

		cand := asUTC.Add(time.Duration(-off) * time.Second)
		all = append(all, cand)
		if _, offAtCand := cand.In(loc).Zone(); offAtCand == off {
			valid = append(valid, cand)
		}
	}

	switch {
	case len(valid) == 0:
		// The gap. Of the offsets straddling a spring-forward, the one in
		// effect BEFORE the transition is the numerically smaller one, and
		// wall minus the smaller offset is the later instant — so the
		// latest candidate is the before-offset reading, which lands just
		// after the jump and displays wall shifted forward by the jump's
		// size. (Choosing among three or more offsets needs two transitions
		// inside one window; no zone does that, and the walk above says so.)
		return Resolved{Instant: maxInstant(all).UTC(), Edge: EdgeNonexistent}
	case len(valid) > 1:
		// The overlap: two offsets both read `wall`. Take the earlier
		// instant — the first occurrence.
		return Resolved{Instant: minInstant(valid).UTC(), Edge: EdgeAmbiguous}
	default:
		return Resolved{Instant: valid[0].UTC(), Edge: EdgeNormal}
	}
}

func minInstant(ts []time.Time) time.Time {
	min := ts[0]
	for _, t := range ts[1:] {
		if t.Before(min) {
			min = t
		}
	}
	return min
}

func maxInstant(ts []time.Time) time.Time {
	max := ts[0]
	for _, t := range ts[1:] {
		if t.After(max) {
			max = t
		}
	}
	return max
}

// SetReminder schedules label to ring at the absolute instant deadline in
// conversationID, storing zone and src beside it for display and audit —
// the instant was resolved at creation (ResolveLocal, from the zone
// ResolveZone picked) and nothing re-reads those two fields to re-derive
// it. This is where the reminder bounds are enforced: a resolved instant
// more than ReminderPastGrace before now is refused naming the instant,
// and anything past MaxReminderHorizon is refused naming the horizon.
// Nothing is written before every check passes.
func (s *Scheduler) SetReminder(conversationID, label string, deadline time.Time, zone string, src ZoneSource) (Timer, error) {
	if label == "" {
		return Timer{}, fmt.Errorf("set_reminder: a reminder needs a label to ring with")
	}
	if _, err := loadZone(zone); err != nil {
		return Timer{}, fmt.Errorf("set_reminder: zone %q is not a timezone this server knows", zone)
	}
	switch src {
	case ZoneFromDevice, ZoneFromCall, ZoneFromUTC:
	default:
		return Timer{}, fmt.Errorf("set_reminder: zone source %q is not one of device, override or utc", src)
	}
	if deadline.IsZero() {
		return Timer{}, fmt.Errorf("set_reminder: no deadline was resolved")
	}

	now := s.now().UTC()
	at := deadline.UTC().Truncate(time.Millisecond)
	if at.Before(now.Add(-ReminderPastGrace)) {
		return Timer{}, fmt.Errorf("set_reminder: %s is in the past — the reminder was not set. Only %s of lateness still rings as \"the next occurrence\"; this instant is older than that against the server's now of %s. Ask the person which date and time they meant",
			at.Format(time.RFC3339), ReminderPastGrace, now.Format(time.RFC3339))
	}
	if at.After(now.Add(MaxReminderHorizon)) {
		return Timer{}, fmt.Errorf("set_reminder: %s is past the horizon of %d days a reminder may be set out to — the reminder was not set, and it was not truncated either",
			at.Format(time.RFC3339), int(MaxReminderHorizon/(24*time.Hour)))
	}

	t := Timer{
		ID:           store.NewID(),
		Conversation: conversationID,
		Deadline:     at,
		Label:        label,
		Kind:         KindReminder,
		Zone:         zone,
		ZoneSource:   src,
	}
	return s.arm(t)
}

// EntryTextFor is the fired line for a row of either kind: the timer's
// "timer-up" wording, or the reminder's — the word reminder, the label,
// and the instant shown as the wall-clock time in the zone the person set
// it in. That zone is display, never computation: the instant is the one
// resolved at creation, and converting it for display cannot move it. One
// function owns both wordings so the transcript entry and the push body —
// which is this same string — cannot describe the same event two ways.
//
// The now argument is the moment it rings: a reminder that arrives more
// than a minute after its instant — an elapsed row the restarted scheduler
// rings on start — says how late it is, and a timer does not care.
func EntryTextFor(t Timer, now time.Time) string {
	if t.Kind != KindReminder {
		return EntryText(t.Label)
	}
	return ReminderEntryText(t.Label, t.Deadline, t.Zone, now)
}

// ReminderEntryText renders the fired reminder's line:
//
//	reminder-up: "file the expense report" (set for 2026-03-27 09:00 Europe/Berlin)
//	reminder-up: "file the expense report" (set for 2026-03-27 09:00 Europe/Berlin, fired 2h10m late)
//
// The word "reminder" is in the body so the front end can tell a reminder
// from a timer and from an offer without a field neither has, and the zone
// is in it so a 9am set in Tokyo does not read as 9am at home. A ring that
// arrives more than a minute past the instant — an elapsed reminder the
// restarted scheduler rings on start, or a grace-window row that resolved
// just behind now — says so, because a reminder that rings half a day after
// the time printed beside it must not pretend to be on time. One minute is
// the resolution a reminder speaks in (its input is a wall-clock minute);
// a tick that rings within it rings unqualified. A stored zone that no
// longer loads falls back to showing the instant in UTC, named as UTC — a
// row whose display zone rotted still shows a true time.
func ReminderEntryText(label string, deadline time.Time, zone string, now time.Time) string {
	loc, name := time.UTC, "UTC"
	if l, err := loadZone(zone); err == nil {
		loc, name = l, zone
	}
	since := deadline.In(loc).Format(reminderDisplayLayout) + " " + name
	if late := now.Sub(deadline); late >= time.Minute {
		since += ", fired " + humanLate(late) + " late"
	}
	return fmt.Sprintf("reminder-up: %q (set for %s)", label, since)
}

// humanLate words a lateness for a person: minutes under an hour, hours and
// minutes under a day, days after that. It truncates — a reminder's prose
// says roughly how late and never pretends to second-hand precision about a
// gap that includes the tick's own granularity.
func humanLate(d time.Duration) string {
	mins := int(d.Minutes())
	switch {
	case mins < 60:
		return fmt.Sprintf("%dm", mins)
	case mins < 24*60:
		if m := mins % 60; m != 0 {
			return fmt.Sprintf("%dh%dm", mins/60, m)
		}
		return fmt.Sprintf("%dh", mins/60)
	default:
		if h := (mins / 60) % 24; h != 0 {
			return fmt.Sprintf("%dd%dh", mins/(60*24), h)
		}
		return fmt.Sprintf("%dd", mins/(60*24))
	}
}
