// The timer tools as a person meets them: a turn that calls set_timer comes
// back as the assistant's answer after hearing the result, not as the call;
// the log holds the person's message, the timer event the call changed, and
// the final words, in that order; a fired timer lands in the log and on every
// phone exactly once; and none of it disturbs an offer.
//
// The clock the scheduler reads is the test's, so "fired" is an Advance and
// a Tick — no test here sleeps toward a deadline. Waits exist only for the
// push worker's goroutine, exactly as the offer-push tests already wait, and
// every one of them is bounded on an event.

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"orc.man/internal/fakeupstream"
	"orc.man/internal/store"
	"orc.man/internal/timers"
)

// allPayloads joins the recorder's view for tests that inspect every pushed
// body, not just the last.
func (p *recordPusher) allPayloads() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, 0, len(p.sent))
	for _, s := range p.sent {
		out = append(out, s.payload)
	}
	return out
}

// fixedClock is the scheduler's time under a test's hand.
type fixedClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fixedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fixedClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// withTimers wires a scheduler the way serve does — same store, same data
// dir — with a test-owned clock, warnings into the test's buffer, and, when
// withPush has already run, the real notifier as the handoff. Call withPush
// first if you want pushes: the wiring reads Server.Push at this moment.
func (ts *testServer) withTimers() (*timers.Scheduler, *fixedClock) {
	ts.t.Helper()
	clock := &fixedClock{t: time.Date(2026, 2, 11, 9, 30, 0, 0, time.UTC)}
	s := timers.New(ts.Dir, ts.Store)
	s.Now = clock.Now
	s.Warn = ts.Warns.logf
	if ts.Server.Push != nil {
		s.Notify = ts.Server.Push.NotifyTimer
	}
	ts.Server.Timers = s
	return s, clock
}

// toolResultsOf collects the tool-role contents of a completion request —
// the answers the model was handed for its calls.
func toolResultsOf(req fakeUpstreamRequest) []string {
	var out []string
	for _, m := range req.Messages {
		if m.Role == "tool" {
			out = append(out, m.Content)
		}
	}
	return out
}

// continuationResult is the tool answer a continuation request ends with:
// the reply to the call made a moment ago. The fakes used to spot a
// continuation by “the request carries any tool result”, which was true only
// of continuations while the exchange lived in memory alone; now a stored
// timer round-trip is projected into every later request, so the tell is
// where the request ends — mid-round on a tool message, or fresh on the
// person's.
func continuationResult(req fakeUpstreamRequest) (string, bool) {
	if n := len(req.Messages); n > 0 && req.Messages[n-1].Role == "tool" {
		return req.Messages[n-1].Content, true
	}
	return "", false
}

// calledOnceWithSetTimer answers the first request with a set_timer call and
// every later one with text, capturing the continuation request whole.
func (ts *testServer) setTimerThen(text, args string) *[]fakeUpstreamRequest {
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
		return http.StatusOK, toolCallReply("call_set_1", "set_timer", args)
	}
	return &seen
}

