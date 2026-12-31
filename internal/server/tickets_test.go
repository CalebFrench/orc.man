// The ticket tools through the turn machinery: a turn that calls one comes
// back as the answer after hearing the result; the prose lands in the log
// between the person's message and that answer, never as raw JSON; an
// ask_user beside a ticket call makes the offer and leaves the ticket alone;
// a ticket call beside a timer call runs both; and a server with no orc.ai
// wired treats the name the way it treated every unknown name before there
// were ticket tools.
//
// The runner here is a fake: what the real one promises against a stub
// endpoint — prose in, prose out, refusals without the network, one attempt
// — is tested in internal/orcai. What is tested here is the ROUTING, which
// is this package's business: when a call runs, what its result is stored
// as, and what the model hears.

package server

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"

	"orc.man/internal/approvals"
	"orc.man/internal/fakeupstream"
	"orc.man/internal/store"
)

// fakeTickets is the ticket runner's half of the wiring: it records every
// call, refresh and refusal so a test can say "this never happened", and it
// answers with prose like the real runner's, because that is the contract.
type fakeTickets struct {
	mu       sync.Mutex
	names    []string
	calls    []fakeTicketCall
	result   func(name, arguments string) string
	refresh  int
	refreshP func() // extra behaviour at each turn start, for streaming tests
	anns     map[string]string
}

type fakeTicketCall struct {
	name      string
	arguments string
}

func (f *fakeTickets) IsTicketTool(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, n := range f.names {
		if n == name {
			return true
		}
	}
	return false
}

func (f *fakeTickets) Call(_ context.Context, name, arguments string) string {
	f.mu.Lock()
	f.calls = append(f.calls, fakeTicketCall{name, arguments})
	fn := f.result
	f.mu.Unlock()
	if fn != nil {
		return fn(name, arguments)
	}
	return name + ": done."
}

// ToolAnnotations answers the way the real runner does: what tools/list said
// about the tool, if anything. Tests annotate with ann so the approval gate
// sees the same contradiction and tightening the endpoint's list can give it.
func (f *fakeTickets) ToolAnnotations(name string) (approvals.Annotations, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, ok := f.anns[name]
	if !ok {
		return approvals.Annotations{}, false
	}
	return approvals.ParseAnnotations([]byte(raw)), true
}

func (f *fakeTickets) annotate(name, raw string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.anns == nil {
		f.anns = map[string]string{}
	}
	f.anns[name] = raw
}

func (f *fakeTickets) RefreshIfStale(_ context.Context) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refresh++
	if f.refreshP != nil {
		f.refreshP()
	}
}

func (f *fakeTickets) called() []fakeTicketCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeTicketCall(nil), f.calls...)
}

func (f *fakeTickets) refreshCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refresh
}

// withTickets wires the runner the way serve does.
func (ts *testServer) withTickets(names ...string) *fakeTickets {
	ts.t.Helper()
	f := &fakeTickets{names: names}
	ts.Server.Tickets = f
	return f
}

