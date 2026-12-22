package transcript

import (
	"fmt"
	"testing"

	"orc.man/internal/store"
)

// TestProjectsAStoredLog runs the projection over a log that a store wrote rather than one
// assembled by hand, because the two ways an entry arrives are not the same thing: the
// store stamps the envelope (v, seq, ts, id), keeps the log's order, and hands back exactly
// what it was given — including that an answer's answer_to is the offer's offer_id and that
// a source's report has nothing else to point with. A projection that only ever saw test
// fixtures could be reading a field the store never fills and pass every other test here.
func TestProjectsAStoredLog(t *testing.T) {
	st := store.New(t.TempDir())
	st.Warn = func(string, ...any) {}

	meta, err := st.Create(store.NewConversation{Title: "run 7c4eacc0", Owner: "token:orc.ai"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	const offerID = "vk3f2m7qxt"
	appendAll(t, st, meta.ID,
		store.Entry{Role: store.RoleUser, Author: store.AuthorApp,
			Content: "orc.ai posted a blocked ticket for run 7c4eacc0."},
		store.Entry{Role: store.RoleChoice, Author: "token:orc.ai", OfferID: offerID,
			Prompt: "How should I finish run 7c4eacc0?",
			Options: []store.Option{
				{ID: "merge", Name: "Merge"},
				{ID: "back", Name: "Send it back", Detail: "needs the fixture"},
			}},
		store.Entry{Role: store.RoleUser, Author: store.AuthorApp, AnswerTo: offerID,
			OptionID: "back", Content: "Send it back"},
		store.Entry{Role: store.RoleUser, Author: "token:orc.ai", OfferID: offerID,
			Content: "Sent back with the fixture fix; run 7c4eacc0 queued again."},
		store.Entry{Role: store.RoleAssistant, Author: store.AuthorApp,
			Content: "Both runs are back in the queue."},
	)

	entries, err := st.Read(meta.ID)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(entries) != 5 {
		t.Fatalf("the log holds %d entries, want 5", len(entries))
	}

	got, err := Project(entries)
	if err != nil {
		t.Fatalf("Project: %v", err)
	}

	want := []Message{
		msg("user", "orc.ai posted a blocked ticket for run 7c4eacc0."),
		call("call_"+offerID, AskUser, fmt.Sprintf(
			`{"source":"orc.ai","prompt":"How should I finish run 7c4eacc0?",`+
				`"options":[{"id":"merge","name":"Merge"},`+
				`{"id":"back","name":"Send it back","detail":"needs the fixture"}]}`)),
		result("call_"+offerID, AskUser, "Send it back"),
		call("carry_"+offerID, CarryOut, `{"choice":"back"}`),
		result("carry_"+offerID, CarryOut, "Sent back with the fixture fix; run 7c4eacc0 queued again."),
		msg("assistant", "Both runs are back in the queue."),
	}
	if diff := compare(got, want); diff != "" {
		t.Errorf("the stored log projected differently:\n%s", diff)
	}
	assertClosedRoundTrips(t, got)
}

// appendAll writes a log in one place so the entries above are the only thing the test is
// about; the envelope is left to the store, which is the point.
func appendAll(t *testing.T, st *store.Store, id string, entries ...store.Entry) {
	t.Helper()
	for _, e := range entries {
		if _, err := st.Append(id, e); err != nil {
			t.Fatalf("Append(%s): %v", e.Role, err)
		}
	}
}
