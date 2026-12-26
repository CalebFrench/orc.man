package server

// Tests for POST /v1/sources/events: who may post, what one offer and one outcome
// look like from the outside, what a refusal names, and the two promises a source
// depends on — that the same event_id arrives once, and that asking for a model turn
// does not hold the request open.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"orc.man/internal/store"
	"orc.man/internal/transcript"
)

// choiceBody is the ticket's offer: a run's question, two buttons with the source's
// own ids, and the session key the source will use for the rest of that run.
func choiceBody(eventID string) map[string]any {
	return map[string]any{
		"session":  "orc.ai/run-7c4eacc0",
		"kind":     "choice",
		"event_id": eventID,
		"prompt":   "How should I finish run 7c4eacc0?",
		"options": []any{
			map[string]any{"id": "merge", "name": "Merge"},
			map[string]any{"id": "back", "name": "Send it back", "detail": "needs the fixture fixed"},
		},
	}
}

// outcomeBody is the same run one turn later: the offer closed, reported on.
func outcomeBody(eventID, offerID string) map[string]any {
	return map[string]any{
		"session":  "orc.ai/run-7c4eacc0",
		"kind":     "outcome",
		"event_id": eventID,
		"offer_id": offerID,
		"text":     "Sent back with the fixture fix; run 7c4eacc0 queued again.",
	}
}

// sourceEvent posts one event with the bearer token the source holds.
func (ts *testServer) sourceEvent(token string, body any) *httptest.ResponseRecorder {
	ts.t.Helper()
	return ts.sourceRequest(http.MethodPost, "/v1/sources/events", bearer(token), body)
}

// mustSourceEvent posts an event that is meant to land and returns what it became.
func (ts *testServer) mustSourceEvent(token string, body any) eventReply {
	ts.t.Helper()
	rec := ts.sourceEvent(token, body)
	if rec.Code != http.StatusOK {
		ts.t.Fatalf("POST /v1/sources/events = %d %s, want 200", rec.Code, rec.Body)
	}
	var out eventReply
	mustDecode(ts.t, rec, &out)
	return out
}

// answer presses a button on one of the conversation's offers. The person's own
// surface takes no source token — its identity is the login session cookie when
// a password is configured (single-user-login-e5a40d7f), so this is the call a
// front end makes.
func (ts *testServer) answer(convID string, body any) *httptest.ResponseRecorder {
	ts.t.Helper()
	return ts.request(http.MethodPost, "/v1/conversations/"+convID+"/answers", body)
}

// mustAnswer presses a button and returns the entry it became.
func (ts *testServer) mustAnswer(convID, offerID, optionID string) store.Entry {
	ts.t.Helper()
	rec := ts.answer(convID, map[string]string{"offer_id": offerID, "option_id": optionID})
	if rec.Code != http.StatusCreated {
		ts.t.Fatalf("POST /v1/conversations/%s/answers = %d %s, want 201", convID, rec.Code, rec.Body)
	}
	var out answerReply
	mustDecode(ts.t, rec, &out)
	return out.Entry
}

// openedSource mints a source token and posts the offer that opens its conversation.
func (ts *testServer) openedSource() (string, eventReply) {
	ts.t.Helper()
	token := ts.mint("orc.ai")
	return token, ts.mustSourceEvent(token, choiceBody("b3b6"))
}

// projection reads the conversation the way a model call would see it.
func (ts *testServer) projection(id string) []transcript.Message {
	ts.t.Helper()
	msgs, err := transcript.Project(ts.entries(id))
	if err != nil {
		ts.t.Fatalf("project %s: %v", id, err)
	}
	return msgs
}

func TestSourceEventRequiresASourceToken(t *testing.T) {
	ts := newTestServer(t)

	retired := ts.mint("retired")
	if err := ts.Tokens.Revoke("retired"); err != nil {
		t.Fatalf("Revoke: %v", err)
	}

	// The body is a good event throughout: the boundary is decided before any of it is
	// read, so a caller who is not a source cannot probe the protocol's shape, or which
	// session keys are in use. Every token here is a source's — the person's own surface
	// is /v1/conversations/*, which takes no source token, cookie or not
	// (single-user-login-e5a40d7f) — and every rejection is the same 401 the rest of
	// /v1/sources/* gives.
	for _, header := range []string{
		"",
		bearer("orcsk_" + strings.Repeat("A", 32)),
		"Bearer ",
		"Basic dXNlcjpwYXNz",
		bearer(retired),
	} {
		assertError(t, ts.sourceRequest(http.MethodPost, "/v1/sources/events", header, choiceBody("b3b6")),
			http.StatusUnauthorized, "")
	}

	// And nothing was created for any of them.
	if rows := listRows(t, ts); len(rows) != 0 {
		t.Errorf("refused events created %d conversations, want none", len(rows))
	}
}