// A turn that calls a ticket tool ends where every turn ends: with the
// model's sentence after hearing the result. In between, the prose — not
// JSON — sits in the log as its own entry, so the exchange reads like the
// conversation it is, and the tool message the continuation heard is the
// same prose the log kept.
func TestTicketTurnAnswersAfterTheResultAndStoresProse(t *testing.T) {
	ts := newTestServer(t)
	tk := ts.withTickets("complete")
	tk.result = func(name, arguments string) string {
		return "Merged. task 7c4eacc0 (“fix header row”) moved active → complete."
	}

	var mu sync.Mutex
	var seen []fakeUpstreamRequest
	ts.Upstream.Reply = func(req fakeUpstreamRequest) (int, string) {
		mu.Lock()
		seen = append(seen, req)
		n := len(seen)
		mu.Unlock()
		if n > 1 {
			return http.StatusOK, completionBody(`{"role":"assistant","content":"Merged — the branch is in and the runner will push."}`, "stop", testPromptTokens)
		}
		return http.StatusOK, toolCallReply("call_done", "complete", `{"id":"7c4eacc0"}`)
	}

	conv := open(t, ts)
	out := ts.mustPost(conv.ID, "wrap up 7c4eacc0")

	if out.Entry == nil || out.Offer != nil {
		t.Fatalf("turn = %+v, want an assistant entry and no offer", out)
	}
	if got := out.Entry.Content; got != "Merged — the branch is in and the runner will push." {
		t.Errorf("answer = %q", got)
	}
	if got := tk.called(); len(got) != 1 || got[0].name != "complete" || got[0].arguments != `{"id":"7c4eacc0"}` {
		t.Errorf("runner calls = %+v, want one complete with the model's arguments", got)
	}
	if n := tk.refreshCount(); n != 1 {
		t.Errorf("catalog refreshes = %d, want one per turn", n)
	}

	// The log: the person's message, the ticket result, the answer — in that
	// order, the result stored as the assistant's own line, prose end to end.
	es := ts.entries(conv.ID)
	if len(es) != 3 {
		t.Fatalf("log = %d entries, want user, ticket result, answer: %+v", len(es), es)
	}
	if es[1].Role != store.RoleAssistant || es[1].Author != store.AuthorApp {
		t.Errorf("ticket entry role/author = %s/%s, want %s/%s",
			es[1].Role, es[1].Author, store.RoleAssistant, store.AuthorApp)
	}
	if !strings.HasPrefix(es[1].Content, "complete: Merged.") {
		t.Errorf("ticket entry = %q, want the command and the prose", es[1].Content)
	}
	if strings.Contains(es[1].Content, "{") || strings.Contains(es[1].Content, "\"id\"") {
		t.Errorf("the log kept JSON, not prose: %q", es[1].Content)
	}
	if es[2].Role != store.RoleAssistant || !strings.HasPrefix(es[2].Content, "Merged —") {
		t.Errorf("last entry = %+v, want the model's closing sentence", es[2])
	}

	// The continuation heard the prose as the tool answer — the same words,
	// without the stored line's "command:" prefix.
	if tr := toolResultsOf(seen[1]); len(tr) != 1 || !strings.HasPrefix(tr[0], "Merged.") {
		t.Errorf("tool results handed back = %q, want the prose", tr)
	}
}

// ask_user beside a ticket call is still an offer: the offer is made, the
// ticket tool does not run, and the log says which calls went unrun rather
// than pretending none were made. Then the conversation carries the offer
// and its answer and nothing of the refused call — the projection after the
// answer is exactly as well-formed as it was before the ticket tools
// existed, which is what "projected properly" has to mean.
func TestOfferOutranksTicketCallsInAMixedReply(t *testing.T) {
	ts := newTestServer(t)
	tk := ts.withTickets("task_create")

	mixed := `{"role":"assistant","content":null,"tool_calls":[` +
		`{"id":"call_ask","type":"function","function":{"name":"ask_user",` +
		`"arguments":"{\"prompt\":\"Which project should the ticket go in?\",\"options\":[{\"name\":\"orc.man\"},{\"name\":\"other.proj\"}]}"}}` +
		`,{"id":"call_new","type":"function","function":{"name":"task_create",` +
		`"arguments":"{\"project\":\"orc.man\",\"title\":\"water the plants\"}"}}]}`
	ts.Upstream.Reply = func(fakeUpstreamRequest) (int, string) {
		return http.StatusOK, fakeupstream.CompletionBody(testModel, mixed, "tool_calls", 0, 0)
	}

	conv := open(t, ts)
	out := ts.mustPost(conv.ID, "open a ticket to water the plants")

	if out.Offer == nil {
		t.Fatalf("turn = %+v, want the offer made", out)
	}
	if got := tk.called(); len(got) != 0 {
		t.Errorf("the mixed reply ran ticket calls anyway: %+v", got)
	}
	if got := ts.Upstream.Completions(); got != 1 {
		t.Errorf("%d completions, want the offer reply to be the end of the turn", got)
	}
	if got := ts.Warns.countContaining("the offer stands, the ticket calls are not run"); got != 1 {
		t.Errorf("%d log lines about the unrun ticket calls, want exactly 1: %v", got, ts.Warns.all())
	}
	if !strings.Contains(ts.Warns.joined(), "task_create") {
		t.Errorf("the log line should name the unrun call: %s", ts.Warns.joined())
	}

	// The person answers, and the stored conversation projects as exactly
	// one ask_user round — the refused task_create is nowhere in it, neither
	// as a call nor as an orphaned tool result.
	opt := out.Offer.Options[0] // the options the model asked for, id and all
	ts.mustAnswer(conv.ID, out.Offer.OfferID, opt.ID)
	msgs := ts.projection(conv.ID)
	var calls []string
	var texts []string
	for _, m := range msgs {
		for _, tc := range m.ToolCalls {
			calls = append(calls, tc.Function.Name)
		}
		texts = append(texts, m.Role+"|"+m.Content)
	}
	if len(calls) != 1 || calls[0] != "ask_user" {
		t.Errorf("projected tool calls = %v, want exactly one ask_user", calls)
	}
	joined := strings.Join(texts, "\n")
	if strings.Contains(joined, "task_create") {
		t.Errorf("the refused call left a trace in the projection:\n%s", joined)
	}
	if !strings.Contains(joined, "water the plants") {
		t.Errorf("the person's message should still be there:\n%s", joined)
	}
}