// A set_timer turn ends where a turn ends: with the assistant's sentence.
// The call and its result travel to the model and land in the log between
// the person's message and that sentence — a timer event entry carrying the
// result as its content, with the id, kind, label and deadline in the
// envelope — so the exchange is part of the conversation now, the way an
// answered offer is, and the result the model heard carries the id and the
// absolute UTC deadline, which is the whole tool contract in one string.
func TestSetTimerTurnAnswersAfterTheResultAndStoresTheExchange(t *testing.T) {
	ts := newTestServer(t)
	sched, _ := ts.withTimers()
	seen := ts.setTimerThen("Done — the kettle timer is running.", `{"seconds":300,"label":"kettle"}`)

	conv := open(t, ts)
	out := ts.mustPost(conv.ID, "boil water in 5 minutes")

	if out.Entry == nil || out.Offer != nil {
		ts.t.Fatalf("turn = %+v, want an entry, not an offer", out)
	}
	if out.Entry.Content != "Done — the kettle timer is running." {
		t.Errorf("the turn answered %q, want the words after the result", out.Entry.Content)
	}

	// The continuation request: the projection's messages, then the call as
	// an assistant message, then exactly one tool message closing it.
	req := (*seen)[1]
	var callMsgIdx, toolMsgIdx = -1, -1
	for i, m := range req.Messages {
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			callMsgIdx = i
		}
		if m.Role == "tool" {
			toolMsgIdx = i
		}
	}
	if callMsgIdx < 0 || toolMsgIdx != callMsgIdx+1 {
		t.Fatalf("the continuation request's timer round is out of order: %+v", req.Messages)
	}
	call := req.Messages[callMsgIdx].ToolCalls[0]
	if call.ID != "call_set_1" || call.Function.Name != "set_timer" {
		t.Errorf("the round's call = %+v, want call_set_1/set_timer", call)
	}
	tool := req.Messages[toolMsgIdx]
	if tool.ToolCallID != "call_set_1" || tool.Name != "set_timer" {
		t.Errorf("the result closes %q/%q, want call_set_1/set_timer", tool.ToolCallID, tool.Name)
	}
	if !strings.Contains(tool.Content, "timer set: id") {
		t.Errorf("the result = %q, want the scheduler's confirmation", tool.Content)
	}
	if !strings.Contains(tool.Content, `label "kettle"`) {
		t.Errorf("the result = %q, want the label echoed back", tool.Content)
	}
	// The absolute deadline: five minutes after the scheduler's clock, in
	// UTC, in the shape a model can quote without arithmetic.
	if !strings.Contains(tool.Content, "rings at 2026-02-11T09:35:00Z UTC") {
		t.Errorf("the result = %q, want the UTC deadline", tool.Content)
	}

	// The log: three entries, in causal order — the person's message, the
	// timer event, the final words. The event entry is the round-trip's
	// other half: a fired line can join to it, Project can close the call
	// against it, and compaction can read the pending deadline from it.
	entries := ts.entries(conv.ID)
	if len(entries) != 3 {
		t.Fatalf("%d entries, want the person's message, the timer event and the final words: %+v", len(entries), entries)
	}
	if entries[0].Role != store.RoleUser || entries[2].Role != store.RoleAssistant {
		t.Fatalf("the turn's entries are %q…%q, want the person's message first and the answer last",
			entries[0].Role, entries[2].Role)
	}
	set := entries[1]
	if set.Role != store.RoleTimer || set.Author != store.AuthorApp ||
		set.TimerEvent != store.TimerSet || set.TimerKind != "timer" || set.TimerLabel != "kettle" {
		t.Fatalf("the middle entry = %+v, want an app-authored timer set event", set)
	}
	list := sched.List(conv.ID)
	if set.TimerID != list[0].ID || set.TimerDeadline != "2026-02-11T09:35:00Z" {
		t.Errorf("the set entry carries %q / %s, want the scheduled timer %s at 2026-02-11T09:35:00Z",
			set.TimerID, set.TimerDeadline, list[0].ID)
	}
	if set.Content != tool.Content {
		t.Errorf("the log says %q while the model heard %q; one round must not get two sentences",
			set.Content, tool.Content)
	}

	// And the timer is really scheduled, against the scheduler's clock.
	list = sched.List(conv.ID)
	if len(list) != 1 || list[0].Label != "kettle" {
		t.Fatalf("pending timers = %+v, want the kettle", list)
	}
	if got := list[0].Deadline.UTC().Format(time.RFC3339); got != "2026-02-11T09:35:00Z" {
		t.Errorf("deadline = %s, want 2026-02-11T09:35:00Z", got)
	}
}

