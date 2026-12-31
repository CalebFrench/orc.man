package store

import "time"

// Meta is what meta.json holds: everything about a conversation that is not an
// entry. It is replaced whole and atomically (temp file plus rename in the same
// directory), so a crash never leaves half a meta behind.
//
// Its text fields obey the entry's rule: valid UTF-8, or Create and UpdateMeta refuse
// rather than store what an encode would rewrite.
type Meta struct {
	ID    string `json:"id"`
	Title string `json:"title,omitempty"`

	// Owner is "app" for a conversation the person started, or "token:<name>" for
	// one a source created. Appending requires the owning token, which is a
	// question for the auth layer; storage only records it.
	Owner string `json:"owner"`

	// SourceSession is the owning source's own key for this conversation. Internal
	// ids are separate from it so a re-key can re-point without moving history.
	SourceSession string `json:"source_session,omitempty"`

	// SourceAliases holds the session keys this conversation used to answer to, each
	// mapped to the key that replaced it: re-pointing (internal/sources.Repoint) leaves
	// the old string resolving rather than dropping off the map. Storage keeps the
	// value and interprets nothing; the re-point keeps every entry pointing at the key
	// that is live now, so this is a flat record and never a chain to walk.
	SourceAliases map[string]string `json:"source_aliases,omitempty"`

	// Model overrides the configured default model for this conversation.
	Model string `json:"model,omitempty"`

	// DeviceZone is the IANA zone the person's browser clock reads — sent with
	// every posted message and stored here so a reminder can be resolved
	// against the clock the person actually wears. It records what the browser
	// last said, which means it is the freshest zone the server has and not a
	// promise about the present: a person who travels updates it by sending
	// any message. Storage only keeps the value (a browser zone that cannot
	// load is not stored; see internal/server's reminder tool round, which
	// treats an unloadable value as absent); who interprets it is
	// internal/timers.ResolveZone.
	DeviceZone string `json:"device_zone,omitempty"`

	// Continues is the id of the conversation this one was compacted from. It is set
	// on a conversation a compaction created and on nothing else: the handoff that
	// opens such a conversation is text someone wrote and this is what says so — see
	// internal/compact for who writes it and Compaction for how it was made.
	//
	// One id and not a chain: A continues B reads B's own Continues if anybody needs
	// the whole lineage, so a conversation names its one predecessor and the history
	// of cut-overs is walked, not stored twice.
	Continues string `json:"continues,omitempty"`

	// ContinuedBy is the id of the conversation that carries on from this one. It is
	// what makes a compacted conversation closed rather than merely old: it is written
	// as the cut-over's last step, and one conversation gets one value here, so an
	// existing one means the conversation has been compacted already and gets no
	// second child.
	//
	// The old conversation keeps its log and its next_seq untouched — compacting
	// appends nothing to it — so this pointer plus the child's handoff is the whole of
	// what the cut-over changed about the conversation it read.
	ContinuedBy string `json:"continued_by,omitempty"`

	// Compaction records how this conversation's handoff came to be: the method that
	// wrote it and the two token counts the call reported. Nil for a conversation
	// nobody compacted.
	Compaction *Compaction `json:"compaction,omitempty"`

	// LastPromptTokens is what the router said the last call for this
	// conversation measured: usage.prompt_tokens of the most recent completion,
	// replaced whole by every call that reported one. It is a reported count and
	// not an estimate — nothing here counts tokens, and the number describes the
	// request that already went out.
	//
	// A zero means no call has reported one yet, which is what a conversation with
	// no model turn has. It is not a re-read of the log: a log can hold a thousand
	// entries and this one number says what the last call cost.
	LastPromptTokens int `json:"last_prompt_tokens,omitempty"`

	Created time.Time `json:"created"`
	Updated time.Time `json:"updated"`

	// LiveOffer is the offer id currently on screen. One offer is live per
	// conversation and a new one supersedes the previous one; that rule belongs to
	// whoever sets it, storage only keeps the value.
	LiveOffer string `json:"live_offer,omitempty"`

	// Deliveries records how each offer's answer got back to its source, keyed by
	// offer id. Storage does not interpret it; the notifier owns the lifecycle.
	Deliveries map[string]Delivery `json:"deliveries,omitempty"`

	// PendingActions are the tool calls waiting on the person's decision, oldest
	// ask first. Storage keeps the value and interprets nothing — what a call must
	// look like to still be askable, and what deciding one does, belongs to
	// internal/approvals. They live here because they belong to exactly this
	// conversation: meta.json is where a pending ask is when the server restarts,
	// and deleting the conversation takes the asks with it.
	PendingActions []PendingAction `json:"pending_actions,omitempty"`

	// Grants are the tool names this conversation may run without asking again —
	// per-conversation standing allows, one name each. Like the asks, storage only
	// keeps the value; internal/approvals owns which names may be granted and what
	// a grant unlocks. It disappears with the conversation, because the grant is
	// "for the rest of this chat" and deleting the chat ends it.
	Grants []string `json:"grants,omitempty"`

	// NextSeq is the seq the next append gets, and it is load-bearing: it is not in
	// the field list the ticket named, and a log's counter cannot be recovered from
	// its lines alone. It lives here so a dropped tail line never frees its seq — the
	// counter is moved past that line and synced before the line is cut away, so even a
	// crash inside the recovery cannot hand the lost seq to a later entry. Like a seq, a
	// value near the top of int64 is not supported (see Entry.Seq).
	NextSeq int64 `json:"next_seq"`
}

