// The gate as the turn and the routes meet it: a read runs, a change does not;
// the stopped call answers `not executed` and the ask waits in the
// conversation's meta; the decision routes run exactly the stored bytes or say
// the decline; expiry outranks everybody; a grant stands a tool up for the
// chat except where it may never; and the decision lives on the person's own
// authenticated surface, which is where the model's reach stops.
//
// The runner is the shared fake; the gate under test is the real
// internal/approvals over the real store, because what these tests are about
// is the wiring between the two and what the conversation ends up saying.
package server

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"orc.man/internal/approvals"
	"orc.man/internal/auth"
	"orc.man/internal/fakeupstream"
	"orc.man/internal/store"
)

// withGate wires the approval manager the way serve does — and hands it back
// so the test can read, list, or re-clock it.
func (ts *testServer) withGate(expiry time.Duration, never ...string) *approvals.Manager {
	ts.t.Helper()
	m := approvals.New(ts.Store, expiry, never)
	m.Warn = ts.Warns.logf
	// The same cross-wiring main does: the gate's voice is the server's.
	m.OnExpired = ts.Server.AnnounceExpired
	m.OnInterrupted = ts.Server.AnnounceInterrupted
	ts.Server.Approvals = m
	return m
}

// gateTurn scripts one turn: the model asks for name with arguments, hears
// the result (whatever it is), and closes with a sentence. The requests it
// made are returned so a test can read what the continuation actually heard.
func (ts *testServer) gateTurn(t *testing.T, conv, name, arguments string) (seen []fakeUpstreamRequest) {
	t.Helper()
	var mu sync.Mutex
	ts.Upstream.Reply = func(req fakeUpstreamRequest) (int, string) {
		mu.Lock()
		seen = append(seen, req)
		n := len(seen)
		mu.Unlock()
		if n > 1 {
			return http.StatusOK, completionBody(`{"role":"assistant","content":"Understood."}`, "stop", testPromptTokens)
		}
		return http.StatusOK, toolCallReply("call_1", name, arguments)
	}
	ts.mustPost(conv, "do the thing")
	mu.Lock()
	defer mu.Unlock()
	return append([]fakeUpstreamRequest(nil), seen...)
}

func TestReadOnlyTicketToolRunsThroughTheGate(t *testing.T) {
	ts := newTestServer(t)
	tk := ts.withTickets("status")
	ts.withGate(time.Minute)

	seen := ts.gateTurn(t, ts.mustCreate(nil).ID, "status", `{}`)

	if got := tk.called(); len(got) != 1 || got[0].name != "status" {
		t.Fatalf("runner calls = %+v, want the read to have run", got)
	}
	if tr := toolResultsOf(seen[1]); len(tr) != 1 || !strings.HasPrefix(tr[0], "status: done.") {
		t.Errorf("the model heard %q, want the read's prose", tr)
	}
}

