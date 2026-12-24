// Package fakeupstream is the router the tests talk to.
//
// It is a real HTTP server on a loopback port answering the two calls
// internal/model makes — POST /v1/chat/completions and GET /v1/models — so a test
// exercises the wire: the JSON this application writes, the headers it writes, the
// status codes and bodies it reads back, and the errors it turns them into. Nothing
// in here reaches a real router or a network; a test that needs the real thing is
// ./check.sh, which is a different animal behind a build tag.
//
// It is a package rather than a test file because more than one package has to call
// a fake model: internal/server tests a turn of a conversation through the API, and
// internal/compact tests the one request a handoff is. Both need the same answers —
// a completion, a tool call, a refusal, a model list with meta.n_ctx on the entry —
// and a fake that exists twice is two fakes that drift, which is how a test starts
// passing for the wrong reason.
//
// The knobs are fields rather than constructor arguments, because a test sets the
// answers it cares about and leaves the rest: Start returns a working upstream that
// answers with an assistant turn of CannedReply text and lists the one model DefaultModel
// names with a context of NCtx.
package fakeupstream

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

	"orc.man/internal/transcript"
)

// The answers a fresh fake reports when a test does not change them.
const (
	// DefaultPromptTokens is the usage.prompt_tokens of a reply nobody configured.
	DefaultPromptTokens = 11
	// DefaultCompletionTokens is the usage.completion_tokens of a reply nobody
	// configured. A handoff test sets this, since it is the number the 500-token
	// request is judged against.
	DefaultCompletionTokens = 4
	// DefaultModel and DefaultNCtx are the one entry of the model list: a name no
	// real router carries and a length no real model was loaded with.
	DefaultModel = "FakeModel-1"
	DefaultNCtx  = 4096

	// defaultReply is the assistant text of a canned completion.
	defaultReply = "the model said hello"
)

// The two headers local-router answers with, kept here because the model client
// reads them and a fake that invented its own names would test nothing.
const (
	sessionHeader       = "X-Local-Router-Session"
	sessionSourceHeader = "X-Local-Router-Session-Source"
)

// Helper is the part of *testing.T this package uses: fail loudly, tidy up when the
// test ends, and stay out of the reported call stack. It is an interface rather than
// *testing.T so this file is a package and not a test file, and so a caller that has
// no *testing.T to hand (a helper of a helper) can still pass what it has.
type Helper interface {
	Helper()
	Cleanup(func())
	Errorf(format string, v ...any)
	Fatalf(format string, v ...any)
}

// Upstream is a running fake. Start returns one; there is no other way to have one,
// so a fake that never got a port is not a thing a test can hold.
type Upstream struct {
	t Helper
	s *httptest.Server

	// Reply produces (status, body) for a completion request. When nil the canned
	// reply answers: assistant text of CannedReply, finish_reason stop. Set it to
	// answer with a refusal, a tool call, or a body that is not a completion at all.
	Reply func(req Request) (int, string)

	// CannedReply is the assistant text of the canned reply.
	CannedReply string

	// PromptTokens and CompletionTokens are the usage figures of the canned reply, and
	// of the bodies this package builds when those are not given numbers of their own.
	// A router reports the prompt it saw and the text it wrote, so a test setting
	// PromptTokens is saying what the call measured and a test setting
	// CompletionTokens is saying how long the handoff it wrote came out — the number
	// the 500-token request is judged against.
	PromptTokens     int
	CompletionTokens int

	// DefaultModel and NCtx are the one entry GET /v1/models answers with when Models
	// is nil: the id the wiring under test is configured for, and the length it was
	// loaded with.
	DefaultModel string
	NCtx         int

	// Models replaces the model list wholesale. An empty non-nil slice is a router
	// that lists nothing, which is a different answer from one whose entry carries no
	// meta.n_ctx — and both are tested, because both are mistakes a person can make.
	Models []Model

	// OmitSessionHeaders answers with neither session header, which is the shape of a
	// router that ignored prompt_cache_key and said nothing about it.
	OmitSessionHeaders bool

	// StreamScript is what a request that says stream: true is answered with: the
	// deltas, the tool call, the way the stream ends, and gates to hold it open at
	// chosen points. A streamed request arriving with no script is the test's mistake
	// and says so in its reply; a test that wants a streamed call to fail before any
	// delta gives Reply a whole-body refusal, since a non-2xx is answered before the
	// stream would have started.
	StreamScript *StreamScript

	mu          sync.Mutex
	requests    []Request
	modelCalls  int
	modelAuth   string
	completions int
}