// The rounds accumulate. A turn that sets two timers over two rounds asks
// its third call with both exchanges on the record: the model that answers
// the person can name the first timer's id and deadline as well as the
// second's, and it is never re-asked as though the first round never
// happened — the amnesia that version had would invite a second copy of a
// bell already armed.
func TestLaterTimerRoundsCarryTheEarlierOnes(t *testing.T) {
	ts := newTestServer(t)
	sched, _ := ts.withTimers()

	var seen []fakeUpstreamRequest
	ts.Upstream.Reply = func(req fakeUpstreamRequest) (int, string) {
		seen = append(seen, req)
		switch len(seen) {
		case 1:
			return http.StatusOK, toolCallReply("call_set_a", "set_timer", `{"seconds":300,"label":"kettle"}`)
		case 2:
			return http.StatusOK, toolCallReply("call_set_b", "set_timer", `{"seconds":600,"label":"pasta"}`)
		default:
			return http.StatusOK, completionBody(`{"role":"assistant","content":"Both running."}`, "stop", testPromptTokens)
		}
	}

	conv := open(t, ts)
	out := ts.mustPost(conv.ID, "watch the kettle and the pasta")
	if out.Entry == nil || out.Entry.Content != "Both running." {
		ts.t.Fatalf("turn = %+v, want the answer after the second result", out)
	}
	if got := len(seen); got != 3 {
		ts.t.Fatalf("%d completions, want call, call, answer", got)
	}

	// The request that asked for the second call already carried the first
	// round's result: round 2 was not made blind.
	if tr := toolResultsOf(seen[1]); len(tr) != 1 || !strings.Contains(tr[0], `label "kettle"`) {
		t.Errorf("the round-2 request carried %v, want the kettle's result", tr)
	}

	// The final request carries both exchanges whole, each call closed by
	// its own result, in the order they happened.
	final := seen[2]
	var idxA, idxTa, idxB, idxTb = -1, -1, -1, -1
	for i, m := range final.Messages {
		switch {
		case len(m.ToolCalls) > 0 && m.ToolCalls[0].ID == "call_set_a":
			idxA = i
		case len(m.ToolCalls) > 0 && m.ToolCalls[0].ID == "call_set_b":
			idxB = i
		case m.Role == "tool" && m.ToolCallID == "call_set_a":
			idxTa = i
		case m.Role == "tool" && m.ToolCallID == "call_set_b":
			idxTb = i
		}
	}
	if idxA < 0 || idxTa != idxA+1 || idxB < 0 || idxTb != idxB+1 || idxTa > idxB {
		t.Fatalf("the final request's rounds are not each closed in order: %+v", final.Messages)
	}
	if n := len(toolResultsOf(final)); n != 2 {
		t.Errorf("%d tool results in the final request, want exactly the two rounds': %+v", n, final.Messages)
	}
	if a := final.Messages[idxTa]; !strings.Contains(a.Content, "2026-02-11T09:35:00Z") {
		t.Errorf("the kettle's result dropped its deadline from the final request: %q", a.Content)
	}
	if b := final.Messages[idxTb]; !strings.Contains(b.Content, "2026-02-11T09:40:00Z") {
		t.Errorf("the pasta's result dropped its deadline from the final request: %q", b.Content)
	}

	// Both bells are armed, each on the deadline the model was shown.
	list := sched.List(conv.ID)
	if len(list) != 2 || list[0].Label != "kettle" || list[1].Label != "pasta" {
		t.Errorf("pending = %+v, want the kettle and the pasta", list)
	}
}

// The refusals go back to the model as tool results naming the bound or the
// id, and the turn goes on to an apology the person actually reads. A
// refused set_timer is not an HTTP failure; the model is the caller and the
// model is who has to explain it.
func TestTimerToolRefusalsComeBackAsToolResultsNamingTheirBound(t *testing.T) {
	cases := []struct {
		name string
		tool string
		args string
		want string
	}{
		{"zero seconds", "set_timer", `{"seconds":0,"label":"x"}`, "greater than 0"},
		{"past the cap", "set_timer", `{"seconds":100000,"label":"x"}`, "86400"},
		{"no label", "set_timer", `{"seconds":60}`, "label"},
		{"unknown cancel", "cancel_timer", `{"timer_id":"tim_nosuchid"}`, `tim_nosuchid`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts := newTestServer(t)
			sched, _ := ts.withTimers()

			var result string
			ts.Upstream.Reply = func(req fakeUpstreamRequest) (int, string) {
				if tr, ok := continuationResult(req); ok {
					result = tr
					return http.StatusOK, completionBody(`{"role":"assistant","content":"I cannot do that."}`, "stop", testPromptTokens)
				}
				return http.StatusOK, toolCallReply("call_refused", tc.tool, tc.args)
			}

			conv := open(t, ts)
			out := ts.mustPost(conv.ID, "ask")
			if out.Entry == nil || out.Entry.Content != "I cannot do that." {
				t.Fatalf("turn = %+v, want the apology after the refusal", out)
			}
			if !strings.Contains(result, tc.want) {
				t.Errorf("the tool result = %q, want it to name %q", result, tc.want)
			}
			if left := sched.List(conv.ID); len(left) != 0 {
				t.Errorf("the refused call still scheduled something: %+v", left)
			}
		})
	}
}