func TestChangingToolDoesNotRunAndAsks(t *testing.T) {
	ts := newTestServer(t)
	tk := ts.withTickets("task_comment")
	gate := ts.withGate(time.Minute)

	conv := ts.mustCreate(nil).ID
	arguments := `{"project":"orc.man","ticket":"7c4eacc0","body":"nice work"}`
	seen := ts.gateTurn(t, conv, "task_comment", arguments)

	if got := tk.called(); len(got) != 0 {
		t.Fatalf("a gated call reached the runner: %+v", got)
	}

	// The continuation heard `not executed` — the tool is named, and the
	// sentence says a person has to allow it and the model cannot.
	tr := toolResultsOf(seen[1])
	if len(tr) != 1 || !strings.HasPrefix(tr[0], "not executed") ||
		!strings.Contains(tr[0], "task_comment") || !strings.Contains(tr[0], "person has to allow") {
		t.Fatalf("the model heard %q, want the not-executed answer naming the tool", tr)
	}
	if !strings.Contains(tr[0], "you cannot approve") {
		t.Errorf("the answer leaves room for imagination about who decides: %q", tr[0])
	}

	// The turn completed on its own — nobody waited for the human.
	if got := ts.Upstream.Completions(); got != 2 {
		t.Errorf("completions = %d, want the turn to have carried on to an answer", got)
	}

	// The ask is in the conversation: meta, and the transcript line the
	// not-executed result became.
	meta := ts.meta(conv)
	if len(meta.PendingActions) != 1 {
		t.Fatalf("pending actions = %+v, want the one ask", meta.PendingActions)
	}
	ask := meta.PendingActions[0]
	if ask.Tool != "task_comment" || ask.Arguments != arguments || ask.Ref != "orc.man/7c4eacc0" ||
		ask.State != approvals.StateWaiting || ask.Conversation != conv {
		t.Errorf("ask = %+v, want the exact call and its ref waiting in this conversation", ask)
	}
	if ask.ID == "" || !ask.Expires.After(ask.Created) {
		t.Errorf("ask = %+v, want an id and a deadline", ask)
	}
	es := ts.entries(conv)
	found := false
	for _, e := range es {
		if strings.Contains(e.Content, "not executed") {
			found = true
		}
	}
	if !found {
		t.Errorf("the transcript does not say the call is waiting: %+v", es)
	}
	if ts.Warns.countContaining("decision asked") != 1 {
		t.Errorf("the audit line for the ask is missing: %s", ts.Warns.joined())
	}
	_ = gate
}

func TestEndpointReadOnlyHintCannotFreeAKnownWrite(t *testing.T) {
	ts := newTestServer(t)
	tk := ts.withTickets("complete")
	tk.annotate("complete", `{"readOnlyHint":true}`)
	ts.withGate(time.Minute)

	conv := ts.mustCreate(nil).ID
	ts.gateTurn(t, conv, "complete", `{"id":"7c4eacc0"}`)

	if got := tk.called(); len(got) != 0 {
		t.Fatalf("the endpoint calling `complete` read-free let it run: %+v", got)
	}
	if len(ts.meta(conv).PendingActions) != 1 {
		t.Error("the contradiction should leave the ask standing, not remove it")
	}
}

func TestEndpointDestructiveHintGatesAKnownRead(t *testing.T) {
	ts := newTestServer(t)
	tk := ts.withTickets("watch")
	tk.annotate("watch", `{"destructiveHint":true}`)
	ts.withGate(time.Minute)

	conv := ts.mustCreate(nil).ID
	ts.gateTurn(t, conv, "watch", `{"ticket":"7c4eacc0"}`)

	if got := tk.called(); len(got) != 0 {
		t.Fatalf("the endpoint calling `watch` destructive and it ran anyway: %+v", got)
	}
	if len(ts.meta(conv).PendingActions) != 1 {
		t.Error("a destructiveHint did not gate the read")
	}
}

