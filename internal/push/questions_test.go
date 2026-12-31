// The count in the question bell, worked out from the store.
//
// Everything else about the bell — the queue, the fan-out, the payload — is
// elsewhere. What this file pins is the reading, because the reading is where
// the ticket's whole claim lives: an offer and an approval ask are one category,
// the number is what the store says right now, and 0 is an answer rather than an
// absence. A counter would pass most of the interesting cases by accident and
// fail the ones nobody thought to write; a read either matches the log or the
// test says which entry it lost.

package push

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"orc.man/internal/approvals"
	"orc.man/internal/store"
)

var questionTestNow = time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)

// askStore is a conversation with one approval ask standing on it — the shape
// the gate writes when it stops a call — and returns (store, conversation id).
// The ask is waiting, unexpired and relative to questionTestNow, so the tests
// that read at that instant see exactly one question and can move the instant
// instead of the data.
func askStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	st := store.New(t.TempDir())
	meta, err := st.Create(store.NewConversation{Title: "warm cedar lamp"})
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	if err := st.UpdateMeta(meta.ID, func(m *store.Meta) error {
		m.PendingActions = append(m.PendingActions, store.PendingAction{
			ID:           store.NewID(),
			Tool:         "task_new",
			Arguments:    `{"project":"orc.man","title":"refill"}`,
			Ref:          "orc.man",
			Conversation: meta.ID,
			Created:      questionTestNow.Add(-time.Minute),
			Expires:      questionTestNow.Add(30 * time.Minute),
			State:        approvals.StateWaiting,
		})
		return nil
	}); err != nil {
		t.Fatalf("record the ask: %v", err)
	}
	return st, meta.ID
}

// askAt is a conversation with one ask standing on it at a chosen age, for the
// tests about which question is the oldest.
func askAt(t *testing.T, st *store.Store, conversationID string, age time.Duration) string {
	t.Helper()
	id := store.NewID()
	if err := st.UpdateMeta(conversationID, func(m *store.Meta) error {
		m.PendingActions = append(m.PendingActions, store.PendingAction{
			ID:           id,
			Tool:         "task_new",
			Ref:          "orc.man",
			Conversation: conversationID,
			Created:      questionTestNow.Add(-age),
			Expires:      questionTestNow.Add(30 * time.Minute),
			State:        approvals.StateWaiting,
		})
		return nil
	}); err != nil {
		t.Fatalf("record the ask: %v", err)
	}
	return id
}

// offer puts one committed choice offer into the conversation and returns its
// id. The timestamp is the store's own, so two offers in a row are ordered by
// the log and never by anything the test arranged afterwards.
func offer(t *testing.T, st *store.Store, conversationID, prompt string) string {
	t.Helper()
	e, err := st.Append(conversationID, store.Entry{
		Role:    store.RoleChoice,
		Author:  store.AuthorApp,
		OfferID: store.NewID(),
		Prompt:  prompt,
		Options: []store.Option{{ID: store.NewID(), Name: "yes"}, {ID: store.NewID(), Name: "no"}},
		Reply:   true,
	})
	if err != nil {
		t.Fatalf("append the offer: %v", err)
	}
	if err := st.UpdateMeta(conversationID, func(m *store.Meta) error {
		m.LiveOffer = e.OfferID
		return nil
	}); err != nil {
		t.Fatalf("point the conversation at the offer: %v", err)
	}
	return e.OfferID
}

// answer records somebody answering one offer, which is what stops it waiting.
func answer(t *testing.T, st *store.Store, conversationID, offerID string) {
	t.Helper()
	if _, err := st.Append(conversationID, store.Entry{
		Role:     store.RoleUser,
		Author:   store.AuthorApp,
		AnswerTo: offerID,
		Content:  "yes",
	}); err != nil {
		t.Fatalf("answer the offer: %v", err)
	}
	if err := st.UpdateMeta(conversationID, func(m *store.Meta) error {
		if m.LiveOffer == offerID {
			m.LiveOffer = ""
		}
		return nil
	}); err != nil {
		t.Fatalf("clear the live pointer: %v", err)
	}
}

