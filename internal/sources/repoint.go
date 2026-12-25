// Re-pointing a session key: what happens when a source's own id for a conversation
// changes under the conversation — an orc.ai run renamed, a task re-keyed — and the
// history stays where it is.

package sources

import (
	"errors"
	"fmt"

	"orc.man/internal/store"
)

// RepointResult is what a re-point produced: the conversation whose key moved, the two
// keys, and whether the old one still resolves.
//
// The conversation id is the point of the reply: it did not change, and it is the thing
// a source that renamed itself was worried about.
type RepointResult struct {
	ConversationID string
	From           string
	To             string

	// Aliased reports that `from` was left resolving to the same conversation instead
	// of dropping out of use. It is true in this version and it is a field rather than
	// a constant because it is a decision about cost, not a law (see Repoint).
	Aliased bool
}

// ErrSessionTaken is what errors.Is sees on a SessionTakenError.
var ErrSessionTaken = errors.New("that session key already belongs to a conversation of this source")

// SessionTakenError is a re-point onto a session string this token already answers with,
// on a different conversation. It is 409 and it names both conversation ids, because the
// alternative is two conversations answering one key with nothing decided about which
// one an event belongs to — resolve takes the first it finds, which would leave the
// answer to a source's own naming accident up to the order a directory read came back
// in. The source has to say which conversation the new string belongs to; the way to
// get there is to re-point the other one somewhere else first.
type SessionTakenError struct {
	From, To         string
	FromConv, ToConv string
}

func (e *SessionTakenError) Error() string {
	return fmt.Sprintf("session %s is already conversation %s of this source: conversation %s, under session %s, cannot be pointed at it",
		e.To, e.ToConv, e.FromConv, e.From)
}

func (e *SessionTakenError) Unwrap() error { return ErrSessionTaken }

// Repoint moves the conversation this subject answers to under `from` on to `to`, and
// leaves `from` resolving to the same conversation as an alias.
//
// What does not move is the point of the endpoint. The conversation id is what it was,
// the log is not opened at all — the re-point is one meta rewrite — and the person's
// list, title, offers and delivery records are untouched, because none of them are
// keyed on the source's string. A source's id changing under a conversation is a rename,
// not a move.
//
// # The alias, and why this version keeps one
//
// Dropping `from` would be the smaller change, and a source that re-points and then
// posts the old key would get a clean 404 instead of a conversation. It is also the
// more dangerous one: the source that re-points is the source that then posts, so a
// re-point that retired the old key would make a half-finished rename — a re-point
// stored, the rename not, a retry under the old key — open a second empty conversation
// for a run that has a whole history somewhere else. `resolve` already reads every meta
// of this subject on its way past, so the alias costs one field on `store.Meta`, the
// second lookup in `resolve`, and the few lines below that keep the record flat. Both
// keys therefore resolve, which is the cheaper of the two answers here and the one this
// version gives; `Aliased` is how the reply says so without a reader having to know.
//
// # Re-pointing twice
//
// a→b then b→c leaves one live key, c, and aliases a→c and b→c: the move rewrites every
// alias that named the key it replaced. Nothing chains, so nothing resolves back to a
// string this conversation gave up three renames ago; an alias whose value has fallen
// behind the live key resolves nothing at all (see aliasedTo), which is the failure mode
// the rewrite exists to prevent rather than something a reader has to tolerate.
//
// `from` equal to `to` is the no-op a retry of a re-point whose response was lost wants:
// the key already is the one asked for, so nothing is written — not even an alias of a
// key for itself — and the conversation is the answer, with `Aliased` false because the
// key given up is none.
//
// The two keys are checked by the session's own rule (see checkSessionKey) rather than
// tidied: a key with whitespace in it is a mistake about which string was meant, not a
// string to store anyway.
//
// Errors: a *FieldError naming `from` or `to`; ErrNoSession
// when this subject has no conversation under `from`; *SessionTakenError when another
// conversation of this subject already answers to `to`. Anything else is storage's.
func Repoint(st *store.Store, subject, from, to string) (RepointResult, error) {
	if err := checkSessionKey("from", from); err != nil {
		return RepointResult{}, err
	}
	if err := checkSessionKey("to", to); err != nil {
		return RepointResult{}, err
	}

	// The package lock, for the same reason Post takes it: this reads which
	// conversations exist under which keys and then writes one of them, and an event
	// resolving its session between the two would be deciding against a mapping that is
	// about to change.
	mu.Lock()
	defer mu.Unlock()

	// resolve, the same reader an event goes through, so `from` means exactly what a
	// posted `session` means: this subject's live key, or a key it retired by an earlier
	// re-point. A source retrying a re-point whose response it could not read is holding
	// the old string, and that retry lands below as the no-op it is.
	src, err := resolve(st, subject, from)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			return RepointResult{}, err
		}
		// ErrNoSession, the same 404 an outcome under a session nobody opened gets, and
		// deliberately no different for a key that exists under some other token: which
		// strings other sources are using is not this one's to learn.
		return RepointResult{}, fmt.Errorf("session %s: %w", from, ErrNoSession)
	}
	out := RepointResult{ConversationID: src.ID, From: from, To: to}
	if from == to {
		return out, nil
	}

	// A target some other conversation of this subject answers to — live, or by an alias
	// still naming that conversation's live key — is the collision: taking it would put
	// two conversations behind one string either way.
	res, err := st.List()
	if err != nil {
		return out, err
	}
	for _, m := range res.Metas {
		if m.Owner == subject && m.ID != src.ID && aliasedToOrLive(m, to) {
			return out, &SessionTakenError{From: from, To: to, FromConv: src.ID, ToConv: m.ID}
		}
	}

	if err := st.UpdateMeta(src.ID, func(m *store.Meta) error {
		prev := m.SourceSession
		if prev == to {
			return nil // already where it is being asked to go
		}
		if prev != "" {
			if m.SourceAliases == nil {
				m.SourceAliases = map[string]string{}
			}
			for old, live := range m.SourceAliases {
				switch {
				case old == to:
					// The key being moved to cannot also stand as an alias of itself:
					// re-pointing b→a makes `a` the live key, not a retired one.
					delete(m.SourceAliases, old)
				case live == prev:
					// Every alias follows the move, so each names the key live now and
					// none dangles at a string this conversation gave up: a→b then b→c
					// leaves a→c, which is one hop and not a chain.
					m.SourceAliases[old] = to
				}
			}
			m.SourceAliases[prev] = to
		}
		m.SourceSession = to
		return nil
	}); err != nil {
		return out, err
	}

	out.Aliased = true
	return out, nil
}

// aliasedToOrLive reports whether this conversation answers to the session string at
// all, live or by an alias still pointing at its live key.
func aliasedToOrLive(m store.Meta, session string) bool {
	return m.SourceSession == session || aliasedTo(m, session)
}
