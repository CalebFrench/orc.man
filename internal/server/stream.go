// This file is the streamed half of POST /v1/conversations/{id}/messages — the
// whole of the ndjson framing, and the turn that writes through it.
//
// A post whose body says "stream": true answers application/x-ndjson instead of
// application/json: zero or more {"delta": "..."} lines as the model produces
// them, then exactly one terminal line and the body is over. The terminal line
// is one of three, and only ever one:
//
//	{"entry": {...}}  the assistant said something — the persisted entry
//	{"offer":  {...}}  the assistant asked instead — the persisted choice entry
//	{"error":  "..."}  the router failed mid-stream
//
// There is no fourth terminal kind and no trailing line after it; a client
// that reads a terminal line knows the turn is over without waiting for the
// connection.
//
// Before the terminal line, beside the {"delta": ...} lines, the stream can
// also carry {"pending_ask": {...}} lines: one for each ask the approval gate
// records as the turn runs, so a person watching a reply learns of the
// decision that just started waiting without a refresh. They are not terminal
// and not entries — the same PendingAction a GET hands out in
// meta.pending_actions, delivered the moment the gate writes it. The page
// served alongside this binary knows the line and merges it into the pending
// panel (web/app.js, addPendingAsk); the page and the server ship as one,
// which is why adding a line kind here is not a compatibility event. The
// framing lives in this file, in ndjson, and the tests read and write expected
// lines through the same helper — a delta line the endpoint writes and a delta
// line the test expects are produced by one encoder over one struct, which is
// the only way "the client and server cannot drift" is a fact rather than an
// intention.
//
// # What one streamed turn appends, and when
//
// Two entries, same as the waited turn: the person's message and the model's
// turn. When they land is what streaming changes, and the rule is one sentence:
// nothing is appended that the person cannot be told about yet.
//
//   - The person's message is appended at the first delta, in the same breath
//     as the response head goes out: before either, nothing has been written
//     and a refusal is the same JSON 400/404/500 an unstreamed post returns;
//     after the first byte of the head, the response can no longer say "no" in
//     JSON, so the message has to be in the log for the deltas to be answering
//     it.
//   - The assistant's entry — or the offer — is appended by streamTurn itself,
//     once, at the end, immediately before the terminal line is written. Not
//     when the model's [DONE] arrived and not when the connection closed: this
//     one function, on this one path, is what appends, so a turn cannot be
//     appended twice and cannot be appended at all on the paths that end in a
//     plain JSON refusal.
//
// # What a stream that does not finish leaves
//
// A client that hangs up cancels its request context, which cancels the upstream
// call; the partial text already streamed is stored as one assistant entry with
// incomplete: true, so the next projection shows the model a reply it really
// started rather than nothing. A router that dies mid-stream leaves the same
// entry and ends the body with the error line. An empty partial is never
// written, because the first delta is what commits the turn: a stream that
// failed before its first byte appended nothing at all — and storePartial
// enforces that rather than trusting its callers.
//
// A cancellation that arrives only after the stream said its last word is not
// a stream that did not finish: a person who closes the tab as the reply
// visibly completes still watched a whole turn. The disconnect branch therefore
// fires only when the model call actually failed; a call that returned cleanly
// is appended whole, offer included, and the terminal line that cannot reach
// the dead connection is all the failure left behind.
//
// The entry says what it holds and nothing more. internal/transcript reads an
// incomplete assistant entry as ordinary assistant text, so the next turn sees
// the half-sentence that reached the person; whether to finish it, repeat it or
// apologise is the model's read of its own half-sentence, not something this
// server prescribes.

package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"orc.man/internal/model"
	"orc.man/internal/store"
	"orc.man/internal/transcript"
)

// contentTypeNDJSON is the content type of a streamed answer: newline-delimited
// JSON, one value per line, the format the front end's fetch reads a delta at a
// time from. It says so in the head rather than letting a client guess the
// framing from a Content-Type of application/json and a body that is not one
// JSON document.
const contentTypeNDJSON = "application/x-ndjson"