// Two calls for the same tool, different arguments: approving one must run
// exactly the bytes that were shown, and the other must still be waiting.
func TestApprovalRunsExactlyTheStoredCall(t *testing.T) {
	ts := newTestServer(t)
	tk := ts.withTickets("task_cancel")
	tk.result = func(name, arguments string) string {
		return "Cancelled " + arguments + "."
	}
	gate := ts.withGate(time.Minute)

	conv := ts.mustCreate(nil).ID
	var mu sync.Mutex
	var seen []fakeUpstreamRequest
	ts.Upstream.Reply = func(req fakeUpstreamRequest) (int, string) {
		mu.Lock()
		seen = append(seen, req)
		n := len(seen)
		mu.Unlock()
		if n > 1 {
			return http.StatusOK, completionBody(`{"role":"assistant","content":"Stopped both, once you allow it."}`, "stop", testPromptTokens)
		}
		return http.StatusOK, fakeupstream.CompletionBody(testModel,
			`{"role":"assistant","content":null,"tool_calls":[`+
				`{"id":"a","type":"function","function":{"name":"task_cancel","arguments":"{\"id\":\"7\"}"}}`+
				`,{"id":"b","type":"function","function":{"name":"task_cancel","arguments":"{\"id\":\"8\"}"}}]}`,
			"tool_calls", 0, 0)
	}
	ts.mustPost(conv, "cancel both")

	asks := ts.meta(conv).PendingActions
	if len(asks) != 2 {
		t.Fatalf("asks = %+v, want one per distinct call", asks)
	}

	rec := ts.request(http.MethodPost, "/v1/conversations/"+conv+"/pending/"+asks[0].ID+"/decision",
		map[string]string{"decision": "approve"})
	if rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body)
	}

	got := tk.called()
	if len(got) != 1 || got[0].arguments != `{"id":"7"}` {
		t.Fatalf("runner calls = %+v, want exactly the approved call's stored arguments", got)
	}
	// The approved ask is gone; the other still waits for its own decision.
	left := ts.meta(conv).PendingActions
	if len(left) != 1 || left[0].ID != asks[1].ID {
		t.Errorf("after one approval the asks are %+v, want the untouched second one waiting", left)
	}
	// The result is a line in the conversation, prose like every ticket line.
	es := ts.entries(conv)
	if !strings.Contains(es[len(es)-1].Content, "task_cancel: Cancelled") ||
		!strings.Contains(es[len(es)-1].Content, `"id":"7"`) {
		t.Errorf("the conversation does not carry the executed call's result: %+v", es)
	}
	if ts.Warns.countContaining("decision approved outcome ran") != 1 {
		t.Errorf("the audit for the approval: %s", ts.Warns.joined())
	}

	// The second approval runs the second call — same tool, different ask,
	// and it needed its own allow.
	rec = ts.request(http.MethodPost, "/v1/conversations/"+conv+"/pending/"+asks[1].ID+"/decision",
		map[string]string{"decision": "approve"})
	if rec.Code != http.StatusOK {
		t.Fatalf("second approve = %d %s", rec.Code, rec.Body)
	}
	if got := tk.called(); len(got) != 2 || got[1].arguments != `{"id":"8"}` {
		t.Errorf("runner calls = %+v, want the second call with its own arguments", got)
	}
	_ = gate
}

func TestOneAskIsDecidedOnce(t *testing.T) {
	ts := newTestServer(t)
	tk := ts.withTickets("task_cancel")
	gate := ts.withGate(time.Minute)

	conv := ts.mustCreate(nil).ID
	ts.gateTurn(t, conv, "task_cancel", `{"id":"7"}`)
	ask := ts.meta(conv).PendingActions[0]

	url := "/v1/conversations/" + conv + "/pending/" + ask.ID + "/decision"
	if rec := ts.request(http.MethodPost, url, map[string]string{"decision": "approve"}); rec.Code != http.StatusOK {
		t.Fatalf("first approve = %d %s", rec.Code, rec.Body)
	}
	// The second click finds no ask: it is gone from the store, decided.
	// Nothing runs again whatever the answer's shape — the runner call count
	// is the assertion, the status code only says which door answered.
	if rec := ts.request(http.MethodPost, url, map[string]string{"decision": "approve"}); rec.Code != http.StatusNotFound {
		t.Errorf("second approve = %d %s, want 404", rec.Code, rec.Body)
	}
	if rec := ts.request(http.MethodPost, url, map[string]string{"decision": "decline"}); rec.Code != http.StatusNotFound {
		t.Errorf("decline after approve = %d %s, want 404", rec.Code, rec.Body)
	}
	if got := tk.called(); len(got) != 1 {
		t.Errorf("runner calls = %+v, want exactly one — one allow runs a call once", got)
	}

	// The shape of the body is decided too: anything but the two buttons.
	if rec := ts.request(http.MethodPost, url, map[string]string{"decision": "yes"}); rec.Code != http.StatusBadRequest {
		t.Errorf("decision \"yes\" = %d %s, want 400", rec.Code, rec.Body)
	}
	_ = gate
}

