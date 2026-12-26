// Reminders as the person's turn meets them: the page's zone rides with the
// message and lands on the conversation; set_reminder resolves the wall time
// the model sent against device zone, override, or UTC — in that order, each
// named in the result — and the refusal of a past or far-out time reaches the
// model as a tool result, not as a half-set bell. list_timers speaks both
// kinds, cancel stops both by id, and a fired reminder lands in the log and
// on every phone saying reminder, zone, all.
//
// The scheduler's clock is the test's, as in timers_test.go: deadlines are
// stepped past, never waited for.

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"orc.man/internal/fakeupstream"
	"orc.man/internal/store"
	"orc.man/internal/timers"
)

// reminderThen answers the first request with a tool call of name and args
// and every later one with text, capturing every request the turn made —
// the shape of setTimerThen, widened to the tool the call names, because
// the round's rules are the same for every tool in the family.
func (ts *testServer) reminderThen(name, callID, args, text string) *[]fakeUpstreamRequest {
	var mu sync.Mutex
	var seen []fakeUpstreamRequest
	ts.Upstream.Reply = func(req fakeUpstreamRequest) (int, string) {
		mu.Lock()
		seen = append(seen, req)
		n := len(seen)
		mu.Unlock()
		if n > 1 {
			return http.StatusOK, completionBody(`{"role":"assistant","content":`+fakeupstream.JSONString(text)+`}`, "stop", testPromptTokens)
		}
		return http.StatusOK, toolCallReply(callID, name, args)
	}
	return &seen
}

// postWithZone posts one message that also reports the browser's zone, and
// returns the turn. The zone is a page fact the body carries; everything
// else about the post is mustPost's.
func (ts *testServer) postWithZone(id, content, zone string) messageReply {
	ts.t.Helper()
	rec := ts.request(http.MethodPost, "/v1/conversations/"+id+"/messages",
		map[string]string{"content": content, "timezone": zone})
	if rec.Code != http.StatusCreated {
		ts.t.Fatalf("POST message with zone = %d %s, want 201", rec.Code, rec.Body)
	}
	var out messageReply
	mustDecode(ts.t, rec, &out)
	return out
}

// resultOf pulls the one tool result out of the continuation request the
// scripted turn made, failing the test if there is not exactly one.
func resultOf(t *testing.T, seen *[]fakeUpstreamRequest) string {
	t.Helper()
	if len(*seen) < 2 {
		t.Fatalf("the turn made %d requests; no continuation was asked, so no result was handed back", len(*seen))
	}
	got := toolResultsOf((*seen)[1])
	if len(got) != 1 {
		t.Fatalf("the continuation carries %d tool results, want the one: %v", len(got), got)
	}
	return got[0]
}

// The page's zone is recorded with the message that carried it and is what a
// no-zone reminder reads: Berlin in November is UTC+1, so the 09:00 the
// person spoke rings at 08:00 UTC, and the result says all of that — the
// instant, the local face of it, and that the zone came from the device.
func TestBrowserZoneIsRecordedAndRemindersReadIt(t *testing.T) {
	ts := newTestServer(t)
	sched, _ := ts.withTimers()
	seen := ts.reminderThen("set_reminder", "call_rem_1",
		`{"at":"2026-11-27T09:00","label":"file the expense report"}`,
		"I'll remind you at 9 on the 27th.")

	conv := open(t, ts)
	ts.postWithZone(conv.ID, "remind me at 9 on the 27th to file the expense report", "Europe/Berlin")

	meta, err := ts.Store.GetMeta(conv.ID)
	if err != nil {
		t.Fatalf("GetMeta: %v", err)
	}
	if meta.DeviceZone != "Europe/Berlin" {
		t.Errorf("meta.device_zone = %q, want Europe/Berlin", meta.DeviceZone)
	}

	listed := sched.List(conv.ID)
	if len(listed) != 1 {
		t.Fatalf("List = %+v, want the one reminder", listed)
	}
	row := listed[0]
	if row.Kind != timers.KindReminder || row.Zone != "Europe/Berlin" || row.ZoneSource != timers.ZoneFromDevice {
		t.Errorf("the row is kind %q, zone %q source %q: want reminder, Europe/Berlin, device",
			row.Kind, row.Zone, row.ZoneSource)
	}
	if want := "2026-11-27T08:00:00Z"; row.Deadline.UTC().Format(time.RFC3339) != want {
		t.Errorf("the stored deadline = %s, want %s (09:00 CET)", row.Deadline.UTC().Format(time.RFC3339), want)
	}

	res := resultOf(t, seen)
	for _, want := range []string{
		"reminder set: id " + row.ID,
		"rings at 2026-11-27T08:00:00Z UTC",
		"Fri 2026-11-27 09:00 in Europe/Berlin",
		"zone from the person's own device",
	} {
		if !strings.Contains(res, want) {
			t.Errorf("the result %q omits %q", res, want)
		}
	}
}