// streamDelta is one {"delta": "..."} line. The field is named delta because a
// client branches on the key, and a delta is exactly the chunk's content string
// — internal/model hands text through untouched, so the concatenation of every
// line is exactly what the model said.
type streamDelta struct {
	Delta string `json:"delta"`
}

// streamPendingAsk is one {"pending_ask": {...}} line: the gate's freshly
// recorded action, carried whole — id, tool, arguments, ref, deadline — the
// same store.PendingAction the conversation's meta holds and the decision
// route answers to, so the client that reads this line reads exactly what a
// refresh would have handed it, only now rather than at the next poll.
type streamPendingAsk struct {
	PendingAsk store.PendingAction `json:"pending_ask"`
}

// ndjson is the framing of a streamed answer: one JSON value per line, flushed
// as written, encoded the way every /v1 body is (EscapeHTML false, so a reply
// holding "<b>" arrives byte for byte and not as \u003cb — the stored text is
// what the person reads).
//
// It is a value, not a response writer: the handler holds one, and a test
// building expected lines holds one over a bytes.Buffer. That is the single
// place the framing exists — line breaks, encoding, and the flush that makes a
// delta observable while the next one is still being generated.
type ndjson struct {
	enc     *json.Encoder
	flusher http.Flusher
}

// newNDJSON frames writes to w and flushes through fl.
func newNDJSON(w io.Writer, fl http.Flusher) *ndjson {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return &ndjson{enc: enc, flusher: fl}
}

// write encodes v as one line and flushes it. The flush is the point: a delta
// the kernel holds until the body closes is a delta the person never sees
// streaming, and "flush after every line" is the kind of thing that cannot be
// noticed by reading a final body — so TestEachStreamedLineReachesTheClientBeforeTheNext
// arranges for a fake that will not write the second delta until the first has
// been read, and the flush is what lets the test pass at all.
func (n *ndjson) write(v any) error {
	if err := n.enc.Encode(v); err != nil {
		return err
	}
	n.flusher.Flush()
	return nil
}

// readNDJSON splits a written stream back into its lines, each still encoded,
// the way a client reads it. Tests of a recorded response go through this so the
// lines they assert on are separated by the same framing the handler joined; a
// test reading a live connection one line at a time decodes each line into the
// same streamDelta and messageReply types, which is the other half of the
// one-framing guarantee.
func readNDJSON(r io.Reader) ([]json.RawMessage, error) {
	var out []json.RawMessage
	dec := json.NewDecoder(r)
	for {
		var line json.RawMessage
		if err := dec.Decode(&line); err != nil {
			if errors.Is(err, io.EOF) {
				return out, nil
			}
			return out, err
		}
		out = append(out, line)
	}
}

// turnStream is one streamed answer in progress: what has gone out, what was
// said, and the store failure (if any) that stopped it before it started.
// model.Stream calls delta per content delta; everything else is streamTurn's.
type turnStream struct {
	w      http.ResponseWriter
	fr     *ndjson
	store  *store.Store
	id     string
	author string

	// pending is the person's message: it goes into the log at the commit,
	// which is why turnStream holds it rather than the closure — the append
	// happens inside the first delta, where the response head goes out too.
	pending string

	// timers is the turn's buffered timer entries (see timerRounds): the
	// person's message must precede them, so they go in at the commit, right
	// behind it, and whatever a later round records lands at the final flush
	// before the assistant's entry.
	timers *timerRounds
	// warnf is the server's log line, for the one failure the commit absorbs
	// rather than turning into a refusal.
	warnf func(format string, v ...any)

	// committed says the head went out and the person's message is in the log.
	committed bool
	// commitErr holds the store refusal that stopped the stream before the
	// head, so the handler can answer it as JSON: nothing had gone out, so the
	// person can still get an honest 404.
	commitErr error
	// text is every delta that reached the connection, in order: what a
	// partial entry holds, and what the terminal entry would equal.
	text strings.Builder
}

