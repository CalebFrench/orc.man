package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"orc.man/internal/timers"
	"orc.man/internal/transcript"
)

// The client's own tests: what it sends, what it reads, what it refuses. The
// endpoint's behaviour on top of this is tested in internal/server against the
// shared fake upstream; what lives here is the parts of the contract that only the
// client can get wrong — the bytes on the wire, the reading of the model list, and
// which failures are which.
//
// stubModel is what this package's tests call a model. It is not a real model's
// name, and no test here depends on one.
const stubModel = "StubModel-1"

// routerStub is the two calls this package makes, answered from strings and
// recorded verbatim. It is deliberately dumber than the fake the server tests
// share: a client test wants the exact body it sent and the exact body it was
// given, and nothing in between.
type routerStub struct {
	t *testing.T
	s *httptest.Server

	// Models and Completion are the bodies. An empty Models means the stub
	// answers the list with nothing usable: a router that lists no models.
	Models     string
	Completion string

	// ModelsStatus and CompletionStatus default to 200.
	ModelsStatus     int
	CompletionStatus int

	// Hold, when set, is a completion that never answers until the channel is
	// closed. A test that wants a router slower than its timeout wants the call to
	// be outstanding, not merely late: closing the channel on cleanup keeps the
	// stub from holding the test open for however long it was pretending to think.
	Hold chan struct{}

	// NoBody makes the completion answer empty, which is a router that refuses
	// without the courtesy of a sentence.
	NoBody bool

	mu  sync.Mutex
	got []stubRequest
}

type stubRequest struct {
	method string
	path   string
	auth   string
	body   string
}

func startStub(t *testing.T) *routerStub {
	t.Helper()
	stub := &routerStub{t: t}
	stub.s = httptest.NewServer(http.HandlerFunc(stub.serve))
	t.Cleanup(stub.s.Close)
	return stub
}

// baseURL is what router.base_url is set to: the stub serves under /v1, the way a
// router's OpenAI-compatible root does.
func (s *routerStub) baseURL() string { return s.s.URL + "/v1" }

func (s *routerStub) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/v1/chat/completions" && s.Hold != nil {
		select {
		case <-s.Hold:
		case <-r.Context().Done():
		}
	}

	body := ""
	if r.Body != nil {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			s.t.Errorf("stub: read the body: %v", err)
		}
		body = string(raw)
	}

	s.mu.Lock()
	s.got = append(s.got, stubRequest{method: r.Method, path: r.URL.Path, auth: r.Header.Get("Authorization"), body: body})
	status, answer := 200, ""
	switch r.URL.Path {
	case "/v1/models":
		if s.ModelsStatus != 0 {
			status = s.ModelsStatus
		}
		answer = s.modelList()
	case "/v1/chat/completions":
		if s.CompletionStatus != 0 {
			status = s.CompletionStatus
		}
		answer = s.completionBody()
	default:
		status, answer = http.StatusNotFound, "stub: no "+r.Method+" "+r.URL.Path
	}
	s.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	fmt.Fprint(w, answer)
}

// modelList defaults to one entry for stubModel with a context length, which is
// what every test that is not about the model list needs and nothing else.
func (s *routerStub) modelList() string {
	if s.Models != "" {
		return s.Models
	}
	return `{"object":"list","data":[{"id":"` + stubModel + `","object":"model","meta":{"n_ctx":4096}}]}`
}

// completionBody defaults to a plain assistant turn reporting a prompt of eleven
// tokens, so a test that does not care about usage still has one.
func (s *routerStub) completionBody() string {
	if s.NoBody {
		return ""
	}
	if s.Completion != "" {
		return s.Completion
	}
	return `{"id":"chatcmpl-stub","object":"chat.completion","model":"` + stubModel + `",` +
		`"choices":[{"index":0,"message":{"role":"assistant","content":"stub says hello"},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":11,"completion_tokens":3,"total_tokens":14}}`
}

func (s *routerStub) requests() []stubRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.got)
}

// reset forgets what arrived, leaving the answers alone: the assertions after this
// one are about the call it is about to make.
func (s *routerStub) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.got = nil
}

// stubClient builds a client over the stub with the smallest wiring that passes
// New: the stub's address, a model, a timeout. tune is where a test says what it
// cares about, so nothing here quietly decides a test's defaults for it.
func stubClient(t *testing.T, stub *routerStub, tune func(*Config)) *Client {
	t.Helper()
	cfg := Config{
		BaseURL: stub.baseURL(),
		Model:   stubModel,
		Timeout: 5 * time.Second,
	}
	if tune != nil {
		tune(&cfg)
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatalf("New over the stub: %v", err)
	}
	return c
}

// A client built from a config that cannot name a router, a model or a deadline is
// refused at New, naming the key a person has to edit: these are the three things
// every call needs, and a call that starts out unable to answer is worse than a
// server that refuses to start.
func TestNewRefusesAConfigThatCannotCallARouter(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tweak func(*Config)
		want  string
	}{
		{"no base url", func(c *Config) { c.BaseURL = "" }, "router.base_url"},
		{"a url with no scheme", func(c *Config) { c.BaseURL = "127.0.0.1:8000" }, "router.base_url"},
		{"a url with no host", func(c *Config) { c.BaseURL = "http://" }, "router.base_url"},
		{"a url that is not a url", func(c *Config) { c.BaseURL = "/v1" }, "router.base_url"},
		{"no model", func(c *Config) { c.Model = "" }, "model.default"},
		{"no timeout", func(c *Config) { c.Timeout = 0 }, "model.timeout"},
		{"a timeout in the past", func(c *Config) { c.Timeout = -time.Second }, "model.timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{BaseURL: "http://127.0.0.1:1/v1", Model: stubModel, Timeout: time.Minute}
			tc.tweak(&cfg)

			_, err := New(cfg)
			if err == nil {
				t.Fatalf("New took a config with %s and will now make calls nobody can answer", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not name %s", err, tc.want)
			}
		})
	}
}

