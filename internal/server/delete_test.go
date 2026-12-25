// Tests for DELETE /v1/conversations/{id}: the happy path answers 204 with no body
// and leaves nothing to read back, a login keeps the call behind the session and the
// fetch header like every other write, an id that cannot exist and an id that once
// did answer the same 404 sentence, and a conversation with a model turn running in
// it — a person's post or a source's answer turn — refuses the delete with 409 and
// loses nothing while the refusal stands. The delivery one is the loop's promise: a
// send still in the wire when the conversation dies neither brings it back nor tries
// again.

package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"orc.man/internal/auth"
	"orc.man/internal/store"
)

// until polls cond until the deadline; failing the test rather than passing on a
// goroutine that simply never got scheduled.
func until(t *testing.T, within time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// delete sends the DELETE the page sends.
func (ts *testServer) delete(id string) *httptest.ResponseRecorder {
	ts.t.Helper()
	return ts.request(http.MethodDelete, "/v1/conversations/"+id, nil)
}

// listedIDs is the conversation list the API answers, ids in order.
func listedIDs(t *testing.T, ts *testServer) []string {
	t.Helper()
	rec := ts.request(http.MethodGet, "/v1/conversations", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/conversations = %d %s", rec.Code, rec.Body)
	}
	var rows []conversationRow
	mustDecode(t, rec, &rows)
	ids := make([]string, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
	}
	return ids
}

func TestDeleteRemovesTheConversationForGood(t *testing.T) {
	ts := newTestServer(t)
	gone := ts.mustCreate(nil)
	keep := ts.mustCreate(nil)
	ts.mustPostEntry(gone.ID, "say something")

	rec := ts.delete(gone.ID)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d %s, want 204", rec.Code, rec.Body)
	}
	// 204 means nothing to say: no body, and no Content-Type speaking of one.
	if rec.Body.Len() != 0 {
		t.Errorf("204 carried a body: %q", rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "" {
		t.Errorf("204 set Content-Type %q, want none", ct)
	}

	// The list drops it, the conversation itself answers as one never created, and
	// the directory — log, meta and all — is off the disk.
	if ids := listedIDs(t, ts); len(ids) != 1 || ids[0] != keep.ID {
		t.Errorf("the list after the delete = %v, want only %s", ids, keep.ID)
	}
	assertError(t, ts.request(http.MethodGet, "/v1/conversations/"+gone.ID, nil),
		http.StatusNotFound, "no conversation "+gone.ID)
	if _, err := os.Stat(filepath.Join(ts.Dir, "conversations", gone.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the conversation directory survived the delete: %v", err)
	}

	// A second delete, and a post into what was deleted, read like an id that never
	// was. And nothing about the survivor's traffic is required for either answer.
	assertError(t, ts.delete(gone.ID), http.StatusNotFound, "no conversation "+gone.ID)
	assertError(t, ts.request(http.MethodPost, "/v1/conversations/"+gone.ID+"/messages",
		map[string]string{"content": "posthumous"}), http.StatusNotFound, "no conversation")

	// A restart reports the same: the delete removed the fact, not just the view.
	restarted := store.New(ts.Dir)
	res, err := restarted.List()
	if err != nil || len(res.Metas) != 1 || res.Metas[0].ID != keep.ID || len(res.Damaged) != 0 {
		t.Errorf("List after restart = %+v (%v), want only %s", res.Metas, err, keep.ID)
	}

	// And the server goes on working: a new conversation after a delete behaves
	// exactly like the first one did.
	fresh := ts.mustCreate(nil)
	ts.mustPostEntry(fresh.ID, "and again")
	if ids := listedIDs(t, ts); len(ids) != 2 {
		t.Errorf("the list after create-after-delete = %v, want two", ids)
	}
}

// The 404 sentence is the same whether the id names nothing or names a shape an id
// cannot have — nobody learns from a delete which ids are even possible.
func TestDeleteAnswersUnknownAndUnshapedIDsAlike(t *testing.T) {
	ts := newTestServer(t)

	for _, id := range []string{"zzzzzzzzzz", "...", "BadID", "x!"} {
		rec := ts.delete(id)
		assertError(t, rec, http.StatusNotFound, "no conversation "+id)
	}
}

// Without a password configured the guard adds no session check, but a state-
// changing call still needs the fetch header — a bare cross-site request must not
// be able to destroy a conversation.
func TestDeleteNeedsTheFetchHeader(t *testing.T) {
	ts := newTestServer(t)
	c := ts.mustCreate(nil)

	req := httptest.NewRequest(http.MethodDelete, "/v1/conversations/"+c.ID, nil)
	rec := httptest.NewRecorder()
	ts.handler.ServeHTTP(rec, req)
	assertError(t, rec, http.StatusForbidden, "X-Requested-With")

	// Refused means untouched: with the header back on, the same delete succeeds.
	if got := ts.delete(c.ID); got.Code != http.StatusNoContent {
		t.Fatalf("DELETE with the header = %d %s, want 204", got.Code, got.Body)
	}
}

// lockedDown wires a second server shape the shared helper cannot offer: a password
// set before Register, which is when the guard decides what it checks. The model is
// nil on purpose — a delete never asks one.
func lockedDown(t *testing.T) (http.Handler, *store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	st := store.New(dir)
	hash, err := bcrypt.GenerateFromPassword([]byte("test password"), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("bcrypt: %v", err)
	}
	srv := New(st, nil)
	srv.PasswordHash = string(hash)
	srv.Sessions = auth.NewSessions(dir)
	srv.Warn = (&warnings{}).logf
	mux := http.NewServeMux()
	srv.Register(mux)
	return RejectDotSegments(mux), st, string(hash)
}

func TestDeleteNeedsTheSessionWhenALoginIsConfigured(t *testing.T) {
	handler, st, _ := lockedDown(t)

	call := func(method, path, session string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("X-Requested-With", "fetch")
		if session != "" {
			req.AddCookie(&http.Cookie{Name: auth.CookieName, Value: session})
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// Open a conversation with the session, so the one under test exists.
	id, err := st.Create(store.NewConversation{Title: "guarded"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// No session, no deletion — and the conversation is exactly where it was when
	// the answer came back.
	assertError(t, call(http.MethodDelete, "/v1/conversations/"+id.ID, ""),
		http.StatusUnauthorized, "login session is required")
	if got := call(http.MethodGet, "/v1/conversations/"+id.ID, session(t, handler)); got.Code != http.StatusOK {
		t.Fatalf("the conversation the 401 refused to delete is not readable: %d %s", got.Code, got.Body)
	}

	if got := call(http.MethodDelete, "/v1/conversations/"+id.ID, session(t, handler)); got.Code != http.StatusNoContent {
		t.Fatalf("authenticated delete = %d %s, want 204", got.Code, got.Body)
	}
	assertError(t, call(http.MethodGet, "/v1/conversations/"+id.ID, session(t, handler)),
		http.StatusNotFound, "no conversation")
}

// session logs in over the handler under test and returns the cookie value, the
// way the page gets one — through the login endpoint, not behind the server's back.
func session(t *testing.T, handler http.Handler) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/login",
		strings.NewReader("password=test+password"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("login = %d %s, want the redirect", rec.Code, rec.Body)
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == auth.CookieName {
			return c.Value
		}
	}
	t.Fatal("login set no session cookie")
	return ""
}

// countContaining is how many warning lines carry the phrase — the assertion a
// delivery test needs, that one death warns exactly once.
func (w *warnings) countContaining(phrase string) int {
	n := 0
	for _, m := range w.all() {
		if strings.Contains(m, phrase) {
			n++
		}
	}
	return n
}

// A turn in flight is the refusal that matters: the answer is on its way into a
// conversation a delete would take away mid-write. The hold comes before the model
// call and lasts to the last append, so a delete that arrives while the fake
// upstream is held refuses with 409, loses nothing, and succeeds the moment the
// turn is done.
func TestDeleteRefusedWhileAPostIsBeingAnswered(t *testing.T) {
	ts := newTestServer(t)
	c := ts.mustCreate(nil)

	release := make(chan struct{})
	ts.Upstream.Reply = func(req fakeUpstreamRequest) (int, string) {
		<-release
		return http.StatusOK, completionBody(`{"role":"assistant","content":"Arrived late"}`, "stop", testPromptTokens)
	}

	postRec := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		postRec <- ts.request(http.MethodPost, "/v1/conversations/"+c.ID+"/messages",
			map[string]string{"content": "hold the line"})
	}()
	// The turn's mark is taken before the upstream call, so once the fake has the
	// request, the in-flight state is real — no sleeping and hoping.
	until(t, 5*time.Second, "the model call to arrive", func() bool { return ts.Upstream.Completions() >= 1 })

	rec := ts.delete(c.ID)
	assertError(t, rec, http.StatusConflict, "model turn")
	// The refusal removed nothing: the conversation, its list row and its
	// directory all stand while the turn finishes.
	if _, err := os.Stat(filepath.Join(ts.Dir, "conversations", c.ID)); err != nil {
		t.Errorf("the refused delete took the directory anyway: %v", err)
	}
	if ids := listedIDs(t, ts); len(ids) != 1 || ids[0] != c.ID {
		t.Errorf("the list during the refusal = %v, want the conversation still in it", ids)
	}

	close(release)
	post := <-postRec
	if post.Code != http.StatusCreated {
		t.Fatalf("the held post = %d %s, want 201", post.Code, post.Body)
	}
	if entries := ts.entries(c.ID); len(entries) != 2 {
		t.Fatalf("the finished turn left %+v, want the question and the answer", entries)
	}

	// The mark came off with the turn: the very next delete is the successful one.
	if got := ts.delete(c.ID); got.Code != http.StatusNoContent {
		t.Fatalf("delete after the turn = %d %s, want 204", got.Code, got.Body)
	}
	assertError(t, ts.request(http.MethodGet, "/v1/conversations/"+c.ID, nil), http.StatusNotFound, "no conversation")
}

// The source's answer turn takes the same mark — it is the same long window over
// the same store — so a delete racing a background turn is refused there too, and
// lands once the turn is through.
func TestDeleteRefusedWhileASourceTurnIsRunning(t *testing.T) {
	ts := newTestServer(t)
	token := ts.mint("orc.ai")

	release := make(chan struct{})
	ts.Upstream.Reply = func(req fakeUpstreamRequest) (int, string) {
		<-release
		return http.StatusOK, completionBody(`{"role":"assistant","content":"Answered eventually"}`, "stop", testPromptTokens)
	}

	body := choiceBody("b3b6")
	body["reply"] = true
	reply := ts.mustSourceEvent(token, body)
	until(t, 5*time.Second, "the source's turn to reach the model", func() bool {
		return ts.Upstream.Completions() >= 1
	})

	assertError(t, ts.delete(reply.ConversationID), http.StatusConflict, "model turn")

	close(release)
	// Once the turn ends the hold lifts by itself; polling the delete is watching
	// the goroutine finish, not racing it.
	deadline := time.Now().Add(5 * time.Second)
	for {
		rec := ts.delete(reply.ConversationID)
		if rec.Code == http.StatusNoContent {
			break
		}
		if rec.Code != http.StatusConflict || time.Now().After(deadline) {
			t.Fatalf("delete of the finished source turn = %d %s", rec.Code, rec.Body)
		}
		time.Sleep(5 * time.Millisecond)
	}
	assertError(t, ts.request(http.MethodGet, "/v1/conversations/"+reply.ConversationID, nil),
		http.StatusNotFound, "no conversation")
}

// While a delete holds a conversation, the write paths answer rather than write:
// a person's post and a source's message both get 409 before anything lands, and
// the source's next try after the deletion reads the plain 404. The store's lock
// already keeps short writes whole; this is the long window at the handler door.
func TestWritesRefusedWhileADeleteIsHeld(t *testing.T) {
	ts := newTestServer(t)
	token := ts.mint("orc.ai")
	// A source's own conversation, so the session key resolves to it — the write
	// under test is the one that would land in this very conversation.
	ev := ts.mustSourceEvent(token, choiceBody("b3b6"))

	if reason, ok := ts.Server.holds.claimDelete(ev.ConversationID); !ok {
		t.Fatalf("claimDelete: %s", reason)
	}

	assertError(t, ts.request(http.MethodPost, "/v1/conversations/"+ev.ConversationID+"/messages",
		map[string]string{"content": "too late"}), http.StatusConflict, "being deleted")
	assertError(t, ts.sourceRequest(http.MethodPost, "/v1/sources/conversations/"+ev.ConversationID+"/messages",
		bearer(token), map[string]string{"content": "too late"}),
		http.StatusConflict, "being deleted")

	// Refused means unwritten: the log holds exactly what the opening offer left.
	if entries := ts.entries(ev.ConversationID); len(entries) != 1 {
		t.Errorf("a write landed through the delete hold: %+v", entries)
	}

	ts.Server.holds.endDelete(ev.ConversationID)
	if got := ts.delete(ev.ConversationID); got.Code != http.StatusNoContent {
		t.Fatalf("delete after the rehearsal = %d %s, want 204", got.Code, got.Body)
	}
	assertError(t, ts.sourceRequest(http.MethodPost, "/v1/sources/conversations/"+ev.ConversationID+"/messages",
		bearer(token), map[string]string{"content": "after"}),
		http.StatusNotFound, "no conversation")
}

// The delivery promise, at the API's altitude: an answer's send is sitting on the
// wire when the conversation is deleted; the delete goes ahead (the send holds no
// lock and is not a model turn), and when the wire finally answers, the record's
// write fails as a no-such-conversation, one warning says so, and nothing — the
// meta file, the retry loop, a second send — comes back afterwards.
func TestDeliveryInFlightWhenTheConversationIsDeleted(t *testing.T) {
	arrived := make(chan struct{})
	release := make(chan struct{})
	source := newLiveSource(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case arrived <- struct{}{}:
		case <-r.Context().Done():
			return
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	ts := newTestServer(t)
	token := ts.mint("orc.ai")
	ev := ts.mustSourceEvent(token, choiceBodyWithDelivery("b3b6", source.URL))
	ts.mustAnswer(ev.ConversationID, ev.OfferID, "merge")

	tickDone := make(chan struct{})
	go func() {
		ts.Deliver.Tick(context.Background())
		close(tickDone)
	}()
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("the delivery never reached the source")
	}

	if got := ts.delete(ev.ConversationID); got.Code != http.StatusNoContent {
		t.Fatalf("delete during the send = %d %s, want 204", got.Code, got.Body)
	}

	close(release)
	select {
	case <-tickDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the delivery attempt did not finish after the source answered")
	}

	// One warning about the delivery, and the conversation stays dead: no meta
	// file resurrected by the write, no second send by the loop.
	deadline := time.Now().Add(2 * time.Second)
	for ts.Warns.countContaining("offer "+ev.OfferID) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("nothing warned about the dead conversation's delivery: %s", ts.Warns.joined())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := os.Stat(filepath.Join(ts.Dir, "conversations", ev.ConversationID, "meta.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the delivery's write resurrected the conversation: stat = %v", err)
	}

	// The walk after it finds nothing to retry: the conversation is off the list,
	// so there is no next attempt and no second line.
	ts.Warns.reset()
	ts.Deliver.Tick(context.Background())
	if n := ts.Warns.countContaining("offer " + ev.OfferID); n != 0 {
		t.Errorf("the walk re-attempted the dead conversation's delivery: %v", ts.Warns.all())
	}
	if _, err := os.Stat(filepath.Join(ts.Dir, "conversations", ev.ConversationID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the conversation came back: %v", err)
	}
}

// A deleted child leaves the parent's continued_by naming nothing, and a deleted
// parent leaves every continues that named it dangling. Dangling pointers are meta
// like any other: the conversation holding one still reads, still lists, and still
// deletes.
func TestDanglingPointersOutliveTheirEnd(t *testing.T) {
	ts := newTestServer(t)
	parent := ts.mustCreate(nil)
	child := ts.mustCreate(nil)
	if err := ts.Store.UpdateMeta(parent.ID, func(m *store.Meta) error {
		m.Continues = "xxxxxxxxxx"
		m.ContinuedBy = child.ID
		return nil
	}); err != nil {
		t.Fatalf("point the parent at the child: %v", err)
	}

	if got := ts.delete(child.ID); got.Code != http.StatusNoContent {
		t.Fatalf("delete the child = %d %s, want 204", got.Code, got.Body)
	}
	rec := ts.request(http.MethodGet, "/v1/conversations/"+parent.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET a parent whose child is deleted = %d %s", rec.Code, rec.Body)
	}
	var body struct {
		Meta    store.Meta    `json:"meta"`
		Entries []store.Entry `json:"entries"`
	}
	mustDecode(t, rec, &body)
	if body.Meta.ContinuedBy != child.ID || body.Meta.Continues != "xxxxxxxxxx" {
		t.Errorf("the dangling pointers should stand as written, got %+v", body.Meta)
	}
	if ids := listedIDs(t, ts); len(ids) != 1 || ids[0] != parent.ID {
		t.Errorf("the list with a dangling pointer = %v, want the parent alone", ids)
	}
	if got := ts.delete(parent.ID); got.Code != http.StatusNoContent {
		t.Errorf("delete the dangling parent = %d %s, want 204", got.Code, got.Body)
	}
	if ids := listedIDs(t, ts); len(ids) != 0 {
		t.Errorf("the list after both deletes = %v, want empty", ids)
	}
}