// The whole round trip, as a source and a person would do it: an offer arrives, the
// person presses a button, the source reports what became of it, and the projection
// reads the three of them as two completed tool round-trips.
func TestOfferAnswerOutcome(t *testing.T) {
	ts := newTestServer(t)
	token, offer := ts.openedSource()

	if offer.ConversationID == "" || offer.OfferID == "" {
		t.Fatalf("the response names nothing: %+v", offer)
	}
	if offer.EntrySeq != 0 {
		t.Errorf("entry_seq = %d, want 0: the offer is the first entry of the conversation it opened",
			offer.EntrySeq)
	}

	meta := ts.meta(offer.ConversationID)
	if meta.Owner != "token:orc.ai" {
		t.Errorf("owner = %q, want token:orc.ai", meta.Owner)
	}
	if meta.SourceSession != "orc.ai/run-7c4eacc0" {
		t.Errorf("source_session = %q, want the session the event carried", meta.SourceSession)
	}
	if meta.LiveOffer != offer.OfferID {
		t.Errorf("live_offer = %q, want the offer the event made (%q)", meta.LiveOffer, offer.OfferID)
	}

	entries := ts.entries(offer.ConversationID)
	if len(entries) != 1 {
		t.Fatalf("the log holds %d entries, want the offer alone", len(entries))
	}
	e := entries[0]
	if e.Role != store.RoleChoice || e.Author != "token:orc.ai" {
		t.Errorf("the offer is a %s by %s, want a choice written by the source", e.Role, e.Author)
	}
	if e.ID != "b3b6" {
		t.Errorf("entry id = %q, want the event id: that is what a retry is found by", e.ID)
	}
	if len(e.Options) != 2 || e.Options[1].ID != "back" || e.Options[1].Detail == "" {
		t.Errorf("options = %+v, want the source's own ids and detail", e.Options)
	}

	// The person presses a button.
	picked := ts.mustAnswer(offer.ConversationID, offer.OfferID, "back")
	if picked.Role != store.RoleUser || picked.Author != store.AuthorApp {
		t.Errorf("the answer is a %s by %s, want a user entry from the application", picked.Role, picked.Author)
	}
	if picked.AnswerTo != offer.OfferID || picked.OptionID != "back" {
		t.Errorf("answer envelope = %q/%q, want %q/%q", picked.AnswerTo, picked.OptionID, offer.OfferID, "back")
	}
	if picked.Content != "Send it back" {
		t.Errorf("content = %q, want the option's name: that is what the round-trip result says", picked.Content)
	}
	if picked.Seq != 1 {
		t.Errorf("seq = %d, want 1, one past the offer", picked.Seq)
	}

	// The source reports what became of it.
	closed := ts.mustSourceEvent(token, outcomeBody("c7d1", offer.OfferID))
	if closed.ConversationID != offer.ConversationID {
		t.Errorf("the outcome landed in conversation %q, want %q", closed.ConversationID, offer.ConversationID)
	}
	if closed.OfferID != offer.OfferID {
		t.Errorf("offer_id = %q, want the offer it closes (%q)", closed.OfferID, offer.OfferID)
	}
	if closed.EntrySeq != 2 {
		t.Errorf("entry_seq = %d, want 2, one past the answer", closed.EntrySeq)
	}

	entries = ts.entries(offer.ConversationID)
	outcome := entries[2]
	if outcome.Role != store.RoleAssistant {
		t.Errorf("outcome role = %q, want assistant: a source speaks with the app's voice", outcome.Role)
	}
	if outcome.Author != "token:orc.ai" {
		t.Errorf("outcome author = %q, want the source that wrote it", outcome.Author)
	}
	if outcome.OfferID != offer.OfferID {
		t.Errorf("outcome offer_id = %q, want %q", outcome.OfferID, offer.OfferID)
	}
	if outcome.AnswerTo != "" {
		t.Errorf("outcome answer_to = %q, want empty: the answer is what answers the offer", outcome.AnswerTo)
	}

	// The model was never asked: reply defaulted to false.
	if n := ts.Upstream.Completions(); n != 0 {
		t.Errorf("%d model calls for a round trip that never asked for a turn", n)
	}

	// And the projection reads all three entries as two completed round-trips.
	msgs := ts.projection(offer.ConversationID)
	// "tool" is the OpenAI role a call's result sits in; the log has no counterpart for
	// it, so it appears here as the word the projection emits and nowhere else.
	const roleTool = "tool"
	want := []struct {
		role, callID, name, contains string
	}{
		{store.RoleAssistant, "call_" + offer.OfferID, transcript.AskUser, `"source":"orc.ai"`},
		{roleTool, "call_" + offer.OfferID, "", "Send it back"},
		{store.RoleAssistant, "carry_" + offer.OfferID, transcript.CarryOut, `"choice":"back"`},
		{roleTool, "carry_" + offer.OfferID, "", "queued again"},
	}
	if len(msgs) != len(want) {
		t.Fatalf("the transcript is %d messages, want %d: %+v", len(msgs), len(want), msgs)
	}
	// On a call the id is the call's own; on a result it is tool_call_id, the linkage
	// back to the call that asked.
	for i, w := range want {
		m := msgs[i]
		if m.Role != w.role {
			t.Errorf("message %d is %s, want %s: %+v", i, m.Role, w.role, m)
			continue
		}
		if w.name == "" {
			if m.ToolCallID != w.callID {
				t.Errorf("message %d answers %q, want %q", i, m.ToolCallID, w.callID)
			}
			if !strings.Contains(m.Content, w.contains) {
				t.Errorf("message %d says %q, want it to carry %q", i, m.Content, w.contains)
			}
			continue
		}
		if len(m.ToolCalls) != 1 {
			t.Errorf("message %d has %d tool calls, want one: %+v", i, len(m.ToolCalls), m.ToolCalls)
			continue
		}
		call := m.ToolCalls[0]
		if call.ID != w.callID {
			t.Errorf("message %d's call is id %q, want %q", i, call.ID, w.callID)
		}
		if call.Function.Name != w.name || !strings.Contains(call.Function.Arguments, w.contains) {
			t.Errorf("message %d calls %s(%s), want %s(%s …)",
				i, call.Function.Name, call.Function.Arguments, w.name, w.contains)
		}
	}

	// The offer's question and both buttons are in that call, in the source's words.
	args := msgs[0].ToolCalls[0].Function.Arguments
	for _, s := range []string{"How should I finish run 7c4eacc0?", `"id":"merge"`, `"id":"back"`,
		`"name":"Send it back"`, "needs the fixture fixed"} {
		if !strings.Contains(args, s) {
			t.Errorf("ask_user's arguments lack %q: %s", s, args)
		}
	}
}

