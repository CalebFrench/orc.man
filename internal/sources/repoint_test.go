package sources

// Tests for re-pointing a session key: the conversation it moves and the conversation
// it leaves alone, the log it must not touch, the namespace it cannot cross, the
// collision it refuses, and what two re-points in a row leave behind.

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"orc.man/internal/store"
)

// storeAt is newStore with the directory it is rooted at, for the assertions that read
// what is on disk: "the log is untouched" is a fact about a file.
func storeAt(t *testing.T) (*store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	st := store.New(dir)
	st.Warn = func(string, ...any) {}
	return st, dir
}

// logBytes is the raw log file. The path is the store's layout written out here on
// purpose: a re-point that rewrote, truncated or re-created the log would have to be
// caught by something other than the store's own reading of it.
func logBytes(t *testing.T, dir, id string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "conversations", id, "log.jsonl"))
	if err != nil {
		t.Fatalf("read the log of %s: %v", id, err)
	}
	return b
}

// repoint re-points a key and returns what it produced, failing the test on any refusal.
func repoint(t *testing.T, st *store.Store, subject, from, to string) RepointResult {
	t.Helper()
	res, err := Repoint(st, subject, from, to)
	if err != nil {
		t.Fatalf("Repoint(%s → %s): %v", from, to, err)
	}
	return res
}

func TestRepointMovesTheKeyAndNothingElse(t *testing.T) {
	st, dir := storeAt(t)
	opened := post(t, st, valid())
	before := logBytes(t, dir, opened.ConversationID)

	const to = "orc.ai/run-1f00d"
	res := repoint(t, st, testSubject, valid().Session, to)

	if res.ConversationID != opened.ConversationID {
		t.Errorf("re-point moved the conversation to %s, want %s: a rename keeps its id",
			res.ConversationID, opened.ConversationID)
	}
	if res.From != valid().Session || res.To != to {
		t.Errorf("reply says %s → %s, want %s → %s", res.From, res.To, valid().Session, to)
	}
	if !res.Aliased {
		t.Error("aliased = false, want true: this version keeps the old key resolving")
	}
	if after := logBytes(t, dir, opened.ConversationID); !bytes.Equal(before, after) {
		t.Errorf("the log changed under the re-point:\n before %q\n\tafter %q", before, after)
	}

	m := meta(t, st, opened.ConversationID)
	if m.SourceSession != to {
		t.Errorf("source_session = %q, want %q", m.SourceSession, to)
	}
	if m.Owner != testSubject {
		t.Errorf("owner = %q, want it unchanged at %q", m.Owner, testSubject)
	}
	if got := m.SourceAliases; len(got) != 1 || got[valid().Session] != to {
		t.Errorf("source_aliases = %v, want the old key mapped to %q", got, to)
	}

	// The next event of the session lands where the first did, and no second
	// conversation opened to receive it.
	next := post(t, st, Event{
		Session: to, Kind: KindChoice, EventID: "d4e8",
		Prompt: "Still the same run: which now?", Options: []store.Option{{ID: "merge", Name: "Merge"}},
	})
	if next.ConversationID != opened.ConversationID {
		t.Errorf("an event under the new key went to %s, want %s", next.ConversationID, opened.ConversationID)
	}
	if n := conversations(t, st); n != 1 {
		t.Errorf("the re-point and the event after it left %d conversations, want one", n)
	}
	if got := len(entries(t, st, opened.ConversationID)); got != 2 {
		t.Errorf("the log holds %d entries, want the offer and the one after the re-point", got)
	}
}

