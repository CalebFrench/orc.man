package server

// Shared test scaffolding for the API package. stream-assistant-replies-7e8bc4e8
// and model-wiring-and-budget-c97e3b18 extend these rather than invent their
// own: the httptest plumbing and the fake model upstream live in this one file
// so a test of a streamed reply and a test of a budget cut talk to the same
// fake the endpoint tests do.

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

	"orc.man/internal/store"
)

// testServer is the API under httptest over a throwaway store. Warnings go to
// a buffer instead of the log: a server-side failure a test did not arrange
// for is worth failing on, and a failure it did arrange for is worth asserting
// on.
type testServer struct {
	t       *testing.T
	Store   *store.Store
	Warns   *warnings
	handler http.Handler
}

func newTestServer(t *testing.T) *testServer {
	t.Helper()
	st := store.New(t.TempDir())
	srv := New(st)
	w := &warnings{}
	srv.Warn = w.logf

	mux := http.NewServeMux()
	srv.Register(mux)
	return &testServer{t: t, Store: st, Warns: w, handler: mux}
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

// mustPost appends one message through the API and returns the stored entry.
func (ts *testServer) mustPost(id, content string) store.Entry {
	ts.t.Helper()
	rec := ts.request(http.MethodPost, "/v1/conversations/"+id+"/messages", map[string]string{"content": content})
	if rec.Code != http.StatusCreated {
		ts.t.Fatalf("POST /v1/conversations/%s/messages = %d %s, want 201", id, rec.Code, rec.Body)
	}
	var e store.Entry
	mustDecode(ts.t, rec, &e)
	return e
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
// the body is not the one shape every error has.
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

// fakeUpstream stands in for local-router: the OpenAI-compatible endpoint the
// model tickets call. It answers POST /v1/chat/completions with a canned
// completion, records every request body it got, and hands the next tickets
// one place to change what "the model said": set Reply.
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

	mu       sync.Mutex
	requests []fakeUpstreamRequest
}

// fakeUpstreamRequest is what a chat completion request holds, in the shape
// the transcript package produces: model, messages, stream flag. Fields the
// wiring adds (the cache key, tools) arrive with its ticket; unknown fields
// are kept, not refused, so a richer request still records.
type fakeUpstreamRequest struct {
	Model    string                `json:"model"`
	Messages []fakeUpstreamMessage `json:"messages"`
	Stream   bool                  `json:"stream"`
}

type fakeUpstreamMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// srvHandle is the httptest.Server behind a field name that reads better in
// this struct.
type srvHandle = httptest.Server

// startFakeUpstream runs the fake on a loopback port for the duration of t.
func startFakeUpstream(t *testing.T) *fakeUpstream {
	t.Helper()
	f := &fakeUpstream{t: t}
	f.s = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.s.Close)
	return f
}

// URL is the base to configure as router.base_url.
func (f *fakeUpstream) URL() string { return f.s.URL }

func (f *fakeUpstream) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
		http.Error(w, "fake upstream: no "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		f.t.Errorf("fake upstream: read body: %v", err)
		http.Error(w, "read", http.StatusBadRequest)
		return
	}
	var req fakeUpstreamRequest
	if err := json.Unmarshal(body, &req); err != nil {
		f.t.Errorf("fake upstream: body is not a chat completion request: %v", err)
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	f.mu.Lock()
	f.requests = append(f.requests, req)
	f.mu.Unlock()

	status, respBody := http.StatusOK, f.completion(req)
	if f.Reply != nil {
		status, respBody = f.Reply(req)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	io.WriteString(w, respBody)
}

// completion is the canned non-streaming reply, in the OpenAI shape a caller
// of local-router parses.
func (f *fakeUpstream) completion(req fakeUpstreamRequest) string {
	text := f.CannedReply
	if text == "" {
		text = "the model said hello"
	}
	out := map[string]any{
		"id":      "chatcmpl-fake",
		"object":  "chat.completion",
		"model":   req.Model,
		"choices": []any{},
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

// Requests returns the recorded requests in arrival order.
func (f *fakeUpstream) Requests() []fakeUpstreamRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

// Reset forgets the recorded requests, leaving configuration alone.
func (f *fakeUpstream) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = nil
}
