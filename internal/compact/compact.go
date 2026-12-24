// Package compact carries a conversation that has outgrown its context over into a
// new one.
//
// A conversation is a log that only grows. Its working window — the router's n_ctx for
// the model it calls, or the smaller model.max_context_tokens — is not, so a long
// conversation reaches the point where the next call will not fit. Compacting is what
// happens then: one request asking for a handoff, and a new conversation that starts
// from it. The old log is left exactly as it stands.
//
// One interface, two implementations, chosen by config:
//
//	tool  one request, one function named compact whose only parameter is summary,
//	      with tool_choice forced to that function: the handoff arrives in the field it
//	      was asked for rather than in whatever prose the model preferred.
//	text  the same request with no tools at all, and the assistant's content read as
//	      the handoff.
//
// Both send the same projected history — transcript.Project over the old log, which is
// the same projection a turn of that conversation sends — and both ask for the same
// handoff, in the same words (see handoffInstruction). Only the shape the answer is
// demanded in differs, and that is the whole reason the interface exists: a router
// whose model answers a forced tool call well and one whose model rambles are
// deployments, and nobody wants to recompile over the difference.
//
// Neither strategy offers ask_user, or any other function. A handoff is written by a
// model that is reading a conversation, not taking part in one: a question in the
// middle of a handoff is a question nobody is there to answer, and the live offer a
// conversation already has is refused before anything is asked (see LiveOfferError).
//
// The cut-over itself is Compactor.Compact, and it is deliberately outside the
// strategy: a handoff is only text, and what makes it a conversation is that a new one
// was created, the text became its first entry, and the two conversations were pointed
// at each other — continues on the new one, continued_by on the old. Those steps are
// the same whichever method wrote the text, and a strategy that could perform them
// could also perform them differently.
//
// # What the old conversation keeps
//
// Compacting appends nothing to the conversation it reads. Its log, its next seq and
// every entry in it are what they were before; the only thing that changes there is one
// meta field, continued_by, which is the pointer rather than a rewrite. Whoever wants
// the whole history of a compacted conversation reads the old log and then the new one;
// nothing merges them, and nothing has to.
//
// # The handoff is stored text
//
// The new conversation's first entry holds the handoff as it was written, and it is
// never derived again: projecting that conversation twice gives byte-identical
// messages, because there is nothing in the projection that reads a clock, a config or
// the old log. A summary that changed between two reads of the same conversation would
// be the end of the determinism internal/transcript exists to keep.
package compact

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"orc.man/internal/model"
	"orc.man/internal/transcript"
)

// The compaction methods, which are the accepted values of compaction.method. One
// config key and two spellings of it: the list lives here, next to the strategies,
// because a key whose accepted values are kept somewhere else is a key that drifts from
// what it can actually do.
const (
	// MethodTool asks for the handoff as one forced call to the compact function.
	MethodTool = "tool"
	// MethodText asks for it as the assistant's text, with no tools offered.
	MethodText = "text"
)

// ToolName is the one function the tool method declares. It is not
// transcript.AskUser and never collides with it, because the two are never in the same
// request: an ordinary turn offers ask_user, and a handoff offers compact and nothing
// else (see toolStrategy).
const ToolName = "compact"

// HandoffTokenCap is the length a handoff is asked to keep, in tokens, and the number
// the call's usage.completion_tokens is checked against. It is an asking length: a
// handoff that comes back longer is stored as it stands and logged once, naming the
// conversation. Cutting it here would mean the text a conversation opens with is not
// the text its model wrote, and the second half of a summary is exactly the part a cut
// removes.
//
// What it is measured against is worth being exact about, because the comparison is the
// router's and not this package's. usage.completion_tokens counts everything the call
// wrote, and a model that thinks out loud before answering writes tokens nobody keeps:
// on a deployment whose router reports reasoning tokens inside completion_tokens (see
// Handoff.Tokens), this comparison is against more than the stored text, and the over-cap
// line can fire about a handoff that is not over cap. That is the cost of taking the
// router's number rather than estimating one's own, and it is the cheap direction of the
// two mistakes: a warning that over-fires says "look, this handoff was long" about a
// handoff that was merely verbose, where counting only the stored bytes would let a
// genuinely bloated handoff pass for a brief one.
const HandoffTokenCap = 500

