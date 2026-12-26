// Package transcript turns a stored conversation log into the messages one model call
// takes. It is the whole difference between what a conversation is and what the model
// sees: the log holds what a notification needs — an offer, its buttons, who authored
// what — and the model gets an ordinary transcript of turns and completed tool
// round-trips.
//
// Project is the only behaviour here. It does no I/O and reads no clock, no config and
// no package state, so the same log projects to the same messages every time, byte for
// byte once marshalled (see TestMarshallingIsDeterministic). That is what keeps a
// pinned conversation's prefix cache warm: a projection that reordered anything would
// rebuild the prompt every turn, which shows up as unexplained slowness rather than as
// a bug.
//
// A choice offer projects as two completed tool round-trips:
//
//	assistant  tool_call ask_user   {source:"orc.ai", prompt:"How should I finish run 7c4eacc0?",
//	                                 options:[{id:"merge",name:"Merge"},
//	                                          {id:"back",name:"Send it back",detail:"needs the fixture"}]}
//	tool       "Send it back"
//	assistant  tool_call carry_out  {choice:"back"}
//	tool       "Sent back with the fixture fix; run 7c4eacc0 queued again."
//
// The agent asks the human, the human's answer is the tool result, the agent acts on it,
// and the source's report is the second result. Nothing is left open, so a model reading
// the transcript has no live question to re-handle. ask_user, carry_out and the timer
// names (see AskUser, CarryOut, SetTimer, SetReminder and CancelTimer) are the only
// names ever emitted, and every pair is built by one
// helper (complete), so the four-message episode cannot drift and no tool_calls message
// can be emitted without the result that closes it.
//
// A timer is in the log the same way a choice is: the set entry is the call and the
// rang entry is what completes it, joined by timer_id the way an answer joins its offer
// by offer_id.
//
//	assistant  tool_call set_timer  {label:"kettle",deadline_utc:"2026-03-27T09:00:00Z"}
//	tool       timer-up: "kettle"
//
// A timer that has not rung yet is a closed call whose result is what the scheduler
// answered when it armed the bell ("timer set: id … rings at …"), emitted where the set
// landed — so a pending timer still reads to the model, and to compaction, from the log
// alone. Once it rings, the round-trip moves to the rang entry's position and its
// result becomes the fired line, the way an ask_user's result is the answer. A cancelled
// timer reads as its own call: the cancel_timer the model really made, closed by the
// scheduler's answer stored beside it. A fired line stored before this schema — an
// ordinary assistant "timer-up:" turn with no set entry behind it — reads on unchanged
// as the assistant text it is.
//
// The three cases an offer can be in, and what each contributes:
//
//   - answered — ask_user and its result, plus the carry_out pair when the log holds the
//     source's outcome. An answer with no outcome is one pair, not a half-built second one.
//   - superseded without an answer — ask_user and the constant noAnswer. It says the
//     question was asked and nobody answered, which is true, and never poses as an answer.
//   - still live and unanswered — nothing at all. It is on the screen, not in the
//     history, and omitting it is what keeps the transcript valid when the person types
//     something while an offer is pending.
//
// Which offer is live is read from the log rather than from meta.json, because Project
// takes entries and nothing else: an unanswered offer is superseded when the log holds
// another offer after it, and live when it is the last one.
//
// Who asked does not matter. An offer authored "token:orc.ai" carries
// arguments.source "orc.ai" — the token: prefix dropped, so the truth of who asked is
// inside the structure rather than in a prose label — and an offer authored "app", which
// is the model's own ask_user tool, carries no source at all.
//
// # What an entry is to the projection
//
// An entry is exactly one of these things, checked in this order:
//
//   - a choice entry is an offer, named by its offer_id;
//   - a timer entry is a timer event, named by its timer_id — the set, the rang or the
//     cancelled moment of one timer (see store.RoleTimer);
//   - an entry with answer_to is the answer to that offer;
//   - an entry with offer_id and any other role is the source's outcome — its report on
//     what became of the choice. This is the only way the schema can express one: the
//     answer has already used up answer_to for that offer, since storage accepts one
//     answer per offer (see store.ErrAlreadyAnswered);
//   - anything else is an ordinary turn, passed through in log order, with an
//     incomplete assistant entry reading as ordinary assistant text. A timer entry the
//     log cannot complete — a rang with no set half, a second set or rang for one id —
//     reads as assistant text too: its words still reach the model, and one timer never
//     yields two calls with the same id.
//
// Storage enforces the envelope and one-answer-per-offer, and nothing about linkage
// beyond it, so a log edited by hand can hold a second answer or a second outcome for
// one offer. The first of each completes the round-trip; a later one is an ordinary
// turn, so its text still reaches the model and one offer never yields two calls with
// the same id.
//
// # Errors
//
// The log is the input, and a log that does not say what it means is refused rather than
// guessed at: a role outside the four, an offer with no offer_id to name it by, an id
// used by two offers, a timer entry with no timer_id or with an event outside set, rang
// and cancelled, an answer_to or offer_id naming no offer in the log, and an
// outcome reporting on an offer nobody answered — inventing a "(no answer)" answer just
// so a report has something to report on would be exactly the fabrication the constant
// above exists to avoid. Each error names the entry by id and seq, and the offer id it
// could not resolve, so whoever has the conversation can find the line. A damaged log
// fails every model call until it is repaired, which is the loud failure; a projection
// that quietly dropped the entry would be a conversation whose history the model keeps
// getting wrong.
package transcript

