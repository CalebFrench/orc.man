// Reading one conversation's question bell out of the store.
//
// A conversation's questions are its offers and its approval asks together:
// to the person they are the same thing — a question waiting on them — and
// the notification this file produces says so, with the count of them in its
// label and the oldest of them in its body. Both halves are read, never
// accumulated. There is no counter here to get out of step with the store,
// which is the whole reason a duplicated push, a lost push, a refresh and a
// decision taken in another tab all end at the same row on the phone: they all
// ask the same question of the same log.

package push

import (
	"errors"
	"fmt"
	"time"

	"orc.man/internal/approvals"
	"orc.man/internal/store"
)

// question is one outstanding question as the bell sees it: which kind it is,
// when it started waiting, and the line that names it.
type question struct {
	id     string
	tool   string
	prompt string
	at     time.Time
	isAsk  bool
}

// QuestionsFor reads one conversation's question bell: the count of the
// questions outstanding there — offers and approval asks together — and the
// oldest of them named, in the payload web/sw.js shows or closes the
// conversation's row with.
//
// It is the only place that count is worked out, and it is a read and nothing
// else. The count has to survive a duplicated push, a lost one and a decision
// taken in another tab, and the only number that survives all three is the one
// recomputed from what the store holds now. Callers hand over a conversation
// id for exactly this reason, never a count of their own.
//
// Count 0 is an answer and not a failure: it is the retraction, the payload
// that closes the conversation's row. A conversation missing from the store
// gets one too — a conversation that is gone waits on nothing, and its row
// going with it is the point of telling anyone who was told about it. A store
// that cannot be read at all is the error case, and the caller sends nothing
// rather than guessing a count.
func QuestionsFor(st *store.Store, conversationID string, now time.Time) (QuestionPayload, error) {
	out := QuestionPayload{Kind: KindQuestion, ConversationID: conversationID}
	if st == nil || conversationID == "" {
		return out, nil
	}
	meta, err := st.GetMeta(conversationID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return out, nil
	case err != nil:
		return out, fmt.Errorf("read conversation %s: %w", conversationID, err)
	}
	entries, err := st.Read(conversationID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		entries = nil
	case err != nil:
		return out, fmt.Errorf("read conversation %s: %w", conversationID, err)
	}

	outstanding := outstandingOffers(meta, entries)
	outstanding = append(outstanding, outstandingAsks(meta, now)...)
	out.Count = len(outstanding)

	// Nothing waiting: the row closes, and there is no oldest question to name.
	// The title stays the conversation's own so that anything showing this
	// payload anyway — a worker from before the retraction — says something
	// true about the conversation rather than a count nobody asked for.
	if out.Count == 0 {
		out.Title = meta.Title
		return out, nil
	}

	out.Title = fmt.Sprintf("%d waiting", out.Count)
	if meta.Title != "" {
		out.Title += " in " + meta.Title
	}
	oldest := outstanding[0]
	for _, q := range outstanding[1:] {
		// Strictly earlier, so a tie keeps the one already standing: an
		// approval ask is a call that stopped mid-flight waiting on this
		// person, and it is named ahead of an offer raised at the same second.
		if q.at.Before(oldest.at) {
			oldest = q
		}
	}
	out.Prompt = oldest.prompt
	if oldest.isAsk {
		out.AskID = oldest.id
		out.Tool = oldest.tool
	} else {
		out.OfferID = oldest.id
	}
	return out, nil
}

// outstandingOffers reads the conversation's questions of the offer kind.
//
// An offer is outstanding while it stands unanswered: the log holds its choice
// entry and no entry answers it. Which offer that is comes from the log rather
// than from a counter too — the newest choice entry in it, plus the one the
// conversation's live pointer names when that is a different entry — and both
// are read because the two are written by different hands: an offer's entry
// lands in the log at the moment it is asked, while the pointer to it is
// written with the rest of what the turn measured, a little later. Reading the
// log alone would miss a question in the instant between the two; reading the
// pointer alone would miss it entirely when that second write failed.
//
// The two are the same entry in every conversation that was written normally,
// so a conversation contributes at most one offer question, and the superseded
// offers behind it — the earlier questions the same conversation stopped
// asking — are not counted: nothing can answer them any more, and a bell for a
// question nobody can answer is noise, not information.
func outstandingOffers(meta *store.Meta, entries []store.Entry) []question {
	if len(entries) == 0 {
		return nil
	}
	answered := make(map[string]bool, len(entries))
	for _, e := range entries {
		if e.AnswerTo != "" {
			answered[e.AnswerTo] = true
		}
	}
	var newest, live *store.Entry
	for i := range entries {
		e := &entries[i]
		if e.Role != store.RoleChoice || e.OfferID == "" {
			continue
		}
		newest = e
		if e.OfferID == meta.LiveOffer {
			live = e
		}
	}
	var out []question
	for _, e := range []*store.Entry{newest, live} {
		if e == nil || answered[e.OfferID] {
			continue
		}
		if len(out) > 0 && out[0].id == e.OfferID {
			continue // the usual case: the pointer and the newest entry agree
		}
		prompt := e.Prompt
		if prompt == "" {
			prompt = "An offer is waiting for your answer."
		}
		out = append(out, question{id: e.OfferID, prompt: prompt, at: e.TS})
	}
	return out
}

// outstandingAsks reads the conversation's questions of the approval kind: the
// gated calls stopped and waiting on a decision.
//
// The states are named by the package that writes them rather than repeated
// here as strings: a rename in approvals is then a build failure in this read
// instead of a count whose meaning changed while nobody was looking.
//
// approvals.StateRunning is the person having decided, the call gone off to
// run: the question is answered, so it does not count. Any other state counts,
// because approvals reads a state it does not recognise as still waiting, and a
// question still in the list is a question.
//
// An ask past its deadline is not outstanding either. Past it the decision
// route answers 410 and the sweep writes the ask off, so it is a question no
// answer reaches — and this read is where the expiry lands without anybody
// having to announce it: an expired ask simply stops being in the count, the
// next time anything asks for the count.
func outstandingAsks(meta *store.Meta, now time.Time) []question {
	var out []question
	for _, p := range meta.PendingActions {
		if p.ID == "" || p.State == approvals.StateRunning {
			continue
		}
		if !p.Expires.IsZero() && !now.Before(p.Expires) {
			continue
		}
		out = append(out, question{
			id:     p.ID,
			tool:   p.Tool,
			prompt: "`" + p.Tool + "` is waiting for your decision.",
			at:     p.Created,
			isAsk:  true,
		})
	}
	return out
}