// Both keys resolve to one conversation id: the old one costs a field on the meta and
// the lookup that reads it, and it is what keeps a half-finished rename — a re-point
// stored, a retry posted under the string the source still holds — from opening an empty
// second conversation for a run that has a whole history elsewhere.
func TestRepointLeavesTheOldKeyResolving(t *testing.T) {
	st, _ := storeAt(t)
	opened := post(t, st, valid())
	repoint(t, st, testSubject, valid().Session, "orc.ai/run-1f00d")

	viaOld, err := resolve(st, testSubject, valid().Session)
	if err != nil {
		t.Fatalf("resolve under the old key: %v", err)
	}
	viaNew, err := resolve(st, testSubject, "orc.ai/run-1f00d")
	if err != nil {
		t.Fatalf("resolve under the new key: %v", err)
	}
	if viaOld.ID != opened.ConversationID || viaNew.ID != opened.ConversationID {
		t.Errorf("the two keys resolve to %s and %s, want both to be %s",
			viaOld.ID, viaNew.ID, opened.ConversationID)
	}

	// And an event under the retired key is answered by the same conversation rather
	// than opening a new one.
	late := post(t, st, Event{
		Session: valid().Session, Kind: KindChoice, EventID: "d4e8",
		Prompt: "Still got it?", Options: []store.Option{{ID: "merge", Name: "Merge"}},
	})
	if late.ConversationID != opened.ConversationID {
		t.Errorf("an event under the retired key opened %s, want %s", late.ConversationID, opened.ConversationID)
	}
	if n := conversations(t, st); n != 1 {
		t.Errorf("%d conversations, want the one it started with", n)
	}
}

// Two re-points in a row leave exactly one live key. Every alias names the key live now,
// so nothing chains and nothing resolves back to a string the conversation gave up: a
// source that remembers any of the three reaches the same conversation.
func TestRepointTwiceLeavesOneLiveKey(t *testing.T) {
	st, _ := storeAt(t)
	opened := post(t, st, valid())
	const (
		a = "run-a"
		b = "run-b"
		c = "run-c"
	)
	repoint(t, st, testSubject, valid().Session, a)
	repoint(t, st, testSubject, a, b)
	repoint(t, st, testSubject, b, c)

	m := meta(t, st, opened.ConversationID)
	if m.SourceSession != c {
		t.Errorf("source_session = %q, want the one live key %q", m.SourceSession, c)
	}
	if len(m.SourceAliases) != 3 {
		t.Errorf("source_aliases = %v, want the three retired keys", m.SourceAliases)
	}
	for old, live := range m.SourceAliases {
		if live != c {
			t.Errorf("alias %q resolves to %q, want the live key %q: no chain, no stale end", old, live, c)
		}
		if old == c {
			t.Errorf("%q is both live and an alias of itself", c)
		}
	}

	for _, key := range []string{valid().Session, a, b, c} {
		got, err := resolve(st, testSubject, key)
		if err != nil {
			t.Fatalf("resolve(%s): %v", key, err)
		}
		if got.ID != opened.ConversationID {
			t.Errorf("key %q resolves to %s, want %s", key, got.ID, opened.ConversationID)
		}
	}

	// And the live key is the one an event appends to, with nothing else in the store.
	next := post(t, st, Event{
		Session: c, Kind: KindChoice, EventID: "d4e8",
		Prompt: "Which now?", Options: []store.Option{{ID: "merge", Name: "Merge"}},
	})
	if next.ConversationID != opened.ConversationID {
		t.Errorf("an event under the live key went to %s, want %s", next.ConversationID, opened.ConversationID)
	}
	if n := conversations(t, st); n != 1 {
		t.Errorf("%d conversations after three re-points, want one", n)
	}
}

