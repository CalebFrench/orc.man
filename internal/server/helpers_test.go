package server

// Shared test scaffolding for the API package. stream-assistant-replies-7e8bc4e8
// and model-wiring-and-budget-c97e3b18 extend these rather than invent their
// own: the httptest plumbing and the fake model upstream live in this one file
// so a test of a streamed reply and a test of a budget cut talk to the same fake
// the endpoint tests do.
//
// Nothing here reaches a router or a network. Every model call a test makes goes
// to the fake upstream, on a loopback port httptest opened, and the fake answers
// both ends of it: the completion and the model list the context length is read
// from. The fake itself is internal/fakeupstream, so that the package compacting a
// conversation answers to the same one instead of writing a second fake that drifts
// from this one; the names the tests here use are aliases into it.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"orc.man/internal/authz"
	"orc.man/internal/compact"
	"orc.man/internal/delivery"
	"orc.man/internal/fakeupstream"
	"orc.man/internal/model"
	"orc.man/internal/store"
)

// What the test wiring calls the router and its model. Neither is a real name:
// the point of the fake answering the model list for exactly this id is that a
// test never depends on what a real router happens to carry.
const (
	testModel = "TestModel-9"
	testNCtx  = 4096

	// testPromptTokens is the usage.prompt_tokens the fake reports by default. A
	// number a test can spot in a response body and in a meta file, and small
	// enough to sit inside every window a test sets up.
	testPromptTokens = 11
)

// testServer is the API under httptest over a throwaway store and a throwaway
// token table in the same directory, wired to a fake upstream it is the only
// caller of, the way serve wires store, tokens and model together. Warnings go
// to buffers instead of the log: a server-side failure a test did not arrange
// for is worth failing on, and a failure it did arrange for is worth asserting
// on.
//
// Warns holds the server's lines — and the token table's, so one assertion
// covers "nothing a source handed us ever reached a log line". Logs holds the
// model client's — the once-per-conversation session line above all — and is
// kept apart so a test asserting "the server said nothing" is not reading a
// router's diary.
type testServer struct {
	t *testing.T

	// Server is the API itself, for the tests that need an unexported method
	// of it (storePartial's shape, say) rather than a request through the mux.
	Server *Server

	Store *store.Store

	// Dir is the data directory the store and the token table live in, for the
	// tests that read what is actually on disk — a re-point, which must not touch
	// a log, can only be proved that way by reading the file — and for the one
	// test that models a restart: a second Store over the same path shares no
	// lock, no cache and no memory with this one, which is what a new process
	// is here.
	Dir      string
	Tokens   *authz.Tokens
	Warns    *warnings
	Logs     *warnings
	Upstream *fakeUpstream
	Model    *model.Client

	// Deliver is the answer notifier wired to the server the way main wires it.
	// It is not running unless a test starts it (startDelivery): answering an
	// offer still records the delivery, and a test can walk the ladder itself
	// through Tick, or set its clock and attempt count first.
	Deliver *delivery.Notifier

	handler http.Handler
}

func newTestServer(t *testing.T) *testServer {
	t.Helper()
	return newServed(t, nil)
}

// newServed builds the same thing with a say in the model wiring: a test that
// cares about the system prompt, the working window or the timeout takes this one.
// tune runs over the config before the client is built, so what it changes is what
// New refused or accepted, not something patched in afterwards.
func newServed(t *testing.T, tune func(*model.Config)) *testServer {
	t.Helper()

	dir := t.TempDir()
	st := store.New(dir)
	fake := startFakeUpstream(t)

	logs := &warnings{}
	cfg := model.Config{
		BaseURL: fake.URL() + "/v1",
		Model:   testModel,
		Timeout: 5 * time.Second,
		Warn:    logs.logf,
		// The clock is pinned so a test that reads the system prompt sees a
		// line it can name. A client with no Now uses the real time; a tune
		// that wants a different instant overwrites this one.
		Now: func() time.Time {
			return time.Date(2026, 2, 11, 9, 30, 47, 0, time.UTC)
		},
	}
	if tune != nil {
		tune(&cfg)
	}
	mc, err := model.New(cfg)
	if err != nil {
		t.Fatalf("model.New over the fake upstream: %v", err)
	}

	srv := New(st, mc)
	tokens := authz.NewTokens(dir)
	srv.Tokens = tokens
	srv.Web = testSite()
	w := &warnings{}
	srv.Warn = w.logf
	tokens.Warn = w.logf

	// The notifier over the same store, warnings into the same buffer: a delivery
	// line a test did not arrange for is worth failing on exactly the way a
	// server line is. It runs on the client delivery.New builds — the 10-second
	// one the request is specified with — and that is all a deliver_to naming an
	// httptest URL needs: loopback HTTP, no special transport.
	nd := delivery.New(st)
	nd.Warn = w.logf
	srv.Deliver = nd

	mux := http.NewServeMux()
	srv.Register(mux)
	// The same wrap main.go puts on the mux: an escaping path is refused
	// before the mux cleans it. Nothing a /v1 test sends has a dot segment, so
	// this only ever stands between a static test and a served surprise.
	return &testServer{
		t: t, Server: srv, Store: st, Dir: dir, Tokens: tokens, Warns: w, Logs: logs, Upstream: fake, Model: mc,
		Deliver: nd, handler: RejectDotSegments(mux),
	}
}