func TestQuestionsForAnEmptyConversationIsARetraction(t *testing.T) {
	st := store.New(t.TempDir())
	meta, err := st.Create(store.NewConversation{Title: "nothing pending"})
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}

	got, err := QuestionsFor(st, meta.ID, questionTestNow)
	if err != nil {
		t.Fatalf("QuestionsFor: %v", err)
	}
	if got.Count != 0 {
		t.Fatalf("an ordinary conversation reports %d questions, want 0: %+v", got.Count, got)
	}
	// The kind still says question: the payload's claim to be a bell is what
	// lets the worker recognise the retraction as one instead of treating it
	// as a payload of unknown shape.
	if got.Kind != KindQuestion {
		t.Errorf("kind = %q, want %q", got.Kind, KindQuestion)
	}
	if got.ConversationID != meta.ID {
		t.Errorf("conversation_id = %q, want %q", got.ConversationID, meta.ID)
	}
	// With nothing waiting the label is the conversation's own name, so a
	// payload read by anything that shows it anyway says something true.
	if got.Title != "nothing pending" {
		t.Errorf("title = %q, want the conversation's own name", got.Title)
	}
	if got.Prompt != "" || got.OfferID != "" || got.AskID != "" || got.Tool != "" {
		t.Errorf("the retraction names a question that is not there: %+v", got)
	}
}

// A conversation that is gone waits on nothing. This is not an error and not a
// silence: the delete is exactly the case where a phone is holding a row about
// questions that no longer exist, and the row closes on the strength of this
// answer.
func TestQuestionsForAMissingConversationIsARetractionToo(t *testing.T) {
	st := store.New(t.TempDir())

	for _, id := range []string{"", "nosuchconversation"} {
		got, err := QuestionsFor(st, id, questionTestNow)
		if err != nil {
			t.Fatalf("QuestionsFor(%q): %v", id, err)
		}
		if got.Count != 0 || got.Kind != KindQuestion || got.ConversationID != id {
			t.Errorf("QuestionsFor(%q) = %+v, want a question retraction naming the same id", id, got)
		}
	}
}

// The ticket in one assertion: one offer and one ask are two questions, and the
// bell says 2 rather than sending two notifications or picking a category.
func TestQuestionsForCountsOffersAndAsksTogether(t *testing.T) {
	st := store.New(t.TempDir())
	meta, err := st.Create(store.NewConversation{Title: "deploy 7c4e"})
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	offerID := offer(t, st, meta.ID, "Deploy the release now?")
	askID := askAt(t, st, meta.ID, time.Hour)

	got, err := QuestionsFor(st, meta.ID, questionTestNow)
	if err != nil {
		t.Fatalf("QuestionsFor: %v", err)
	}
	if got.Count != 2 {
		t.Fatalf("one offer and one ask report %d, want 2: %+v", got.Count, got)
	}
	if got.Title != "2 waiting in deploy 7c4e" {
		t.Errorf("title = %q, want the count and the conversation", got.Title)
	}
	// The ask is the older of the two, so it is the one the body names and the
	// ids point at.
	if got.Prompt != "`task_new` is waiting for your decision." {
		t.Errorf("prompt = %q, want the oldest question's own line", got.Prompt)
	}
	if got.AskID != askID || got.Tool != "task_new" || got.OfferID != "" {
		t.Errorf("the payload names the wrong question: %+v", got)
	}
	if askID == "" || offerID == "" {
		t.Fatal("the helpers lost their ids")
	}
}

// The oldest question is what the row says, whichever kind it is: an offer
// waiting since before the ask means the offer's own committed prompt in the
// body and its id in the payload, and not the tool's name.
func TestQuestionsForNamesTheOldestQuestionWhateverKindItIs(t *testing.T) {
	st := store.New(t.TempDir())
	meta, err := st.Create(store.NewConversation{Title: "both kinds"})
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	// The ask first, then an offer raised an hour later.
	askID := askAt(t, st, meta.ID, 3*time.Hour)
	newerOffer := offer(t, st, meta.ID, "Restart the worker now?")

	got, err := QuestionsFor(st, meta.ID, questionTestNow)
	if err != nil {
		t.Fatalf("QuestionsFor: %v", err)
	}
	if got.Count != 2 || got.AskID != askID || got.OfferID != "" || got.Tool != "task_new" {
		t.Fatalf("the older ask is not what the payload names: %+v", got)
	}

	// Answer it and the offer is all that is left: its prompt, its id, no ask.
	if err := st.UpdateMeta(meta.ID, func(m *store.Meta) error {
		m.PendingActions = nil
		return nil
	}); err != nil {
		t.Fatalf("settle the ask: %v", err)
	}
	again, err := QuestionsFor(st, meta.ID, questionTestNow)
	if err != nil {
		t.Fatalf("QuestionsFor after the decision: %v", err)
	}
	if again.Count != 1 || again.OfferID != newerOffer || again.AskID != "" || again.Tool != "" {
		t.Errorf("the remaining offer is not what the payload names: %+v", again)
	}
	if again.Prompt != "Restart the worker now?" {
		t.Errorf("prompt = %q, want the offer's committed line", again.Prompt)
	}
	if again.Title != "1 waiting in both kinds" {
		t.Errorf("title = %q, want the count of one and the conversation", again.Title)
	}
}