// A key the same token already answers with is refused: two conversations answering one
// string is a source's next event landing in whichever a scan reached first, with no
// rule anywhere for which that is. The refusal names both conversation ids, because the
// source has to say which one the new string belongs to.
func TestRepointOntoAKeyInUseIsRefusedNamingBothConversations(t *testing.T) {
	st, dir := storeAt(t)
	first := post(t, st, valid())
	second := post(t, st, Event{
		Session: "orc.ai/run-99", Kind: KindChoice, EventID: "a1b2",
		Prompt: "A different run.", Options: []store.Option{{ID: "merge", Name: "Merge"}},
	})
	beforeFirst, beforeSecond := logBytes(t, dir, first.ConversationID), logBytes(t, dir, second.ConversationID)

	_, err := Repoint(st, testSubject, valid().Session, "orc.ai/run-99")
	var taken *SessionTakenError
	if !errors.As(err, &taken) {
		t.Fatalf("re-pointing onto a key in use = %v, want a SessionTakenError", err)
	}
	if !strings.Contains(err.Error(), first.ConversationID) || !strings.Contains(err.Error(), second.ConversationID) {
		t.Errorf("the refusal %q does not name both conversations %s and %s",
			err, first.ConversationID, second.ConversationID)
	}
	if !errors.Is(err, ErrSessionTaken) {
		t.Errorf("the refusal does not unwrap to ErrSessionTaken: %v", err)
	}

	// Nothing moved: the two conversations keep their own keys, their logs are the
	// bytes they came with, and no third conversation appeared.
	if got := meta(t, st, first.ConversationID).SourceSession; got != valid().Session {
		t.Errorf("the refused conversation's key = %q, want it unchanged at %q", got, valid().Session)
	}
	if got := meta(t, st, second.ConversationID).SourceSession; got != "orc.ai/run-99" {
		t.Errorf("the other conversation's key = %q, want it unchanged", got)
	}
	if !bytes.Equal(beforeFirst, logBytes(t, dir, first.ConversationID)) ||
		!bytes.Equal(beforeSecond, logBytes(t, dir, second.ConversationID)) {
		t.Error("a refused re-point touched a log")
	}
	if n := conversations(t, st); n != 2 {
		t.Errorf("%d conversations, want the two that were there", n)
	}

	// Taking a key that is only an alias of another conversation is the same collision:
	// it puts two conversations behind one string just as surely as taking a live one.
	// The first conversation has now moved on to another key, so the string it retired
	// resolves to it and to nothing else.
	repoint(t, st, testSubject, valid().Session, "orc.ai/run-retired")
	_, err = Repoint(st, testSubject, "orc.ai/run-99", valid().Session)
	if !errors.As(err, &taken) {
		t.Errorf("re-pointing onto another conversation's retired key = %v, want a SessionTakenError", err)
	}
	if got := meta(t, st, second.ConversationID).SourceSession; got != "orc.ai/run-99" {
		t.Errorf("that attempt left the second conversation under %q, want it unchanged", got)
	}
}

// `from` is looked up in the presenting token's own namespace and nowhere else: a key
// another token holds is the same 404 it is to a key nobody ever opened, and two tokens
// that use the same string for their own runs re-point their own copies without
// touching each other's.
func TestRepointReachesNoOtherTokensSession(t *testing.T) {
	st, _ := storeAt(t)
	mine := post(t, st, valid())
	theirs, err := Post(st, "token:someone-else", valid())
	if err != nil {
		t.Fatalf("post as someone-else: %v", err)
	}
	if theirs.ConversationID == mine.ConversationID {
		t.Fatalf("two tokens shared conversation %s", theirs.ConversationID)
	}

	// A third token holds nothing under that string, and that is what it is told — the
	// same refusal a key nobody ever opened gets, with nothing said about the two
	// conversations that do answer to it.
	_, err = Repoint(st, "token:third", valid().Session, "stolen")
	if !errors.Is(err, ErrNoSession) {
		t.Errorf("a stranger re-pointing a key it does not hold = %v, want ErrNoSession", err)
	}
	if got := meta(t, st, mine.ConversationID).SourceSession; got != valid().Session {
		t.Errorf("the attempt left the owner's key as %q, want %q", got, valid().Session)
	}
	if n := conversations(t, st); n != 2 {
		t.Errorf("the attempt left %d conversations, want the two that were there", n)
	}

	// Someone-else's own copy of the same string re-points, and the owner's is where it
	// was — including for the owner's own next event.
	moved := repoint(t, st, "token:someone-else", valid().Session, "renamed-there")
	if moved.ConversationID != theirs.ConversationID {
		t.Errorf("someone-else moved %s, want its own conversation %s", moved.ConversationID, theirs.ConversationID)
	}
	if got := meta(t, st, theirs.ConversationID).SourceSession; got != "renamed-there" {
		t.Errorf("someone-else's key = %q, want the new one", got)
	}
	if got := meta(t, st, mine.ConversationID).SourceSession; got != valid().Session {
		t.Errorf("the owner's key = %q, want it untouched at %q", got, valid().Session)
	}
	after := post(t, st, Event{
		Session: valid().Session, Kind: KindChoice, EventID: "d4e8",
		Prompt: "Still mine?", Options: []store.Option{{ID: "merge", Name: "Merge"}},
	})
	if after.ConversationID != mine.ConversationID {
		t.Errorf("the owner's next event went to %s, want %s", after.ConversationID, mine.ConversationID)
	}
}

