package server

// Tests for POST /v1/sources/sessions/repoint: a source's own id changing under a
// conversation moves the key and nothing else — same conversation id, same log bytes —
// reaches only the presenting token's own namespace, refuses to collapse two of its own
// conversations onto one string, and leaves one live key after doing it twice.

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"orc.man/internal/sources"
	"orc.man/internal/store"
)

// The session string the source opens with, and the one its own id becomes: the same
// run under two names, which is the whole subject of this endpoint.
const (
	sessionOld = "orc.ai/run-7c4eacc0"
	sessionNew = "orc.ai/run-1f00d"
)

// repoint asks for a key to move, with the bearer token the source holds.
func (ts *testServer) repoint(token string, body any) *httptest.ResponseRecorder {
	ts.t.Helper()
	return ts.sourceRequest(http.MethodPost, "/v1/sources/sessions/repoint", bearer(token), body)
}

// mustRepoint moves a key that is meant to move and returns what was answered.
func (ts *testServer) mustRepoint(token, from, to string) repointReply {
	ts.t.Helper()
	rec := ts.repoint(token, map[string]string{"from": from, "to": to})
	if rec.Code != http.StatusOK {
		ts.t.Fatalf("POST /v1/sources/sessions/repoint = %d %s, want 200", rec.Code, rec.Body)
	}
	var out repointReply
	mustDecode(ts.t, rec, &out)
	return out
}

// logFile is the raw bytes of a conversation's log. The path is the store's layout
// spelled out here on purpose: "the log is untouched, byte for byte" is a claim about a
// file, and only reading it can show it.
func (ts *testServer) logFile(id string) []byte {
	ts.t.Helper()
	b, err := os.ReadFile(filepath.Join(ts.Dir, "conversations", id, "log.jsonl"))
	if err != nil {
		ts.t.Fatalf("read the log of %s: %v", id, err)
	}
	return b
}

func TestRepointRequiresASourceToken(t *testing.T) {
	ts := newTestServer(t)
	_, opened := ts.openedSource()
	retired := ts.mint("retired")
	if err := ts.Tokens.Revoke("retired"); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	body := map[string]string{"from": sessionOld, "to": sessionNew}

	// The boundary is decided before the body is read, so a caller who is not a source
	// cannot probe which session strings are in use — and every rejection is the one 401
	// the rest of /v1/sources/* gives.
	for _, header := range []string{"", bearer("orcsk_" + strings.Repeat("A", 32)), "Bearer ", "Basic dXNlcjpwYXNz", bearer(retired)} {
		assertError(t, ts.sourceRequest(http.MethodPost, "/v1/sources/sessions/repoint", header, body),
			http.StatusUnauthorized, "")
	}

	// The live token's own key is where it was, and none of that opened anything.
	if got := ts.meta(opened.ConversationID).SourceSession; got != sessionOld {
		t.Errorf("source_session = %q, want it untouched at %q", got, sessionOld)
	}
	if rows := listRows(t, ts); len(rows) != 1 {
		t.Errorf("%d conversations, want the one the event opened", len(rows))
	}
}

