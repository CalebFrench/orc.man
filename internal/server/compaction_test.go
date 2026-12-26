package server

// The triggers, from the outside: a turn that left the conversation past four fifths of
// its window, and a call the model refused for want of context. Both end with the
// conversation carried on to a new one, and both are tested through the endpoint rather
// than against the Compactor — internal/compact's own tests cover what a cut-over writes,
// and what these two cover is where in a turn it happens, what the caller is told, and what
// happens when it cannot.
//
// The working window is pinned with model.max_context_tokens rather than left to the
// router's n_ctx so the threshold is a number the test states: 800 of 1000.

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"orc.man/internal/compact"
	"orc.man/internal/fakeupstream"
	"orc.man/internal/model"
	"orc.man/internal/store"
	"orc.man/internal/transcript"
)

// handoffText is the summary the fake writes when a compaction is asked for: in the shape
// the instruction asks for, short enough not to be over the cap, and distinctive enough that
// a test can tell it from any assistant reply.
const handoffText = `doing: wire the trigger into the turn handler.
done: the two strategies and the cut-over.
in the middle of: the server-side trigger.
open questions: none.`

// windowed is a server whose working window is 1000 tokens, so the threshold is 800 and the
// numbers in these tests are ones the test itself wrote.
func windowed(t *testing.T) *testServer {
	t.Helper()
	ts := newServed(t, func(c *model.Config) { c.MaxContextTokens = 1000 })
	ts.withCompaction(compact.MethodTool)
	return ts
}

// A turn whose call reported more than four fifths of the working window ends by carrying
// the conversation on, and says where it went. The trigger runs after the reply is stored,
// never instead of it: the answer to the message posted is the answer either way, and a
// compaction is something that happens to a conversation that has already been answered.
func TestATurnPastTheThresholdCompactsAndSaysWhereItWent(t *testing.T) {
	ts := windowed(t)
	ts.answerTurnAndHandoff("noted.", 900, handoffText, 3400, 172)

	conv := open(t, ts)
	rec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages",
		map[string]string{"content": "and one more turn"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST = %d %s, want 201", rec.Code, rec.Body)
	}
	var out messageReply
	mustDecode(t, rec, &out)

	if out.Conversation != conv.ID {
		t.Errorf("conversation = %q, want the one posted to %q: the turn was answered there", out.Conversation, conv.ID)
	}
	if out.CompactedInto == "" || out.CompactedInto == conv.ID {
		t.Fatalf("compacted_into = %q, want a new conversation", out.CompactedInto)
	}
	// The count the turn reported is the one the response gives back, not the handoff's:
	// this response is about the turn that just happened.
	if out.LastPromptTokens != 900 {
		t.Errorf("last_prompt_tokens = %d, want the turn's 900", out.LastPromptTokens)
	}

	next := ts.meta(out.CompactedInto)
	if next.Continues != conv.ID {
		t.Errorf("the new conversation's continues = %q, want %q", next.Continues, conv.ID)
	}
	if next.Compaction == nil {
		t.Fatal("the new conversation carries no compaction record")
	}
	// The number carried over is the turn's own measurement, which is what "this handoff
	// replaced a 900-token prompt" means and is the figure the log line quotes.
	if next.Compaction.FromPromptTokens != 900 {
		t.Errorf("from_prompt_tokens = %d, want the turn's 900", next.Compaction.FromPromptTokens)
	}
	if next.Compaction.Method != compact.MethodTool {
		t.Errorf("the turn was compacted by %q, want %q", next.Compaction.Method, compact.MethodTool)
	}

	// The turn that triggered it is in the old conversation, with its reply, and the new
	// one holds the handoff alone: compaction cut nothing out of the log that was answered
	// in and added nothing to it.
	before := ts.entries(conv.ID)
	if len(before) != 2 {
		t.Fatalf("the old conversation holds %d entries, want the turn and its reply: %+v", len(before), before)
	}
	if before[1].Content != "noted." {
		t.Errorf("the reply in the old conversation is %q", before[1].Content)
	}
	if got := ts.entries(out.CompactedInto); len(got) != 1 || got[0].Content != handoffText {
		t.Errorf("the new conversation holds %+v, want the handoff alone", got)
	}
	if got := ts.meta(conv.ID).ContinuedBy; got != out.CompactedInto {
		t.Errorf("the old conversation's continued_by = %q, want %q", got, out.CompactedInto)
	}

	// Two calls: the turn, then the handoff. The second one is the compaction request, and
	// it is the only request in this test that offered the compact function.
	if n := ts.Upstream.Completions(); n != 2 {
		t.Fatalf("%d completion calls, want the turn and the handoff", n)
	}
	reqs := ts.Upstream.Requests()
	if names := reqs[0].ToolNames(); !slices.Contains(names, transcript.AskUser) {
		t.Errorf("the turn offered %v, want the ordinary offer of ask_user", names)
	}
	if names := reqs[1].ToolNames(); len(names) != 1 || names[0] != compact.ToolName {
		t.Errorf("the handoff call offered %v, want only %q", names, compact.ToolName)
	}

	if line := ts.Warns.joined(); !strings.Contains(line, "compacted into "+out.CompactedInto) {
		t.Errorf("the log does not say where the conversation went: %q", line)
	}
	// The line quotes both numbers that describe the cut-over: what the handoff call's prompt
	// measured — the whole conversation, which is the size that was replaced — and what the
	// handoff itself cost. The turn's own figure is on the response and on the old
	// conversation's meta; this line is about the swap.
	if line := ts.Warns.joined(); !strings.Contains(line, "3400") || !strings.Contains(line, "172") {
		t.Errorf("the log line does not carry the numbers it should quote: %q", line)
	}
}

