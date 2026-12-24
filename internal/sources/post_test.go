package sources

// Tests for posting an event over a real store: which conversation a session key
// names, what a replay does, what a second offer leaves behind, and the state an
// outcome needs before it can close an offer.

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"orc.man/internal/store"
)

const testSubject = "token:orc.ai"

// newStore is a store in a temp dir with its warnings swallowed: the cases below are
// about what lands, and a store that grumbles about a temp dir of its own is noise.
func newStore(t *testing.T) *store.Store {
	t.Helper()
	st := store.New(t.TempDir())
	st.Warn = func(string, ...any) {}
	return st
}

// post posts one event and returns what it produced, failing the test on any refusal.
func post(t *testing.T, st *store.Store, ev Event) Result {
	t.Helper()
	res, err := Post(st, testSubject, ev)
	if err != nil {
		t.Fatalf("Post(%s %s): %v", ev.Kind, ev.EventID, err)
	}
	return res
}

// answer records the person's choice through the store, which is what enforces the
// one-answer rule; the endpoint that takes it is tested in internal/server.
func answer(t *testing.T, st *store.Store, convID, offerID, optionID, name string) {
	t.Helper()
	if _, err := st.Append(convID, store.Entry{
		Role: store.RoleUser, Author: store.AuthorApp,
		AnswerTo: offerID, OptionID: optionID, Content: name,
	}); err != nil {
		t.Fatalf("Append answer %s/%s: %v", offerID, optionID, err)
	}
}

func TestSessionResolvesToOneConversation(t *testing.T) {
	st := newStore(t)

	first := post(t, st, valid())
	second := post(t, st, Event{
		Session: valid().Session, Kind: KindChoice, EventID: "d4e8",
		Prompt:  "Still run 7c4eacc0: which now?",
		Options: []store.Option{{ID: "merge", Name: "Merge"}},
	})

	if first.ConversationID != second.ConversationID {
		t.Errorf("one session opened two conversations: %s then %s", first.ConversationID, second.ConversationID)
	}
	if first.ConversationID == "" {
		t.Fatal("the response named no conversation")
	}

	meta := meta(t, st, first.ConversationID)
	if meta.Owner != testSubject {
		t.Errorf("owner = %q, want %q", meta.Owner, testSubject)
	}
	if meta.SourceSession != valid().Session {
		t.Errorf("source_session = %q, want the session the event carried", meta.SourceSession)
	}

	entries := entries(t, st, first.ConversationID)
	if len(entries) != 2 {
		t.Fatalf("log holds %d entries, want the two events", len(entries))
	}

	// The pair is the conversation's address rather than anything the events carry, so
	// two events of one session are one log — and one conversation, which is what says
	// the second event landed rather than opened somewhere else to land in.
	if n := conversations(t, st); n != 1 {
		t.Errorf("the session holds %d conversations, want one", n)
	}
}

// conversations counts what the store holds, which is how these tests say "and nothing
// else was opened".
func conversations(t *testing.T, st *store.Store) int {
	t.Helper()
	res, err := st.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	return len(res.Metas)
}

// The pair is the key, not the string: two sources that happen to use the same
// session key for their own run get their own conversations, each owned by the token
// that posted.
func TestTwoTokensSharingASessionGetTwoConversations(t *testing.T) {
	st := newStore(t)

	mine, err := Post(st, "token:orc.ai", valid())
	if err != nil {
		t.Fatalf("post as orc.ai: %v", err)
	}
	theirs, err := Post(st, "token:someone-else", valid())
	if err != nil {
		t.Fatalf("post as someone-else: %v", err)
	}

	if mine.ConversationID == theirs.ConversationID {
		t.Fatalf("two tokens shared conversation %s", mine.ConversationID)
	}
	for _, c := range []struct {
		conv, owner string
	}{{mine.ConversationID, "token:orc.ai"}, {theirs.ConversationID, "token:someone-else"}} {
		if got := meta(t, st, c.conv).Owner; got != c.owner {
			t.Errorf("conversation %s owned by %q, want %q", c.conv, got, c.owner)
		}
	}

	// And each token's own session keeps landing on its own conversation, not the
	// other's: the next event of either goes where its first did.
	mineAgain := post(t, st, Event{
		Session: valid().Session, Kind: KindChoice, EventID: "f0f1",
		Prompt: "And now?", Options: []store.Option{{ID: "a", Name: "A"}},
	})
	if mineAgain.ConversationID != mine.ConversationID {
		t.Errorf("orc.ai's next event went to %s, want %s", mineAgain.ConversationID, mine.ConversationID)
	}
	theirsAgain, err := Post(st, "token:someone-else", Event{
		Session: valid().Session, Kind: KindChoice, EventID: "f0f1",
		Prompt: "And now?", Options: []store.Option{{ID: "a", Name: "A"}},
	})
	if err != nil {
		t.Fatalf("post as someone-else again: %v", err)
	}
	if theirsAgain.ConversationID != theirs.ConversationID {
		t.Errorf("someone-else's next event went to %s, want %s", theirsAgain.ConversationID, theirs.ConversationID)
	}
}