// A set_reminder turn leaves its set in the stored log the way a set_timer
// turn leaves its countdown: the person's message, then the event entry,
// then the answer — and the event carries the zone half of the envelope,
// because "to be read at 9 Berlin time" is part of what was set, not a
// detail a later reader may invent. The scheduler row proves what was armed;
// this proves the log says so, read back from disk: id, kind, label, the
// resolved deadline, the zone it was read in and the source it came from,
// with the tool result word for word as the entry's content.
func TestSetReminderTurnStoresTheSetWithItsZone(t *testing.T) {
	ts := newTestServer(t)
	sched, _ := ts.withTimers()
	seen := ts.reminderThen("set_reminder", "call_rem_1",
		`{"at":"2026-11-27T09:00","label":"call the vet"}`,
		"I'll ring you at 9 on the 27th.")

	conv := open(t, ts)
	out := ts.postWithZone(conv.ID, "remind me to call the vet at 9 on the 27th", "Europe/Berlin")
	if out.Entry == nil || out.Offer != nil {
		ts.t.Fatalf("turn = %+v, want an entry, not an offer", out)
	}

	entries := ts.entries(conv.ID)
	if len(entries) != 3 {
		ts.t.Fatalf("%d entries, want the person's message, the set event and the answer: %+v",
			len(entries), entries)
	}
	if entries[0].Role != store.RoleUser || entries[2].Role != store.RoleAssistant {
		ts.t.Fatalf("the turn's entries are %q…%q, want the person's message first and the answer last",
			entries[0].Role, entries[2].Role)
	}
	set := entries[1]
	if set.Role != store.RoleTimer || set.Author != store.AuthorApp || set.TimerEvent != store.TimerSet {
		ts.t.Fatalf("the middle entry = %+v, want an app-authored timer set event", set)
	}
	listed := sched.List(conv.ID)
	if len(listed) != 1 {
		ts.t.Fatalf("pending = %+v, want the reminder", listed)
	}
	if set.TimerID != listed[0].ID || set.TimerKind != "reminder" || set.TimerLabel != "call the vet" {
		t.Errorf("the set entry carries %q/%q/%q, want the scheduled reminder %s, reminder, \"call the vet\"",
			set.TimerID, set.TimerKind, set.TimerLabel, listed[0].ID)
	}
	if set.TimerDeadline != "2026-11-27T08:00:00Z" {
		t.Errorf("the set entry's deadline = %q, want 2026-11-27T08:00:00Z (09:00 Berlin)", set.TimerDeadline)
	}
	if set.TimerZone != "Europe/Berlin" || set.TimerZoneSource != string(timers.ZoneFromDevice) {
		t.Errorf("the set entry's zone = %q from %q, want Europe/Berlin from the device — the zone travels with the event, not only with the schedule row",
			set.TimerZone, set.TimerZoneSource)
	}
	// The content is the sentence the model heard, so one round cannot grow
	// two accounts of itself.
	if res := resultOf(t, seen); set.Content != res {
		t.Errorf("the log says %q while the model heard %q; one round must not get two sentences",
			set.Content, res)
	}
}

