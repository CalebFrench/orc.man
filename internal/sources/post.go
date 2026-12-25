// Posting an event: resolving the source's session key to one conversation,
// recognising a replay, and writing what the event is.

package sources

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"orc.man/internal/store"
)

// mu serialises the read-decide-write of one event — and of one session re-point, see
// Repoint — against every other one in this process, across conversations.
//
// Two things need it and neither is the store's problem to solve. The first is a
// replayed event_id: recognising one means reading the log and appending only if the
// key was not there, which the store's per-conversation lock does not cover, since
// Append is a second lock acquisition after the read. The second is a session seen
// for the first time: resolve-then-create would otherwise hand one session two
// conversations, and a session that names two conversations is a source whose next
// three events land in whichever the scan reached first.
//
// One mutex for the whole package rather than one per conversation is a choice made
// at this size on purpose: a source posts an event when a ticket moves, not per
// keystroke, and the model turn `reply` asks for is deliberately started after the
// lock goes back (see Post), so the turn a call takes minutes for never holds it.
var mu sync.Mutex

// Result is what a posted event produced.
//
// ConversationID is set whenever a conversation was resolved for the event — which
// includes the posts that were refused, so the reply can name the conversation the
// source's own key led to. OfferID and EntrySeq identify what the event became: the
// offer's own id and seq for a choice, the offer it closes and the outcome's seq for
// an outcome. A reused event reports the pair the first post produced, not a new one.
type Result struct {
	ConversationID string
	OfferID        string
	EntrySeq       int64

	// Kind echoes the event's, so a caller does not re-read the body to know what
	// landed.
	Kind string

	// Reply says a model turn was asked for and is not running yet. It is false for
	// a reused event: the first post started that turn, and a retry of a lost
	// response must not ask the model the same question twice.
	Reply bool

	// Prompt is the offer's question, for the turn Reply asks for. It is empty for
	// an outcome, whose text the projection already carries as the result of the
	// round-trip it closes.
	Prompt string

	// Reused reports that this event_id was already in the conversation, so nothing
	// was appended and the figures above are the ones the first post returned.
	Reused bool
}

// UnknownOfferError is an outcome naming an offer this conversation does not hold.
// It is 404's: the conversation is there and the thing it is being told about is not.
type UnknownOfferError struct {
	Conversation string
	OfferID      string
}

// ErrNoOffer is what errors.As sees on an UnknownOfferError.
var ErrNoOffer = errors.New("no offer with that id in this conversation")

// ErrNoSession is what errors.As sees on an UnknownSessionError.
var ErrNoSession = errors.New("no conversation of this source under that session key")

// UnknownSessionError is an outcome carrying a session key this source has never
// posted an offer with. It is 404's, and it is why an outcome does not open a
// conversation: an offer to close is a thing that already happened, so a session with
// no conversation here cannot hold one, and creating an empty conversation to refuse it
// in would leave a row in a person's list as the only trace of an event that did
// nothing. A `choice` creates, because a choice is the event that starts a run.
type UnknownSessionError struct{ Session string }

func (e *UnknownSessionError) Error() string {
	return fmt.Sprintf("session %s: no conversation of this source to close an offer in", e.Session)
}

func (e *UnknownSessionError) Unwrap() error { return ErrNoSession }

func (e *UnknownOfferError) Error() string {
	return fmt.Sprintf("offer %s in conversation %s: no such offer", e.OfferID, e.Conversation)
}

func (e *UnknownOfferError) Unwrap() error { return ErrNoOffer }

// ConflictError is an event the conversation cannot take as it stands: 409, with the
// reason in words a source can act on. These messages are this package's own and
// carry ids and nothing else, so unlike a storage failure they are safe to answer
// with verbatim.
type ConflictError struct {
	Conversation string
	OfferID      string
	Reason       string
}

func (e *ConflictError) Error() string {
	return fmt.Sprintf("offer %s in conversation %s: %s", e.OfferID, e.Conversation, e.Reason)
}

// StatusSuperseded is the delivery record an unanswered offer gets when a newer
// offer replaces it. It is the one status this package writes: the rest of the
// vocabulary is the notifier's (deliver-choice-answers-0099577f), and it should read
// this one as "nothing is going back to the source about this offer", because nobody
// answered it.
const StatusSuperseded = "superseded"