// The whole promise, from the outside: the key moves, the conversation does not, the
// log is the file it was, and the source's next event under the new key is appended to
// the history it already had.
func TestRepointMovesTheKeyAndNothingElse(t *testing.T) {
	ts := newTestServer(t)
	token, opened := ts.openedSource()
	before := ts.logFile(opened.ConversationID)

	got := ts.mustRepoint(token, sessionOld, sessionNew)
	if got.ConversationID != opened.ConversationID {
		t.Errorf("conversation_id = %s, want %s: a rename keeps the conversation", got.ConversationID, opened.ConversationID)
	}
	if got.From != sessionOld || got.To != sessionNew {
		t.Errorf("reply says %s → %s, want %s → %s", got.From, got.To, sessionOld, sessionNew)
	}
	if !got.Aliased {
		t.Error("aliased = false, want true: this version leaves the old key resolving")
	}
	if after := ts.logFile(opened.ConversationID); !bytes.Equal(before, after) {
		t.Errorf("the re-point changed the log:\n before %q\n\tafter %q", before, after)
	}

	m := ts.meta(opened.ConversationID)
	if m.SourceSession != sessionNew {
		t.Errorf("source_session = %q, want %q", m.SourceSession, sessionNew)
	}
	if m.Owner != "token:orc.ai" {
		t.Errorf("owner = %q, want it unchanged", m.Owner)
	}
	if len(m.SourceAliases) != 1 || m.SourceAliases[sessionOld] != sessionNew {
		t.Errorf("source_aliases = %v, want the old key mapped to %q", m.SourceAliases, sessionNew)
	}

	// An event under the new key appends to the same conversation: one offer, then this
	// one, and no second conversation to hold it.
	second := ts.mustSourceEvent(token, eventOn(sessionNew, "c7d1"))
	if second.ConversationID != opened.ConversationID {
		t.Errorf("the event under the new key went to %s, want %s", second.ConversationID, opened.ConversationID)
	}
	if n := len(ts.entries(opened.ConversationID)); n != 2 {
		t.Errorf("the log holds %d entries, want the offer and the one after the re-point", n)
	}
	if rows := listRows(t, ts); len(rows) != 1 {
		t.Errorf("%d conversations, want the one it started as", len(rows))
	}

	// And the retired key still resolves, to that same conversation: the source that
	// has not learned its own rename yet is not sent to an empty run of its own.
	old := ts.mustSourceEvent(token, eventOn(sessionOld, "e2a4"))
	if old.ConversationID != opened.ConversationID {
		t.Errorf("an event under the retired key went to %s, want %s", old.ConversationID, opened.ConversationID)
	}

	if w := ts.Warns.all(); len(w) != 0 {
		t.Errorf("the server warned about requests that worked: %q", w)
	}
}

// eventOn is one offer under a session string of the test's choosing, with the same
// shape choiceBody has.
func eventOn(session, eventID string) map[string]any {
	body := choiceBody(eventID)
	body["session"] = session
	return body
}

// A source's session string is an address inside its own namespace. Two tokens that
// happened to pick the same string have their own conversations, one re-point moves one
// of them, and a token holding nothing under a string gets the 404 any unknown key gets
// — the API never says a string belongs to somebody else.
func TestRepointReachesNoOtherTokensSession(t *testing.T) {
	ts := newTestServer(t)
	mine := ts.mint("orc.ai")
	theirs := ts.mint("harness-two")
	stranger := ts.mint("passer-by")

	mineConv := ts.mustSourceEvent(mine, choiceBody("b3b6")).ConversationID
	theirConv := ts.mustSourceEvent(theirs, choiceBody("b3b6")).ConversationID
	if mineConv == theirConv {
		t.Fatalf("two tokens shared conversation %s", mineConv)
	}
	before := ts.logFile(mineConv)

	moved := ts.mustRepoint(theirs, sessionOld, sessionNew)
	if moved.ConversationID != theirConv {
		t.Errorf("re-point moved %s, want %s: a token moves its own conversation", moved.ConversationID, theirConv)
	}

	if got := ts.meta(mineConv); got.SourceSession != sessionOld {
		t.Errorf("the other token's key = %q, want it untouched at %q", got.SourceSession, sessionOld)
	}
	if !bytes.Equal(before, ts.logFile(mineConv)) {
		t.Error("another token's re-point touched this conversation's log")
	}
	// Its own events still land where they were landing, under the string it kept.
	after := ts.mustSourceEvent(mine, eventOn(sessionOld, "d4e8"))
	if after.ConversationID != mineConv {
		t.Errorf("the untouched token's next event went to %s, want %s", after.ConversationID, mineConv)
	}

	// A token that holds nothing under that string: 404, with the session named and
	// nothing said about the conversation that does answer to it.
	rec := ts.repoint(stranger, map[string]string{"from": sessionOld, "to": "someone-elses-run"})
	assertError(t, rec, http.StatusNotFound, sessionOld)
	if got := ts.meta(mineConv).SourceSession; got != sessionOld {
		t.Errorf("the refused attempt left the key as %q, want %q", got, sessionOld)
	}
	if rows := listRows(t, ts); len(rows) != 2 {
		t.Errorf("%d conversations, want the two the events opened", len(rows))
	}
}