// The trailing slash of a base URL and the leading slash of a path would otherwise
// meet as "//v1//chat/completions", which a router reads as a path it has no
// handler for. One form is kept, whatever the config wrote.
func TestABaseUrlIsJoinedWithoutADoubledSlash(t *testing.T) {
	stub := startStub(t)
	c := stubClient(t, stub, func(cfg *Config) { cfg.BaseURL = stub.baseURL() + "/" })

	if _, err := c.Complete(context.Background(), Request{Conversation: "conv1", Messages: msg("hi")}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	for _, got := range stub.requests() {
		if strings.Contains(got.path, "//") {
			t.Errorf("the request went to %q, want a path with no doubled slash", got.path)
		}
	}
}

// What a call costs the router is what the whole first half of this ticket is
// about, so the body is read as bytes rather than through the client's own types:
// a field renamed by this package's encoder is exactly as invisible to the router
// as one never sent.
func TestTheCompletionRequestBody(t *testing.T) {
	stub := startStub(t)
	// The router holds the model the call asks for and not the client's default,
	// so a body naming the wrong one cannot pass by reading a budget off the right.
	stub.Models = `{"object":"list","data":[{"id":"Other-1","meta":{"n_ctx":2048}}]}`
	c := stubClient(t, stub, func(cfg *Config) {
		cfg.APIKey = "sk-stub-key"
		cfg.SystemPrompt = "Be brief."
		// A pinned clock, so the assertion below states the exact system message
		// the router gets — prompt and time line — rather than a shape.
		cfg.Now = func() time.Time {
			return time.Date(2026, 2, 11, 9, 30, 47, 0, time.UTC)
		}
	})

	_, err := c.Complete(context.Background(), Request{
		Model:        "Other-1",
		Conversation: "conv-abc",
		Messages:     msg("first", "second"),
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}

	var got stubRequest
	for _, r := range stub.requests() {
		if r.method == http.MethodPost {
			got = r
		}
	}
	if got.body == "" {
		t.Fatalf("no completion POST arrived: %v", stub.requests())
	}
	if got.auth != "Bearer sk-stub-key" {
		t.Errorf("Authorization = %q, want the bearer form of the configured key", got.auth)
	}

	var body map[string]json.RawMessage
	if err := json.Unmarshal([]byte(got.body), &body); err != nil {
		t.Fatalf("the body is not JSON: %v\n%s", err, got.body)
	}

	for _, key := range []string{"model", "messages", "stream", "prompt_cache_key", "tools", "tool_choice"} {
		if _, ok := body[key]; !ok {
			t.Errorf("the body carries no %q: %s", key, got.body)
		}
	}
	if string(body["model"]) != `"Other-1"` {
		t.Errorf("model = %s, want the model the call asked for", body["model"])
	}
	if string(body["stream"]) != `false` {
		t.Errorf("stream = %s, want the literal false", body["stream"])
	}
	if string(body["prompt_cache_key"]) != `"conv-abc"` {
		t.Errorf("prompt_cache_key = %s, want the conversation id", body["prompt_cache_key"])
	}
	if string(body["tool_choice"]) != `"auto"` {
		t.Errorf("tool_choice = %s, want auto", body["tool_choice"])
	}

	var messages []transcript.Message
	if err := json.Unmarshal(body["messages"], &messages); err != nil {
		t.Fatalf("messages: %v", err)
	}
	// The system message is the configured prompt with the current UTC time
	// appended — one line, at whole-minute granularity, from the injected
	// clock. A timer duration the model sets has to be anchored to a now the
	// server can check, and this line is where the model learns that now.
	if len(messages) != 3 || messages[0].Role != "system" ||
		messages[0].Content != "Be brief.\nCurrent UTC time: 2026-02-11T09:30Z" {
		t.Errorf("messages = %+v, want the system prompt with its UTC time line, then the two turns", messages)
	}
	if messages[2].Role != "user" || messages[2].Content != "second" {
		t.Errorf("the last message is %+v, want the newest turn", messages[2])
	}
}

// A completion that is not a completion — unreadable JSON, or JSON holding no
// choices — is a failed call, not an empty reply. An empty assistant turn stored
// against a conversation would be a turn nobody spoke.
func TestACompletionThatIsNotACompletionIsAFailedCall(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"not JSON at all", `<html>502 Bad Gateway</html>`, "not readable"},
		{"no choices", `{"id":"chatcmpl-stub","choices":[]}`, "no choices"},
		{"choices that are not objects", `{"choices":[7]}`, "not readable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := startStub(t)
			stub.Completion = tc.body
			c := stubClient(t, stub, nil)

			_, err := c.Complete(context.Background(), Request{Conversation: "conv1", Messages: msg("hi")})
			if err == nil {
				t.Fatal("a completion that is not one was accepted")
			}
			if !errors.Is(err, ErrUpstream) {
				t.Errorf("error %v does not report itself as an upstream failure", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not say %s", err, tc.want)
			}
		})
	}
}

// The two numbers a conversation is measured against: what the model holds, which
// is the router's, and what a conversation gets to grow into, which is the smaller
// of that and the configured window. The window can only ask for less.
func TestBudgetAndWorkingWindow(t *testing.T) {
	for _, tc := range []struct {
		name      string
		nCtx      int
		maxTokens int
		wantNCtx  int
		wantWork  int
	}{
		{"no window set", 8192, 0, 8192, 8192},
		{"a window inside", 8192, 2048, 8192, 2048},
		{"a window wider than the model", 8192, 100000, 8192, 8192},
		{"a window equal to it", 8192, 8192, 8192, 8192},
		{"a window of one token", 8192, 1, 8192, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := startStub(t)
			stub.Models = `{"object":"list","data":[{"id":"` + stubModel + `","meta":{"n_ctx":` + strconv.Itoa(tc.nCtx) + `}}]}`
			c := stubClient(t, stub, func(cfg *Config) { cfg.MaxContextTokens = tc.maxTokens })

			b, err := c.BudgetFor(context.Background(), "")
			if err != nil {
				t.Fatalf("BudgetFor: %v", err)
			}
			if b.NCtx != tc.wantNCtx || b.Working != tc.wantWork {
				t.Errorf("budget = %+v, want n_ctx %d and a working window of %d", b, tc.wantNCtx, tc.wantWork)
			}
			if b.Model != stubModel {
				t.Errorf("budget names model %q, want the one it was read for", b.Model)
			}
		})
	}
}

// A model the router cannot give a length for is refused before the prompt is
// paid for, and the refusal names the entry: a typo in a model name, a router that
// loaded a model without declaring its length, and a router with nothing loaded are
// three different things to fix and one line of log has to tell them apart.
func TestABudgetRefusalNamesTheEntryItCameFrom(t *testing.T) {
	for _, tc := range []struct {
		name   string
		models string
		is     error
		want   string
	}{
		{
			name:   "no entry for it",
			models: `{"object":"list","data":[{"id":"Another-1","meta":{"n_ctx":4096}}]}`,
			is:     ErrUnknownModel,
			want:   stubModel,
		},
		{
			name:   "an empty list",
			models: `{"object":"list","data":[]}`,
			is:     ErrUnknownModel,
			want:   stubModel,
		},
		{
			name:   "no meta at all",
			models: `{"object":"list","data":[{"id":"` + stubModel + `"}]}`,
			is:     ErrNoContextLength,
			want:   stubModel,
		},
		{
			name:   "a meta with no n_ctx",
			models: `{"object":"list","data":[{"id":"` + stubModel + `","meta":{"n_vocab":1}}]}`,
			is:     ErrNoContextLength,
			want:   stubModel,
		},
		{
			name:   "an n_ctx of zero",
			models: `{"object":"list","data":[{"id":"` + stubModel + `","meta":{"n_ctx":0}}]}`,
			is:     ErrNoContextLength,
			want:   stubModel,
		},
		{
			name:   "a model list that is not one",
			models: `<html>not a router</html>`,
			is:     ErrUpstream,
			want:   "not readable",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := startStub(t)
			stub.Models = tc.models
			c := stubClient(t, stub, nil)

			_, err := c.BudgetFor(context.Background(), "")
			if err == nil {
				t.Fatal("a model with no usable length was given a budget anyway")
			}
			if !errors.Is(err, tc.is) {
				t.Errorf("error %v is not %v", err, tc.is)
			}
			if !errors.Is(err, ErrUpstream) {
				t.Errorf("error %v does not report itself as an upstream failure", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not name %s", err, tc.want)
			}

			// And no completion was attempted for a model that cannot be budgeted.
			for _, got := range stub.requests() {
				if got.method == http.MethodPost {
					t.Errorf("a completion was sent for a model with no length: %s", got.path)
				}
			}
		})
	}
}