// The offer the person sees before answering is still not in the model's transcript;
// closing it is what puts it there. This is the projection contract the choices work
// already set, checked here against a source's offer rather than the model's own.
func TestUnansweredSourceOfferIsNotInTranscript(t *testing.T) {
	ts := newTestServer(t)
	_, offer := ts.openedSource()

	if msgs := ts.projection(offer.ConversationID); len(msgs) != 0 {
		t.Errorf("the transcript is %+v, want nothing while the offer waits on an answer", msgs)
	}
}

func TestSourceEventIsIdempotentPerEventID(t *testing.T) {
	ts := newTestServer(t)
	token, first := ts.openedSource()

	rec := ts.sourceEvent(token, choiceBody("b3b6"))
	if rec.Code != http.StatusOK {
		t.Fatalf("a retry of a stored event = %d %s, want 200: the source is asking what its event became",
			rec.Code, rec.Body)
	}
	var second eventReply
	mustDecode(t, rec, &second)

	if second != first {
		t.Errorf("the retry answered %+v, want the first post's %+v", second, first)
	}
	if got := len(ts.entries(first.ConversationID)); got != 1 {
		t.Errorf("the log holds %d entries after the same event twice, want 1", got)
	}
	if got := ts.meta(first.ConversationID).LiveOffer; got != first.OfferID {
		t.Errorf("live_offer = %q after the retry, want the one offer %q", got, first.OfferID)
	}

	// A second event under a new key is a second event, in the same conversation.
	next := ts.mustSourceEvent(token, choiceBody("d4e8"))
	if next.ConversationID != first.ConversationID {
		t.Errorf("the new event opened conversation %q, want %q", next.ConversationID, first.ConversationID)
	}
	if next.OfferID == first.OfferID {
		t.Error("the new event reused the first offer's id")
	}
	if got := len(ts.entries(first.ConversationID)); got != 2 {
		t.Errorf("the log holds %d entries, want two", got)
	}
}