// A zone named in the call wins over the device's, is reported as the
// model's override rather than passed off as the person's own, and resolves
// against the place named — Tokyo's 09:00 is the midnight UTC the server
// stores, whatever Berlin the browser reports.
func TestReminderZoneOverrideBeatsTheDeviceAndSaysSo(t *testing.T) {
	ts := newTestServer(t)
	sched, _ := ts.withTimers()
	seen := ts.reminderThen("set_reminder", "call_rem_1",
		`{"at":"2026-11-27T09:00","label":"deplane","zone":"Asia/Tokyo"}`, "Set for Tokyo time.")

	conv := open(t, ts)
	ts.postWithZone(conv.ID, "my flight lands in Tokyo, remind me 9am there", "Europe/Berlin")

	listed := sched.List(conv.ID)
	if len(listed) != 1 {
		t.Fatalf("List = %+v, want the one reminder", listed)
	}
	if want := "2026-11-27T00:00:00Z"; listed[0].Deadline.UTC().Format(time.RFC3339) != want {
		t.Errorf("the stored deadline = %s, want %s (09:00 JST)", listed[0].Deadline.UTC().Format(time.RFC3339), want)
	}
	if listed[0].ZoneSource != timers.ZoneFromCall || listed[0].Zone != "Asia/Tokyo" {
		t.Errorf("zone %q source %q: want Asia/Tokyo, override", listed[0].Zone, listed[0].ZoneSource)
	}

	res := resultOf(t, seen)
	if !strings.Contains(res, "zone from the zone you named, in place of the device's") {
		t.Errorf("the override is not reported as one: %q", res)
	}
	if strings.Contains(res, "zone from the person's own device") {
		t.Errorf("the result credits the device for a zone the call named: %q", res)
	}
}

// With neither a call zone nor a browser ever on the record — the API-only
// or source-only conversation — the fallback is UTC, named as UTC, and the
// result tells the model to confirm the moment. The server's own machine
// zone is never in the running.
func TestReminderWithoutAnyZoneReadsUTCAndAsksForConfirmation(t *testing.T) {
	ts := newTestServer(t)
	sched, _ := ts.withTimers()
	seen := ts.reminderThen("set_reminder", "call_rem_1",
		`{"at":"2026-11-27T09:00","label":"standup"}`, "Set.")

	conv := open(t, ts)
	ts.mustPost(conv.ID, "remind me of standup at 9 on the 27th")

	listed := sched.List(conv.ID)
	if len(listed) != 1 || listed[0].ZoneSource != timers.ZoneFromUTC || listed[0].Zone != "UTC" {
		t.Fatalf("List = %+v, want the one reminder read in UTC", listed)
	}
	if want := "2026-11-27T09:00:00Z"; listed[0].Deadline.UTC().Format(time.RFC3339) != want {
		t.Errorf("the stored deadline = %s, want %s (09:00 UTC)", listed[0].Deadline.UTC().Format(time.RFC3339), want)
	}

	res := resultOf(t, seen)
	if !strings.Contains(res, "read as UTC") || !strings.Contains(res, "confirm") {
		t.Errorf("the UTC fallback does not name itself and ask for confirmation: %q", res)
	}
}

// An override that is not a zone is refused by name — the model hears that
// the zone was the mistake, rather than watching the time resolve against
// the device's zone as if nothing had been asked. Nothing is armed on a
// refusal.
func TestReminderRefusesAnUnloadableOverrideByName(t *testing.T) {
	ts := newTestServer(t)
	sched, _ := ts.withTimers()
	seen := ts.reminderThen("set_reminder", "call_rem_1",
		`{"at":"2026-11-27T09:00","label":"thing","zone":"Mars/Olympus_Mons"}`, "I'll ask about that.")

	conv := open(t, ts)
	ts.postWithZone(conv.ID, "remind me at 9 on the 27th", "Europe/Berlin")

	res := resultOf(t, seen)
	if !strings.Contains(res, "Mars/Olympus_Mons") || !strings.Contains(res, "not a timezone") {
		t.Errorf("the refusal does not name the zone it refused: %q", res)
	}
	if got := len(sched.List(conv.ID)); got != 0 {
		t.Errorf("the refused reminder armed %d rows; a refusal sets nothing", got)
	}
	// And the device zone the browser reported is still on the conversation:
	// a bad zone in a call is no reason to lose a good record.
	if meta, err := ts.Store.GetMeta(conv.ID); err != nil || meta.DeviceZone != "Europe/Berlin" {
		t.Errorf("meta.device_zone = %q (%v), want Europe/Berlin kept", meta.DeviceZone, err)
	}
}