// A conversation with no title still says how many questions wait: the count is
// the half a person needs, and losing it because a title was never set would
// turn the ticket's main claim into a coincidence of naming.
func TestQuestionsForCountsWithoutATitle(t *testing.T) {
	st := store.New(t.TempDir())
	meta, err := st.Create(store.NewConversation{})
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	askAt(t, st, meta.ID, time.Minute)

	got, err := QuestionsFor(st, meta.ID, questionTestNow)
	if err != nil {
		t.Fatalf("QuestionsFor: %v", err)
	}
	if got.Count != 1 || got.Title != "1 waiting" {
		t.Errorf("an untitled conversation reports %+v, want count 1 and the label \"1 waiting\"", got)
	}
}

// What stops a question waiting. Each of these is a state the store can hold
// and the bell must not ring for: an offer with an answer, an ask whose decision
// landed, an ask past its deadline, and the offers a conversation stopped
// asking when it raised a newer one.
func TestQuestionsForCountsOnlyWhatActuallyWaits(t *testing.T) {
	st := store.New(t.TempDir())
	meta, err := st.Create(store.NewConversation{Title: "settled"})
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}

	// Answered offers: the log holds the question and the answer, and the
	// question is over.
	answered := offer(t, st, meta.ID, "Deploy now?")
	answer(t, st, meta.ID, answered)

	// A decided ask (running) and an expired one.
	if err := st.UpdateMeta(meta.ID, func(m *store.Meta) error {
		m.PendingActions = []store.PendingAction{
			{ID: "running-ask", Tool: "task_new", State: approvals.StateRunning,
				Created: questionTestNow.Add(-time.Hour), Expires: questionTestNow.Add(time.Hour)},
			{ID: "expired-ask", Tool: "task_new", State: approvals.StateWaiting,
				Created: questionTestNow.Add(-3 * time.Hour), Expires: questionTestNow.Add(-time.Minute)},
		}
		return nil
	}); err != nil {
		t.Fatalf("record the asks: %v", err)
	}

	got, err := QuestionsFor(st, meta.ID, questionTestNow)
	if err != nil {
		t.Fatalf("QuestionsFor: %v", err)
	}
	if got.Count != 0 {
		t.Errorf("an answered offer, a running ask and an expired one report %d, want 0: %+v", got.Count, got)
	}

	// An ask with no deadline set is not expired: it waits until somebody says
	// otherwise, and a zero timestamp must not read as a bell that already went.
	if err := st.UpdateMeta(meta.ID, func(m *store.Meta) error {
		m.PendingActions = []store.PendingAction{{ID: "no-deadline", Tool: "shell_run",
			State:   approvals.StateWaiting,
			Created: questionTestNow.Add(-time.Hour)}}
		return nil
	}); err != nil {
		t.Fatalf("record the deadline-less ask: %v", err)
	}
	if got, err = QuestionsFor(st, meta.ID, questionTestNow); err != nil {
		t.Fatalf("QuestionsFor: %v", err)
	}
	if got.Count != 1 {
		t.Errorf("an ask with no deadline reports %d, want 1: %+v", got.Count, got)
	}

	// A state this package does not name still counts: approvals reads a status
	// quo it cannot name as still standing, and an unanswered question is a
	// question. The literal is the point — a constant from approvals would make
	// this the running case wearing a different name.
	if err := st.UpdateMeta(meta.ID, func(m *store.Meta) error {
		m.PendingActions = []store.PendingAction{{ID: "odd-state", Tool: "shell_run", State: "queued",
			Created: questionTestNow.Add(-time.Hour), Expires: questionTestNow.Add(time.Hour)}}
		return nil
	}); err != nil {
		t.Fatalf("record the odd ask: %v", err)
	}
	if got, err = QuestionsFor(st, meta.ID, questionTestNow); err != nil {
		t.Fatalf("QuestionsFor: %v", err)
	}
	if got.Count != 1 {
		t.Errorf("an ask in a state push does not know reports %d, want 1: %+v", got.Count, got)
	}
}

