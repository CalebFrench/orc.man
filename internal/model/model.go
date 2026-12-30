// Package model is the way to local-router: one OpenAI-compatible chat
// completion per turn of a conversation, made the way this application needs it
// made — Complete waits for the whole reply, Stream reads it as the model
// produces it (see Stream).
//
// # Where the values come from
//
// The endpoint, the default model, the timeout and the working window are config
// values (see internal/config) and arrive through Config. Nothing in this package
// names a host, a port or a model: the router is whatever router.base_url points
// at, and a conversation that names its own model is called with that one.
//
// # The call
//
// Complete POSTs {base_url}/chat/completions with model, messages,
// stream: false, prompt_cache_key set to the conversation id, and a tools
// array declaring the four tools of a turn — ask_user (see AskUserTool) and
// the three timer tools (see TurnTools) — with tool_choice auto.
// Messages are the transcript as internal/transcript projected it; a system
// message is prepended here — the configured prompt when there is one, and
// always the Current-UTC-time line (see systemMessage) — so every turn of
// every conversation starts with the same message and the same prefix bytes,
// and no model call is ever made without knowing what time it is.
//
// prompt_cache_key is what pins a conversation to one router session, which is
// what keeps a prefix cache warm across turns. A router is free to ignore it, and
// a router that ignores it is invisible from the request side — the conversation
// just gets slower and nobody can see why. So the client reads
// X-Local-Router-Session-Source back and says once per conversation what pinned
// the session, including the case where nothing did (see noteSession).
//
// # Errors
//
// A call that did not produce a completion is an *UpstreamError carrying the
// router's own words in Detail, and it wraps ErrUpstream. A refusal naming a
// context-length overflow also wraps ErrContextOverflow, which is the one failure
// a caller can do something about: it is what tells whoever holds the transcript
// that this conversation needs shortening, not retrying. A model the router's
// model list does not carry wraps ErrUnknownModel, and one it carries without a
// usable meta.n_ctx wraps ErrNoContextLength. In every case the error text names
// the model entry it came from, so the person reading the log can tell a typo in
// model.default from a router that is down.
//
// # The two numbers
//
// Budget carries what the router says a model can hold (NCtx, read from
// meta.n_ctx on the entry GET {base_url}/models gives for the model about to be
// called) and what a conversation is allowed to grow into (Working, the smaller
// of that and the configured window). They answer different questions: NCtx is
// what an overflow refusal reacts to, Working is what decides a conversation is
// worth compacting, and one is not the other.
//
// This package makes neither number act on the transcript. It reports them; no
// message list is estimated, cut or truncated anywhere here — deciding what to do
// with a conversation that has outgrown its window is ticket
// conversation-compaction-e421c72c.
//
// # Secrets
//
// APIKey is the only secret here. Sent as Authorization: Bearer when set and not
// sent at all when empty, it is redacted from anything the package reports or
// logs, because an upstream error body that echoes a request header would
// otherwise end up in a log line.
package model

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"orc.man/internal/timers"
	"orc.man/internal/transcript"
)

// Headers the router answers with. The source header is what tells the caller
// whether its prompt_cache_key was honoured; see noteSession.
const (
	sessionHeader       = "X-Local-Router-Session"
	sessionSourceHeader = "X-Local-Router-Session-Source"
)

// FinishReasonToolCalls is the finish_reason that says the assistant answered
// with a tool call rather than with text. It is exported because a caller reading
// a reply has to know the wire's word for that, and a string literal repeated in
// two packages is how the two stop agreeing.
const FinishReasonToolCalls = "tool_calls"

// maxResponseBytes caps what one response body may cost in memory. A completion
// is a turn of text and a handful of tool calls; a router returning 4 MiB of
// anything is a router with a problem, and the caller wants the failure, not the
// buffer.
const maxResponseBytes = 4 << 20

// maxDetailBytes caps the router's message carried in Detail. It is generous
// enough for any error a chat endpoint writes (they are one-sentence JSON) and
// keeps a misconfigured proxy's HTML page out of a response body and a log line.
const maxDetailBytes = 4 << 10

// maxStreamBodyBytes caps the whole SSE body one streamed completion may cost
// the reader. Accumulated text is capped far tighter (maxResponseBytes); what
// this bound stops is a router that streams forever — a generator stuck in a
// loop still writes tokens, and the caller wants the failure, not the ocean.
const maxStreamBodyBytes = 32 << 20

// maxStreamLineBytes caps one line of an SSE body. A chunk is one delta of
// text; a line past this is a router that has stopped speaking the format.
const maxStreamLineBytes = 1 << 20

// streamDoneMarker is the payload that ends an OpenAI-format stream. Nothing
// after it is read.
const streamDoneMarker = "[DONE]"

// The sentinels an error from this package wraps. Test them with errors.Is and
// read the Detail off *UpstreamError for what the router actually said.
var (
	// ErrUpstream is every call that did not produce a completion: a 4xx, a 5xx,
	// a timeout, a body that is not a completion.
	ErrUpstream = errors.New("router call failed")

	// ErrContextOverflow is a refusal naming a context-length overflow: the
	// conversation as sent is longer than the model can hold. It is not a
	// transient failure and it is not worth retrying as it is.
	ErrContextOverflow = errors.New("conversation is over the model's context length")

	// ErrUnknownModel is a model the router's model list holds no entry for.
	ErrUnknownModel = errors.New("unknown model")

	// ErrNoContextLength is an entry in the router's model list that reports no
	// usable meta.n_ctx, so there is nothing to reason a conversation's length
	// against.
	ErrNoContextLength = errors.New("model reports no context length")
)

// Config is the client's wiring, every field of it a config value.
type Config struct {
	// BaseURL is router.base_url: the OpenAI-compatible root, path included, as
	// in http://127.0.0.1:8000/v1. Required.
	BaseURL string

	// APIKey is router.api_key. Empty means no Authorization header is sent at
	// all, which is what a router that does not ask for one wants.
	APIKey string

	// Model is model.default: the model a call with no model of its own gets.
	// Required.
	Model string

	// SystemPrompt is model.system_prompt: the opening text of the one system
	// message of every call, when it is not empty. The current UTC time line
	// goes on the end of it and goes out on its own when this is empty — the
	// system message is never withheld, whatever the prompt says; see
	// Now, and systemMessage below for why.
	SystemPrompt string

	// Now is the clock the system prompt's Current-UTC-time line reads.
	// Injected so a test can pin the exact prompt; nil is time.Now. The line
	// is formatted to whole minutes on purpose: one that changed every second
	// would put fresh bytes at the front of every request and break the stable
	// prefix the upstream's prompt cache keys on.
	Now func() time.Time

	// Timeout is model.timeout: how long one call may take, from dial to the last
	// byte of the response. Required to be positive.
	Timeout time.Duration

	// MaxContextTokens is model.max_context_tokens: the working window. Zero
	// leaves a conversation the router's whole n_ctx.
	MaxContextTokens int

	// HTTP is the client to call with. Tests set it for its transport. The bound on
	// one call is the Timeout above and it goes on the request's own context (see
	// do), so a supplied client cannot silently widen it — whether it brings no
	// timeout of its own or one longer than the config asked for.
	HTTP *http.Client

	// Warn receives the once-per-conversation session line and nothing else. It
	// never receives the API key. Defaults to log.Printf.
	Warn func(format string, v ...any)
}

// Client calls one router. The zero value is not usable; call New.
//
// A Client holds no conversation history and is safe for concurrent use. The one
// state it keeps is which conversations it has already reported a session source
// for, so that the line is written once per conversation instead of once per
// turn. That map grows by one bool per conversation id for the life of the
// process, which is nothing at the scale this server has conversations and is the
// first thing to bound (a capped set, or a TTL) if conversations ever become
// many.
type Client struct {
	baseURL          string
	apiKey           string
	model            string
	systemPrompt     string
	timeout          time.Duration
	maxContextTokens int
	http             *http.Client
	warn             func(format string, v ...any)
	now              func() time.Time

	// extraTurnTools is the read-only wiring of the optional half of a turn's
	// tools — see SetExtraTurnTools. Written once at startup before the first
	// request and read by every turn; no lock, because the startup write
	// happens-before every Serve goroutine.
	extraTurnTools func() []Tool

	mu     sync.Mutex
	pinned map[string]bool
}