// startDelivery runs the notifier's loop on the real clock until the test ends.
// Tests that assert "the answer returned and the delivery landed later" take
// this one; tests that walk the ladder step by step drive Tick with their own
// clock instead and never call this.
func (ts *testServer) startDelivery() {
	ts.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ts.t.Cleanup(cancel)
	go ts.Deliver.Run(ctx)
}

// holdDelivery rests one offer's delivery record in `held` directly, the way the
// ladder would have left it: a test about forcing one attempt should not have to
// run a ladder to get to the state an attempt starts from.
func (ts *testServer) holdDelivery(convID, offerID string, attempts int, lastError string) {
	ts.t.Helper()
	err := ts.Store.UpdateMeta(convID, func(m *store.Meta) error {
		if m.Deliveries == nil {
			m.Deliveries = map[string]store.Delivery{}
		}
		m.Deliveries[offerID] = store.Delivery{
			Status:    delivery.StatusHeld,
			Attempts:  attempts,
			UpdatedAt: time.Now().UTC(),
			LastError: lastError,
		}
		return nil
	})
	if err != nil {
		ts.t.Fatalf("hold delivery %s in %s: %v", offerID, convID, err)
	}
}

// withCompaction wires compaction into this server the way serve does it: the strategy for
// method resolved once over the model client the turns go through, and the cut-over over
// the same store the conversations live in. A test that does not call it has a server with
// no compaction at all, which is a state worth testing on its own.
func (ts *testServer) withCompaction(method string) *compact.Compactor {
	ts.t.Helper()

	strategy, err := compact.NewStrategy(method, ts.Model)
	if err != nil {
		ts.t.Fatalf("NewStrategy(%q): %v", method, err)
	}
	c := compact.NewCompactor(ts.Store, strategy)
	c.Warn = ts.Warns.logf
	ts.Server.Compact = c
	return c
}

// answerTurnAndHandoff answers a normal turn with text at turnPromptTokens and a
// compaction request with the forced compact call carrying summary, because one fake serves
// both halves of these tests and the two requests are told apart by the one thing only a
// compaction request has: the compact function in front of it.
func (ts *testServer) answerTurnAndHandoff(text string, turnPromptTokens int, summary string, handoffPromptTokens, handoffTokens int) {
	ts.t.Helper()
	ts.Upstream.Reply = func(req fakeUpstreamRequest) (int, string) {
		if slices.Contains(req.ToolNames(), compact.ToolName) {
			return http.StatusOK, fakeupstream.ToolCallBody(testModel, "call-handoff-1", compact.ToolName,
				`{"summary":`+fakeupstream.JSONString(summary)+`}`, handoffPromptTokens, handoffTokens)
		}
		return http.StatusOK, fakeupstream.AssistantBody(testModel, text, "stop", turnPromptTokens, 7)
	}
}

// overflowBody is a router's refusal of a prompt too long for its context, in the shape
// internal/model reads as a context-length overflow.
const overflowBody = `{"error":{"message":"the prompt is 5200 tokens, which exceeds the available context size of 4096 tokens"}}`

// keysOf is the body's top-level keys, for the assertions about a field that is absent
// rather than empty.
func keysOf(t *testing.T, rec *httptest.ResponseRecorder) []string {
	t.Helper()
	var body map[string]json.RawMessage
	mustDecode(t, rec, &body)
	keys := make([]string, 0, len(body))
	for k := range body {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// mint issues a source token and returns its plaintext — the only moment a
// test ever holds it, which is the same moment a human holds one.
func (ts *testServer) mint(name string) string {
	ts.t.Helper()
	secret, err := ts.Tokens.Mint(name, "")
	if err != nil {
		ts.t.Fatalf("mint token %s: %v", name, err)
	}
	return secret
}

// sourceRequest POSTs with an Authorization header set to exactly bearer, so a
// test can hand it a minted token, a stale one, or prose.
func (ts *testServer) sourceRequest(method, path, bearer string, body any) *httptest.ResponseRecorder {
	ts.t.Helper()

	var r io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		r = strings.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			ts.t.Fatalf("marshal request body: %v", err)
		}
		r = bytes.NewReader(raw)
	}

	req := httptest.NewRequest(method, path, r)
	if bearer != "" {
		req.Header.Set("Authorization", bearer)
	}
	rec := httptest.NewRecorder()
	ts.handler.ServeHTTP(rec, req)
	return rec
}