// The instant between an offer's entry landing and the meta write that points at
// it, the log and the pointer disagree. Both are read, so the question is counted
// in that instant and once after it; and the two agreeing — which is every
// conversation written normally — is one question and not two.
func TestQuestionsForReadsBothTheLogAndTheLivePointer(t *testing.T) {
	st := store.New(t.TempDir())
	meta, err := st.Create(store.NewConversation{Title: "racy"})
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}

	// The entry landed; nothing points at it yet.
	e, err := st.Append(meta.ID, store.Entry{
		Role: store.RoleChoice, Author: store.AuthorApp,
		OfferID: store.NewID(), Prompt: "Ship it?",
		Options: []store.Option{{ID: store.NewID(), Name: "yes"}},
	})
	if err != nil {
		t.Fatalf("append the offer: %v", err)
	}
	if got, err := QuestionsFor(st, meta.ID, questionTestNow); err != nil {
		t.Fatalf("QuestionsFor: %v", err)
	} else if got.Count != 1 || got.OfferID != e.OfferID {
		t.Errorf("an offer the log holds and the pointer does not report %+v, want 1 and its id", got)
	}

	// Now the pointer agrees. Still one.
	if err := st.UpdateMeta(meta.ID, func(m *store.Meta) error {
		m.LiveOffer = e.OfferID
		return nil
	}); err != nil {
		t.Fatalf("point at the offer: %v", err)
	}
	if got, err := QuestionsFor(st, meta.ID, questionTestNow); err != nil {
		t.Fatalf("QuestionsFor: %v", err)
	} else if got.Count != 1 {
		t.Errorf("the log and the pointer agreeing reports %d, want 1: %+v", got.Count, got)
	}

	// And now the two disagree: a third offer reached the log and the pointer
	// never moved to it, which is the write that failed between the append and
	// the stamp. Two unanswered offers are in the log, so two questions are what
	// this conversation holds — the count is what the log says, not what one of
	// its readers admits — and the row names the older, because that is the offer
	// the answer route still accepts: naming the newer one would put a button on
	// the lock screen for a question a tap is refused.
	third, err := st.Append(meta.ID, store.Entry{
		Role: store.RoleChoice, Author: store.AuthorApp,
		OfferID: store.NewID(), Prompt: "Or roll it back?",
		Options: []store.Option{{ID: store.NewID(), Name: "yes"}},
	})
	if err != nil {
		t.Fatalf("append the offer the pointer missed: %v", err)
	}
	got, err := QuestionsFor(st, meta.ID, questionTestNow)
	if err != nil {
		t.Fatalf("QuestionsFor: %v", err)
	}
	if got.Count != 2 {
		t.Errorf("two unanswered offers report %d: %+v", got.Count, got)
	}
	if got.OfferID != e.OfferID || got.Prompt != "Ship it?" {
		t.Errorf("the row names %q (%q), want the answerable offer %s and its words",
			got.OfferID, got.Prompt, e.OfferID)
	}
	if got.OfferID == third.OfferID {
		t.Errorf("the row names the offer %s the pointer never took, whose answer the route refuses", third.OfferID)
	}
}

// A superseded offer is a question the conversation stopped asking: the answer
// route no longer reaches it, so counting it would ring for something nobody can
// settle. The newest choice entry is the question; the ones behind it are history.
func TestQuestionsForDoesNotCountSupersededOffers(t *testing.T) {
	st := store.New(t.TempDir())
	meta, err := st.Create(store.NewConversation{Title: "changed its mind"})
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	first := offer(t, st, meta.ID, "Deploy the release now?")
	second := offer(t, st, meta.ID, "Deploy the hotfix instead?")
	if first == second {
		t.Fatal("the two offers share an id")
	}

	got, err := QuestionsFor(st, meta.ID, questionTestNow)
	if err != nil {
		t.Fatalf("QuestionsFor: %v", err)
	}
	if got.Count != 1 || got.OfferID != second {
		t.Errorf("two offers, one question: got %+v, want 1 naming %s", got, second)
	}
}