// Under the threshold nothing happens: one call, no new conversation, and no
// compacted_into key in the body at all. The key is omitted rather than sent empty, because
// a source that branches on it should not have to know the difference between "not
// compacted" and "compacted into nothing".
func TestATurnInsideTheWindowCompactsNothing(t *testing.T) {
	ts := windowed(t)
	ts.answerTurnAndHandoff("noted.", 900, handoffText, 3400, 172)

	conv := open(t, ts)

	// Exactly at the threshold is not past it, and one under that is not either.
	for _, tokens := range []int{800, 799} {
		ts.Upstream.Reset()
		ts.answerTurnAndHandoff("noted.", tokens, handoffText, 3400, 172)

		rec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages",
			map[string]string{"content": "a turn"})
		if rec.Code != http.StatusCreated {
			t.Fatalf("POST = %d %s, want 201", rec.Code, rec.Body)
		}
		if keys := keysOf(t, rec); slices.Contains(keys, "compacted_into") {
			t.Errorf("%d tokens is inside the window and the body still carries the key: %s", tokens, rec.Body)
		}
		if n := ts.Upstream.Completions(); n != 1 {
			t.Errorf("%d tokens: %d completion calls, want the one turn: a conversation is not compacted for being near the line",
				tokens, n)
		}
	}

	if got := ts.meta(conv.ID).ContinuedBy; got != "" {
		t.Errorf("the conversation reports a child %q it never got", got)
	}
	if m := ts.meta(conv.ID); m.Compaction != nil {
		t.Errorf("a conversation that was not compacted carries a compaction record: %+v", m.Compaction)
	}
}