// The bounds the description states are the bounds this turn enforces: a
// past instant is refused naming the instant, a far-out one naming the
// horizon of 365 days, and each refusal says nothing was set.
func TestReminderBoundsRefuseAndNameWhatTheyRefused(t *testing.T) {
	ts := newTestServer(t)
	sched, _ := ts.withTimers() // now: 2026-02-11 09:30 UTC

	past := open(t, ts)
	seen := ts.reminderThen("set_reminder", "call_rem_1",
		`{"at":"2026-02-11T08:00","label":"yesterday"}`, "I'll ask when they meant.")
	ts.mustPost(past.ID, "remind me at 8 this morning") // already 09:30
	res := resultOf(t, seen)
	if !strings.Contains(res, "2026-02-11T08:00:00Z") || !strings.Contains(res, "in the past") {
		t.Errorf("the past refusal does not name the instant: %q", res)
	}
	if !strings.Contains(res, "not set") {
		t.Errorf("the past refusal does not say nothing was set: %q", res)
	}
	if got := len(sched.List(past.ID)); got != 0 {
		t.Errorf("the past refusal armed %d rows", got)
	}

	far := open(t, ts)
	seen2 := ts.reminderThen("set_reminder", "call_rem_2",
		`{"at":"2028-03-01T09:00","label":"anniversary"}`, "I'll say it cannot reach that far.")
	ts.mustPost(far.ID, "remind me in 2028")
	res2 := resultOf(t, seen2)
	if !strings.Contains(res2, "365") || !strings.Contains(res2, "not truncated") {
		t.Errorf("the horizon refusal = %q, want it to name 365 days and refuse to truncate", res2)
	}
	if got := len(sched.List(far.ID)); got != 0 {
		t.Errorf("the horizon refusal armed %d rows", got)
	}
}

// One list, one cancel, two kinds: list_timers answers with timers and
// reminders soonest first, each row saying which it is and a reminder's row
// naming its zone and where the zone came from; cancel_timer stops a
// reminder by the same id path and says reminder while doing it.
func TestListAndCancelCoverBothKindsThroughTheAPI(t *testing.T) {
	ts := newTestServer(t)
	sched, clock := ts.withTimers()
	conv := open(t, ts)

	reminder, err := sched.SetReminder(conv.ID, "call the vet", clock.Now().Add(2*time.Hour),
		"Europe/Berlin", timers.ZoneFromDevice)
	if err != nil {
		t.Fatalf("SetReminder: %v", err)
	}
	timer, err := sched.Set(conv.ID, "kettle", time.Minute)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}

	seen := ts.reminderThen("list_timers", "call_list_1", `{}`, "Two things pending.")
	ts.mustPost(conv.ID, "what is pending?")

	var out struct {
		Timers []struct {
			ID          string `json:"id"`
			Label       string `json:"label"`
			DeadlineUTC string `json:"deadline_utc"`
			Kind        string `json:"kind"`
			Zone        string `json:"zone"`
			ZoneSource  string `json:"zone_source"`
		} `json:"timers"`
	}
	if err := json.Unmarshal([]byte(resultOf(t, seen)), &out); err != nil {
		t.Fatalf("the list result is not JSON: %v\n%s", err, resultOf(t, seen))
	}
	if len(out.Timers) != 2 {
		t.Fatalf("list = %+v, want both rows", out.Timers)
	}
	if out.Timers[0].ID != timer.ID || out.Timers[0].Kind != "timer" {
		t.Errorf("soonest first means the kettle, kind timer: %+v", out.Timers[0])
	}
	if out.Timers[0].Zone != "" || out.Timers[0].ZoneSource != "" {
		t.Errorf("a countdown was given a zone it was never read in: %+v", out.Timers[0])
	}
	if out.Timers[1].ID != reminder.ID || out.Timers[1].Kind != "reminder" ||
		out.Timers[1].Zone != "Europe/Berlin" || out.Timers[1].ZoneSource != "device" {
		t.Errorf("the reminder row = %+v, want kind reminder and its zone named", out.Timers[1])
	}

	seen2 := ts.reminderThen("cancel_timer", "call_cancel_1",
		`{"timer_id":"`+reminder.ID+`"}`, "Cancelled.")
	ts.mustPost(conv.ID, "cancel the vet call")
	res := resultOf(t, seen2)
	if !strings.HasPrefix(res, "reminder "+reminder.ID+" cancelled") {
		t.Errorf("cancelling a reminder answered %q, want it to say reminder", res)
	}
	left := sched.List(conv.ID)
	if len(left) != 1 || left[0].ID != timer.ID {
		t.Errorf("after cancelling the reminder, List = %+v, want the kettle alone", left)
	}
}