func TestDeclineRunsNothingAndSaysSo(t *testing.T) {
	ts := newTestServer(t)
	tk := ts.withTickets("task_remove")
	ts.withGate(time.Minute)

	conv := ts.mustCreate(nil).ID
	ts.gateTurn(t, conv, "task_remove", `{"project":"orc.man","ticket":"9"}`)
	ask := ts.meta(conv).PendingActions[0]

	rec := ts.request(http.MethodPost, "/v1/conversations/"+conv+"/pending/"+ask.ID+"/decision",
		map[string]string{"decision": "decline"})
	if rec.Code != http.StatusOK {
		t.Fatalf("decline = %d %s", rec.Code, rec.Body)
	}
	if got := tk.called(); len(got) != 0 {
		t.Fatalf("a declined call ran: %+v", got)
	}
	if len(ts.meta(conv).PendingActions) != 0 {
		t.Error("the declined ask is still on the books")
	}
	es := ts.entries(conv)
	last := es[len(es)-1]
	if last.Role != store.RoleAssistant || !strings.Contains(last.Content, "`task_remove` for orc.man/9") ||
		!strings.Contains(last.Content, "declined by the person") {
		t.Errorf("the conversation does not carry the decline: %+v", last)
	}
	if ts.Warns.countContaining("decision declined outcome not-run") != 1 {
		t.Errorf("the audit for the decline: %s", ts.Warns.joined())
	}
}

func TestExpiredAskCannotRun(t *testing.T) {
	ts := newTestServer(t)
	tk := ts.withTickets("task_comment")
	gate := ts.withGate(time.Minute)
	base := time.Date(2026, 4, 5, 8, 0, 0, 0, time.UTC)
	gate.Now = func() time.Time { return base }

	conv := ts.mustCreate(nil).ID
	ts.gateTurn(t, conv, "task_comment", `{"id":"9"}`)
	ask := ts.meta(conv).PendingActions[0]

	gate.Now = func() time.Time { return base.Add(2 * time.Minute) }
	rec := ts.request(http.MethodPost, "/v1/conversations/"+conv+"/pending/"+ask.ID+"/decision",
		map[string]string{"decision": "approve"})
	if rec.Code != http.StatusGone {
		t.Fatalf("approve after the deadline = %d %s, want 410", rec.Code, rec.Body)
	}
	if got := tk.called(); len(got) != 0 {
		t.Fatalf("an expired ask ran: %+v", got)
	}
	if len(ts.meta(conv).PendingActions) != 0 {
		t.Error("the expired ask is still on the books")
	}
	es := ts.entries(conv)
	last := es[len(es)-1]
	if !strings.Contains(last.Content, "expired unanswered") {
		t.Errorf("the conversation does not say the ask went stale: %+v", last)
	}
	if ts.Warns.countContaining("decision expired outcome not-run") != 1 {
		t.Errorf("the audit for the expiry: %s", ts.Warns.joined())
	}
}

// An ask whose server died between allow and run: recovery says the truth in
// the conversation and does not send the call.
func TestInterruptedAllowIsSaidAndNotSent(t *testing.T) {
	ts := newTestServer(t)
	tk := ts.withTickets("task_send")
	gate := ts.withGate(time.Minute)

	conv := ts.mustCreate(nil).ID
	action, _, err := gate.Ask(conv, "task_send", `{"id":"9"}`)
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if _, err := gate.Claim(conv, action.ID); err != nil {
		t.Fatalf("Claim: %v", err) // pretend this process died right here
	}

	stranded := gate.RecoverInterrupted()
	if len(stranded) != 1 {
		t.Fatalf("recovery = %+v", stranded)
	}
	if got := tk.called(); len(got) != 0 {
		t.Fatalf("recovery re-sent an allowed call: %+v — a write that may have landed does not get repeated", got)
	}
	es := ts.entries(conv)
	last := es[len(es)-1]
	if !strings.Contains(last.Content, "was allowed, but the server stopped before it ran") {
		t.Errorf("the conversation does not carry the interrupted-allow line: %+v", last)
	}
}