// Two sources using the same session key are two conversations: the pair the
// conversation is found by is the token and the key, and the key alone is whatever
// name two harnesses happened to pick.
func TestTwoSourcesSharingASessionKeyGetTwoConversations(t *testing.T) {
	ts := newTestServer(t)
	first, firstOffer := ts.openedSource()
	other := ts.mint("someone-else")
	secondOffer := ts.mustSourceEvent(other, choiceBody("b3b6"))

	if firstOffer.ConversationID == secondOffer.ConversationID {
		t.Fatalf("two sources shared conversation %s", firstOffer.ConversationID)
	}
	// An event id becomes an offer id, so the same key in two sources' hands is the same
	// offer id in two conversations. That is the intended scope: an offer id is unique
	// within the conversation it is read from, and every lookup starts there.
	if firstOffer.OfferID != secondOffer.OfferID {
		t.Errorf("the two offers are %q and %q, want the event id both sources posted", firstOffer.OfferID, secondOffer.OfferID)
	}
	for _, c := range []struct{ id, owner string }{
		{firstOffer.ConversationID, "token:orc.ai"},
		{secondOffer.ConversationID, "token:someone-else"},
	} {
		if got := ts.meta(c.id).Owner; got != c.owner {
			t.Errorf("conversation %s is owned by %q, want %q", c.id, got, c.owner)
		}
		if got := ts.meta(c.id).SourceSession; got != "orc.ai/run-7c4eacc0" {
			t.Errorf("conversation %s carries session %q", c.id, got)
		}
	}

	// The same event_id in both is two events, because the key is one source's and not
	// a global one.
	if len(ts.entries(firstOffer.ConversationID)) != 1 || len(ts.entries(secondOffer.ConversationID)) != 1 {
		t.Error("one source's event arrived in the other's conversation")
	}

	// And each source's next event still finds its own conversation, not the other's.
	again := ts.mustSourceEvent(first, choiceBody("d4e8"))
	if again.ConversationID != firstOffer.ConversationID {
		t.Errorf("the first source's next event landed in %s, want its own %s",
			again.ConversationID, firstOffer.ConversationID)
	}
}

// The ticket's validation table, over HTTP: a refusal names the field it refused, and
// a body that is not one event at all is refused before any of that.
func TestSourceEventValidation(t *testing.T) {
	ts := newTestServer(t)
	token := ts.mint("orc.ai")

	cases := []struct {
		name string
		body func() map[string]any
		want string
	}{
		{"no kind", func() map[string]any {
			b := choiceBody("b3b6")
			delete(b, "kind")
			return b
		}, "kind"},
		{"a kind there is not", func() map[string]any {
			b := choiceBody("b3b6")
			b["kind"] = "message"
			return b
		}, "kind"},
		{"a kind with padding", func() map[string]any {
			b := choiceBody("b3b6")
			b["kind"] = "choice "
			return b
		}, "kind"},
		{"no session", func() map[string]any {
			b := choiceBody("b3b6")
			delete(b, "session")
			return b
		}, "session"},
		{"no event_id", func() map[string]any {
			b := choiceBody("b3b6")
			delete(b, "event_id")
			return b
		}, "event_id"},
		{"no prompt", func() map[string]any {
			b := choiceBody("b3b6")
			delete(b, "prompt")
			return b
		}, "prompt"},
		{"a prompt over 4 KiB", func() map[string]any {
			b := choiceBody("b3b6")
			b["prompt"] = strings.Repeat("p", 4097)
			return b
		}, "prompt"},
		{"no options", func() map[string]any {
			b := choiceBody("b3b6")
			delete(b, "options")
			return b
		}, "options"},
		{"empty options", func() map[string]any {
			b := choiceBody("b3b6")
			b["options"] = []any{}
			return b
		}, "options"},
		{"nine options", func() map[string]any {
			b := choiceBody("b3b6")
			var opts []any
			for i := range 9 {
				opts = append(opts, map[string]any{"id": string(rune('a' + i)), "name": "n"})
			}
			b["options"] = opts
			return b
		}, "options"},
		{"duplicate option id", func() map[string]any {
			b := choiceBody("b3b6")
			b["options"] = []any{
				map[string]any{"id": "merge", "name": "Merge"},
				map[string]any{"id": "merge", "name": "Squash"},
			}
			return b
		}, "options[1].id"},
		{"an option with no name", func() map[string]any {
			b := choiceBody("b3b6")
			b["options"] = []any{map[string]any{"id": "merge"}}
			return b
		}, "options[0].name"},
		{"an offer carrying text", func() map[string]any {
			b := choiceBody("b3b6")
			b["text"] = "already decided"
			return b
		}, "text"},
		{"an offer naming an offer", func() map[string]any {
			b := choiceBody("b3b6")
			b["offer_id"] = "b3b6"
			return b
		}, "offer_id"},
		{"an outcome carrying a prompt", func() map[string]any {
			b := outcomeBody("c7d1", "b3b6")
			b["prompt"] = "again?"
			return b
		}, "prompt"},
		{"an outcome carrying options", func() map[string]any {
			b := outcomeBody("c7d1", "b3b6")
			b["options"] = []any{map[string]any{"id": "x", "name": "X"}}
			return b
		}, "options"},
		{"an outcome with no text", func() map[string]any {
			b := outcomeBody("c7d1", "b3b6")
			delete(b, "text")
			return b
		}, "text"},
		{"an outcome with no offer_id", func() map[string]any {
			b := outcomeBody("c7d1", "b3b6")
			delete(b, "offer_id")
			return b
		}, "offer_id"},
		{"a callback that is not a URL", func() map[string]any {
			b := choiceBody("b3b6")
			b["deliver_to"] = "harness.example/choice"
			return b
		}, "deliver_to"},
		{"a callback off http", func() map[string]any {
			b := choiceBody("b3b6")
			b["deliver_to"] = "ftp://harness.example/choice"
			return b
		}, "deliver_to"},
		{"a callback with credentials", func() map[string]any {
			b := choiceBody("b3b6")
			b["deliver_to"] = "http://user:pass@harness.example/choice"
			return b
		}, "deliver_to"},
		{"a callback with a space", func() map[string]any {
			b := choiceBody("b3b6")
			b["deliver_to"] = "http://harness.example/the choice"
			return b
		}, "deliver_to"},
		{"a callback on an outcome", func() map[string]any {
			b := outcomeBody("c7d1", "b3b6")
			b["deliver_to"] = "http://100.64.0.3:8766/choice"
			return b
		}, "deliver_to"},
	}

	for _, c := range cases {
		rec := ts.sourceEvent(token, c.body())
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", c.name, rec.Code, rec.Body)
			continue
		}
		if msg := errorOf(t, rec); !strings.Contains(msg, c.want) {
			t.Errorf("%s: says %q, want it to name %q", c.name, msg, c.want)
		}
	}

	// A field of the wrong shape is the same refusal: options are a list of objects,
	// not a bare word.
	rec := ts.sourceEvent(token, func() map[string]any {
		b := choiceBody("b3b6")
		b["options"] = "merge"
		return b
	}())
	if rec.Code != http.StatusBadRequest {
		t.Errorf("options as a string: %d %s, want 400 naming options", rec.Code, rec.Body)
	}

	// Nothing above created or wrote anything.
	if rows := listRows(t, ts); len(rows) != 0 {
		t.Errorf("the refused events left %d conversations behind", len(rows))
	}
}