// A choice's event id becomes its offer id, so an id already carrying an offer in this
// conversation is refused rather than written: two offers under one id is a log the
// projection refuses to read, and the conversation would stay unreadable after the
// event that did it was answered 200.
//
// Post's own ids cannot do this to each other — its second sighting of an id is a
// replay, found before this check — so the state comes from somewhere else having put
// an offer in this conversation. That is the point of checking: the write is cheap to
// refuse, the damaged log is not repairable from here.
func TestEventIDCollidingWithAnotherOfferIsRefused(t *testing.T) {
	st := newStore(t)
	first := post(t, st, valid())

	// An offer written into the source's own conversation by a writer that is not Post,
	// under the id the source is about to post. The store takes it: it guards one answer
	// per offer and duplicate entry ids, and says nothing about offer ids colliding.
	if _, err := st.Append(first.ConversationID, store.Entry{
		Role: store.RoleChoice, Author: store.AuthorApp, OfferID: "d4e8",
		Prompt: "Which one?", Options: []store.Option{{ID: "a", Name: "A"}},
	}); err != nil {
		t.Fatalf("Append the foreign offer: %v", err)
	}

	_, err := Post(st, testSubject, Event{
		Session: valid().Session, Kind: KindChoice, EventID: "d4e8",
		Prompt:  "How should I finish run 7c4eacc0?",
		Options: []store.Option{{ID: "merge", Name: "Merge"}},
	})
	var conflict *ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("an event id already used by an offer = %v, want a conflict", err)
	}
	if !strings.Contains(err.Error(), "d4e8") {
		t.Errorf("conflict says %q, want it to name the id it collided with", err)
	}

	// Nothing was written, and the two offers it would have joined are as they were.
	if got := len(entries(t, st, first.ConversationID)); got != 2 {
		t.Errorf("the conversation holds %d entries, want the two it came with", got)
	}
}

// The session only resolves for the token that posted it. An outcome is the event that
// has to say so, since it is the one that never opens a conversation: a token posting
// another token's session key is a stranger to that session, and gets the same refusal
// as a session nobody has opened.
func TestASessionResolvesOnlyForTheTokenThatPostedIt(t *testing.T) {
	st := newStore(t)
	first := post(t, st, valid())
	answer(t, st, first.ConversationID, first.OfferID, "merge", "Merge")

	_, err := Post(st, "token:someone-else", Event{
		Session: valid().Session, Kind: KindOutcome, EventID: "c7d1",
		OfferID: first.OfferID, Text: "Done.",
	})
	if !errors.Is(err, ErrNoSession) {
		t.Errorf("another token posting this session = %v, want ErrNoSession", err)
	}

	// The session the owner does have resolves, and the stranger's attempt opened
	// nothing on either side.
	if got := conversations(t, st); got != 1 {
		t.Errorf("the attempt left %d conversations behind, want the owner's one", got)
	}
	if got := len(entries(t, st, first.ConversationID)); got != 2 {
		t.Errorf("the owner's conversation holds %d entries, want the offer and its answer", got)
	}
}