// CheckAtStart is the question a server asks before it listens. It refuses what a
// router says is wrong about the default model and nothing else — in particular
// not a router that has not come up yet, which is a matter of ordering and not of
// anybody's config.
func TestCheckAtStart(t *testing.T) {
	t.Run("an entry with a length is accepted", func(t *testing.T) {
		stub := startStub(t)
		if err := stubClient(t, stub, nil).CheckAtStart(context.Background()); err != nil {
			t.Errorf("CheckAtStart refused a router that answers with a length: %v", err)
		}
	})

	for _, tc := range []struct{ name, models, want string }{
		{"no entry", `{"object":"list","data":[{"id":"Other-1","meta":{"n_ctx":4096}}]}`, stubModel},
		{"no n_ctx", `{"object":"list","data":[{"id":"` + stubModel + `","meta":{}}]}`, stubModel},
		{"a list that is not one", `nonsense`, "not readable"},
		{"a router that answers no", `{"error":"model list is private"}`, ""},
	} {
		t.Run("refused: "+tc.name, func(t *testing.T) {
			stub := startStub(t)
			stub.Models = tc.models

			err := stubClient(t, stub, nil).CheckAtStart(context.Background())
			if err == nil {
				t.Fatal("CheckAtStart accepted a router that says nothing usable about the default model")
			}
			if !errors.Is(err, ErrUpstream) {
				t.Errorf("error %v does not report itself as an upstream failure", err)
			}
			if tc.want != "" && !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not name %s", err, tc.want)
			}
		})
	}

	t.Run("a router that does not answer is not refused", func(t *testing.T) {
		// A port with nothing behind it: the router is down, restarting, or not
		// reachable from here, and none of that is a mistake in a config file.
		addr := closedAddr(t)
		c, err := New(Config{BaseURL: "http://" + addr + "/v1", Model: stubModel, Timeout: 2 * time.Second})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := c.CheckAtStart(context.Background()); err != nil {
			t.Errorf("CheckAtStart refused to start over a router that is down: %v", err)
		}

		// The same silence on a call is a failed turn, and says so.
		_, err = c.Complete(context.Background(), Request{Conversation: "conv1", Messages: msg("hi")})
		if err == nil || !errors.Is(err, ErrUpstream) {
			t.Errorf("Complete over a silent router = %v, want an upstream failure", err)
		}
	})
}

// A refusal is passed through in the router's own words, in whichever shape it
// wrote them, because whether to retry, shorten or reconfigure is a question only
// the router's sentence answers. The status travels with it, and none of these is
// an overflow.
func TestARefusalPassesTheRoutersOwnWordsThrough(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{
			name:   "the OpenAI shape",
			status: http.StatusBadRequest,
			body:   `{"error":{"message":"the model is busy right now","type":"server_error"}}`,
			want:   "the model is busy right now",
		},
		{
			name:   "an error that is a bare string",
			status: http.StatusBadRequest,
			body:   `{"error":"no such sampler"}`,
			want:   `{"error":"no such sampler"}`,
		},
		{
			name:   "an error page from something in front",
			status: http.StatusBadGateway,
			body:   `<html><body>502 Bad Gateway</body></html>`,
			want:   "502 Bad Gateway",
		},
		{
			name:   "nothing at all",
			status: http.StatusServiceUnavailable,
			body:   ``,
			want:   "the router gave no reason",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := startStub(t)
			stub.CompletionStatus = tc.status
			stub.Completion = tc.body
			stub.NoBody = tc.body == ""
			c := stubClient(t, stub, nil)

			_, err := c.Complete(context.Background(), Request{Conversation: "conv1", Messages: msg("hi")})
			if err == nil {
				t.Fatalf("a %d from the router was accepted", tc.status)
			}
			var ue *UpstreamError
			if !errors.As(err, &ue) {
				t.Fatalf("error %v is not an *UpstreamError", err)
			}
			if !errors.Is(err, ErrUpstream) {
				t.Errorf("error %v does not report itself as an upstream failure", err)
			}
			if ue.IsContextOverflow() {
				t.Errorf("error %v is typed a context overflow, and a rewrite of the conversation would follow", err)
			}
			if ue.Status != tc.status {
				t.Errorf("Status = %d, want the router's %d", ue.Status, tc.status)
			}
			if !strings.Contains(ue.Detail, tc.want) {
				t.Errorf("Detail = %q, want the router's words %q", ue.Detail, tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not carry the router's words", err)
			}
		})
	}
}

// A router that answers a refusal with an error page fifty kilobytes long gets its
// detail cut short: the cap exists so a refusal stays a line, and what is cut says
// so rather than silently ending.
func TestARefusalTooLongToCarrySaysItWasCut(t *testing.T) {
	stub := startStub(t)
	stub.CompletionStatus = http.StatusInternalServerError
	stub.Completion = `{"error":{"message":"` + strings.Repeat("x", maxDetailBytes+5000) + `"}}`
	c := stubClient(t, stub, nil)

	_, err := c.Complete(context.Background(), Request{Conversation: "conv1", Messages: msg("hi")})
	var ue *UpstreamError
	if !errors.As(err, &ue) {
		t.Fatalf("error %v is not an *UpstreamError", err)
	}
	if !strings.HasSuffix(ue.Detail, "(truncated)") {
		t.Errorf("Detail ends %q, want the mark saying it was cut", ue.Detail[len(ue.Detail)-20:])
	}
	if len(ue.Detail) > maxDetailBytes+len("… (truncated)") {
		t.Errorf("Detail is %d bytes, want at most %d", len(ue.Detail), maxDetailBytes+len("… (truncated)"))
	}
}

// The refusal that means the prompt is longer than the model is written several
// ways — llama.cpp's own notification, the OpenAI code, a proxy's sentence — and
// all of them arrive as a context overflow, whatever status they arrived with.
// Everything else stays an ordinary failure: mistaking a refusal for an overflow
// costs somebody a compaction they did not need.
func TestAContextOverflowRefusalIsTyped(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{
		{http.StatusBadRequest, `{"error":{"message":"nctx_exceed: server_context_full"}}`},
		{http.StatusInternalServerError, `{"error":{"message":"The input (9100 tokens) is longer than the model's context length (8192 tokens)."}}`},
		{http.StatusBadRequest, `{"error":{"message":"This model's maximum context length is 8192 tokens. Please reduce the length of the messages.","code":"context_length_exceeded"}}`},
		{http.StatusRequestEntityTooLarge, `{"error":{"message":"prompt (12000 tokens) exceeds the available context size (8192 tokens)"}}`},
		{http.StatusBadRequest, `prompt is too long: 9000 tokens for a 8192 context`},
	} {
		stub := startStub(t)
		stub.CompletionStatus = tc.status
		stub.Completion = tc.body
		c := stubClient(t, stub, nil)

		_, err := c.Complete(context.Background(), Request{Conversation: "conv1", Messages: msg("hi")})
		if !errors.Is(err, ErrContextOverflow) {
			t.Errorf("a %d answering %s is %v, want a context overflow", tc.status, tc.body, err)
		}
		if !errors.Is(err, ErrUpstream) {
			t.Errorf("a context overflow %v is not an upstream failure", err)
		}

		var ue *UpstreamError
		if errors.As(err, &ue) && !ue.IsContextOverflow() {
			t.Errorf("the error's own report is %v, want it to say overflow", err)
		}
	}

	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"a key nobody gave", http.StatusUnauthorized, `{"error":{"message":"invalid or missing API key"}}`},
		{"a model that is not loaded", http.StatusNotFound, `{"error":{"message":"model not found"}}`},
		{"a sampler that fell over", http.StatusInternalServerError, `{"error":{"message":"sampler crashed mid-generation"}}`},
		{"a sentence about a length", http.StatusBadRequest, `{"error":{"message":"the requested length is over the maximum tokens for one reply"}}`},
		// The three that used to be marked as overflows by a bare substring, and
		// would have set off ticket conversation-compaction-e421c72c on a
		// conversation that fitted: load, a parameter complaint and a field name
		// all say these words about something that is not the prompt's length.
		{"a rate limit on tokens", http.StatusTooManyRequests, `{"error":{"message":"Rate limit reached: too many tokens per minute. Try again in 12 seconds."}}`},
		{"a parameter complaint naming n_ctx", http.StatusBadRequest, `{"error":{"message":"unknown parameter n_ctx: set it when the model is loaded","param":"n_ctx"}}`},
		{"a field called context_length", http.StatusBadRequest, `{"error":{"message":"field context_length is not accepted by this endpoint","fields":["context_length","n_ctx"]}}`},
		{"a debug dump of load settings", http.StatusBadRequest, `{"error":{"message":"reload refused","settings":{"n_ctx":8192,"n_batch":512,"context_length":8192}}}`},
	} {
		stub := startStub(t)
		stub.CompletionStatus = tc.status
		stub.Completion = tc.body
		c := stubClient(t, stub, nil)

		_, err := c.Complete(context.Background(), Request{Conversation: "conv1", Messages: msg("hi")})
		if errors.Is(err, ErrContextOverflow) {
			t.Errorf("%s was typed a context overflow: %v", tc.name, err)
		}
		if !errors.Is(err, ErrUpstream) {
			t.Errorf("%s is %v, want an upstream failure", tc.name, err)
		}
	}

	// An error that came from nowhere near the router is not an overflow either:
	// the check is on the router's refusal and on nothing else.
	if (&UpstreamError{Detail: "the context length is a matter of opinion"}).IsContextOverflow() {
		t.Error("an *UpstreamError with no Kind is reported as an overflow")
	}
}