// SetExtraTurnTools declares a source of tools that every ordinary turn offers
// in addition to the five of TurnTools — today the orc.ai ticket tools, whose
// declarations are read from the operator endpoint and can change only when
// that endpoint's command list does (see internal/orcai). Compaction's own
// Chat request is untouched: it declares its one function and nothing else.
//
// The getter is asked on every call, so the list it hands back is the current
// one; like everything else in the tools array its bytes must be stable while
// nothing has changed, because they sit in the prefix the prompt cache keys on.
//
// Set it once at startup, before any request is made; changing the wiring
// while a server is answering is not supported. nil — the zero state — leaves
// a turn exactly the five tools it has always had.
func (c *Client) SetExtraTurnTools(getter func() []Tool) { c.extraTurnTools = getter }

// turnTools is what an ordinary turn declares: the five of TurnTools, then
// whatever the extra wiring declares, in that order — the fixed five are the
// stable head of the array and the endpoint-read declarations follow, so a
// turn without extras sends byte-identical tools to a turn of any other
// build.
func (c *Client) turnTools() []Tool {
	tools := TurnTools()
	if c.extraTurnTools == nil {
		return tools
	}
	return append(tools, c.extraTurnTools()...)
}

// New checks the wiring and returns the client. What it refuses is what would
// otherwise fail on somebody's first message: a router with no address, a model
// with no name, a call with no deadline. Each error names the config key, because
// that is what has to be edited.
func New(cfg Config) (*Client, error) {
	base := strings.Trim(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		return nil, errors.New("model: router.base_url is not set, so there is no router to call")
	}
	u, err := url.Parse(base)
	if err != nil {
		return nil, fmt.Errorf("model: router.base_url %q: %w", cfg.BaseURL, err)
	}
	if u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("model: router.base_url %q is not an http(s) endpoint with a host", cfg.BaseURL)
	}
	if cfg.Model == "" {
		return nil, errors.New("model: model.default is not set, so a conversation that names no model has nothing to call")
	}
	if cfg.Timeout <= 0 {
		return nil, errors.New("model: model.timeout is not set: a model call with no deadline can hold a request open forever")
	}

	hc := cfg.HTTP
	if hc == nil {
		hc = &http.Client{}
	}
	if hc.Timeout <= 0 {
		clone := *hc
		clone.Timeout = cfg.Timeout
		hc = &clone
	}

	return &Client{
		baseURL:          base,
		apiKey:           cfg.APIKey,
		model:            cfg.Model,
		systemPrompt:     cfg.SystemPrompt,
		timeout:          cfg.Timeout,
		maxContextTokens: cfg.MaxContextTokens,
		http:             hc,
		warn:             cfg.Warn,
		now:              cfg.Now,
		pinned:           make(map[string]bool),
	}, nil
}

// systemMessage is the one system message of every call: the configured
// prompt with the current UTC time appended as one line — the anchor a
// model reads when it reasons about when something is due, written once per
// request by the server that also checks the clock the timer scheduler will
// ring against.
//
// The time line goes out even when no prompt is configured, and that is a
// deliberate break with the older "empty prompt means no system message at
// all" contract. A duration is meaningless without a now, and the request
// that hears "check the kettle in nine minutes" is the one place the server
// can say what nine minutes is from; a deployment that shipped no prompt
// would otherwise be exactly the deployment where every timer the model
// sets is anchored to its training date. So the line is never withheld:
// with a prompt it rides at the end of it, without one it is the whole
// message, and one function is the one place every call reads the clock.
//
// Whole minutes: a line that changed every second would break the stable
// prefix the prompt cache keys on for no gain — durations are relative, and
// this line only says roughly when now is.
func (c *Client) systemMessage() string {
	now := time.Now
	if c.now != nil {
		now = c.now
	}
	line := "Current UTC time: " + now().UTC().Format(rfc3339Minute)
	if c.systemPrompt == "" {
		return line
	}
	return c.systemPrompt + "\n" + line
}

// rfc3339Minute is RFC 3339 to the whole minute — what time.Format produces
// for a UTC time as e.g. 2026-02-11T09:30Z. The standard library names the
// second and nanosecond layouts and not this one, and this one is the point:
// see systemMessage.
const rfc3339Minute = "2006-01-02T15:04Z07:00"

// Model is the configured default model: what a Request with no Model of its own
// is called with.
func (c *Client) Model() string { return c.model }

// Request is one model call's worth of input.
type Request struct {
	// Model is the model to call. Empty means the configured default.
	Model string

	// Conversation is the conversation id. It goes out as prompt_cache_key and is
	// what the session line is reported against.
	Conversation string

	// Messages is the transcript, in order, holding no system message: the
	// configured system prompt is prepended here, so a caller that put one in
	// itself would get two.
	Messages []transcript.Message
}

// Reply is what one completion said.
type Reply struct {
	// Model is the model that answered, which is the one the request asked for.
	Model string

	// Content is the assistant's text. It is empty for a call that answered with
	// a tool call, and empty content is not a failure.
	Content string

	// FinishReason is the router's word for how the turn ended: stop, tool_calls,
	// length. Informational: what a turn is comes from Content and ToolCalls.
	FinishReason string

	// ToolCalls is the calls the assistant made, in the order it made them.
	ToolCalls []transcript.ToolCall

	// PromptTokens is usage.prompt_tokens: what the router says the request
	// measured. It is the router's count, not an estimate of one, and it is what
	// gets stored as last_prompt_tokens.
	PromptTokens int

	// CompletionTokens is usage.completion_tokens: what the router says the text this
	// call wrote measured. An ordinary turn discards it; a handoff is text somebody has
	// to judge the length of, and this is the only measurement of it worth trusting —
	// which is why the 500-token request in internal/compact is checked against this
	// rather than against a count of the words.
	CompletionTokens int

	// Session and SessionSource are the router's X-Local-Router-Session and
	// X-Local-Router-Session-Source. An empty SessionSource means the router said
	// nothing about what pinned the session, which is the case a silently ignored
	// prompt_cache_key looks exactly like success.
	Session       string
	SessionSource string

	// Budget is what the model's context is worth: see Budget.
	Budget Budget
}

// Complete makes one non-streaming chat completion.
//
// The model's context is read before the completion is attempted, because a
// conversation can be over the length before a byte of it is sent: that read is
// the budget, and a model the router cannot give a length for fails here rather
// than after a call that was never going to answer.
//
// The caller's context and the configured timeout both bound the call, and
// either one ending is an *UpstreamError.
func (c *Client) Complete(ctx context.Context, req Request) (*Reply, error) {
	// The turn's tools, offered to be taken or left: the ordinary turn of a
	// conversation, which is the only thing this entry point has ever been.
	return c.complete(ctx, req.Model, req.Conversation, req.Messages, c.turnTools(), ToolChoiceAuto)
}

// ChatRequest is one completion whose tools the caller declares. It is Request with
// the two fields a turn fixes for itself made arguments, because a request that
// asks for something other than "answer, or ask the person a question" needs a say
// in what the model may call: a compaction offering one `compact` function and a
// turn offering `ask_user` are the same call with different tools and nothing else
// differing.
type ChatRequest struct {
	// Model is the model to call. Empty means the configured default.
	Model string

	// Conversation is the conversation id. It goes out as prompt_cache_key, a
	// compaction included: the handoff is written from the same history the turn
	// before it was read from, and a compaction that missed the cache pays for the
	// whole prompt every time it is asked.
	Conversation string

	// Messages is the transcript, in order, holding no system message: the configured
	// system prompt is prepended here, as for Request.
	Messages []transcript.Message

	// Tools is the tools array as it goes out. Empty declares nothing, and the tools
	// key is then absent from the body rather than present and empty — a router that
	// reads "tools": [] as a request to enable its own defaults would turn a
	// no-tools call into a call with tools.
	Tools []Tool

	// ToolChoice is ToolChoiceAuto, ToolChoiceNone, or a ForcedToolChoice naming one
	// function. Nil leaves the key out, which is what a request declaring no tools
	// wants: there is nothing to choose between.
	ToolChoice any
}

// Chat makes one non-streaming chat completion with the tools the caller declares.
//
// It is Complete with the tools asked for rather than the tools a turn needs, and it
// exists so a request that must not offer `ask_user` — a compaction, whose job is to
// summarise and not to ask — cannot offer it by accident: the tools array is written
// in one place per caller and the wire rules (the cache key, the deadline, the API
// key and its redaction, the error shape, the session note) are shared with every
// other call rather than reimplemented next to it.
//
// The model's context is read first, as for Complete.
func (c *Client) Chat(ctx context.Context, req ChatRequest) (*Reply, error) {
	return c.complete(ctx, req.Model, req.Conversation, req.Messages, req.Tools, req.ToolChoice)
}