// A fired reminder lands the way a fired timer lands — one app-authored
// timer entry whose content is the fired line — and its line says reminder
// and the zone, and the push body says reminder in the field and carries
// that same line.
func TestFiredReminderAppendsItsLineAndPushesAsAReminder(t *testing.T) {
	ts := newTestServer(t)
	rec := ts.withPush()
	ts.subscribePush("https://push.example/fm/one")
	sched, clock := ts.withTimers()

	conv := open(t, ts)
	_, err := sched.SetReminder(conv.ID, "call the vet", clock.Now().Add(5*time.Minute),
		"Europe/Berlin", timers.ZoneFromDevice)
	if err != nil {
		t.Fatalf("SetReminder: %v", err)
	}

	clock.Advance(5*time.Minute + time.Second)
	sched.Tick(context.Background())
	waitPushes(t, rec, 1)

	line := `reminder-up: "call the vet" (set for 2026-02-11 10:35 Europe/Berlin)`
	entries := ts.entries(conv.ID)
	last := entries[len(entries)-1]
	if last.Role != store.RoleTimer || last.TimerEvent != store.TimerRang ||
		last.Author != "app" || last.Content != line {
		t.Errorf("the fired entry = %+v, want the app-authored rang entry carrying the reminder line %q",
			last, line)
	}
	if last.TimerKind != "reminder" || last.TimerZone != "Europe/Berlin" || last.TimerZoneSource != "device" {
		t.Errorf("the fired entry's reminder envelope = %q/%q/%q, want reminder/Europe/Berlin/device — "+
			"the zone it was set to be read in travels with the event, not just with the schedule row",
			last.TimerKind, last.TimerZone, last.TimerZoneSource)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(rec.allPayloads()[0]), &payload); err != nil {
		t.Fatalf("payload: %v", err)
	}
	if payload["kind"] != "reminder" {
		t.Errorf("the push is kind %v, want reminder", payload["kind"])
	}
	if payload["prompt"] != line {
		t.Errorf("the push prompt = %v, want the line the transcript kept", payload["prompt"])
	}

	// Never again: the row is pruned, the bell rang once.
	sched.Tick(context.Background())
	time.Sleep(100 * time.Millisecond)
	if got := rec.count(); got != 1 {
		t.Errorf("a second Tick re-pushed the fired reminder")
	}
}

// The server's own machine zone changes nothing — and this is proved the
// only way that means anything, since Go freezes time.Local at init: the
// test re-executes the test binary as a child whose TZ is set to a
// deliberate contradiction (America/New_York, UTC−5 in winter), runs whole
// turns against it, and asserts the resolutions speak Berlin and UTC, never
// New York. A no-zone reminder on a Berlin device must ring at 08:00 UTC
// (Berlin) and not 14:00 UTC (the machine's zone); a reminder with no zone
// anywhere must ring at 09:00 UTC (named UTC) and not 14:00 UTC either. The
// child fails by exiting non-zero, which fails the parent, and the child's
// first assertion is that TZ actually took effect — an ignored TZ would
// otherwise make the whole test vacuous.
const machineZoneChildEnv = "ORC_SERVER_REMINDER_CHILD"

func TestReminderResolutionIgnoresTheServersOwnMachineZone(t *testing.T) {
	if os.Getenv(machineZoneChildEnv) == "run" {
		runReminderUnderContradictingMachineZone(t)
		return
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run", "^"+t.Name()+"$")
	// Last value wins for a duplicated key, so this overrides whatever TZ
	// the test runner carries. The child must resolve it as New York before
	// any of its assertions mean anything.
	cmd.Env = append(os.Environ(), "TZ=America/New_York", machineZoneChildEnv+"=run")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the New-York-zone child failed: %v\n%s", err, out)
	}
}