// The model the failure names is the model the call was made for. A conversation
// with meta.model set is called with that model, so that is the entry its log line
// and its 502 have to name: reporting the configured default instead sends whoever
// is reading the log to a model that was never called, which is the same mistake
// this package goes out of its way to avoid on the budget side.
func TestAFailureNamesTheModelTheCallWasMadeFor(t *testing.T) {
	const override = "OverrideModel-7"

	t.Run("a refusal from the completion", func(t *testing.T) {
		stub := startStub(t)
		stub.Models = `{"object":"list","data":[{"id":"` + override + `","meta":{"n_ctx":2048}}]}`
		stub.CompletionStatus = http.StatusInternalServerError
		stub.Completion = `{"error":{"message":"sampler fell over"}}`
		c := stubClient(t, stub, nil)

		_, err := c.Complete(context.Background(), Request{Model: override, Conversation: "conv1", Messages: msg("hi")})
		var ue *UpstreamError
		if !errors.As(err, &ue) {
			t.Fatalf("Complete = %v, want an *UpstreamError", err)
		}
		if ue.Model != override {
			t.Errorf("error names model %q, want the one the call asked for", ue.Model)
		}
		if !strings.Contains(err.Error(), override) || strings.Contains(err.Error(), stubModel) {
			t.Errorf("error %q does not name %q and only that model", err, override)
		}
	})

	t.Run("a refusal from the model list", func(t *testing.T) {
		stub := startStub(t)
		stub.ModelsStatus = http.StatusServiceUnavailable
		stub.Models = `{"error":"the model list is private"}`
		c := stubClient(t, stub, nil)

		_, err := c.BudgetFor(context.Background(), override)
		var ue *UpstreamError
		if !errors.As(err, &ue) {
			t.Fatalf("BudgetFor = %v, want an *UpstreamError", err)
		}
		if ue.Model != override || !strings.Contains(err.Error(), override) {
			t.Errorf("error %q (model %q) does not name the model the list was read for", err, ue.Model)
		}
	})

	t.Run("a router that answers nothing", func(t *testing.T) {
		c, err := New(Config{BaseURL: "http://" + closedAddr(t) + "/v1", Model: stubModel, Timeout: 2 * time.Second})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = c.Complete(context.Background(), Request{Model: override, Conversation: "conv1", Messages: msg("hi")})
		var ue *UpstreamError
		if !errors.As(err, &ue) {
			t.Fatalf("Complete over a silent router = %v, want an *UpstreamError", err)
		}
		if ue.Model != override || strings.Contains(err.Error(), stubModel) {
			t.Errorf("error %q (model %q) does not name the model the call was for", err, ue.Model)
		}
	})

	// And a call with no model of its own still names the default, since that is
	// the model it was made for.
	t.Run("the default when the call named none", func(t *testing.T) {
		stub := startStub(t)
		stub.CompletionStatus = http.StatusBadGateway
		stub.Completion = `{"error":{"message":"upstream exploded"}}`
		c := stubClient(t, stub, nil)

		_, err := c.Complete(context.Background(), Request{Conversation: "conv1", Messages: msg("hi")})
		var ue *UpstreamError
		if !errors.As(err, &ue) {
			t.Fatalf("Complete = %v, want an *UpstreamError", err)
		}
		if ue.Model != stubModel {
			t.Errorf("error names model %q, want the configured default %q", ue.Model, stubModel)
		}
	})
}

// model.timeout is a promise about how long a person waits, not a suggestion: a
// router that never answers at all is answered as a failed call that says how long
// it waited, and the conversation is left alone.
func TestTheTimeoutIsKept(t *testing.T) {
	stub := startStub(t)
	hold := make(chan struct{})
	// Registered after startStub's, so it runs first: the held call is released
	// before the stub is closed, and the test ends when the client gives up rather
	// than when the stub is finally allowed to finish.
	t.Cleanup(func() { close(hold) })
	stub.Hold = hold
	c := stubClient(t, stub, func(cfg *Config) { cfg.Timeout = 100 * time.Millisecond })

	started := time.Now()
	_, err := c.Complete(context.Background(), Request{Conversation: "conv1", Messages: msg("hi")})
	if err == nil {
		t.Fatal("a completion that outstayed the timeout was awaited forever")
	}
	// The stub answers nothing at all. Coming back in well under a second is what
	// proves it was the client's own deadline that ended the call.
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Errorf("the call gave up after %s, long after the 100ms it was given", elapsed)
	}
	if !errors.Is(err, ErrUpstream) {
		t.Errorf("error %v does not report itself as an upstream failure", err)
	}
	if !strings.Contains(err.Error(), "100ms") {
		t.Errorf("error %q does not say how long it waited", err)
	}
}