// The same event_id twice returns the same offer id and the same seq, appends
// nothing, and does not ask for the model turn again — which is what makes a retry of
// a response a source could not read safe.
func TestEventIDIsIdempotentPerToken(t *testing.T) {
	st := newStore(t)

	ev := valid()
	ev.Reply = true
	first := post(t, st, ev)
	second := post(t, st, ev)

	if second.Reused != true {
		t.Errorf("the replay did not report itself reused: %+v", second)
	}
	if second.OfferID != first.OfferID || second.EntrySeq != first.EntrySeq {
		t.Errorf("replay returned offer %s seq %d, want %s seq %d",
			second.OfferID, second.EntrySeq, first.OfferID, first.EntrySeq)
	}
	if second.ConversationID != first.ConversationID {
		t.Errorf("replay landed in conversation %s, want %s", second.ConversationID, first.ConversationID)
	}
	if second.Reply {
		t.Error("the replay asked for a model turn again: the first post started it")
	}

	if got := len(entries(t, st, first.ConversationID)); got != 1 {
		t.Errorf("the log holds %d entries after the same event twice, want 1", got)
	}

	// The meta did not move either: a second live-offer write would have recorded the
	// first offer as superseded by itself.
	m := meta(t, st, first.ConversationID)
	if m.LiveOffer != first.OfferID {
		t.Errorf("live_offer = %q, want the one offer %q", m.LiveOffer, first.OfferID)
	}
	if len(m.Deliveries) != 0 {
		t.Errorf("the replay wrote delivery records: %+v", m.Deliveries)
	}

	// A different event_id is a different event, and lands.
	third := post(t, st, Event{
		Session: ev.Session, Kind: KindChoice, EventID: "f0f1",
		Prompt: "another question", Options: []store.Option{{ID: "a", Name: "A"}},
	})
	if third.Reused || third.OfferID == first.OfferID {
		t.Errorf("a new event id was treated as a replay: %+v", third)
	}
	if got := len(entries(t, st, first.ConversationID)); got != 2 {
		t.Errorf("the log holds %d entries, want the two distinct events", got)
	}
}

// An offer lands as the source said it, with the source's own option ids, its event
// id as the entry's id, and the source as its author.
func TestChoiceLandsAsAnOffer(t *testing.T) {
	st := newStore(t)
	ev := valid()
	ev.Reply = true
	ev.DeliverTo = "http://100.64.0.3:8766/choice"

	res := post(t, st, ev)
	e := entries(t, st, res.ConversationID)[0]

	if e.Role != store.RoleChoice {
		t.Errorf("role = %q, want %q", e.Role, store.RoleChoice)
	}
	if e.Author != testSubject {
		t.Errorf("author = %q, want %q", e.Author, testSubject)
	}
	if e.ID != ev.EventID {
		t.Errorf("entry id = %q, want the event id %q: that is what a retry is found by", e.ID, ev.EventID)
	}
	if e.OfferID != ev.EventID {
		t.Errorf("offer id = %q, want the event id %q: a source should know what its own event is called",
			e.OfferID, ev.EventID)
	}
	if res.OfferID != ev.EventID {
		t.Errorf("the response says offer %q, want the event id the source already had", res.OfferID)
	}
	if e.OfferID != res.OfferID || e.Seq != res.EntrySeq {
		t.Errorf("entry is %s/seq %d, response said %s/seq %d", e.ID, e.Seq, res.OfferID, res.EntrySeq)
	}
	if e.Prompt != ev.Prompt {
		t.Errorf("prompt = %q, want %q", e.Prompt, ev.Prompt)
	}
	if got, want := len(e.Options), len(ev.Options); got != want {
		t.Fatalf("options = %+v, want %d of them", e.Options, want)
	}
	for i, o := range e.Options {
		if o.ID != ev.Options[i].ID || o.Name != ev.Options[i].Name || o.Detail != ev.Options[i].Detail {
			t.Errorf("option %d = %+v, want %+v: the source names the buttons an answer carries back",
				i, o, ev.Options[i])
		}
	}
	if !e.Reply {
		t.Error("reply was dropped from the offer")
	}
	if e.DeliverTo != ev.DeliverTo {
		t.Errorf("deliver_to = %q, want %q", e.DeliverTo, ev.DeliverTo)
	}
	if e.AnswerTo != "" {
		t.Errorf("answer_to = %q, want empty: an offer answers nothing", e.AnswerTo)
	}

	if got := meta(t, st, res.ConversationID).LiveOffer; got != res.OfferID {
		t.Errorf("live_offer = %q, want the new offer %q", got, res.OfferID)
	}
}