import (
	"encoding/json"
	"fmt"
	"strings"

	"orc.man/internal/store"
)

// The two tool names this package emits, in one place: an offer is the agent asking a
// human, and acting on the answer is the agent carrying it out. Nothing else is ever
// named in a tool_calls entry, so a model that sees one of these knows the round-trip is
// a projected choice, not a call it made.
const (
	// AskUser is the call that puts an offer's question and options in front of the model.
	AskUser = "ask_user"
	// CarryOut is the call that acts on the option picked.
	CarryOut = "carry_out"
	// SetTimer, SetReminder and CancelTimer are the timer calls a set or cancel entry
	// is rendered as. They are the same names internal/model declares the tools under —
	// it takes them from here rather than spelling them again, so the call a projected
	// timer shows cannot drift from the tool the model was offered. list_timers is not
	// among them because a read leaves no entry to project.
	SetTimer    = "set_timer"
	SetReminder = "set_reminder"
	CancelTimer = "cancel_timer"
)

// timerKindReminder is the reminder word of a timer entry's timer_kind — the same
// string timers.KindReminder stores (a transcript test pins the two together, since
// this package reads the log and may not reach into the scheduler). A set entry of
// this kind renders as set_reminder and carries its zone; anything else — including
// the empty kind of a row predating reminders — renders as set_timer.
const timerKindReminder = "reminder"

// noAnswer is the result of an ask_user whose offer was superseded without ever being
// answered. One constant, one wording: it says the question was asked and nobody
// answered, and it must never be mistaken for an answer someone gave.
const noAnswer = "(no answer)"

// The roles a projected message carries. user and assistant are the log's own; tool is
// the OpenAI role a call's result sits in and has no counterpart in the log.
const (
	roleAssistant = "assistant"
	roleTool      = "tool"
)

// callTypeFunction is the only kind of tool call OpenAI's shape defines.
const callTypeFunction = "function"

// The id prefixes of the calls an offer or a timer makes. An offer id is unique in its
// log, so call_<offer> and carry_<offer> are unique too, and the ids say which offer a
// round-trip came from when read on their own. A timer id is unique the same way —
// one id per armed row, store.NewID's shape — so timer_<timer> names the set round-trip
// and cancel_<timer> the cancel of that same timer; the prefixes keep the two apart for
// a timer cancelled after it was set, and keep either apart from every offer.
const (
	askCallIDPrefix    = "call_"
	carryCallIDPrefix  = "carry_"
	timerCallIDPrefix  = "timer_"
	cancelCallIDPrefix = "cancel_"
)

// Function is the called half of a ToolCall: the name and the arguments as compact
// JSON, which is what the OpenAI shape holds there.
//
// Arguments is a string rather than an object because that is the shape the wire format
// defines and the one llama.cpp's /v1/chat/completions reads; the two-offer transcript
// this package's shape was checked against answered from it.
type Function struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ToolCall is one call an assistant message makes. Type is always function today and is
// always present, because a reader that has to guess it is a reader that gets it wrong.
type ToolCall struct {
	ID       string   `json:"id"`
	Type     string   `json:"type"`
	Function Function `json:"function"`
}