// The promise about the timeout is about model.timeout, not about whichever
// http.Client happened to be handed over: Config.HTTP exists so a test (or a
// caller with its own transport) can bring one, and one with no deadline of its own
// — or with an hour in it — must not turn a bounded call into an unbounded one.
// What ends the call is the deadline on the request's context, so both of these
// come back at 100ms.
func TestTheTimeoutBindsAClientThatBringsOneOfItsOwn(t *testing.T) {
	for _, tc := range []struct {
		name string
		http *http.Client
	}{
		{"no timeout of its own", &http.Client{}},
		{"an hour of its own", &http.Client{Timeout: time.Hour}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := startStub(t)
			hold := make(chan struct{})
			// Registered after startStub's, so it runs first: the held call is
			// released before the stub closes.
			t.Cleanup(func() { close(hold) })
			stub.Hold = hold

			c := stubClient(t, stub, func(cfg *Config) {
				cfg.Timeout = 100 * time.Millisecond
				cfg.HTTP = tc.http
			})

			started := time.Now()
			_, err := c.Complete(context.Background(), Request{Conversation: "conv1", Messages: msg("hi")})
			if err == nil {
				t.Fatal("a completion that outstayed model.timeout was awaited")
			}
			if !errors.Is(err, ErrUpstream) {
				t.Errorf("error %v does not report itself as an upstream failure", err)
			}
			if elapsed := time.Since(started); elapsed > time.Second {
				t.Errorf("the call gave up after %s, want model.timeout's 100ms and not the client's %v",
					elapsed, tc.http.Timeout)
			}
			if !strings.Contains(err.Error(), "100ms") {
				t.Errorf("error %q does not say the wait ran out at model.timeout", err)
			}
		})
	}
}

// The configured key is not repeated: a router that quotes it back inside its own
// error message is a router whose message this application passes to an endpoint
// response and to a log line.
func TestAKeyTheRouterQuotesBackIsNotPassedOn(t *testing.T) {
	const key = "sk-stub-key-not-a-real-one"

	stub := startStub(t)
	stub.CompletionStatus = http.StatusUnauthorized
	stub.Completion = `{"error":{"message":"invalid API key ` + key + ` for this router"}}`
	c := stubClient(t, stub, func(cfg *Config) { cfg.APIKey = key })

	_, err := c.Complete(context.Background(), Request{Conversation: "conv1", Messages: msg("hi")})
	if err == nil {
		t.Fatal("a 401 from the router was accepted")
	}
	if strings.Contains(err.Error(), key) {
		t.Errorf("the error carries the configured key: %v", err)
	}
	if !strings.Contains(err.Error(), "[redacted]") {
		t.Errorf("error %q does not say a key was there", err)
	}
}

// The arguments of an ask_user call, read strictly enough that nothing the log
// cannot answer gets through, and loosely enough that a model adding fields it was
// not told about is read past rather than refused.
func TestParseAskUser(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    string
		want    AskUserOptions
		wantErr bool
	}{
		{
			name: "a question and two buttons",
			args: `{"prompt":"Which one?","options":[{"name":"left"},{"name":"right","detail":"the other"}]}`,
			want: AskUserOptions{
				Prompt:  "Which one?",
				Options: []AskOption{{Name: "left"}, {Name: "right", Detail: "the other"}},
			},
		},
		{
			name: "fields the model invented",
			args: `{"prompt":"Which one?","id":"x","options":[{"name":"left","id":"1","source":"m"}]}`,
			want: AskUserOptions{Prompt: "Which one?", Options: []AskOption{{Name: "left"}}},
		},
		{
			name: "an unlabelled button dropped",
			args: `{"prompt":"Which one?","options":[{"name":"left"},{"name":"  "},{"detail":"no label"}]}`,
			want: AskUserOptions{Prompt: "Which one?", Options: []AskOption{{Name: "left"}}},
		},
		{
			name: "whitespace trimmed off both ends",
			args: `{"prompt":"  Which one?  ","options":[{"name":"  left  "}]}`,
			want: AskUserOptions{Prompt: "Which one?", Options: []AskOption{{Name: "left"}}},
		},
		{name: "no arguments at all", args: ``, wantErr: true},
		{name: "text that is not JSON", args: `Which one?`, wantErr: true},
		{name: "an array", args: `["left","right"]`, wantErr: true},
		{name: "no prompt", args: `{"options":[{"name":"left"}]}`, wantErr: true},
		{name: "a blank prompt", args: `{"prompt":"   ","options":[{"name":"left"}]}`, wantErr: true},
		{name: "no options", args: `{"prompt":"Which one?"}`, wantErr: true},
		{name: "empty options", args: `{"prompt":"Which one?","options":[]}`, wantErr: true},
		{name: "options that are not objects", args: `{"prompt":"Which one?","options":["left"]}`, wantErr: true},
		{name: "options with no labels", args: `{"prompt":"Which one?","options":[{"name":""}]}`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseAskUser(transcript.ToolCall{
				Function: transcript.Function{
					Name:      transcript.AskUser,
					Arguments: tc.args,
				},
			})
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ask_user arguments %q were accepted as %+v, want a refusal", tc.args, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseAskUser(%q): %v", tc.args, err)
			}
			if got.Prompt != tc.want.Prompt {
				t.Errorf("prompt = %q, want %q", got.Prompt, tc.want.Prompt)
			}
			if len(got.Options) != len(tc.want.Options) {
				t.Fatalf("%d options, want %d: %+v", len(got.Options), len(tc.want.Options), got.Options)
			}
			for i := range got.Options {
				if got.Options[i] != tc.want.Options[i] {
					t.Errorf("option %d = %+v, want %+v", i, got.Options[i], tc.want.Options[i])
				}
			}
		})
	}
}

// Which function a reply called is a question with one answer worth acting on.
func TestAskUserCallPicksTheOneCallThatMatters(t *testing.T) {
	calls := []transcript.ToolCall{
		{Function: transcript.Function{Name: "something_else", Arguments: "{}"}},
		{Function: transcript.Function{Name: transcript.AskUser, Arguments: `{"prompt":"q","options":[{"name":"a"}]}`}},
	}

	call, ok := AskUserCall(calls)
	if !ok || call.Function.Name != transcript.AskUser {
		t.Fatalf("AskUserCall(%v) = %+v, want the ask_user one", calls, call)
	}
	if _, ok := AskUserCall(calls[:1]); ok {
		t.Error("a call naming another function was read as ask_user")
	}
	if _, ok := AskUserCall(nil); ok {
		t.Error("no calls at all was read as ask_user")
	}
}

// ask_user's own declaration, whole: the offer is one way to ask and the
// declaration says so — required prompt and options, and no reply knob.
// (The whole tools array of a turn is TurnTools, tested beside it.)
func TestAskUserToolDeclaresOnlyTheQuestion(t *testing.T) {
	tool := AskUserTool()
	if tool.Type != "function" || tool.Function.Name != transcript.AskUser {
		t.Errorf("AskUserTool = %s %q, want the function %s", tool.Type, tool.Function.Name, transcript.AskUser)
	}
	if len(tool.Function.Parameters.Required) != 2 {
		t.Errorf("required = %v, want prompt and options", tool.Function.Parameters.Required)
	}
	if _, ok := tool.Function.Parameters.Properties["reply"]; ok {
		t.Error("the declaration offers a reply knob: an assistant that can answer has no reason to call")
	}
}

// The turn's five tools, in the order they are declared: the order is the
// prompt-cache contract, and a reshuffle invalidates every conversation's
// prefix for no reason a reader of the array would thank. offer first, then
// the schedule tools — set_timer, set_reminder, cancel_timer, list_timers —
// and reminders share the cancel and list tools rather than growing a pair
// of their own, which is why the list has five names and not six.
func TestTurnToolsIsOfferFirstThenTimers(t *testing.T) {
	tools := TurnTools()
	var names []string
	for _, tool := range tools {
		if tool.Type != "function" {
			t.Errorf("a turn tool is type %q, want function", tool.Type)
		}
		names = append(names, tool.Function.Name)
	}
	want := []string{transcript.AskUser, SetTimer, SetReminder, CancelTimer, ListTimers}
	if !slices.Equal(names, want) {
		t.Errorf("TurnTools = %v, want %v", names, want)
	}
	for _, name := range []string{SetTimer, SetReminder, CancelTimer, ListTimers} {
		if !IsTimerTool(name) {
			t.Errorf("IsTimerTool(%q) = false; the schedule family must dispatch through the same server path", name)
		}
	}
	if IsTimerTool(transcript.AskUser) || IsTimerTool("carry_out") || IsTimerTool("compact") || IsTimerTool("") {
		t.Error("something that is not a schedule tool answered IsTimerTool")
	}
}