// thresholdPercent is the part of a conversation's working window it is allowed to
// fill before it is carried on: four fifths of it. The rest is room for the handoff
// call itself, whose prompt is the whole conversation — measure a compaction against
// the window a compaction is meant to relieve and the request that fixes an overflow is
// the one that overflows.
const thresholdPercent = 80

// Errors a caller branches on. The refusals carry their own types so the reason is
// readable without matching a string; the sentinels are what errors.Is asks for.
var (
	// ErrUnknownMethod is a compaction.method this package has no strategy for.
	ErrUnknownMethod = errors.New("compact: unknown compaction method")

	// ErrNoHandoff is a compaction call that produced nothing to carry over: no
	// summary in the tool call, no text where the text method was asked for it. It is
	// a failure rather than a cut-over to an empty conversation.
	ErrNoHandoff = errors.New("compact: the compaction call produced no handoff")

	// ErrLiveOffer is a conversation with a question on screen, which is refused
	// before anything is created (see LiveOfferError).
	ErrLiveOffer = errors.New("compact: conversation has a live offer")

	// ErrAlreadyCompacted is a conversation that has already been carried on and gets
	// no second child (see AlreadyCompactedError).
	ErrAlreadyCompacted = errors.New("compact: conversation is already compacted")
)

// Handoff is what one compaction call produced.
type Handoff struct {
	// Text is the handoff, which becomes the new conversation's first entry verbatim.
	Text string

	// Method is which strategy wrote it — the value of compaction.method for this
	// conversation's whole life, recorded rather than re-read from config.
	Method string

	// PromptTokens is usage.prompt_tokens of the compaction call: what the projected
	// history it replaces measured, which is the only honest figure for what
	// compacting saved.
	PromptTokens int

	// Tokens is usage.completion_tokens of the same call: what the handoff itself
	// measured, which is what HandoffTokenCap is checked against.
	//
	// It is the router's count of what the call wrote, not a count of Text. A router
	// whose model reasons before it answers counts those reasoning tokens here — measured
	// on the deployment this application is developed against, a handoff of some 120
	// tokens came back reported as 285 — so on such a router this number is an upper
	// bound on the stored text rather than its length, and a handoff it calls over cap
	// may be well inside it. The honest correction is the router's own
	// usage.completion_tokens_details.reasoning_tokens where it reports them, which this
	// application does not read: the record says what the call reported, and this note is
	// what makes the difference legible to whoever reads it.
	Tokens int
}

// OverCap reports the handoff as longer than it was asked to be.
func (h Handoff) OverCap() bool { return h.Tokens > HandoffTokenCap }

// Caller is the one model call a handoff needs: a completion whose tools the caller
// declares. *model.Client is the implementation; the interface is here so a test of the
// cut-over can hand back a handoff without a router, while every test of a strategy
// itself runs over the shared fake upstream with a real client.
type Caller interface {
	Chat(ctx context.Context, req model.ChatRequest) (*model.Reply, error)
}

// Strategy turns one projected history into a handoff.
//
// It is one method and one shape of answer, because the two ways of asking differ in
// nothing a caller should have to know about afterwards. Implementations make exactly
// one model call and write nothing anywhere: storing what comes back belongs to the
// cut-over.
type Strategy interface {
	// Method is the value of compaction.method this strategy is.
	Method() string

	// Handoff asks for the text that carries conversation on.
	//
	// conversation is the conversation's id, sent as the call's prompt cache key so
	// the handoff is written from the history the router already holds rather than
	// from a prompt paid for twice. modelID is the conversation's own model, empty
	// for the configured default: the handoff is written by the model that would have
	// answered the next turn, so a conversation on a model that handles it well keeps
	// getting its handoffs from that model. history is the projection of the log,
	// unchanged and in order — a strategy that reordered it would break the cache key
	// it is paying to use.
	Handoff(ctx context.Context, conversation, modelID string, history []transcript.Message) (Handoff, error)
}