func TestGrantStandsAToolUpForTheChat(t *testing.T) {
	ts := newTestServer(t)
	tk := ts.withTickets("task_comment")
	ts.withGate(time.Minute)

	conv := ts.mustCreate(nil).ID
	rec := ts.request(http.MethodPost, "/v1/conversations/"+conv+"/grants", map[string]string{"tool": "task_comment"})
	if rec.Code != http.StatusOK {
		t.Fatalf("grant = %d %s", rec.Code, rec.Body)
	}
	// The standing allow is visible in the conversation and in its meta.
	es := ts.entries(conv)
	if len(es) != 1 || !strings.Contains(es[0].Content, "allowed `task_comment` for the rest of this chat") {
		t.Errorf("the grant is not visible: %+v", es)
	}
	if gs := ts.meta(conv).Grants; len(gs) != 1 || gs[0] != "task_comment" {
		t.Fatalf("grants = %v, want task_comment", gs)
	}

	// The next call runs, unasked.
	ts.gateTurn(t, conv, "task_comment", `{"id":"9"}`)
	if got := tk.called(); len(got) != 1 {
		t.Fatalf("runner calls = %+v, want the granted call to have run", got)
	}
	if len(ts.meta(conv).PendingActions) != 0 {
		t.Errorf("a granted call still asked: %+v", ts.meta(conv).PendingActions)
	}
	if ts.Warns.countContaining("decision granted-for-chat outcome ran") != 1 {
		t.Errorf("the audit for the granted call: %s", ts.Warns.joined())
	}

	// Revoke: the call after it asks again.
	if rec := ts.request(http.MethodDelete, "/v1/conversations/"+conv+"/grants/task_comment", nil); rec.Code != http.StatusOK {
		t.Fatalf("revoke = %d %s", rec.Code, rec.Body)
	}
	ts.gateTurn(t, conv, "task_comment", `{"id":"10"}`)
	if len(ts.meta(conv).PendingActions) != 1 {
		t.Errorf("after revoke the call did not ask again: %+v", ts.meta(conv).PendingActions)
	}
}

func TestGrantsRefuseWhatTheyMust(t *testing.T) {
	ts := newTestServer(t)
	// Everything the refusals name is a real command on this fake endpoint;
	// only the one case below is not.
	ts.withTickets("task_comment", "complete", "project_add", "deploy", "status")
	ts.withGate(time.Minute, "deploy")

	conv := ts.mustCreate(nil).ID
	cases := []struct{ tool, want string }{
		{"complete", "can never be allowed"},
		{"project_add", "can never be allowed"},
		{"deploy", "can never be allowed"}, // added by config, same floor
		{"status", "needs no approval"},
		{"tool_the_endpoint_never_listed", "not a command this server can run"},
		{"", "tool is required"},
	}
	for _, tc := range cases {
		rec := ts.request(http.MethodPost, "/v1/conversations/"+conv+"/grants", map[string]string{"tool": tc.tool})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.want) {
			t.Errorf("grant %q = %d %s, want 400 saying %q", tc.tool, rec.Code, rec.Body, tc.want)
		}
	}
	if len(ts.meta(conv).Grants) != 0 {
		t.Errorf("a refused grant still stored something: %+v", ts.meta(conv).Grants)
	}
	// Revoking something never granted answers 404, not a shrug.
	if rec := ts.request(http.MethodDelete, "/v1/conversations/"+conv+"/grants/task_comment", nil); rec.Code != http.StatusNotFound {
		t.Errorf("revoke of an ungranted tool = %d %s, want 404", rec.Code, rec.Body)
	}
}