// commit puts the person's message in the log — and, behind it, the timer
// entries the turn's rounds have recorded so far — and the response head on
// the wire, together, once. Together is the point: before them a refusal can
// still be an honest JSON 400/404/502, after them the response can only speak
// ndjson, so one cannot go out without the other.
//
// The first delta calls it; streamTurn also calls it before a terminal line,
// because a turn can stream zero deltas and still be a real turn — one that
// asks a question is the usual case, and its offer needs the person's message
// under it just as an answer does.
//
// A timer-entry failure does not poison the commit the way the message's own
// append does: the message is in, the head can honestly go out, and the
// entries stay buffered for streamTurn's final flush to retry. Losing them is
// the armed-and-unlogged failure the timers file already accepts — one loud
// line, and a stream that stops over it would retract a head that is already
// true.
func (st *turnStream) commit() error {
	if st.commitErr != nil {
		return st.commitErr
	}
	if st.committed {
		return nil
	}
	if _, err := st.store.Append(st.id, store.Entry{
		Role:    store.RoleUser,
		Author:  st.author,
		Content: st.pending,
	}); err != nil {
		st.commitErr = err
		return err
	}
	if err := st.timers.flush(st.store, st.id); err != nil {
		st.warnf("store the timer events of conversation %s at the stream commit: %v", st.id, err)
	}
	st.w.Header().Set("Content-Type", contentTypeNDJSON)
	st.w.WriteHeader(http.StatusOK)
	st.committed = true
	return nil
}

// delta runs per content delta, on the handler's goroutine, from model.Stream.
// Committing is part of it, so a connection that shows a delta has a turn
// behind it and a connection that shows nothing has a normal JSON refusal
// behind it. A store refusal and a failed write both abort the stream —
// model.Stream returns either error to streamTurn unchanged.
func (st *turnStream) delta(text string) error {
	if err := st.commit(); err != nil {
		return err
	}
	if err := st.fr.write(streamDelta{Delta: text}); err != nil {
		return err
	}
	st.text.WriteString(text)
	return nil
}

