// The source event endpoint: POST /v1/sources/events, and the model turn an event
// can ask for.
//
// The protocol itself — the schema, the validation, what lands in the log — is
// internal/sources'; this file is the HTTP half of it: decode one event, hand it
// over with the subject the bearer token authenticated as, and turn what came back
// into a status. The endpoint answers 200 in both cases, with the same three fields,
// because from the source's side a choice and an outcome are both "the event arrived".

package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"orc.man/internal/model"
	"orc.man/internal/sources"
	"orc.man/internal/store"
	"orc.man/internal/transcript"
)

// maxEventBodyBytes caps the raw bytes read for one event. The largest body that can
// pass validation is an 8 KiB outcome or a 4 KiB prompt with eight buttons, and JSON
// turns one byte of text into six ("\u00XX"), so 64 KiB is past any event that could
// be accepted and short enough that a source cannot make this server buffer what it
// liked. Past it is 413 naming the limit, the same answer a message over its limit
// gets.
const maxEventBodyBytes = 64 << 10

// eventReply is what both kinds answer with: the conversation the session key led to,
// the offer the event is or closes, and the seq its entry landed on.
//
// The conversation id is in it because a source is told nothing else about the
// conversation it created — it named it with its own key — and because it is the id
// that appears in every later complaint. entry_seq is the store's seq of the entry
// this event appended, which is what lets a source point at the line it wrote.
type eventReply struct {
	ConversationID string `json:"conversation_id"`
	OfferID        string `json:"offer_id"`
	EntrySeq       int64  `json:"entry_seq"`
}

// handleSourceEvent takes one event from an authenticated source.
//
// Ownership is not checked here because it cannot be violated: the conversation is
// found by (subject, session), so the event lands in a conversation the presenting
// token owns or in a new one it owns, and no other token's session resolves for it.
// That is also why there is no conversation id in the body — a source that guessed
// one could not have reached anything with it.
//
// A replayed event_id gets 200 and the same figures the first post returned, with
// nothing appended. It is not an error, because the source is retrying something whose
// response it could not read, and the honest answer to "what did this event produce"
// is the answer it produced the first time.
func (s *Server) handleSourceEvent(w http.ResponseWriter, r *http.Request) {
	var ev sources.Event
	if err := decodeBody(w, r, &ev, maxEventBodyBytes); err != nil {
		if isOverLimit(err) {
			s.replyError(w, http.StatusRequestEntityTooLarge,
				fmt.Sprintf("source event: a body over %d KiB cannot be one event", maxEventBodyBytes/1024))
			return
		}
		s.replyError(w, http.StatusBadRequest, "source event: "+err.Error())
		return
	}

	// Post trims and validates, so the event a source sent and the one measured are
	// the same event.
	res, err := sources.Post(s.Store, sourceSubject(r), ev)
	if err != nil {
		s.replySourceEvent(w, res, err)
		return
	}

	// The turn an event asks for is started and left: the response says what the
	// event became whatever the model does with it, and a source waiting on a model
	// call is a source holding a connection open for minutes.
	if res.Reply {
		s.startSourceTurn(res.ConversationID, res)
	}

	// A quiet choice offer — one that waits on a person — goes to the push
	// notifier as soon as it is committed; a handoff to a channel, so this
	// response is not measured in push-service round trips. What goes over is
	// the conversation: the bell says how many questions wait there, and it
	// reads that off the log rather than being told. The exclusions each have
	// a face: a replay (Reused) is the same offer arriving twice, and it added
	// nothing to the count so it says nothing; an outcome closes an offer rather
	// than asking anything, and an answer (which never passes through here) is a
	// question already answered; and a `reply: true` event is traffic inside a
	// live model conversation — its ping, if the turn ends in a real ask_user
	// offer, comes from that offer, not from the event that started the
	// exchange.
	if !res.Reused && !res.Reply && res.Kind == sources.KindChoice {
		s.notifyQuestions(res.ConversationID)
	}

	if !res.Reused && sources.DeliverToLocalHost(ev.DeliverTo) {
		// Valid, and valid from beside the app; from anywhere else it is an answer
		// posted into the source's own machine and a question that never closes. The
		// one place that can notice is here, and a log line is the mildest thing
		// that says it.
		s.warnf("conversation %s: offer %s asks for answers to be delivered to %s, which reaches only the "+
			"machine the app itself runs on; a source elsewhere needs an address that means this one from there",
			res.ConversationID, res.OfferID, ev.DeliverTo)
	}

	s.replyJSON(w, http.StatusOK, eventReply{
		ConversationID: res.ConversationID,
		OfferID:        res.OfferID,
		EntrySeq:       res.EntrySeq,
	})
}

// replySourceEvent answers a refused event. The three refusals sources' own are this
// package's words about ids, so they go out as written: a field name the source can
// correct, an offer that is not in the conversation it named, and a conversation in a
// state that cannot take the event. Anything behind those is storage's, and storage
// says its errors may quote a path — those go to the log with replyStoreError, and
// the source gets the conversation id it can report.
func (s *Server) replySourceEvent(w http.ResponseWriter, res sources.Result, err error) {
	var fieldErr *sources.FieldError
	if errors.As(err, &fieldErr) {
		s.replyError(w, http.StatusBadRequest, "source event: "+err.Error())
		return
	}
	var conflict *sources.ConflictError
	if errors.As(err, &conflict) {
		s.replyError(w, http.StatusConflict, err.Error())
		return
	}
	// Two 404s, both of them "the conversation is there (or would be) and the thing you
	// are telling me about is not": an offer this conversation does not hold, and a
	// session key this source has never opened — which an outcome cannot create, since
	// there would be nothing in it to close (see sources.UnknownSessionError).
	if errors.Is(err, sources.ErrNoOffer) || errors.Is(err, sources.ErrNoSession) {
		s.replyError(w, http.StatusNotFound, err.Error())
		return
	}
	s.replyStoreError(w, "source event", res.ConversationID, err)
}

