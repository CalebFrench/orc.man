package compact

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"orc.man/internal/fakeupstream"
	"orc.man/internal/model"
	"orc.man/internal/transcript"
)

// The wiring the strategies are tested against. Neither name is real: the fake lists
// exactly the model the client is configured for, at a length no model was loaded with,
// so a test never depends on what a live router happens to carry.
const (
	testModel = "CompactModel-3"
	testNCtx  = 8192
)

// startClient is a real model.Client over the shared fake upstream, which is what makes
// these tests of the request rather than of a struct this package built: the fake keeps
// tools and tool_choice as the raw JSON that arrived, so an assertion about "exactly one
// function, named compact, and tool_choice pinned to it" is about the wire.
func startClient(t *testing.T, tune ...func(*fakeupstream.Upstream)) (*model.Client, *fakeupstream.Upstream) {
	t.Helper()

	fake := fakeupstream.Start(t)
	fake.DefaultModel = testModel
	fake.NCtx = testNCtx
	for _, f := range tune {
		f(fake)
	}

	mc, err := model.New(model.Config{
		BaseURL: fake.URL() + "/v1",
		Model:   testModel,
		Timeout: 5 * time.Second,
		// The client's once-per-conversation session line is the client's own test, not
		// this package's: silenced here so a failing test reads as its own failure.
		Warn: func(string, ...any) {},
		// The clock is pinned so the Current-UTC-time line the client prepends to
		// every request — including this package's compaction call, see
		// model.systemMessage — is a byte a test can name, and cannot roll its
		// minute between the two requests one test compares.
		Now: func() time.Time {
			return time.Date(2026, 2, 11, 9, 30, 47, 0, time.UTC)
		},
	})
	if err != nil {
		t.Fatalf("model.New over the fake upstream: %v", err)
	}
	return mc, fake
}

// history is a conversation as stored and then projected: user and assistant turns in
// order, which is all a strategy has to work with and all it may change.
func history(texts ...string) []transcript.Message {
	out := make([]transcript.Message, 0, len(texts))
	for i, s := range texts {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		out = append(out, transcript.Message{Role: role, Content: s})
	}
	return out
}

// handoffSummary is a handoff in the shape both methods ask for. It is used as the text
// a fake returns and as the text a test expects back, so "the handoff is what the model
// wrote" is one string rather than two copies of it.
const handoffSummary = `doing: wire conversation compaction into the server.
done: compaction.method config, the tool and text strategies, the cut-over in internal/compact.
in the middle of: the trigger that runs after a reply is appended.
open questions: whether a source is told which conversation to post to next.`

// summaryCallBody is a completion answering the forced compact call. completionTokens is
// what the fake reports as the length of the text it wrote, which is the number the
// 500-token request is judged against.
func summaryCallBody(promptTokens, completionTokens int) string {
	return fakeupstream.ToolCallBody(testModel, "call-handoff-1", ToolName,
		`{"summary":`+fakeupstream.JSONString(handoffSummary)+`}`, promptTokens, completionTokens)
}