// Compaction is the record left on a conversation opened by a handoff, written when
// the cut-over happens and never recomputed afterwards: the handoff is stored text
// (see the note on Meta.Continues), and so are the numbers that came back with it.
//
// They are kept because a handoff is the one piece of a conversation nobody can
// check by reading it. "Did the summary fit, and did it replace something much
// longer?" is answerable from these three numbers and from nothing else.
//
// All three are always written, including a zero, and the json tags say so: a consumer
// told "a compacted conversation carries these three" should get three fields back, not
// two and an absence. A first turn that overflowed has no earlier `last_prompt_tokens` to
// copy and records 0, which is the true answer to "what did the conversation measure
// before it was carried on?" — and a router that reported no usage at all leaves
// `handoff_tokens` at 0 rather than the reader guessing whether nobody asked or nobody
// answered.
type Compaction struct {
	// Method is the compaction method that wrote the handoff — what
	// compaction.method said when the cut-over ran, recorded rather than read back:
	// a handoff written with `tool` stays in a conversation after the deployment
	// moves to `text`.
	Method string `json:"method"`

	// FromPromptTokens is the continued conversation's last_prompt_tokens at the
	// moment of the cut-over: the router's own count of the history the handoff
	// replaces. It is copied rather than read from the old conversation on demand
	// because that number is replaced by every later call, and the comparison a
	// person wants is the one against what this handoff replaced.
	FromPromptTokens int `json:"from_prompt_tokens"`

	// HandoffTokens is usage.completion_tokens of the call that wrote the handoff —
	// the router's count of the handoff text itself, which is what the 500-token
	// request is measured against. A handoff over it is stored as it stands and
	// logged, not cut (see internal/compact).
	//
	// It is the router's count of what the call wrote, which on a router that thinks
	// out loud is more than the text stored: such a router counts its reasoning tokens
	// in `completion_tokens`, so this number can exceed the handoff it describes and the
	// over-cap line can fire on a handoff that is not actually over cap. The number is
	// still the one the request was measured against, and it is reported rather than
	// corrected here — see internal/compact's note on the same figure.
	HandoffTokens int `json:"handoff_tokens"`
}

// PendingAction is one tool call recorded and waiting for the person to allow or
// decline it. The fields are the whole record: the tool name, the exact arguments
// bytes as the model wrote them, the project or ticket ref they point at, the
// conversation the ask belongs to, when it was asked, and when it stops being
// runnable. Approval binds to what is stored here — a later call with a changed
// field is a different action with its own id — so Arguments is kept as it
// arrived and never re-encoded.
//
// State is "waiting" from the moment the ask is recorded and "running" once the
// person has allowed it and the call is on its way out; a value this file does not
// name is read as waiting. Decided asks leave the list entirely: a decline, an
// execution or an expiry is a line in the log, not a row here.
type PendingAction struct {
	// ID names this ask alone; the decision route acts by it.
	ID string `json:"id"`
	// Tool is the command name as the endpoint spells it.
	Tool string `json:"tool"`
	// Arguments are the model's argument bytes, stored exactly and executed
	// exactly — what was approved is what runs.
	Arguments string `json:"arguments"`
	// Ref is the project or ticket the call points at, read off the arguments for
	// the human line and the audit; empty when the arguments name neither.
	Ref string `json:"ref,omitempty"`
	// Conversation is the conversation the ask belongs to.
	Conversation string `json:"conversation"`
	// Created is when the ask was recorded; Expires when it stops being runnable.
	// A pending ask nobody answers is not a held call forever.
	Created time.Time `json:"created"`
	Expires time.Time `json:"expires"`
	// State is "waiting" or "running"; see the type note.
	State string `json:"state,omitempty"`
}

// Delivery is the delivery record for one offer's answer. Status and retry counts
// are the notifier's business; the shape lives here because meta.json does.
type Delivery struct {
	Status    string    `json:"status,omitempty"`
	Attempts  int       `json:"attempts,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
	LastError string    `json:"last_error,omitempty"`
}