// resolve answers the pair a source is identified by: the authenticated subject and
// the session key it calls this conversation. It is a scan of the metas' source_session
// and source_aliases fields, which are the whole index — the number of conversations one
// source has is small and so is the number of conversations, and a scan of local files
// beats an index nobody has measured the need for; the aliases ride the same scan, being
// a handful of strings on a meta that is being read anyway. If it ever measurably hurts,
// put the index here rather than in the store, which knows nothing about sessions.
//
// This and open run with the package lock held, by Post, which spans a whole event:
// which conversation it belongs to, what is already in it, what follows from that, and
// the write. Without that span two sources can both be told they opened a session, and
// a retry can be checked against a log that has not been written yet.
//
// It returns store.ErrNotFound when no conversation of this source carries the session,
// and the first match in List's order when more than one does. Post cannot produce two
// live keys for one subject — it creates under the lock, and Repoint refuses a target a
// conversation of that subject already answers to — so the tie-break only has to be
// deterministic, not clever.
//
// A conversation answers by its live key first and by an alias second. Live wins because
// a live key is a claim made the ordinary way, by an event or by a re-point that was
// refused if anyone else in the namespace answered to that string, while an alias is only
// the trace a conversation left of where it used to be. For a string any re-point
// produced the two cannot both answer, since a re-point refuses a target another
// conversation of that token answers to — live or retired — so within one token's
// namespace a string addresses at most one conversation however it is held, and the
// ordering is what keeps a meta edited by hand from making an event's destination
// ambiguous.
func resolve(st *store.Store, subject, session string) (*store.Meta, error) {
	res, err := st.List()
	if err != nil {
		return nil, err
	}
	for _, m := range res.Metas {
		if m.Owner == subject && m.SourceSession == session {
			found := m
			return &found, nil
		}
	}
	for _, m := range res.Metas {
		if m.Owner == subject && aliasedTo(m, session) {
			found := m
			return &found, nil
		}
	}
	return nil, fmt.Errorf("%w: session %s of %s", store.ErrNotFound, session, subject)
}

// aliasedTo reports whether this conversation answers to a session string it no longer
// holds live: an alias left by a re-point, and one that still names the key this
// conversation holds now. An entry whose value has fallen behind the live key is a
// leftover of a move that went somewhere else and resolves nothing — which is what
// keeps a run of re-points a flat record instead of a trail of stale strings that
// resolve half-way.
func aliasedTo(m store.Meta, session string) bool {
	live, ok := m.SourceAliases[session]
	return ok && live == m.SourceSession
}