// A second offer moves the pointer and records the previous one as superseded, with
// both entries still in the log exactly as they were written.
func TestSecondOfferSupersedesTheFirst(t *testing.T) {
	st := newStore(t)
	first := post(t, st, valid())
	before := entries(t, st, first.ConversationID)[0]

	second := post(t, st, Event{
		Session: valid().Session, Kind: KindChoice, EventID: "d4e8",
		Prompt: "Which now?", Options: []store.Option{{ID: "rebase", Name: "Rebase"}},
	})

	if second.OfferID == first.OfferID {
		t.Fatal("the second offer reused the first offer's id")
	}

	m := meta(t, st, first.ConversationID)
	if m.LiveOffer != second.OfferID {
		t.Errorf("live_offer = %q, want the newer offer %q", m.LiveOffer, second.OfferID)
	}
	d, ok := m.Deliveries[first.OfferID]
	if !ok {
		t.Fatalf("the replaced offer has no delivery record: %+v", m.Deliveries)
	}
	if d.Status != StatusSuperseded {
		t.Errorf("the replaced offer's status = %q, want %q", d.Status, StatusSuperseded)
	}
	if d.UpdatedAt.IsZero() {
		t.Error("the superseded record carries no timestamp")
	}
	if _, ok := m.Deliveries[second.OfferID]; ok {
		t.Errorf("the live offer already has a delivery record: %+v", m.Deliveries)
	}

	// Nothing in the log changed: superseding is a fact about the conversation, not a
	// rewrite of what was said.
	after := entries(t, st, first.ConversationID)
	if len(after) != 2 {
		t.Fatalf("log holds %d entries, want both offers", len(after))
	}
	if diff := compareEntries(after[0], before); diff != "" {
		t.Errorf("the superseded offer's entry changed: %s", diff)
	}
}

// An offer that was answered is finished, not superseded: nothing is recorded against
// it, because there is no answer waiting on it that a newer offer stole.
func TestAnsweredOfferIsNotMarkedSuperseded(t *testing.T) {
	st := newStore(t)
	first := post(t, st, valid())
	answer(t, st, first.ConversationID, first.OfferID, "back", "Send it back")

	post(t, st, Event{
		Session: valid().Session, Kind: KindChoice, EventID: "d4e8",
		Prompt: "Which now?", Options: []store.Option{{ID: "rebase", Name: "Rebase"}},
	})

	m := meta(t, st, first.ConversationID)
	if d, ok := m.Deliveries[first.OfferID]; ok {
		t.Errorf("an answered offer was recorded as %q, want no record at all", d.Status)
	}
}