// list_timers answers with the pending set as JSON; cancel_timer answers
// with the timer it took out — and a second cancel of the same id is the
// already-fired/never-pending refusal, naming the id.
func TestListAndCancelTimerTools(t *testing.T) {
	ts := newTestServer(t)
	sched, _ := ts.withTimers()

	conv := open(t, ts)
	if _, err := sched.Set(conv.ID, "pasta", 12*time.Minute); err != nil {
		t.Fatalf("Set: %v", err)
	}

	var results []string
	var calls int
	ts.Upstream.Reply = func(req fakeUpstreamRequest) (int, string) {
		if tr, ok := continuationResult(req); ok {
			results = []string{tr}
			return http.StatusOK, completionBody(`{"role":"assistant","content":"One timer running."}`, "stop", testPromptTokens)
		}
		calls++
		return http.StatusOK, toolCallReply("call_list", "list_timers", `{}`)
	}
	// The criterion is that a list turn adds no entries beyond the reply it
	// produced, which is a statement about the total count: any entry the
	// read wrongly left behind — a set, a rang, a stray line of assistant
	// text — shows up here even if it names nothing the sets/cancels tally
	// below counts.
	beforeList := len(ts.entries(conv.ID))
	ts.mustPost(conv.ID, "anything still running?")
	if got := len(ts.entries(conv.ID)); got != beforeList+2 {
		t.Errorf("%d entries after the list turn, want exactly the two of message and answer — a read logs nothing of its own",
			got)
	}

	if len(results) != 1 {
		t.Fatalf("%d tool results, want list_timers' one: %v", len(results), results)
	}
	var listed struct {
		Timers []struct {
			ID          string `json:"id"`
			Label       string `json:"label"`
			DeadlineUTC string `json:"deadline_utc"`
		} `json:"timers"`
	}
	if err := json.Unmarshal([]byte(results[0]), &listed); err != nil {
		t.Fatalf("list_timers answered %q, want JSON: %v", results[0], err)
	}
	if len(listed.Timers) != 1 || listed.Timers[0].Label != "pasta" ||
		listed.Timers[0].DeadlineUTC != "2026-02-11T09:42:00Z" {
		t.Errorf("listed = %+v, want the pasta timer at 09:42Z", listed.Timers)
	}

	// Cancel it by the id the list just handed the model.
	listedID := listed.Timers[0].ID
	results, calls = nil, 0
	ts.Upstream.Reply = func(req fakeUpstreamRequest) (int, string) {
		if tr, ok := continuationResult(req); ok {
			results = []string{tr}
			return http.StatusOK, completionBody(`{"role":"assistant","content":"Stopped."}`, "stop", testPromptTokens)
		}
		calls++
		return http.StatusOK, toolCallReply("call_cancel", "cancel_timer", `{"timer_id":`+strconv.Quote(listedID)+`}`)
	}
	ts.mustPost(conv.ID, "cancel it")
	if len(results) != 1 || !strings.Contains(results[0], "cancelled") {
		t.Fatalf("cancel result = %v, want the confirmation", results)
	}
	if len(sched.List(conv.ID)) != 0 {
		t.Error("the cancelled timer is still pending")
	}
	// The cancel is an event in the log; the list, a read, left no event at
	// all: the log is pasta-set (direct, not a tool turn), list-free, cancel
	// recorded, and the two sentences around them.
	var sets, cancels int
	for _, e := range ts.entries(conv.ID) {
		switch {
		case e.Role == store.RoleTimer && e.TimerEvent == store.TimerSet:
			sets++
		case e.Role == store.RoleTimer && e.TimerEvent == store.TimerCancelled:
			cancels++
			if e.TimerID != listedID {
				t.Errorf("the cancel entry names timer %q, want %q", e.TimerID, listedID)
			}
		}
	}
	if sets != 0 || cancels != 1 {
		t.Errorf("%d set and %d cancel entries, want none from a scheduler-direct set and exactly one cancel — a read changes nothing and logs nothing",
			sets, cancels)
	}

	// Cancel the same id again: refused, naming the id, turn continues — and
	// the refusal, like every refused call, adds no entry: the log records
	// what happened, not what was asked.
	results = nil
	ts.Upstream.Reply = func(req fakeUpstreamRequest) (int, string) {
		if tr, ok := continuationResult(req); ok {
			results = []string{tr}
			return http.StatusOK, completionBody(`{"role":"assistant","content":"It was already gone."}`, "stop", testPromptTokens)
		}
		return http.StatusOK, toolCallReply("call_cancel2", "cancel_timer", `{"timer_id":`+strconv.Quote(listedID)+`}`)
	}
	before := len(ts.entries(conv.ID))
	ts.mustPost(conv.ID, "cancel it again")
	if len(results) != 1 || !strings.Contains(results[0], listedID) ||
		!strings.Contains(results[0], "no pending timer") {
		t.Fatalf("the second cancel = %v, want a refusal naming %q", results, listedID)
	}
	if got := len(ts.entries(conv.ID)); got != before+2 {
		t.Errorf("%d entries after the refused cancel, want the two of message and answer — a refused call logs nothing",
			got)
	}
}