// startSourceTurn begins the model turn a `reply: true` event asked for and returns
// without waiting for it. The event has been stored by now, so the conversation holds
// the thing being answered whichever way the call goes; what the turn adds is a reply,
// and a source that asked for one got its response already.
func (s *Server) startSourceTurn(convID string, res sources.Result) {
	go s.runSourceTurn(convID, res)
}

// runSourceTurn answers an event the way a posted message is answered: the log
// projected, one call, and whatever the model said appended — text, or a new offer
// when the model asked the person a question of its own.
//
// The transcript is the log as stored, with one addition for an offer: the projection
// drops a live unanswered offer, because it is on the screen rather than in the
// history, so a turn asked for by that offer would be called with no mention of the
// thing it was asked about. The prompt therefore goes in as the turn being answered,
// exactly as a person's posted message does (see postMessage). An outcome needs no
// such help: by the time one can be posted its offer has been answered, so the
// projection already carries the offer, the pick and the outcome as closed round-trips.
//
// Nothing here can answer the source: the response went out before the call started.
// Every failure is therefore a log line naming the conversation — including a failed
// turn, which leaves the offer standing unanswered, which is what an unanswered offer
// already means to a person looking at it.
func (s *Server) runSourceTurn(convID string, res sources.Result) {
	if s.Model == nil {
		s.warnf("answer the event in conversation %s: no model client is configured, so nothing can answer", convID)
		return
	}

	// The same mark the person's postMessage takes: while this turn runs the
	// conversation cannot be deleted, and a delete that got there first refuses the
	// turn rather than letting it write into a conversation being removed. The event
	// itself already landed or failed under the store's lock; what is dropped here is
	// only the reply, for a conversation nobody will read again.
	if !s.holds.beginTurn(convID) {
		s.warnf("skip the model turn for the event in conversation %s: the conversation is being deleted", convID)
		return
	}
	defer s.holds.endTurn(convID)

	meta, err := s.Store.GetMeta(convID)
	if err != nil {
		s.warnf("read conversation %s to answer its event: %v", convID, err)
		return
	}
	entries, err := s.Store.Read(convID)
	if err != nil {
		s.warnf("read the log of conversation %s to answer its event: %v", convID, err)
		return
	}
	messages, err := transcript.Project(entries)
	if err != nil {
		s.warnf("project conversation %s for the event turn: %v", convID, err)
		return
	}
	if res.Kind == sources.KindChoice {
		messages = append(messages, transcript.Message{Role: store.RoleUser, Content: res.Prompt})
	}

	// The catalog check the person's turn makes at its start, on the same
	// background context this turn's model calls run on: a ticket command in
	// an event turn is checked against a catalog at least as fresh as the one
	// the last person-facing turn used.
	s.refreshTickets(context.Background())

	// No request context: this call outlives the request that started it by design,
	// and the configured model timeout is what bounds it.
	reply, err := s.Model.Complete(context.Background(), model.Request{
		Model:        meta.Model,
		Conversation: convID,
		Messages:     messages,
	})
	if err != nil {
		s.warnf("model turn for the event in conversation %s: %v", convID, err)
		return
	}

	// The same timer round the person's turn runs: this turn was made with
	// the same tools declared, and a set_timer here is the same exchange with
	// the same answer-back and the same log entries — a source conversation's
	// timer events are in its log the way the person's are, projected and
	// compaction-readable alike. Here the turn's own entry (the event or its
	// prompt) is already stored, so the buffered entries land straight before
	// the reply. The context is the background one this turn runs on by
	// design — the configured model timeout bounds each call.
	tl := &timerRounds{}
	// A source turn has no person watching a connection: onAsk is nil, and
	// the recorded ask reaches its person through the bell and the meta.
	reply, err = s.resolveToolCalls(context.Background(), convID, meta.DeviceZone, tl, messages, reply,
		func(ctx context.Context, msgs []transcript.Message) (*model.Reply, error) {
			return s.Model.Complete(ctx, model.Request{Model: meta.Model, Conversation: convID, Messages: msgs})
		}, nil)
	if err != nil {
		s.warnf("model turn for the event in conversation %s after a timer call: %v", convID, err)
		return
	}
	if err := tl.flush(s.Store, convID); err != nil {
		s.warnf("store the timer events of conversation %s: %v", convID, err)
	}

	turn, isOffer, err := s.appendTurn(convID, reply)
	if err != nil {
		s.warnf("store the model's reply to the event in conversation %s: %v", convID, err)
		return
	}

	if err := s.Store.UpdateMeta(convID, func(m *store.Meta) error {
		m.LastPromptTokens = reply.PromptTokens
		// An offer the model asked for takes the screen from the one that provoked
		// it, which is the same move a second source offer makes. The superseded
		// record is not written here: that marker is about delivering an answer back
		// to a source, and a question the application asked itself has no source to
		// deliver to.
		if isOffer {
			m.LiveOffer = turn.OfferID
		}
		return nil
	}); err != nil {
		s.warnf("record last_prompt_tokens on conversation %s: %v", convID, err)
	}

	if reply.PromptTokens > reply.Budget.Working {
		s.warnf("conversation %s: last call reported %d prompt tokens, over the %d-token working window for model %s "+
			"(n_ctx %d): ticket conversation-compaction-e421c72c is what shortens it; nothing here does",
			convID, reply.PromptTokens, reply.Budget.Working, reply.Budget.Model, reply.Budget.NCtx)
	}
}
