package server

// Tests for /v1/sources/*: the bearer-token boundary, and the ownership rule
// behind it. The promise under test is the ticket's — a missing, unknown or
// revoked token gets byte-identical 401s so the API never says which, a token
// create owns what it made, appending crosses no other owner — and the two
// surfaces stay each to itself: /v1/conversations/* takes no source token, and
// /v1/sources/* never consults a login session (single-user-login-e5a40d7f).
// The test servers here run without a password, the loopback-and-no-login
// state the server allows on its own.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"orc.man/internal/store"
)

// bearer is the header value the Authorization scheme asks for.
func bearer(token string) string { return "Bearer " + token }

func TestSourceEndpointsRejectMissingUnknownAndRevokedTokens(t *testing.T) {
	ts := newTestServer(t)

	live := ts.mint("orc.ai")
	stale := ts.mint("retired")
	if err := ts.Tokens.Revoke("retired"); err != nil {
		t.Fatalf("revoke: %v", err)
	}

	// Every rejection answers with the same status and the same bytes, so a
	// client — or an attacker probing for which tokens exist — learns nothing
	// but "not accepted".
	bodies := map[string][]byte{}
	record := func(name string, rec *httptest.ResponseRecorder) {
		assertError(t, rec, http.StatusUnauthorized, "")
		bodies[name] = append([]byte(nil), rec.Body.Bytes()...)
	}

	type probe struct {
		name, method, path, header string
		body                       any
	}
	probes := []probe{
		{"no header, create", http.MethodPost, "/v1/sources/conversations", "", `{}`},
		{"no header, append", http.MethodPost, "/v1/sources/conversations/whatever/messages", "",
			`{"content":"hi"}`},
		{"unknown token", http.MethodPost, "/v1/sources/conversations",
			bearer("orcsk_" + strings.Repeat("A", 32)), `{}`},
		{"revoked token", http.MethodPost, "/v1/sources/conversations", bearer(stale), `{}`},
		{"revoked token, append", http.MethodPost, "/v1/sources/conversations/x/messages",
			bearer(stale), `{"content":"hi"}`},
		{"empty bearer", http.MethodPost, "/v1/sources/conversations", "Bearer ", `{}`},
		{"wrong scheme", http.MethodPost, "/v1/sources/conversations", "Basic " + live, `{}`},
		{"prose header", http.MethodPost, "/v1/sources/conversations", live, `{}`},
		{"good token, wrong past", http.MethodPost, "/v1/sources/conversations", bearer(live[:len(live)-1]), `{}`},
	}
	for _, p := range probes {
		record(p.name, ts.sourceRequest(p.method, p.path, p.header, p.body))
	}

	for name, body := range bodies {
		if string(body) != string(bodies["no header, create"]) {
			t.Errorf("401 body for %s = %s, want it byte-identical to the no-header one %s",
				name, body, bodies["no header, create"])
		}
	}

	// And a 401 is still one error key in JSON, with the WWW-Authenticate
	// every case carries alike.
	rec := ts.sourceRequest(http.MethodPost, "/v1/sources/conversations", "", `{}`)
	if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
		t.Errorf("WWW-Authenticate = %q, want Bearer", got)
	}
	var keys map[string]json.RawMessage
	mustDecode(t, rec, &keys)
	if len(keys) != 1 {
		t.Errorf("401 body %v has %d keys, want the one key error", keys, len(keys))
	}
}

func TestSourceCreateOwnsWhatItCreates(t *testing.T) {
	ts := newTestServer(t)
	token := ts.mint("orc.ai")

	rec := ts.sourceRequest(http.MethodPost, "/v1/sources/conversations", bearer(token),
		map[string]any{"title": "Run 7c4eacc0", "model": testModel})
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /v1/sources/conversations = %d %s, want 201", rec.Code, rec.Body)
	}
	var got createdConversation
	mustDecode(t, rec, &got)

	meta, err := ts.Store.GetMeta(got.ID)
	if err != nil {
		t.Fatalf("GetMeta: %v", err)
	}
	if meta.Owner != "token:orc.ai" {
		t.Errorf("owner = %q, want token:orc.ai: a token-authenticated create sets meta.owner", meta.Owner)
	}
	if meta.Title != "Run 7c4eacc0" || meta.Model != testModel {
		t.Errorf("meta = %+v, want the title and model from the body", meta)
	}

	// The same token may append to the conversation it owns, as itself.
	e := ts.mustSourcePost(got.ID, token, "  blocked on the fixture \n")
	if e.Author != "token:orc.ai" {
		t.Errorf("author = %q, want token:orc.ai set from the token", e.Author)
	}
	if e.Role != store.RoleUser {
		t.Errorf("role = %q, want user", e.Role)
	}
	if e.Content != "blocked on the fixture" {
		t.Errorf("content = %q, want the trimmed text", e.Content)
	}

	if w := ts.Warns.all(); len(w) != 0 {
		t.Errorf("the server warned about requests that worked: %q", w)
	}
}