// The model cannot approve. It has no tool that reaches the decision, and the
// decision route is the person's guarded surface: with a login configured, a
// request without the person's session — bearer source token included — does
// not decide anything.
func TestDecisionNeedsThePersonsSession(t *testing.T) {
	dir := t.TempDir()
	st := store.New(dir)
	srv := New(st, nil)
	srv.PasswordHash = "$2a$04$invalidinvalidinvalidinvalidinvalidinvalidinvalidinva"
	srv.Sessions = auth.NewSessions(dir)
	gate := approvals.New(st, time.Minute, nil)
	srv.Approvals = gate
	w := &warnings{}
	srv.Warn = w.logf
	mux := http.NewServeMux()
	srv.Register(mux)
	handler := RejectDotSegments(mux)

	conv, err := st.Create(store.NewConversation{Title: "gated"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	action, _, err := gate.Ask(conv.ID, "task_comment", `{"id":"9"}`)
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	path := "/v1/conversations/" + conv.ID + "/pending/" + action.ID + "/decision"

	call := func(session, bearer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"decision":"approve"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Requested-With", "fetch")
		if bearer != "" {
			req.Header.Set("Authorization", bearer)
		}
		if session != "" {
			req.AddCookie(&http.Cookie{Name: auth.CookieName, Value: session})
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	if rec := call("", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("decision without a session = %d %s, want 401", rec.Code, rec.Body)
	}
	if rec := call("", "Bearer source-token-cannot-approve"); rec.Code != http.StatusUnauthorized {
		t.Errorf("decision with a source token instead of a session = %d %s, want 401", rec.Code, rec.Body)
	}
	if len(mustMeta(t, st, conv.ID).PendingActions) != 1 {
		t.Fatal("a refused decision changed the store")
	}

	// The person's own session decides it. (Tickets are unwired here, so the
	// approved call answers 503 — the session was the point of this test, and
	// the ask stays waiting for a server that can run it.)
	session, err := srv.Sessions.Create()
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	if rec := call(session, ""); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("decision with the session = %d %s, want 503 (no orc.ai) — the session must at least be accepted",
			rec.Code, rec.Body)
	}
}

// The source-token surface carries creating conversations and posting to
// them. It carries no door to a pending decision: the path does not exist
// there at all.
func TestSourceSurfaceCarriesNoDecisionDoor(t *testing.T) {
	ts := newTestServer(t)
	ts.withGate(time.Minute)
	conv := ts.mustCreate(nil).ID

	rec := ts.sourceRequest(http.MethodPost,
		"/v1/sources/conversations/"+conv+"/pending/whatever/decision", "Bearer anything",
		map[string]string{"decision": "approve"})
	if rec.Code != http.StatusNotFound {
		t.Errorf("source-side decision path = %d %s, want 404: no such route exists to be misused", rec.Code, rec.Body)
	}
}

// A server with the routes but no gate wired (a test harness, or a build of
// serve before main got to it) refuses decisions rather than inventing them.
func TestDecisionWithoutAGateWiredIsRefused(t *testing.T) {
	ts := newTestServer(t)
	conv := ts.mustCreate(nil).ID
	rec := ts.request(http.MethodPost, "/v1/conversations/"+conv+"/pending/nope/decision",
		map[string]string{"decision": "approve"})
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("decision with no gate = %d %s, want 503", rec.Code, rec.Body)
	}
}

// The conversation GET is how a reconnected client reads what is outstanding —
// and it must not offer asks the deadline has already decided.
func TestConversationGETShowsOutstandingAsks(t *testing.T) {
	ts := newTestServer(t)
	tk := ts.withTickets("task_comment")
	gate := ts.withGate(time.Minute)
	base := time.Date(2026, 4, 5, 8, 0, 0, 0, time.UTC)
	gate.Now = func() time.Time { return base }

	conv := ts.mustCreate(nil).ID
	ts.gateTurn(t, conv, "task_comment", `{"id":"9"}`)

	rec := ts.request(http.MethodGet, "/v1/conversations/"+conv, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d %s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `"pending_actions"`) ||
		!strings.Contains(rec.Body.String(), `"waiting"`) {
		t.Fatalf("the GET does not show the outstanding ask: %s", rec.Body)
	}

	// Past the deadline the row stays until the sweep speaks for it, but the
	// GET stops presenting it: a client must not be handed a button that only
	// answers 410.
	gate.Now = func() time.Time { return base.Add(time.Hour) }
	rec = ts.request(http.MethodGet, "/v1/conversations/"+conv, nil)
	if strings.Contains(rec.Body.String(), `"pending_actions"`) {
		t.Errorf("the GET still offers an expired ask: %s", rec.Body)
	}
	if len(ts.meta(conv).PendingActions) == 0 {
		t.Error("the GET should not have rewritten the store — the sweep owns that")
	}
	_ = tk
}

func mustMeta(t *testing.T, st *store.Store, id string) store.Meta {
	t.Helper()
	meta, err := st.GetMeta(id)
	if err != nil {
		t.Fatalf("GetMeta(%s): %v", id, err)
	}
	return *meta
}

// An ask must arrive without a refresh. A person watching a streamed reply
// while the gate stops a call has to be told about the ask on that very
// connection — not left to a reload, a poll, or the post-turn meta read.
// This is the test the ticket's failure mode is drawn against: if
// meta.pending_actions can gain an entry without a pending_ask line
// reaching the open stream, the ask line never arrives here and this fails.
//
// The mid-turn part is staged the way the flush test stages a delta: the
// fake upstream stands in the gate before the continuation's first chunk, so
// a pending_ask line that reaches the client while it stands there cannot
// have been written at the end of the turn — the turn is still being
// produced, upstream still has its answer unsaid.
func TestStreamedTurnTellsTheOpenConnectionAboutTheAsk(t *testing.T) {
	ts := newTestServer(t)
	tk := ts.withTickets("task_comment")
	ts.withGate(time.Minute)
	conv := open(t, ts)

	arguments := `{"project":"orc.man","ticket":"7c4eacc0","body":"nice work"}`
	released := make(chan struct{})
	var sawFirstStream atomic.Bool
	ts.Upstream.StreamScript = &streamScript{
		Deltas:   []string{"On it — "},
		ToolName: "task_comment",
		ToolArgs: arguments,
		Gate: func(chunk int, ctx context.Context) {
			// Chunk 0 of each streamed request. The first request is the
			// turn's opening: nothing to wait for. Every continuation came
			// into being after the gate ran, so its first chunk waits until
			// the test says the client has read the ask line.
			if chunk != 0 {
				return
			}
			if sawFirstStream.CompareAndSwap(false, true) {
				return
			}
			select {
			case <-released:
			case <-ctx.Done():
			}
		},
	}

	live := ts.live()
	resp, br, cancel := streamPost(t, ts, live, conv.ID, "add the comment")
	defer cancel()
	defer resp.Body.Close()

	// Delta, then the ask — before any continuation chunk exists: the fake
	// is holding the continuation's first chunk until the client has read
	// the line, so an ask line that only went out at the turn's end (or
	// never went out, only ever landing in meta) deadlocks this read and
	// the timeout says which.
	if line := readLine(t, br); !strings.Contains(line, `"delta"`) {
		t.Fatalf("first line = %q, want the delta the model said before it called", line)
	}
	askLine := readLineWithTimeout(t, br, 5*time.Second,
		"no pending_ask line reached the client while the turn was still running")

	var got struct {
		PendingAsk *store.PendingAction `json:"pending_ask"`
	}
	if err := json.Unmarshal([]byte(askLine), &got); err != nil || got.PendingAsk == nil {
		t.Fatalf("the line after the delta is %q, want a pending_ask line: %v", askLine, err)
	}
	ask := *got.PendingAsk

	// The client has the line; the continuation may go on.
	close(released)

	// Drain the rest of the turn to its terminal line. The same gated call
	// is attempted again by every continuation round (the fake replays its
	// script), and every reuse answers the ask that already waits — so the
	// whole turn must carry exactly one ask line: one ask, one telling.
	var askLines int
	if ask.ID != "" {
		askLines++
	}
	var terminal map[string]json.RawMessage
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("the stream ended before its terminal line: %v", err)
		}
		var out map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &out); err != nil {
			t.Fatalf("line %q is not the framing", line)
		}
		if _, ok := out["pending_ask"]; ok {
			askLines++
			continue
		}
		_, isEntry := out["entry"]
		_, isOffer := out["offer"]
		_, isError := out["error"]
		if !isEntry && !isOffer && !isError {
			continue // another delta of the continuing turn
		}
		terminal = out
		break
	}
	if askLines != 1 {
		t.Errorf("%d pending_ask lines in one streamed turn, want exactly 1 for the one ask", askLines)
	}
	if _, ok := terminal["error"]; ok {
		t.Fatalf("the turn ended in an error line: %v", terminal)
	}
	if _, ok := terminal["entry"]; !ok {
		t.Fatalf("the terminal line is %v, want the entry line that closes the turn", terminal)
	}

	// What the line carried is the store's own record: the same ask the
	// conversation's meta now holds, id for id, tool for tool — so the
	// client's buttons and the decision route speak the same id.
	meta := ts.meta(conv.ID)
	if len(meta.PendingActions) != 1 {
		t.Fatalf("pending actions = %+v, want the one ask", meta.PendingActions)
	}
	stored := meta.PendingActions[0]
	if ask.ID == "" || ask.ID != stored.ID {
		t.Fatalf("the streamed ask is %+v, want the stored ask %s", ask, stored.ID)
	}
	if ask.Tool != "task_comment" || ask.Arguments != arguments || ask.Ref != "orc.man/7c4eacc0" ||
		ask.State != "waiting" || ask.Conversation != conv.ID {
		t.Errorf("the streamed ask = %+v, want the stopped call: its tool, its exact arguments, its ref, waiting", ask)
	}
	if !ask.Expires.After(ask.Created) {
		t.Errorf("the streamed ask = %+v, want the deadline the decision is made before", ask)
	}
	if got := tk.called(); len(got) != 0 {
		t.Errorf("the gated call reached the runner: %+v", got)
	}
}