// open resolves the pair and opens a conversation under that session key when there is
// none, which is what an event from a source that has never posted before needs. Title
// is for the new conversation only; an existing one keeps its own.
func open(st *store.Store, subject, session, title string) (*store.Meta, error) {
	m, err := resolve(st, subject, session)
	if err == nil {
		return m, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	return st.Create(store.NewConversation{Title: title, Owner: subject, SourceSession: session})
}

// Post writes one event into the conversation the source's session key names, and
// reports what it became. A `choice` opens that conversation when the pair has never
// been seen, because a choice is the event that starts a run; an `outcome` does not,
// because an outcome reports on a choice and a session with no conversation here cannot
// hold one — it gets ErrNoSession and leaves nothing behind (see UnknownSessionError).
//
// # What lands
//
// A `choice` appends the choice entry — the offer — with author `token:<name>`, the
// source's own option ids, and the event's own id as the offer id. It becomes the
// conversation's live offer, and the offer it replaces is recorded as superseded on
// the meta while both entries stay in the log exactly as they were: the log is a
// history, and being replaced is not the same as having been wrong.
//
// An `outcome` appends `role: assistant`, `author: token:<name>` and `offer_id` set —
// the flat entry already has that field for every role, so an outcome needs nothing
// new from storage. It is the source speaking with the app's voice, and that
// equivalence is the reason a registered source is a trusted one: nothing later
// reading the log can tell the two apart, and nothing re-checks it.
//
// `reply` is recorded on the offer and is not acted on here. Post only says that a
// turn was asked for (Result.Reply); whoever started it would otherwise hold this
// package's lock and the caller's request open for the length of a model call.
//
// # The event_id, and what a replay does
//
// The event_id becomes the appended entry's own id, which is what makes a retry
// recognisable: post the same key again and the entry already there is found, nothing
// is written, and the answer is the offer id and seq the first post got, with
// Result.Reused set. That is 200 rather than an error because a source retrying after
// a response it could not read is asking the same question, and the honest answer is
// the one it got. A replay also does not re-request the model turn.
//
// The scope of that key is one conversation, and a conversation belongs to one token,
// so it is per token in every case that matters: two tokens posting the same key are
// in different conversations and neither sees the other's. The one shape this leaves
// open is one token posting the same event_id under two different session keys, which
// are two conversations and so two events. Nothing a source does to retry its own
// event looks like that — a retry repeats the session along with the key — and a
// source that reused one key for two different things got two things, which is what
// it asked for.
//
// Idempotency rests on the key, so an event whose key was never seen is written even
// if an identical event was posted under another key. Storage does not deduplicate on
// content and this does not either: two events that say the same thing are two events.
//
// One refusal belongs here rather than to the store: an event id that is already some
// other offer's id in this conversation is a conflict. The key becomes an offer id on
// the way in, the store checks one answer per offer and duplicate entry ids and says
// nothing about offer ids colliding, and a log with two offers under one id is one the
// projection refuses to read — so the conversation would stay broken after the event
// that broke it had been answered 200. Post's own ids cannot do this to each other, its
// second sighting of one being a replay found first; the refusal is there because the
// id is caller-supplied and the check is a map lookup.
//
// The scope of an offer id is one conversation, which is the only scope anything reads
// them at, so two sources using the same event id get the same offer id in two
// conversations and neither of them notices.
//
// # Errors
//
// A *FieldError means the body is wrong and names the field; ErrNoOffer and
// ErrNoSession mean the outcome named something that is not here; a *ConflictError means the
// conversation is in a state that cannot take the event — an outcome for an offer
// nobody answered, or a second outcome for one that already has its own. A second
// outcome is a conflict rather than a fourth possibility because the source has
// already said what became of that choice; saying it again is a bug in the source, and
// 409 says so without writing a second ending into the log.
//
// Anything else is storage's, may quote a path under the store root, and is the
// caller's to log rather than echo. Result.ConversationID is filled even alongside
// those, so the line can name the conversation.
func Post(st *store.Store, subject string, ev Event) (Result, error) {
	ev = ev.Trimmed()
	if err := ev.Validate(); err != nil {
		return Result{}, err
	}

	mu.Lock()
	defer mu.Unlock()

	// A choice opens the conversation if this is the first event of the session it
	// names, and an outcome does not (see UnknownSessionError). The title is the
	// default the person's conversations get too: inventing one from the prompt would
	// be this package writing prose into a person's list.
	meta, err := resolve(st, subject, ev.Session)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			return Result{}, err
		}
		if ev.Kind == KindOutcome {
			return Result{}, &UnknownSessionError{Session: ev.Session}
		}
		meta, err = open(st, subject, ev.Session, defaultTitle)
		if err != nil {
			return Result{}, err
		}
	}
	out := Result{ConversationID: meta.ID, Kind: ev.Kind}

	entries, err := st.Read(meta.ID)
	if err != nil {
		return out, err
	}

	// A key already in the log is the same event arriving twice. Its entry is the
	// answer: the offer it named and the seq it landed on, which are exactly what the
	// first post returned — including Reply staying false, so a retry of an event that
	// asked for a model turn does not ask the model a second time.
	//
	// The scan also collects the offer ids the conversation holds, because a choice's
	// event id becomes its offer id: an event whose id is already some other offer's
	// would put two offers under one id, which is a log the projection refuses to read
	// (see transcript.Project). Refusing the event is the cheap fix; a damaged
	// conversation is not fixable from here.
	offerIDs := make(map[string]bool, len(entries))
	for _, e := range entries {
		if e.ID == ev.EventID {
			out.OfferID, out.EntrySeq, out.Reused = e.OfferID, e.Seq, true
			return out, nil
		}
		if e.OfferID != "" {
			offerIDs[e.OfferID] = true
		}
	}
	if ev.Kind == KindChoice && offerIDs[ev.EventID] {
		return out, &ConflictError{Conversation: out.ConversationID, OfferID: ev.EventID,
			Reason: "the conversation already holds an offer with that id, which an event id becomes when it lands"}
	}

	switch ev.Kind {
	case KindChoice:
		return postChoice(st, out, subject, ev, entries)
	case KindOutcome:
		return postOutcome(st, out, subject, ev, entries)
	default:
		// Unreachable: Validate refused any kind that is not one of the two above,
		// and adding a third without extending this switch is the bug this names.
		return out, fieldError("kind", "%q is not handled", ev.Kind)
	}
}

// defaultTitle is the title of a conversation an event opened. The server owns
// the person's titles — an untitled create is named by internal/naming — and
// this one package needs one for the conversation a first event brings with it:
// a source keys its conversations by its own session, never by a title, so this
// plain label is all it is, and drawing names is the create endpoint's job, not
// the event post's.
const defaultTitle = "general"