// A model that answers every reply with set_timer does not fill the
// conversation with bells: the loop is bounded, the last reply stands as
// text, and the log line says the call was not run rather than blaming a
// tool the application does offer.
func TestTimerToolRoundsAreBounded(t *testing.T) {
	ts := newTestServer(t)
	sched, _ := ts.withTimers()
	ts.Upstream.Reply = func(fakeUpstreamRequest) (int, string) {
		return http.StatusOK, toolCallReply("call_forever", "set_timer", `{"seconds":60,"label":"bell"}`)
	}

	conv := open(t, ts)
	out := ts.mustPost(conv.ID, "ring every minute")

	// The loop: the first call plus maxTimerToolRounds continuations, and
	// nothing after — bounded means the upstream stopped being asked.
	if got := ts.Upstream.Completions(); got != 5 {
		t.Errorf("%d completions, want the first call plus four rounds", got)
	}
	if out.Entry == nil {
		t.Fatalf("turn = %+v, want the last reply stored as an entry", out)
	}
	lines := ts.Warns.all()
	roundLimit, storedAsText := false, false
	for _, l := range lines {
		if strings.Contains(l, "in a row with timer calls") {
			roundLimit = true
		}
		if strings.Contains(l, "was not run; storing what it said as text") {
			storedAsText = true
		}
	}
	if !roundLimit || !storedAsText {
		t.Errorf("warnings = %v, want the round limit and the raw-storage line", lines)
	}
	// The four rounds that did run set four bells; the fifth does not ring.
	if got := len(sched.List(conv.ID)); got != 4 {
		t.Errorf("%d timers scheduled, want one per round that ran", got)
	}
}

// An ask_user beside a set_timer is an offer, exactly as it was before the
// timer tools existed: the offer is made, the timer is not set, and the log
// says which calls went unrun rather than pretending none were made.
func TestOfferOutranksTimerCallsInAMixedReply(t *testing.T) {
	ts := newTestServer(t)
	sched, _ := ts.withTimers()

	mixed := `{"role":"assistant","content":null,"tool_calls":[` +
		`{"id":"call_ask","type":"function","function":{"name":"ask_user",` +
		`"arguments":"{\"prompt\":\"Deploy now?\",\"options\":[{\"name\":\"yes\"},{\"name\":\"no\"}]}"}}` +
		`,{"id":"call_timer","type":"function","function":{"name":"set_timer",` +
		`"arguments":"{\"seconds\":60,\"label\":\"deploy-timer\"}"}}]}`
	ts.Upstream.Reply = func(fakeUpstreamRequest) (int, string) {
		return http.StatusOK, fakeupstream.CompletionBody(testModel, mixed, "tool_calls", 0, 0)
	}

	conv := open(t, ts)
	out := ts.mustPost(conv.ID, "deploy and remind me")

	if out.Offer == nil {
		t.Fatalf("turn = %+v, want the offer made", out)
	}
	if got := ts.Upstream.Completions(); got != 1 {
		t.Errorf("%d completions, want the offer reply to be the end of the turn", got)
	}
	if left := sched.List(conv.ID); len(left) != 0 {
		t.Errorf("the mixed reply ran its timer: %+v", left)
	}
	if got := ts.Warns.countContaining("the offer stands, the timers are not run"); got != 1 {
		t.Errorf("%d log lines about the unrun timers, want exactly 1: %v", got, ts.Warns.all())
	}
	if !strings.Contains(ts.Warns.joined(), "set_timer") {
		t.Errorf("the log line should name the unrun call: %s", ts.Warns.joined())
	}
}

// Deleting through the endpoint takes the conversation's pending timers with
// it — the file as much as the memory, since the file is what the next start
// would otherwise resume.
func TestDeletingAConversationRemovesItsPendingTimers(t *testing.T) {
	ts := newTestServer(t)
	sched, _ := ts.withTimers()

	conv := open(t, ts)
	timer, err := sched.Set(conv.ID, "kettle", time.Hour)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}

	rec := ts.request(http.MethodDelete, "/v1/conversations/"+conv.ID, nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s, want 204", rec.Code, rec.Body)
	}
	if len(sched.List(conv.ID)) != 0 {
		t.Errorf("the delete left pending timers: %+v", sched.List(conv.ID))
	}
	if left := ts.Server.Timers.RemoveConversation(conv.ID); left != 0 {
		t.Errorf("the endpoint's delete left %d of %s's timers owed", left, timer.ID)
	}
}

