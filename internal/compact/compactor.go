package compact

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"

	"orc.man/internal/model"
	"orc.man/internal/store"
	"orc.man/internal/transcript"
)

// Reason is what asked for a cut-over, said in the two words the log line needs. It is
// carried rather than inferred because the two triggers differ in what they do with a
// failure: the window trigger is a turn that has already been answered and can go on
// without a child, while an overflow has a caller waiting on the retry.
type Reason string

const (
	// ReasonWindow is a conversation whose last call measured past the threshold.
	ReasonWindow Reason = "window"
	// ReasonOverflow is a call the model refused as too long for its context.
	ReasonOverflow Reason = "overflow"
)

// LiveOfferError refuses to compact a conversation with a question on screen.
//
// The offer the person is looking at belongs to the old conversation: its id is in that
// conversation's meta, and answering it appends the person's choice and the model's call
// there. Cut the conversation over while it is live and the answer arrives at a log the
// handoff does not mention, so the new conversation carries on having never been asked —
// and the choice the person made is in no history that continues anything. The window
// for compacting is after the offer is answered; this error is that rule, and it fires
// before anything is asked of the model, so a refusal creates nothing at all.
type LiveOfferError struct {
	// Conversation is the one that was asked to be compacted.
	Conversation string
	// OfferID is the offer on screen, named so the caller can say which answer is
	// outstanding rather than only that one is.
	OfferID string
	// Reason is why that offer stops the cut-over, in the sentence a client shows.
	Reason string
}

func (e *LiveOfferError) Error() string {
	return fmt.Sprintf("compact: conversation %s has live offer %s: %s",
		e.Conversation, e.OfferID, e.Reason)
}

// Is matches ErrLiveOffer, so a caller that does not care which offer can ask the
// question it cares about.
func (e *LiveOfferError) Is(target error) bool { return target == ErrLiveOffer }

// AlreadyCompactedError refuses a second cut-over of one conversation.
type AlreadyCompactedError struct {
	// Conversation is the one already carried on.
	Conversation string
	// ContinuedBy is the child that exists, which is what the caller wanted to create.
	ContinuedBy string
}

func (e *AlreadyCompactedError) Error() string {
	return fmt.Sprintf("compact: conversation %s is already compacted into %s: a conversation gets one child, "+
		"and a second would leave the first handoff orphaned", e.Conversation, e.ContinuedBy)
}

// Is matches ErrAlreadyCompacted.
func (e *AlreadyCompactedError) Is(target error) bool { return target == ErrAlreadyCompacted }

// Result is one cut-over that happened.
type Result struct {
	// From is the conversation that was read and pointed forward. Its log is untouched.
	From string
	// To is the new conversation: created here, holding Handoff as its first entry.
	To string
	// Handoff is the text carried over, with what it measured.
	Handoff Handoff
	// Reason is what asked for it.
	Reason Reason
	// OverCap reports a handoff longer than it was asked to be, stored as it stands and
	// logged once.
	OverCap bool
}

// Compactor performs cut-overs: it reads a conversation, asks its strategy for a
// handoff, and creates the conversation that continues it.
//
// The fields are set once at assembly, in main, and read from then on. The mutable state
// is guarded, because two turns of two conversations can reach a cut-over together:
// the memory of which once-only lines have been said, and the per-conversation lock that
// keeps one conversation's cut-over from overlapping itself (see lockConversation).
type Compactor struct {
	// Store is where both conversations live.
	Store *store.Store

	// Strategy is the one method every cut-over here uses — compaction.method, resolved
	// by NewStrategy at startup. It is held as the interface rather than as the name so
	// that the only place the name is turned into behaviour is the one place that can
	// refuse a name it does not know.
	Strategy Strategy

	// Warn receives the lines a person has to notice: a handoff over the length it was
	// asked to keep, a window taken from the router rather than from config. Defaults to
	// the standard logger.
	Warn func(format string, v ...any)

	mu      sync.Mutex
	warned  map[string]bool
	cutting map[string]*cut
}

// cut is one conversation's cut-over lock, with the number of cut-overs holding or
// waiting on it so the entry can be dropped when nobody needs it any more. Compaction is
// rare — one conversation gets one child, ever — so this map's whole life is a handful of
// entries, but a server that runs for a year on a busy store should still not be keeping a
// mutex per conversation it once carried on.
type cut struct {
	mu   sync.Mutex
	wait int
}