// An outcome closes an answered offer, and lands as an assistant entry written by the
// source: the source speaks with the app's voice.
func TestOutcomeAppendsAsAssistantAndClosesTheOffer(t *testing.T) {
	st := newStore(t)
	offer := post(t, st, valid())
	answer(t, st, offer.ConversationID, offer.OfferID, "back", "Send it back")

	out := post(t, st, Event{
		Session: valid().Session, Kind: KindOutcome, EventID: "c7d1", OfferID: offer.OfferID,
		Text: "Sent back with the fixture fix; run 7c4eacc0 queued again.",
	})

	all := entries(t, st, offer.ConversationID)
	if len(all) != 3 {
		t.Fatalf("log holds %d entries, want offer, answer, outcome", len(all))
	}
	e := all[2]

	if e.Role != store.RoleAssistant {
		t.Errorf("role = %q, want %q: a source's closing statement is appended as assistant", e.Role, store.RoleAssistant)
	}
	if e.Author != testSubject {
		t.Errorf("author = %q, want %q", e.Author, testSubject)
	}
	if e.OfferID != offer.OfferID {
		t.Errorf("offer_id = %q, want %q", e.OfferID, offer.OfferID)
	}
	if e.AnswerTo != "" {
		t.Errorf("answer_to = %q, want empty: the answer used that field up for this offer", e.AnswerTo)
	}
	if e.Content != "Sent back with the fixture fix; run 7c4eacc0 queued again." {
		t.Errorf("content = %q", e.Content)
	}
	if e.ID != "c7d1" {
		t.Errorf("entry id = %q, want the event id", e.ID)
	}
	if out.OfferID != offer.OfferID || out.EntrySeq != e.Seq {
		t.Errorf("response says offer %s seq %d, want %s seq %d",
			out.OfferID, out.EntrySeq, offer.OfferID, e.Seq)
	}

	// Replaying the outcome is the same event arriving twice, not a second ending:
	// 200 with the first figures, and the log stays three lines long.
	again := post(t, st, Event{
		Session: valid().Session, Kind: KindOutcome, EventID: "c7d1", OfferID: offer.OfferID,
		Text: "Sent back with the fixture fix; run 7c4eacc0 queued again.",
	})
	if !again.Reused || again.OfferID != out.OfferID || again.EntrySeq != out.EntrySeq {
		t.Errorf("replaying the outcome gave %+v, want the first post's figures", again)
	}
	if got := len(entries(t, st, offer.ConversationID)); got != 3 {
		t.Errorf("the log holds %d entries after the outcome twice, want 3", got)
	}
}

// An outcome cannot open a conversation. A choice is the event that starts a run, so a
// session key seen for the first time gets one; an outcome reports on a choice, so a
// session with no conversation here cannot hold the offer it closes, and creating an
// empty conversation to refuse it in would leave a row in a person's list as the only
// trace of an event that did nothing.
func TestOutcomeOpensNoConversation(t *testing.T) {
	st := newStore(t)

	_, err := Post(st, testSubject, Event{
		Session: "orc.ai/never-opened", Kind: KindOutcome, EventID: "c7d1",
		OfferID: "b3b6", Text: "Done.",
	})
	if !errors.Is(err, ErrNoSession) {
		t.Fatalf("an outcome for a session never posted = %v, want ErrNoSession", err)
	}
	var unknown *UnknownSessionError
	if !errors.As(err, &unknown) || unknown.Session != "orc.ai/never-opened" {
		t.Errorf("the refusal does not name the session it refused: %v", err)
	}

	res, err := st.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(res.Metas) != 0 {
		t.Errorf("the refused outcome opened %d conversations, want none", len(res.Metas))
	}

	// Once the session has a conversation, the outcome reaching it is refused for the
	// reason that matters — the offer is not there — and not for the session.
	offer := post(t, st, Event{
		Session: "orc.ai/never-opened", Kind: KindChoice, EventID: "a1",
		Prompt: "Which?", Options: []store.Option{{ID: "a", Name: "A"}},
	})
	if _, err := Post(st, testSubject, Event{
		Session: "orc.ai/never-opened", Kind: KindOutcome, EventID: "c7d1",
		OfferID: "b3b6", Text: "Done.",
	}); !errors.Is(err, ErrNoOffer) {
		t.Errorf("an outcome for an offer that is not in the session's conversation = %v, want ErrNoOffer", err)
	}
	if got := len(entries(t, st, offer.ConversationID)); got != 1 {
		t.Errorf("the conversation holds %d entries, want the offer alone", got)
	}
}