// complete is both entry points: the only difference between a turn and a call whose
// tools the caller picked is the two values passed here, and keeping one body is what
// makes "the compaction call is wired the same way as the turn it was asked about"
// true of the code rather than of intent.
func (c *Client) complete(ctx context.Context, model, conversation string,
	messages []transcript.Message, tools []Tool, toolChoice any) (*Reply, error) {
	if model == "" {
		model = c.model
	}

	budget, err := c.budgetFor(ctx, model)
	if err != nil {
		return nil, err
	}

	if sys := c.systemMessage(); sys != "" {
		messages = append([]transcript.Message{{Role: "system", Content: sys}}, messages...)
	}

	body := chatRequest{
		Model:          model,
		Messages:       messages,
		Stream:         false,
		PromptCacheKey: conversation,
		Tools:          tools,
		ToolChoice:     toolChoice,
	}

	resp, err := c.post(ctx, "/chat/completions", model, body)
	if err != nil {
		return nil, err
	}

	var out chatResponse
	if err := json.Unmarshal(resp.body, &out); err != nil {
		return nil, &UpstreamError{
			Op:     "chat completions",
			Model:  model,
			Status: http.StatusOK,
			Detail: "the completion is not readable: " + err.Error(),
		}
	}
	if len(out.Choices) == 0 {
		return nil, &UpstreamError{
			Op:     "chat completions",
			Model:  model,
			Status: http.StatusOK,
			Detail: "the completion holds no choices",
		}
	}

	choice := out.Choices[0]
	reply := &Reply{
		Model:            model,
		FinishReason:     choice.FinishReason,
		ToolCalls:        choice.Message.ToolCalls,
		PromptTokens:     out.Usage.PromptTokens,
		CompletionTokens: out.Usage.CompletionTokens,
		Budget:           budget,
	}
	if choice.Message.Content != nil {
		reply.Content = *choice.Message.Content
	}
	reply.Session, reply.SessionSource = resp.session, resp.source
	c.noteSession(conversation, reply.Session, reply.SessionSource)
	return reply, nil
}

// Stream makes one streaming chat completion and hands the reply back as the
// model produces it.
//
// It sends the same body as Complete with stream: true and
// stream_options.include_usage, reads the upstream server-sent-events body —
// "data: {chunk}" lines ending at "data: [DONE]" — and calls onDelta with every
// content delta in the order it arrives, before reading further. A delta is
// exactly the chunk's content string: Stream adds or strips nothing, so text
// that arrives in ten pieces reaches the caller in ten pieces and the caller
// that stores their concatenation stores exactly what was said.
//
// The *Reply it returns on success is Complete's shape with the streamed
// material: Content is the concatenation of the deltas, ToolCalls is assembled
// from the tool-call fragments (arguments in argument order, one call per
// index), FinishReason and PromptTokens are the stream's last word. An
// ask_user made mid-stream therefore arrives the same way one made in a whole
// completion does, and appendTurn cannot tell the two apart.
//
// An error from onDelta ends the stream immediately and is returned unchanged,
// so a caller whose own write failed (a client that hung up) can tell that
// failure from a router's with errors.Is; everything else this method fails
// with is an *UpstreamError, including a body that dies before [DONE]. The
// caller's context and the configured timeout both bound the whole stream: a
// cancelled caller cancels the upstream request, which is what lets whoever
// holds the connection store a partial rather than wait for a reply nobody is
// reading.
func (c *Client) Stream(ctx context.Context, req Request, onDelta func(string) error) (*Reply, error) {
	const op = "/chat/completions"

	model := req.Model
	if model == "" {
		model = c.model
	}

	budget, err := c.budgetFor(ctx, model)
	if err != nil {
		return nil, err
	}

	messages := req.Messages
	if sys := c.systemMessage(); sys != "" {
		messages = append([]transcript.Message{{Role: "system", Content: sys}}, messages...)
	}

	body, err := json.Marshal(chatRequest{
		Model:          model,
		Messages:       messages,
		Stream:         true,
		StreamOptions:  &streamOptions{IncludeUsage: true},
		PromptCacheKey: req.Conversation,
		Tools:          c.turnTools(),
		ToolChoice:     "auto",
	})
	if err != nil {
		return nil, fmt.Errorf("model: encoding the request: %w", err)
	}

	httpReq, cancel, err := c.newRequest(ctx, http.MethodPost, op, body, true)
	if err != nil {
		return nil, fmt.Errorf("model: POST %s: %w", c.baseURL+op, err)
	}
	defer cancel()

	httpResp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, c.transportError(op, model, err, ctx)
	}
	defer httpResp.Body.Close()

	if httpResp.StatusCode < 200 || httpResp.StatusCode > 299 {
		// A refusal arrives whole, the same way Complete reads it: the stream
		// never started, so the caller's turn failed before any delta and the
		// router's sentence is the whole of what it said.
		data, _ := io.ReadAll(io.LimitReader(httpResp.Body, maxResponseBytes))
		ue := &UpstreamError{
			Op:     op,
			Model:  model,
			Status: httpResp.StatusCode,
			Detail: c.detailOf(data),
		}
		if isContextOverflow(data) {
			ue.Kind = ErrContextOverflow
		}
		return nil, ue
	}

	reply, err := c.scanStream(ctx, op, model, httpResp.Body, onDelta)
	if err != nil {
		return nil, err
	}
	reply.Model = model
	reply.Budget = budget
	reply.Session, reply.SessionSource = httpResp.Header.Get(sessionHeader), httpResp.Header.Get(sessionSourceHeader)
	c.noteSession(req.Conversation, reply.Session, reply.SessionSource)
	return reply, nil
}

// scanStream reads one SSE body: data: lines, each one chunk, until data:
// [DONE]. Non-data lines (event:, id:, comments, blank separators) are framing
// and are skipped; anything after [DONE] is not read.
//
// The stream is a failure rather than a short reply when the body ends before
// [DONE] — that terminator is the router saying it wrote everything, and a
// reply missing it is a reply whose end nobody attests. A read error is the
// transport's (a cancelled caller among them), a chunk that is not JSON is the
// router's.
func (c *Client) scanStream(ctx context.Context, op, model string, body io.Reader, onDelta func(string) error) (*Reply, error) {
	br := bufio.NewReaderSize(io.LimitReader(body, maxStreamBodyBytes), maxStreamLineBytes)

	var (
		content strings.Builder
		finish  string
		usage   int
		written int // bytes accumulated toward the reply: text plus call arguments
	)
	calls := map[int]*streamCall{}

	// account caps what one stream can accumulate, so a generator stuck in a
	// loop fails the turn instead of growing a builder without end.
	account := func(n int) error {
		if written+n > maxResponseBytes {
			return &UpstreamError{
				Op:     op,
				Model:  model,
				Status: http.StatusOK,
				Detail: fmt.Sprintf("the streamed reply is over %d bytes", maxResponseBytes),
			}
		}
		written += n
		return nil
	}

	for {
		line, rerr := br.ReadString('\n')
		if payload, ok := sseData(line); ok {
			if payload == streamDoneMarker {
				out := &Reply{
					Content:      content.String(),
					FinishReason: finish,
					PromptTokens: usage,
				}
				for _, idx := range slices.Sorted(maps.Keys(calls)) {
					sc := calls[idx]
					out.ToolCalls = append(out.ToolCalls, transcript.ToolCall{
						ID:   sc.id,
						Type: "function",
						Function: transcript.Function{
							Name:      sc.name,
							Arguments: sc.args.String(),
						},
					})
				}
				return out, nil
			}
			var chunk streamChunk
			if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
				return nil, &UpstreamError{
					Op:     op,
					Model:  model,
					Status: http.StatusOK,
					Detail: "a stream chunk is not readable: " + err.Error(),
				}
			}
			if chunk.Usage != nil {
				usage = chunk.Usage.PromptTokens
			}
			for _, ch := range chunk.Choices {
				if ch.FinishReason != nil && *ch.FinishReason != "" {
					finish = *ch.FinishReason
				}
				if ch.Delta.Content != nil && *ch.Delta.Content != "" {
					delta := *ch.Delta.Content
					if err := account(len(delta)); err != nil {
						return nil, err
					}
					if err := onDelta(delta); err != nil {
						// The caller's own failure, returned unchanged: a write
						// that failed because the person hung up is not a router
						// failure, and the caller has to be able to say so.
						return nil, err
					}
					content.WriteString(delta)
				}
				for _, d := range ch.Delta.ToolCalls {
					sc := calls[d.Index]
					if sc == nil {
						sc = &streamCall{}
						calls[d.Index] = sc
					}
					if d.ID != "" {
						sc.id = d.ID
					}
					if d.Function.Name != "" {
						sc.name = d.Function.Name
					}
					if d.Function.Arguments != "" {
						if err := account(len(d.Function.Arguments)); err != nil {
							return nil, err
						}
						sc.args.WriteString(d.Function.Arguments)
					}
				}
			}
		}
		if rerr != nil {
			switch {
			case errors.Is(rerr, bufio.ErrBufferFull):
				return nil, &UpstreamError{
					Op:     op,
					Model:  model,
					Status: http.StatusOK,
					Detail: fmt.Sprintf("a stream line is over %d bytes", maxStreamLineBytes),
				}
			case errors.Is(rerr, io.EOF):
				return nil, &UpstreamError{
					Op:     op,
					Model:  model,
					Status: http.StatusOK,
					Detail: "the stream ended before " + streamDoneMarker + ", so its end is unattested",
				}
			default:
				return nil, c.transportError(op, model, rerr, ctx)
			}
		}
	}
}