// NewCompactor wires the store a cut-over reads and writes to the strategy that writes
// the handoffs. The strategy arrives resolved, because resolving it is where an
// unrecognised compaction.method is refused — see NewStrategy, which serve calls before
// anything is opened, so that the mistake in a config file is the line the server refuses
// to start with.
func NewCompactor(st *store.Store, strategy Strategy) *Compactor {
	return &Compactor{Store: st, Strategy: strategy, warned: map[string]bool{}}
}

// Due reports whether a conversation whose last call measured promptTokens has filled
// the window it is measured against, which is the trigger that runs after a reply has
// been appended.
//
// The window is the one the next call will use: budget is the budget that call was
// made with, model.max_context_tokens when it is inside what the model holds and the
// model's own n_ctx otherwise. Saying so once per model is what the fallback costs: a
// deployment running on the router's number instead of its own should know that the
// threshold it is being cut at came from somewhere it did not set.
func (c *Compactor) Due(budget model.Budget, promptTokens int) bool {
	if budget.Working <= 0 {
		// Nothing to measure against. A budget with no window is a router that answered
		// its model list without n_ctx, and refusing to compact is better than the
		// alternative: compacting every turn because everything exceeds zero.
		return false
	}
	if budget.Working == budget.NCtx && budget.NCtx > 0 {
		// The model is named rather than assumed to be the configured default: a conversation
		// with meta.model set is compacted against that model's length, and the line has to say
		// which one nobody set a window for.
		c.warnOnce("window:"+budget.Model,
			"compacting model %s against its own n_ctx (%d tokens): model.max_context_tokens is unset or "+
				"no narrower than the model, so a conversation is carried on past %d prompt tokens",
			budget.Model, budget.NCtx, Threshold(budget.Working))
	}
	return promptTokens > Threshold(budget.Working)
}

// Compact carries conversation on to a new conversation and returns it.
//
// Nothing is created until the handoff is in hand, and the refusals come before that:
// a conversation with an offer on screen and a conversation that already has a child
// both answer without a model call, so a request that does nothing costs nothing. After
// the call the steps are the same for either method — create, append the handoff as the
// first entry, record the compaction on the new conversation, point the old one at it —
// and they stop at the first failure with whatever landed still there: a child holding a
// handoff but not yet pointed to is reachable by its own id and orphaned, which the
// error says out loud rather than undoing by guessing.
//
// The conversation read gains one meta field and nothing else. Its log is not appended
// to, so a compacted conversation projects exactly as it did a moment before being
// compacted — see the package doc on what the old conversation keeps.
//
// One conversation is cut over once at a time: the whole body runs under that
// conversation's lock (see lockConversation), because "has it got a child yet?" has to be
// answered from state that cannot change under the answer. A cut-over of one conversation
// therefore holds up another cut-over of the same one for the length of a model call, and
// holds up nothing else: two different conversations take two different locks.
func (c *Compactor) Compact(ctx context.Context, conversation string, reason Reason) (*Result, error) {
	if c == nil || c.Store == nil || c.Strategy == nil {
		return nil, errors.New("compact: no compactor is wired")
	}
	// Before the read of meta, and held to the end. Without it two turns of one
	// conversation that both crossed the threshold pass the "no child yet" check while
	// neither has written one, both pay for a handoff, and the loser's write of
	// continued_by is refused — leaving a child that holds a handoff and that no parent
	// names. That orphan is what this lock exists to prevent; the re-check inside
	// UpdateMeta is what says so out loud if the store contradicts the check anyway.
	unlock := c.lockConversation(conversation)
	defer unlock()

	meta, err := c.Store.GetMeta(conversation)
	if err != nil {
		return nil, err
	}
	if meta.ContinuedBy != "" {
		return nil, &AlreadyCompactedError{Conversation: conversation, ContinuedBy: meta.ContinuedBy}
	}
	if meta.LiveOffer != "" {
		return nil, &LiveOfferError{
			Conversation: conversation,
			OfferID:      meta.LiveOffer,
			Reason: "an answer to it is outstanding, and it lands in this conversation: " +
				"compacting now would carry the handoff on without the choice the person is making",
		}
	}
	entries, err := c.Store.Read(conversation)
	if err != nil {
		return nil, err
	}
	history, err := transcript.Project(entries)
	if err != nil {
		return nil, err
	}

	handoff, err := c.Strategy.Handoff(ctx, conversation, meta.Model, history)
	if err != nil {
		// The handoff is the only thing a cut-over needs, so a failure here is the end
		// of it: the old conversation goes on as it was, still long, still usable.
		return nil, err
	}

	// The name survives the cut-over unchanged. A conversation's name is its
	// label in the list — generated once at its creation or given by whoever
	// asked for it — and a long chat that renamed itself halfway through would
	// lose its place, so the child carries on under exactly the title the
	// parent holds; meta.continues is what says this one follows another.
	child, err := c.Store.Create(store.NewConversation{
		Title:      meta.Title,
		Owner:      meta.Owner,
		Model:      meta.Model,
		Continues:  conversation,
		Compaction: record(c.Strategy.Method(), meta, handoff),
	})
	if err != nil {
		return nil, err
	}
	if _, err := c.Store.Append(child.ID, store.Entry{
		Role:    store.RoleAssistant,
		Author:  store.AuthorApp,
		Content: handoff.Text,
	}); err != nil {
		return nil, fmt.Errorf("compact: conversation %s was created to continue %s and its handoff was not appended: %w",
			child.ID, conversation, err)
	}

	// Last, because it is the step that makes the new conversation the answer to the
	// old one's GetMeta. Until it lands the child exists and holds the handoff, which is
	// recoverable; a parent pointing at a child that was never written is not.
	if err := c.Store.UpdateMeta(conversation, func(m *store.Meta) error {
		if m.ContinuedBy != "" && m.ContinuedBy != child.ID {
			return &AlreadyCompactedError{Conversation: conversation, ContinuedBy: m.ContinuedBy}
		}
		m.ContinuedBy = child.ID
		return nil
	}); err != nil {
		return nil, fmt.Errorf("compact: conversation %s holds the handoff but %s was not pointed at it: %w",
			child.ID, conversation, err)
	}

	over := handoff.OverCap()
	if over {
		// Stored as it stands: the cap is an asking length, and the alternative is a
		// handoff whose last part nobody read. Once, because the fact does not change after
		// the write — and a conversation is only ever carried on once, so this is the one and
		// only chance to say it about this one.
		c.warnOnce("cap:"+conversation,
			"the handoff carrying %s on to %s measured %d tokens, over the %d it was asked for; it is stored as it stands",
			conversation, child.ID, handoff.Tokens, HandoffTokenCap)
	}
	return &Result{From: conversation, To: child.ID, Handoff: handoff, Reason: reason, OverCap: over}, nil
}