// runReminderUnderContradictingMachineZone is the child side: the ordinary
// turn machinery of the two other reminder tests, run while the process's
// own zone is America/New_York — the zone the ticket promises is never in
// the running, because fwd1's TZ is whatever the box happens to be in and
// not the person's.
func runReminderUnderContradictingMachineZone(t *testing.T) {
	// The setup proof: without this, an ignored TZ is a silent vacuous pass.
	if got := time.Local.String(); got != "America/New_York" {
		t.Fatalf("this process's local zone is %s (TZ=%q), want America/New_York: the parent's TZ did not take effect, so this run proves nothing",
			got, os.Getenv("TZ"))
	}

	// A Berlin device, 09:00 on a November morning: the answer is 08:00 UTC
	// — the Berlin reading. The machine's New York would have said 14:00
	// UTC, bare UTC 09:00; neither is stored, and the result credits the
	// device, not the box.
	t.Run("device zone wins over the machine zone", func(t *testing.T) {
		ts := newTestServer(t)
		sched, _ := ts.withTimers()
		seen := ts.reminderThen("set_reminder", "call_rem_1",
			`{"at":"2026-11-27T09:00","label":"file the expense report"}`, "Set for 9 Berlin time.")
		conv := open(t, ts)
		ts.postWithZone(conv.ID, "remind me at 9 on the 27th", "Europe/Berlin")

		listed := sched.List(conv.ID)
		if len(listed) != 1 {
			t.Fatalf("List = %+v, want the one reminder", listed)
		}
		if want := "2026-11-27T08:00:00Z"; listed[0].Deadline.UTC().Format(time.RFC3339) != want {
			t.Errorf("the stored deadline = %s, want %s — 09:00 read in Berlin, not in the machine's America/New_York (14:00Z) and not in bare UTC (09:00Z)",
				listed[0].Deadline.UTC().Format(time.RFC3339), want)
		}
		if listed[0].Zone != "Europe/Berlin" || listed[0].ZoneSource != timers.ZoneFromDevice {
			t.Errorf("zone %q source %q, want Europe/Berlin from device", listed[0].Zone, listed[0].ZoneSource)
		}
		res := resultOf(t, seen)
		if !strings.Contains(res, "zone from the person's own device") {
			t.Errorf("the result does not credit the device for the zone: %q", res)
		}
		if strings.Contains(res, "New York") {
			t.Errorf("the machine's zone leaked into the result: %q", res)
		}
	})

	// No zone in the call and no browser on the record: the fallback is
	// UTC, named — again not the 14:00 UTC that reading 09:00 in this
	// process's own New York would have produced.
	t.Run("no zone anywhere reads UTC, not the machine zone", func(t *testing.T) {
		ts := newTestServer(t)
		sched, _ := ts.withTimers()
		seen := ts.reminderThen("set_reminder", "call_rem_1",
			`{"at":"2026-11-27T09:00","label":"standup"}`, "Set.")
		conv := open(t, ts)
		ts.mustPost(conv.ID, "remind me of standup at 9 on the 27th")

		listed := sched.List(conv.ID)
		if len(listed) != 1 || listed[0].ZoneSource != timers.ZoneFromUTC || listed[0].Zone != "UTC" {
			t.Fatalf("List = %+v, want the one reminder read in UTC", listed)
		}
		if want := "2026-11-27T09:00:00Z"; listed[0].Deadline.UTC().Format(time.RFC3339) != want {
			t.Errorf("the stored deadline = %s, want %s — the named-UTC fallback, not the machine's New York (14:00Z)",
				listed[0].Deadline.UTC().Format(time.RFC3339), want)
		}
		res := resultOf(t, seen)
		if !strings.Contains(res, "read as UTC") || !strings.Contains(res, "confirm") {
			t.Errorf("the UTC fallback does not name itself and ask for confirmation: %q", res)
		}
		if strings.Contains(res, "New York") {
			t.Errorf("the machine's zone leaked into the result: %q", res)
		}
	})
}