// TestTheReminderBoundsAreTheSchedulersBounds is the same read-both rule for
// reminders: the horizon, the past-grace and the timer's reach named in
// set_reminder's description are the numbers the server actually compares,
// taken from both packages. The ticket wants the horizon stated in the description and
// enforced by the server, and the past refusal to carry a stated grace — a
// number living in only one of those places is exactly the drift this
// catches.
func TestTheReminderBoundsAreTheSchedulersBounds(t *testing.T) {
	if got := int64(timers.MaxReminderHorizon / (24 * time.Hour)); got != MaxReminderHorizonDays {
		t.Errorf("the tool declares %d days but the scheduler accepts %s: the description, "+
			"the refusal and the door have to name one horizon", MaxReminderHorizonDays, timers.MaxReminderHorizon)
	}
	if got := int64(timers.ReminderPastGrace / time.Minute); got != ReminderGraceMinutes {
		t.Errorf("the tool declares %d minutes of past grace but the scheduler accepts %s",
			ReminderGraceMinutes, timers.ReminderPastGrace)
	}
	var reminder Tool
	for _, tool := range TurnTools() {
		if tool.Function.Name == SetReminder {
			reminder = tool
		}
	}
	if reminder.Function.Description == "" {
		t.Fatal("set_reminder is not among the turn tools")
	}
	// MaxTimerSeconds joins the list because set_reminder now states the routing
	// rule too, and the rule is written as a number: a duration is handed to this
	// tool when it lands past the timer's reach, which is that constant and no
	// other. A reminder description that drops it leaves the overflow case with no
	// stated threshold.
	for _, bound := range []string{
		strconv.Itoa(MaxReminderHorizonDays),
		strconv.Itoa(ReminderGraceMinutes),
		strconv.Itoa(MaxTimerSeconds),
	} {
		if !strings.Contains(reminder.Function.Description, bound) {
			t.Errorf("set_reminder description does not state %s; a model cannot respect a bound it cannot read:\n%s",
				bound, reminder.Function.Description)
		}
	}
}

// TestParseSetReminderReadsFieldsNotAnInstant pins the parsing contract: a
// wall-clock time with or without seconds, the optional zone trimmed
// through, and the refusal of everything that is not the shape — the
// instant shapes (Z, offsets) in particular are refused rather than
// honoured, because an offset-bearing instant is the model's arithmetic
// where the server's zone rule is supposed to be.
func TestParseSetReminderReadsFieldsNotAnInstant(t *testing.T) {
	reminderCall := func(arguments string) transcript.ToolCall {
		return transcript.ToolCall{
			ID:       "call_reminder",
			Type:     "function",
			Function: transcript.Function{Name: SetReminder, Arguments: arguments},
		}
	}

	wall, zone, label, err := ParseSetReminder(reminderCall(
		`{"at":"2026-11-27T09:00","zone":"  Asia/Tokyo ","label":"standup notes"}`))
	if err != nil {
		t.Fatalf("a well-formed call refused: %v", err)
	}
	if want := time.Date(2026, 11, 27, 9, 0, 0, 0, time.UTC); !wall.Equal(want) {
		t.Errorf("wall = %v, want %v (wall fields, no location of its own)", wall, want)
	}
	if zone != "Asia/Tokyo" {
		t.Errorf("zone = %q, want %q (trimmed)", zone, "Asia/Tokyo")
	}
	if label != "standup notes" {
		t.Errorf("label = %q", label)
	}

	w2, z2, _, err := ParseSetReminder(reminderCall(`{"at":"2026-11-27T09:00:30","label":"x"}`))
	if err != nil {
		t.Fatalf("seconds rejected: %v", err)
	}
	if w2.Second() != 30 || z2 != "" {
		t.Errorf("seconds or zone misread: wall=%v zone=%q", w2, z2)
	}

	for name, arguments := range map[string]string{
		"missing at":       `{"label":"x"}`,
		"empty at":         `{"at":"","label":"x"}`,
		"instant with Z":   `{"at":"2026-11-27T09:00:00Z","label":"x"}`,
		"instant offset":   `{"at":"2026-11-27T09:00+01:00","label":"x"}`,
		"date only":        `{"at":"2026-11-27","label":"x"}`,
		"time only":        `{"at":"09:00","label":"x"}`,
		"space separator":  `{"at":"2026-11-27 09:00","label":"x"}`,
		"missing label":    `{"at":"2026-11-27T09:00"}`,
		"empty label":      `{"at":"2026-11-27T09:00","label":""}`,
		"malformed":        `{"at":`,
		"non-string at":    `{"at":123,"label":"x"}`,
		"non-string label": `{"at":"2026-11-27T09:00","label":7}`,
	} {
		if _, _, _, err := ParseSetReminder(reminderCall(arguments)); err == nil {
			t.Errorf("%s: accepted (%s)", name, arguments)
		} else if !strings.HasPrefix(err.Error(), "set_reminder:") {
			t.Errorf("%s: error does not name the tool: %v", name, err)
		}
	}
}

// TestReminderWordingPointsAtTheTools keeps the sentences that must agree
// about the shared schedule honest from this side: list_timers tells the
// model it lists reminders too (one list, not a second pair of tools), and
// set_reminder's description names the device default without ever offering
// the server's own machine zone as an option.
func TestReminderWordingPointsAtTheTools(t *testing.T) {
	var reminder, list Tool
	for _, tool := range TurnTools() {
		switch tool.Function.Name {
		case SetReminder:
			reminder = tool
		case ListTimers:
			list = tool
		}
	}
	if reminder.Function.Description == "" || list.Function.Description == "" {
		t.Fatal("set_reminder and list_timers must both be turn tools")
	}
	if !strings.Contains(list.Function.Description, "reminder") {
		t.Errorf("list_timers does not mention reminders; the one-list rule is invisible to the model:\n%s", list.Function.Description)
	}
	if !strings.Contains(reminder.Function.Description, "device") {
		t.Errorf("set_reminder does not name the device default:\n%s", reminder.Function.Description)
	}
	if strings.Contains(reminder.Function.Description, "server's machine") ||
		strings.Contains(reminder.Function.Description, "this server's own") {
		t.Errorf("set_reminder must never offer the server's own zone:\n%s", reminder.Function.Description)
	}
}