// request sends one request and returns the recorded response. The body is
// sent as given when it is a string — raw JSON, prose, whatever the test is
// feeding the decoder — and marshalled otherwise. A nil body sends no body.
func (ts *testServer) request(method, path string, body any) *httptest.ResponseRecorder {
	ts.t.Helper()

	var r io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		r = strings.NewReader(b)
	case []byte:
		r = bytes.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			ts.t.Fatalf("marshal request body: %v", err)
		}
		r = bytes.NewReader(raw)
	}

	req := httptest.NewRequest(method, path, r)
	// The state-changing half of the person's surface demands X-Requested-With:
	// fetch (single-user-login-e5a40d7f), so the helper that walks the surface
	// the page walks sends it — the way web/app.js does. The tests of the header
	// itself build their request by hand rather than reaching this helper and
	// subtracting the header, so "the guard refuses an ordinary request" stays
	// the shape every other test means when it calls request().
	if method != http.MethodGet && method != http.MethodHead {
		req.Header.Set("X-Requested-With", "fetch")
	}
	rec := httptest.NewRecorder()
	ts.handler.ServeHTTP(rec, req)
	return rec
}

// live serves the same handler on a loopback port. Recording responses cannot
// show a stream arriving — an httptest.ResponseRecorder holds the whole body
// before the handler returns — so the tests that assert a line is observable
// before the line after it exist go through a real connection, to this server
// over the same store, fake upstream and mux the recorded tests use.
func (ts *testServer) live() *httptest.Server {
	ts.t.Helper()
	live := httptest.NewServer(ts.handler)
	ts.t.Cleanup(live.Close)
	return live
}

// mustCreate opens a conversation through the API and returns the reply. It
// goes through the endpoint rather than the store so the id under test is one
// the API handed out.
func (ts *testServer) mustCreate(body any) createdConversation {
	ts.t.Helper()
	if body == nil {
		body = map[string]any{}
	}
	rec := ts.request(http.MethodPost, "/v1/conversations", body)
	if rec.Code != http.StatusCreated {
		ts.t.Fatalf("POST /v1/conversations = %d %s, want 201", rec.Code, rec.Body)
	}
	var c createdConversation
	mustDecode(ts.t, rec, &c)
	return c
}

// mustPost posts one message and returns the whole reply: the turn that was
// added — an entry or an offer — and what the call measured.
func (ts *testServer) mustPost(id, content string) messageReply {
	ts.t.Helper()
	rec := ts.request(http.MethodPost, "/v1/conversations/"+id+"/messages", map[string]string{"content": content})
	if rec.Code != http.StatusCreated {
		ts.t.Fatalf("POST /v1/conversations/%s/messages = %d %s, want 201", id, rec.Code, rec.Body)
	}
	var out messageReply
	mustDecode(ts.t, rec, &out)
	return out
}

// mustPostEntry posts one message that is answered with text and returns the
// assistant's entry. A reply that came back as an offer instead fails here: a
// test asking for an entry means it.
func (ts *testServer) mustPostEntry(id, content string) store.Entry {
	ts.t.Helper()
	out := ts.mustPost(id, content)
	if out.Offer != nil {
		ts.t.Fatalf("POST /v1/conversations/%s/messages answered with an offer %+v, want an entry", id, out.Offer)
	}
	if out.Entry == nil {
		ts.t.Fatalf("POST /v1/conversations/%s/messages answered with neither an entry nor an offer", id)
	}
	return *out.Entry
}

// entries reads a conversation back through the store, failing the test on any
// error. Half the assertions about a turn are about what the log holds.
func (ts *testServer) entries(id string) []store.Entry {
	ts.t.Helper()
	entries, err := ts.Store.Read(id)
	if err != nil {
		ts.t.Fatalf("Read %s: %v", id, err)
	}
	return entries
}

// meta reads a conversation's meta back from the store.
func (ts *testServer) meta(id string) store.Meta {
	ts.t.Helper()
	m, err := ts.Store.GetMeta(id)
	if err != nil {
		ts.t.Fatalf("GetMeta %s: %v", id, err)
	}
	return *m
}

