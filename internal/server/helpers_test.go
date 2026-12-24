package server

// Shared test scaffolding for the API package. stream-assistant-replies-7e8bc4e8
// and model-wiring-and-budget-c97e3b18 extend these rather than invent their
// own: the httptest plumbing and the fake model upstream live in this one file
// so a test of a streamed reply and a test of a budget cut talk to the same fake
// the endpoint tests do.
//
// Nothing here reaches a router or a network. Every model call a test makes goes
// to the fake below, on a loopback port httptest opened, and the fake answers
// both ends of it: the completion and the model list the context length is read
// from.

import (
	"bytes"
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
	"orc.man/internal/model"
	"orc.man/internal/store"
	"orc.man/internal/transcript"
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
	t        *testing.T
	Store    *store.Store
	Tokens   *authz.Tokens
	Warns    *warnings
	Logs     *warnings
	Upstream *fakeUpstream
	Model    *model.Client
	handler  http.Handler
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

	mux := http.NewServeMux()
	srv.Register(mux)
	// The same wrap main.go puts on the mux: an escaping path is refused
	// before the mux cleans it. Nothing a /v1 test sends has a dot segment, so
	// this only ever stands between a static test and a served surprise.
	return &testServer{
		t: t, Store: st, Tokens: tokens, Warns: w, Logs: logs, Upstream: fake, Model: mc,
		handler: RejectDotSegments(mux),
	}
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
	rec := httptest.NewRecorder()
	ts.handler.ServeHTTP(rec, req)
	return rec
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

// fakeUpstream stands in for local-router: the OpenAI-compatible endpoint the
// model tickets call. It answers POST /v1/chat/completions with a canned
// completion, GET /v1/models with the one model the wiring is configured for,
// records every request it got, and hands the next tickets one place to change
// what "the model said": set Reply.
//
// startFakeUpstream closes it with the test.
type fakeUpstream struct {
	t *testing.T
	s *srvHandle

	// Reply produces (status, body) for a request. When nil the canned reply
	// answers: an assistant turn of CannedReply text, or the default sentence.
	Reply func(req fakeUpstreamRequest) (int, string)

	// CannedReply overrides the text the default reply carries.
	CannedReply string

	// PromptTokens is the usage.prompt_tokens every reply reports.
	PromptTokens int

	// DefaultModel and NCtx are what GET /v1/models answers with when Models is
	// nil: one entry, the id the test wiring calls.
	DefaultModel string
	NCtx         int

	// Models replaces the model list wholesale. An empty non-nil slice is a
	// router that lists nothing, which is a different answer from a list whose
	// entry has no meta.n_ctx — and both are tested, because both are config
	// mistakes a person can make.
	Models []fakeModel

	// Session and SessionSource are the two headers an answer carries. By
	// default the session echoes the prompt_cache_key the request arrived with,
	// the way the router pins a conversation, and the source says it came from
	// the body. OmitSessionHeaders sends neither, which is the shape of a router
	// that ignores the cache key.
	OmitSessionHeaders bool

	mu          sync.Mutex
	requests    []fakeUpstreamRequest
	modelCalls  int
	modelAuth   string
	completions int
}

// fakeUpstreamRequest is what a chat completion request holds, in the shape the
// transcript package produces: model, messages, stream flag, the cache key, and
// the tools declaration — with tools and tool_choice kept as raw JSON, because
// what a test asserts about a schema is its shape on the wire, not one reviewer's
// struct for it.
type fakeUpstreamRequest struct {
	Model          string                `json:"model"`
	Messages       []fakeUpstreamMessage `json:"messages"`
	Stream         *bool                 `json:"stream"`
	PromptCacheKey string                `json:"prompt_cache_key"`
	Tools          json.RawMessage       `json:"tools"`
	ToolChoice     string                `json:"tool_choice"`

	// Auth is the Authorization header the request arrived with, empty when none
	// was sent at all. It is kept out of the JSON because it is not part of the
	// chat shape: it is what the wiring did on the way past.
	Auth string `json:"-"`
}

type fakeUpstreamMessage struct {
	Role       string                `json:"role"`
	Content    string                `json:"content"`
	ToolCalls  []transcript.ToolCall `json:"tool_calls"`
	ToolCallID string                `json:"tool_call_id"`
	Name       string                `json:"name"`
}

// texts is the messages' role and content, flattened for the assertions about
// what reached the model: one string per message, "role: content".
func (r fakeUpstreamRequest) texts() []string {
	out := make([]string, 0, len(r.Messages))
	for _, m := range r.Messages {
		switch {
		case len(m.ToolCalls) > 0:
			names := make([]string, 0, len(m.ToolCalls))
			for _, c := range m.ToolCalls {
				names = append(names, c.Function.Name+"("+c.Function.Arguments+")")
			}
			out = append(out, m.Role+": tool_calls "+strings.Join(names, " "))
		default:
			out = append(out, m.Role+": "+m.Content)
		}
	}
	return out
}

// fakeModel is one entry of the fake's model list.
type fakeModel struct {
	ID   string
	NCtx int

	// OmitNCtx leaves meta.n_ctx out of the entry altogether, which is a
	// different answer from one that says zero: a router whose entry has the
	// field, and one whose entry does not.
	OmitNCtx bool
}

// srvHandle is the httptest.Server behind a field name that reads better in
// this struct.
type srvHandle = httptest.Server

// startFakeUpstream runs the fake on a loopback port for the duration of t.
func startFakeUpstream(t *testing.T) *fakeUpstream {
	t.Helper()
	f := &fakeUpstream{t: t, PromptTokens: testPromptTokens, DefaultModel: testModel, NCtx: testNCtx}
	f.s = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.s.Close)
	return f
}