// The timer, fired: one timer event through the store's locking path —
// event rang, joined by id to the set entry, naming the label in the
// timer-up form as its content — and one push per subscribed phone whose
// body says timer and carries that same line. Then never again.
func TestFiredTimerAppendsOnceAndPushesOncePerSubscription(t *testing.T) {
	ts := newTestServer(t)
	rec := ts.withPush()
	ts.subscribePush("https://push.example/fm/one")
	ts.subscribePush("https://push.example/fm/two")
	sched, clock := ts.withTimers()

	conv := open(t, ts)
	if _, err := sched.Set(conv.ID, "kettle", 5*time.Minute); err != nil {
		t.Fatalf("Set: %v", err)
	}

	ringing := clock.Now().Add(5 * time.Minute)
	clock.Advance(4*time.Minute + 59*time.Second)
	sched.Tick(context.Background())
	time.Sleep(50 * time.Millisecond)
	if got := rec.count(); got != 0 {
		t.Fatalf("the timer rang a second early: %d pushes", got)
	}

	clock.Advance(time.Second)
	sched.Tick(context.Background())

	waitPushes(t, rec, 2)
	if !clock.Now().Equal(ringing) {
		t.Errorf("the clock moved %s off the ringing instant", clock.Now().Sub(ringing))
	}
	time.Sleep(100 * time.Millisecond)
	if got := rec.count(); got != 2 {
		t.Fatalf("%d pushes for one fired timer, two phones: want 2", got)
	}
	for _, raw := range rec.allPayloads() {
		var payload map[string]any
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			t.Fatalf("payload: %v", err)
		}
		if payload["kind"] != "timer" {
			t.Errorf("push body is not distinguishably a timer: %v", payload)
		}
		if payload["prompt"] != `timer-up: "kettle"` {
			t.Errorf("push prompt = %v", payload["prompt"])
		}
		if payload["conversation_id"] != conv.ID {
			t.Errorf("push conversation = %v, want %q", payload["conversation_id"], conv.ID)
		}
		if _, isOffer := payload["offer_id"]; isOffer {
			t.Errorf("the timer push carries an offer_id: %v", payload)
		}
	}

	entries := ts.entries(conv.ID)
	last := entries[len(entries)-1]
	if last.Role != store.RoleTimer || last.TimerEvent != store.TimerRang ||
		last.Author != "app" || last.Content != `timer-up: "kettle"` {
		t.Errorf("the fired entry = %+v, want an app-authored rang entry carrying the timer-up line", last)
	}
	if last.TimerID == "" {
		t.Errorf("the fired entry carries no timer id; a fired line wants its join to the set half")
	}

	// Never again: the row is pruned, so another tick of the same scheduler
	// rings nothing and appends nothing.
	sched.Tick(context.Background())
	time.Sleep(100 * time.Millisecond)
	if got := rec.count(); got != 2 {
		t.Errorf("a second Tick re-pushed the fired timer")
	}
	if got := len(ts.entries(conv.ID)); got != len(entries) {
		t.Errorf("a second Tick re-appended the fired line")
	}
}

// A firing timer must not swallow or replace a live offer: the entry lands
// beside the open question, the meta still names the offer live, and the
// next turn projects the whole round-trip — the answer still closes the
// offer it names, with the fired line standing between as ordinary
// conversation.
func TestFiringDoesNotDisturbALiveOffer(t *testing.T) {
	ts := newTestServer(t)
	convID, offerID, options := ts.offeredConversation()
	sched, clock := ts.withTimers()

	if _, err := sched.Set(convID, "kettle", time.Minute); err != nil {
		t.Fatalf("Set: %v", err)
	}
	clock.Advance(time.Minute)
	sched.Tick(context.Background())

	if got := ts.meta(convID).LiveOffer; got != offerID {
		t.Fatalf("the fired timer changed the live offer from %q to %q", offerID, got)
	}

	// The answer still goes through — projection and all — with the fired
	// line in the history.
	ts.Upstream.Reply = func(fakeUpstreamRequest) (int, string) {
		return http.StatusOK, completionBody(`{"role":"assistant","content":"Understood."}`, "stop", testPromptTokens)
	}
	ans := ts.answer(convID, map[string]string{"offer_id": offerID, "option_id": options[0].ID})
	if ans.Code != http.StatusCreated {
		t.Fatalf("answering beside a fired timer = %d %s, want 201", ans.Code, ans.Body)
	}

	msgs := ts.projection(convID)
	sawFired := false
	for _, m := range msgs {
		if m.Role == "assistant" && m.Content == `timer-up: "kettle"` {
			sawFired = true
		}
	}
	if !sawFired {
		t.Errorf("the fired line is not in the projected conversation: %+v", msgs)
	}
}