// record is what the new conversation carries about the cut-over that created it: which
// method wrote its first entry, what the conversation it continues measured when it was
// carried on, and what the handoff measured. The old conversation's number is copied
// rather than re-derived because it is the one number that says what compacting saved,
// and re-deriving it would mean projecting the old log again — a projection whose result
// can change if anything was appended in between.
func record(method string, meta *store.Meta, handoff Handoff) *store.Compaction {
	return &store.Compaction{
		Method:           method,
		FromPromptTokens: meta.LastPromptTokens,
		HandoffTokens:    handoff.Tokens,
	}
}

// lockConversation takes conversation's cut-over lock and returns the function that
// releases it. Deferred at the top of Compact, it is what makes "a conversation gets one
// child" a property of concurrent turns rather than only of sequential ones: the check
// for an existing child and the write of the pointer to a new one happen with no other
// cut-over of the same conversation between them.
//
// The lock is per conversation rather than global because a cut-over spends almost all of
// its time inside one model call, and a store with two over-long conversations should
// carry both on rather than queue them behind one another.
func (c *Compactor) lockConversation(conversation string) func() {
	c.mu.Lock()
	if c.cutting == nil {
		c.cutting = map[string]*cut{}
	}
	l := c.cutting[conversation]
	if l == nil {
		l = &cut{}
		c.cutting[conversation] = l
	}
	l.wait++
	c.mu.Unlock()

	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		c.mu.Lock()
		l.wait--
		if l.wait == 0 {
			delete(c.cutting, conversation)
		}
		c.mu.Unlock()
	}
}

// warnOnce says a line the first time its key comes up and never again: the two lines
// this package has are both true of every turn from then on, and a warning that repeats
// per turn is the noise that makes people turn warnings off.
func (c *Compactor) warnOnce(key, format string, v ...any) {
	c.mu.Lock()
	if c.warned == nil {
		c.warned = map[string]bool{}
	}
	if c.warned[key] {
		c.mu.Unlock()
		return
	}
	c.warned[key] = true
	c.mu.Unlock()

	if c.Warn != nil {
		c.Warn(format, v...)
		return
	}
	log.Printf(format, v...)
}
