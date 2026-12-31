// The ticket tools: orc.ai commands the server runs on the model's behalf.
//
// The turn runs its server-side tools in one loop — timers.go's
// resolveToolCalls — and a ticket call joins it as a second kind beside the
// timer tools, not as a second loop: the offer outranks both kinds, results
// are fed back the same way, the round cap is shared, and a reply that mixes
// kinds runs the whole mixed batch or none of it. What differs is only who
// runs a name and what its result is stored as; that difference is the
// TicketRunner interface, and internal/orcai is its only implementation.
package server

import (
	"context"
	"strings"

	"orc.man/internal/approvals"
	"orc.man/internal/model"
	"orc.man/internal/store"
	"orc.man/internal/transcript"
)

// TicketRunner is the half of the orc.ai operator endpoint the turn needs: a
// set of named commands it may run and a way to run one. *orcai.Client
// satisfies it; a test brings its own. The server deliberately knows nothing
// more — not the wire, not the guardrail rules, not what a result means — so
// the conversation layer stays testable without an endpoint and the endpoint
// layer stays testable without a conversation.
//
// The turn's entry points pair two calls of this interface: RefreshIfStale at
// the turn's start (refreshTickets below), and Call inside resolveToolCalls
// when a reply names one of the commands. Between them plus one wiring line
// at startup, that is the whole of the ticket life of a conversation.
type TicketRunner interface {
	// IsTicketTool reports whether a tool-call name is one of the endpoint's
	// commands. It is the dispatch question the loop asks beside
	// model.IsTimerTool, and it must answer only for commands actually
	// offered: a name offered but refused here would look to the loop like a
	// function the server does not offer.
	IsTicketTool(name string) bool

	// Call runs one command with the model's argument JSON and returns the
	// prose the turn reads back — the rendered result, the guardrail's
	// refusal naming the real choices, or orc.ai's own reason. Never an
	// error, because a failed ticket call is a tool result the model answers
	// with, not a turn to fail; and never a retry, because a write that
	// failed may have landed and the person hears about the one attempt.
	Call(ctx context.Context, name, arguments string) string

	// RefreshIfStale re-reads the endpoint's command list and its project and
	// agent catalog when they have aged out; a turn start calls it and pays at
	// most once per freshness window. Failures keep the old catalog standing
	// and are the implementation's to log, never the turn's to fail on.
	RefreshIfStale(ctx context.Context)

	// ToolAnnotations reports the MCP hints the endpoint listed beside a name,
	// and whether it listed the name at all. The approval gate reads it for the
	// one direction hints are allowed to move it: tightening. A runner with
	// nothing to say returns the zero Annotations and false.
	ToolAnnotations(name string) (approvals.Annotations, bool)
}

// refreshTickets gives the ticket wiring its once-per-window catalog check at
// a turn's start and does nothing at all when there is no wiring. Every turn
// entry point calls it on its own context before the model is asked: a turn
// that goes on to call a ticket tool then checks project and agent names
// against a catalog read minutes ago rather than at process start, and a turn
// that calls none paid a timestamp subtraction.
func (s *Server) refreshTickets(ctx context.Context) {
	if s.Tickets != nil {
		s.Tickets.RefreshIfStale(ctx)
	}
}

// runsTicketCall reports whether a call naming this function is one the server
// would run as a ticket command — true only with wiring in place, because
// without it a call naming a ticket command names a function that was never
// offered, and the turn answers that with the fact rather than silently.
func (s *Server) runsTicketCall(name string) bool {
	return s.Tickets != nil && s.Tickets.IsTicketTool(name)
}

// runsServerCall is the loop's one question — would this name be run here —
// for either kind of server-run tool.
func (s *Server) runsServerCall(name string) bool {
	return s.runsTimerCall(name) || s.runsTicketCall(name)
}

// runsTimerCall is the same question for the timer tools, wiring-read: a
// timer tool name is only a server-run name where the scheduler exists,
// because without it a call by that name is a call to a function that was
// never offered.
func (s *Server) runsTimerCall(name string) bool {
	return s.Timers != nil && model.IsTimerTool(name)
}

