// Package sources is the source event protocol: what a source may post into a
// conversation, and what that post lands as.
//
// Two kinds exist and only two. A `choice` is an offer — a question with buttons —
// and an `outcome` is the source's closing statement about an offer whose question
// has been answered. Anything else is refused naming `kind`, and no third kind is
// added by a ticket that did not ask for one: the request struct is decoded with
// DisallowUnknownFields, so a source cannot put arbitrary text into a conversation
// by inventing a field either. Between those two rules, the set of things a source
// can say is closed, and that is what makes a registered source a trusted one —
// see the note on Post's author.
//
// A source names a conversation with its own session key rather than with an
// internal id, so it never has to remember ours; Post resolves `(token, session)` to
// exactly one conversation, opening it on the first `choice` for that pair and never
// on an `outcome`. Two tokens posting the same session string get two conversations:
// the pair is the key, not the string.
//
// What a source calls that conversation is its own business, and it can change: Repoint
// moves a session key from one string to another when the source's id for the run
// changes under it, which rewrites one meta field, leaves the conversation the same
// conversation with the same log, and lets the retired string go on resolving to it.
// What a re-point refuses, and what it leaves behind, is under Repoint.

// An event's `event_id` is its idempotency key within that conversation, and it is
// stored twice over: as the appended entry's id, which is how a replay is recognised,
// and — for a `choice` — as the offer's id, which is how the source, the person's
// answer and the notifier all name the offer the event created.
//
// Nothing here speaks HTTP. Post takes a store and the subject the bearer token
// authenticated as, and the server turns what comes back into a status: a
// *FieldError is a 400 and already names the field, ErrNoOffer and ErrNoSession are
// 404s, a *ConflictError and a *SessionTakenError are 409s — each of them says its own
// reason in terms of ids, so each is safe to answer with. Errors of storage's own may
// quote a path under the store root, so they are for a log instead.
package sources

import (
	"fmt"
	"net"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"orc.man/internal/store"
)

// The two kinds a source may post. Nothing else validates, and nothing else is
// coming: a third way a source can speak is a change to a conversation's shape and
// needs its own ticket.
const (
	// KindChoice is an offer: a prompt and one to eight buttons, one live at a time.
	KindChoice = "choice"
	// KindOutcome is the source's report on an answered offer. It appends as an
	// assistant entry, which is to say the source speaks with the app's voice.
	KindOutcome = "outcome"
)

// The size limits of one event. They are the ticket's, and they are what a source
// has to fit inside: a blocked ticket's question and its buttons are a few hundred
// bytes, so a request past these is a client mistake rather than an event.
const (
	// MaxSessionBytes is the longest session key, which is also the longest a
	// conversation's source_session may be.
	MaxSessionBytes = 128
	// MaxEventIDBytes is the longest idempotency key. The ticket set no limit of its
	// own; this one exists because the key is stored verbatim as the appended
	// entry's id, so an unbounded one is an unbounded line in the log.
	MaxEventIDBytes = 64
	// MaxPromptBytes is the longest question on an offer.
	MaxPromptBytes = 4 << 10
	// MaxTextBytes is the longest outcome statement.
	MaxTextBytes = 8 << 10
	// MinOptions and MaxOptions bound an offer's buttons. One button is a question
	// with a single way out, which is still a question; zero is a prompt with no
	// answer, which is a message and should have been one.
	MinOptions = 1
	MaxOptions = 8
)

// Event is one source event, in the shape the wire carries. It is the whole schema:
// decoded with DisallowUnknownFields, so a field that is not here is refused rather
// than ignored, and a field of the other kind (a prompt on an outcome) is refused
// too rather than dropped quietly on the floor.
//
// EventID is the idempotency key, per token: post the same one twice and the second
// post returns what the first produced and appends nothing. Session is the source's
// own key for the conversation. Reply asks for a model turn, and DeliverTo is where
// an answer goes back to, which only an authenticated source may ever set — this
// struct is reachable only behind a token, so that rule holds by construction.
type Event struct {
	Session string `json:"session"`
	Kind    string `json:"kind"`
	EventID string `json:"event_id"`

	// The offer. Options keeps the order the buttons were offered in, and the ids
	// are the source's: an answer carries one back.
	Prompt  string         `json:"prompt,omitempty"`
	Options []store.Option `json:"options,omitempty"`
	Reply   bool           `json:"reply,omitempty"`

	// The outcome: which offer it closes, and what became of it.
	OfferID string `json:"offer_id,omitempty"`
	Text    string `json:"text,omitempty"`

	DeliverTo string `json:"deliver_to,omitempty"`
}