// Without compaction wired, an over-window turn behaves exactly as it did before this
// ticket: the turn happens, one line says the number has passed the working window, and
// there is no second model call. A deployment that has not asked for compaction still gets
// told when a conversation is about to overflow.
func TestAServerWithoutCompactionOnlyWarns(t *testing.T) {
	ts := newServed(t, func(c *model.Config) { c.MaxContextTokens = 1000 })
	if ts.Server.Compact != nil {
		t.Fatal("a plain test server has compaction wired")
	}
	ts.Upstream.Reply = func(fakeUpstreamRequest) (int, string) {
		return http.StatusOK, fakeupstream.AssistantBody(testModel, "noted.", "stop", 4000, 7)
	}

	conv := open(t, ts)
	rec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages",
		map[string]string{"content": "a turn"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST = %d %s, want 201", rec.Code, rec.Body)
	}
	if keys := keysOf(t, rec); slices.Contains(keys, "compacted_into") {
		t.Errorf("a server with no compactor reported compacting into something: %s", rec.Body)
	}
	if n := ts.Upstream.Completions(); n != 1 {
		t.Errorf("%d completion calls, want one: without compaction wired there is no second call to make", n)
	}
	if got := ts.meta(conv.ID).ContinuedBy; got != "" {
		t.Errorf("the conversation reports a child %q", got)
	}

	line := ts.Warns.joined()
	for _, want := range []string{conv.ID, "4000", "1000", testModel} {
		if !strings.Contains(line, want) {
			t.Errorf("the warning %q does not name %s", line, want)
		}
	}
}

// The overflow path: the model refused, so the conversation is compacted once and the same
// message asked of the new conversation once. The turn is answered out of the handoff, lands
// in the new conversation, and the old one never received it — which is the whole point of
// doing this before anything was appended rather than after.
func TestAnOverflowIsCompactedOnceAndTheMessageAskedAgainOnce(t *testing.T) {
	ts := windowed(t)

	conv := open(t, ts)
	ts.mustPost(conv.ID, "an earlier turn")
	ts.Upstream.Reset()
	ts.Warns.reset()

	var ordinary int
	ts.Upstream.Reply = func(req fakeUpstreamRequest) (int, string) {
		if slices.Contains(req.ToolNames(), compact.ToolName) {
			return http.StatusOK, fakeupstream.ToolCallBody(testModel, "call-handoff-1", compact.ToolName,
				`{"summary":`+fakeupstream.JSONString(handoffText)+`}`, 5200, 172)
		}
		ordinary++
		if ordinary == 1 {
			return http.StatusBadRequest, overflowBody
		}
		return http.StatusOK, fakeupstream.AssistantBody(testModel, "answered out of the handoff", "stop", 210, 9)
	}

	rec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages",
		map[string]string{"content": "the message that did not fit"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST = %d %s, want 201: an overflow with a handoff available is answered", rec.Code, rec.Body)
	}
	var out messageReply
	mustDecode(t, rec, &out)

	if out.Conversation == conv.ID || out.Conversation == "" {
		t.Fatalf("conversation = %q, want the new one: the entry the caller is holding is not in the conversation it posted to",
			out.Conversation)
	}
	if out.CompactedInto != out.Conversation {
		t.Errorf("compacted_into = %q, want the conversation the turn landed in %q", out.CompactedInto, out.Conversation)
	}
	if out.Entry == nil || out.Entry.Content != "answered out of the handoff" {
		t.Fatalf("the reply is %+v, want the retry's answer", out.Entry)
	}
	// The count the response carries is the retry's, because the refused call reported
	// nothing: this is the call that answered.
	if out.LastPromptTokens != 210 {
		t.Errorf("last_prompt_tokens = %d, want the retry's 210", out.LastPromptTokens)
	}

	// Three calls and not four: the refused one, the handoff, the retry. A retry that
	// retried would turn one refused request into a loop against the router.
	if n := ts.Upstream.Completions(); n != 3 {
		t.Fatalf("%d completion calls, want three: refused, handoff, retry", n)
	}

	// The retry was asked of the handoff and the message, and of nothing else but the
	// standing time line. This is what the cut-over is for: not a trimmed copy of the old
	// transcript chosen by a guess about which turns mattered, but the summary the
	// compacting model wrote.
	retry := ts.Upstream.Requests()[2]
	want := []string{"system: Current UTC time: 2026-02-11T09:30Z",
		"assistant: " + handoffText, "user: the message that did not fit"}
	if !slices.Equal(retry.Texts(), want) {
		t.Errorf("the retry was asked out of:\n%v\nwant:\n%v", retry.Texts(), want)
	}

	// The old conversation is exactly what it was before the post: one turn and its reply,
	// still pointing at its child, with the token count of the call that succeeded. Nothing
	// was appended to it and nothing was rewritten, so reading it gives the history that
	// happened rather than the history that was too long.
	before := ts.entries(conv.ID)
	if len(before) != 2 {
		t.Fatalf("the old conversation holds %d entries, want the two it had: %+v", len(before), before)
	}
	if m := ts.meta(conv.ID); m.ContinuedBy != out.Conversation {
		t.Errorf("the old conversation's continued_by = %q, want %q", m.ContinuedBy, out.Conversation)
	}
	if m := ts.meta(conv.ID); m.LastPromptTokens != testPromptTokens {
		t.Errorf("the old conversation's last_prompt_tokens = %d, want the earlier turn's %d left alone: the refused call reported no count",
			m.LastPromptTokens, testPromptTokens)
	}

	next := ts.entries(out.Conversation)
	if len(next) != 3 {
		t.Fatalf("the new conversation holds %d entries, want handoff, message and answer: %+v", len(next), next)
	}
	if next[0].Content != handoffText || next[1].Content != "the message that did not fit" {
		t.Errorf("the new conversation opens %+v, want the handoff and then the message that did not fit", next[:2])
	}
	if next[1].Role != store.RoleUser {
		t.Errorf("the message is stored as %s, want user", next[1].Role)
	}
	// What the record carries as the number replaced is the old conversation's own
	// measurement — last_prompt_tokens, the count of the last call that reported one. The
	// refused call reported nothing, and a figure invented from the retry or from the
	// handoff's prompt would be a number the old conversation never said about itself.
	if m := ts.meta(out.Conversation); m.Compaction == nil || m.Compaction.FromPromptTokens != testPromptTokens {
		t.Errorf("from_prompt_tokens = %v, want the old conversation's %d: %+v",
			m.Compaction, testPromptTokens, m.Compaction)
	}
	// The retry was made against the new conversation, so its prompt cache key is the new
	// one: the old conversation's router session is not carried into a conversation that has
	// nothing in common with it but a summary.
	if retry.PromptCacheKey != out.Conversation {
		t.Errorf("the retry pinned session %q, want the new conversation %q", retry.PromptCacheKey, out.Conversation)
	}

	if line := ts.Warns.joined(); !strings.Contains(line, "compacted into "+out.Conversation) {
		t.Errorf("the log does not say the overflow was compacted: %q", line)
	}
}