// The race with a delete, lost: the conversation directory is gone between
// the deadline and the fire. The scheduler's append meets ErrNotFound and
// the whole event is dropped without a sound — no resurrection, no push, no
// line louder than the silence the ticket asked for.
func TestFireIntoADeletedConversationIsSilent(t *testing.T) {
	ts := newTestServer(t)
	sched, clock := ts.withTimers()

	conv := open(t, ts)
	if _, err := sched.Set(conv.ID, "kettle", time.Minute); err != nil {
		t.Fatalf("Set: %v", err)
	}

	// Deleted out from under the scheduler — the race, not the endpoint's
	// sequenced delete: Store.Delete direct, the timer row still owed.
	if err := ts.Store.Delete(conv.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	ts.Warns.reset()

	clock.Advance(time.Minute)
	sched.Tick(context.Background())

	if got := ts.Warns.all(); len(got) != 0 {
		t.Errorf("a timer that lost the race with a delete said things: %v", got)
	}
	if n := len(sched.List(conv.ID)); n != 0 {
		t.Errorf("the deleted conversation still owes a timer: %d", n)
	}
}

// The streamed turn takes the same timer round: the first stream ends in a
// set_timer call, the person's message commits, the continuation's deltas
// stream out through the same connection, and the terminal line carries the
// stored final words. The script swap happens in the fake's own gate — the
// continuation is the second stream request, and by the time it arrives the
// first has been served.
func TestStreamedSetTimerContinuesInTheSameConnection(t *testing.T) {
	ts := newTestServer(t)
	sched, _ := ts.withTimers()

	var second *streamScript
	first := &streamScript{
		ToolName: "set_timer",
		ToolArgs: `{"seconds":60,"label":"eggs"}`,
		Gate: func(chunk int, _ context.Context) {
			if chunk == 0 {
				ts.Upstream.StreamScript = second
			}
		},
	}
	second = &streamScript{Deltas: []string{"Eggs in a ", "minute."}}

	ts.Upstream.StreamScript = first

	conv := open(t, ts)
	live := ts.live()
	resp, br, cancel := streamPost(t, ts, live, conv.ID, "eggs in a minute")
	defer cancel()
	defer resp.Body.Close()

	var deltas []string
	var final messageReply
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("the stream ended before its terminal line: %v (last %q)", err, line)
		}
		var d streamDelta
		if json.Unmarshal([]byte(line), &d) == nil && d.Delta != "" {
			deltas = append(deltas, d.Delta)
			continue
		}
		if json.Unmarshal([]byte(line), &final) == nil && final.Entry != nil {
			break
		}
	}

	if strings.Join(deltas, "") != "Eggs in a minute." {
		t.Errorf("the streamed deltas = %q, want the continuation's words", strings.Join(deltas, ""))
	}
	if final.Entry.Content != "Eggs in a minute." {
		t.Errorf("the stored turn = %q, want the continuation's words", final.Entry.Content)
	}
	// The streamed path logs the exchange too, in the same order the waited
	// path uses: the person's message went in at the first delta, the timer
	// event lands right behind it at the same commit, and the assistant's
	// words close the turn — the streamed log and the waited log read the
	// same because the same code orders them.
	entries := ts.entries(conv.ID)
	if len(entries) != 3 || entries[0].Content != "eggs in a minute" {
		t.Fatalf("the log = %+v, want the person's message, the timer event and the final words", entries)
	}
	if entries[1].Role != store.RoleTimer || entries[1].TimerEvent != store.TimerSet ||
		entries[1].TimerLabel != "eggs" || !strings.Contains(entries[1].Content, "timer set: id") {
		t.Errorf("the middle entry = %+v, want the streamed turn's timer set event under the person's message", entries[1])
	}
	if entries[2].Role != store.RoleAssistant || entries[2].Content != "Eggs in a minute." {
		t.Errorf("the last entry = %+v, want the continuation's words last", entries[2])
	}
	list := sched.List(conv.ID)
	if len(list) != 1 || list[0].Label != "eggs" {
		t.Errorf("the streamed turn's timer = %+v, want the eggs timer pending", list)
	} else if entries[1].TimerID != list[0].ID {
		t.Errorf("the logged event names timer %q, want the pending %s", entries[1].TimerID, list[0].ID)
	}
}