// allServerCalls reports whether every call of a reply is run here. The loop's
// gate: one call to a function the server does not offer ends the turn with
// the reply kept as text, server-run calls in it and all — a batch is one
// decision, because running half a reply the model never finished making
// honours half an intention.
func (s *Server) allServerCalls(calls []transcript.ToolCall) bool {
	if len(calls) == 0 {
		return false
	}
	for _, c := range calls {
		if !s.runsServerCall(c.Function.Name) {
			return false
		}
	}
	return true
}

// serverRunNames lists the calls of a reply the server would run, in order —
// the names the "not run" warnings quote, of either kind.
func (s *Server) serverRunNames(calls []transcript.ToolCall) []string {
	var out []string
	for _, c := range calls {
		if s.runsServerCall(c.Function.Name) {
			out = append(out, c.Function.Name)
		}
	}
	return out
}

// isRecognizedName reports whether a call naming this function names a tool
// the application offers — as opposed to a name invented somewhere else.
// Timer tools are offered by the application whether or not a scheduler is
// wired (their absence from the wiring is a not-run, not an unknown); a
// ticket command is offered exactly where an endpoint listed it, so an
// unwired server has never offered one and a name from elsewhere is the
// mistake the "not a tool this application offers" line is for.
func (s *Server) isRecognizedName(name string) bool {
	return model.IsTimerTool(name) || s.runsTicketCall(name)
}

// recognizedCallNames lists the calls of a reply that name tools the
// application offers — the names appendTurn quotes when it stores an
// unrun tool round as text, so the log says which calls were real rather
// than blaming a tool the application itself offered.
func (s *Server) recognizedCallNames(calls []transcript.ToolCall) []string {
	var out []string
	for _, c := range calls {
		if s.isRecognizedName(c.Function.Name) {
			out = append(out, c.Function.Name)
		}
	}
	return out
}

// callKinds answers which kinds of server-run call a reply holds, for the one
// sentence the offer path writes about calls it is leaving unrun. It is asked
// of the server because which name is which kind is wiring: a timer name with
// no scheduler wired is not a timer call this turn would have run.
func (s *Server) callKinds(calls []transcript.ToolCall) (hasTimer, hasTicket bool) {
	for _, c := range calls {
		switch {
		case s.runsTimerCall(c.Function.Name):
			hasTimer = true
		case s.runsTicketCall(c.Function.Name):
			hasTicket = true
		}
	}
	return hasTimer, hasTicket
}

// kindsPhrase names the kinds for the offer warning: "the timers", "the
// ticket calls", or both — the sentence a log reader uses to know which half
// of the wiring the model was reaching for.
func kindsPhrase(hasTimer, hasTicket bool) string {
	switch {
	case hasTimer && hasTicket:
		return "the timers and the ticket calls"
	case hasTicket:
		return "the ticket calls"
	default:
		return "the timers"
	}
}

// ticketCallResult is the stored shape of one run ticket command: the
// endpoint's prose as one assistant text entry, buffered exactly like a timer
// event is — so an errored turn drops it with the round, and a successful one
// lands it between the person's message and the answer.
//
// Text is the whole of the stored form, and deliberately. The round-trip the
// command actually belongs to lives in the continuation's prompt (the loop's
// `again` carries every call and result), and a stored tool_call envelope
// would put an unpaired call in the log for a round that is over — the shape
// compaction cuts and the projection refuses to reopen. What must outlive the
// turn is that the command ran and what came of it: one readable sentence,
// prefixed with the command's name so the log reads who did what, and never
// the JSON the endpoint answered with (internal/orcai's renderer is why there
// is only prose to store).
func ticketCallResult(round *timerRounds, call transcript.ToolCall, text string) {
	round.record(store.Entry{
		Role:    store.RoleAssistant,
		Author:  store.AuthorApp,
		Content: call.Function.Name + ": " + strings.TrimSpace(text),
	})
}
