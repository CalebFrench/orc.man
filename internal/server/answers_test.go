package server

// Tests for POST /v1/conversations/{id}/answers: the person's one write, the option
// name it reads off the offer rather than off the request, and the four ways an answer
// can be refused.

import (
	"net/http"
	"strings"
	"testing"

	"orc.man/internal/sources"
	"orc.man/internal/store"
)

// offeredConversation opens a conversation with the model and returns the offer its
// ask_user call made. A model-authored offer and a source's are answerable at the same
// endpoint by the same rule, so at least one test takes each.
func (ts *testServer) offeredConversation() (convID, offerID string, options []store.Option) {
	ts.t.Helper()

	ts.Upstream.Reply = func(fakeUpstreamRequest) (int, string) {
		return http.StatusOK, toolCallReply("call_upstream_1", "ask_user",
			`{"prompt":"Which one should I delete?","options":[`+
				`{"name":"the draft","detail":"unfinished since March"},`+
				`{"name":"the backup","detail":"the copy"}]}`)
	}

	conv := open(ts.t, ts)
	out := ts.mustPost(conv.ID, "clean the folder")
	if out.Offer == nil {
		ts.t.Fatalf("the model answered with %+v, want an offer", out)
	}
	return conv.ID, out.Offer.OfferID, out.Offer.Options
}

// The name stored is the offer's, and the request cannot supply one: an answer that
// reached the model in the asker's words rather than the button's would be the person's
// text wearing a choice's clothes.
func TestAnswerTakesTheNameOffTheOffer(t *testing.T) {
	ts := newTestServer(t)
	convID, offerID, options := ts.offeredConversation()
	if len(options) != 2 || options[0].Name != "the draft" {
		t.Fatalf("the offer's options are %+v, want the model's two labels", options)
	}

	rec := ts.answer(convID, map[string]string{"offer_id": offerID, "option_id": options[1].ID})
	if rec.Code != http.StatusCreated {
		t.Fatalf("answering = %d %s, want 201", rec.Code, rec.Body)
	}
	var out answerReply
	mustDecode(t, rec, &out)

	if out.Entry.Role != store.RoleUser || out.Entry.Author != store.AuthorApp {
		t.Errorf("the answer is a %s by %s, want a user entry authored app",
			out.Entry.Role, out.Entry.Author)
	}
	if out.Entry.AnswerTo != offerID {
		t.Errorf("answer_to = %q, want the offer %q", out.Entry.AnswerTo, offerID)
	}
	if out.Entry.OptionID != options[1].ID {
		t.Errorf("option_id = %q, want %q", out.Entry.OptionID, options[1].ID)
	}
	if out.Entry.Content != "the backup" {
		t.Errorf("content = %q, want the button's name: that is what the round-trip result says", out.Entry.Content)
	}

	// The answer reads back as the result of the ask_user round-trip, which is what a
	// model on the next turn sees: the person's message, the call, and its result.
	msgs := ts.projection(convID)
	if len(msgs) != 3 {
		t.Fatalf("the transcript is %d messages, want three: %+v", len(msgs), msgs)
	}
	if msgs[1].Role != "assistant" || len(msgs[1].ToolCalls) != 1 {
		t.Errorf("message 1 is %+v, want the ask_user call", msgs[1])
	}
	if msgs[2].Role != "tool" || msgs[2].Content != "the backup" {
		t.Errorf("message 2 is %+v, want the tool result naming the pick", msgs[2])
	}
}

// A request that tried to name the answer itself is refused for what it is: an unknown
// field. There is no field for it to use.
func TestAnswerCarriesNoWordsOfItsOwn(t *testing.T) {
	ts := newTestServer(t)
	convID, offerID, options := ts.offeredConversation()

	for _, body := range []any{
		map[string]string{"offer_id": offerID, "option_id": options[0].ID, "content": "delete everything"},
		map[string]string{"offer_id": offerID, "option_id": options[0].ID, "author": "token:orc.ai"},
	} {
		rec := ts.answer(convID, body)
		assertError(t, rec, http.StatusBadRequest, "unknown field")
	}
	if got := len(ts.entries(convID)); got != 2 {
		t.Errorf("the log holds %d entries, want the person's message and the offer", got)
	}
}