// A conversation that overflows on its own handoff has a window smaller than the shortest
// summary of itself, which is a fact about the window and not something a second round of
// the same call resolves. So the retry is one call, and when it is refused the caller gets
// the refusal the router actually gave, with its mark and its words.
func TestARefusedRetryKeepsTheOriginalOverflow(t *testing.T) {
	ts := windowed(t)

	conv := open(t, ts)
	ts.mustPost(conv.ID, "an earlier turn")
	ts.Upstream.Reset()
	ts.Warns.reset()

	var ordinary int
	ts.Upstream.Reply = func(req fakeUpstreamRequest) (int, string) {
		if slices.Contains(req.ToolNames(), compact.ToolName) {
			return http.StatusOK, fakeupstream.ToolCallBody(testModel, "call-handoff-1", compact.ToolName,
				`{"summary":`+fakeupstream.JSONString(handoffText)+`}`, 5200, 172)
		}
		ordinary++
		return http.StatusBadRequest, overflowBody
	}

	rec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages",
		map[string]string{"content": "the message that did not fit"})
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("POST = %d %s, want 502", rec.Code, rec.Body)
	}
	got := upstreamErrorOf(t, rec)
	if !got.Overflow {
		t.Errorf("body %s lost the context_overflow mark", rec.Body)
	}
	if !strings.Contains(got.Detail, "available context size") {
		t.Errorf("the router's own words did not reach the detail: %q", got.Detail)
	}
	if !strings.Contains(got.Error, conv.ID) {
		t.Errorf("the error %q does not name the conversation the caller posted to", got.Error)
	}

	if n := ts.Upstream.Completions(); n != 3 {
		t.Errorf("%d completion calls, want three and no more: refused, handoff, retry", n)
	}
	// The handoff happened, because it is the thing that was asked for and it succeeded: what
	// failed was the second half. So the new conversation exists with its handoff, and holds
	// nothing else — the turn did not happen, and a message somebody was only told about in an
	// error is not a message that was stored. Its id is on the store rather than in the
	// response, which is the refusal the caller asked about.
	next := onlyChildOf(t, ts, conv.ID)
	if next.Continues != conv.ID {
		t.Errorf("the child's continues = %q", next.Continues)
	}
	if entries := ts.entries(next.ID); len(entries) != 1 {
		t.Errorf("the new conversation holds %+v, want the handoff alone: the retry never answered", entries)
	}
	if len(ts.entries(conv.ID)) != 2 {
		t.Errorf("the old conversation grew: %+v", ts.entries(conv.ID))
	}
	if line := ts.Warns.joined(); !strings.Contains(line, "retry after compaction") {
		t.Errorf("the failed retry is not on the log: %q", line)
	}
}