// Two conversations of one token collapsing onto one session string is the state with no
// rule for which one an event belongs to, so the move is refused — and the refusal names
// both conversation ids, because the source has to go and say which one it meant.
func TestRepointOntoAKeyTheSameTokenAlreadyUsesIs409(t *testing.T) {
	ts := newTestServer(t)
	token := ts.mint("orc.ai")
	first := ts.mustSourceEvent(token, choiceBody("b3b6")).ConversationID
	second := ts.mustSourceEvent(token, eventOn("orc.ai/run-99", "a1b2")).ConversationID
	beforeFirst, beforeSecond := ts.logFile(first), ts.logFile(second)

	rec := ts.repoint(token, map[string]string{"from": sessionOld, "to": "orc.ai/run-99"})
	assertError(t, rec, http.StatusConflict, first)
	assertError(t, rec, http.StatusConflict, second)
	assertError(t, rec, http.StatusConflict, "orc.ai/run-99")

	if got := ts.meta(first).SourceSession; got != sessionOld {
		t.Errorf("the refused conversation is under %q, want its own key", got)
	}
	if got := ts.meta(second).SourceSession; got != "orc.ai/run-99" {
		t.Errorf("the other conversation is under %q, want its own key", got)
	}
	if !bytes.Equal(beforeFirst, ts.logFile(first)) || !bytes.Equal(beforeSecond, ts.logFile(second)) {
		t.Error("a refused re-point touched a log")
	}
	if rows := listRows(t, ts); len(rows) != 2 {
		t.Errorf("%d conversations, want the two that were there", len(rows))
	}
}

// Twice in a row is one live key. Every retired string resolves to the same conversation
// and names the live key while doing it, so a source cannot be sent back to a stale one,
// and the conversation is still one, still with the log it had.
func TestRepointTwiceLeavesOneLiveKey(t *testing.T) {
	ts := newTestServer(t)
	token, opened := ts.openedSource()
	const (
		b = "run-b"
		c = "run-c"
	)
	ts.mustRepoint(token, sessionOld, b)
	ts.mustRepoint(token, b, c)

	m := ts.meta(opened.ConversationID)
	if m.SourceSession != c {
		t.Errorf("source_session = %q, want the one live key %q", m.SourceSession, c)
	}
	want := map[string]string{sessionOld: c, b: c}
	if len(m.SourceAliases) != len(want) {
		t.Errorf("source_aliases = %v, want the two retired keys %v", m.SourceAliases, want)
	}
	for old, live := range m.SourceAliases {
		if live != c {
			t.Errorf("alias %q points at %q, want the live key %q: no chain of aliases", old, live, c)
		}
	}

	// The live key appends to the one conversation, and the retired ones reach it too.
	for _, key := range []string{c, sessionOld, b} {
		got := ts.mustSourceEvent(token, eventOn(key, "e"+strings.ReplaceAll(key, "/", "-")))
		if got.ConversationID != opened.ConversationID {
			t.Errorf("an event under %q went to %s, want %s", key, got.ConversationID, opened.ConversationID)
		}
	}
	if rows := listRows(t, ts); len(rows) != 1 {
		t.Errorf("%d conversations, want the one it started as", len(rows))
	}
}

