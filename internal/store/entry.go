package store

import (
	"crypto/rand"
	"time"
)

// SchemaVersion is stamped into an entry's "v" when the caller leaves it zero.
// Bumping it is a storage change; readers must tolerate older values already on disk.
const SchemaVersion = 1

// Roles. The set is open: Append stores whatever role it is given, and Read gives it
// back unchanged, so an entry written by a newer build still reads here. The four
// below are the ones this version defines.
const (
	// RoleUser is a turn from the person, or a source's answer to an offer.
	RoleUser = "user"
	// RoleAssistant is a model reply.
	RoleAssistant = "assistant"
	// RoleChoice is an offer: a question with options a source contributed.
	RoleChoice = "choice"
	// RoleTimer is a timer event: one moment in a timer's history — set, rang,
	// cancelled — as it is in the log. It is a turn of the log like any other,
	// and its Content says the event in words; what separates it from a plain
	// assistant entry is the timer envelope below, which is what lets the
	// projection close the round-trip and the front end draw an event card
	// instead of a reply.
	RoleTimer = "timer"
)

// TimerEvent is the kind of timer event a RoleTimer entry carries.
type TimerEvent string

const (
	// TimerSet is the moment a timer was set: it repeats the call that did it,
	// so the projection can render the round-trip and compaction can still see
	// a pending deadline. One set belongs to one timer id; moving a deadline is
	// a cancel and a fresh set under a fresh id, never a second set here.
	TimerSet TimerEvent = "set"
	// TimerRang is the moment the deadline passed: the fired event, stored with
	// its own role so the front end can tell it apart from what the assistant
	// types. A fired timer with no set half — an entry from before this schema,
	// or a set lost to an old turn — still reads, as its content.
	TimerRang TimerEvent = "rang"
	// TimerCancelled is a pending entry removed before it fired: a note in the
	// log, not a round-trip — the cancellation answers the model inside the
	// turn it happened, and the log records that it happened.
	TimerCancelled TimerEvent = "cancelled"
)

// Valid says whether a TimerEvent is one of the three this schema holds. Append
// refuses a timer entry without one, the way it refuses an answer whose envelope
// does not add up; transcript.Project refuses a log whose timer entry names a
// fourth.
func (ev TimerEvent) Valid() bool {
	switch ev {
	case TimerSet, TimerRang, TimerCancelled:
		return true
	}
	return false
}

// Authors. "app" is the person using the app; a source is "token:<name>", which is
// also how it owns a conversation (see Meta.Owner).
const (
	// AuthorApp is the person using the app.
	AuthorApp = "app"
	// TokenAuthorPrefix marks an author or owner as a source, followed by the
	// source's token name.
	TokenAuthorPrefix = "token:"
)

// Option is one button on an offer. ID is what an answer carries back; Name is the
// short label and also the content of the answer entry; Detail is the longer line
// under the label, shown in the UI and never in an answer.
type Option struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Detail string `json:"detail,omitempty"`
}

