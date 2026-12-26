package server

import (
	"context"

	"orc.man/internal/compact"
	"orc.man/internal/model"
	"orc.man/internal/store"
	"orc.man/internal/transcript"
)

// The two calls a turn makes when a conversation has outgrown itself. They sit here
// rather than in postMessage because postMessage is already the story of a turn, and
// compaction is the part of it that is about the conversation's length rather than about
// the message: one trigger runs after a reply has been appended, the other answers a call
// the model refused, and both of them end in the same sentence — carry this conversation
// on to a new one, and say so on the log.
//
// The arithmetic of when is not here: Compactor.Due owns the threshold and the window it
// is measured against, because 0.8 of a working window and the fallback to the router's
// n_ctx belong next to the handoff they exist to make room for.

// compactConversation carries conversation on to a new one and returns the new
// conversation's id, or "" when nothing was created.
//
// Every failure ends the same way: one line naming the conversation and what stopped it,
// and an empty answer for the caller to fall back on. A turn is not a compaction's
// customer. The reply already appended is not taken back because the handoff failed, and
// a message whose retry could not be prepared is answered with the refusal it got — the
// compaction being unavailable is a worse and less true reason than the one the router
// gave.
//
// A refusal is a plain log line, not an error to the caller, and the two refusals
// internal/compact makes read differently in it: a live offer names the offer, because
// the outstanding answer is the reason a handoff has to wait, and an existing child names
// that child, because it is what the caller wanted anyway.
func (s *Server) compactConversation(ctx context.Context, id string, reason compact.Reason) string {
	if s.Compact == nil {
		return ""
	}
	res, err := s.Compact.Compact(ctx, id, reason)
	if err != nil {
		s.warnf("conversation %s: not compacted (%s): %v", id, reason, err)
		return ""
	}
	// The one line that says a conversation ended and another began, with the numbers
	// that show what it cost and what it saved: the prompt the handoff replaced, and the
	// handoff's own length. Both come from the compaction call's usage rather than from an
	// estimate, so the line can be believed about a conversation nobody is looking at.
	s.warnf("conversation %s: compacted into %s (%s; %d prompt tokens replaced by a %d-token handoff by %s)",
		res.From, res.To, reason, res.Handoff.PromptTokens, res.Handoff.Tokens, res.Handoff.Method)
	return res.To
}

// compactAndRetry answers a call the model refused as too long for its context: compact
// once, then ask the new conversation the same question once. It returns the reply, the
// conversation that answered, the messages that reply was asked with, and whether either
// happened.
//
// The messages come back with the reply because the caller's turn is not over when the
// reply is: a reply that called a timer tool gets its results fed back, and that
// continuation has to be built on the transcript this reply actually saw — the handoff
// plus the posted message — not on the caller's copy, which is the pre-compaction history
// that overflowed in the first place. Continuing from that stale copy would ship the
// transcript the router just refused to the new conversation, arm the timers twice over,
// and overflow again on the way.
//
// The retry's history is the new conversation's own projection — the handoff and nothing
// else — plus the message that was being posted. That is the point of the cut-over: the
// retry is not handed a shortened copy of what the first call sent, trimmed by a guess
// about which turns mattered. It is handed what the compacting model wrote, which is the
// part of the history it judged worth carrying.
//
// ok is false when there is no retry to report — the cut-over was refused, the new
// conversation could not be read, or the second call failed — and each of those is on the
// log. What the caller keeps in that case is the error it came with: the overflow refusal
// the router actually gave, which is a truer reason to answer a person with than
// "compaction did not work".
//
// One attempt either way. A handoff whose own prompt is refused says the model's window
// is smaller than the shortest summary of this conversation, which is a fact about the
// window and not something a second round of the same call resolves.
func (s *Server) compactAndRetry(ctx context.Context, id, modelID, content string) (*model.Reply, string, []transcript.Message, bool) {
	next := s.compactConversation(ctx, id, compact.ReasonOverflow)
	if next == "" {
		return nil, "", nil, false
	}
	handoff, err := s.project(next)
	if err != nil {
		// A conversation of one assistant entry written by this package from a string
		// cannot fail to project on the strength of its own contents, so this is the
		// store talking about the file it just wrote.
		s.warnf("conversation %s: retry after compaction into %s: %v", id, next, err)
		return nil, "", nil, false
	}
	messages := append(handoff, transcript.Message{Role: store.RoleUser, Content: content})
	reply, err := s.Model.Complete(ctx, model.Request{
		Model:        modelID,
		Conversation: next,
		Messages:     messages,
	})
	if err != nil {
		s.warnf("conversation %s: the retry after compaction into %s failed: %v", id, next, err)
		return nil, "", nil, false
	}
	return reply, next, messages, true
}

// project is the transcript of a conversation as stored: every entry it holds, projected
// in order, with nothing appended. A turn's own message is the caller's to add.
func (s *Server) project(id string) ([]transcript.Message, error) {
	entries, err := s.Store.Read(id)
	if err != nil {
		return nil, err
	}
	return transcript.Project(entries)
}