// postChoice appends an offer and moves the conversation's live offer to it.
func postChoice(st *store.Store, out Result, subject string, ev Event, entries []store.Entry) (Result, error) {
	offer, err := st.Append(out.ConversationID, store.Entry{
		// The event id is both the entry's id and the offer's. As the entry id it is
		// what makes a replay findable (see Post); as the offer id it means a source
		// knows what its own event is called without reading the answer back, so an
		// outcome, an answer or a delivery retry can name the offer from the event it
		// already has. The id an application offer gets is minted here instead, because
		// the model naming its own question gives no caller a key to hold on to.
		ID:        ev.EventID,
		Role:      store.RoleChoice,
		Author:    subject,
		OfferID:   ev.EventID,
		Prompt:    ev.Prompt,
		Options:   ev.Options,
		Reply:     ev.Reply,
		DeliverTo: ev.DeliverTo,
	})
	if err != nil {
		return out, err
	}

	if err := supersede(st, out.ConversationID, offer.OfferID, entries); err != nil {
		// The offer is in the log; only the meta's pointer did not move. That is a
		// live offer the projection still reads correctly (it takes liveness from
		// the log) and an answer the endpoint may refuse as superseded, so it is
		// worth a log line and not worth pretending the event failed.
		return out, err
	}

	out.OfferID, out.EntrySeq, out.Reply, out.Prompt = offer.OfferID, offer.Seq, ev.Reply, ev.Prompt
	return out, nil
}

// supersede points meta.live_offer at the new offer and records the one it replaces
// as superseded, in one UpdateMeta so a reader sees either the old pointer or the
// new one along with its record.
//
// The previous offer is marked only when it is still waiting on an answer — the log
// read before the append says whether an answer landed for it — and only when it has
// no delivery record of its own, because a record already there is the notifier's
// state about a delivery and this package has no business overwriting that. An offer
// that was answered is not superseded by anything: it finished.
//
// The answered set is read from the entries this Post read a moment ago, and the
// answer endpoint runs outside this package's lock, so an answer that lands in
// between is the window this leaves: the offer gets marked superseded alongside the
// answer it in fact received. The projection reads the answer from the log and is
// unaffected; what is wrong is a delivery record saying nothing will be sent, which
// the notifier's own record of the answer will contradict. Fixing it means an answer
// that marks its own offer in the same lock, which is the notifier ticket's to take.
func supersede(st *store.Store, convID, newOfferID string, entries []store.Entry) error {
	answered := make(map[string]bool, len(entries))
	for _, e := range entries {
		if e.AnswerTo != "" {
			answered[e.AnswerTo] = true
		}
	}

	return st.UpdateMeta(convID, func(m *store.Meta) error {
		prev := m.LiveOffer
		if prev != "" && prev != newOfferID && !answered[prev] {
			if m.Deliveries == nil {
				m.Deliveries = map[string]store.Delivery{}
			}
			if _, ok := m.Deliveries[prev]; !ok {
				m.Deliveries[prev] = store.Delivery{
					Status:    StatusSuperseded,
					UpdatedAt: time.Now().UTC(),
				}
			}
		}
		m.LiveOffer = newOfferID
		return nil
	})
}

// postOutcome appends a source's closing statement about an answered offer.
//
// The three refusals are the ticket's: the offer has to exist in this conversation,
// it has to have been answered, and it has to not have been closed already. The
// second one is why an unanswered offer is dropped by the projection — a closing
// statement with no answer before it would be an ending with no beginning, and the
// transcript would have to invent the question it reports on.
func postOutcome(st *store.Store, out Result, subject string, ev Event, entries []store.Entry) (Result, error) {
	var (
		found    bool
		answered bool
		closed   bool
	)
	for _, e := range entries {
		switch {
		case e.Role == store.RoleChoice && e.OfferID == ev.OfferID:
			found = true
		case e.AnswerTo == ev.OfferID:
			answered = true
		case e.OfferID == ev.OfferID:
			// Any other entry naming this offer is a report on it, and there is
			// already one.
			closed = true
		}
	}

	switch {
	case !found:
		return out, &UnknownOfferError{Conversation: out.ConversationID, OfferID: ev.OfferID}
	case !answered:
		return out, &ConflictError{Conversation: out.ConversationID, OfferID: ev.OfferID,
			Reason: "nothing has answered it, so there is no choice for this to report on"}
	case closed:
		return out, &ConflictError{Conversation: out.ConversationID, OfferID: ev.OfferID,
			Reason: "this offer has already been closed by an outcome"}
	}

	e, err := st.Append(out.ConversationID, store.Entry{
		ID:      ev.EventID,
		Role:    store.RoleAssistant,
		Author:  subject,
		OfferID: ev.OfferID,
		Content: ev.Text,
	})
	if err != nil {
		return out, err
	}
	out.OfferID, out.EntrySeq, out.Reply = ev.OfferID, e.Seq, ev.Reply
	return out, nil
}