func TestSourceAppendCrossesNoOtherOwner(t *testing.T) {
	ts := newTestServer(t)
	own := ts.mint("orc.ai")
	other := ts.mint("someone-else")

	// The person's own conversation: owner app, no token may write.
	human := ts.mustCreate(nil)
	// A conversation owned by orc.ai.
	mine := ts.mustSourceCreate(own, map[string]any{"title": "mine"})

	rec := ts.sourceRequest(http.MethodPost, "/v1/sources/conversations/"+human.ID+"/messages",
		bearer(own), `{"content":"may I?"}`)
	assertError(t, rec, http.StatusForbidden, human.ID)
	assertError(t, rec, http.StatusForbidden, "another owner")

	rec = ts.sourceRequest(http.MethodPost, "/v1/sources/conversations/"+mine.ID+"/messages",
		bearer(other), `{"content":"may I?"}`)
	assertError(t, rec, http.StatusForbidden, "")

	// The 403s stored nothing.
	entries, err := ts.Store.Read(mine.ID)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("refused appends stored %d entries, want 0", len(entries))
	}

	// Its own token still writes fine: the 403s did not poison the owner.
	ts.mustSourcePost(mine.ID, own, "on it")

	// A conversation that does not exist is 404 even for a good token — 403 is
	// only ever an answer about a conversation that is there.
	rec = ts.sourceRequest(http.MethodPost, "/v1/sources/conversations/zzzzzzzzzz/messages",
		bearer(own), `{"content":"hi"}`)
	assertError(t, rec, http.StatusNotFound, "zzzzzzzzzz")
}

// The source endpoints refuse a client-supplied author or owner the way the
// person's do: they are the server's to set, and an unknown field means the
// client meant something the API is not going to guess.
func TestSourceBodiesRefuseFieldsTheServerOwns(t *testing.T) {
	ts := newTestServer(t)
	token := ts.mint("orc.ai")

	rec := ts.sourceRequest(http.MethodPost, "/v1/sources/conversations", bearer(token),
		`{"title":"x","owner":"token:evil"}`)
	assertError(t, rec, http.StatusBadRequest, "unknown field")

	conv := ts.mustSourceCreate(token, nil)
	for _, body := range []string{
		`{"content":"hi","author":"token:evil"}`,
		`{"content":"hi","role":"assistant"}`,
		`{"content":"hi"}`, // fine, and the control that the loop is not just a 400 machine
	} {
		rec = ts.sourceRequest(http.MethodPost, "/v1/sources/conversations/"+conv.ID+"/messages",
			bearer(token), body)
		if body == `{"content":"hi"}` {
			if rec.Code != http.StatusCreated {
				t.Fatalf("plain content = %d %s, want 201", rec.Code, rec.Body)
			}
			continue
		}
		assertError(t, rec, http.StatusBadRequest, "unknown field")
	}
}

