package model

// Stream's own tests: what a streaming request says on the wire, what a stream
// body hands over, and which deaths of a stream are which kind of failure. The
// stub speaks SSE exactly as a router does, including the parts a buffered fake
// would paper over — the flush per chunk, the [DONE] that attests the end, and
// the cancellation that reaches the upstream when the caller hangs up.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"orc.man/internal/transcript"
)

// streamStub is the completion endpoint as a streaming router. Chunks are
// complete SSE lines written one at a time, flushed as they go — framing lines,
// comments and payloads alike are the test's to spell, which is what lets the
// framing test hand over lines a payload parser must walk past.
//
// Its ways of dying: NoDone (the body ends without [DONE]), Refusal (a status
// and a sentence before any chunk), and Quiet (no chunks at all and the body
// held open until the caller hangs up) for the cancellation contract.
type streamStub struct {
	t *testing.T
	s *httptest.Server

	// Chunks are complete lines ("data: {...}", ": comment"), written in
	// order, each followed by the blank separator line.
	Chunks []string

	// NoDone closes the body after the last chunk without [DONE]: every chunk
	// arrived and nobody said so.
	NoDone bool

	// Quiet streams nothing and holds the body open until the request context
	// goes out: a caller that hangs up mid-stream, watched from the other end.
	Quiet bool

	// Refusal, when set, answers the completion with this status and body
	// instead of any stream — a router that says no before a first delta.
	Refusal     int
	RefusalBody string

	// cancelled is closed when a served completion sees its request context go
	// out: the test's proof that hanging up reached the upstream.
	cancelled chan struct{}
	once      sync.Once

	mu          sync.Mutex
	bodies      []string
	completions int
}

func startStreamStub(t *testing.T) *streamStub {
	t.Helper()
	stub := &streamStub{t: t, cancelled: make(chan struct{})}
	stub.s = httptest.NewServer(http.HandlerFunc(stub.serve))
	t.Cleanup(stub.s.Close)
	return stub
}

func (s *streamStub) baseURL() string { return s.s.URL + "/v1" }

func (s *streamStub) serve(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/v1/models":
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"object":"list","data":[{"id":"`+stubModel+
			`","object":"model","meta":{"n_ctx":4096}}]}`)
		return
	case "/v1/chat/completions":
	default:
		http.Error(w, "stub: no "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		return
	}

	raw, err := io.ReadAll(r.Body)
	if err != nil {
		s.t.Errorf("stub: read the body: %v", err)
	}
	s.mu.Lock()
	s.bodies = append(s.bodies, string(raw))
	s.completions++
	refusal, refusalBody, quiet, noDone := s.Refusal, s.RefusalBody, s.Quiet, s.NoDone
	chunks := s.Chunks
	s.mu.Unlock()

	if refusal != 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(refusal)
		fmt.Fprint(w, refusalBody)
		return
	}

	// A request that did not ask for a stream gets an ordinary completion:
	// the streamed-request tests put a waited call on the same stub to prove
	// its request body is unchanged, and that call needs an answer.
	var asked struct {
		Stream *bool `json:"stream"`
	}
	if err := json.Unmarshal(raw, &asked); err != nil {
		s.t.Errorf("stub: completion body is not chat JSON: %v\n%s", err, raw)
	}
	if asked.Stream == nil || !*asked.Stream {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"chatcmpl-stub","object":"chat.completion","model":"`+stubModel+`",`+
			`"choices":[{"index":0,"message":{"role":"assistant","content":"stub says hello"},"finish_reason":"stop"}],`+
			`"usage":{"prompt_tokens":11,"completion_tokens":3,"total_tokens":14}}`)
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		s.t.Errorf("stub: the response writer cannot flush, so this test cannot stream")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set(sessionHeader, "sess-1")
	w.Header().Set(sessionSourceHeader, "body:prompt_cache_key")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	if quiet {
		// Said nothing, holding the door: only the caller's leaving ends it.
		select {
		case <-r.Context().Done():
			s.once.Do(func() { close(s.cancelled) })
		case <-time.After(30 * time.Second):
		}
		return
	}

	for _, line := range chunks {
		if _, err := io.WriteString(w, line+"\n\n"); err != nil {
			return
		}
		flusher.Flush()
	}
	if noDone {
		return
	}
	if _, err := io.WriteString(w, "data: "+streamDoneMarker+"\n\n"); err != nil {
		return
	}
	flusher.Flush()

	// Said everything, keeping the door open. A reader that stopped at [DONE]
	// has already closed its side; this one notices and leaves. The backstop
	// is so a reader that did NOT stop can never strand the server's Close.
	select {
	case <-r.Context().Done():
	case <-time.After(30 * time.Second):
	}
}

func (s *streamStub) requestBodies() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.bodies))
	copy(out, s.bodies)
	return out
}

// completionArrived says a completion request has reached the stub, so a test
// that means to hang up knows there is something to hang up on.
func (s *streamStub) completionArrived() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.completions > 0
}

// The stub's line builders, in the shapes a router's chunks have. Content
// deltas; a tool call, splittable so argument assembly is the thing under test
// rather than one chunk's JSON; the finish; the usage.
func sseContent(delta string) string {
	return `data: {"choices":[{"index":0,"delta":{"content":` + stubJSONString(delta) + `}}]}`
}

func sseToolCall(index int, id, name, args string) string {
	return fmt.Sprintf(`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":%d,"id":%s,`+
		`"type":"function","function":{"name":%s,"arguments":%s}}]}}]}`,
		index, stubJSONString(id), stubJSONString(name), stubJSONString(args))
}