// The three states an outcome can arrive at that are not "an answered offer": no such
// offer here, an offer nobody answered, and an offer that already has its ending.
func TestOutcomeRefusals(t *testing.T) {
	st := newStore(t)
	offer := post(t, st, valid())
	other := post(t, st, Event{
		Session: valid().Session, Kind: KindChoice, EventID: "d4e8",
		Prompt: "Which now?", Options: []store.Option{{ID: "rebase", Name: "Rebase"}},
	})

	// The offer exists but nobody answered it. An outcome here would be an ending
	// with no beginning — the projection drops an unanswered offer, so there would be
	// no question for this to report on either.
	_, err := Post(st, testSubject, Event{
		Session: valid().Session, Kind: KindOutcome, EventID: "c7d1", OfferID: offer.OfferID,
		Text: "Sent back.",
	})
	var conflict *ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("an outcome for an unanswered offer = %v, want a conflict", err)
	}
	if !strings.Contains(err.Error(), "nothing has answered it") {
		t.Errorf("conflict says %q, want the reason to name the missing answer", err)
	}
	if !strings.Contains(err.Error(), offer.OfferID) {
		t.Errorf("conflict says %q, want it to name the offer", err)
	}

	answer(t, st, offer.ConversationID, offer.OfferID, "back", "Send it back")
	post(t, st, Event{
		Session: valid().Session, Kind: KindOutcome, EventID: "c7d1", OfferID: offer.OfferID,
		Text: "Sent back with the fixture fix.",
	})

	// A second outcome, under a new event id: the source has already said what became
	// of that choice.
	_, err = Post(st, testSubject, Event{
		Session: valid().Session, Kind: KindOutcome, EventID: "e9a2", OfferID: offer.OfferID,
		Text: "Actually, merged.",
	})
	if !errors.As(err, &conflict) {
		t.Fatalf("a second outcome for one offer = %v, want a conflict", err)
	}
	if !strings.Contains(err.Error(), "already been closed") {
		t.Errorf("conflict says %q, want the reason to say it is closed", err)
	}

	// An offer the conversation does not hold at all.
	_, err = Post(st, testSubject, Event{
		Session: valid().Session, Kind: KindOutcome, EventID: "bb33", OfferID: "nosuchoffer",
		Text: "Done.",
	})
	if !errors.Is(err, ErrNoOffer) {
		t.Fatalf("an outcome for an unknown offer = %v, want ErrNoOffer", err)
	}
	var unknown *UnknownOfferError
	if !errors.As(err, &unknown) || unknown.Conversation != offer.ConversationID {
		t.Errorf("the error does not name the conversation it was raised in: %v", err)
	}

	// None of it moved the conversation's state either: the newer offer is still the
	// live one, and the log is the offer, the second offer, the answer and the one
	// outcome — nothing from the refusals.
	if got := meta(t, st, offer.ConversationID).LiveOffer; got != other.OfferID {
		t.Errorf("live_offer = %q, want the newer offer %q: a refused event closes nothing", got, other.OfferID)
	}
	if got := len(entries(t, st, offer.ConversationID)); got != 4 {
		t.Errorf("the log holds %d entries, want 4 and nothing from the refusals", got)
	}
}

// meta and entries read the conversation back, failing the test rather than
// reporting an error the case is not about.
func meta(t *testing.T, st *store.Store, id string) store.Meta {
	t.Helper()
	m, err := st.GetMeta(id)
	if err != nil {
		t.Fatalf("GetMeta %s: %v", id, err)
	}
	return *m
}

func entries(t *testing.T, st *store.Store, id string) []store.Entry {
	t.Helper()
	es, err := st.Read(id)
	if err != nil {
		t.Fatalf("Read %s: %v", id, err)
	}
	return es
}

// compareEntries is the difference between two readings of one entry, as field names.
// A hand-rolled diff rather than reflect.DeepEqual so a change says which field moved.
func compareEntries(a, b store.Entry) string {
	var out []string
	for _, f := range []struct {
		name string
		x, y string
	}{
		{"id", a.ID, b.ID}, {"role", a.Role, b.Role}, {"author", a.Author, b.Author},
		{"content", a.Content, b.Content}, {"offer_id", a.OfferID, b.OfferID},
		{"prompt", a.Prompt, b.Prompt}, {"answer_to", a.AnswerTo, b.AnswerTo},
		{"option_id", a.OptionID, b.OptionID}, {"deliver_to", a.DeliverTo, b.DeliverTo},
	} {
		if f.x != f.y {
			out = append(out, f.name+": "+f.x+" != "+f.y)
		}
	}
	if a.Seq != b.Seq {
		out = append(out, "seq")
	}
	if !slices.Equal(a.Options, b.Options) {
		out = append(out, "options")
	}
	return strings.Join(out, "; ")
}