// onlyChildOf is the conversation the store says continues id, failing unless there is
// exactly one. When a retry failed the new conversation is named nowhere a caller can read,
// so the lineage on the metas is what a test has to find it by — which is also how anything
// else walks it.
func onlyChildOf(t *testing.T, ts *testServer, id string) store.Meta {
	t.Helper()

	res, err := ts.Store.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	var found []store.Meta
	for _, m := range res.Metas {
		if m.Continues == id {
			found = append(found, m)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d conversations continue %s, want exactly one: %+v", len(found), id, res.Metas)
	}
	return found[0]
}

// A cut-over that is not available leaves the refusal the router gave, and nothing
// half-built: no handoff call, no second conversation, and the old one exactly as long as it
// was. The state is one a source reaches by doing nothing unusual — the source keeps posting
// to the conversation it has, and this one has already been carried on — and the person
// posting gets the truth about their message rather than a worse and less true "compaction
// did not work".
func TestAConversationThatAlreadyHasAChildKeepsTheOverflow(t *testing.T) {
	ts := windowed(t)
	ts.answerTurnAndHandoff("noted.", 11, handoffText, 3400, 172)

	conv := open(t, ts)
	ts.mustPost(conv.ID, "an earlier turn")
	child := ts.Server.compactConversation(t.Context(), conv.ID, compact.ReasonWindow)
	if child == "" {
		t.Fatal("the arranged compaction did not happen")
	}

	// From here the model refuses everything, so the only way a handoff could be on its way
	// is the one this test is about: a turn that overflowed and reached for a compaction.
	ts.Upstream.Reply = func(fakeUpstreamRequest) (int, string) {
		return http.StatusBadRequest, overflowBody
	}
	ts.Upstream.Reset()
	ts.Warns.reset()

	rec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages",
		map[string]string{"content": "a message that does not fit"})
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("POST = %d %s, want 502: nothing was left to compact, so the refusal stands", rec.Code, rec.Body)
	}
	got := upstreamErrorOf(t, rec)
	if !got.Overflow {
		t.Errorf("body %s lost the context_overflow mark", rec.Body)
	}
	if !strings.Contains(got.Detail, "available context size") {
		t.Errorf("the router's words did not reach the detail: %q", got.Detail)
	}

	// One call: the refused turn. A conversation with a child is not compacted a second time,
	// so no handoff was asked for and no retry was made against anyone.
	if n := ts.Upstream.Completions(); n != 1 {
		t.Fatalf("%d completion calls, want the one refused turn", n)
	}
	if names := ts.Upstream.Requests()[0].ToolNames(); slices.Contains(names, compact.ToolName) {
		t.Errorf("the turn offered %q, which is only ever offered to write a handoff", compact.ToolName)
	}
	if got := ts.meta(conv.ID).ContinuedBy; got != child {
		t.Errorf("the old conversation's continued_by = %q, want the child %q it already had", got, child)
	}
	if len(ts.entries(conv.ID)) != 2 {
		t.Errorf("the old conversation holds %+v, want the two entries it had", ts.entries(conv.ID))
	}
	if entries := ts.entries(child); len(entries) != 1 {
		t.Errorf("the child holds %+v, want its handoff alone", entries)
	}
	line := ts.Warns.joined()
	if !strings.Contains(line, "not compacted") {
		t.Errorf("the refusal to compact twice is not on the log: %q", line)
	}
	// The log says which conversation refused and why, and names the child it already has:
	// "this one was carried on to X" is the answer to the question the overflow actually
	// raises.
	for _, want := range []string{conv.ID, child} {
		if !strings.Contains(line, want) {
			t.Errorf("the log line %q does not name %s", line, want)
		}
	}
}