// The third turn path — the source's reply turn — runs the same timer round
// the waited and streamed paths run: the event lands, the turn it provokes
// calls set_timer, the result goes back to the model, and the sentence after
// it is what gets stored — event entry and all, the way the person's paths
// store it. The bell is armed against the scheduler's clock for the
// conversation the event made.
func TestSourceEventTurnResolvesTimerCalls(t *testing.T) {
	ts := newTestServer(t)
	sched, _ := ts.withTimers()
	seen := ts.setTimerThen("I'll check the kettle at 09:35 UTC.", `{"seconds":300,"label":"kettle"}`)
	token := ts.mint("orc.ai")

	body := choiceBody("b3b6")
	body["reply"] = true
	event := ts.mustSourceEvent(token, body)

	// The turn runs on a goroutine that outlives the POST, so the wait is for
	// the finished turn: two completions — the call and the continuation —
	// and the stored reply beside the offer.
	if !waitFor(func() bool {
		return ts.Upstream.Completions() >= 2 && len(ts.entries(event.ConversationID)) == 3
	}, 5*time.Second) {
		t.Fatalf("the event's turn did not finish its timer round: %d completions, %d entries",
			ts.Upstream.Completions(), len(ts.entries(event.ConversationID)))
	}

	// The continuation is asked with the round on the record: the assistant's
	// set_timer call closed by exactly one tool message carrying the id and
	// the absolute UTC deadline.
	req := (*seen)[1]
	var callMsgIdx, toolMsgIdx = -1, -1
	for i, m := range req.Messages {
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			callMsgIdx = i
		}
		if m.Role == "tool" {
			toolMsgIdx = i
		}
	}
	if callMsgIdx < 0 || toolMsgIdx != callMsgIdx+1 {
		t.Fatalf("the continuation request's timer round is out of order: %+v", req.Messages)
	}
	tool := req.Messages[toolMsgIdx]
	if tool.ToolCallID != "call_set_1" || tool.Name != "set_timer" {
		t.Errorf("the result closes %q/%q, want call_set_1/set_timer", tool.ToolCallID, tool.Name)
	}
	if !strings.Contains(tool.Content, "rings at 2026-02-11T09:35:00Z UTC") {
		t.Errorf("the result = %q, want the scheduler's confirmation with the UTC deadline", tool.Content)
	}

	// The log holds the turn's entry, the timer event and the model's final
	// words: a source conversation's timer events land the way the person's
	// do, so a fired line there has its set half too.
	if got := ts.entries(event.ConversationID)[2]; got.Role != store.RoleAssistant ||
		got.Content != "I'll check the kettle at 09:35 UTC." {
		t.Errorf("the turn stored %+v, want the model's sentence after the result", got)
	}
	if set := ts.entries(event.ConversationID)[1]; set.Role != store.RoleTimer ||
		set.TimerEvent != store.TimerSet || set.TimerLabel != "kettle" {
		t.Errorf("the event's log holds %+v between the turn and the reply, want the kettle set event", set)
	}

	// And the bell is really armed for the conversation the event made.
	if list := sched.List(event.ConversationID); len(list) != 1 || list[0].Label != "kettle" {
		t.Errorf("pending timers = %+v, want the event's kettle timer", list)
	}
}

// A server with no scheduler wired does not crash on a model that calls a
// timer tool: the call goes the way every unrunnable call went before — raw
// text, a log line naming it — and the turn still returns.
func TestTimerCallWithoutASchedulerStoresText(t *testing.T) {
	ts := newTestServer(t)
	// No withTimers: Server.Timers stays nil, exactly as a build without the
	// scheduler would have it.
	ts.Upstream.Reply = func(fakeUpstreamRequest) (int, string) {
		return http.StatusOK, toolCallReply("call_orphan", "set_timer", `{"seconds":60,"label":"x"}`)
	}

	conv := open(t, ts)
	out := ts.mustPost(conv.ID, "set something")
	if out.Entry == nil {
		t.Fatalf("turn = %+v, want the call stored as text", out)
	}
	if got := ts.Warns.countContaining("was not run; storing what it said as text"); got != 1 {
		t.Errorf("warnings = %v, want the not-run line", ts.Warns.all())
	}
}