// sseData is the payload of one SSE "data:" line — the field name, the colon,
// and one optional space taken off — and whether the line carried one at all.
// Field names are matched exactly as the format spells them; a line that is
// blank, a comment or another field (event:, id:, retry:) is framing, not
// payload.
func sseData(line string) (string, bool) {
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, "data:") {
		return "", false
	}
	payload := strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ")
	return payload, true
}

// streamCall accumulates one tool call across the fragments it arrives in.
type streamCall struct {
	id   string
	name string
	args strings.Builder
}

// Budget is what a model's context is worth for one conversation, read from the
// router rather than from a guess.
type Budget struct {
	// Model is the model these numbers belong to.
	Model string

	// NCtx is meta.n_ctx on the router's entry for the model: the length a
	// completion is refused past. It is the router's number and this application
	// does not get to change it.
	NCtx int

	// Working is the window a conversation is allowed to grow into: the smaller of
	// NCtx and the configured model.max_context_tokens (see WorkingWindow). It is
	// what decides a conversation is worth compacting, which is a different
	// question from what an overflow refusal reacts to.
	Working int
}

// BudgetFor reads the router's model list and returns the budget for a model —
// the configured default when model is empty. It is Complete's first step; a
// caller uses it to know the window before the first turn of a conversation.
func (c *Client) BudgetFor(ctx context.Context, model string) (Budget, error) {
	if model == "" {
		model = c.model
	}
	return c.budgetFor(ctx, model)
}

// CheckAtStart is what a server asks of the wiring before it serves anybody: is the
// default model one the router can give a context length for?
//
// It refuses at start the two configs that would otherwise be discovered by a
// person whose message failed — a model.default the router does not carry, and a
// model entry that reports no usable meta.n_ctx — and the error names the entry,
// because the entry is the name whoever fixes it needs.
//
// A router that answers nothing at all is not refused. An absent answer at boot
// says the router is down, restarts after the app, or is not reachable from where
// the app starts; none of those is a mistake in the config, and refusing to start
// over one would turn a slow router into a server that never came up. The same
// read happens again for the model of every call, where the absence of an answer
// is a failed turn and says so.
func (c *Client) CheckAtStart(ctx context.Context) error {
	_, err := c.BudgetFor(ctx, "")
	var ue *UpstreamError
	if errors.As(err, &ue) && ue.Status == 0 {
		// Nothing answered, so there is no entry to read and nothing to refuse.
		return nil
	}
	return err
}

// budgetFor reads GET {base_url}/models — the call that lists models and nothing
// else, so no second endpoint appears for the same facts — and returns the budget
// for one model.
//
// The entry is chosen by id. An entry with no meta.n_ctx, or one with a length
// nobody can reason against (zero or less), fails naming the entry: a config with
// a model the router does not carry, and a router carrying a model with no
// declared length, are both mistakes in a name or in a file, and a call that
// cannot be budgeted is not worth making.
func (c *Client) budgetFor(ctx context.Context, model string) (Budget, error) {
	resp, err := c.get(ctx, "/models", model)
	if err != nil {
		return Budget{}, err
	}

	var list modelsResponse
	if err := json.Unmarshal(resp.body, &list); err != nil {
		return Budget{}, &UpstreamError{
			Op:     "models",
			Model:  model,
			Status: http.StatusOK,
			Detail: "the model list is not readable: " + err.Error(),
		}
	}

	var entry *modelEntry
	for i := range list.Data {
		if list.Data[i].ID == model {
			entry = &list.Data[i]
			break
		}
	}
	if entry == nil {
		return Budget{}, &UpstreamError{
			Op:     "models",
			Model:  model,
			Status: http.StatusOK,
			Detail: fmt.Sprintf("the router holds no model %q", model),
			Kind:   ErrUnknownModel,
		}
	}
	if entry.Meta.NCtx <= 0 {
		return Budget{}, &UpstreamError{
			Op:     "models",
			Model:  model,
			Status: http.StatusOK,
			Detail: fmt.Sprintf("model %q reports no meta.n_ctx, so there is no context length to reason against", model),
			Kind:   ErrNoContextLength,
		}
	}

	return Budget{
		Model:   model,
		NCtx:    entry.Meta.NCtx,
		Working: WorkingWindow(entry.Meta.NCtx, c.maxContextTokens),
	}, nil
}

// WorkingWindow is the prompt-token count a conversation gets to grow into: the
// smaller of the length the router reports for the model and the configured
// working window, with 0 for a window that was never set.
//
// The configured window can only ask for less than the model holds, never for
// more: asking a model for 200k tokens because a config said so does not make the
// router accept them, so a window wider than n_ctx is a number that would be
// wrong in exactly the way n_ctx is right.
//
// It is a function of two integers and nothing else, so the rule outlives the
// client that reads them: whoever compacts a conversation asks the same question.
// Deciding what to do about a conversation past the line is ticket
// conversation-compaction-e421c72c; nothing here cuts anything.
func WorkingWindow(nCtx, maxTokens int) int {
	if maxTokens > 0 && maxTokens < nCtx {
		return maxTokens
	}
	return nCtx
}

// noteSession reports what pinned this conversation's router session, once per
// conversation.
//
// Once, because the answer does not change between turns and a line per turn
// would be noise nobody reads; once per conversation, because the conversation is
// the thing the cache key names. The case the line exists for is the empty
// source: the router accepted the request, ignored prompt_cache_key, and said
// nothing about it, which from the outside is a conversation that works and gets
// slowly more expensive.
//
// It also returns the pair it read, so a caller that wants them (a test, a future
// diagnostic) does not have to parse its own log.
func (c *Client) noteSession(conversation, session, source string) {
	c.mu.Lock()
	first := !c.pinned[conversation]
	if conversation != "" {
		c.pinned[conversation] = true
	}
	c.mu.Unlock()

	if conversation == "" || !first {
		// No cache key went out, so there is no conversation to report against; or
		// this conversation has been called before and the answer has not changed.
		return
	}

	if source == "" {
		c.warnf("conversation %s: router session pinned by nothing: the reply carried no %s header, "+
			"so prompt_cache_key %q is not keeping this conversation on one cache", conversation, sessionSourceHeader, conversation)
		return
	}
	c.warnf("conversation %s: router session %s pinned by %s", conversation, session, source)
}

func (c *Client) warnf(format string, v ...any) {
	if c.warn != nil {
		c.warn(format, v...)
		return
	}
	log.Printf(format, v...)
}

// redact takes the secret out of text coming back from the router. An upstream
// that echoes a request header into its error body would otherwise put an API key
// into a response body and into a log line, which is the one way this key escapes.
func (c *Client) redact(s string) string {
	if c.apiKey == "" {
		return s
	}
	return strings.ReplaceAll(s, c.apiKey, "[redacted]")
}

// post sends one request with a JSON body and returns the 2xx response. model is
// the model the call is for, carried down to the error so a failure names the
// entry that was called rather than the one the config defaults to.
func (c *Client) post(ctx context.Context, path, model string, body any) (response, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return response{}, fmt.Errorf("model: encoding the request: %w", err)
	}
	return c.do(ctx, http.MethodPost, path, model, raw)
}

// get sends one bodiless request and returns the 2xx response.
func (c *Client) get(ctx context.Context, path, model string) (response, error) {
	return c.do(ctx, http.MethodGet, path, model, nil)
}