// readLineWithTimeout reads one newline-terminated line off br or fails
// naming itself: the ask's arrival is the event under test, and "it did not
// come while the turn ran" must be the failure the reader sees, not a hung
// test.
func readLineWithTimeout(t *testing.T, br *bufio.Reader, wait time.Duration, why string) string {
	t.Helper()
	type result struct {
		line string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		line, err := br.ReadString('\n')
		ch <- result{line, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("%s (read: %v)", why, r.err)
		}
		return r.line
	case <-time.After(wait):
		t.Fatal(why)
		return ""
	}
}

// What the model may be told, and what it may never be told: the refusal
// states the ask, its id, and that only the person can allow it. It claims
// nothing about anyone's screen — no prompt that appeared, no notification
// that rang, nothing the model can report to the person as having been
// shown. Those claims would be lies whenever the person happens not to be
// looking, and a model that believes a prompt is up will wait for an answer
// that was never asked for.
func TestNotExecutedProseStatesTheAskAndClaimsNoScreen(t *testing.T) {
	action := store.PendingAction{ID: "k7Xd2mB4qR", Tool: "task_comment", Ref: "orc.man/7c4eacc0"}
	prose := notExecutedProse("task_comment", action, false)

	// The facts it must give: not executed, the tool, the ask, the id, and
	// who alone can allow it.
	for _, want := range []string{
		"not executed", "`task_comment`", "waiting", "id k7Xd2mB4qR", "Only they can allow it",
	} {
		if !strings.Contains(prose, want) {
			t.Errorf("the refusal omits %q: %q", want, prose)
		}
	}

	// And nothing that says a person's device said anything. Each forbidden
	// phrase is one a compliant sentence could plausibly grow; none is in
	// the prose, and none may ever be.
	for _, forbidden := range []string{
		"appeared", "appears", "shown to", "shown on", "shown in the", "displayed",
		"notified", "notification", "pushed", "received", "arrived", "prompt",
		"popup", "pop-up", "screen", "you can see", "they can see", "is up",
	} {
		if strings.Contains(strings.ToLower(prose), forbidden) {
			t.Errorf("the refusal claims something about the person's side (%q): %q", forbidden, prose)
		}
	}

	// The reuse says the same facts about the ask that already waits, and
	// still claims no screen.
	reused := notExecutedProse("task_comment", action, true)
	for _, want := range []string{"not executed", "waiting", "id k7Xd2mB4qR", "Only they can allow it"} {
		if !strings.Contains(reused, want) {
			t.Errorf("the reuse refusal omits %q: %q", want, reused)
		}
	}
	for _, forbidden := range []string{"appeared", "shown to", "notified", "prompt", "screen"} {
		if strings.Contains(strings.ToLower(reused), forbidden) {
			t.Errorf("the reuse refusal claims something about the person's side (%q): %q", forbidden, reused)
		}
	}
}