// The tool method's request: the history it was given, one function, and that function
// forced. Every part of this is the ticket: one request, exactly one tool named compact,
// tool_choice pinned to it, and the text read out of the call's arguments.
func TestToolStrategySendsOneForcedCallToCompact(t *testing.T) {
	const promptTokens, completionTokens = 6120, 184

	mc, fake := startClient(t, func(f *fakeupstream.Upstream) {
		f.Reply = func(fakeupstream.Request) (int, string) {
			return http.StatusOK, summaryCallBody(promptTokens, completionTokens)
		}
	})

	strategy, err := NewStrategy(MethodTool, mc)
	if err != nil {
		t.Fatalf("NewStrategy(tool): %v", err)
	}
	got, err := strategy.Handoff(context.Background(), "conv-1", "", history("first", "second"))
	if err != nil {
		t.Fatalf("Handoff: %v", err)
	}

	if got.Text != handoffSummary {
		t.Errorf("the handoff is not the summary from the call's arguments:\ngot  %q\nwant %q", got.Text, handoffSummary)
	}
	if got.Method != MethodTool {
		t.Errorf("Method = %q, want %q", got.Method, MethodTool)
	}
	if got.PromptTokens != promptTokens {
		t.Errorf("PromptTokens = %d, want the call's %d", got.PromptTokens, promptTokens)
	}
	if got.Tokens != completionTokens {
		t.Errorf("Tokens = %d, want the call's completion tokens %d", got.Tokens, completionTokens)
	}
	if got.OverCap() {
		t.Errorf("%d tokens is not over the cap of %d", got.Tokens, HandoffTokenCap)
	}

	// One request. A handoff built out of two calls is a handoff whose second half answers a
	// question the first half asked.
	if n := fake.Completions(); n != 1 {
		t.Errorf("the handoff took %d completion calls, want one", n)
	}

	req := fake.LastRequest(t)
	if req.Model != testModel {
		t.Errorf("model = %q, want %q", req.Model, testModel)
	}
	if req.PromptCacheKey != "conv-1" {
		t.Errorf("prompt_cache_key = %q, want the conversation the handoff is written from: %q",
			req.PromptCacheKey, "conv-1")
	}
	if req.Stream != nil && *req.Stream {
		t.Error("a handoff is not a streamed call")
	}

	if names := req.ToolNames(); len(names) != 1 || names[0] != ToolName {
		t.Errorf("the request offers %v, want exactly one function named %q", names, ToolName)
	}
	// ask_user is never offered, so the check is on the raw array and not on the parsed
	// names: a second entry this package did not build has to be caught too.
	if strings.Contains(string(req.Tools), transcript.AskUser) {
		t.Errorf("the compaction request declares %s: %s", transcript.AskUser, req.Tools)
	}

	if len(req.ToolChoice) == 0 {
		t.Fatal("tool_choice is absent: an offered-but-not-forced call is a model free to answer in prose")
	}
	var choice struct {
		Type     string `json:"type"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(req.ToolChoice, &choice); err != nil {
		t.Fatalf("tool_choice is not the object naming one function: %v (%s)", err, req.ToolChoice)
	}
	if choice.Type != "function" || choice.Function.Name != ToolName {
		t.Errorf("tool_choice pins %s/%v, want function/%s", choice.Type, choice.Function.Name, ToolName)
	}
	if s := req.ToolChoiceString(); s != "" {
		t.Errorf("tool_choice arrived as the string %q, which cannot name one function", s)
	}
}

// The text method's request: the same history, and neither tools nor tool_choice on the
// wire at all. Not "offered nothing" but "said nothing": a body carrying "tools": [] is a
// different request from one without the key, and a router free to fill in its own
// defaults can put ask_user in front of a model that was asked for a summary.
func TestTextStrategySendsTheSameHistoryWithNoToolsAtAll(t *testing.T) {
	const promptTokens, completionTokens = 6120, 231

	mc, fake := startClient(t, func(f *fakeupstream.Upstream) {
		f.CannedReply = handoffSummary
		f.CompletionTokens = completionTokens
		f.PromptTokens = promptTokens
	})

	strategy, err := NewStrategy(MethodText, mc)
	if err != nil {
		t.Fatalf("NewStrategy(text): %v", err)
	}
	got, err := strategy.Handoff(context.Background(), "conv-2", "", history("first", "second"))
	if err != nil {
		t.Fatalf("Handoff: %v", err)
	}
	if got.Text != handoffSummary {
		t.Errorf("the handoff is not the assistant's text: %q", got.Text)
	}
	if got.Method != MethodText {
		t.Errorf("Method = %q, want %q", got.Method, MethodText)
	}
	if got.Tokens != completionTokens {
		t.Errorf("Tokens = %d, want the call's completion tokens %d", got.Tokens, completionTokens)
	}

	if n := fake.Completions(); n != 1 {
		t.Errorf("the handoff took %d completion calls, want one", n)
	}

	req := fake.LastRequest(t)
	if len(req.Tools) != 0 {
		t.Errorf("the text method declares tools: %s", req.Tools)
	}
	if len(req.ToolChoice) != 0 {
		t.Errorf("the text method sends tool_choice: %s", req.ToolChoice)
	}
	if strings.Contains(string(req.Tools), transcript.AskUser) {
		t.Errorf("the compaction request declares %s: %s", transcript.AskUser, req.Tools)
	}
}

// "Both methods send the same projected history" is a property of the two requests, so it
// is tested as one: run both over one history and compare what arrived. The comparison is
// on Texts — role and content of every message, in order — because the two requests
// legitimately differ in tools, and identical history is the part that must not. The
// history leads with the client's own system message, the Current-UTC-time line every
// request carries (see model.systemMessage); the clock is pinned, so it is a fixed line
// here rather than one that rolls with the minute.
func TestBothMethodsSendTheSameProjectedHistory(t *testing.T) {
	turns := history("what does the store do", "it appends entries", "and the meta?")

	// The tool method has to be answered with a call for its request to be the same
	// request it is in real life; the text method takes the canned assistant turn.
	mcTool, fakeTool := startClient(t, func(f *fakeupstream.Upstream) {
		f.Reply = func(fakeupstream.Request) (int, string) { return http.StatusOK, summaryCallBody(0, 0) }
	})
	mcText, fakeText := startClient(t)

	toolStrategy, err := NewStrategy(MethodTool, mcTool)
	if err != nil {
		t.Fatalf("NewStrategy(tool): %v", err)
	}
	textStrategy, err := NewStrategy(MethodText, mcText)
	if err != nil {
		t.Fatalf("NewStrategy(text): %v", err)
	}
	if _, err := toolStrategy.Handoff(context.Background(), "conv-3", "", turns); err != nil {
		t.Fatalf("tool Handoff: %v", err)
	}
	if _, err := textStrategy.Handoff(context.Background(), "conv-3", "", turns); err != nil {
		t.Fatalf("text Handoff: %v", err)
	}

	want := append([]string{"system: Current UTC time: 2026-02-11T09:30Z"},
		append(textsOf(turns), "user: "+handoffInstruction)...)
	for name, pair := range map[string][2][]string{
		"tool": {fakeTool.LastRequest(t).Texts(), want},
		"text": {fakeText.LastRequest(t).Texts(), want},
	} {
		if !slices.Equal(pair[0], pair[1]) {
			t.Errorf("the %s method sent:\n%v\nwant the history in order and the request after it:\n%v", name, pair[0], pair[1])
		}
	}
}

// The handoff is asked for in a fixed shape — doing, done, in the middle of, open
// questions — and with the cap in the words, because a handoff asked for loosely comes
// back as a recap of everything said, which is the long version of the problem.
func TestTheHandoffIsRequestedInTheShapeAndLengthItShouldBe(t *testing.T) {
	for _, want := range []string{
		"doing:", "done:", "in the middle of:", "open questions:",
		"500 tokens",
	} {
		if !strings.Contains(handoffInstruction, want) {
			t.Errorf("the request does not say %q:\n%s", want, handoffInstruction)
		}
	}

	// And it is the same request whichever method asks, in the same words: what the next
	// model needs to read cannot depend on which config key wrote it.
	if got := instructionMessage(); got.Role != "user" || got.Content != handoffInstruction {
		t.Errorf("the instruction message is %+v, want a user turn of the fixed text", got)
	}
}

// A handoff request must never carry ask_user, and the one place that could prove
// otherwise is a model that invented the call anyway: the strategy reads the compact call
// and ignores the rest, because a question in the middle of a handoff is a question nobody
// is there to answer.
func TestTheFirstCompactCallIsTakenAndAnyOtherIgnored(t *testing.T) {
	body := fakeupstream.CompletionBody(testModel,
		`{"role":"assistant","content":null,"tool_calls":[`+
			`{"id":"a","type":"function","function":{"name":`+fakeupstream.JSONString(transcript.AskUser)+
			`,"arguments":"{\"question\":\"which one?\"}"}}`+`,{`+
			`"id":"b","type":"function","function":{"name":`+fakeupstream.JSONString(ToolName)+
			`,"arguments":`+fakeupstream.JSONString(`{"summary":"done: everything."}`)+`}}]}`,
		"tool_calls", 0, 0)

	mc, fake := startClient(t, func(f *fakeupstream.Upstream) {
		f.Reply = func(fakeupstream.Request) (int, string) { return http.StatusOK, body }
	})
	strategy, err := NewStrategy(MethodTool, mc)
	if err != nil {
		t.Fatalf("NewStrategy(tool): %v", err)
	}
	got, err := strategy.Handoff(context.Background(), "conv-4", "", history("a turn"))
	if err != nil {
		t.Fatalf("Handoff: %v", err)
	}
	if got.Text != "done: everything." {
		t.Errorf("handoff = %q, want the summary of the compact call", got.Text)
	}
	if names := fake.LastRequest(t).ToolNames(); len(names) != 1 {
		t.Errorf("the request offered %v: the model inventing a tool is no reason to offer another one", names)
	}
}

// A call that answered with no compact call, or with one carrying nothing usable, fails.
// The alternative is a new conversation opened with prose about a summary, or with an
// empty first entry, and neither is recoverable by whoever reads it.
func TestTheToolMethodRefusesAReplyThatCarriedNoSummary(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "answered in prose",
			body: fakeupstream.AssistantBody(testModel, "doing: still thinking", "stop", 0, 0),
		},
		{
			name: "called something else",
			body: fakeupstream.ToolCallBody(testModel, "c", transcript.AskUser, `{"question":"which?"}`, 0, 0),
		},
		{
			name: "arguments are not the declared shape",
			body: fakeupstream.ToolCallBody(testModel, "c", ToolName, `{"text":"doing: nothing"}`, 0, 0),
		},
		{
			name: "arguments are not JSON",
			body: fakeupstream.ToolCallBody(testModel, "c", ToolName, `doing: nothing`, 0, 0),
		},
		{
			name: "no arguments at all",
			body: fakeupstream.CompletionBody(testModel,
				`{"role":"assistant","content":null,"tool_calls":[{"id":"c","type":"function",`+
					`"function":{"name":`+fakeupstream.JSONString(ToolName)+`,"arguments":""}}]}`,
				"tool_calls", 0, 0),
		},
		{
			name: "the summary is whitespace",
			body: fakeupstream.ToolCallBody(testModel, "c", ToolName, `{"summary":"  \n "}`, 0, 0),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mc, _ := startClient(t, func(f *fakeupstream.Upstream) {
				f.Reply = func(fakeupstream.Request) (int, string) { return http.StatusOK, tc.body }
			})
			strategy, err := NewStrategy(MethodTool, mc)
			if err != nil {
				t.Fatalf("NewStrategy(tool): %v", err)
			}
			got, err := strategy.Handoff(context.Background(), "conv-5", "", history("a turn"))
			if !errors.Is(err, ErrNoHandoff) {
				t.Fatalf("Handoff error = %v, want it to wrap ErrNoHandoff", err)
			}
			if got.Text != "" {
				t.Errorf("a refused handoff still carried text %q", got.Text)
			}
		})
	}
}

// The text method's failure is the same shape: nothing to carry over. A reply that ended
// for length with no content, or a call that came back with empty text, is not a handoff
// and does not become a conversation.
func TestTheTextMethodRefusesAReplyThatCarriedNoText(t *testing.T) {
	for _, tc := range []struct{ name, text, finish string }{
		{"empty", "", "stop"},
		{"whitespace", "   \n\t ", "stop"},
		{"a tool call instead", "", "tool_calls"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mc, _ := startClient(t, func(f *fakeupstream.Upstream) {
				f.Reply = func(fakeupstream.Request) (int, string) {
					return http.StatusOK, fakeupstream.AssistantBody(testModel, tc.text, tc.finish, 0, 0)
				}
			})
			strategy, err := NewStrategy(MethodText, mc)
			if err != nil {
				t.Fatalf("NewStrategy(text): %v", err)
			}
			if _, err := strategy.Handoff(context.Background(), "conv-6", "", history("a turn")); !errors.Is(err, ErrNoHandoff) {
				t.Fatalf("Handoff error = %v, want it to wrap ErrNoHandoff", err)
			}
		})
	}
}

// A router that refused is the strategy's error to pass on, unchanged: the caller that has
// to answer a person with why nothing was compacted reads the router's own words, and
// wrapping them in "compaction failed" loses exactly the part that was actionable.
func TestARefusedCompactionCallIsTheRouterErrorUnchanged(t *testing.T) {
	mc, _ := startClient(t, func(f *fakeupstream.Upstream) {
		f.Reply = func(fakeupstream.Request) (int, string) {
			return http.StatusTooManyRequests, `{"error":{"message":"rate limited","type":"rate_limit"}}`
		}
	})

	for _, method := range Methods() {
		strategy, err := NewStrategy(method, mc)
		if err != nil {
			t.Fatalf("NewStrategy(%s): %v", method, err)
		}
		_, err = strategy.Handoff(context.Background(), "conv-7", "", history("a turn"))
		if !errors.Is(err, model.ErrUpstream) {
			t.Errorf("%s: Handoff error = %v, want the upstream error", method, err)
			continue
		}
		var ue *model.UpstreamError
		if !errors.As(err, &ue) {
			t.Fatalf("%s: error %v is not an *model.UpstreamError", method, err)
		}
		if !strings.Contains(ue.Detail, "rate limited") {
			t.Errorf("%s: detail %q lost the router's reason", method, ue.Detail)
		}
	}
}

// A conversation on a model of its own is compacted by that model: the handoff is written
// by the model that would have answered the next turn, so a deployment that moved one
// conversation to a model that handles a forced call well keeps getting its handoffs from
// it — and the request names it.
func TestTheConversationOwnModelWritesTheHandoff(t *testing.T) {
	mc, fake := startClient(t, func(f *fakeupstream.Upstream) {
		f.Models = []fakeupstream.Model{
			{ID: testModel, NCtx: testNCtx},
			{ID: "OtherModel-2", NCtx: testNCtx / 2},
		}
		f.Reply = func(fakeupstream.Request) (int, string) { return http.StatusOK, summaryCallBody(0, 0) }
	})
	strategy, err := NewStrategy(MethodTool, mc)
	if err != nil {
		t.Fatalf("NewStrategy(tool): %v", err)
	}
	if _, err := strategy.Handoff(context.Background(), "conv-8", "OtherModel-2", history("a turn")); err != nil {
		t.Fatalf("Handoff: %v", err)
	}
	if got := fake.LastRequest(t).Model; got != "OtherModel-2" {
		t.Errorf("model = %q, want the conversation's own model", got)
	}
}

// An unrecognised compaction.method is refused where it is read, naming the key and every
// value it takes. Defaulting it would be the quiet half of the failure: the deployment
// asked for something, and the thing it got would be discoverable only in the shape of a
// handoff weeks later.
func TestAnUnknownMethodIsRefusedNamingTheKeyAndEveryValue(t *testing.T) {
	_, err := NewStrategy("summarise", nil)
	if !errors.Is(err, ErrUnknownMethod) {
		t.Fatalf("NewStrategy error = %v, want it to wrap ErrUnknownMethod", err)
	}
	for _, want := range []string{"compaction.method", "summarise", MethodTool, MethodText} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal %q does not name %q", err, want)
		}
	}

	// Both real values resolve, and to the method they name: the list Methods reports is
	// the list NewStrategy accepts, and neither is a second copy of the other.
	for _, method := range Methods() {
		strategy, err := NewStrategy(method, nil)
		if err != nil {
			t.Fatalf("NewStrategy(%s): %v", method, err)
		}
		if strategy.Method() != method {
			t.Errorf("the %q strategy reports %q", method, strategy.Method())
		}
	}
	if got := Methods(); len(got) != 2 || got[0] != MethodTool || got[1] != MethodText {
		t.Errorf("Methods = %v, want [tool text]", got)
	}
}

// The declaration of the one function: one required string parameter and nothing else, so
// a handoff cannot arrive carrying an offer, an id, or a length of its own choosing. It is
// asserted on the wire in the request test above and on the shape here, because the
// description is the only place the shape is written down for the model to read.
func TestTheCompactFunctionTakesOneRequiredSummary(t *testing.T) {
	tool := ToolDeclaration()
	if tool.Type != "function" {
		t.Errorf("type = %q, want function", tool.Type)
	}
	if tool.Function.Name != ToolName {
		t.Errorf("name = %q, want %q", tool.Function.Name, ToolName)
	}
	params := tool.Function.Parameters
	if params.Type != "object" {
		t.Errorf("parameters type = %q, want object", params.Type)
	}
	if len(params.Required) != 1 || params.Required[0] != "summary" {
		t.Errorf("required = %v, want exactly [summary]", params.Required)
	}
	if len(params.Properties) != 1 {
		t.Errorf("parameters declare %d properties, want only summary", len(params.Properties))
	}
	summary, ok := params.Properties["summary"]
	if !ok {
		t.Fatalf("no summary property: %+v", params.Properties)
	}
	if summary.Type != "string" {
		t.Errorf("summary type = %q, want string", summary.Type)
	}
	if !strings.Contains(summary.Description, "500") {
		t.Errorf("the parameter tells the model nothing about the length it is asked for: %q", summary.Description)
	}
}

// The history a strategy is handed is the caller's projection, and appending the request
// line to it in place would write past the end of a slice the Compactor still holds — the
// same array the cut-over projects from, at the capacity the store's projection grew to.
// So the instruction goes on a copy, and this is the test that keeps it there.
func TestTheHistoryGivenIsLeftExactlyAsItWasGiven(t *testing.T) {
	for _, method := range Methods() {
		mc, _ := startClient(t, func(f *fakeupstream.Upstream) {
			if method == MethodTool {
				f.Reply = func(fakeupstream.Request) (int, string) {
					return http.StatusOK, summaryCallBody(0, 0)
				}
				return
			}
			f.CannedReply = handoffSummary
		})
		strategy, err := NewStrategy(method, mc)
		if err != nil {
			t.Fatalf("NewStrategy(%s): %v", method, err)
		}

		turns := history("first", "second")
		given := slices.Clone(turns)
		untouched, err := json.Marshal(turns)
		if err != nil {
			t.Fatalf("marshal the history: %v", err)
		}
		if _, err := strategy.Handoff(context.Background(), "conv-9", "", given); err != nil {
			t.Fatalf("%s Handoff: %v", method, err)
		}
		// Compared as bytes, because a message carries tool calls: what the cut-over projects
		// from has to be unchanged in every field, not merely the same length.
		after, err := json.Marshal(given)
		if err != nil {
			t.Fatalf("marshal the history after: %v", err)
		}
		if !bytes.Equal(after, untouched) {
			t.Errorf("%s left the caller's history as\n%s\nwant\n%s", method, after, untouched)
		}
		if len(given) != 2 {
			t.Errorf("%s grew the caller's history to %d messages", method, len(given))
		}
	}
}

// textsOf is a history as the fake reports messages: "role: content" per message.
func textsOf(msgs []transcript.Message) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.Role+": "+m.Content)
	}
	return out
}