// do is the one place a request is written and a response read, so the header
// rules (the key, the content type, the body cap), the deadline and the error
// shape cannot differ between the two calls.
//
// The deadline is put on the request's context here rather than left to
// http.Client.Timeout, so it is the config's model.timeout that ends the call
// whatever client arrived: New also gives a client with no timeout of its own the
// configured one, but that is a convenience, and a client carrying a longer one
// must not be able to un-bound a turn nobody is waiting on.
//
// The key goes with every call to the router's API root, the model list included.
// It is the same router and the same credential, and a router that protects its
// model list is a router that answers the list with a 401 — which, read at start,
// would look like a config with no context length anywhere rather than what it
// is. What the rule forbids is a key where the router was not asked: the header is
// written to the router's own base URL and nowhere else, and the key never reaches
// a log line or a response body.
func (c *Client) do(ctx context.Context, method, path, model string, body []byte) (response, error) {
	req, cancel, err := c.newRequest(ctx, method, path, body, false)
	if err != nil {
		return response{}, fmt.Errorf("model: %s %s: %w", method, c.baseURL+path, err)
	}
	defer cancel()

	resp, err := c.http.Do(req)
	if err != nil {
		return response{}, c.transportError(path, model, err, ctx)
	}
	defer resp.Body.Close()

	out := response{
		status: resp.StatusCode,
		// The session headers an error status still carries are read too: a
		// refusal is still a session, and a caller looking at a failed turn wants
		// to know whether the cache key pinned anything all the same.
		session: resp.Header.Get(sessionHeader),
		source:  resp.Header.Get(sessionSourceHeader),
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return response{}, c.transportError(path, model, err, ctx)
	}
	if len(data) > maxResponseBytes {
		return out, &UpstreamError{
			Op:     path,
			Model:  model,
			Status: resp.StatusCode,
			Detail: fmt.Sprintf("the response is over %d bytes", maxResponseBytes),
		}
	}
	out.body = data
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		ue := &UpstreamError{
			Op:     path,
			Model:  model,
			Status: resp.StatusCode,
			Detail: c.detailOf(data),
		}
		if isContextOverflow(data) {
			ue.Kind = ErrContextOverflow
		}
		return out, ue
	}
	return out, nil
}

// newRequest builds one router request: the deadline on the call's own context,
// the content type, and the key where it belongs. It is shared by do and by
// Stream so the header rules and the bound on one call cannot differ between a
// completion that waits and one that streams; the caller owes the returned
// cancel.
func (c *Client) newRequest(ctx context.Context, method, path string, body []byte, stream bool) (*http.Request, context.CancelFunc, error) {
	callCtx, cancel := context.WithTimeout(ctx, c.timeout)

	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(callCtx, method, c.baseURL+path, r)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
		if stream {
			// A streaming completion is answered with server-sent events, and
			// a router that reads Accept is told so rather than buffering one
			// JSON body behind an application/json demand.
			req.Header.Set("Accept", "text/event-stream")
		} else {
			req.Header.Set("Accept", "application/json")
		}
	}
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	return req, cancel, nil
}

// response is a router answer with the two headers that matter kept aside: they
// travel with the answer rather than with the client, because a Client serves
// conversations concurrently and headers belong to one exchange.
type response struct {
	status int
	body   []byte

	session string
	source  string
}

// transportError is the error for a call that got no answer at all: a refused
// connection, a DNS failure, a timeout, a cancelled caller.
//
// caller is the context the caller handed over, read after the failure. A deadline
// that expired with that context still live is this package's own window running
// out, and the error says how long it was, because model.timeout is the number a
// person set and should see named. A caller that had already gone away is a
// different event: reporting "no answer in 60s" about a request whose client hung
// up would describe a timeout that did not happen.
func (c *Client) transportError(path, model string, err error, caller context.Context) error {
	ue := &UpstreamError{
		Op:     path,
		Model:  model,
		Detail: c.redact(err.Error()),
		Err:    err,
	}
	if caller.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		ue.Detail = fmt.Sprintf("no answer in %s: %s", c.timeout, c.redact(err.Error()))
	}
	return ue
}