// A ticket call beside a timer call is a turn of server-run tools, both of
// them: the timer gets set, the ticket call goes through the runner, one
// continuation answers for both, and one prose entry per ticket call joins
// the log.
func TestTimerAndTicketCallsInOneReplyBothRun(t *testing.T) {
	ts := newTestServer(t)
	sched, _ := ts.withTimers()
	tk := ts.withTickets("task_create")

	var mu sync.Mutex
	var n int
	ts.Upstream.Reply = func(fakeUpstreamRequest) (int, string) {
		mu.Lock()
		n++
		first := n == 1
		mu.Unlock()
		if !first {
			return http.StatusOK, completionBody(`{"role":"assistant","content":"Timer set, ticket opened."}`, "stop", testPromptTokens)
		}
		return http.StatusOK, fakeupstream.CompletionBody(testModel, `{"role":"assistant","content":null,"tool_calls":[`+
			`{"id":"c1","type":"function","function":{"name":"set_timer","arguments":"{\"seconds\":60,\"label\":\"pasta\"}"}}`+
			`,{"id":"c2","type":"function","function":{"name":"task_create","arguments":"{\"project\":\"orc.man\",\"title\":\"water the plants\"}"}}]}`, "tool_calls", 0, 0)
	}

	conv := open(t, ts)
	out := ts.mustPost(conv.ID, "time the pasta and open the watering ticket")
	if out.Entry == nil || out.Offer != nil {
		t.Fatalf("turn = %+v, want an answer and no offer", out)
	}
	if left := sched.List(conv.ID); len(left) != 1 {
		t.Errorf("timers left = %+v, want the one the reply set", left)
	}
	if got := tk.called(); len(got) != 1 || got[0].name != "task_create" {
		t.Errorf("runner calls = %+v, want the one task_create", got)
	}
	if got := ts.Upstream.Completions(); got != 2 {
		t.Errorf("%d completions, want the calls plus one continuation", got)
	}
}

// Without orc.ai wired there is nothing to run and nothing to refuse: the
// name is the same kind of unknown it was before ticket tools existed —
// stored as text, and said so.
func TestTicketCallOnAnUnwiredServerIsStoredAsText(t *testing.T) {
	ts := newTestServer(t)
	ts.Upstream.Reply = func(fakeUpstreamRequest) (int, string) {
		return http.StatusOK, toolCallReply("call_new", "task_create", `{"project":"orc.man","title":"x"}`)
	}

	conv := open(t, ts)
	out := ts.mustPost(conv.ID, "open a ticket")

	if out.Entry == nil || out.Entry.Content == "" {
		t.Fatalf("turn = %+v, want the call stored as text", out)
	}
	if got := ts.Warns.countContaining("which is not a tool this application offers"); got != 1 {
		t.Errorf("%d unknown-tool lines, want exactly 1: %v", got, ts.Warns.all())
	}
}