// URL is the base to configure as router.base_url. The fake serves under /v1,
// the way the router does, so a base_url is configured with its path the same way.
func (f *fakeUpstream) URL() string { return f.s.URL }

func (f *fakeUpstream) serve(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
		f.serveModels(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions":
		f.serveCompletion(w, r)
	default:
		http.Error(w, "fake upstream: no "+r.Method+" "+r.URL.Path, http.StatusNotFound)
	}
}

// serveModels answers the model list. It records the Authorization header it saw:
// the list belongs to the same API root as the completions, so a test that cares
// about where the key goes wants to know whether it rode along here too.
func (f *fakeUpstream) serveModels(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.modelCalls++
	f.modelAuth = r.Header.Get("Authorization")
	entries := f.Models
	if entries == nil {
		entries = []fakeModel{{ID: f.DefaultModel, NCtx: f.NCtx}}
	}
	f.mu.Unlock()

	list := struct {
		Object string           `json:"object"`
		Data   []fakeModelEntry `json:"data"`
	}{Object: "list"}
	for _, m := range entries {
		e := fakeModelEntry{ID: m.ID, Object: "model"}
		e.Meta.NVocab = 151643
		if !m.OmitNCtx {
			nctx := m.NCtx
			e.Meta.NCtx = &nctx
		}
		list.Data = append(list.Data, e)
	}

	body, err := json.Marshal(list)
	if err != nil {
		f.t.Fatalf("fake upstream: encode the model list: %v", err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	io.WriteString(w, string(body))
}

// fakeModelEntry is one entry of the model list in the shape the router gives it:
// an id, and the length the model was loaded with under meta.
type fakeModelEntry struct {
	ID     string        `json:"id"`
	Object string        `json:"object"`
	Meta   fakeModelMeta `json:"meta"`
}

type fakeModelMeta struct {
	// NCtx is a pointer so that leaving it out is different from writing zero,
	// which is the one distinction the "no n_ctx" case turns on.
	NCtx   *int `json:"n_ctx,omitempty"`
	NVocab int  `json:"n_vocab"`
}

func (f *fakeUpstream) serveCompletion(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		f.t.Errorf("fake upstream: read body: %v", err)
		http.Error(w, "read", http.StatusBadRequest)
		return
	}
	var req fakeUpstreamRequest
	if err := json.Unmarshal(body, &req); err != nil {
		f.t.Errorf("fake upstream: body is not a chat completion request: %v\n%s", err, body)
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	req.Auth = r.Header.Get("Authorization")

	f.mu.Lock()
	f.requests = append(f.requests, req)
	f.completions++
	f.mu.Unlock()

	status, respBody := http.StatusOK, f.completion(req)
	if f.Reply != nil {
		status, respBody = f.Reply(req)
	}

	w.Header().Set("Content-Type", "application/json")
	if !f.OmitSessionHeaders {
		// The session echoes the cache key, which is how a router that pins by
		// prompt_cache_key identifies itself; the source names where it read it.
		session := req.PromptCacheKey
		if session == "" {
			session = "fake-session"
		}
		w.Header().Set("X-Local-Router-Session", session)
		w.Header().Set("X-Local-Router-Session-Source", "body:prompt_cache_key")
	}
	w.WriteHeader(status)
	io.WriteString(w, respBody)
}

// completion is the canned non-streaming reply, in the OpenAI shape a caller of
// local-router parses, usage included: every response reports what the prompt
// measured, and the wiring stores it.
func (f *fakeUpstream) completion(req fakeUpstreamRequest) string {
	text := f.CannedReply
	if text == "" {
		text = "the model said hello"
	}
	tokens := f.PromptTokens
	if tokens == 0 {
		tokens = testPromptTokens
	}
	out := map[string]any{
		"id":      "chatcmpl-fake",
		"object":  "chat.completion",
		"model":   req.Model,
		"choices": []any{},
		"usage": map[string]any{
			"prompt_tokens":     tokens,
			"completion_tokens": 4,
			"total_tokens":      tokens + 4,
		},
	}
	body, err := json.Marshal(out)
	if err != nil {
		f.t.Fatalf("fake upstream: encode reply: %v", err)
	}
	// The choices array is spelled out as JSON so message keeps the exact
	// field set a real reply has; building it as a map would let omitempty
	// rules differ from the upstream's.
	body = bytes.Replace(body, []byte(`"choices":[]`), []byte(
		`"choices":[{"index":0,"message":{"role":"assistant","content":`+
			jsonString(text)+`},"finish_reason":"stop"}]`), 1)
	return string(body)
}

// completionBody writes a completion body with the message and finish_reason a
// test needs, so a test of a tool call states the call rather than editing a
// template. usage is the fake's reported figure, so the number a test asserts on
// is the one it set.
func completionBody(message, finishReason string, promptTokens int) string {
	if promptTokens == 0 {
		promptTokens = testPromptTokens
	}
	return fmt.Sprintf(`{"id":"chatcmpl-fake","object":"chat.completion","model":%q,`+
		`"choices":[{"index":0,"message":%s,"finish_reason":%q}],`+
		`"usage":{"prompt_tokens":%d,"completion_tokens":4,"total_tokens":%d}}`,
		testModel, message, finishReason, promptTokens, promptTokens+4)
}

// toolCallReply is a completion whose assistant turn calls a function with these
// arguments. The call id is the upstream's own and is here to be seen going
// nowhere: the log mints call_<offer_id> for the round-trip and keeps nothing of
// the id that arrived.
func toolCallReply(callID, name, arguments string) string {
	return completionBody(
		`{"role":"assistant","content":null,"tool_calls":[{"id":`+jsonString(callID)+
			`,"type":"function","function":{"name":`+jsonString(name)+
			`,"arguments":`+jsonString(arguments)+`}}]}`, "tool_calls", 0)
}

// jsonString quotes s as a JSON string without the HTML escaping
// encoding/json's defaults add to "<" and "&" — the reply text a test brings
// is meant to arrive as written.
func jsonString(s string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		panic("fake upstream: " + err.Error())
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// Requests returns the recorded completion requests in arrival order.
func (f *fakeUpstream) Requests() []fakeUpstreamRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

// lastRequest is the one request a test just caused, failing when there was not
// exactly one reason to expect it.
func (f *fakeUpstream) lastRequest(t *testing.T) fakeUpstreamRequest {
	t.Helper()
	reqs := f.Requests()
	if len(reqs) == 0 {
		t.Fatalf("the fake upstream got no completion request at all")
	}
	return reqs[len(reqs)-1]
}

// Completions is how many completion requests arrived.
func (f *fakeUpstream) Completions() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.completions
}

// ModelCalls is how many model-list requests arrived, and ModelAuth is the
// Authorization header the last of them carried.
func (f *fakeUpstream) ModelCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.modelCalls
}

func (f *fakeUpstream) ModelAuth() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.modelAuth
}

// Reset forgets the recorded requests, leaving configuration alone.
func (f *fakeUpstream) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = nil
	f.modelCalls = 0
	f.modelAuth = ""
	f.completions = 0
}