// NewStrategy returns the strategy compaction.method names. An unrecognised value is
// refused here rather than defaulted, and the error names the key and the accepted
// values, because a deployment that asked for `summarise` and quietly got `tool` is a
// deployment that finds out when a handoff comes out wrong.
func NewStrategy(method string, caller Caller) (Strategy, error) {
	switch method {
	case MethodTool:
		return &toolStrategy{caller: caller}, nil
	case MethodText:
		return &textStrategy{caller: caller}, nil
	default:
		return nil, fmt.Errorf("%w: compaction.method %q is not one of %s; fix the key or leave it out for %q",
			ErrUnknownMethod, method, strings.Join([]string{MethodTool, MethodText}, ", "), MethodTool)
	}
}

// Methods returns the accepted values of compaction.method, in the order they are
// worth reading.
func Methods() []string { return []string{MethodTool, MethodText} }

// handoffInstruction is the request both methods make, in one place: what a handoff is
// for and what it has to contain cannot depend on which shape the answer arrives in.
// It is the last message of the history rather than a rewrite of it — the projected log
// goes out untouched — and it is a constant, so the same conversation asked for a
// handoff twice asks in the same words.
const handoffInstruction = `Carry this conversation on to a model that will read nothing else.

Write these four lines, in this order, each one labelled:

doing: what the conversation is working on now.
done: what is finished, settled or decided — with the ids, names and paths that identify it.
in the middle of: the step under way, and what it is waiting on.
open questions: what needs a person, or what nobody has answered yet.

Stay under 500 tokens. Write the facts rather than a retelling of them: an id, a name, a
path or a number says more than a sentence about it. Ask nothing, offer nothing, and say
nothing before the first label.`

// instructionMessage is that request as the last message of a compaction call: a user
// turn, because it is addressed to the model the way a person's message is, and the
// same message for both methods.
func instructionMessage() transcript.Message {
	return transcript.Message{Role: "user", Content: handoffInstruction}
}

// historyWithInstruction is the history a compaction call sends: the projection as it
// stands, and the request after it. One function for both strategies so "the same
// projected history" is a property of the code and not of two doc comments.
//
// The copy is the point: appending to the caller's slice would write into a projection
// somebody else may still be holding, and a projection is meant to be fixed once taken.
func historyWithInstruction(history []transcript.Message) []transcript.Message {
	out := make([]transcript.Message, 0, len(history)+1)
	out = append(out, history...)
	return append(out, instructionMessage())
}

// ToolDeclaration is the compact function as the tools array declares it: one name,
// one required string, and no other knob — a handoff that could also contain an offer
// is not a handoff. Exported because a test of what went over the wire asserts on the
// shape and not on this package's private copy of it.
func ToolDeclaration() model.Tool { return compactTool }

var compactTool = model.Tool{
	Type: "function",
	Function: model.ToolFunction{
		Name: ToolName,
		Description: "Write the handoff that carries this conversation on to a fresh one. " +
			"The model that calls it next reads nothing but what you put here, so name things " +
			"instead of describing them, and ask nothing: nobody is there to answer.",
		Parameters: model.Schema{
			Type:        "object",
			Description: "the handoff",
			Properties: map[string]model.Schema{
				"summary": {
					Type: "string",
					Description: "the handoff text, under 500 tokens, four labelled lines in this order: " +
						"doing, done, in the middle of, open questions",
				},
			},
			Required: []string{"summary"},
		},
	},
}

// toolStrategy asks for the handoff as one forced call.
type toolStrategy struct{ caller Caller }

func (s *toolStrategy) Method() string { return MethodTool }

// Handoff sends the projected history with exactly one function offered — compact —
// and tool_choice pinned to it, then reads summary out of the call that comes back.
//
// Forcing is the point. A model that answers this request in prose has written
// something that reads like a handoff and cannot be told from one, and the conversation
// would open with whatever shape it chose; a forced call means the text arrives under
// the name it was asked for, or the request fails and nothing is written.
func (s *toolStrategy) Handoff(ctx context.Context, conversation, modelID string, history []transcript.Message) (Handoff, error) {
	reply, err := s.caller.Chat(ctx, model.ChatRequest{
		Model:        modelID,
		Conversation: conversation,
		Messages:     historyWithInstruction(history),
		Tools:        []model.Tool{compactTool},
		ToolChoice:   model.ForceTool(ToolName),
	})
	if err != nil {
		return Handoff{}, err
	}

	call, ok := calledTool(reply.ToolCalls, ToolName)
	if !ok {
		// A reply with no call is a model that answered the forced choice some other
		// way. Its text is not this method's answer: a handoff taken from prose is how
		// `tool` and `text` silently become the same method.
		return Handoff{}, fmt.Errorf("%w: the reply made no %s call%s",
			ErrNoHandoff, ToolName, calledInstead(reply.ToolCalls))
	}

	summary, err := summaryOf(call)
	if err != nil {
		return Handoff{}, err
	}
	return Handoff{
		Text:         summary,
		Method:       MethodTool,
		PromptTokens: reply.PromptTokens,
		Tokens:       reply.CompletionTokens,
	}, nil
}