// detailOf is the router's own words for a refusal: the message of an
// OpenAI-shaped error body when it wrote one, else the body itself. It is passed
// through to whoever asked, because "the router said no" tells a person nothing
// about whether to retry, shorten the message, or fix a model name.
func (c *Client) detailOf(body []byte) string {
	var e struct {
		Error struct {
			Message string `json:"message"`
			Code    any    `json:"code"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &e); err == nil && strings.TrimSpace(e.Error.Message) != "" {
		return c.truncate(e.Error.Message)
	}
	text := strings.TrimSpace(string(body))
	if text == "" {
		return "the router gave no reason"
	}
	return c.truncate(text)
}

// truncate caps the text carried out of the router. The cap is generous enough
// that no real error message is cut; what it stops is an error page.
func (c *Client) truncate(s string) string {
	s = c.redact(s)
	if len(s) <= maxDetailBytes {
		return s
	}
	return s[:maxDetailBytes] + "… (truncated)"
}

// isContextOverflow recognises a refusal that says the prompt is longer than the
// model can hold. The router is llama.cpp's OpenAI server and it writes the
// upstream's own wording rather than an error code, so the recognition is of the
// wordings that mean it — each one a phrase an overflow is described by, and
// none of them a phrase any other refusal uses.
//
// A refusal this does not recognise is an ordinary upstream failure, which is the
// safe direction: a conversation gets an error it can retry rather than being
// rewritten by a compaction it did not need.
// A refusal can arrive with any status: llama.cpp's server answers 400 for a
// prompt it will not take and 500 for a context it filled, so the wording is what
// is read and not the number.
//
// The safe direction is worth stating twice, because ticket
// conversation-compaction-e421c72c reacts to the mark this sets: a refusal read as
// an overflow that was not one makes that ticket shorten a conversation that fitted,
// which is a rewrite nobody asked for and the one mistake here that costs a person
// their history. A refusal read as an ordinary failure costs a retry. So a marker
// is a whole phrase about the context, never a word that a sentence about something
// else might contain. "n_ctx", "context_length" and "too many tokens" were here and
// are not: a rate limit says "too many tokens per minute", a parameter complaint or
// a debug dump can name the other two about anything but length, and any one of them
// arriving on a 429 would set off a compaction caused by load.
func isContextOverflow(body []byte) bool {
	lower := strings.ToLower(string(body))
	for _, marker := range contextOverflowMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// contextOverflowMarkers are the phrasings a context-length refusal arrives in:
// llama.cpp's server_context_full notification and its exceed_context error type,
// the "the request exceeds the available context size" refusal that server has been
// writing for years, the OpenAI-style context_length_exceeded code and its
// "maximum context length" sentence, and the ways a proxy in front of a router
// repeats them. They are matched on the lower-cased body, so a marker is written
// lower-case and is a phrase an overflow is described by and nothing else: every
// entry names the context or says a prompt is too long, and no entry is a word a
// rate limit, an auth failure or a parameter complaint could say about something
// else.
var contextOverflowMarkers = []string{
	"server_context_full",
	"context_length_exceeded",
	"exceed_context",
	"context overflow",
	"exceeds the available context",
	"exceed context length",
	"context length exceeded",
	"longer than the model's context",
	"context size has been exceeded",
	"is over the context",
	"prompt is too long",
	"maximum context length",
	"reduce the length",
}

// The two string forms of tool_choice. A request that declares no tools sends
// neither: the key is left out, since what it would choose between is not there.
const (
	// ToolChoiceAuto lets the model answer in text or call one of the declared tools.
	// It is what every ordinary turn of a conversation sends.
	ToolChoiceAuto = "auto"
	// ToolChoiceNone forbids calls: the model must answer in text. It is not the same
	// as declaring no tools — a router told "none" still sees the declarations — so a
	// request that offers nothing needs no instruction of either kind.
	ToolChoiceNone = "none"
)

// ForcedToolChoice is the third form of tool_choice: the object naming one function
// and requiring that one call.
//
// It is what makes a completion say the thing in the shape that was asked for rather
// than in whatever prose the model prefers, and it is a type rather than a bare
// string because {"type":"function","function":{"name":…}} is JSON inside the body:
// a field that could only hold a string could not hold this at all. Build one with
// ForceTool.
type ForcedToolChoice struct {
	Type     string           `json:"type"`
	Function ForcedToolTarget `json:"function"`
}

// ForcedToolTarget is the function half of a ForcedToolChoice.
type ForcedToolTarget struct {
	Name string `json:"name"`
}

// ForceTool names the one function a request requires to be called. It is the whole
// of forcing a tool: a name, and the wire shape around it.
func ForceTool(name string) ForcedToolChoice {
	return ForcedToolChoice{Type: "function", Function: ForcedToolTarget{Name: name}}
}

// Tool is one entry of the tools array: a function the model may call.
type Tool struct {
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

// ToolFunction is the function a Tool declares.
type ToolFunction struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	// Parameters is a JSON schema in the subset a chat endpoint reads.
	Parameters Schema `json:"parameters"`
}

// Schema is the subset of JSON Schema a tool declaration needs: an object with
// typed properties, an array of them, and the names that are required. Field
// order is fixed by the struct, so the bytes of the tools array are the same on
// every call — which is what keeps the prompt prefix cacheable.
type Schema struct {
	Type        string            `json:"type"`
	Description string            `json:"description,omitempty"`
	Properties  map[string]Schema `json:"properties,omitempty"`
	Items       *Schema           `json:"items,omitempty"`
	Required    []string          `json:"required,omitempty"`
}

// AskUserOptions is the arguments of an ask_user call: the question and the
// buttons, which is the whole of what AskUserTool declares. No reply, no ids, no
// source: those are the application's to know, not the model's to choose.
type AskUserOptions struct {
	Prompt  string      `json:"prompt"`
	Options []AskOption `json:"options"`
}

// AskOption is one button: a label and an optional longer line.
type AskOption struct {
	Name   string `json:"name"`
	Detail string `json:"detail,omitempty"`
}

// askUserTool is the offer tool, the first of the four TurnTools declares on
// every ordinary call, built once.
//
// The name is internal/transcript's, because a call the model makes has to be the
// call the projection of an answered offer reproduces; a schema that named a
// different function would describe an offer the transcript never shows.
//
// The schema deliberately offers less than the log can hold. An option's id is
// minted by whoever stores the offer, so the model names buttons and does not
// number them. And there is no reply knob: whether a person's answer starts a
// model turn is decided by who created the offer, which is stored on the entry
// and is not something a model gets to ask for.
var askUserTool = Tool{
	Type: "function",
	Function: ToolFunction{
		Name: transcript.AskUser,
		Description: "Ask the person one question with a set of buttons to answer it with. " +
			"Use it when the conversation cannot go on without them choosing; " +
			"ask one question at a time, and put anything they need in order to choose in the question.",
		Parameters: Schema{
			Type:        "object",
			Description: "the question and the buttons",
			Properties: map[string]Schema{
				"prompt": {
					Type:        "string",
					Description: "the question, in the conversation's own words",
				},
				"options": {
					Type:        "array",
					Description: "the buttons, in the order to show them",
					Items: &Schema{
						Type: "object",
						Properties: map[string]Schema{
							"name": {
								Type:        "string",
								Description: "the button label: a few words, and what an answer of it says",
							},
							"detail": {
								Type:        "string",
								Description: "the longer line under the label, for what a person needs to know to choose it",
							},
						},
						Required: []string{"name"},
					},
				},
			},
			Required: []string{"prompt", "options"},
		},
	},
}

// AskUserTool returns a copy of the offer declaration. It is no longer the
// whole tools array of a turn — see TurnTools — but it is still the one
// declaration the offer contract is written against.
func AskUserTool() Tool { return askUserTool }

// The turn tools' names. The server dispatches on exactly these strings, and
// one spelling shared here is what stops "set_timer" in one file and
// "set timer" in another from being two different tools. ask_user's name is
// internal/transcript's (the log and the projection are that package's
// domain), and so are the three timer names that reach the log: a set,
// reminder-set or cancel exchange is now stored and projected as the call it
// was, so transcript.Project names the same tools and takes the names from
// that one place. list_timers reads and answers inside the turn, leaves no
// entry, and keeps a name with no transcript meaning — it lives here, beside
// the declarations.
const (
	SetTimer    = transcript.SetTimer
	SetReminder = transcript.SetReminder
	CancelTimer = transcript.CancelTimer
	ListTimers  = "list_timers"

	// MaxTimerSeconds is the farthest out a timer may be set — 24 hours, in
	// the unit the tool speaks. The schema says it, the refusal names it, and
	// internal/timers' MaxDuration is the same bound in the unit the scheduler
	// checks; TestTheToolSecondBoundIsTheSchedulersBound reads both and keeps
	// them equal.
	MaxTimerSeconds = 24 * 60 * 60

	// MaxReminderHorizonDays is the farthest out a reminder may be set — 365
	// days, in the unit a date is counted in. The tool description states it,
	// the scheduler refuses past it (internal/timers' MaxReminderHorizon is
	// the same bound as a duration; TestTheReminderBoundsAreTheSchedulersBounds
	// reads both), and a request beyond it is refused, not truncated.
	MaxReminderHorizonDays = 365

	// ReminderGraceMinutes is how far in the past a resolved reminder instant
	// may sit and still be accepted as "the next occurrence": the system
	// prompt's clock moves by the whole minute, so a reminder meant for right
	// now can arrive a minute or two late through nobody's error. Past it the
	// refusal sends the model back to ask. internal/timers' ReminderPastGrace
	// is the same bound the door compares, and the test beside this file keeps
	// the two and the description stating it.
	ReminderGraceMinutes = 5
)

// setTimerTool and its siblings are the schedule half of the contract,
// built once and byte-identical on every call, like ask_user.
//
// The descriptions carry the bounds in the unit the argument speaks, because
// a model that reads "at most 86400" before sending is a model that never has
// to read the refusal — and the refusal names the same number when it comes
// anyway. Checking the bounds is the scheduler's job (internal/timers refuses
// there too, for callers that skipped this package); reading the call is
// this package's.
//
// The rule saying which of the two arming tools a request belongs to is stated
// in both descriptions rather than once, because the two descriptions are the
// model's only routing table and a model reads the description of the tool it
// already leaned toward and skips the rest: a rule written only in set_reminder
// never reaches a model that went for set_timer, and a rule written only in
// set_timer never reaches the reverse. Read together, in the operator's order,
// they say: a duration is set_timer's whatever verb came with it, the word
// timer is set_timer's wherever else the phrasing goes, and anything left — a
// named date or clock time, or a duration landing past MaxTimerSeconds — is
// set_reminder's, that far duration resolved against the current UTC time the
// system prompt carries. The tests beside these declarations grep for those
// sentences, so tidying one into vagueness fails rather than quietly rerouting.
var (
	setTimerTool = Tool{
		Type: "function",
		Function: ToolFunction{
			Name: SetTimer,
			Description: "Set a timer that rings in this conversation after the given number of " +
				"seconds. When it rings, an assistant line naming the label appears in the " +
				"conversation and a notification goes out. Any duration is this tool, whatever " +
				"verb it came with: \"remind me in 1h\" and \"in 20 minutes\" are timers, and the " +
				"word timer always means this tool, even beside a date. The duration must be greater " +
				"than 0 and at most " + strconv.Itoa(MaxTimerSeconds) + " seconds (24 hours); anything " +
				"else is refused. Anything that lands past those " +
				strconv.Itoa(MaxTimerSeconds) + " seconds is not a failure to report: read the " +
				"current UTC time in the system prompt, work out the instant it lands on, and set " +
				"that with set_reminder. A named date or clock time that carries no duration and " +
				"does not say the word timer is set_reminder's too. The result carries the timer's " +
				"id and its absolute UTC deadline — tell the person both.",
			Parameters: Schema{
				Type:        "object",
				Description: "how long from now the timer rings, and what to call it",
				Properties: map[string]Schema{
					"seconds": {Type: "number", Description: "seconds from now: greater than 0, at most " + strconv.Itoa(MaxTimerSeconds)},
					"label":   {Type: "string", Description: `a short name for what is being timed, e.g. "kettle"; it appears in the fired line and in the notification`},
				},
				Required: []string{"seconds", "label"},
			},
		},
	}

	setReminderTool = Tool{
		Type: "function",
		Function: ToolFunction{
			Name: SetReminder,
			Description: "Set a reminder for a named local date and time — a deadline read off the " +
				"person's calendar rather than counted down: \"remind me on the 27th at 09:00 to file " +
				"the expense report\" is at 2026-11-27T09:00 with label \"file the expense report\". " +
				"Use this tool when the person names a date or a clock time — \"tonight at 9\", \"the " +
				"27th at 09:00\" — and also when a duration lands beyond set_timer's reach of " +
				strconv.Itoa(MaxTimerSeconds) + " seconds (24 hours): \"in 3 days\" is that case, so " +
				"read the current UTC time in the system prompt, resolve the duration against it, " +
				"and set a reminder for the instant it lands on instead of reporting that a timer " +
				"cannot stretch that far. A duration that lands inside those " +
				strconv.Itoa(MaxTimerSeconds) + " seconds is set_timer's, whatever verb it came with, " +
				"and so is any request that says the word timer. Send the wall-clock time the person " +
				"said (shape 2026-11-27T09:00, seconds optional) with no UTC offset: the server " +
				"resolves the instant, and one smuggled in through an offset is refused. " +
				"Leave out zone to read the time in the person's device timezone — the zone their own " +
				"browser reports with their messages, and the right default; pass zone (an IANA name " +
				"like Asia/Tokyo) only when the conversation makes another place right, as \"my flight " +
				"lands in Tokyo, remind me 9am there\" does, and say out loud which zone you read the " +
				"time in. The result names the resolved absolute UTC deadline, the zone it was " +
				"interpreted in, and that zone's source — the person's device, your override, or UTC " +
				"because no device zone was ever recorded, in which case confirm the time with the " +
				"person. Repeat the deadline and the zone back to them. A time already past is refused " +
				"naming the instant (only " + strconv.Itoa(ReminderGraceMinutes) + " minutes of lateness " +
				"still rings as the next occurrence), and so is anything more than " +
				strconv.Itoa(MaxReminderHorizonDays) + " days out — refused, never truncated. When the " +
				"date or the time is uncertain — a bare weekday, a bare hour, a zone you are not sure " +
				"of — ask the person before setting.",
			Parameters: Schema{
				Type:        "object",
				Description: "the local date and time to ring at, optionally the zone to read it in, and what to call it",
				Properties: map[string]Schema{
					"at": {
						Type:        "string",
						Description: `the local date and time the person named, e.g. "2026-11-27T09:00" or "2026-11-27T09:00:30"; never an instant — no Z, no UTC offset`,
					},
					"zone": {
						Type:        "string",
						Description: `the IANA timezone to read at in, e.g. "Asia/Tokyo": an override, for when the conversation says a different place than the person's device; leave it out to use the device zone recorded from their messages`,
					},
					"label": {Type: "string", Description: `a short name for what is being remembered, e.g. "file the expense report"; it appears in the fired line and in the notification`},
				},
				Required: []string{"at", "label"},
			},
		},
	}

	cancelTimerTool = Tool{
		Type: "function",
		Function: ToolFunction{
			Name: CancelTimer,
			Description: "Cancel a pending timer or reminder by the id set_timer or set_reminder " +
				"returned. An id that has already fired, or was never set, is refused by name — " +
				"check list_timers when in doubt.",
			Parameters: Schema{
				Type:        "object",
				Description: "which timer or reminder to stop",
				Properties: map[string]Schema{
					"timer_id": {Type: "string", Description: "the id set_timer or set_reminder returned"},
				},
				Required: []string{"timer_id"},
			},
		},
	}

	listTimersTool = Tool{
		Type: "function",
		Function: ToolFunction{
			Name: ListTimers,
			Description: "List this conversation's pending timers and reminders: id, kind " +
				"(timer or reminder), label, absolute UTC deadline, and for a reminder the zone " +
				"it was set in, soonest first. Fired and cancelled entries are not on the list.",
			Parameters: Schema{
				Type:        "object",
				Description: "no arguments",
			},
		},
	}
)