// A body that is not JSON, and one that is JSON but not an event object: both are the
// client's mistake about the protocol, and neither reaches the store.
func TestSourceEventBodiesThatAreNotEvents(t *testing.T) {
	ts := newTestServer(t)
	token := ts.mint("orc.ai")

	for _, raw := range []string{"", "{", `["b3b6"]`, `{"session":1}`, `null`, `choice`} {
		rec := ts.sourceEvent(token, raw)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("body %q: %d %s, want 400", raw, rec.Code, rec.Body)
		}
	}
	if rows := listRows(t, ts); len(rows) != 0 {
		t.Errorf("bodies that are not events left %d conversations behind", len(rows))
	}
}

// An unknown top-level field is refused rather than ignored, because "the protocol is
// closed" is only a true thing to say about a decoder that says so: a source that
// spelled deliver_to deliver-to would otherwise have its callback quietly dropped, and
// its answer would never come back.
func TestSourceEventRefusesAFieldItDoesNotHave(t *testing.T) {
	ts := newTestServer(t)
	token := ts.mint("orc.ai")

	for _, body := range []map[string]any{
		// The misspelling that would otherwise be silently dropped: the callback is
		// there in the body and would never have been stored.
		{
			"session":    "orc.ai/run-7c4eacc0",
			"kind":       "choice",
			"event_id":   "b3b6",
			"prompt":     "How should I finish run 7c4eacc0?",
			"options":    []any{map[string]any{"id": "merge", "name": "Merge"}},
			"deliver-to": "http://100.64.0.3:8766/choice",
		},
		// And an attempt to say which conversation to write to, which the protocol has
		// no way to ask for because the session key already answers it.
		{
			"session":      "orc.ai/run-7c4eacc0",
			"kind":         "choice",
			"event_id":     "b3b6",
			"prompt":       "How should I finish run 7c4eacc0?",
			"options":      []any{map[string]any{"id": "merge", "name": "Merge"}},
			"conversation": "conv_whatever",
		},
	} {
		rec := ts.sourceEvent(token, body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%v: %d %s, want 400", body, rec.Code, rec.Body)
			continue
		}
		msg := errorOf(t, rec)
		if !strings.Contains(msg, "unknown field") {
			t.Errorf("refusal says %q, want it to say which field is unknown", msg)
		}
		if !strings.Contains(msg, "deliver-to") && !strings.Contains(msg, "conversation") {
			t.Errorf("refusal says %q, want it to name the field it refused", msg)
		}
	}

	if rows := listRows(t, ts); len(rows) != 0 {
		t.Errorf("the refused event left %d conversations behind", len(rows))
	}
}

// A body too large to be one event is refused while it is read, with the limit in the
// answer.
func TestSourceEventBodyLimit(t *testing.T) {
	ts := newTestServer(t)
	token := ts.mint("orc.ai")

	body := choiceBody("b3b6")
	body["prompt"] = strings.Repeat("p", (maxEventBodyBytes+1)*2)
	rec := ts.sourceEvent(token, body)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("an oversized event body: %d %s, want 413", rec.Code, rec.Body)
	}
	if msg := errorOf(t, rec); !strings.Contains(msg, "64") {
		t.Errorf("the answer says %q, want it to name the 64 KiB limit", msg)
	}

	// An event at most as large as one could honestly be is still accepted, so the
	// cap is not what refuses a 4 KiB prompt.
	almost := choiceBody("b3b6")
	almost["prompt"] = strings.Repeat("p", 4096)
	if rec := ts.sourceEvent(token, almost); rec.Code != http.StatusOK {
		t.Errorf("a 4 KiB prompt: %d %s, want 200", rec.Code, rec.Body)
	}
}