// The bound lives three times: in the tool's schema and refusal (this package,
// in the unit the model speaks), at the scheduler's door (internal/timers, in
// the unit it checks), and in the prose of both schedule descriptions — where
// it does a third job, drawing the line between the two tools. One number
// stated three ways is exactly the kind of fact that drifts, so this is the
// test MaxTimerSeconds' comment promises and a little more: read all three,
// render the prose figures from the constant rather than from a literal, and
// fail if anything ever names a different day. Prose about a bound stays true
// only when a test reads the number out of it.
func TestTheToolSecondBoundIsTheSchedulersBound(t *testing.T) {
	if got := int64(timers.MaxDuration / time.Second); got != MaxTimerSeconds {
		t.Errorf("the tool declares %d seconds but the scheduler accepts %s: the schema, "+
			"the refusal and the door have to name one bound", MaxTimerSeconds, timers.MaxDuration)
	}

	// Both descriptions, for the figure in each of the two units the prose speaks:
	// the seconds the argument takes and the hours a person says. A description
	// that drops the number, or settles on "a day" while the constant says 86400,
	// fails here instead of disagreeing with the refusal in production.
	hours := strconv.Itoa(MaxTimerSeconds/(60*60)) + " hour"
	for _, name := range []string{SetTimer, SetReminder} {
		desc := scheduleDescription(t, name)
		for _, bound := range []string{strconv.Itoa(MaxTimerSeconds), hours} {
			if !strings.Contains(desc, bound) {
				t.Errorf("%s's description does not state %s; the 24-hour line between the two tools "+
					"is stated in both descriptions and only from MaxTimerSeconds:\n%s", name, bound, desc)
			}
		}
	}
}

// scheduleDescription returns the description the built tools array carries for
// that schedule tool. The routing tests below read the built value and not the
// source text because the built value is what the model reads: a description
// assembled out of the constants is only true once it is assembled, and an edit
// that breaks the assembly breaks the model's routing table.
func scheduleDescription(t *testing.T, name string) string {
	t.Helper()
	for _, tool := range TurnTools() {
		if tool.Function.Name == name {
			if tool.Function.Description == "" {
				t.Fatalf("%s arrives in the tools array with no description to route on", name)
			}
			return tool.Function.Description
		}
	}
	t.Fatalf("%s is not among the turn tools", name)
	return ""
}

// TestSetTimerDescriptionRoutesDurationsToItself keeps the first two rules of
// the operator's order in the description a model reads when it leaned toward
// the timer: a duration is this tool whatever verb came with it — the ticket's
// "remind me in 1h" and the plain "in 20 minutes" — and the word timer means
// this tool. The verb a person happened to use is not a routing fact; the shape
// of what they named is, and this description is the only place that says so to
// a model that has already reached for set_timer.
func TestSetTimerDescriptionRoutesDurationsToItself(t *testing.T) {
	desc := scheduleDescription(t, SetTimer)
	for _, promised := range []string{
		"Any duration is this tool, whatever verb it came with",
		`"remind me in 1h" and "in 20 minutes" are timers`,
		"the word timer always means this tool",
		// And the two shapes it does not keep, handed on rather than left at a
		// refusal: a deadline past the reach gets resolved against the prompt's
		// clock and set with set_reminder, and a plain date or hour goes there too.
		"is not a failure to report",
		"read the current UTC time in the system prompt",
		"set that with set_reminder",
		"is set_reminder's too",
	} {
		if !strings.Contains(desc, promised) {
			t.Errorf("set_timer's description does not promise %q; the descriptions are the only "+
				"routing table there is, so a rule a model that reached for this tool cannot read is a "+
				"rule it does not follow:\n%s", promised, desc)
		}
	}
}

// TestSetReminderDescriptionRoutesDatesAndOverflow keeps the other half of the
// rule where the model that leaned toward reminders will actually read it: the
// date rule named by both shapes of it, the overflow rule for a duration too
// far for set_timer (resolve it against the clock in the system prompt and set
// the instant, rather than reporting that a timer cannot stretch), the
// ask-before-setting sentence for the shapes that are not yet a deadline, and
// the deferral back to set_timer for a short duration and for the word timer.
func TestSetReminderDescriptionRoutesDatesAndOverflow(t *testing.T) {
	desc := scheduleDescription(t, SetReminder)
	for _, promised := range []string{
		`Use this tool when the person names a date or a clock time`,
		`"tonight at 9"`,
		`"the 27th at 09:00"`,
		// the overflow, named by the ticket's own example and closed with what to
		// do instead of the refusal it replaces
		`"in 3 days" is that case`,
		"read the current UTC time in the system prompt",
		"set a reminder for the instant it lands on",
		"cannot stretch that far",
		// not yet a deadline: ask, do not guess
		"a bare weekday, a bare hour",
		"ask the person before setting",
		// and the two shapes that are set_timer's, stated here so a model reading
		// only this description still sends them
		"is set_timer's, whatever verb it came with",
		"any request that says the word timer",
	} {
		if !strings.Contains(desc, promised) {
			t.Errorf("set_reminder's description does not promise %q:\n%s", promised, desc)
		}
	}
}

// TestTheTwoScheduleDescriptionsLeaveNoCaseUndecided reads the two descriptions
// the way the model does — as one tools array, side by side — and walks the five
// shapes a schedule request arrives in. After this ticket each has exactly one
// obvious tool, and the sentence it turns on has to sit in that tool's
// description and not in the other's: a shape claimed by both is a shape with
// two answers, which is the thing being fixed.
func TestTheTwoScheduleDescriptionsLeaveNoCaseUndecided(t *testing.T) {
	cases := []struct {
		what string
		tool string
		says string
	}{
		{"a duration inside 24 hours", SetTimer, `"remind me in 1h" and "in 20 minutes" are timers`},
		{"a duration beyond 24 hours", SetReminder, "set a reminder for the instant it lands on"},
		{"a named date and time", SetReminder, `Use this tool when the person names a date or a clock time`},
		{"a bare weekday or a bare hour", SetReminder, "a bare weekday, a bare hour"},
		{"the word timer beside a date", SetTimer, "the word timer always means this tool, even beside a date"},
	}
	for _, c := range cases {
		other := SetReminder
		if c.tool == SetReminder {
			other = SetTimer
		}
		if !strings.Contains(scheduleDescription(t, c.tool), c.says) {
			t.Errorf("%s: %s never says %q, so the case is left to the verb the person used",
				c.what, c.tool, c.says)
		}
		if strings.Contains(scheduleDescription(t, other), c.says) {
			t.Errorf("%s: %s says %q too, so the case has two answers: %s or %s",
				c.what, other, c.says, c.tool, other)
		}
	}

	// The ticket's own overflow example, checked in both directions on its own:
	// "in 3 days" is named where the overflow is answered and nowhere as a timer.
	if !strings.Contains(scheduleDescription(t, SetReminder), `"in 3 days"`) {
		t.Error(`set_reminder does not name "in 3 days", the case the overflow rule exists for`)
	}
	if strings.Contains(scheduleDescription(t, SetTimer), `"in 3 days"`) {
		t.Error(`set_timer claims "in 3 days", which is past MaxTimerSeconds and so not a timer`)
	}
}

// TestTheScheduleDescriptionsGrepTheFactsTheyPromise is the coarse guard against
// a later tidy-up. Prose about routing is judged by what it states, never by its
// length; these are the facts the sentences state, grepped out of the built Tool
// values. A description reduced to something shorter and smoother — "set a
// reminder for later", "a short countdown" — reads fine and fails here.
func TestTheScheduleDescriptionsGrepTheFactsTheyPromise(t *testing.T) {
	timer := scheduleDescription(t, SetTimer)
	reminder := scheduleDescription(t, SetReminder)
	hours := strconv.Itoa(MaxTimerSeconds / (60 * 60))

	// What the pair has to carry between them, read as the one tools array.
	for _, fact := range []string{
		"duration",     // the rule's own word
		"remind me in", // the phrase that used to decide the tool wrongly
		hours,          // 24: the figure that separates the two tools
		strconv.Itoa(MaxTimerSeconds),
		strconv.Itoa(MaxReminderHorizonDays), // 365: the horizon a reminder refuses past
	} {
		if !strings.Contains(timer, fact) && !strings.Contains(reminder, fact) {
			t.Errorf("neither schedule description contains %q any more; the routing prose has been "+
				"tidied into vagueness:\n%s\n%s", fact, timer, reminder)
		}
	}

	// And the halves that have to be in one particular description, because a fact
	// living in only the other one is a fact half the requests never read.
	for _, one := range []struct{ tool, fact string }{
		{SetTimer, "duration"},
		{SetReminder, "duration"},
		{SetTimer, "remind me in"},
		{SetTimer, hours},
		{SetReminder, hours},
		{SetReminder, strconv.Itoa(MaxReminderHorizonDays)},
	} {
		if !strings.Contains(scheduleDescription(t, one.tool), one.fact) {
			t.Errorf("%s's description does not contain %q", one.tool, one.fact)
		}
	}
}