func sseFinish(reason string) string {
	return `data: {"choices":[{"index":0,"delta":{},"finish_reason":` + stubJSONString(reason) + `}]}`
}

func sseUsage(promptTokens int) string {
	return fmt.Sprintf(`data: {"choices":[],"usage":{"prompt_tokens":%d,"completion_tokens":2,"total_tokens":%d}}`,
		promptTokens, promptTokens+2)
}

func stubJSONString(s string) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		panic("stub: " + err.Error())
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// streamClient wires a Client to a stream stub with the smallest config that
// passes New, the way stubClient does for the waited call's stub.
func streamClient(t *testing.T, stub *streamStub) *Client {
	t.Helper()
	c, err := New(Config{
		BaseURL: stub.baseURL(),
		Model:   stubModel,
		Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("New over the stream stub: %v", err)
	}
	return c
}

// collect runs Stream and returns the deltas in the order the callback saw
// them, failing if Stream fails.
func collect(t *testing.T, c *Client, req Request) (*Reply, []string) {
	t.Helper()
	var deltas []string
	reply, err := c.Stream(context.Background(), req, func(d string) error {
		deltas = append(deltas, d)
		return nil
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	return reply, deltas
}

// A streaming request asks for a stream, asks for the usage a stream would
// otherwise withhold, and changes nothing else about what a waited request
// already sent — same model, same cache key, same tools. And a waited request
// on the same client still says stream: false with no stream_options anywhere
// near it: the existing behaviour, byte for byte.
func TestAStreamedRequestAsksForAStreamAndForItsUsage(t *testing.T) {
	stub := startStreamStub(t)
	stub.Chunks = []string{sseContent("hi"), sseFinish("stop"), sseUsage(11)}
	c := streamClient(t, stub)

	collect(t, c, Request{Conversation: "conv-1", Messages: []transcript.Message{{Role: "user", Content: "go"}}})
	bodies := stub.requestBodies()
	if len(bodies) != 1 {
		t.Fatalf("the stub saw %d completion requests, want 1", len(bodies))
	}

	var streamed struct {
		Model          string          `json:"model"`
		Stream         *bool           `json:"stream"`
		StreamOptions  json.RawMessage `json:"stream_options"`
		PromptCacheKey string          `json:"prompt_cache_key"`
		Tools          json.RawMessage `json:"tools"`
		ToolChoice     string          `json:"tool_choice"`
	}
	if err := json.Unmarshal([]byte(bodies[0]), &streamed); err != nil {
		t.Fatalf("the streamed request is not the chat shape: %v\n%s", err, bodies[0])
	}
	if streamed.Stream == nil || !*streamed.Stream {
		t.Errorf(`stream = %v, want true`, streamed.Stream)
	}
	if string(streamed.StreamOptions) != `{"include_usage":true}` {
		t.Errorf("stream_options = %s, want the usage asked for", streamed.StreamOptions)
	}
	if streamed.Model != stubModel || streamed.PromptCacheKey != "conv-1" {
		t.Errorf("model %q / cache key %q, want the stub's model and the conversation",
			streamed.Model, streamed.PromptCacheKey)
	}
	if len(streamed.Tools) == 0 || streamed.ToolChoice != "auto" {
		t.Errorf("tools %s / tool_choice %q, want the ask_user declaration", streamed.Tools, streamed.ToolChoice)
	}

	// The waited request, after the streamed one, on the same client.
	if _, err := c.Complete(context.Background(), Request{Conversation: "conv-1"}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	last := stub.requestBodies()[len(stub.requestBodies())-1]
	if !strings.Contains(last, `"stream":false`) {
		t.Errorf("a waited request no longer says stream false: %s", last)
	}
	if strings.Contains(last, "stream_options") {
		t.Errorf("a waited request grew stream_options: %s", last)
	}
}

// Every delta reaches the callback, in order, before the call returns, and the
// Reply the stream ends with is Complete's shape: the concatenation of the
// deltas as Content, the finish reason, the usage the last chunk carried, and
// the session headers read like any other answer.
func TestStreamHandsOverEveryDeltaAndReturnsTheWhole(t *testing.T) {
	stub := startStreamStub(t)
	stub.Chunks = []string{
		sseContent("Hel"),
		sseContent("lo "),
		sseContent("everybody"),
		sseFinish("stop"),
		sseUsage(23),
	}
	c := streamClient(t, stub)

	reply, deltas := collect(t, c, Request{Conversation: "conv-2"})

	want := []string{"Hel", "lo ", "everybody"}
	if len(deltas) != len(want) {
		t.Fatalf("deltas = %q, want %q", deltas, want)
	}
	for i := range want {
		if deltas[i] != want[i] {
			t.Errorf("delta %d = %q, want %q", i, deltas[i], want[i])
		}
	}
	if reply.Content != strings.Join(want, "") {
		t.Errorf("Content = %q, want the concatenation %q", reply.Content, strings.Join(want, ""))
	}
	if reply.FinishReason != "stop" {
		t.Errorf("FinishReason = %q, want stop", reply.FinishReason)
	}
	if reply.PromptTokens != 23 {
		t.Errorf("PromptTokens = %d, want the 23 the usage chunk said", reply.PromptTokens)
	}
	if reply.Session != "sess-1" {
		t.Errorf("Session = %q, want the header read like any other answer", reply.Session)
	}
	if reply.Model != stubModel {
		t.Errorf("Model = %q, want %q", reply.Model, stubModel)
	}
}

// [DONE] is the end of the conversation with the router, not the end of the
// connection: a router that keeps a said-done stream open must not hold the
// caller. The stub holds the body open after [DONE]; Stream has to be back
// before that hold would end, or this test times out.
func TestStreamStopsAtTheDoneMarkerNotAtTheConnection(t *testing.T) {
	stub := startStreamStub(t)
	stub.Chunks = []string{sseContent("done and gone"), sseFinish("stop"), sseUsage(5)}
	c := streamClient(t, stub)

	done := make(chan *Reply, 1)
	errs := make(chan error, 1)
	go func() {
		reply, err := c.Stream(context.Background(), Request{Conversation: "conv-3"}, func(string) error { return nil })
		if err != nil {
			errs <- err
			return
		}
		done <- reply
	}()

	select {
	case reply := <-done:
		if reply.Content != "done and gone" {
			t.Errorf("Content = %q, want the text before the marker", reply.Content)
		}
	case err := <-errs:
		t.Fatalf("Stream failed although the stream said [DONE]: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("Stream is still reading a stream that ended at [DONE] five seconds ago")
	}
}

// A tool call streamed in pieces — id, name and the first piece of arguments
// in one chunk, the rest of the arguments in the next — assembles into the one
// call Complete would have returned, arguments in argument order. This is what
// lets an ask_user made mid-stream become an offer exactly as one made at the
// end of a waited call does.
func TestStreamAssemblesAToolCallFromItsFragments(t *testing.T) {
	stub := startStreamStub(t)
	stub.Chunks = []string{
		sseToolCall(0, "call_9", "ask_user", `{"prompt":"Whi`),
		sseToolCall(0, "", "", `ch button?"}`),
		sseFinish("tool_calls"),
		sseUsage(7),
	}
	c := streamClient(t, stub)

	reply, deltas := collect(t, c, Request{Conversation: "conv-4"})

	if len(deltas) != 0 {
		t.Errorf("a call with no text still handed over %q as deltas", deltas)
	}
	if len(reply.ToolCalls) != 1 {
		t.Fatalf("ToolCalls = %+v, want exactly one assembled call", reply.ToolCalls)
	}
	call := reply.ToolCalls[0]
	if call.ID != "call_9" || call.Type != "function" {
		t.Errorf("call id/type = %q/%q, want call_9/function", call.ID, call.Type)
	}
	if call.Function.Name != transcript.AskUser {
		t.Errorf("call name = %q, want %q", call.Function.Name, transcript.AskUser)
	}
	if call.Function.Arguments != `{"prompt":"Which button?"}` {
		t.Errorf("arguments = %q, want the fragments joined in order", call.Function.Arguments)
	}
	if reply.FinishReason != FinishReasonToolCalls {
		t.Errorf("FinishReason = %q, want tool_calls", reply.FinishReason)
	}
}

// A body that ends without [DONE] is a reply whose end nobody attested: it is
// an upstream failure, not a short success, whatever arrived before it. Same
// for a line in the payload position that is not JSON at all — a proxy that
// interleaved an HTML page into the stream must not be read as a model that
// speaks HTML.
func TestAStreamThatNeverEndedOrSpeaksNonsenseFails(t *testing.T) {
	for _, tc := range []struct {
		name   string
		chunks []string
		noDone bool
		want   string
	}{
		{
			name:   "ends before the marker",
			chunks: []string{sseContent("half a sentence"), sseFinish("stop")},
			noDone: true,
			want:   "[DONE]",
		},
		{
			name:   "a chunk that is not JSON",
			chunks: []string{"data: <html>502 Bad Gateway</html>"},
			want:   "not readable",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := startStreamStub(t)
			stub.Chunks = tc.chunks
			stub.NoDone = tc.noDone
			c := streamClient(t, stub)

			var seen []string
			_, err := c.Stream(context.Background(), Request{Conversation: "conv-5"}, func(d string) error {
				seen = append(seen, d)
				return nil
			})
			if err == nil {
				t.Fatalf("Stream returned success for a body that %s; it saw %q", tc.name, seen)
			}
			if !errors.Is(err, ErrUpstream) {
				t.Errorf("error %v does not count as ErrUpstream", err)
			}
			var ue *UpstreamError
			if !errors.As(err, &ue) {
				t.Fatalf("error %v is not an *UpstreamError", err)
			}
			if !strings.Contains(ue.Detail, tc.want) {
				t.Errorf("detail %q does not say %q", ue.Detail, tc.want)
			}
		})
	}
}

// A refusal answers before the stream starts and reads exactly the way
// Complete reads one — status, the router's own sentence as detail, the
// overflow mark for a context-length no. No delta callback ran, because no
// delta ever existed.
func TestARefusalBeforeTheFirstDeltaIsTheRefusalCompleteWouldGive(t *testing.T) {
	stub := startStreamStub(t)
	stub.Refusal = http.StatusBadRequest
	stub.RefusalBody = `{"error":{"message":"the request exceeds the available context size","type":"server_context_full"}}`
	c := streamClient(t, stub)

	deltas := 0
	_, err := c.Stream(context.Background(), Request{Conversation: "conv-6"}, func(string) error {
		deltas++
		return nil
	})
	if err == nil {
		t.Fatal("Stream succeeded against a refusing router")
	}
	if !errors.Is(err, ErrContextOverflow) {
		t.Errorf("error %v does not count as ErrContextOverflow", err)
	}
	var ue *UpstreamError
	if !errors.As(err, &ue) {
		t.Fatalf("error %v is not an *UpstreamError", err)
	}
	if ue.Status != http.StatusBadRequest {
		t.Errorf("Status = %d, want the router's 400", ue.Status)
	}
	if !strings.Contains(ue.Detail, "exceeds the available context size") {
		t.Errorf("detail %q lost the router's sentence", ue.Detail)
	}
	if deltas != 0 {
		t.Errorf("the callback saw %d deltas from a refusal", deltas)
	}
}

// The caller's context is the person holding the connection: cancelling it
// cancels the upstream request. The stub streams nothing and watches; the test
// cancels; the stub's request context going out is the proof the cancellation
// travelled all the way, and Stream's error counts as the context's own.
func TestACallerWhoHangsUpCancelsTheUpstreamStream(t *testing.T) {
	stub := startStreamStub(t)
	stub.Quiet = true
	c := streamClient(t, stub)

	ctx, cancel := context.WithCancel(context.Background())
	errs := make(chan error, 1)
	go func() {
		_, err := c.Stream(ctx, Request{Conversation: "conv-7"}, func(string) error { return nil })
		errs <- err
	}()

	// Let the call reach the stub before hanging up, so this cancels a stream
	// in flight rather than a request that never started.
	deadline := time.After(5 * time.Second)
	for !stub.completionArrived() {
		select {
		case <-deadline:
			t.Fatal("the hung-up call never reached the stub")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()

	select {
	case err := <-errs:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("error %v does not count as context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stream is still waiting on a stream its caller cancelled")
	}

	select {
	case <-stub.cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("the cancellation never reached the stub's request")
	}
}

// An error from the callback ends the stream at once and comes back unchanged:
// the caller's own failure — a write to a person who hung up, say — must stay
// tellable from a router's, because what the caller stores differs between the
// two.
func TestAnErrorFromTheCallbackEndsTheStreamAndIsReturnedUnchanged(t *testing.T) {
	stub := startStreamStub(t)
	stub.Chunks = []string{sseContent("one"), sseContent("two"), sseFinish("stop"), sseUsage(3)}
	c := streamClient(t, stub)

	boom := errors.New("the person's connection went away")
	seen := 0
	_, err := c.Stream(context.Background(), Request{Conversation: "conv-8"}, func(string) error {
		seen++
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("error = %v, want the callback's own boom", err)
	}
	if seen != 1 {
		t.Errorf("the callback ran %d times, want it stopped at the first refusal", seen)
	}
}

// Lines that are framing rather than payload — a comment, another SSE field,
// the blank separators — are walked past without a callback, and a chunk whose
// content delta is empty (routers do send those) is not handed over either: a
// delta of nothing is not something that was said.
func TestFramingLinesAndEmptyDeltasAreNotDeltas(t *testing.T) {
	stub := startStreamStub(t)
	stub.Chunks = []string{
		": keep-alive comment",
		"event: whatever-a-router-feels-like",
		"id: 17",
		sseContent(""),
		sseContent("real"),
		sseFinish("stop"),
		sseUsage(4),
	}
	c := streamClient(t, stub)

	reply, deltas := collect(t, c, Request{Conversation: "conv-9"})
	if len(deltas) != 1 || deltas[0] != "real" {
		t.Errorf("deltas = %q, want just the one real delta", deltas)
	}
	if reply.Content != "real" {
		t.Errorf("Content = %q, want %q", reply.Content, "real")
	}
}