// The shared round budget: a model that answers reply after reply with
// server-run calls gets four rounds and then the turn ends, the fifth call
// stored as text with the round-limit line — with the kinds of both tools
// named, since neither one owns the loop any more.
func TestRoundBudgetCoversBothKinds(t *testing.T) {
	ts := newTestServer(t)
	ts.withTimers()
	tk := ts.withTickets("task_list")

	var mu sync.Mutex
	var n int
	ts.Upstream.Reply = func(fakeUpstreamRequest) (int, string) {
		mu.Lock()
		n++
		round := n
		mu.Unlock()
		return http.StatusOK, fakeupstream.CompletionBody(testModel, `{"role":"assistant","content":null,"tool_calls":[`+
			`{"id":"t`+strconv.Itoa(round)+`","type":"function","function":{"name":"set_timer","arguments":"{\"seconds\":60,\"label\":\"bell\"}"}}`+
			`,{"id":"k`+strconv.Itoa(round)+`","type":"function","function":{"name":"task_list","arguments":"{\"project\":\"orc.man\"}"}}]}`, "tool_calls", 0, 0)
	}

	conv := open(t, ts)
	out := ts.mustPost(conv.ID, "over and over")
	if out.Entry == nil {
		t.Fatal("no entry for the turn")
	}
	if got := len(tk.called()); got != 4 {
		t.Errorf("ticket calls run = %d, want one per round that ran", got)
	}
	// The batch that hit the cap mixed kinds, so the round-limit line names
	// both kinds and the last reply's calls were stored rather than run.
	if got := ts.Warns.countContaining("in a row with calls this server runs"); got != 1 {
		t.Errorf("%d round-limit lines, want exactly 1: %v", got, ts.Warns.all())
	}
	if got := ts.Warns.countContaining("was not run; storing what it said as text"); got != 1 {
		t.Errorf("%d stored-unrun lines, want one naming the last reply's calls: %v", got, ts.Warns.all())
	}
	if !strings.Contains(ts.Warns.joined(), "set_timer, task_list") {
		t.Errorf("the stored-unrun line should name both kinds: %s", ts.Warns.joined())
	}
}

// A turn on the streamed path runs the ticket call too, and the prose is
// buffered so the SSE stream carries the result between the person's
// message and the answer, exactly as the waited path does.
func TestTicketCallOnTheStreamedPath(t *testing.T) {
	ts := newTestServer(t)
	tk := ts.withTickets("task_list")
	tk.result = func(string, string) string {
		return "7c4eacc0 (“fix header row”) active."
	}

	// First streamed request: the call. The gate swaps the script before the
	// first chunk leaves, so the continuation round streams the answer.
	ts.Upstream.StreamScript = &streamScript{
		ToolName: "task_list",
		ToolArgs: `{"project":"orc.man"}`,
		Gate: func(chunk int, _ context.Context) {
			if chunk == 0 {
				ts.Upstream.StreamScript = &streamScript{Deltas: []string{"One ticket is open."}}
			}
		},
	}

	conv := open(t, ts)
	rec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages",
		map[string]any{"content": "what is open?", "stream": true})
	if rec.Code != http.StatusOK {
		t.Fatalf("streamed turn = %d %s", rec.Code, rec.Body)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "One ticket is open.") {
		t.Errorf("stream body lacks the answer: %s", body)
	}
	if got := tk.called(); len(got) != 1 || got[0].name != "task_list" {
		t.Errorf("runner calls = %+v, want the one task_list", got)
	}
	if got := ts.Warns.countContaining("ticket call beside a call this server does not offer"); got != 0 {
		t.Errorf("a clean ticket turn logged refusals: %v", ts.Warns.all())
	}
	es := ts.entries(conv.ID)
	if len(es) != 3 || !strings.HasPrefix(es[1].Content, "task_list: ") {
		t.Errorf("log = %+v, want user, prose result, answer", es)
	}
}

// The catalog is looked at when a person actually speaks, and a refresh that
// finds the endpoint down changes nothing: the turn still runs its ticket
// call on the names already read.
func TestUnrefreshableCatalogStillRunsCalls(t *testing.T) {
	ts := newTestServer(t)
	tk := ts.withTickets("complete")
	ts.Upstream.Reply = func(fakeUpstreamRequest) (int, string) {
		return http.StatusOK, completionBody(`{"role":"assistant","content":"noted"}`, "stop", testPromptTokens)
	}
	conv := open(t, ts)
	ts.mustPost(conv.ID, "hi")
	if n := tk.refreshCount(); n != 1 {
		t.Errorf("refreshes = %d, want one per turn", n)
	}
}