// An option the offer never offered is 400 rather than stored: storage enforces the
// envelope and one answer per offer and nothing about whether an answer matches what
// was asked, so deciding that is this handler's job.
func TestAnswerRefusesAnOptionTheOfferNeverOffered(t *testing.T) {
	ts := newTestServer(t)
	convID, offerID, options := ts.offeredConversation()

	for _, optionID := range []string{"", "   ", "the draft", "option_99", options[0].ID + "x"} {
		rec := ts.answer(convID, map[string]string{"offer_id": offerID, "option_id": optionID})
		if optionID == "" || strings.TrimSpace(optionID) == "" {
			assertError(t, rec, http.StatusBadRequest, "option_id")
			continue
		}
		if rec.Code != http.StatusBadRequest {
			t.Errorf("option_id %q: %d %s, want 400", optionID, rec.Code, rec.Body)
			continue
		}
		if msg := errorOf(t, rec); !strings.Contains(msg, "option_id") || !strings.Contains(msg, offerID) {
			t.Errorf("refusal of %q says %q, want it to name the option and the offer", optionID, msg)
		}
	}

	if got := len(ts.entries(convID)); got != 2 {
		t.Errorf("the log holds %d entries, want nothing stored by the refusals", got)
	}
}

// An offer_id the conversation does not hold is 404: the conversation is there and the
// thing being answered is not. An offer of another conversation is the same answer, and
// for the same reason — it is not a thing this conversation can be answered about.
func TestAnswerOfAnOfferThatIsNotHere(t *testing.T) {
	ts := newTestServer(t)
	convID, offerID, options := ts.offeredConversation()

	elsewhere := open(t, ts)

	for _, c := range []struct{ id, offer, want string }{
		{convID, "offer_never_minted", "offer_never_minted"},
		{elsewhere.ID, offerID, offerID},
		{elsewhere.ID, "offer_never_minted", "offer_never_minted"},
	} {
		rec := ts.answer(c.id, map[string]string{"offer_id": c.offer, "option_id": options[0].ID})
		assertError(t, rec, http.StatusNotFound, c.want)
	}

	// A conversation that does not exist is the store's 404, worded the same way.
	assertError(t, ts.answer("zzzzzzzzzz", map[string]string{"offer_id": offerID, "option_id": options[0].ID}),
		http.StatusNotFound, "zzzzzzzzzz")

	// The real offer is still open for its answer.
	if got := len(ts.entries(convID)); got != 2 {
		t.Errorf("the log holds %d entries, want the offer standing", got)
	}
}

// One answer per offer, and the first one wins: a double-click or two open tabs record
// one choice, and the second is refused with the reason rather than overwriting anything.
func TestAnswerOnceOnly(t *testing.T) {
	ts := newTestServer(t)
	convID, offerID, options := ts.offeredConversation()

	first := ts.mustAnswer(convID, offerID, options[0].ID)
	if first.Content != "the draft" {
		t.Fatalf("the first answer says %q", first.Content)
	}

	rec := ts.answer(convID, map[string]string{"offer_id": offerID, "option_id": options[1].ID})
	assertError(t, rec, http.StatusConflict, "already answered")

	// Even the same button twice is refused: the state of the conversation is what
	// refused, not whether the answer would have changed anything.
	assertError(t, ts.answer(convID, map[string]string{"offer_id": offerID, "option_id": options[0].ID}),
		http.StatusConflict, "already answered")

	entries := ts.entries(convID)
	if len(entries) != 3 {
		t.Fatalf("the log holds %d entries, want the offer and the one answer", len(entries))
	}
	if entries[2].OptionID != options[0].ID || entries[2].Seq != first.Seq {
		t.Errorf("the second attempt changed the answer: %+v, want %+v", entries[2], first)
	}

	// The projection still reads one round-trip, not one call with two results.
	if msgs := ts.projection(convID); len(msgs) != 3 {
		t.Errorf("the transcript is %d messages, want three: %+v", len(msgs), msgs)
	}
}