// mustDecode unmarshals a response body into v and fails on any step of it,
// including the one every /v1 response owes: application/json. Checking it
// here means no test has to remember to, and none can pass on a body that was
// never JSON.
func mustDecode(t *testing.T, rec *httptest.ResponseRecorder, v any) {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json (body %s)", ct, rec.Body)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), v); err != nil {
		t.Fatalf("decode %s: %v", rec.Body, err)
	}
}

// errorOf decodes an error reply and returns its message, failing the test when
// the body is not the one shape every error has. A failed model call is the one
// reply with more than the one key, and it is decoded by upstreamErrorOf instead
// of being squeezed into this rule.
func errorOf(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body map[string]any
	mustDecode(t, rec, &body)
	if len(body) != 1 {
		t.Fatalf("error body %v has %d keys, want the one key error", body, len(body))
	}
	msg, ok := body["error"].(string)
	if !ok || msg == "" {
		t.Fatalf("error body %v has no error message", body)
	}
	return msg
}

// upstreamErrorOf decodes the body of a failed model call: the message naming the
// conversation, the router's words passed through as detail, and the
// context_overflow mark when the refusal was one.
func upstreamErrorOf(t *testing.T, rec *httptest.ResponseRecorder) errorBody {
	t.Helper()
	var body errorBody
	mustDecode(t, rec, &body)
	if body.Error == "" {
		t.Fatalf("error body %s has no error message", rec.Body)
	}
	return body
}

// assertError checks the status and the one-key JSON shape together, which is
// what every rejection of this API is.
func assertError(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantInMessage string) {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d (body %s)", rec.Code, wantStatus, rec.Body)
	}
	if msg := errorOf(t, rec); wantInMessage != "" && !strings.Contains(msg, wantInMessage) {
		t.Errorf("error %q does not contain %q", msg, wantInMessage)
	}
}

// warnings collects what the server warns about instead of letting it reach
// the log.
type warnings struct {
	mu   sync.Mutex
	msgs []string
}

func (w *warnings) logf(format string, v ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.msgs = append(w.msgs, fmt.Sprintf(format, v...))
}

func (w *warnings) all() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.msgs)
}

// joined is everything said, as one string, for the assertions that only care
// whether a phrase appears anywhere.
func (w *warnings) joined() string { return strings.Join(w.all(), "\n") }

// reset forgets what was said, leaving the sinks alone: a test that arranged for
// one turn and wants the lines about the next one calls this in between.
func (w *warnings) reset() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.msgs = nil
}

// The fake model upstream these tests answer to lives in internal/fakeupstream,
// which is a package rather than a test file for one reason: internal/compact tests
// the one request a handoff is over the same wire, and a fake that exists twice is
// two fakes that drift — which is how a test starts passing for the wrong reason.
//
// The names below are the ones this package's tests use; they are aliases, not
// copies, so a test that reads a recorded request is reading what the fake recorded
// and not a translation of it. startFakeUpstream fixes the two answers this package
// configures its model wiring with — the model name it calls the router for, and the
// length that model was loaded with — so a test never depends on what a real router
// happens to carry.
type (
	fakeUpstream        = fakeupstream.Upstream
	fakeUpstreamRequest = fakeupstream.Request
	fakeModel           = fakeupstream.Model
	streamScript        = fakeupstream.StreamScript
)

// jsonString is the fake's quoting of a string as JSON, without the HTML escaping
// encoding/json's defaults add, kept under the name this package's tests write a
// request body with.
func jsonString(s string) string { return fakeupstream.JSONString(s) }

// startFakeUpstream runs the fake on a loopback port for the duration of t.
func startFakeUpstream(t *testing.T) *fakeUpstream {
	t.Helper()
	f := fakeupstream.Start(t)
	f.DefaultModel = testModel
	f.NCtx = testNCtx
	f.PromptTokens = testPromptTokens
	return f
}

// completionBody writes a completion body with the message and finish_reason a test
// needs, so a test of a tool call states the call rather than editing a template.
// usage is the fake's reported prompt figure and four tokens of text, which is what
// a test that does not care about usage gets.
func completionBody(message, finishReason string, promptTokens int) string {
	return fakeupstream.CompletionBody(testModel, message, finishReason, promptTokens, 0)
}

// toolCallReply is a completion whose assistant turn calls a function with these
// arguments. The call id is the upstream's own and is here to be seen going nowhere:
// the log mints call_<offer_id> for the round-trip and keeps nothing of the id that
// arrived.
func toolCallReply(callID, name, arguments string) string {
	return fakeupstream.ToolCallBody(testModel, callID, name, arguments, 0, 0)
}