// Ownership gates sources, not the person: with no password configured — the
// state this server is in, and the one the login leaves loopback open for —
// /v1/conversations/* answers with no Authorization header and no cookie, and
// a conversation made there stays owned by app.
func TestPersonEndpointsStayUnauthenticated(t *testing.T) {
	ts := newTestServer(t)

	rec := ts.request(http.MethodPost, "/v1/conversations", `{}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /v1/conversations with no Authorization = %d %s, want 201", rec.Code, rec.Body)
	}
	var conv createdConversation
	mustDecode(t, rec, &conv)
	meta, err := ts.Store.GetMeta(conv.ID)
	if err != nil {
		t.Fatalf("GetMeta: %v", err)
	}
	if meta.Owner != store.AuthorApp {
		t.Errorf("owner = %q, want app: the person's create does not take an owner from anywhere", meta.Owner)
	}

	if rec := ts.request(http.MethodGet, "/v1/conversations", nil); rec.Code != http.StatusOK {
		t.Errorf("GET /v1/conversations with no Authorization = %d, want 200", rec.Code)
	}
	if rec := ts.request(http.MethodGet, "/v1/conversations/"+conv.ID, nil); rec.Code != http.StatusOK {
		t.Errorf("GET /v1/conversations/{id} with no Authorization = %d, want 200", rec.Code)
	}
}

// A source endpoint reached with the wrong method still gets the JSON 405 the
// rest of /v1 gives — routing questions are answered before any token, which
// leaks nothing a 404 shape did not already.
func TestSourceRoutesWrongMethodAndTrailingSlash(t *testing.T) {
	ts := newTestServer(t)

	rec := ts.sourceRequest(http.MethodGet, "/v1/sources/conversations", "", nil)
	assertError(t, rec, http.StatusMethodNotAllowed, "")
	if got := rec.Header().Get("Allow"); got != http.MethodPost {
		t.Errorf("Allow = %q, want POST", got)
	}

	rec = ts.sourceRequest(http.MethodPost, "/v1/sources/conversations/", "", nil)
	if rec.Code != http.StatusMovedPermanently {
		t.Fatalf("POST /v1/sources/conversations/ = %d %s, want 301", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Location"); got != "/v1/sources/conversations" {
		t.Errorf("Location = %q, want /v1/sources/conversations", got)
	}
}

// No log line ever carries a token or a hash: the warnings buffer collects
// everything the server and the token table would have printed, across the
// good path and every rejection.
func TestNoLogLineCarriesATokenOrItsHash(t *testing.T) {
	ts := newTestServer(t)
	token := ts.mint("orc.ai")
	sum := sha256.Sum256([]byte(token))
	hash := hex.EncodeToString(sum[:])

	conv := ts.mustSourceCreate(token, nil)
	ts.mustSourcePost(conv.ID, token, "hello")

	// Every failure mode of the last tests, in one sweep.
	ts.sourceRequest(http.MethodPost, "/v1/sources/conversations", "", `{}`)
	ts.sourceRequest(http.MethodPost, "/v1/sources/conversations", bearer("orcsk_nope"), `{}`)
	ts.sourceRequest(http.MethodPost, "/v1/sources/conversations/"+conv.ID+"/messages",
		bearer(ts.mint("other")), `{"content":"mine?"}`) // 403
	ts.sourceRequest(http.MethodPost, "/v1/sources/conversations/"+conv.ID+"/messages",
		bearer(token), `{"content":"hi","author":"x"}`) // 400
	if err := ts.Tokens.Revoke("orc.ai"); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	ts.sourceRequest(http.MethodPost, "/v1/sources/conversations", bearer(token), `{}`) // 401

	for _, line := range ts.Warns.all() {
		if strings.Contains(line, token) {
			t.Errorf("log line carries the token: %q", line)
		}
		if strings.Contains(line, hash) {
			t.Errorf("log line carries the token's hash: %q", line)
		}
	}
}

// mustSourceCreate opens a conversation as a source and returns the reply.
func (ts *testServer) mustSourceCreate(token string, body any) createdConversation {
	ts.t.Helper()
	if body == nil {
		body = map[string]any{}
	}
	rec := ts.sourceRequest(http.MethodPost, "/v1/sources/conversations", bearer(token), body)
	if rec.Code != http.StatusCreated {
		ts.t.Fatalf("POST /v1/sources/conversations = %d %s, want 201", rec.Code, rec.Body)
	}
	var c createdConversation
	mustDecode(ts.t, rec, &c)
	return c
}

// mustSourcePost appends one message as a source and returns the user entry it
// stored. The reply body carries the model's turn, not the poster's (that is
// what a turn is since model-wiring-and-budget-c97e3b18), so the entry whose
// author this test is checking is read back from the log — where the poster's
// entry lands first of the pair the turn adds.
func (ts *testServer) mustSourcePost(id, token, content string) store.Entry {
	ts.t.Helper()
	before := len(ts.entries(id))
	rec := ts.sourceRequest(http.MethodPost, "/v1/sources/conversations/"+id+"/messages",
		bearer(token), map[string]string{"content": content})
	if rec.Code != http.StatusCreated {
		ts.t.Fatalf("POST /v1/sources/conversations/%s/messages = %d %s, want 201", id, rec.Code, rec.Body)
	}
	after := ts.entries(id)
	if len(after) != before+2 {
		ts.t.Fatalf("log %s grew by %d entries, want the poster's and the model's turn", id, len(after)-before)
	}
	return after[before]
}
