package server

// The streamed turn's tests: what a stream:true post answers with, line by
// line, what a half stream leaves in the log, and what one turn appends when it
// arrives in pieces. Assertions on framing go through the same ndjson helper
// and the same line types the handler writes with — that is the one-framing
// guarantee, checked rather than intended.
//
// Two kinds of transport here, deliberately. Recorded requests can see a whole
// body but never its timing, so they carry the shape assertions; the timing
// assertions — a delta observable while the next one has not been written, a
// cancellation reaching the upstream while a line sits unread — go through
// ts.live(), a real loopback connection to the same handler and the same fake
// upstream.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"orc.man/internal/store"
)

// nopFlusher is the http.Flusher a test needs to build expected lines through
// the handler's own framer over a bytes.Buffer. It does not count flushes:
// nothing a test asserts depends on how many times a buffer was flushed, and
// the flushes worth asserting on are asserted live, through a real connection,
// where a missing one fails the read.
type nopFlusher struct{}

func (nopFlusher) Flush() {}

// wantLine is a line exactly as the handler's framer would write it: same
// encoder, same struct, same newline. Comparing raw lines this way catches
// framing drift a decode-based test would sleep through.
func wantLine(t *testing.T, v any) string {
	t.Helper()
	var buf bytes.Buffer
	if err := newNDJSON(&buf, nopFlusher{}).write(v); err != nil {
		t.Fatalf("build the expected line: %v", err)
	}
	return buf.String()
}