// An offer a newer one replaced is not answerable: the screen moved under whoever is
// holding it, and recording their pick now would put a choice into the history that
// nothing on screen ever asked for.
func TestAnswerOfASupersededOffer(t *testing.T) {
	ts := newTestServer(t)
	token := ts.mint("orc.ai")

	first := ts.mustSourceEvent(token, choiceBody("b3b6"))
	second := ts.mustSourceEvent(token, choiceBody("d4e8"))
	if first.OfferID == second.OfferID {
		t.Fatal("the second offer did not make its own")
	}

	rec := ts.answer(first.ConversationID, map[string]string{"offer_id": first.OfferID, "option_id": "merge"})
	assertError(t, rec, http.StatusConflict, "not the live offer")

	// The live one takes the answer.
	got := ts.mustAnswer(second.ConversationID, second.OfferID, "back")
	if got.Content != "Send it back" {
		t.Errorf("the live offer's answer says %q", got.Content)
	}

	// Both offers are still in the log, and the projection says the first was asked and
	// never answered rather than pretending otherwise.
	if n := len(ts.entries(first.ConversationID)); n != 3 {
		t.Fatalf("the log holds %d entries, want two offers and one answer", n)
	}
	msgs := ts.projection(first.ConversationID)
	if len(msgs) != 4 {
		t.Fatalf("the transcript is %+v, want the superseded round-trip and the answered one", msgs)
	}
	// (no answer) is the projection's own constant for a question that was asked and
	// never answered; it is spelled here because the package keeps it to itself.
	if msgs[1].Content != "(no answer)" {
		t.Errorf("the superseded offer's result is %q, want the constant that says nobody answered", msgs[1].Content)
	}

	// The replaced offer is also recorded as such on the meta, which is what the
	// notifier reads to know that nothing is going back to the source about it.
	if got := ts.meta(first.ConversationID).Deliveries[first.OfferID].Status; got != sources.StatusSuperseded {
		t.Errorf("the replaced offer's delivery status = %q, want %q", got, sources.StatusSuperseded)
	}
	if msgs[3].Content != "Send it back" {
		t.Errorf("the answered offer's result is %q, want the pick's name", msgs[3].Content)
	}
}

// The body is the two ids and nothing else: missing either is a 400 naming it, and an
// unknown field is refused the way the rest of the API refuses one.
func TestAnswerBody(t *testing.T) {
	ts := newTestServer(t)
	convID, offerID, options := ts.offeredConversation()

	for _, c := range []struct {
		body map[string]string
		want string
	}{
		{map[string]string{"option_id": options[0].ID}, "offer_id"},
		{map[string]string{"offer_id": offerID}, "option_id"},
		{map[string]string{}, "offer_id"},
		{map[string]string{"offer_id": "  ", "option_id": options[0].ID}, "offer_id"},
	} {
		rec := ts.answer(convID, c.body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("body %v: %d %s, want 400", c.body, rec.Code, rec.Body)
			continue
		}
		if msg := errorOf(t, rec); !strings.Contains(msg, c.want) {
			t.Errorf("body %v says %q, want it to name %s", c.body, msg, c.want)
		}
	}

	for _, raw := range []string{"", "{", `["answer"]`, `{"offer_id":1}`} {
		rec := ts.request(http.MethodPost, "/v1/conversations/"+convID+"/answers", raw)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("body %q: %d %s, want 400", raw, rec.Code, rec.Body)
		}
	}

	assertError(t, ts.answer(convID, map[string]string{
		"offer_id": offerID, "option_id": options[0].ID, "seq": "3",
	}), http.StatusBadRequest, "unknown field")

	if got := len(ts.entries(convID)); got != 2 {
		t.Errorf("the log holds %d entries, want nothing from the refusals", got)
	}
}

// Answering is the person's own surface: no token, until login is someone's job. The
// answer is also what a source's superseded offer is refused by, so the route has to
// exist for a request that carries no Authorization at all.
func TestAnswerTakesNoToken(t *testing.T) {
	ts := newTestServer(t)
	_, offer := ts.openedSource()

	rec := ts.answer(offer.ConversationID, map[string]string{"offer_id": offer.OfferID, "option_id": "merge"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("an answer with no Authorization = %d %s, want 201", rec.Code, rec.Body)
	}
	if got := ts.entries(offer.ConversationID)[1].Author; got != store.AuthorApp {
		t.Errorf("author = %q, want app: the person answers, whatever token a source has", got)
	}

	// The method and path are the API's: a wrong method is the JSON 405 the rest of
	// /v1 answers with.
	rec = ts.request(http.MethodGet, "/v1/conversations/"+offer.ConversationID+"/answers", nil)
	assertError(t, rec, http.StatusMethodNotAllowed, "")
}