// summaryOf reads the one field the compact function declares. Arguments that are not
// JSON, an object with no summary, and a summary that is prose about whitespace all
// fail: there is no fallback text for a handoff, because the alternative to a handoff
// is a conversation nobody can read at the other end.
func summaryOf(call transcript.ToolCall) (string, error) {
	if strings.TrimSpace(call.Function.Arguments) == "" {
		return "", fmt.Errorf("%w: the %s call carried no arguments", ErrNoHandoff, ToolName)
	}
	var args struct {
		Summary *string `json:"summary"`
	}
	if err := json.Unmarshal([]byte(call.Function.Arguments), &args); err != nil {
		return "", fmt.Errorf("%w: the %s arguments are not the shape declared: %v",
			ErrNoHandoff, ToolName, err)
	}
	if args.Summary == nil {
		return "", fmt.Errorf("%w: the %s call carried no summary", ErrNoHandoff, ToolName)
	}
	text := strings.TrimSpace(*args.Summary)
	if text == "" {
		return "", fmt.Errorf("%w: the %s call carried an empty summary", ErrNoHandoff, ToolName)
	}
	return text, nil
}

// textStrategy asks for the handoff as text, with nothing offered.
type textStrategy struct{ caller Caller }

func (s *textStrategy) Method() string { return MethodText }

// Handoff sends the same history with no tools array and no tool_choice at all, and
// reads the assistant's content as the handoff.
//
// Nothing is offered rather than an empty list: a request that declares
//
//	"tools": []
//
// is a different request from one without the key, and a router free to enable its own
// defaults on the first of those can put ask_user in front of a model that was asked for
// a summary.
func (s *textStrategy) Handoff(ctx context.Context, conversation, modelID string, history []transcript.Message) (Handoff, error) {
	reply, err := s.caller.Chat(ctx, model.ChatRequest{
		Model:        modelID,
		Conversation: conversation,
		Messages:     historyWithInstruction(history),
	})
	if err != nil {
		return Handoff{}, err
	}
	text := strings.TrimSpace(reply.Content)
	if text == "" {
		return Handoff{}, fmt.Errorf("%w: the reply carried no text (finish_reason %q)",
			ErrNoHandoff, reply.FinishReason)
	}
	return Handoff{
		Text:         text,
		Method:       MethodText,
		PromptTokens: reply.PromptTokens,
		Tokens:       reply.CompletionTokens,
	}, nil
}

// calledTool finds the first call naming one function. A reply can carry several calls;
// the first of the one that matters is the handoff, and the rest is a model doing
// something this request did not ask for.
func calledTool(calls []transcript.ToolCall, name string) (transcript.ToolCall, bool) {
	for _, c := range calls {
		if c.Function.Name == name {
			return c, true
		}
	}
	return transcript.ToolCall{}, false
}

// calledInstead is the clause naming what did arrive, for the error of a call that is
// not the one forced. An invented function name is worth seeing, because it is the
// model's own words for what it thought it was being asked.
func calledInstead(calls []transcript.ToolCall) string {
	if len(calls) == 0 {
		return ""
	}
	names := make([]string, 0, len(calls))
	for _, c := range calls {
		names = append(names, c.Function.Name)
	}
	return ", only " + strings.Join(names, ", ")
}

// Threshold returns the prompt-token count past which a conversation is carried on:
// four fifths of the working window it is measured against. The window is the
// model's — see model.Budget — and the fraction is this package's.
func Threshold(workingWindow int) int {
	return workingWindow * thresholdPercent / 100
}