// The new conversation reports where it came from, which is how a caller that was handed a
// compacted_into id finds the conversation it continues: the id is in the meta the GET
// returns, and it is the stored text rather than something worked out from a directory.
func TestGETReportsTheConversationAChildContinues(t *testing.T) {
	ts := windowed(t)
	ts.answerTurnAndHandoff("noted.", 900, handoffText, 3400, 172)

	conv := open(t, ts)
	out := ts.mustPost(conv.ID, "the turn that filled it")
	if out.CompactedInto == "" {
		t.Fatal("no compaction happened")
	}

	rec := ts.request(http.MethodGet, "/v1/conversations/"+out.CompactedInto, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d %s", rec.Code, rec.Body)
	}
	var body struct {
		Meta    store.Meta    `json:"meta"`
		Entries []store.Entry `json:"entries"`
	}
	mustDecode(t, rec, &body)

	if body.Meta.Continues != conv.ID {
		t.Errorf("the GET body's meta.continues = %q, want %q", body.Meta.Continues, conv.ID)
	}
	if body.Meta.Compaction == nil || body.Meta.Compaction.Method != compact.MethodTool {
		t.Errorf("the GET body carries no compaction method: %+v", body.Meta.Compaction)
	}
	if len(body.Entries) != 1 || body.Entries[0].Content != handoffText {
		t.Errorf("the GET body's entries are %+v, want the handoff alone", body.Entries)
	}

	// The old conversation reports the child in the same shape, so the lineage is walkable
	// from either end without a list scan.
	rec = ts.request(http.MethodGet, "/v1/conversations/"+conv.ID, nil)
	var old struct {
		Meta store.Meta `json:"meta"`
	}
	mustDecode(t, rec, &old)
	if old.Meta.ContinuedBy != out.CompactedInto {
		t.Errorf("the old conversation's continued_by = %q, want %q", old.Meta.ContinuedBy, out.CompactedInto)
	}
	if old.Meta.Continues != "" {
		t.Errorf("the old conversation claims to continue %q, which it does not", old.Meta.Continues)
	}

	// And what the API would hand a model from that conversation is the handoff, twice over:
	// the same bytes, because it is stored text and not a recomputation.
	first := projectJSON(t, ts, out.CompactedInto)
	if second := projectJSON(t, ts, out.CompactedInto); string(first) != string(second) {
		t.Errorf("the child projected differently:\n%s\n%s", first, second)
	}
	if want := `[{"role":"assistant","content":` + fakeupstream.JSONString(handoffText) + `}]`; string(first) != want {
		t.Errorf("the child projects %s, want the handoff and nothing else", first)
	}
}

// projectJSON is the transcript the next model call in this conversation would be sent, as
// the bytes it marshals to: the comparison a determinism assertion has to make.
func projectJSON(t *testing.T, ts *testServer, id string) []byte {
	t.Helper()
	msgs, err := ts.Server.project(id)
	if err != nil {
		t.Fatalf("project %s: %v", id, err)
	}
	raw, err := json.Marshal(msgs)
	if err != nil {
		t.Fatalf("marshal the projection of %s: %v", id, err)
	}
	return raw
}