// Trimmed is the event with the whitespace trimmed off the text a person reads —
// the prompt, the outcome, each button's label and detail. The session, the kind
// and the ids are keys and are left exactly as they arrived: trimming a session key
// would silently point the same source at a different conversation, and the shape
// of a key is checked rather than tidied (see checkSession).
//
// It returns a copy with its own options slice rather than editing the caller's, so
// the event a handler decoded and the event that landed in the log cannot disagree.
func (e Event) Trimmed() Event {
	out := e
	out.Prompt = strings.TrimSpace(e.Prompt)
	out.Text = strings.TrimSpace(e.Text)
	if e.Options != nil {
		out.Options = make([]store.Option, len(e.Options))
		for i, o := range e.Options {
			o.Name = strings.TrimSpace(o.Name)
			o.Detail = strings.TrimSpace(o.Detail)
			out.Options[i] = o
		}
	}
	return out
}

// FieldError is a request field a source got wrong, and the only rejection that
// names one: the field is the JSON name, so the message a source reads is the key
// in the body it sent.
type FieldError struct {
	Field  string
	Reason string
}

func (e *FieldError) Error() string { return e.Field + ": " + e.Reason }

// fieldError builds one. The format string is the whole reason, so the field name
// appears once and at the front.
func fieldError(field, format string, v ...any) *FieldError {
	return &FieldError{Field: field, Reason: fmt.Sprintf(format, v...)}
}

// Validate checks the event and names the first field that fails. Order is the
// order a source can act on: the kind first, because everything else is decided by
// it; then the two keys (the conversation's and this event's own); then the fields
// of the kind asked for.
//
// It checks the event as it stands; Post trims it first (see Trimmed), so a padded
// prompt is measured on what would actually be stored.
func (e *Event) Validate() error {
	switch e.Kind {
	case KindChoice, KindOutcome:
	default:
		return fieldError("kind", "%q is not one of %s, %s", e.Kind, KindChoice, KindOutcome)
	}

	if err := checkSession(e.Session); err != nil {
		return err
	}
	if err := checkEventID(e.EventID); err != nil {
		return err
	}

	if e.Kind == KindChoice {
		return e.validateChoice()
	}
	return e.validateOutcome()
}

// validateChoice checks an offer: the question, the buttons, and where the answer
// goes back to. The outcome's fields are refused on it rather than ignored — a body
// carrying both a prompt and a closing statement means something, and guessing which
// half the source meant is not this API's to do.
func (e *Event) validateChoice() error {
	if e.OfferID != "" {
		return fieldError("offer_id", "names an offer to close and belongs on an %s, not on the offer itself", KindOutcome)
	}
	if e.Text != "" {
		return fieldError("text", "is an outcome's statement and belongs on an %s, not on an offer", KindOutcome)
	}

	if e.Prompt == "" {
		return fieldError("prompt", "is required")
	}
	if len(e.Prompt) > MaxPromptBytes {
		return fieldError("prompt", "is %d bytes, over the %d-byte limit", len(e.Prompt), MaxPromptBytes)
	}

	if len(e.Options) < MinOptions {
		return fieldError("options", "needs at least %d", MinOptions)
	}
	if len(e.Options) > MaxOptions {
		return fieldError("options", "holds %d, over the %d it accepts", len(e.Options), MaxOptions)
	}
	seen := make(map[string]bool, len(e.Options))
	for i, o := range e.Options {
		if o.ID == "" {
			return fieldError(fmt.Sprintf("options[%d].id", i), "is required")
		}
		if seen[o.ID] {
			return fieldError(fmt.Sprintf("options[%d].id", i), "%q is already an option of this offer", o.ID)
		}
		seen[o.ID] = true
		if o.Name == "" {
			return fieldError(fmt.Sprintf("options[%d].name", i), "is required")
		}
	}

	return CheckDeliverTo(e.DeliverTo)
}