// TurnTools is the tools array of every ordinary model request: the offer
// tool first, then the schedule tools — set_timer, set_reminder,
// cancel_timer and list_timers — in this order on every call so the
// serialized array stays the byte-identical stable prefix a prompt cache
// wants. Compaction's own request is built by its caller through Chat and
// never asks for these: its tool method declares one function, compact, and
// forces that call; its text method declares no tools at all. Adding the
// timer tools changed neither.
func TurnTools() []Tool {
	return []Tool{askUserTool, setTimerTool, setReminderTool, cancelTimerTool, listTimersTool}
}

// IsTimerTool reports whether a tool call names one of the server-run
// schedule tools — the two that arm something and the two that speak about
// what is armed. The server dispatches on this rather than re-spelling the
// names; reminders belong to this family exactly because cancel_timer and
// list_timers cover them without a second pair of tools.
func IsTimerTool(name string) bool {
	return name == SetTimer || name == SetReminder || name == CancelTimer || name == ListTimers
}

// ParseSetReminder reads a set_reminder call into the wall-clock time, the
// optional zone override and the label it asks for — fields, never an
// instant: resolving (wall-clock, zone) is internal/timers' ResolveLocal
// and the zone precedence is ResolveZone, so this package deliberately never
// consults a *time.Location here. The argument must be the wall-clock shape
// with no offset; a "Z" or a "+02:00" is refused rather than honoured,
// because an instant smuggled in through an offset is the model's arithmetic
// where the server's rule is supposed to be. A malformed call is refused
// before anything reaches the store.
func ParseSetReminder(call transcript.ToolCall) (wall time.Time, zone string, label string, err error) {
	var a struct {
		At    string `json:"at"`
		Zone  string `json:"zone"`
		Label string `json:"label"`
	}
	if err := json.Unmarshal([]byte(call.Function.Arguments), &a); err != nil {
		return time.Time{}, "", "", fmt.Errorf("set_reminder: malformed arguments: %w", err)
	}
	wall, err = timers.ParseReminderWallClock(a.At)
	if err != nil {
		return time.Time{}, "", "", err
	}
	if a.Label == "" {
		return time.Time{}, "", "", fmt.Errorf("set_reminder: a reminder needs a label to ring with")
	}
	return wall, strings.TrimSpace(a.Zone), a.Label, nil
}

// ParseSetTimer reads a set_timer call into the duration and label it asks
// for. The errors are the refusals, and every one that is about a bound
// names the bound, because the tool result a model reads is the only place
// the bound reaches it: seconds of 0 hears "greater than 0", and a week
// hears "86400".
//
// The scheduler's Set re-checks both bounds at the door; this parsing exists
// so a malformed call comes back as a tool result naming what was wrong
// instead of a broken request to the store.
func ParseSetTimer(call transcript.ToolCall) (time.Duration, string, error) {
	args := strings.TrimSpace(call.Function.Arguments)
	if args == "" {
		return 0, "", errors.New("set_timer: the call carried no arguments")
	}
	// seconds is kept as the raw token and re-decoded as a number, because
	// json.Number cannot tell "90" from 90 — its kind is string — and a
	// quoted number is a router that misread the schema and hears that, not
	// a silently accepted lie. A float 90.5 is a real duration.
	var raw struct {
		Seconds json.RawMessage `json:"seconds"`
		Label   *string         `json:"label"`
	}
	if err := json.NewDecoder(strings.NewReader(args)).Decode(&raw); err != nil {
		return 0, "", fmt.Errorf("set_timer: the arguments are not the shape declared: %v", err)
	}
	if len(raw.Seconds) == 0 {
		return 0, "", errors.New("set_timer: the arguments carry no seconds")
	}
	// Decoded into an any with UseNumber, because even a json.Number variable
	// would swallow a quoted string — an `any` is where a JSON string stays
	// visibly a string and only a JSON number comes back as a number.
	var token any
	dec := json.NewDecoder(bytes.NewReader(raw.Seconds))
	dec.UseNumber()
	if err := dec.Decode(&token); err != nil {
		return 0, "", fmt.Errorf("set_timer: seconds must be a number of seconds, got %s", raw.Seconds)
	}
	num, ok := token.(json.Number)
	if !ok {
		return 0, "", fmt.Errorf("set_timer: seconds must be a number of seconds, got %s", raw.Seconds)
	}
	f, err := num.Float64()
	if err != nil {
		return 0, "", fmt.Errorf("set_timer: seconds must be a number of seconds, got %s", raw.Seconds)
	}
	if !(f > 0) { // !(f > 0) rather than f <= 0, so a NaN hears the refusal too
		return 0, "", fmt.Errorf("set_timer: seconds must be greater than 0, got %s", raw.Seconds)
	}
	if f > MaxTimerSeconds {
		return 0, "", fmt.Errorf("set_timer: %s seconds is past the limit of %d seconds (24 hours)",
			raw.Seconds, MaxTimerSeconds)
	}
	if raw.Label == nil || strings.TrimSpace(*raw.Label) == "" {
		return 0, "", errors.New("set_timer: the arguments carry no label to ring with")
	}
	// Microsecond granularity: coarser and a half-second timer vanishes, finer
	// and a JSON float's noise reaches the file.
	d := time.Duration(math.Round(f*float64(time.Second/time.Microsecond))) * time.Microsecond
	return d, strings.TrimSpace(*raw.Label), nil
}

// ParseCancelTimer reads a cancel_timer call into the timer id it names.
func ParseCancelTimer(call transcript.ToolCall) (string, error) {
	args := strings.TrimSpace(call.Function.Arguments)
	if args == "" {
		return "", errors.New("cancel_timer: the call carried no arguments")
	}
	var raw struct {
		TimerID *string `json:"timer_id"`
	}
	if err := json.NewDecoder(strings.NewReader(args)).Decode(&raw); err != nil {
		return "", fmt.Errorf("cancel_timer: the arguments are not the shape declared: %v", err)
	}
	if raw.TimerID == nil || strings.TrimSpace(*raw.TimerID) == "" {
		return "", errors.New("cancel_timer: the arguments carry no timer_id")
	}
	return strings.TrimSpace(*raw.TimerID), nil
}

