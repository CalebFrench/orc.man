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

	// Model overrides the configured default model for this conversation.
	Model string `json:"model,omitempty"`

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

	// NextSeq is the seq the next append gets, and it is load-bearing: it is not in
	// the field list the ticket named, and a log's counter cannot be recovered from
	// its lines alone. It lives here so a dropped tail line never frees its seq — the
	// counter is moved past that line and synced before the line is cut away, so even a
	// crash inside the recovery cannot hand the lost seq to a later entry. Like a seq, a
	// value near the top of int64 is not supported (see Entry.Seq).
	NextSeq int64 `json:"next_seq"`
}

// Delivery is the delivery record for one offer's answer. Status and retry counts
// are the notifier's business; the shape lives here because meta.json does.
type Delivery struct {
	Status    string    `json:"status,omitempty"`
	Attempts  int       `json:"attempts,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
	LastError string    `json:"last_error,omitempty"`
}