// Message is one message of a model call: the OpenAI chat shape, and nothing that shape
// does not carry. A plain turn marshals to role and content alone; the other fields are
// empty for it rather than present and blank.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content,omitempty"`

	// ToolCalls is set on an assistant message that calls a tool. The result closing it is
	// the message immediately after (see Project).
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`

	// ToolCallID and Name are set on a tool message: which call this answers, and the name
	// of the function that call named.
	ToolCallID string `json:"tool_call_id,omitempty"`
	Name       string `json:"name,omitempty"`
}

// askArguments is ask_user's arguments: the question, the buttons, and who asked. Field
// order here is field order in the JSON, which is why these are structs and never a map —
// map iteration would reshuffle the bytes of every projected conversation between calls
// and invalidate the prompt cache every turn.
type askArguments struct {
	// Source is the source that asked, its token: prefix dropped. It is absent for an
	// offer authored by app, which is the model's own ask_user tool asking: nobody outside
	// asked, and naming a source there would be a lie of the same shape as the missing one.
	Source string `json:"source,omitempty"`
	// Prompt and Options are always present, even when the prompt is empty or there are no
	// options: the shape of the arguments does not vary with what the log happened to hold.
	Prompt  string      `json:"prompt"`
	Options []askOption `json:"options"`
}

// askOption is one button. Detail is present only when the offer gave one, because an
// empty detail line says nothing and an offer that has no detail line is the common case.
type askOption struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Detail string `json:"detail,omitempty"`
}

// carryArguments is carry_out's arguments: which option was picked. The id rather than
// the name, because ids do not change when someone rewords a button.
type carryArguments struct {
	Choice string `json:"choice"`
}

// setTimerArguments is what a set entry renders as the call's arguments. The original
// set_timer call spoke a duration ("in 10 minutes") and set_reminder a wall-clock time;
// neither survives the turn — what survives is the one instant the scheduler armed, so
// the projected call states that instant. It is the durable truth of what was asked:
// "rings at 2026-03-27T09:00:00Z" says the same thing as "in 10 minutes" said then, and
// unlike the duration it still says it correctly read a year later. Zone and zone_source
// ride only on a reminder's arguments — a countdown was read in no zone, and naming one
// for it would be a fact the call never had.
type setTimerArguments struct {
	Label       string `json:"label"`
	DeadlineUTC string `json:"deadline_utc"`
	Zone        string `json:"zone,omitempty"`
	ZoneSource  string `json:"zone_source,omitempty"`
}

// cancelTimerArguments is cancel_timer's arguments: the id of the entry it removed.
type cancelTimerArguments struct {
	TimerID string `json:"timer_id"`
}

// Project turns a conversation log into the messages of one model call.
//
// Entries are taken in the order the log holds them — for anything store.Append wrote
// that is seq order — and user and assistant turns pass straight through. A choice offer
// is where the shape changes, and it contributes its messages at the position of the
// entry that completes each round-trip: the answer's for ask_user, the outcome's for
// carry_out. Nothing is repeated to make a question and its answer sit together: the
// tool_call_id is the linkage, so what was asked appears once and the result that closes
// it sits where the answer landed. An offer with nothing to
// complete it is asked where it sits in the log if it was superseded, and nowhere if it
// is still live (see the package doc). Because of that, the message count for a given log
// is a function of its entries and of nothing else.
//
// The result is a fresh slice holding the entries' values rather than the caller's
// storage, so reusing the entries slice for the next turn cannot change a projection
// already taken. It is empty rather than nil when the log contributes nothing — a
// conversation whose only outstanding event is a live offer has no history to send, and a
// caller ranging over it gets zero iterations either way, but a caller that has to tell
// the two apart should not have to.
//
// Project never calls a model, a disk or a clock: see the package doc for what it errors
// on instead of guessing.
func Project(entries []store.Entry) ([]Message, error) {
	links, err := link(entries)
	if err != nil {
		return nil, err
	}

	out := make([]Message, 0, len(entries))
	for i, l := range links {
		switch l.kind {
		case kindOffer:
			switch {
			case l.offer.answered():
				// Emitted at the answer's position.
			case l.offer.superseded:
				out = append(out, askPair(l.offer, noAnswer)...)
			}
		case kindAnswer:
			out = append(out, askPair(l.offer, pick(l.offer))...)
		case kindOutcome:
			out = append(out, carryPair(l.offer)...)
		case kindTimerSet:
			// A set with no rang is the pending case: the call closed the moment the
			// scheduler armed it, and its result is what the scheduler answered then.
			// A set with a rang contributes here nothing — the round-trip is emitted at
			// the rang entry's position, the way an answered offer's is emitted at the
			// answer's.
			if l.timer.rang == nil {
				out = append(out, timerPair(l.timer, l.timer.set.Content)...)
			}
		case kindTimerRang:
			out = append(out, timerPair(l.timer, entries[i].Content)...)
		case kindTimerCancel:
			out = append(out, complete(cancelCallIDPrefix+entries[i].TimerID, CancelTimer,
				encodeArgs(cancelTimerArguments{TimerID: entries[i].TimerID}), entries[i].Content)...)
		case kindTurn:
			// A timer entry the log cannot complete reads as the assistant text it
			// quotes; every other turn passes through as its own role.
			role := entries[i].Role
			if role == store.RoleTimer {
				role = roleAssistant
			}
			out = append(out, Message{Role: role, Content: entries[i].Content})
		}
	}
	return out, nil
}

// complete builds one closed round-trip: the assistant message making a single call and
// the tool message that answers it, adjacent and in that order. Every tool_calls message
// this package emits comes from here, which is what makes "no call is ever left open" a
// property of the code rather than a rule each case has to remember.
func complete(callID, name, args, result string) []Message {
	return []Message{
		{Role: roleAssistant, ToolCalls: []ToolCall{{
			ID:       callID,
			Type:     callTypeFunction,
			Function: Function{Name: name, Arguments: args},
		}}},
		{Role: roleTool, Content: result, ToolCallID: callID, Name: name},
	}
}

// askPair is the first round-trip of an offer: the question as asked, and result as the
// answer to it — the option's name, or noAnswer when nobody gave one.
func askPair(o *offer, result string) []Message {
	return complete(askCallIDPrefix+o.id, AskUser, encodeArgs(askArgs(o)), result)
}

// carryPair is the second round-trip of an offer: the agent acting on the option picked,
// and the source's report as the result. It exists only for an offer with both halves in
// the log, so there is no half-built version of it.
func carryPair(o *offer) []Message {
	return complete(carryCallIDPrefix+o.id, CarryOut,
		encodeArgs(carryArguments{Choice: o.answer.OptionID}), o.outcome.Content)
}

// timerPair is a timer's round-trip: the set entry makes the call — set_reminder for a
// reminder, set_timer for every other row, the words a pre-kind log always used — and
// result closes it: what the scheduler answered when it armed the bell while the timer
// is pending, or the fired line once it has rung. The arguments come from the set entry
// because that is where the deadline and the zone are; a reminder's zone and zone source
// ride along so the model can say "your 9 pm Berlin" of a pending reminder rather than
// quote a UTC instant at a person who never mentioned UTC.
func timerPair(te *timerEvent, result string) []Message {
	set := te.set
	args := setTimerArguments{
		Label:       set.TimerLabel,
		DeadlineUTC: set.TimerDeadline,
	}
	name := SetTimer
	if set.TimerKind == timerKindReminder {
		name = SetReminder
		args.Zone = set.TimerZone
		args.ZoneSource = set.TimerZoneSource
	}
	return complete(timerCallIDPrefix+te.id, name, encodeArgs(args), result)
}

// askArgs reads an offer's question out of its entry. The options keep the log's order,
// which is the order the buttons were offered in.
func askArgs(o *offer) askArguments {
	e := &o.entry
	a := askArguments{
		Prompt:  e.Prompt,
		Options: make([]askOption, 0, len(e.Options)),
	}
	// Only a source's question names a source. An offer authored app came from the model's
	// own ask_user tool, and naming the person's turn a source would be wrong, so the field
	// is absent rather than present and empty.
	if name, ok := strings.CutPrefix(e.Author, store.TokenAuthorPrefix); ok {
		a.Source = name
	}
	for _, opt := range e.Options {
		a.Options = append(a.Options, askOption{ID: opt.ID, Name: opt.Name, Detail: opt.Detail})
	}
	return a
}

// pick is the content of an answer's tool result: the name of the option chosen, and
// nothing else.
//
// The offer's own option list is what is read, because an answer's content is a
// convention storage does not enforce (see store.Entry): the id the answer carries is the
// fact. An answer whose option_id names nothing in its offer is damage in the log rather
// than a choice someone made, so rather than invent a name for it the projection falls
// back to the text the answer arrived with — which is what the person was shown the
// button for, and is at least what the log claims was said.
func pick(o *offer) string {
	ans := o.answer
	if ans.OptionID != "" {
		for _, opt := range o.entry.Options {
			if opt.ID == ans.OptionID {
				return opt.Name
			}
		}
	}
	return ans.Content
}

// encodeArgs renders one call's arguments. Field order is the struct's and the only
// collection in them keeps log order, so the bytes are fixed; nothing here can fail to
// encode, since it is strings and a slice of them, and strings that are not valid UTF-8
// never reached the log to begin with (see store.Append). If encoding did fail, the
// process is broken in a way no caller could handle, so it panics rather than returning
// a truncated transcript as if it were a whole one.
func encodeArgs(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic("transcript: encoding call arguments: " + err.Error())
	}
	return string(b)
}

// entryKind is what one entry of a log is to the projection. Deciding it once, for the
// whole log, is what lets an offer contribute its round-trips at another entry's position
// without re-reading the entries to work out what they mean.
type entryKind int

const (
	// kindTurn is a user or assistant turn, passed through as it stands. A second answer or
	// a second outcome for one offer lands here too, so its text still reaches the model
	// even though one offer gets only one round-trip.
	kindTurn entryKind = iota
	// kindOffer is the choice entry itself.
	kindOffer
	// kindAnswer is the entry that completes an offer's ask_user round-trip.
	kindAnswer
	// kindOutcome is the entry that completes an offer's carry_out round-trip.
	kindOutcome
	// kindTimerSet is a timer entry that set a timer: the round-trip is emitted here
	// while no rang for that id exists, and nowhere here once one does.
	kindTimerSet
	// kindTimerRang is a timer entry whose rang completes the set's round-trip; the
	// pair is emitted at this entry's position with the fired line as the result.
	kindTimerRang
	// kindTimerCancel is a cancel entry: its own round-trip, the cancel_timer call the
	// model really made and the scheduler's answer beside it.
	kindTimerCancel
)

// entryLink is what one entry turned out to be, plus the offer it is or belongs to. The
// offer is shared, not copied: an answer and its offer are found in one pass and the
// round-trip they build needs both.
type entryLink struct {
	kind  entryKind
	offer *offer
	timer *timerEvent
}

// timerEvent is one timer's history as the log holds it: the set entry and the rang
// entry sharing a timer_id, either side nil when the log holds no such line. A cancel
// needs no join — it renders from its own entry — so it is not here.
type timerEvent struct {
	id   string
	set  *store.Entry
	rang *store.Entry
}

// offer is one choice entry plus the two entries the log holds about it.
//
// answer and outcome point into the caller's slice and are nil when the log holds
// neither. superseded says another offer follows this one in log order, which is how
// liveness is read without meta.json: the last offer of a log is the one on the screen.
type offer struct {
	id      string
	entry   store.Entry
	answer  *store.Entry
	outcome *store.Entry

	superseded bool
}

func (o *offer) answered() bool { return o.answer != nil }

// link reads the whole log once and says what each entry is: an offer, the answer to one,
// a source's outcome on one, or an ordinary turn. Everything it needs is in the log,
// including which offer is live — the last one no later offer replaced.
//
// References are resolved against the whole log rather than against what came before, so
// an answer sitting ahead of its offer (which store.Append cannot produce, but a log
// edited by hand can) is understood rather than reported as dangling. What it projects to
// is still the round-trip at the position of the entry completing it.
func link(entries []store.Entry) ([]entryLink, error) {
	offers := make([]*offer, 0, len(entries))
	byID := make(map[string]*offer, len(entries))
	timers := make(map[string]*timerEvent)

	// Offers and timers first, because every reference is answered by them: an answer
	// pointing at an offer further down the log, and a rang joined to a set further up
	// or down, are only resolvable once the whole log has been read.
	for i := range entries {
		e := &entries[i]
		switch e.Role {
		case store.RoleUser, store.RoleAssistant, store.RoleChoice, store.RoleTimer:
		default:
			return nil, fmt.Errorf("transcript: entry %q (seq %d): role %q is not one of %s, %s, %s, %s",
				e.ID, e.Seq, e.Role, store.RoleUser, store.RoleAssistant, store.RoleChoice, store.RoleTimer)
		}
		if e.Role == store.RoleTimer {
			// The envelope storage already enforces; a log that does not carry it was
			// edited by hand, and a timer line that names no timer or an event outside
			// set, rang and cancelled is a line whose meaning cannot be read, so the
			// log is refused rather than guessed at.
			if !e.TimerEvent.Valid() {
				return nil, fmt.Errorf("transcript: entry %q (seq %d): a timer entry names event %q, "+
					"which is not one of set, rang or cancelled", e.ID, e.Seq, string(e.TimerEvent))
			}
			if e.TimerID == "" {
				return nil, fmt.Errorf("transcript: entry %q (seq %d): a timer entry with no timer_id "+
					"names no timer, so nothing can join its set and its rang", e.ID, e.Seq)
			}
			te := timers[e.TimerID]
			if te == nil {
				te = &timerEvent{id: e.TimerID}
				timers[e.TimerID] = te
			}
			switch e.TimerEvent {
			case store.TimerSet:
				if te.set == nil {
					te.set = e
				}
			case store.TimerRang:
				if te.rang == nil {
					te.rang = e
				}
			case store.TimerCancelled:
				// Renders from its own entry; nothing to join.
			}
			continue
		}
		if e.Role != store.RoleChoice {
			continue
		}
		if e.OfferID == "" {
			return nil, fmt.Errorf("transcript: entry %q (seq %d): a choice entry with no offer_id "+
				"names no offer, so nothing can ever answer it", e.ID, e.Seq)
		}
		if prev, dup := byID[e.OfferID]; dup {
			return nil, fmt.Errorf("transcript: entry %q (seq %d): offer_id %q is already the offer at seq %d",
				e.ID, e.Seq, e.OfferID, prev.entry.Seq)
		}
		o := &offer{id: e.OfferID, entry: *e}
		offers = append(offers, o)
		byID[e.OfferID] = o
	}

	// One offer is live per conversation and a newer one supersedes it, so every offer but
	// the last in log order has been replaced. Asking the model about the question the
	// person is being asked right now is how a transcript ends up with an answer the model
	// invents for it, so the live one contributes nothing.
	for _, o := range offers[:max(len(offers)-1, 0)] {
		o.superseded = true
	}

	links := make([]entryLink, len(entries))
	for i, e := range entries {
		switch {
		case e.Role == store.RoleChoice:
			links[i] = entryLink{kind: kindOffer, offer: byID[e.OfferID]}

		case e.Role == store.RoleTimer:
			te := timers[e.TimerID]
			switch {
			case e.TimerEvent == store.TimerSet && te != nil && te.set == &entries[i]:
				links[i] = entryLink{kind: kindTimerSet, timer: te}
			case e.TimerEvent == store.TimerRang && te != nil && te.set != nil && te.rang == &entries[i]:
				links[i] = entryLink{kind: kindTimerRang, timer: te}
			case e.TimerEvent == store.TimerCancelled:
				links[i] = entryLink{kind: kindTimerCancel}
			default:
				// A rang with no set half to call — a fired line from before this
				// schema joined to nothing, or a second set or rang a log Append
				// cannot produce. Its words still reach the model, as the assistant
				// text they are, and one timer yields one round-trip.
				links[i] = entryLink{kind: kindTurn}
			}

		case e.AnswerTo != "":
			o := byID[e.AnswerTo]
			if o == nil {
				return nil, fmt.Errorf("transcript: entry %q (seq %d): answer_to %q names no offer in this log",
					e.ID, e.Seq, e.AnswerTo)
			}
			if o.answer == nil {
				o.answer = &entries[i]
				links[i] = entryLink{kind: kindAnswer, offer: o}
			} else {
				// Storage accepts one answer per offer, so a second one means this log was
				// not written by Append. It reads as the person saying it again.
				links[i] = entryLink{kind: kindTurn}
			}

		case e.OfferID != "":
			o := byID[e.OfferID]
			if o == nil {
				return nil, fmt.Errorf("transcript: entry %q (seq %d): offer_id %q names no offer in this log",
					e.ID, e.Seq, e.OfferID)
			}
			if o.outcome == nil {
				o.outcome = &entries[i]
				links[i] = entryLink{kind: kindOutcome, offer: o}
			} else {
				// A second report — a delivery retried, say. Its text still reaches the
				// model, and one offer still gets one carry_out rather than two calls
				// sharing an id.
				links[i] = entryLink{kind: kindTurn}
			}

		default:
			links[i] = entryLink{kind: kindTurn}
		}
	}

	// An outcome is a report on a choice, so it needs a choice to report on. Filling one in
	// with noAnswer would hand the transcript a question, an answer nobody gave, and a
	// source reporting on it as if it had landed.
	for _, o := range offers {
		if o.outcome != nil && !o.answered() {
			return nil, fmt.Errorf("transcript: entry %q (seq %d): outcome for offer %q, which this log holds no answer to",
				o.outcome.ID, o.outcome.Seq, o.id)
		}
	}
	return links, nil
}