// streamTurn answers a streamed post: the model call, the deltas, and exactly
// one terminal line. messages is the projected history with this message
// already on it, exactly as the waited path builds it; author is whoever the
// authenticating handler decided appended the message.
//
// Every path out of here either wrote nothing (and answered plain JSON through
// w) or wrote delta lines (and any pending-ask lines the gate produced) and
// one terminal line. The two appends a turn makes —
// the person's, at the first delta, and the model's, at the end — are the only
// appends, and no path reaches either twice.
func (s *Server) streamTurn(w http.ResponseWriter, r *http.Request, author, id string, meta *store.Meta, messages []transcript.Message, content string) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		// Nothing in this server's own wiring can cause this — net/http and
		// httptest both flush — but a writer that cannot flush cannot stream,
		// and saying so in JSON beats streaming into a buffer nobody reads.
		s.warnf("stream message to conversation %s: the response writer cannot flush", id)
		s.replyError(w, http.StatusInternalServerError, "post message to conversation "+id+": this server cannot stream")
		return
	}

	tl := &timerRounds{}
	st := &turnStream{w: w, fr: newNDJSON(w, flusher), store: s.Store, id: id, author: author,
		pending: content, timers: tl, warnf: s.warnf}
	reply, err := s.Model.Stream(r.Context(), model.Request{
		// The same request the waited path sends — see postMessage for why a
		// conversation's own model name travels with it.
		Model:        meta.Model,
		Conversation: id,
		Messages:     messages,
	}, st.delta)

	// The same timer round the waited path runs, and it fits this frame
	// exactly: a continuation is another model call whose deltas flow through
	// st.delta, so the person's message commits at the continuation's first
	// delta (or at the commit below, for a round that ends in another
	// tool-call reply), and every failure a continuation can return — commit
	// refusal, hung-up caller, upstream failure before or after the head — is
	// a shape the switch below already answers. The commit inside the
	// continuation is not optional: it is what keeps "a connection that shows
	// a delta has a turn behind it" true of the second round's deltas too.
	// The gate's cue, mid-turn: a newly recorded ask goes out on this very
	// connection as a pending_ask line, committed first for exactly the
	// reason a delta commits — a line the person can see means a turn behind
	// it, and a commit that fails leaves the response still able to say no in
	// JSON. The ask is in the conversation's meta whatever this write does; a
	// connection that never learns still leaves the meta read to tell it, and
	// a dead write says so on the log rather than ending a working turn.
	onAsk := func(a store.PendingAction) {
		if err := st.commit(); err != nil {
			return
		}
		if err := st.fr.write(streamPendingAsk{PendingAsk: a}); err != nil {
			s.warnf("write the pending-ask line for conversation %s: %v", id, err)
		}
	}
	if err == nil {
		reply, err = s.resolveToolCalls(r.Context(), id, meta.DeviceZone, tl, messages, reply,
			func(ctx context.Context, msgs []transcript.Message) (*model.Reply, error) {
				if cerr := st.commit(); cerr != nil {
					return nil, cerr
				}
				return s.Model.Stream(ctx, model.Request{Model: meta.Model, Conversation: id, Messages: msgs}, st.delta)
			}, onAsk)
	}

	switch {
	case err != nil && st.commitErr != nil:
		// The store refused the person's message as the stream was starting:
		// no head went out, so this is the plain JSON rejection an unstreamed
		// post gives, and the retry is honest.
		s.replyStoreError(w, "post message to conversation", id, st.commitErr)
		return

	case err != nil && r.Context().Err() != nil:
		// The person hung up, and the hang-up is why the call ended. The
		// err != nil belongs in this case: a client that closes the tab in
		// the moment between the stream's last chunk and this check has
		// still watched a whole turn, and it is stored whole — relabelling
		// a completed reply incomplete would make the next model doubt a
		// sentence the person read to its end, and an ask_user finishing
		// mid-stream would lose its question with no offer in the log at
		// all. A clean return falls through to the append below; the only
		// thing a dead connection costs it is the terminal line's failed
		// write, which that code logs.
		//
		// The upstream call is cancelled (its context is derived from this
		// one, which is what stopped it); what streamed is stored as one
		// incomplete assistant entry so the next projection sees the reply
		// the model really started. Nothing to answer: there is no one left
		// to answer. A stream that never committed appended nothing and
		// needs no line either — the caller is gone before the turn began.
		if st.committed {
			if st.text.Len() > 0 {
				s.storePartial(id, st.text.String())
				s.warnf("stream message to conversation %s: the caller hung up; the partial reply was stored as incomplete", id)
			} else {
				// The head went out and the very first delta's write failed:
				// there is no half-sentence to store, and saying one was
				// stored would be a line the log cannot stand behind.
				s.warnf("stream message to conversation %s: the caller hung up as the stream began; there was no partial to store", id)
			}
		}
		return

	case err != nil:
		if !st.committed {
			// Nothing had streamed when the router failed: same 502 (or 413
			// for the overflow) the waited path gives, nothing appended.
			s.replyUpstream(w, id, err)
			return
		}
		// Mid-stream failure. The body has already promised JSON-per-line, so
		// the failure is one more line in that framing, and the text that did
		// reach the person is stored as incomplete — the turn happened as far
		// as it got, and the next projection reads it.
		s.warnf("stream model call for conversation %s: %v", id, err)
		if werr := st.fr.write(upstreamErrorBody(id, err)); werr != nil {
			s.warnf("write the stream error line for conversation %s: %v", id, werr)
		}
		s.storePartial(id, st.text.String())
		return
	}

	// The stream ended the way a stream ends. A turn that streamed no text —
	// the asking kind — never met its commit point at a first delta, so it
	// meets one here: the message and the head, now or not at all, before the
	// terminal line can stand on them.
	if err := st.commit(); err != nil {
		s.replyStoreError(w, "post message to conversation", id, err)
		return
	}

	// The rounds that ran after the commit recorded their entries into tl
	// behind the ones the commit already wrote; this catches the rest, in
	// order, before the assistant's entry can sit under them. A refusal here
	// is the armed-and-unlogged failure the timers file accepts — the head
	// went out and the person is watching; the turn finishes and this line is
	// what says a bell rang unheard-of by the log.
	if err := tl.flush(s.Store, id); err != nil {
		s.warnf("store the timer events of conversation %s: %v", id, err)
	}

	// The turn goes in here, once, by this code and no other — the same
	// appendTurn the waited path calls, so an ask_user made mid-stream is an
	// offer made the same way as one made at the end of a waited call.
	turn, isOffer, err := s.appendTurn(id, reply)
	if err != nil {
		// The deltas went out and the turn did not land: the error line is
		// all that is left to say, and the log has the store's words.
		s.warnf("store the reply in conversation %s: %v", id, err)
		if werr := st.fr.write(errorBody{
			Error: "store the reply in conversation " + id + ": internal error",
		}); werr != nil {
			s.warnf("write the stream error line for conversation %s: %v", id, werr)
		}
		return
	}

	s.noteTurn(id, reply, turn, isOffer)

	// Conversation names where the entry above actually landed: a stream writes to the
	// conversation it was posted to, and carries no compacted_into — the window trigger
	// lives on the waited path (see postMessage), so a streamed turn never reports a
	// cut-over, and an over-long one is answered when it refuses.
	out := messageReply{LastPromptTokens: reply.PromptTokens, Conversation: id}
	if isOffer {
		out.Offer = &turn
	} else {
		out.Entry = &turn
	}
	if err := st.fr.write(out); err != nil {
		// The turn is stored; the person's own connection failed at the last
		// line. GET /v1/conversations/{id} holds it — say so on the log.
		s.warnf("write the terminal line for conversation %s: %v", id, err)
	}
}