// An offer with no prompt of its own still needs a body: a notification with an
// empty line reads as a broken bell, and the one thing the person can act on is
// that something is waiting.
func TestQuestionsForGivesAPromptlessOfferSomethingToSay(t *testing.T) {
	st := store.New(t.TempDir())
	meta, err := st.Create(store.NewConversation{Title: "terse"})
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	if _, err := st.Append(meta.ID, store.Entry{
		Role: store.RoleChoice, Author: store.AuthorApp,
		OfferID: store.NewID(),
		Options: []store.Option{{ID: store.NewID(), Name: "yes"}},
	}); err != nil {
		t.Fatalf("append the offer: %v", err)
	}

	got, err := QuestionsFor(st, meta.ID, questionTestNow)
	if err != nil {
		t.Fatalf("QuestionsFor: %v", err)
	}
	if got.Count != 1 || !strings.Contains(got.Prompt, "offer") {
		t.Errorf("a promptless offer reports %+v, want a sentence about an offer waiting", got)
	}
}

// The unreadable store is the error case, and the difference between this and a
// missing conversation is the whole point: one has an answer (0, close the row),
// the other has none, and guessing 0 would close a row whose questions stand.
func TestQuestionsForRefusesToGuessACountFromAStoreItCannotRead(t *testing.T) {
	root := t.TempDir()
	st := store.New(root)
	meta, err := st.Create(store.NewConversation{Title: "damaged"})
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	offer(t, st, meta.ID, "Deploy now?")
	// Put a directory where the log was. The meta still describes a conversation,
	// so this is a read that fails with something other than "no such
	// conversation" — and unlike a chmod it fails the same way for root.
	logPath := filepath.Join(root, "conversations", meta.ID, "log.jsonl")
	if err := os.Remove(logPath); err != nil {
		t.Fatalf("clear the log out of the way: %v", err)
	}
	if err := os.Mkdir(logPath, 0o700); err != nil {
		t.Fatalf("put something unreadable where the log was: %v", err)
	}

	got, err := QuestionsFor(st, meta.ID, questionTestNow)
	if err == nil {
		t.Fatalf("an unreadable log reported %+v, want an error and no count", got)
	}
	if got.Count != 0 {
		t.Errorf("a failed read still reports %d; the zero payload must not be handed out as a state", got.Count)
	}
	if !strings.Contains(err.Error(), meta.ID) {
		t.Errorf("the error does not name the conversation: %v", err)
	}
}

// The bell's own path through the notifier, end to end at this package's
// boundary: one handoff, one payload per subscription, carrying the count — and
// a second question in the same conversation restating the row rather than
// adding to it, which the worker turns into one notification by the tag.
func TestDeliverQuestionsSendsOnePayloadPerSubscription(t *testing.T) {
	st, convID := askStore(t)
	offer(t, st, convID, "Deploy the release now?")
	subs := NewRegistry(t.TempDir())
	for _, e := range []string{"https://push.example/a", "https://push.example/b"} {
		if err := subs.Put(Subscription{Endpoint: e, Keys: subKeys("pk", "auth")}); err != nil {
			t.Fatalf("Put %s: %v", e, err)
		}
	}

	p := &fakePusher{}
	n := NewNotifier(st, subs, p)
	n.Now = func() time.Time { return questionTestNow }
	n.deliverQuestions(context.Background(), questionNote{conversationID: convID})

	sent := p.sends()
	if len(sent) != 2 {
		t.Fatalf("%d pushes for two subscriptions, want 2", len(sent))
	}
	for _, s := range sent {
		var got QuestionPayload
		if err := json.Unmarshal(s.payload, &got); err != nil {
			t.Fatalf("the payload is not JSON: %v", err)
		}
		if got.Kind != KindQuestion || got.Count != 2 || got.ConversationID != convID {
			t.Errorf("the payload is %+v, want the conversation's question bell at 2", got)
		}
		if got.Title != "2 waiting in warm cedar lamp" {
			t.Errorf("title = %q, want the count and the conversation", got.Title)
		}
	}
}