// Request is what a chat completion request held, in the shape the transcript
// package produces: model, messages, stream flag, the cache key, and the tools
// declaration — with tools and tool_choice kept as raw JSON, because what a test
// asserts about a schema or a forced choice is its shape on the wire, not one
// reviewer's struct for it. tool_choice is a string ("auto", "none") or an object
// naming one function, and only raw JSON holds both without losing which arrived.
type Request struct {
	Model          string          `json:"model"`
	Messages       []Message       `json:"messages"`
	Stream         *bool           `json:"stream"`
	PromptCacheKey string          `json:"prompt_cache_key"`
	Tools          json.RawMessage `json:"tools"`
	ToolChoice     json.RawMessage `json:"tool_choice"`

	// Auth is the Authorization header the request arrived with, empty when none was
	// sent at all. It is kept out of the JSON because it is not part of the chat
	// shape: it is what the wiring did on the way past.
	Auth string `json:"-"`
}

// ToolChoiceString is tool_choice when it is a string — "auto", "none" — and "" when
// it is an object or absent, which is what an assertion about the two string forms
// wants. The object form is asserted on ToolChoice itself.
func (r Request) ToolChoiceString() string {
	s := strings.TrimSpace(string(r.ToolChoice))
	if len(s) < 2 || s[0] != '"' {
		return ""
	}
	var out string
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return ""
	}
	return out
}