// set_timer's seconds are the model's arithmetic made concrete, so the
// parser is where a wrong one becomes a refusal naming the bound: the
// server's tool result is the model's only notice that "a week" is not a
// thing it may ask for, and 90.5 is a thing it may.
func TestParseSetTimerAcceptsSecondsAndRefusesTheBounds(t *testing.T) {
	ok := []struct {
		args string
		d    time.Duration
		want string
	}{
		{`{"seconds":300,"label":"kettle"}`, 5 * time.Minute, "kettle"},
		{`{"seconds":90.5,"label":"  eggs  "}`, 90500 * time.Millisecond, "eggs"},
		{fmt.Sprintf(`{"seconds":%d,"label":"edge"}`, MaxTimerSeconds), 24 * time.Hour, "edge"},
	}
	for _, c := range ok {
		d, label, err := ParseSetTimer(transcript.ToolCall{
			Function: transcript.Function{Name: SetTimer, Arguments: c.args},
		})
		if err != nil {
			t.Errorf("ParseSetTimer(%s): %v", c.args, err)
			continue
		}
		if d != c.d || label != c.want {
			t.Errorf("ParseSetTimer(%s) = %s, %q, want %s, %q", c.args, d, label, c.d, c.want)
		}
	}

	refused := []struct {
		args string
		want string
	}{
		{"", "no arguments"},
		{"not json", "not the shape declared"},
		{`{"label":"no seconds"}`, "no seconds"},
		{`{"seconds":"90","label":"string"}`, "number of seconds"},
		{`{"seconds":0,"label":"x"}`, "greater than 0"},
		{`{"seconds":-30,"label":"x"}`, "greater than 0"},
		{fmt.Sprintf(`{"seconds":%d,"label":"x"}`, MaxTimerSeconds+1), "86400"},
		{`{"seconds":60}`, "label"},
		{`{"seconds":60,"label":"   "}`, "label"},
	}
	for _, c := range refused {
		_, _, err := ParseSetTimer(transcript.ToolCall{
			Function: transcript.Function{Name: SetTimer, Arguments: c.args},
		})
		if err == nil {
			t.Errorf("ParseSetTimer(%s) accepted, want a refusal naming %q", c.args, c.want)
			continue
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("ParseSetTimer(%s) refused with %q, want it to name %q", c.args, err, c.want)
		}
	}
}

// cancel_timer names a timer or hears the refusal naming the argument it
// wanted; list_timers takes nothing, and "nothing" includes not smuggling a
// duration into a call whose whole job is to read the pending set.
func TestParseCancelAndListTimers(t *testing.T) {
	id, err := ParseCancelTimer(transcript.ToolCall{
		Function: transcript.Function{Name: CancelTimer, Arguments: `{"timer_id":" tim_abc "}`},
	})
	if err != nil || id != "tim_abc" {
		t.Errorf("ParseCancelTimer = %q, %v, want tim_abc", id, err)
	}
	for _, args := range []string{"", `{}`, `{"timer_id":""}`, `{"id":"wrong name"}`, `oops`} {
		if _, err := ParseCancelTimer(transcript.ToolCall{
			Function: transcript.Function{Name: CancelTimer, Arguments: args},
		}); err == nil {
			t.Errorf("ParseCancelTimer(%s) accepted, want a refusal", args)
		}
	}

	for _, args := range []string{"", "{}", "null"} {
		if err := ParseListTimers(transcript.ToolCall{
			Function: transcript.Function{Name: ListTimers, Arguments: args},
		}); err != nil {
			t.Errorf("ParseListTimers(%q): %v", args, err)
		}
	}
	if err := ParseListTimers(transcript.ToolCall{
		Function: transcript.Function{Name: ListTimers, Arguments: `{"seconds":60}`},
	}); err == nil {
		t.Error("list_timers accepted arguments; it takes none")
	}
}

// The client takes its wiring from Config and from nowhere else: no environment,
// no config file, no store, no other package of this application. That is what
// makes it testable over a stub, and what keeps a router address from reappearing
// in a place a config change will not reach.
func TestTheClientTakesItsWiringFromConfigOnly(t *testing.T) {
	names, err := filepath.Glob("*.go")
	if err != nil || len(names) == 0 {
		t.Fatalf("glob the package files: %v", err)
	}

	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, name, src, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}

		imports := map[string]string{}
		for _, imp := range f.Imports {
			pkgPath := strings.Trim(imp.Path.Value, `"`)
			if imp.Name != nil && imp.Name.Name == "." {
				t.Errorf("%s dot-imports %q: the guards below match on qualified calls, which a dot-import erases",
					name, pkgPath)
				continue
			}
			if imp.Name != nil {
				imports[imp.Name.Name] = pkgPath
			} else {
				imports[path.Base(pkgPath)] = pkgPath
			}
		}

		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			pkgPath, imported := imports[pkg.Name]
			if !imported {
				return true
			}
			line := fset.Position(sel.Pos()).Line

			if why := bannedFromClient(pkgPath); why != "" {
				t.Errorf("%s line %d uses %s.%s from %q: %s", name, line, pkg.Name, sel.Sel.Name, pkgPath, why)
			}
			if pkgPath == "os" && (sel.Sel.Name == "Getenv" || sel.Sel.Name == "LookupEnv" || sel.Sel.Name == "Environ") {
				t.Errorf("%s line %d reads os.%s: the client's wiring arrives in Config", name, line, sel.Sel.Name)
			}
			return true
		})
	}
}

// bannedFromClient is the reach this package may not have: its own application's
// other packages, the environment, a shell. It talks to a router over HTTP and to
// nothing else.
func bannedFromClient(pkgPath string) string {
	switch {
	case pkgPath == "os/exec":
		return "the client runs no commands"
	case pkgPath == "orc.man/internal/config":
		return "the client is wired by its Config, not by reading a config file of its own"
	case pkgPath == "orc.man/internal/store":
		return "the client does not read or write the conversation log; transcript.Project hands it the messages"
	case pkgPath == "orc.man/internal/server":
		return "the server calls the client and not the other way round"
	}
	return ""
}

// closedAddr is an address with nothing behind it, for a test that needs a router
// that answers nothing rather than a router that answers no.
func closedAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("take a port: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("release the port: %v", err)
	}
	return addr
}

// msg is a transcript of one user turn per string, which is all a client test needs
// to send.
func msg(texts ...string) []transcript.Message {
	out := make([]transcript.Message, 0, len(texts))
	for _, t := range texts {
		out = append(out, transcript.Message{Role: "user", Content: t})
	}
	return out
}