// The body is two session keys and nothing else: each is checked by the session's own
// rule and names itself in the 400, an unknown field is refused rather than ignored, and
// a body no pair of keys could fill is refused before it is buffered any further.
func TestRepointRefusesBodiesThatAreNotTwoKeys(t *testing.T) {
	ts := newTestServer(t)
	token, opened := ts.openedSource()
	before := ts.logFile(opened.ConversationID)

	for _, tc := range []struct{ body, want string }{
		{`{}`, "from"},
		{`{"from":"run-a"}`, "to"},
		{`{"to":"run-b"}`, "from"},
		{`{"from":"run a","to":"run-b"}`, "from"},
		{`{"from":"run-a","to":"run b"}`, "to"},
		{`{"from":"run-a","to":"` + strings.Repeat("k", sources.MaxSessionBytes+1) + `"}`, "to"},
		{`{"from":"run-a","to":"run-b","conversation_id":"whatever"}`, "unknown field"},
	} {
		assertError(t, ts.repoint(token, tc.body), http.StatusBadRequest, tc.want)
	}

	// A body too big to be two session keys is 413 naming the limit, the way an
	// over-long event is.
	assertError(t, ts.repoint(token, `{"from":"`+strings.Repeat("k", 4096)+`","to":"run-b"}`),
		http.StatusRequestEntityTooLarge, "2 KiB")

	// None of it moved anything.
	if got := ts.meta(opened.ConversationID); got.SourceSession != sessionOld || len(got.SourceAliases) != 0 {
		t.Errorf("the refusals left the conversation at %q with aliases %v", got.SourceSession, got.SourceAliases)
	}
	if !bytes.Equal(before, ts.logFile(opened.ConversationID)) {
		t.Error("a refused re-point touched the log")
	}
}

// The wrong method on the new path gets the JSON 405 every other /v1 path gives, which is
// also the check that the route is registered under POST only.
func TestRepointRouteWrongMethod(t *testing.T) {
	ts := newTestServer(t)

	rec := ts.sourceRequest(http.MethodGet, "/v1/sources/sessions/repoint", "", nil)
	assertError(t, rec, http.StatusMethodNotAllowed, "")
	if got := rec.Header().Get("Allow"); got != http.MethodPost {
		t.Errorf("Allow = %q, want POST", got)
	}
}

// The store's meta keeps the aliases as one flat record: what a re-point writes is a
// meta.json field, and nothing else about the conversation moved.
func TestRepointWritesOnlyTheMeta(t *testing.T) {
	ts := newTestServer(t)
	token, opened := ts.openedSource()
	before := ts.meta(opened.ConversationID)
	beforeEntries := ts.entries(opened.ConversationID)

	ts.mustRepoint(token, sessionOld, sessionNew)

	after := ts.meta(opened.ConversationID)
	if after.ID != before.ID || after.Owner != before.Owner || after.Title != before.Title ||
		after.Created != before.Created || after.LiveOffer != before.LiveOffer {
		t.Errorf("the re-point moved more than the key: before %+v, after %+v", before, after)
	}
	if after.SourceSession != sessionNew {
		t.Errorf("source_session = %q, want %q", after.SourceSession, sessionNew)
	}
	if !after.Updated.After(before.Updated) {
		t.Errorf("updated = %v, want it moved past %v: the meta is the one thing written", after.Updated, before.Updated)
	}
	if len(beforeEntries) != 1 {
		t.Fatalf("the log holds %d entries, want the one offer", len(beforeEntries))
	}
	if diff := entryDiff(beforeEntries[0], ts.entries(opened.ConversationID)[0]); diff != "" {
		t.Errorf("the offer entry changed under the re-point: %s", diff)
	}
}

// entryDiff names the fields of one entry that a second reading of the log disagrees
// about, for the assertion that a re-point left what the log holds exactly as it was.
func entryDiff(a, b store.Entry) string {
	var out []string
	for _, f := range []struct {
		name string
		x, y any
	}{
		{"id", a.ID, b.ID},
		{"seq", a.Seq, b.Seq},
		{"role", a.Role, b.Role},
		{"author", a.Author, b.Author},
		{"content", a.Content, b.Content},
		{"offer_id", a.OfferID, b.OfferID},
		{"prompt", a.Prompt, b.Prompt},
		{"ts", a.TS, b.TS},
	} {
		if f.x != f.y {
			out = append(out, f.name)
		}
	}
	return strings.Join(out, ", ")
}