// The callback field's shape is checked and where it points is not: a VPS reaches the
// harness over a VPN with a private or CGNAT address, and that address is the point of
// the field. What is noticed — in the log, not in the answer — is a callback that only
// reaches the machine the app runs on.
func TestDeliverToIsCheckedForShapeAndNotForAddress(t *testing.T) {
	ts := newTestServer(t)
	token := ts.mint("orc.ai")

	for i, raw := range []string{
		"http://100.64.0.3:8766/choice",
		"http://10.8.0.5/choice",
		"http://192.168.1.7:8080/choice",
		"http://[fd00::1]:8766/choice",
		"https://harness.example/choice",
	} {
		body := choiceBody("vpn-" + string(rune('a'+i)))
		body["deliver_to"] = raw
		rec := ts.sourceEvent(token, body)
		if rec.Code != http.StatusOK {
			t.Errorf("deliver_to %q: %d %s, want 200: a private or VPN address is not filtered",
				raw, rec.Code, rec.Body)
			continue
		}
		// The offer kept the callback it was given, byte for byte.
		var got eventReply
		mustDecode(t, rec, &got)
		found := false
		for _, e := range ts.entries(got.ConversationID) {
			if e.OfferID == got.OfferID {
				found = true
				if e.DeliverTo != raw {
					t.Errorf("deliver_to = %q, want what the source sent (%q)", e.DeliverTo, raw)
				}
			}
		}
		if !found {
			t.Errorf("the offer %s is not in its conversation", got.OfferID)
		}
	}
	if w := ts.Warns.all(); len(w) != 0 {
		t.Errorf("callbacks that a VPS would legitimately use drew log lines: %q", w)
	}

	// A loopback-style address is accepted — it is right when the source runs beside
	// the app — and said out loud to be worth a second look.
	body := choiceBody("local-1")
	body["deliver_to"] = "http://localhost:8766/choice"
	rec := ts.sourceEvent(token, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("a localhost callback: %d %s, want 200: valid from beside the app", rec.Code, rec.Body)
	}
	warned := ts.Warns.all()
	if len(warned) != 1 {
		t.Fatalf("the localhost callback drew %d log lines (%q), want one", len(warned), warned)
	}
	if !strings.Contains(warned[0], "reaches only the machine the app itself runs on") {
		t.Errorf("the line says %q, want it to explain what that address reaches", warned[0])
	}
	if !strings.Contains(warned[0], "http://localhost:8766/choice") {
		t.Errorf("the line does not name the address it is about: %q", warned[0])
	}
}

// A replayed event does not warn again: the same address was already said once, and a
// source retrying a lost response should not fill the log.
func TestReplayedEventDoesNotWarnAgain(t *testing.T) {
	ts := newTestServer(t)
	token := ts.mint("orc.ai")

	body := choiceBody("local-2")
	body["deliver_to"] = "http://127.0.0.1:8766/choice"
	ts.sourceEvent(token, body)
	ts.sourceEvent(token, body)

	if warned := ts.Warns.all(); len(warned) != 1 {
		t.Errorf("%d log lines for the same event posted twice (%q), want one", len(warned), warned)
	}
}

// The states an offer can be in when an outcome arrives for it: answered and open,
// which closes; unanswered, which has no choice to report on; already closed; and not
// there at all.
func TestOutcomeRefusals(t *testing.T) {
	ts := newTestServer(t)
	token, offer := ts.openedSource()

	// Nobody has answered it, so the question is not in the transcript either: an
	// outcome here would be an ending with no beginning.
	rec := ts.sourceEvent(token, outcomeBody("c7d1", offer.OfferID))
	assertError(t, rec, http.StatusConflict, "nothing has answered it")

	ts.mustAnswer(offer.ConversationID, offer.OfferID, "back")
	if rec := ts.sourceEvent(token, outcomeBody("c7d1", offer.OfferID)); rec.Code != http.StatusOK {
		t.Fatalf("closing an answered offer: %d %s", rec.Code, rec.Body)
	}

	// A second outcome for the same offer, under a new event id: the source has
	// already said what became of that choice.
	rec = ts.sourceEvent(token, outcomeBody("e9a2", offer.OfferID))
	assertError(t, rec, http.StatusConflict, "already been closed")

	// An offer this conversation does not hold: the conversation is there and the
	// thing being reported on is not, which is 404 and not a state of anything.
	rec = ts.sourceEvent(token, outcomeBody("bb33", "offer_never_posted"))
	assertError(t, rec, http.StatusNotFound, "offer_never_posted")

	if got := len(ts.entries(offer.ConversationID)); got != 3 {
		t.Errorf("the log holds %d entries, want offer, answer, outcome: the refusals wrote nothing", got)
	}
}