// streamPost posts a stream:true message to the live server and returns the
// response, its open body's reader, and the request's cancel — a caller who
// means to hang up cancels it; everyone else defers it.
func streamPost(t *testing.T, ts *testServer, live *httptest.Server, id, content string) (*http.Response, *bufio.Reader, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	body := `{"content":` + jsonString(content) + `,"stream":true}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		live.URL+"/v1/conversations/"+id+"/messages", strings.NewReader(body))
	if err != nil {
		cancel()
		t.Fatalf("build the streamed post: %v", err)
	}
	// The page sends it on every call; this hand-built request is the page.
	req.Header.Set("X-Requested-With", "fetch")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("streamed post: %v", err)
	}
	return resp, bufio.NewReader(resp.Body), cancel
}

// readLine reads one framed line, failing the test on any error including the
// body ending early.
func readLine(t *testing.T, br *bufio.Reader) string {
	t.Helper()
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read one ndjson line: %v (got %q so far)", err, line)
	}
	return line
}

// A streamed turn answers application/x-ndjson with one line per delta and then
// exactly one terminal line carrying the persisted entry; the entry's content
// is exactly the deltas concatenated — compared as strings, not vibes — and
// last_prompt_tokens carries the usage the stream's last chunk reported. The
// status is 200, not the waited turn's 201: the turn was created the moment
// the head went out, and a status written afterwards would be a fiction.
func TestAStreamedTurnAnswersDeltaLinesThenOneEntryLine(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)
	ts.Upstream.StreamScript = &streamScript{
		Deltas: []string{"Fl", "ow ", "ing"},
	}

	live := ts.live()
	resp, br, cancel := streamPost(t, ts, live, conv.ID, "say it")
	defer cancel()
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (a stream is created at its head)", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != contentTypeNDJSON {
		t.Errorf("Content-Type = %q, want %q", ct, contentTypeNDJSON)
	}

	deltas := []string{}
	for _, want := range []string{"Fl", "ow ", "ing"} {
		line := readLine(t, br)
		if line != wantLine(t, streamDelta{Delta: want}) {
			t.Fatalf("delta line = %q, want %q — framing is one helper's and both sides must read the same", line, wantLine(t, streamDelta{Delta: want}))
		}
		deltas = append(deltas, want)
	}

	line := readLine(t, br)
	var out messageReply
	if err := json.Unmarshal([]byte(line), &out); err != nil {
		t.Fatalf("terminal line %q is not a turn reply: %v", line, err)
	}
	if out.Offer != nil {
		t.Fatalf("terminal line carries an offer %+v, want an entry", out.Offer)
	}
	if out.Entry == nil {
		t.Fatalf("terminal line %q carries neither an entry nor an offer", line)
	}

	// The point of the whole ticket, as a string comparison: what streamed is
	// what was stored.
	if got, want := strings.Join(deltas, ""), out.Entry.Content; got != want {
		t.Errorf("persisted entry = %q, want the deltas joined %q", want, got)
	}
	if out.Entry.Role != store.RoleAssistant || out.Entry.Author != store.AuthorApp {
		t.Errorf("entry = %s by %s, want an assistant turn by %s",
			out.Entry.Role, out.Entry.Author, store.AuthorApp)
	}
	if out.Entry.Incomplete {
		t.Error("a turn that streamed to its end is marked incomplete")
	}
	if out.LastPromptTokens != testPromptTokens {
		t.Errorf("last_prompt_tokens = %d, want the %d the usage chunk said", out.LastPromptTokens, testPromptTokens)
	}

	// And the body is over: no fourth line waiting after the terminal one.
	if extra, err := br.ReadString('\n'); err == nil {
		t.Errorf("the body kept writing after the terminal line: %q", extra)
	}

	// The meta records what the call measured, same as the waited turn.
	if m := ts.meta(conv.ID); m.LastPromptTokens != testPromptTokens {
		t.Errorf("meta last_prompt_tokens = %d, want %d", m.LastPromptTokens, testPromptTokens)
	}
}

// The flush is the feature: a client that has read the first delta line must be
// able to read it while the fake upstream has not yet been allowed to write the
// second. The gate blocks chunk 1 until the test says so; if the endpoint
// buffered, the test's first read would hang and the gate would never open —
// which is exactly what the timeout below catches.
func TestEachStreamedLineReachesTheClientBeforeTheNextIsWritten(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)

	gated := make(chan struct{})  // closed when the fake stands blocked before chunk 1
	resume := make(chan struct{}) // the test opens it after it has read line 1
	ts.Upstream.StreamScript = &streamScript{
		Deltas: []string{"first half", ", seen second"},
		Gate: func(chunk int, ctx context.Context) {
			if chunk == 1 {
				close(gated)
				select {
				case <-resume:
				case <-ctx.Done():
				}
			}
		},
	}

	live := ts.live()
	resp, br, cancel := streamPost(t, ts, live, conv.ID, "stream me")
	defer cancel()
	defer resp.Body.Close()

	first := make(chan string, 1)
	go func() { first <- readLine(t, br) }()

	var line string
	select {
	case line = <-first:
	case <-time.After(5 * time.Second):
		t.Fatal("no delta line reached the client: the stream is not being flushed per line")
	}
	if want := wantLine(t, streamDelta{Delta: "first half"}); line != want {
		t.Fatalf("first line = %q, want %q", line, want)
	}

	// The client has line 1. Now prove the fake has written nothing past
	// delta 1 yet: it is standing in the gate, which it entered only after
	// writing chunk 0, and it cannot leave until resume.
	select {
	case <-gated:
	case <-time.After(5 * time.Second):
		t.Fatal("the fake never reached the gate — it wrote the whole body before the client saw line 1")
	}
	close(resume)

	// The rest arrives normally: second delta, then the terminal entry.
	if line := readLine(t, br); line != wantLine(t, streamDelta{Delta: ", seen second"}) {
		t.Errorf("second delta line = %q, want %q", line, wantLine(t, streamDelta{Delta: ", seen second"}))
	}
	var out messageReply
	if err := json.Unmarshal([]byte(readLine(t, br)), &out); err != nil || out.Entry == nil {
		t.Fatalf("terminal line is not an entry reply: %v", err)
	}
	if out.Entry.Content != "first half, seen second" {
		t.Errorf("entry = %q, want both halves", out.Entry.Content)
	}
}

// One streamed turn appends exactly the two entries a waited turn appends —
// the person's message and the model's answer — with nothing before, beside or
// after them. This is the assertion the commit points exist to make true.
func TestOneStreamedTurnAppendsThePersonAndTheAnswerAndNothingElse(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)
	ts.Upstream.StreamScript = &streamScript{Deltas: []string{"one", " ", "turn"}}

	rec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages",
		map[string]any{"content": "hello", "stream": true})
	if rec.Code != http.StatusOK {
		t.Fatalf("streamed post = %d %s, want 200", rec.Code, rec.Body)
	}

	entries := ts.entries(conv.ID)
	if len(entries) != 2 {
		t.Fatalf("the log holds %d entries, want exactly the message and the answer: %+v", len(entries), entries)
	}
	if entries[0].Role != store.RoleUser || entries[0].Content != "hello" || entries[0].Seq != 0 {
		t.Errorf("entry 0 = %s seq %d %q, want the person's message", entries[0].Role, entries[0].Seq, entries[0].Content)
	}
	if entries[1].Role != store.RoleAssistant || entries[1].Content != "one turn" || entries[1].Seq != 1 {
		t.Errorf("entry 1 = %s seq %d %q, want the streamed answer whole", entries[1].Role, entries[1].Seq, entries[1].Content)
	}
	if entries[1].Incomplete {
		t.Error("a finished stream stored its turn as incomplete")
	}
}

// A model that asks mid-stream: the deltas stop, and the body ends with exactly
// one offer line — the persisted choice entry, id, prompt and options — with
// no entry line beside it and nothing after it. The turn is finished, not
// suspended: the offer lands in the log and in meta.live_offer the same instant
// the line goes out.
func TestAStreamedAskUserEndsTheBodyWithOneOfferLine(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)
	ts.Upstream.StreamScript = &streamScript{
		Deltas:   []string{"Let me ask you. "},
		ToolName: "ask_user",
		ToolArgs: `{"prompt":"Which one should I delete?","options":[` +
			`{"name":"the draft","detail":"unfinished since March"},{"name":"the backup"}]}`,
	}

	rec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages",
		map[string]any{"content": "clean the folder", "stream": true})
	if rec.Code != http.StatusOK {
		t.Fatalf("streamed post = %d %s, want 200", rec.Code, rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); ct != contentTypeNDJSON {
		t.Errorf("Content-Type = %q, want %q", ct, contentTypeNDJSON)
	}

	lines, err := readNDJSON(rec.Body)
	if err != nil {
		t.Fatalf("the streamed body is not well-framed ndjson: %v", err)
	}
	if len(lines) != 2 {
		t.Fatalf("the body holds %d lines, want the one delta and the one offer: %s", len(lines), rec.Body)
	}

	var delta streamDelta
	if err := json.Unmarshal(lines[0], &delta); err != nil || delta.Delta != "Let me ask you. " {
		t.Errorf("line 0 = %s, want the delta the model said before it asked", lines[0])
	}
	if strings.Contains(string(lines[1]), `"entry"`) {
		t.Errorf("the offer line carries an entry key: %s", lines[1])
	}
	var out messageReply
	if err := json.Unmarshal(lines[1], &out); err != nil {
		t.Fatalf("terminal line %s is not a turn reply: %v", lines[1], err)
	}
	if out.Entry != nil {
		t.Fatalf("the terminal line carries an entry %+v beside the offer", out.Entry)
	}
	if out.Offer == nil {
		t.Fatalf("the terminal line carries no offer: %s", lines[1])
	}
	offer := *out.Offer
	if offer.Role != store.RoleChoice || offer.OfferID == "" || !offer.Reply {
		t.Errorf("offer = %s id %q reply %v, want a stored ask_user offer", offer.Role, offer.OfferID, offer.Reply)
	}
	if offer.Prompt != "Which one should I delete?" || len(offer.Options) != 2 {
		t.Errorf("offer = %q with %d options, want the model's question and buttons", offer.Prompt, len(offer.Options))
	}
	for i, o := range offer.Options {
		if o.ID == "" {
			t.Errorf("option %d has no id: an answer comes back carrying it", i)
		}
	}

	// Finished, not held: the log has the message and the offer, and the
	// conversation knows which offer it is waiting on.
	entries := ts.entries(conv.ID)
	if len(entries) != 2 || entries[1].Role != store.RoleChoice || entries[1].OfferID != offer.OfferID {
		t.Fatalf("the log holds %+v, want the message and this offer", entries)
	}
	if m := ts.meta(conv.ID); m.LiveOffer != offer.OfferID {
		t.Errorf("live_offer = %q, want the offer the stream ended with", m.LiveOffer)
	}
}

// The streamed question, answered: the offer a stream ended with is answered
// like any other, and the model's next call sees the completed ask_user
// round-trip — call_<offer_id>, the chosen option as its result. Nothing about
// the offer being streamed leaks into the cycle; the log is the log.
func TestAStreamedOfferIsAnsweredAndProjectedLikeAnyOther(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)
	ts.Upstream.StreamScript = &streamScript{
		ToolName: "ask_user",
		ToolArgs: `{"prompt":"Red or blue?","options":[{"name":"red"},{"name":"blue"}]}`,
	}

	rec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages",
		map[string]any{"content": "paint it", "stream": true})
	if rec.Code != http.StatusOK {
		t.Fatalf("streamed post = %d %s, want 200", rec.Code, rec.Body)
	}
	var out messageReply
	if err := json.Unmarshal(mustLastLine(t, rec), &out); err != nil || out.Offer == nil {
		t.Fatalf("the stream did not end in an offer: %s", rec.Body)
	}
	offer := *out.Offer

	if _, err := ts.Store.Append(conv.ID, store.Entry{
		Role:     store.RoleUser,
		Author:   store.AuthorApp,
		AnswerTo: offer.OfferID,
		OptionID: offer.Options[1].ID,
		Content:  "blue",
	}); err != nil {
		t.Fatalf("append the answer: %v", err)
	}

	// The next message is an ordinary one, and what the model now sees is the
	// round-trip: the question as a call, the answer as its result.
	ts.Upstream.Reply = nil
	next := ts.mustPostEntry(conv.ID, "make it so")
	if next.Content == "" {
		t.Fatal("the follow-up turn came back empty")
	}

	req := ts.Upstream.LastRequest(t)
	var sawAsk, sawResult bool
	for _, m := range req.Messages {
		for _, c := range m.ToolCalls {
			if c.Function.Name == "ask_user" && c.ID == "call_"+offer.OfferID {
				sawAsk = true
			}
		}
		if m.Role == "tool" && m.ToolCallID == "call_"+offer.OfferID && m.Content == "blue" {
			sawResult = true
		}
	}
	if !sawAsk || !sawResult {
		t.Errorf("the model was not shown the completed round-trip (ask_user %v, result %v): %+v",
			sawAsk, sawResult, req.Messages)
	}
}

// A live offer must not dangle into the next call: while it is unanswered, a
// plain message projects with no tool_calls and no tool result anywhere in it —
// the same rule TestProject follows, pinned here through the streamed offer,
// because a stream is how the offer got made and the offer's liveness is the
// same one meta says it is.
func TestAPlainMessageWithAStreamedOfferLiveProjectsNoDanglingCall(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)
	ts.Upstream.StreamScript = &streamScript{
		ToolName: "ask_user",
		ToolArgs: `{"prompt":"Red or blue?","options":[{"name":"red"},{"name":"blue"}]}`,
	}
	rec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages",
		map[string]any{"content": "paint it", "stream": true})
	if rec.Code != http.StatusOK {
		t.Fatalf("streamed post = %d %s, want 200", rec.Code, rec.Body)
	}

	ts.mustPostEntry(conv.ID, "actually just make it green")

	req := ts.Upstream.LastRequest(t)
	for _, m := range req.Messages {
		if len(m.ToolCalls) > 0 {
			t.Errorf("the projection carries a tool_calls message with the live offer unanswered: %+v", m)
		}
		if m.Role == "tool" {
			t.Errorf("the projection carries a tool result with the live offer unanswered: %+v", m)
		}
	}
	// What it does carry is the two messages under the standing time line,
	// nothing invented between them.
	want := []string{"system: Current UTC time: 2026-02-11T09:30Z",
		"user: paint it", "user: actually just make it green"}
	if got := req.Texts(); strings.Join(got, " | ") != strings.Join(want, " | ") {
		t.Errorf("transcript = %v, want %v", got, want)
	}
}

// A router that dies mid-stream: the body has already promised one JSON value
// per line, so the failure is one error line in that framing and the turn ends
// — and what did reach the person is stored as one incomplete assistant entry,
// beside the person's message and nothing else.
func TestAMidStreamUpstreamFailureEndsWithOneErrorLineAndStoresThePartial(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)
	ts.Upstream.StreamScript = &streamScript{
		Deltas:    []string{"Half a ", "thought, then silence"},
		FailAfter: 2,
	}

	rec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages",
		map[string]any{"content": "finish this", "stream": true})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 — the head went out with the first delta", rec.Code)
	}

	lines, err := readNDJSON(rec.Body)
	if err != nil {
		t.Fatalf("the body is not well-framed ndjson: %v", err)
	}
	if len(lines) != 3 {
		t.Fatalf("the body holds %d lines, want two deltas and one error: %s", len(lines), rec.Body)
	}
	// readNDJSON hands over the values without their newlines, so the framer's
	// own bytes enter the comparison trimmed the same way — still the framer's
	// bytes, which is the one-framing check.
	if want, got := trimmedWant(t, streamDelta{Delta: "Half a "}), string(lines[0]); got != want {
		t.Errorf("line 0 = %q, want %q", got, want)
	}
	if want, got := trimmedWant(t, streamDelta{Delta: "thought, then silence"}), string(lines[1]); got != want {
		t.Errorf("line 1 = %q, want %q", got, want)
	}
	var fail errorBody
	if err := json.Unmarshal(lines[2], &fail); err != nil || fail.Error == "" {
		t.Fatalf("terminal line %s is not an error line: %v", lines[2], err)
	}
	if !strings.Contains(fail.Error, "model call for conversation "+conv.ID) {
		t.Errorf("error %q does not name the conversation", fail.Error)
	}
	if !strings.Contains(fail.Detail, "[DONE]") {
		t.Errorf("detail %q does not say the stream ended unattested", fail.Detail)
	}

	entries := ts.entries(conv.ID)
	if len(entries) != 2 {
		t.Fatalf("the log holds %d entries, want the message and the partial: %+v", len(entries), entries)
	}
	if entries[0].Role != store.RoleUser {
		t.Errorf("entry 0 = %s, want the person's message", entries[0].Role)
	}
	partial := entries[1]
	if partial.Role != store.RoleAssistant || partial.Author != store.AuthorApp || !partial.Incomplete {
		t.Errorf("partial = %s by %s incomplete=%v, want an incomplete assistant turn",
			partial.Role, partial.Author, partial.Incomplete)
	}
	if partial.Content != "Half a thought, then silence" {
		t.Errorf("partial content = %q, want every delta that reached the body", partial.Content)
	}
	if w := ts.Warns.joined(); !strings.Contains(w, "conversation "+conv.ID) {
		t.Errorf("the failure never reached the log: %q", w)
	}
}

// The person hangs up mid-stream. The fake's gate proves the cancellation
// reached the upstream request, and what had streamed at the moment of hanging
// up is stored as one incomplete assistant entry — which the next model call
// then reads as ordinary assistant text, because that is what an unfinished
// reply is to the next turn: something the assistant said.
//
// This one has to run over a live connection: reading the first delta is the
// test's proof that the handler really had it when the caller left, and a
// ResponseRecorder cannot see a connection break.
func TestAClientDisconnectMidStreamStoresThePartialIncomplete(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)

	reachedGate := make(chan struct{})
	sawCancellation := make(chan struct{})
	const streamed = "I had just started to say "
	ts.Upstream.StreamScript = &streamScript{
		Deltas: []string{streamed, "and then they left"},
		Gate: func(chunk int, ctx context.Context) {
			if chunk != 1 {
				return
			}
			close(reachedGate)
			<-ctx.Done()
			close(sawCancellation)
		},
	}

	live := ts.live()
	resp, br, cancel := streamPost(t, ts, live, conv.ID, "tell me")

	line := readLine(t, br)
	if want := wantLine(t, streamDelta{Delta: streamed}); line != want {
		t.Fatalf("first line = %q, want %q", line, want)
	}
	select {
	case <-reachedGate:
	case <-time.After(5 * time.Second):
		t.Fatal("the fake never reached the gate before the second delta")
	}

	cancel() // the person closes the tab
	defer resp.Body.Close()

	select {
	case <-sawCancellation:
	case <-time.After(5 * time.Second):
		t.Fatal("hanging up did not cancel the upstream request")
	}

	// The handler stores the partial on its way out; give it a moment's slack
	// on the poll rather than a sleep's bet.
	var entries []store.Entry
	deadline := time.Now().Add(5 * time.Second)
	for {
		entries = ts.entries(conv.ID)
		if len(entries) >= 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(entries) != 2 {
		t.Fatalf("the log holds %d entries, want the message and the partial: %+v", len(entries), entries)
	}
	if entries[0].Role != store.RoleUser || entries[0].Content != "tell me" {
		t.Errorf("entry 0 = %s %q, want the person's message", entries[0].Role, entries[0].Content)
	}
	partial := entries[1]
	if partial.Role != store.RoleAssistant || !partial.Incomplete {
		t.Errorf("partial = %s incomplete=%v, want an incomplete assistant entry", partial.Role, partial.Incomplete)
	}
	if partial.Content != streamed {
		t.Errorf("partial content = %q, want exactly what streamed %q", partial.Content, streamed)
	}

	// And the next call reads it as assistant text: the half sentence stands
	// in the transcript as itself, no wrapper, no invention.
	ts.Upstream.Reply = nil
	ts.mustPostEntry(conv.ID, "go on")
	req := ts.Upstream.LastRequest(t)
	if got := req.Texts(); !strings.Contains(strings.Join(got, "\n"), "assistant: "+streamed) {
		t.Errorf("the next projection does not read the partial as assistant text: %v", got)
	}
}

// A router that refuses before the first delta has written nothing that
// commits the stream: no head, no ndjson, no appends — the same JSON 502 the
// waited turn gets, byte for byte, so a client that retried retries against
// the conversation it posted to, not a half-recorded one.
func TestAStreamedCallRefusedBeforeItsFirstDeltaAnswersTheWaitedRefusal(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)
	ts.Upstream.Reply = func(fakeUpstreamRequest) (int, string) {
		return http.StatusInternalServerError, `{"error":{"message":"the router is on fire"}}`
	}

	rec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages",
		map[string]any{"content": "hello", "stream": true})
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q, want application/json: nothing streamed, so nothing framer-owned went out", ct)
	}
	body := upstreamErrorOf(t, rec)
	if !strings.Contains(body.Error, "the router could not answer") {
		t.Errorf("error = %q, want the waited turn's wording", body.Error)
	}
	if !strings.Contains(body.Detail, "on fire") {
		t.Errorf("detail = %q, want the router's sentence", body.Detail)
	}
	if entries := ts.entries(conv.ID); len(entries) != 0 {
		t.Errorf("a refused streamed turn left %+v in the log", entries)
	}
}

// stream: false and no stream key at all are the old endpoint: 201, one JSON
// document, the same reply body as before this ticket — and the request the
// upstream sees still says stream false (that half is TestTheCallIsNonStreaming's;
// this one pins the answer, which is what the front end reads).
func TestStreamFalseAndNoStreamKeyStillAnswerOneWaitedTurn(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)

	rec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages",
		map[string]any{"content": "plain", "stream": false})
	if rec.Code != http.StatusCreated {
		t.Fatalf("stream:false post = %d %s, want 201", rec.Code, rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	if strings.Contains(rec.Header().Get("Content-Type"), "ndjson") {
		t.Errorf("a stream:false answer arrived as ndjson: %q", rec.Header().Get("Content-Type"))
	}
	var out messageReply
	mustDecode(t, rec, &out)
	if out.Entry == nil || out.Entry.Content != "the model said hello" {
		t.Fatalf("waited reply = %+v, want the ordinary entry answer", out)
	}

	// Absent key, same answer.
	rec = ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages",
		map[string]string{"content": "also plain"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("keyless post = %d %s, want 201", rec.Code, rec.Body)
	}
	out = messageReply{}
	mustDecode(t, rec, &out)
	if out.Entry == nil {
		t.Fatalf("keyless post answered %+v, want an entry", out)
	}

	// And a key that is not one of the two the endpoint speaks is still
	// refused, not silently unstreamed into a wait.
	rec = ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages",
		map[string]any{"content": "typo", "Streams": true})
	assertError(t, rec, http.StatusBadRequest, "Streams")
}

// lateCancelContext is a request context that reports cancellation on demand
// while Done() stays shut. It is the caller who hangs up in the window between
// the model call returning and streamTurn looking at the context again: the
// race in which the turn is over, said everything, and must still be stored
// whole. Nothing in net/http consults Err() on a live exchange, so the flip
// cannot disturb the upstream stream the handler is waiting on — only the
// switch after the call sees the hang-up, exactly as the race leaves it.
type lateCancelContext struct {
	context.Context
	cancelled atomic.Bool
}

func (c *lateCancelContext) Err() error {
	if c.cancelled.Load() {
		return context.Canceled
	}
	return c.Context.Err()
}

// hangUpAsItCompletes posts a streamed message with a lateCancelContext whose
// cancellation the fake flips at its gate immediately before writing the
// [DONE] line — after every content chunk, so the model call still completes
// cleanly, and before streamTurn's next look at the request context, so the
// disconnect check always sees the caller gone. The window is injected, not
// raced: the test fails deterministically if a completed turn takes the
// disconnect branch.
func hangUpAsItCompletes(t *testing.T, ts *testServer, id, content string) *httptest.ResponseRecorder {
	t.Helper()

	sc := ts.Upstream.StreamScript
	if sc == nil {
		t.Fatalf("the test hung up on a stream with no script")
	}
	// The gate chunk immediately before [DONE]: the deltas, the tool call if
	// the script says one, then the finish chunk and the usage chunk.
	doneGate := len(sc.Deltas)
	if sc.ToolName != "" {
		doneGate++
	}
	doneGate += 2

	ctx := &lateCancelContext{Context: context.Background()}
	sc.Gate = func(chunk int, upstream context.Context) {
		if chunk == doneGate {
			ctx.cancelled.Store(true)
		}
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/conversations/"+id+"/messages",
		strings.NewReader(`{"content":`+jsonString(content)+`,"stream":true}`))
	req.Header.Set("X-Requested-With", "fetch") // this hand-built request is the page
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()
	ts.handler.ServeHTTP(rec, req)
	return rec
}

// A caller who closes the tab in the moment the reply finishes has watched a
// whole turn: the model call returned without an error, and the only new fact
// is that the request context now says cancelled. The turn is appended whole
// and answered with its terminal line — not stored as an incomplete partial,
// and for an ask_user whose call landed last, not silently losing the offer.
func TestACancelAsTheStreamCompletesStillAppendsTheWholeTurn(t *testing.T) {
	t.Run("an answered turn is stored finished, not partial", func(t *testing.T) {
		ts := newTestServer(t)
		conv := open(t, ts)
		ts.Upstream.StreamScript = &streamScript{Deltas: []string{"a whole ", "reply"}}

		rec := hangUpAsItCompletes(t, ts, conv.ID, "say it")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body)
		}
		lines, err := readNDJSON(rec.Body)
		if err != nil || len(lines) != 3 {
			t.Fatalf("the body holds %d lines (%v), want two deltas and the entry line: %s", len(lines), err, rec.Body)
		}
		var out messageReply
		if err := json.Unmarshal(lines[2], &out); err != nil || out.Entry == nil {
			t.Fatalf("the terminal line is not an entry reply: %v — %s", err, lines[2])
		}
		if out.Entry.Content != "a whole reply" || out.Entry.Incomplete {
			t.Errorf("entry = %q incomplete=%v, want the whole turn stored as finished",
				out.Entry.Content, out.Entry.Incomplete)
		}

		entries := ts.entries(conv.ID)
		if len(entries) != 2 {
			t.Fatalf("the log holds %d entries, want the message and the whole answer: %+v", len(entries), entries)
		}
		if entries[1].Role != store.RoleAssistant || entries[1].Content != "a whole reply" || entries[1].Incomplete {
			t.Errorf("entry 1 = %s %q incomplete=%v, want the finished assistant turn",
				entries[1].Role, entries[1].Content, entries[1].Incomplete)
		}
		// The completed call is noted like any other turn's: the meta records
		// what it measured, which the disconnect branch skipped.
		if m := ts.meta(conv.ID); m.LastPromptTokens != testPromptTokens {
			t.Errorf("meta last_prompt_tokens = %d, want %d — the completed call was never noted",
				m.LastPromptTokens, testPromptTokens)
		}
		if w := ts.Warns.joined(); strings.Contains(w, "hung up") {
			t.Errorf("a completed turn was logged as a hang-up: %q", w)
		}
	})

	t.Run("an ask_user that lands last keeps its offer", func(t *testing.T) {
		ts := newTestServer(t)
		conv := open(t, ts)
		ts.Upstream.StreamScript = &streamScript{
			ToolName: "ask_user",
			ToolArgs: `{"prompt":"Red or blue?","options":[{"name":"red"},{"name":"blue"}]}`,
		}

		rec := hangUpAsItCompletes(t, ts, conv.ID, "paint it")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body)
		}
		lines, err := readNDJSON(rec.Body)
		if err != nil || len(lines) != 1 {
			t.Fatalf("the body holds %d lines (%v), want the one offer line: %s", len(lines), err, rec.Body)
		}
		var out messageReply
		if err := json.Unmarshal(lines[0], &out); err != nil || out.Offer == nil || out.Entry != nil {
			t.Fatalf("the terminal line is not one bare offer: %v — %s", err, lines[0])
		}

		entries := ts.entries(conv.ID)
		if len(entries) != 2 || entries[1].Role != store.RoleChoice || entries[1].OfferID != out.Offer.OfferID {
			t.Fatalf("the log holds %+v, want the message and the offer the completed call made", entries)
		}
		if m := ts.meta(conv.ID); m.LiveOffer != out.Offer.OfferID {
			t.Errorf("live_offer = %q, want the offer the completed call made", m.LiveOffer)
		}
	})
}

// The header's promise that an empty partial is never written belongs to
// storePartial, the one place a half-turn takes shape: the commit point is the
// first delta, so empty text means the head went out and that first write
// failed before a word was said. What the next projection must not get is an
// empty entry claiming the assistant spoke.
func TestAnEmptyPartialIsNeverStored(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)

	ts.Server.storePartial(conv.ID, "")
	if entries := ts.entries(conv.ID); len(entries) != 0 {
		t.Fatalf("an empty partial wrote %d entries, want none: %+v", len(entries), entries)
	}

	ts.Server.storePartial(conv.ID, "the start of a sentence")
	entries := ts.entries(conv.ID)
	if len(entries) != 1 {
		t.Fatalf("the log holds %d entries, want the one partial: %+v", len(entries), entries)
	}
	if e := entries[0]; e.Role != store.RoleAssistant || e.Author != store.AuthorApp ||
		!e.Incomplete || e.Content != "the start of a sentence" {
		t.Errorf("partial = %s by %s incomplete=%v %q, want the incomplete assistant half-turn",
			e.Role, e.Author, e.Incomplete, e.Content)
	}
}

// trimmedWant is wantLine without the newline: the same framer bytes as they
// look after readNDJSON has taken the line apart.
func trimmedWant(t *testing.T, v any) string {
	return strings.TrimSuffix(wantLine(t, v), "\n")
}

// mustLastLine is the terminal line of a recorded streamed body, with the
// framing read the same way every other recorded streamed body is read here.
func mustLastLine(t *testing.T, rec *httptest.ResponseRecorder) json.RawMessage {
	t.Helper()
	lines, err := readNDJSON(rec.Body)
	if err != nil {
		t.Fatalf("recorded streamed body is not well-framed ndjson: %v", err)
	}
	if len(lines) == 0 {
		t.Fatalf("recorded streamed body holds no lines: %s", rec.Body)
	}
	return lines[len(lines)-1]
}