// ToolNames is the name of every function the tools array declares, in the order it
// declares them. An assertion about "exactly one tool, and it is named compact" is
// about this and nothing else.
func (r Request) ToolNames() []string {
	if len(r.Tools) == 0 {
		return nil
	}
	var tools []struct {
		Type     string `json:"type"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(r.Tools, &tools); err != nil {
		return nil
	}
	out := make([]string, 0, len(tools))
	for _, t := range tools {
		out = append(out, t.Function.Name)
	}
	return out
}

// Message is one message of a completion request.
type Message struct {
	Role       string                `json:"role"`
	Content    string                `json:"content"`
	ToolCalls  []transcript.ToolCall `json:"tool_calls"`
	ToolCallID string                `json:"tool_call_id"`
	Name       string                `json:"name"`
}

// Texts is the messages' role and content, flattened for the assertions about what
// reached the model: one string per message, "role: content", with a call shown by
// name and arguments.
func (r Request) Texts() []string {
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

// Model is one entry of the fake's model list.
type Model struct {
	ID   string
	NCtx int

	// OmitNCtx leaves meta.n_ctx out of the entry altogether, which is a different
	// answer from one that says zero: a router whose entry has the field, and one
	// whose entry does not.
	OmitNCtx bool
}

// Start runs a fake on a loopback port for the duration of h, with the defaults
// above. A test that wants other answers sets the fields; a test that wants a
// different model name sets DefaultModel before the wiring under test is built.
func Start(h Helper) *Upstream {
	h.Helper()
	f := &Upstream{
		t:                h,
		PromptTokens:     DefaultPromptTokens,
		CompletionTokens: DefaultCompletionTokens,
		DefaultModel:     DefaultModel,
		NCtx:             DefaultNCtx,
	}
	f.s = httptest.NewServer(http.HandlerFunc(f.serve))
	h.Cleanup(f.s.Close)
	return f
}

// URL is what to configure as router.base_url. The fake serves under /v1 the way the
// router does, so a base_url is configured with its path the same way.
func (f *Upstream) URL() string { return f.s.URL }

func (f *Upstream) serve(w http.ResponseWriter, r *http.Request) {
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
func (f *Upstream) serveModels(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.modelCalls++
	f.modelAuth = r.Header.Get("Authorization")
	entries := f.Models
	if entries == nil {
		entries = []Model{{ID: f.DefaultModel, NCtx: f.NCtx}}
	}
	f.mu.Unlock()

	list := struct {
		Object string      `json:"object"`
		Data   []modelInfo `json:"data"`
	}{Object: "list"}
	for _, m := range entries {
		e := modelInfo{ID: m.ID, Object: "model"}
		e.Meta.NVocab = 151643
		if !m.OmitNCtx {
			nctx := m.NCtx
			e.Meta.NCtx = &nctx
		}
		list.Data = append(list.Data, e)
	}

	body, err := json.Marshal(list)
	if err != nil {
		f.t.Errorf("fake upstream: encode the model list: %v", err)
		http.Error(w, "encode", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	io.WriteString(w, string(body))
}

// modelInfo is one entry of the model list in the shape the router gives it: an id,
// and the length the model was loaded with under meta.
type modelInfo struct {
	ID     string    `json:"id"`
	Object string    `json:"object"`
	Meta   modelMeta `json:"meta"`
}

type modelMeta struct {
	// NCtx is a pointer so that leaving it out is different from writing zero, which
	// is the one distinction the "no n_ctx" case turns on.
	NCtx   *int `json:"n_ctx,omitempty"`
	NVocab int  `json:"n_vocab"`
}

// A request this cannot read is answered with 400 and reported with Errorf rather
// than Fatalf: this runs on the server's goroutine, and a test that stops a request
// from being read still has to get an answer to fail on.
func (f *Upstream) serveCompletion(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		f.t.Errorf("fake upstream: read body: %v", err)
		http.Error(w, "read", http.StatusBadRequest)
		return
	}
	var req Request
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

	// A streamed request goes to the script, unless the test took over the answer
	// wholesale with Reply — which is how a stream that fails before its first byte is
	// arranged, and why a non-nil Reply wins here rather than being asked for a body it
	// has no way to frame as SSE.
	if req.Stream != nil && *req.Stream && f.Reply == nil {
		f.serveStream(w, r, req)
		return
	}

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
		w.Header().Set(sessionHeader, session)
		w.Header().Set(sessionSourceHeader, "body:prompt_cache_key")
	}
	w.WriteHeader(status)
	io.WriteString(w, respBody)
}

// StreamScript is the streaming completion the fake answers with: the content
// deltas in order, an optional tool call after them, and a choice of how the body
// ends — cleanly, without its [DONE], or cut short after N deltas. Gate lets a test
// hold the writer at a chosen chunk until it says otherwise, which is how "the client
// saw this line before the next one existed" becomes an assertion instead of a hope.
type StreamScript struct {
	// Deltas are the content deltas, one SSE chunk each, written in order.
	Deltas []string

	// ToolName and ToolArgs append one tool-call chunk after the deltas — the whole
	// call in one chunk, since what matters is that the wiring assembles a call out of
	// stream chunks, not how many chunks one call takes.
	ToolName string
	ToolArgs string

	// Finish overrides the last chunk's finish_reason: stop and tool_calls are derived
	// from the script when it says nothing.
	Finish string

	// FailAfter closes the body after this many delta chunks with no finish chunk, no
	// usage and no [DONE]: the upstream died mid-stream, having said exactly FailAfter
	// deltas.
	FailAfter int

	// NoDone writes everything and then closes without the [DONE] line, which is a
	// subtler death: every chunk arrived, and nobody attested the end.
	NoDone bool

	// Gate runs in the fake's handler immediately before writing chunk number chunk
	// (deltas first, then the tool call, the finish, the usage and the [DONE]); it may
	// block, and it gets the request's context, which is cancelled when the client
	// hangs up — that is how a disconnect test knows the cancellation reached the
	// upstream.
	Gate func(chunk int, ctx context.Context)
}

// streamDoneBody is the terminating payload, spelled once here and checked once by
// the model package's reader.
const streamDoneBody = "[DONE]"

// serveStream answers a streamed request in the OpenAI SSE shape: data: lines, each
// one chunk, [DONE] last. The headers go out before the first delta — a 200 is
// decided before the body, as it is on a real router — and every chunk is flushed,
// because a buffered fake could not tell a flushing client from a buffering one and
// the flush test would pass on nothing.
func (f *Upstream) serveStream(w http.ResponseWriter, r *http.Request, req Request) {
	sc := f.StreamScript
	if sc == nil {
		f.t.Errorf("fake upstream: a streamed request arrived with no StreamScript")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, `{"error":{"message":"fake upstream: no stream script"}}`)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	if !f.OmitSessionHeaders {
		session := req.PromptCacheKey
		if session == "" {
			session = "fake-session"
		}
		w.Header().Set(sessionHeader, session)
		w.Header().Set(sessionSourceHeader, "body:prompt_cache_key")
	}
	w.WriteHeader(http.StatusOK)
	w.(http.Flusher).Flush()

	fin := sc.Finish
	if fin == "" {
		fin = "stop"
		if sc.ToolName != "" {
			fin = "tool_calls"
		}
	}
	tokens := f.PromptTokens
	if tokens == 0 {
		tokens = DefaultPromptTokens
	}

	writeChunk := func(n int, payload string) bool {
		if sc.Gate != nil {
			sc.Gate(n, r.Context())
		}
		if _, err := io.WriteString(w, "data: "+payload+"\n\n"); err != nil {
			return false
		}
		w.(http.Flusher).Flush()
		return true
	}

	for i, d := range sc.Deltas {
		if sc.FailAfter > 0 && i >= sc.FailAfter {
			return // died with exactly FailAfter deltas said and nothing else
		}
		if !writeChunk(i, sseContentChunk(d)) {
			return
		}
	}
	if sc.FailAfter > 0 {
		return
	}

	n := len(sc.Deltas)
	if sc.ToolName != "" {
		if !writeChunk(n, sseToolCallChunk(sc.ToolName, sc.ToolArgs)) {
			return
		}
		n++
	}
	if !writeChunk(n, sseFinishChunk(fin)) {
		return
	}
	n++
	if !writeChunk(n, sseUsageChunk(tokens)) {
		return
	}
	n++
	if sc.NoDone {
		return
	}
	if sc.Gate != nil {
		sc.Gate(n, r.Context())
	}
	io.WriteString(w, "data: "+streamDoneBody+"\n\n")
	w.(http.Flusher).Flush()
}

// The chunk builders keep the SSE shapes in one place, with the field set a real
// router's chunks carry, so a test script states deltas and calls rather than wire
// format.
func sseContentChunk(delta string) string {
	return `{"id":"chatcmpl-fake","object":"chat.completion.chunk","choices":` +
		`[{"index":0,"delta":{"role":"assistant","content":` + JSONString(delta) + `}}]}`
}

func sseToolCallChunk(name, args string) string {
	return `{"id":"chatcmpl-fake","object":"chat.completion.chunk","choices":` +
		`[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_fake_1","type":"function",` +
		`"function":{"name":` + JSONString(name) + `,"arguments":` + JSONString(args) + `}}]}}]}`
}

func sseFinishChunk(reason string) string {
	return `{"id":"chatcmpl-fake","object":"chat.completion.chunk","choices":` +
		`[{"index":0,"delta":{},"finish_reason":` + JSONString(reason) + `}]}`
}

func sseUsageChunk(promptTokens int) string {
	return fmt.Sprintf(`{"id":"chatcmpl-fake","object":"chat.completion.chunk","choices":[],`+
		`"usage":{"prompt_tokens":%d,"completion_tokens":4,"total_tokens":%d}}`,
		promptTokens, promptTokens+4)
}

// completion is the canned non-streaming reply, in the OpenAI shape a caller of
// local-router parses, usage included.
func (f *Upstream) completion(req Request) string {
	text := f.CannedReply
	if text == "" {
		text = defaultReply
	}
	message := fmt.Sprintf(`{"role":"assistant","content":%s}`, JSONString(text))
	return CompletionBody(req.Model, message, "stop", f.PromptTokens, f.CompletionTokens)
}

// CompletionBody writes a completion body around the message JSON a test states, so
// a test of a tool call says the call rather than editing a template, and a test of
// a refusal says something else entirely. model is the value the body reports as the
// model that answered, which a test configures to the name its wiring asked for.
//
// A zero promptTokens or completionTokens reports this fake's own figure, which is
// what lets a test that does not care about usage say nothing about it.
func CompletionBody(model, message, finishReason string, promptTokens, completionTokens int) string {
	if promptTokens == 0 {
		promptTokens = DefaultPromptTokens
	}
	if completionTokens == 0 {
		completionTokens = DefaultCompletionTokens
	}
	return fmt.Sprintf(`{"id":"chatcmpl-fake","object":"chat.completion","model":%s,`+
		`"choices":[{"index":0,"message":%s,"finish_reason":%s}],`+
		`"usage":{"prompt_tokens":%d,"completion_tokens":%d,"total_tokens":%d}}`,
		JSONString(model), message, JSONString(finishReason),
		promptTokens, completionTokens, promptTokens+completionTokens)
}

// ToolCallBody is a completion whose assistant turn calls one function with these
// arguments. The call id is the upstream's own and is here to be seen going nowhere:
// the log mints call_<offer_id> for a projected round-trip and keeps nothing of the
// id that arrived, and a handoff reads its text out of the arguments and says nothing
// of the id either.
func ToolCallBody(model, callID, name, arguments string, promptTokens, completionTokens int) string {
	return CompletionBody(model,
		`{"role":"assistant","content":null,"tool_calls":[{"id":`+JSONString(callID)+
			`,"type":"function","function":{"name":`+JSONString(name)+
			`,"arguments":`+JSONString(arguments)+`}}]}`,
		"tool_calls", promptTokens, completionTokens)
}

// AssistantBody is a completion that answered in text, which is what the text
// compaction method is asked for and what an ordinary turn looks like.
func AssistantBody(model, text, finishReason string, promptTokens, completionTokens int) string {
	return CompletionBody(model,
		fmt.Sprintf(`{"role":"assistant","content":%s}`, JSONString(text)),
		finishReason, promptTokens, completionTokens)
}

// JSONString quotes s as a JSON string without the HTML escaping encoding/json's
// defaults add to "<" and "&" — the text a test brings is meant to arrive as written.
func JSONString(s string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		panic("fake upstream: " + err.Error())
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// Requests returns the recorded completion requests in arrival order.
func (f *Upstream) Requests() []Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

// LastRequest is the one request a test just caused, failing when there was no
// request at all to look at.
func (f *Upstream) LastRequest(h Helper) Request {
	h.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) == 0 {
		h.Fatalf("the fake upstream got no completion request at all")
	}
	return f.requests[len(f.requests)-1]
}

// Completions is how many completion requests arrived.
func (f *Upstream) Completions() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.completions
}

// ModelCalls is how many model-list requests arrived, and ModelAuth is the
// Authorization header the last of them carried.
func (f *Upstream) ModelCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.modelCalls
}

func (f *Upstream) ModelAuth() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.modelAuth
}

// Reset forgets the recorded requests, leaving configuration alone.
func (f *Upstream) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = nil
	f.modelCalls = 0
	f.modelAuth = ""
	f.completions = 0
}