// validateOutcome checks a closing statement: which offer it closes, and what it
// says. Whether that offer exists, has been answered, and has not already been
// closed is a question about the conversation rather than about the body, so Post
// answers those; this answers only what a source can fix without reading the log.
func (e *Event) validateOutcome() error {
	if e.Prompt != "" {
		return fieldError("prompt", "belongs on a %s, not on the outcome of one", KindChoice)
	}
	if len(e.Options) > 0 {
		return fieldError("options", "belong on a %s, not on the outcome of one", KindChoice)
	}
	if e.DeliverTo != "" {
		return fieldError("deliver_to", "is where an answer goes and belongs on a %s; an outcome is the answer coming back", KindChoice)
	}

	if e.OfferID == "" {
		return fieldError("offer_id", "is required: it names the offer this closes")
	}
	if e.Text == "" {
		return fieldError("text", "is required")
	}
	if len(e.Text) > MaxTextBytes {
		return fieldError("text", "is %d bytes, over the %d-byte limit", len(e.Text), MaxTextBytes)
	}
	return nil
}

// checkSession checks the source's own key for a conversation: 1..128 bytes of
// printable text, with no whitespace in it at all. Whitespace is refused rather than
// trimmed because the string is a key — a trailing space that silently opened a
// second conversation, or one that was quietly dropped and re-pointed the source at
// somebody else's, are both worse answers than one that says so at the time it was
// typed.
func checkSession(s string) error { return checkSessionKey("session", s) }

// checkSessionKey is checkSession under the field name the request carries the string
// as: an event's is `session`, a re-point's are `from` and `to`. One rule, naming
// whichever half of the body broke it.
func checkSessionKey(field, s string) error {
	switch {
	case s == "":
		return fieldError(field, "is required")
	case len(s) > MaxSessionBytes:
		return fieldError(field, "is %d bytes, over the %d-byte limit", len(s), MaxSessionBytes)
	case !plainKey(s):
		return fieldError(field, "must be %d bytes of printable text with no whitespace", MaxSessionBytes)
	}
	return nil
}

// checkEventID checks the per-token idempotency key. The ticket set no shape for
// it; it gets the session's, because it is stored verbatim as the appended entry's
// id and because an empty one would make every event of a token a replay of the
// last.
func checkEventID(s string) error {
	switch {
	case s == "":
		return fieldError("event_id", "is required: it is what a retry is recognised by")
	case len(s) > MaxEventIDBytes:
		return fieldError("event_id", "is %d bytes, over the %d-byte limit", len(s), MaxEventIDBytes)
	case !plainKey(s):
		return fieldError("event_id", "must be printable text with no whitespace")
	}
	return nil
}

// plainKey reports a string of printable text holding no whitespace: the shape of
// the two keys, which are stored as they arrive and are looked up by equality.
func plainKey(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsSpace(r) || !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

// CheckDeliverTo checks where an answer will be POSTed back to. What is checked is
// the shape: http or https, a host, no userinfo, no whitespace anywhere in the
// string. A callback that is a typo fails at delivery time, far from the event that
// carried it and with only a delivery log to explain the missing answer, so the
// cheap checks happen on the way in.
//
// What is deliberately not checked is where the host is. Private and VPN ranges are
// not filtered out: a VPS reaches the harness over the VPN, and that address is the
// whole point of the field (deliver-choice-answers-0099577f). This app listens on
// loopback today and the source may well be the machine next door; a filter that
// refused RFC1918 would refuse the deployment the feature exists for.
//
// localhost and host.docker.internal do pass, and DeliverToLocalHost says why a
// source that used them should expect its answer never to arrive: those names mean
// something only when the source and the app share one machine.
func CheckDeliverTo(raw string) error {
	if raw == "" {
		return nil
	}
	if strings.IndexFunc(raw, unicode.IsSpace) >= 0 {
		return fieldError("deliver_to", "must not contain whitespace")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fieldError("deliver_to", "is not a URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fieldError("deliver_to", "must be http or https, not %q", u.Scheme)
	}
	if u.Host == "" {
		return fieldError("deliver_to", "must name a host")
	}
	if u.User != nil {
		return fieldError("deliver_to", "must not carry credentials in the URL")
	}
	return nil
}

// DeliverToLocalHost reports a deliver_to that names the machine it is typed on:
// loopback, or the Docker Desktop name for the host container. It is a valid address
// and stays valid — a source running beside the app needs it — but from anywhere
// else it reaches the source's own box, so the server logs one line about it rather
// than refusing. A source that meant its VPN address and typed localhost gets an
// offer whose answer goes nowhere, and this is the only place that can say so.
func DeliverToLocalHost(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.Trim(u.Hostname(), "[]"))
	switch host {
	case "localhost", "host.docker.internal":
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