// The recorded zone is the freshest thing the server has, not a fixed
// address: a person who flies from Berlin to New York updates it by sending
// a message, the next no-zone reminder reads the new zone — and a reminder
// set before the flight keeps the instant it was created with, because the
// travel is no reason to re-derive a deadline that was resolved once.
func TestDeviceZoneTravelsAndAlreadySetRemindersStayPut(t *testing.T) {
	ts := newTestServer(t)
	sched, _ := ts.withTimers()

	// Requests 1 and 4 are the first call of each reminder turn (the turns
	// in between answer with text); the continuations fall to the default.
	var mu sync.Mutex
	var seen []fakeUpstreamRequest
	ts.Upstream.Reply = func(req fakeUpstreamRequest) (int, string) {
		mu.Lock()
		seen = append(seen, req)
		n := len(seen)
		mu.Unlock()
		switch n {
		case 1:
			return http.StatusOK, toolCallReply("call_rem_1", "set_reminder",
				`{"at":"2026-11-27T09:00","label":"berlin call"}`)
		case 4:
			return http.StatusOK, toolCallReply("call_rem_2", "set_reminder",
				`{"at":"2026-11-27T09:00","label":"new york call"}`)
		default:
			return http.StatusOK, completionBody(`{"role":"assistant","content":`+fakeupstream.JSONString("Noted.")+`}`, "stop", testPromptTokens)
		}
	}

	conv := open(t, ts)

	// Boarding: the page reports Berlin, so the reminder set now reads
	// Berlin — 09:00 CET is 08:00 UTC.
	ts.postWithZone(conv.ID, "remind me at 9 on the 27th", "Europe/Berlin")
	listed := sched.List(conv.ID)
	if len(listed) != 1 {
		t.Fatalf("List = %+v, want the boarding reminder", listed)
	}
	berlinRow := listed[0]
	if want := "2026-11-27T08:00:00Z"; berlinRow.Deadline.UTC().Format(time.RFC3339) != want {
		t.Fatalf("the boarding reminder = %s, want %s (09:00 CET)", berlinRow.Deadline.UTC().Format(time.RFC3339), want)
	}
	if berlinRow.Zone != "Europe/Berlin" || berlinRow.ZoneSource != timers.ZoneFromDevice {
		t.Fatalf("the boarding reminder is %q from %q, want Europe/Berlin from device", berlinRow.Zone, berlinRow.ZoneSource)
	}

	// The flight: one ordinary message carrying the new zone moves the
	// record. Travel across a zone boundary is not a bug.
	ts.postWithZone(conv.ID, "I've landed in New York", "America/New_York")
	if got := ts.meta(conv.ID).DeviceZone; got != "America/New_York" {
		t.Fatalf("meta.device_zone = %q after the travel, want America/New_York", got)
	}

	// On the ground: the next no-zone reminder reads New York — 09:00 EST
	// is 14:00 UTC — and still says the zone came from the device.
	ts.postWithZone(conv.ID, "remind me at 9 on the 27th again", "America/New_York")

	byID := map[string]timers.Timer{}
	for _, row := range sched.List(conv.ID) {
		byID[row.ID] = row
	}
	if len(byID) != 2 {
		t.Fatalf("List = %+v, want both reminders pending", byID)
	}
	if !byID[berlinRow.ID].Deadline.Equal(berlinRow.Deadline) ||
		byID[berlinRow.ID].Zone != "Europe/Berlin" || byID[berlinRow.ID].ZoneSource != timers.ZoneFromDevice {
		t.Errorf("the travel moved or relabelled the reminder set before it: %+v, want it unchanged at %s Europe/Berlin/device",
			byID[berlinRow.ID], berlinRow.Deadline.UTC().Format(time.RFC3339))
	}

	var newYork timers.Timer
	for _, row := range byID {
		if row.ID != berlinRow.ID {
			newYork = row
		}
	}
	if want := "2026-11-27T14:00:00Z"; newYork.Deadline.UTC().Format(time.RFC3339) != want {
		t.Errorf("the reminder set after the travel = %s, want %s (09:00 EST)", newYork.Deadline.UTC().Format(time.RFC3339), want)
	}
	if newYork.Zone != "America/New_York" || newYork.ZoneSource != timers.ZoneFromDevice {
		t.Errorf("the post-travel reminder is %q from %q, want America/New_York from device", newYork.Zone, newYork.ZoneSource)
	}

	// And the model was told the same, in its tool result for the second
	// call — the last tool result the request carries. It is no longer the
	// only one in the transcript: the Berlin exchange is in the log now, and
	// Project hands the model every timer round-trip the conversation has
	// stored, which is exactly what keeps a pending deadline readable after
	// compaction. The one that answers this turn must name New York.
	mu.Lock()
	defer mu.Unlock()
	res := toolResultsOf(seen[len(seen)-1])
	if len(res) == 0 || !strings.Contains(res[len(res)-1], "America/New_York") ||
		!strings.Contains(res[len(res)-1], "zone from the person's own device") {
		t.Errorf("the post-travel tool result = %v, want its last entry to name America/New_York as the device's zone", res)
	}
}