// ParseListTimers checks that a list_timers call carries nothing it should
// not: the tool takes no arguments, and an assistant that passes some is
// answering a different question than the one this tool asks.
func ParseListTimers(call transcript.ToolCall) error {
	args := strings.TrimSpace(call.Function.Arguments)
	if args == "" || args == "{}" || args == "null" {
		return nil
	}
	var probe map[string]json.RawMessage
	if err := json.NewDecoder(strings.NewReader(args)).Decode(&probe); err != nil {
		return fmt.Errorf("list_timers: the arguments are not the shape declared: %v", err)
	}
	if len(probe) > 0 {
		return fmt.Errorf("list_timers: the tool takes no arguments, and the call carried %d", len(probe))
	}
	return nil
}

// AskUserCall returns the first of a reply's calls that names ask_user, and
// whether there was one. Of the four functions TurnTools declares, ask_user
// is the one whose call becomes an offer to the person; the timer tools are
// run by the server before this is asked (see IsTimerTool), and a call
// naming a function outside all four is no one's to act on — such a reply
// has its text kept rather than its call executed.
func AskUserCall(calls []transcript.ToolCall) (transcript.ToolCall, bool) {
	for _, c := range calls {
		if c.Function.Name == transcript.AskUser {
			return c, true
		}
	}
	return transcript.ToolCall{}, false
}

// ParseAskUser reads the arguments of an ask_user call.
//
// Text that is not JSON, JSON that is not an object of that shape, an object with
// no prompt text and an object with no usable option are all refused, because a
// question with no buttons is not an offer: there is nothing to answer, so there
// is nothing to store. An
// option with an empty label is dropped for the same reason — the label is what
// an answer consists of — and a call whose every label is empty is the empty
// options case by another route.
//
// A model that adds fields it was not told about (an id per option, a source) is
// read past them: the wire is the model's, the log is ours.
func ParseAskUser(call transcript.ToolCall) (AskUserOptions, error) {
	if strings.TrimSpace(call.Function.Arguments) == "" {
		return AskUserOptions{}, errors.New("ask_user carried no arguments")
	}

	// The options are decoded as raw values first so a field of the wrong type
	// (a string where an array belongs) is refused here rather than becoming an
	// empty offer further on.
	var raw struct {
		Prompt  *string          `json:"prompt"`
		Options []map[string]any `json:"options"`
	}
	dec := json.NewDecoder(strings.NewReader(call.Function.Arguments))
	dec.UseNumber()
	if err := dec.Decode(&raw); err != nil {
		return AskUserOptions{}, fmt.Errorf("ask_user arguments are not the shape declared: %w", err)
	}
	if raw.Prompt == nil {
		return AskUserOptions{}, errors.New("ask_user arguments carry no prompt")
	}

	out := AskUserOptions{Prompt: strings.TrimSpace(*raw.Prompt)}
	if out.Prompt == "" {
		// An offer is a question with buttons. Buttons with no question are a
		// dialog nobody can answer, so this is refused with the empty options
		// rather than stored as an entry a front end has to render blank.
		return AskUserOptions{}, errors.New("ask_user carried no prompt text")
	}
	for _, o := range raw.Options {
		if o == nil {
			continue
		}
		opt := AskOption{}
		if name, ok := o["name"].(string); ok {
			opt.Name = strings.TrimSpace(name)
		}
		if detail, ok := o["detail"].(string); ok {
			opt.Detail = strings.TrimSpace(detail)
		}
		if opt.Name == "" {
			continue
		}
		out.Options = append(out.Options, opt)
	}
	if len(raw.Options) == 0 {
		return AskUserOptions{}, errors.New("ask_user offered no options")
	}
	if len(out.Options) == 0 {
		return AskUserOptions{}, fmt.Errorf("ask_user offered %d options, none of them labelled", len(raw.Options))
	}
	return out, nil
}

// chatRequest is the POST body. A typed struct rather than a map, so
// prompt_cache_key is a field a typo cannot produce and Stream is present at false
// rather than absent — the router chooses its reading mode on that key.
type chatRequest struct {
	Model          string               `json:"model"`
	Messages       []transcript.Message `json:"messages"`
	Stream         bool                 `json:"stream"`
	PromptCacheKey string               `json:"prompt_cache_key"`
	// Tools is the tools array, and empty leaves the key out: a request that declares
	// nothing has to not declare it, because "tools": [] is a different request from
	// one without the key and a router can read the difference.
	Tools []Tool `json:"tools,omitempty"`

	// ToolChoice is written as it was given — ToolChoiceAuto, ToolChoiceNone, or a
	// ForcedToolChoice naming one function. Nil leaves the key out.
	ToolChoice any `json:"tool_choice,omitempty"`

	// StreamOptions goes out with Stream only: a stream's usage arrives on its
	// last chunk only when asked for, and last_prompt_tokens is worth as much
	// streamed as it is waited for. Its absence from Complete's body is what
	// keeps a non-streaming request byte for byte what it was.
	StreamOptions *streamOptions `json:"stream_options,omitempty"`
}

// streamOptions is the stream_options object of a streaming chat request.
type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// streamChunk is one data: payload of a streaming chat completion. Content is
// the delta proper (a pointer because a chunk says no content as null and says
// empty content as "", and both occur), ToolCalls the fragments of a tool
// call, FinishReason the stream's last word, Usage the accounting that arrives
// after the text — which is why include_usage is asked for rather than assumed.
type streamChunk struct {
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Role      string                `json:"role"`
			Content   *string               `json:"content"`
			ToolCalls []streamToolCallDelta `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens int `json:"prompt_tokens"`
	} `json:"usage"`
}

// streamToolCallDelta is one fragment of one tool call: the index says which
// call it belongs to, and the arguments arrive in argument order and are
// appended in the order read.
type streamToolCallDelta struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// chatResponse is what a completion arrives as. Content is a pointer because a
// completion distinguishes "no text" (null, the usual for a tool call) from text
// that is the empty string, and a caller reading one as the other would report a
// turn that was not said.
type chatResponse struct {
	Choices []struct {
		Index   int `json:"index"`
		Message struct {
			Role      string                `json:"role"`
			Content   *string               `json:"content"`
			ToolCalls []transcript.ToolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

// modelsResponse is the body of GET {base_url}/models. Only the fields the budget
// needs are read; an entry carries a great deal else about a model that a
// conversation has no use for.
type modelsResponse struct {
	Data []modelEntry `json:"data"`
}

type modelEntry struct {
	ID   string `json:"id"`
	Meta struct {
		NCtx int `json:"n_ctx"`
	} `json:"meta"`
}

// UpstreamError is a call that did not produce a completion: a refusal, a
// timeout, a body that is not a completion, a model the router cannot give a
// length for. It is exported because a caller has to tell these apart from its own
// mistakes — a 502 for the router and a 500 for itself are different pages.
//
// It wraps ErrUpstream, plus one of ErrContextOverflow, ErrUnknownModel or
// ErrNoContextLength when the failure is one of those. Detail is what the router
// said, with the API key taken out of it; it is meant to be shown.
type UpstreamError struct {
	// Op is the call that failed, as the path it went to.
	Op string
	// Model is the model the call was for, when the call named one.
	Model string
	// Status is the HTTP status the router answered with, 0 when it answered
	// nothing at all.
	Status int
	// Detail is the router's own reason.
	Detail string
	// Kind is the specific failure this is beyond being an upstream failure:
	// ErrContextOverflow, ErrUnknownModel, ErrNoContextLength, or nil for a plain
	// refusal. Unwrap carries it, so errors.Is finds it either way.
	Kind error
	// Err is the transport failure, when there was one.
	Err error
}

// IsContextOverflow reports the one refusal a caller can act on. It is a method
// so that reading a reply does not have to know which field of the error carries
// the sentinel.
func (e *UpstreamError) IsContextOverflow() bool { return errors.Is(e.Kind, ErrContextOverflow) }

func (e *UpstreamError) Error() string {
	what := "model: " + e.Op
	if e.Model != "" {
		what += " for model " + e.Model
	}
	switch {
	case e.Status == 0:
		what += ": no answer from the router"
	case e.Status >= 400:
		what += fmt.Sprintf(": router answered %d", e.Status)
	}
	if e.Detail != "" {
		what += ": " + e.Detail
	}
	return what
}

// Unwrap gives errors.Is the sentinels this failure counts as, so a caller asks
// the question it cares about — errors.Is(err, model.ErrContextOverflow) — and
// does not have to know which of the three the type carries.
func (e *UpstreamError) Unwrap() []error {
	out := make([]error, 0, 2)
	if e.Err != nil {
		out = append(out, e.Err)
	}
	if e.Kind != nil {
		out = append(out, e.Kind)
	}
	if len(out) == 0 {
		return []error{ErrUpstream}
	}
	return append(out, ErrUpstream)
}