// A re-point whose response was lost, retried under the old key: the key already is the
// one being asked for, so it is answered as the no-op it is rather than as a refusal —
// the same promise a replayed event gives.
func TestRepointRetryUnderTheOldKeyIsANoOp(t *testing.T) {
	st, dir := storeAt(t)
	opened := post(t, st, valid())
	before := logBytes(t, dir, opened.ConversationID)
	first := repoint(t, st, testSubject, valid().Session, "orc.ai/run-1f00d")

	again := repoint(t, st, testSubject, valid().Session, "orc.ai/run-1f00d")

	if again.ConversationID != opened.ConversationID || again.Aliased != first.Aliased {
		t.Errorf("the retry answered %+v, want the same conversation and alias state as %+v", again, first)
	}
	m := meta(t, st, opened.ConversationID)
	if got := m.SourceAliases; len(got) != 1 || got[valid().Session] != "orc.ai/run-1f00d" {
		t.Errorf("the retry changed the alias record: %v", got)
	}
	if !bytes.Equal(before, logBytes(t, dir, opened.ConversationID)) {
		t.Error("the retry touched the log")
	}
}

// A key onto itself moves nothing and writes nothing: the conversation is the answer,
// and there is no old key to leave behind because none was given up.
func TestRepointOntoItselfChangesNothing(t *testing.T) {
	st, dir := storeAt(t)
	opened := post(t, st, valid())
	before := logBytes(t, dir, opened.ConversationID)

	res := repoint(t, st, testSubject, valid().Session, valid().Session)

	if res.ConversationID != opened.ConversationID {
		t.Errorf("conversation = %s, want %s", res.ConversationID, opened.ConversationID)
	}
	if res.Aliased {
		t.Error("aliased = true for a key onto itself: nothing was retired, so nothing is aliased")
	}
	m := meta(t, st, opened.ConversationID)
	if m.SourceSession != valid().Session {
		t.Errorf("source_session = %q, want it unchanged", m.SourceSession)
	}
	if len(m.SourceAliases) != 0 {
		t.Errorf("source_aliases = %v, want none: nothing was retired", m.SourceAliases)
	}
	if !bytes.Equal(before, logBytes(t, dir, opened.ConversationID)) {
		t.Error("the no-op touched the log")
	}
}

// Moving a key back to a string the same conversation retired is allowed — it is one
// conversation, not two collapsing — and leaves that string live with the other one
// retired, never a key aliasing itself.
func TestRepointBackToARetiredKey(t *testing.T) {
	st, _ := storeAt(t)
	opened := post(t, st, valid())
	repoint(t, st, testSubject, valid().Session, "orc.ai/run-1f00d")
	repoint(t, st, testSubject, "orc.ai/run-1f00d", valid().Session)

	m := meta(t, st, opened.ConversationID)
	if m.SourceSession != valid().Session {
		t.Errorf("source_session = %q, want the key moved back to it", m.SourceSession)
	}
	if got := m.SourceAliases; len(got) != 1 || got["orc.ai/run-1f00d"] != valid().Session {
		t.Errorf("source_aliases = %v, want the intermediate key retired to the live one", got)
	}
}

// The two strings are keys and are checked as the session's own rule checks one, naming
// which half of the request broke: `from` or `to`.
func TestRepointChecksBothKeys(t *testing.T) {
	st, _ := storeAt(t)
	opened := post(t, st, valid())

	for _, tc := range []struct{ field, from, to string }{
		{"from", "", "run-b"},
		{"to", valid().Session, ""},
		{"from", valid().Session + " ", "run-b"}, // whitespace is refused, not trimmed
		{"to", valid().Session, strings.Repeat("k", MaxSessionBytes+1)},
	} {
		_, err := Repoint(st, testSubject, tc.from, tc.to)
		var fieldErr *FieldError
		if !errors.As(err, &fieldErr) {
			t.Errorf("from %q to %q = %v, want a field error", tc.from, tc.to, err)
			continue
		}
		if fieldErr.Field != tc.field {
			t.Errorf("from %q to %q named field %q, want %q", tc.from, tc.to, fieldErr.Field, tc.field)
		}
	}

	if got := meta(t, st, opened.ConversationID).SourceSession; got != valid().Session {
		t.Errorf("the refusals left the key as %q, want %q", got, valid().Session)
	}
}