// A device zone honestly recorded and later unreadable — the tzdata fact
// moved under the stored preference, since the server only ever records
// loadable zones — still falls back to UTC, but the result says the zone on
// record could not be read, not that none was recorded: the sentence the
// person is asked to check must be true.
func TestReminderNamesAStaleRecordedZoneAsStale(t *testing.T) {
	ts := newTestServer(t)
	sched, _ := ts.withTimers()
	seen := ts.reminderThen("set_reminder", "call_rem_1",
		`{"at":"2026-11-27T09:00","label":"standup"}`, "Set.")

	conv := open(t, ts)
	// The database moving after the recording: write the stale value the
	// way a tzdata change would leave it behind.
	if err := ts.Store.UpdateMeta(conv.ID, func(m *store.Meta) error {
		m.DeviceZone = "Nowhere/NoCity"
		return nil
	}); err != nil {
		t.Fatalf("UpdateMeta: %v", err)
	}
	ts.mustPost(conv.ID, "remind me of standup at 9 on the 27th")

	listed := sched.List(conv.ID)
	if len(listed) != 1 || listed[0].Zone != "UTC" || listed[0].ZoneSource != timers.ZoneFromUTC {
		t.Fatalf("List = %+v, want the fallback row read in UTC", listed)
	}

	res := resultOf(t, seen)
	if !strings.Contains(res, "Nowhere/NoCity") || !strings.Contains(res, "could not be read") {
		t.Errorf("the result does not say the zone on record could not be read: %q", res)
	}
	if strings.Contains(res, "No device zone was recorded") {
		t.Errorf("the result claims nothing was recorded when something was: %q", res)
	}
	if !strings.Contains(res, "read as UTC") || !strings.Contains(res, "confirm") {
		t.Errorf("the fallback does not name UTC and ask for confirmation: %q", res)
	}
	// The source parenthetical reads as a decision, not as a bug report.
	if !strings.Contains(res, "UTC was assumed") {
		t.Errorf("the UTC source is not stated as the assumed fallback: %q", res)
	}
}

// A zone the browser claimed that this server cannot load is not recorded —
// the message is answered all the same, one log line says the claim was
// refused, and what stands is the zone that means a place.
func TestUnloadableBrowserZoneIsNotRecorded(t *testing.T) {
	ts := newTestServer(t)
	_, _ = ts.withTimers()
	conv := open(t, ts)

	ts.Warns.reset()
	ts.postWithZone(conv.ID, "hello", "Nowhere/NoCity")
	if !strings.Contains(ts.Warns.joined(), "Nowhere/NoCity") {
		t.Errorf("the refused zone was not logged: %q", ts.Warns.joined())
	}
	if meta, err := ts.Store.GetMeta(conv.ID); err != nil || meta.DeviceZone != "" {
		t.Errorf("meta.device_zone = %q (%v), want the unloadable claim kept off the record", meta.DeviceZone, err)
	}

	// And a later message carrying a real zone records it: the refusal is
	// about the claim, not the conversation.
	ts.postWithZone(conv.ID, "again", "Europe/Berlin")
	if meta, err := ts.Store.GetMeta(conv.ID); err != nil || meta.DeviceZone != "Europe/Berlin" {
		t.Errorf("meta.device_zone = %q (%v), want Europe/Berlin after a loadable claim", meta.DeviceZone, err)
	}
}