// An outcome addressed at another source's offer cannot reach it. The session key
// resolves inside the presenting token, so the other source's offer simply is not
// here — and the attempt writes into nobody's conversation.
func TestOutcomeCannotReachAnotherSourcesOffer(t *testing.T) {
	ts := newTestServer(t)
	owner, offer := ts.openedSource()
	ts.mustAnswer(offer.ConversationID, offer.OfferID, "merge")

	other := ts.mint("someone-else")
	rec := ts.sourceEvent(other, outcomeBody("c7d1", offer.OfferID))
	assertError(t, rec, http.StatusNotFound, "orc.ai/run-7c4eacc0")

	if got := len(ts.entries(offer.ConversationID)); got != 2 {
		t.Errorf("the first conversation holds %d entries, want the offer and its answer", got)
	}
	// And the refusal did not open the second source an empty conversation to be sorry
	// about afterwards: an outcome reports on a choice, so a session with no
	// conversation here has nothing to close and gets the 404 and nothing else.
	if rows := listRows(t, ts); len(rows) != 1 {
		t.Errorf("the attempt left %d conversations behind (%v), want the one the first source owns",
			len(rows), rows)
	}

	// The owner closing its own offer still works afterwards.
	if rec := ts.sourceEvent(owner, outcomeBody("c7d1", offer.OfferID)); rec.Code != http.StatusOK {
		t.Errorf("the owner closing its own offer: %d %s", rec.Code, rec.Body)
	}
}

// `reply: true` asks the application to continue with the model after storing the
// event. Stored and answered come first: with the upstream held open, the event's own
// response still goes out, and the turn is what happens afterwards.
func TestReplyDoesNotHoldTheEventOpen(t *testing.T) {
	ts := newTestServer(t)
	token := ts.mint("orc.ai")

	gate := make(chan struct{})
	inFlight := make(chan struct{})
	defer close(gate)
	ts.Upstream.Reply = func(fakeUpstreamRequest) (int, string) {
		close(inFlight)
		<-gate
		return http.StatusOK, completionBody(`{"role":"assistant","content":"Merged, and the run is closed."}`,
			"stop", 0)
	}

	body := choiceBody("b3b6")
	body["reply"] = true

	done := make(chan eventReply, 1)
	go func() {
		done <- ts.mustSourceEvent(token, body)
	}()

	var offer eventReply
	select {
	case offer = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the event waited for the model it asked for: the answer is due as soon as the event is stored")
	}

	select {
	case <-inFlight:
	case <-time.After(5 * time.Second):
		t.Fatal("the turn the event asked for never reached the upstream")
	}

	// The reply is not in the log yet, because the response went out while the
	// upstream was still being held.
	if got := len(ts.entries(offer.ConversationID)); got != 1 {
		t.Errorf("the log holds %d entries while the turn is still open, want the offer alone", got)
	}

	gate <- struct{}{}
	if !waitFor(func() bool { return len(ts.entries(offer.ConversationID)) == 2 }, 5*time.Second) {
		t.Fatal("the model's reply never landed in the conversation")
	}
	turn := ts.entries(offer.ConversationID)[1]
	if turn.Role != store.RoleAssistant || turn.Author != store.AuthorApp {
		t.Errorf("the turn is a %s by %s, want assistant/app", turn.Role, turn.Author)
	}
	if turn.Content != "Merged, and the run is closed." {
		t.Errorf("the turn says %q", turn.Content)
	}
}

// The turn is asked for with the question, not with nothing: the projection leaves a
// live unanswered offer out of the history it hands the model, so a turn provoked by
// that offer would otherwise have no idea what it was asked about.
func TestReplyTurnAsksAboutTheOffer(t *testing.T) {
	ts := newTestServer(t)
	token := ts.mint("orc.ai")

	ts.Upstream.CannedReply = "Merged, and the fixture is green."
	body := choiceBody("b3b6")
	body["reply"] = true
	event := ts.mustSourceEvent(token, body)

	// Wait for the turn to be over rather than merely started: the reply the goroutine
	// appends is part of what this test is about, and a test that returns while the
	// server is still writing takes its temp directory away mid-write.
	if !waitFor(func() bool {
		return ts.Upstream.Completions() >= 1 && len(ts.entries(event.ConversationID)) == 2
	}, 5*time.Second) {
		t.Fatalf("no model turn for an event that asked for one: %d completions, %d entries",
			ts.Upstream.Completions(), len(ts.entries(event.ConversationID)))
	}

	// The turn left the answer in the log, which is the only reason an event asking for
	// a reply is worth having: the source's own response went out before the call.
	if got := ts.entries(event.ConversationID)[1]; got.Role != store.RoleAssistant || got.Content != "Merged, and the fixture is green." {
		t.Errorf("the turn stored %+v, want the model's sentence as an assistant entry", got)
	}
	req := ts.Upstream.LastRequest(t)

	texts := req.Texts()
	last := texts[len(texts)-1]
	if last != "user: How should I finish run 7c4eacc0?" {
		t.Errorf("the turn was asked with %q as its last message, want the offer's question", last)
	}
	for _, line := range texts[:len(texts)-1] {
		if strings.Contains(line, "How should I finish") {
			t.Errorf("the live offer reached the transcript twice: %q", texts)
		}
	}
	if req.Model != testModel {
		t.Errorf("the turn named model %q, want %q", req.Model, testModel)
	}
}