// storePartial stores what a stream that did not finish said: one assistant
// entry, incomplete, holding exactly the deltas that reached the connection.
// The failure is the caller's to log against its own action; this is the one
// shape the half-turn takes and the only place that shape is written.
//
// The empty guard is the file's "an empty partial is never written" made
// code: the first delta is what commits the turn, so an empty text here means
// the commit went out and that first write failed before anything was said.
// An empty incomplete entry would tell the next projection the assistant said
// something when it said nothing.
func (s *Server) storePartial(id, text string) {
	if text == "" {
		return
	}
	if _, err := s.Store.Append(id, store.Entry{
		Role:       store.RoleAssistant,
		Author:     store.AuthorApp,
		Content:    text,
		Incomplete: true,
	}); err != nil {
		s.warnf("store the partial reply in conversation %s: %v", id, err)
	}
}

// noteTurn records what the turn measured and which offer it left live, the
// meta write both paths make. A failed meta write does not fail the turn — see
// the long comment at the same place in postMessage.
//
// The working-window line is for a server with no compaction wired: without it a
// conversation that grows past its window is silent until the router refuses it.
// With compaction wired the line would be a contradiction on the turn that
// triggers a cut-over, which is the same event said properly — postMessage's
// trigger, and internal/compact's log naming both conversations and both numbers.
func (s *Server) noteTurn(id string, reply *model.Reply, turn store.Entry, isOffer bool) {
	if err := s.Store.UpdateMeta(id, func(m *store.Meta) error {
		m.LastPromptTokens = reply.PromptTokens
		if isOffer {
			m.LiveOffer = turn.OfferID
		}
		return nil
	}); err != nil {
		s.warnf("record last_prompt_tokens on conversation %s: %v", id, err)
	}
	if s.Compact == nil && reply.PromptTokens > reply.Budget.Working {
		s.warnf("conversation %s: last call reported %d prompt tokens, over the %d-token working window for model %s "+
			"(n_ctx %d): ticket conversation-compaction-e421c72c is what shortens it; this server has no compaction wired",
			id, reply.PromptTokens, reply.Budget.Working, reply.Budget.Model, reply.Budget.NCtx)
	}
}
