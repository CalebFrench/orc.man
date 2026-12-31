// Answering an offer: POST /v1/conversations/{id}/answers.
//
// The person's side of the source protocol. It lives here rather than in
// internal/sources because it is the person talking, not a source — no token;
// like the rest of /v1/conversations/* it carries the orcman_session cookie a
// login handed out, and demands `X-Requested-With: fetch` on its POST (see
// login.go) — and because the offer it answers may have been asked by
// either: the model's own ask_user tool puts offers on the same screen as a source's.
//
// What lands is a user entry whose answer_to is the offer's id, whose option_id is the
// button pressed, and whose content is that button's name and nothing else — which is
// what the projection turns into the result of the ask_user round-trip.

package server

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"orc.man/internal/delivery"
	"orc.man/internal/store"
)

// answerRequest is the whole body: which offer, which option of it. The name of the
// option is not accepted from here — it is read off the offer, so a client cannot put
// words in the mouth of a button that never had them.
type answerRequest struct {
	OfferID  string `json:"offer_id"`
	OptionID string `json:"option_id"`
}

// answerReply is the entry the answer became, with the envelope the store stamped.
type answerReply struct {
	Entry store.Entry `json:"entry"`
}

// handleAnswer records the person's choice.
//
// # What is refused, and with what
//
// An offer_id the conversation does not hold is 404: the conversation is there and the
// thing being answered is not. An option_id the offer never offered is 400, because
// that is a body the client got wrong about something that does exist — and storage
// would have stored it happily, since it enforces the envelope and one answer per
// offer and nothing about an answer matching what was offered. Deciding whether an
// answer matches its offer is the caller's job, and this is the caller.
//
// 409 is the state of the conversation refusing the answer, and the reason says which:
// an offer already answered (the first answer wins, and a second one is a person
// clicking twice or two tabs open), or an offer that is no longer the live one, which
// is a screen that moved under them.
//
// The uniqueness itself is the store's to enforce: Append refuses a second answer to
// one offer with ErrAlreadyAnswered, under the conversation's lock, so the check below
// is only there to say the reason in words rather than to be the lock. An answer that
// slips between the read and the append is still refused — with the store's error
// mapped to the same 409.
func (s *Server) handleAnswer(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	var body answerRequest
	if err := decodeBody(w, r, &body, maxEnvelopeBytes); err != nil {
		s.replyError(w, http.StatusBadRequest, "answer: "+err.Error())
		return
	}
	offerID := strings.TrimSpace(body.OfferID)
	if offerID == "" {
		s.replyError(w, http.StatusBadRequest, "answer: offer_id is required")
		return
	}
	optionID := strings.TrimSpace(body.OptionID)
	if optionID == "" {
		s.replyError(w, http.StatusBadRequest, "answer: option_id is required")
		return
	}

	meta, err := s.Store.GetMeta(id)
	if err != nil {
		s.replyStoreError(w, "answer in conversation", id, err)
		return
	}
	entries, err := s.Store.Read(id)
	if err != nil {
		s.replyStoreError(w, "answer in conversation", id, err)
		return
	}

	var offer *store.Entry
	for i, e := range entries {
		if e.Role == store.RoleChoice && e.OfferID == offerID {
			offer = &entries[i]
			break
		}
	}
	if offer == nil {
		s.replyError(w, http.StatusNotFound,
			fmt.Sprintf("no offer %s in conversation %s", offerID, id))
		return
	}

	for _, e := range entries {
		if e.AnswerTo == offerID {
			s.replyError(w, http.StatusConflict,
				fmt.Sprintf("offer %s is already answered; the first answer is the one that stands", offerID))
			return
		}
	}

	if meta.LiveOffer != offerID {
		s.replyError(w, http.StatusConflict,
			fmt.Sprintf("offer %s is not the live offer of conversation %s: a newer offer replaced it",
				offerID, id))
		return
	}

	var option *store.Option
	for i, o := range offer.Options {
		if o.ID == optionID {
			option = &offer.Options[i]
			break
		}
	}
	if option == nil {
		s.replyError(w, http.StatusBadRequest,
			fmt.Sprintf("option_id %q is not one of offer %s's options", optionID, offerID))
		return
	}

	entry, err := s.Store.Append(id, store.Entry{
		Role:     store.RoleUser,
		Author:   store.AuthorApp,
		AnswerTo: offerID,
		OptionID: option.ID,
		Content:  option.Name,
	})
	if err != nil {
		if errors.Is(err, store.ErrAlreadyAnswered) {
			// Someone else's answer won the race for this offer. Same reason, same
			// status as the check above: the state of the conversation is what
			// refused, not anything about the body.
			s.replyError(w, http.StatusConflict,
				fmt.Sprintf("offer %s is already answered; the first answer is the one that stands", offerID))
			return
		}
		s.replyStoreError(w, "answer in conversation", id, err)
		return
	}

	// Handing the answer to the notifier, which is one record in meta.deliveries:
	// pending, stamped with the answer. This write is the whole of the handoff —
	// the sending happens on internal/delivery's ticker, so an endpoint that hangs
	// for ten seconds makes the source wait and never the person clicking the
	// button. An offer with no deliver_to was asked by the model's own tool, and
	// there is nowhere to send its answer: no record, nothing pending.
	if offer.DeliverTo != "" {
		if err := s.Store.UpdateMeta(id, func(m *store.Meta) error {
			if m.Deliveries == nil {
				m.Deliveries = make(map[string]store.Delivery)
			}
			// Set, not set-if-absent: one offer is answered once, so a record for
			// this id can only be a stale one, and the answer that stands is the
			// answer to deliver.
			m.Deliveries[offerID] = store.Delivery{
				Status:    delivery.StatusPending,
				UpdatedAt: entry.TS,
			}
			return nil
		}); err != nil {
			// The answer stands in the log and the person got their 201; what
			// failed is the record that would carry it out, which never became a
			// delivery anyone could retry. It is a line for the log and nothing
			// for the conversation: a source that never hears back is an
			// operator's incident, not a line of the person's history.
			s.warnf("record the delivery of offer %s in conversation %s: %v", offerID, id, err)
		}
	}

	// The answer is an answer, so this conversation has one question fewer and
	// its row says so — which is the only way a phone learns: an answer closes
	// a bell rather than ringing one, and a conversation whose last question
	// this was gets its row taken away. A handoff, so the click is not measured
	// in push-service round trips, and a recompute, so an answer that arrives
	// twice answers once.
	s.notifyQuestions(id)

	s.replyJSON(w, http.StatusCreated, answerReply{Entry: entry})
}