// A retry of an event that asked for a turn does not ask the model a second time. The
// source is re-sending because it could not read the answer, not because it wants
// another one, and two replies for one question is a conversation nobody asked for.
func TestReplayedReplyEventAsksTheModelOnce(t *testing.T) {
	ts := newTestServer(t)
	token := ts.mint("orc.ai")

	body := choiceBody("b3b6")
	body["reply"] = true
	first := ts.mustSourceEvent(token, body)
	if !waitFor(func() bool {
		return ts.Upstream.Completions() == 1 && len(ts.entries(first.ConversationID)) == 2
	}, 5*time.Second) {
		t.Fatalf("the first post left %d completions and %d entries",
			ts.Upstream.Completions(), len(ts.entries(first.ConversationID)))
	}

	if again := ts.mustSourceEvent(token, body); again != first {
		t.Errorf("the retry answered %+v, want the first post's %+v", again, first)
	}
	// The wait that proved the first turn finished would have caught a second one
	// arriving, so this only has to give a late start a chance to show up.
	time.Sleep(250 * time.Millisecond)
	if n := ts.Upstream.Completions(); n != 1 {
		t.Errorf("the retry made %d model calls, want the one the first post started", n)
	}
	if got := len(ts.entries(first.ConversationID)); got != 2 {
		t.Errorf("the retry left %d entries, want the offer and the reply it already had", got)
	}
}

// An outcome can ask for a turn too, and needs no help doing it: by the time an
// outcome can land its offer has been answered, so the projection already carries the
// question, the pick and what became of it.
func TestReplyAfterAnOutcomeUsesTheClosedRoundTrip(t *testing.T) {
	ts := newTestServer(t)
	token, offer := ts.openedSource()
	ts.mustAnswer(offer.ConversationID, offer.OfferID, "back")

	body := outcomeBody("c7d1", offer.OfferID)
	body["reply"] = true
	if rec := ts.sourceEvent(token, body); rec.Code != http.StatusOK {
		t.Fatalf("an outcome asking for a turn: %d %s", rec.Code, rec.Body)
	}

	if !waitFor(func() bool {
		return ts.Upstream.Completions() >= 1 && len(ts.entries(offer.ConversationID)) == 4
	}, 5*time.Second) {
		t.Fatalf("no model turn for an outcome that asked for one: %d completions, %d entries",
			ts.Upstream.Completions(), len(ts.entries(offer.ConversationID)))
	}
	texts := ts.Upstream.LastRequest(t).Texts()
	if len(texts) != 5 {
		t.Fatalf("the turn was called with %d messages, want the time line over the closed round-trip: %q", len(texts), texts)
	}
	if last, want := texts[4], "tool: Sent back with the fixture fix; run 7c4eacc0 queued again."; last != want {
		t.Errorf("the turn ends on %q, want %q: the outcome as the last round-trip's result", last, want)
	}
}

// The default is the quiet one, and it is checked where a mistake would be loud: an
// event that did not ask makes no call at all.
func TestReplyDefaultsToNoModelCall(t *testing.T) {
	ts := newTestServer(t)
	token, offer := ts.openedSource()
	ts.mustAnswer(offer.ConversationID, offer.OfferID, "merge")
	ts.mustSourceEvent(token, outcomeBody("c7d1", offer.OfferID))

	// A short wait, because the turn an event asks for runs on its own: the failure
	// this is guarding against arrives a moment after the response, not during it.
	quiet := make(chan struct{})
	go func() {
		defer close(quiet)
		for range 50 {
			if ts.Upstream.Completions() != 0 {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	select {
	case <-quiet:
		if n := ts.Upstream.Completions(); n != 0 {
			t.Errorf("%d model calls for a round trip that never asked for one", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the wait itself hung")
	}
}

// waitFor polls cond until it holds or d passes. A turn a source event started belongs
// to no request, so this is how a test finds out one finished.
func waitFor(cond func() bool, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(time.Millisecond)
	}
}