// Entry is one line of a conversation log: a superset of the OpenAI message schema,
// so a projection can take user and assistant turns as-is and reshape the rest.
//
// The envelope (V, Seq, TS, ID) is assigned by Append and is what makes the log
// readable without interpreting it. Seq is 0-based, ascending and one per stored entry;
// TS is RFC3339Nano; ID is generated and is what an answer points at with AnswerTo.
// Ascending is all a reader gets, and the distinction matters: a line lost to a crash
// keeps its seq out of circulation rather than handing it to a later entry, so a log can
// have a hole where that line was. Do not line up line numbers with seqs, and do not
// assume a gap means a deleted entry — nothing deletes from this log. LiveOffer and the
// deliveries map count an offer answered by the seq it landed on, so those skip too.
//
// A seq is counted one per entry, and the counting is what can overflow: seq and
// Meta.NextSeq are int64, and a stored value within one of the maximum wraps the
// next-seq arithmetic rather than saturating, so values near the top of int64 are not
// supported. Append cannot produce one; only a log or a meta edited by hand gets there.
//
// An answer is a user turn whose AnswerTo is the offer's ID, whose OptionID is the ID
// of the option picked and whose Content is that option's Name and nothing else.
// Storage enforces the one-answer-per-offer rule and the envelope, and nothing about
// the answer's content: it does not check OptionID against the options the offer
// listed, or Content against an option's Name. Deciding whether an answer matches what
// was offered is the caller's job, and an answer that matches nothing is damage in the
// log rather than a choice someone made.
//
// Every string here is text in the JSON sense: valid UTF-8. Append refuses an entry
// holding other bytes instead of storing the U+FFFD replacements an encode would
// substitute, because rewriting what it holds is exactly what storage does not do. A
// source whose payload may carry raw bytes is sanitised by whoever receives it, before
// it reaches Append.
//
// Fields not relevant to a role stay empty, and unknown roles round-trip: storage
// neither filters nor rewrites what it holds. A field added by a newer build is
// dropped from this struct but stays in the log file, which Read never rewrites.
type Entry struct {
	V   int       `json:"v"`
	Seq int64     `json:"seq"`
	TS  time.Time `json:"ts"`
	ID  string    `json:"id"`

	Role string `json:"role"`
	// Author is "app" or "token:<name>" by convention (see the constants above). Storage
	// records whatever it is given: it does not check the shape, and who may write as
	// which author is the auth layer's rule, not this one's.
	Author string `json:"author"`

	// Content is the text of a user or assistant turn. For a user turn answering an
	// offer it is the option's Name and nothing else — the rule of whoever takes the
	// answer, not one storage checks (see AnswerTo).
	Content string `json:"content,omitempty"`

	// Incomplete marks a reply that was cut off by a disconnect mid-stream.
	Incomplete bool `json:"incomplete,omitempty"`

	// AnswerTo is the ID of the offer this entry answers, and OptionID the option
	// picked. One answer per offer is accepted; see ErrAlreadyAnswered.
	AnswerTo string `json:"answer_to,omitempty"`
	OptionID string `json:"option_id,omitempty"`

	// The offer itself. OfferID is generated by whoever creates the offer (NewID)
	// and is reused as the answer id and the deliveries key. Reply asks for an
	// answer; DeliverTo is where the answer goes back to.
	OfferID   string   `json:"offer_id,omitempty"`
	Prompt    string   `json:"prompt,omitempty"`
	Options   []Option `json:"options,omitempty"`
	Reply     bool     `json:"reply,omitempty"`
	DeliverTo string   `json:"deliver_to,omitempty"`

	// The timer event itself, set on a role timer entry (RoleTimer) and empty
	// on every other. TimerEvent says which moment this is and TimerID is the
	// timer it happened to — the join a set entry and its rang entry share, the
	// way AnswerTo and OfferID are the join of an answer and its offer. The
	// rest re-state what the set call said, so a reader — the projection,
	// compaction's summariser, the front end — can tell a pending timer and its
	// deadline from the log alone; a rang entry carries them too, so one reads
	// on its own. A cancelled entry carries what the entry it named said then.
	TimerEvent      TimerEvent `json:"timer_event,omitempty"`
	TimerID         string     `json:"timer_id,omitempty"`
	TimerKind       string     `json:"timer_kind,omitempty"` // "timer" or "reminder"
	TimerLabel      string     `json:"timer_label,omitempty"`
	TimerDeadline   string     `json:"timer_deadline,omitempty"` // RFC 3339 UTC
	TimerZone       string     `json:"timer_zone,omitempty"`     // IANA zone; reminders only
	TimerZoneSource string     `json:"timer_zone_source,omitempty"`
}

// NewID returns a short unguessable id: 10 characters from crypto/rand over a
// base32 alphabet (50 bits), safe to put in a URL and to type by hand. It is
// exported because an offer id is generated by the code making the offer, not by
// the log, and must match the shape of conversation and entry ids.
func NewID() string { return string(randID(idChars)) }

const idAlphabet = "abcdefghijklmnopqrstuvwxyz234567"

// idChars is the id length: 10 base32 characters, enough to be unguessable and
// short enough to type into a URL.
const idChars = 10

// randID maps random bytes onto the id alphabet five bits at a time, so every
// character is uniform over the 32-symbol alphabet instead of biased by a modulus.
func randID(n int) []byte {
	// Five bits per character, plus the byte the accumulator can be holding back
	// when the last character is taken.
	raw := make([]byte, n*5/8+2)
	// crypto/rand.Read is documented never to fail; a failure means the platform
	// entropy source is broken, which no caller can handle better than a panic.
	if _, err := rand.Read(raw); err != nil {
		panic("store: no entropy: " + err.Error())
	}

	out := make([]byte, n)
	var (
		acc  uint64
		have uint
		next int
	)
	for i := range out {
		for have < 5 {
			acc = acc<<8 | uint64(raw[next])
			next++
			have += 8
		}
		have -= 5
		out[i] = idAlphabet[acc>>have&0x1f]
	}
	return out
}
