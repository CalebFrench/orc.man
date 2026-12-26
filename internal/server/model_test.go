package server

// What a message does now: it goes to the router and comes back as the other half
// of a turn. These are the endpoint's tests for that — what reached the model,
// what got stored, what was answered, and what a refusal costs. The fake upstream
// in helpers_test.go answers every one of them; nothing here opens a connection
// beyond the loopback httptest opened, and no test needs a router, a key or a
// model that exists.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"orc.man/internal/model"
	"orc.man/internal/store"
	"orc.man/internal/transcript"
)

// The wire shape of a call: the conversation identifies itself with its cache key,
// the reply is asked for whole rather than in pieces, and the model is the one the
// wiring was configured with — or the one the conversation asked for.
func TestTheCallCarriesTheConversationAsItsCacheKey(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)

	ts.mustPost(conv.ID, "first")
	ts.mustPost(conv.ID, "second")

	for i, req := range ts.Upstream.Requests() {
		if req.PromptCacheKey != conv.ID {
			t.Errorf("request %d: prompt_cache_key = %q, want the conversation id %q", i, req.PromptCacheKey, conv.ID)
		}
	}
}

func TestTheCallIsNonStreamingAndNamedToTheConfiguredModel(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)

	ts.mustPost(conv.ID, "hello")

	req := ts.Upstream.LastRequest(t)
	if req.Stream == nil {
		t.Fatal("the request carries no stream field at all: an endpoint that defaults to streaming would start streaming")
	}
	if *req.Stream {
		t.Error("stream = true, want false: this call waits for one whole completion")
	}
	if req.Model != testModel {
		t.Errorf("model = %q, want the configured default %q", req.Model, testModel)
	}
}

// A conversation created with a model is called with that model, and the router's
// answer for it — its length above all — is the one the call is reasoned against.
// An unset one is the configured default, not somebody's favourite.
func TestAConversationNamingAModelIsCalledWithIt(t *testing.T) {
	ts := newTestServer(t)
	ts.Upstream.Models = []fakeModel{
		{ID: testModel, NCtx: testNCtx},
		{ID: "OtherModel-2", NCtx: 2048},
	}
	conv := ts.mustCreate(map[string]any{"model": "OtherModel-2"})

	ts.mustPost(conv.ID, "hello")

	req := ts.Upstream.LastRequest(t)
	if req.Model != "OtherModel-2" {
		t.Errorf("model = %q, want the conversation's own OtherModel-2", req.Model)
	}

	plain := open(t, ts)
	ts.mustPost(plain.ID, "hello again")
	if req := ts.Upstream.LastRequest(t); req.Model != testModel {
		t.Errorf("a conversation with no model asked for %q, want the default %q", req.Model, testModel)
	}
}

// A conversation naming a model the router does not have is refused before any
// prompt is sent, and the refusal names the entry: a typo in a model name looks
// exactly like a router that is down from the outside, and it is not.
func TestAConversationNamingAModelTheRouterDoesNotHaveIsRefused(t *testing.T) {
	ts := newTestServer(t)
	conv := ts.mustCreate(map[string]any{"model": "TypoModel-1"})

	rec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages", map[string]string{"content": "hello"})
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("POST = %d %s, want 502", rec.Code, rec.Body)
	}
	got := upstreamErrorOf(t, rec)
	if !strings.Contains(got.Detail, "TypoModel-1") {
		t.Errorf("detail %q does not name the model entry that is missing", got.Detail)
	}
	if ts.Upstream.Completions() != 0 {
		t.Error("a completion was attempted for a model the router does not carry")
	}
	if entries := ts.entries(conv.ID); len(entries) != 0 {
		t.Errorf("the refused turn left %+v in the log", entries)
	}
}

// A turn that failed on a conversation's own model reports that model. The 502 names
// the conversation, which is what the person can act on; the model name is for
// whoever reads the log, and a line naming the deployment's default for a call that
// never touched it sends them to the wrong model entry.
func TestAFailureOnAnOverriddenModelNamesThatModelInTheLog(t *testing.T) {
	ts := newServed(t, nil)
	ts.Upstream.Models = []fakeModel{
		{ID: testModel, NCtx: testNCtx},
		{ID: "SmallModel-2", NCtx: 1024},
	}
	conv := ts.mustCreate(map[string]any{"model": "SmallModel-2"})

	ts.Upstream.Reply = func(fakeUpstreamRequest) (int, string) {
		return http.StatusInternalServerError, `{"error":{"message":"sampler fell over"}}`
	}

	rec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages", map[string]string{"content": "hello"})
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("POST = %d %s, want 502", rec.Code, rec.Body)
	}
	line := ts.Warns.joined()
	if !strings.Contains(line, "SmallModel-2") {
		t.Errorf("the log does not name the model that was called: %q", line)
	}
	if strings.Contains(line, testModel) {
		t.Errorf("the log names the default model for a call that never used it: %q", line)
	}
}

// The system message is always first: the prompt and the time line when a prompt
// is set, the time line alone when it is not (see model.systemMessage for why the
// time is never withheld). An empty prompt sent as an empty message is a blank line
// the model reads as instructions; the time line is not that line.
func TestTheSystemPromptGoesFirstWhenItIsSet(t *testing.T) {
	ts := newServed(t, func(c *model.Config) { c.SystemPrompt = "Be brief. Never invent a filename." })
	conv := open(t, ts)

	ts.mustPost(conv.ID, "what is in this directory?")

	req := ts.Upstream.LastRequest(t)
	if len(req.Messages) < 2 {
		t.Fatalf("the model got %d messages, want the prompt and the question", len(req.Messages))
	}
	// The system message is the prompt with the Current UTC time line appended
	// once, at the whole minute (the clock is pinned in newServed): the anchor
	// a set_timer duration is measured from, stated by the server once per
	// call rather than left to the model's imagination.
	if req.Messages[0].Role != "system" ||
		req.Messages[0].Content != "Be brief. Never invent a filename.\nCurrent UTC time: 2026-02-11T09:30Z" {
		t.Errorf("message 0 = %s %q, want the system prompt with its UTC time line first",
			req.Messages[0].Role, req.Messages[0].Content)
	}
	if n := strings.Count(req.Messages[0].Content, "Current UTC time:"); n != 1 {
		t.Errorf("the time line appears %d times in the system prompt, want once", n)
	}
	if req.Messages[1].Role != store.RoleUser || req.Messages[1].Content != "what is in this directory?" {
		t.Errorf("message 1 = %s %q, want the question after it", req.Messages[1].Role, req.Messages[1].Content)
	}
}

// No configured prompt does not mean no system message: the Current UTC time
// line goes out alone, because the deployment that ships no prompt is exactly
// the one where "check the kettle in nine minutes" would otherwise be anchored
// to the model's memory of a training date. Stated once, whole minute, from the
// pinned clock — and the question rides behind it.
func TestAnUnsetSystemPromptStillStatesTheTime(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)

	ts.mustPost(conv.ID, "hello")

	req := ts.Upstream.LastRequest(t)
	var system []string
	for _, m := range req.Messages {
		if m.Role == "system" {
			system = append(system, m.Content)
		}
	}
	if len(system) != 1 || system[0] != "Current UTC time: 2026-02-11T09:30Z" {
		t.Errorf("system messages = %q, want exactly the one time line", system)
	}
	if got := req.Texts(); len(got) != 2 || got[1] != "user: hello" {
		t.Errorf("the model got %v, want the time line and the question", got)
	}
}

// The history reaches the model in order, with the message being answered last and
// not yet in the log — so a conversation of three turns is called with five
// messages plus the new one, and the model sees what it said before.
func TestTheTranscriptReachesTheModelInOrder(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)

	ts.Upstream.CannedReply = "one back"
	ts.mustPost(conv.ID, "one")
	ts.Upstream.CannedReply = "two back"
	ts.mustPost(conv.ID, "two")
	ts.Upstream.CannedReply = "three back"
	ts.mustPost(conv.ID, "three")

	req := ts.Upstream.LastRequest(t)
	want := []string{
		"system: Current UTC time: 2026-02-11T09:30Z",
		"user: one",
		"assistant: one back",
		"user: two",
		"assistant: two back",
		"user: three",
	}
	got := req.Texts()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("the model got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// The transcript is the conversation and nothing else. The projection describes
// answered offers as completed tool round-trips, but no instruction about what the
// application will do with an answer belongs in a model call: a model told what
// happens next starts performing it.
func TestNothingInTheRequestSpeaksOfWhatComesNext(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)

	for _, m := range []string{"a", "b", "c"} {
		ts.mustPost(conv.ID, m)
	}

	for i, req := range ts.Upstream.Requests() {
		for j, text := range req.Texts() {
			for _, marker := range []string{"carry_out", "on_answer", "deliver_to", "option_id"} {
				if strings.Contains(text, marker) {
					t.Errorf("request %d message %d mentions %q: %q", i, j, marker, text)
				}
			}
		}
	}
}

// The tools declaration is five functions: ask_user first, then the four timer
// tools — set_timer, set_reminder, cancel_timer, list_timers. ask_user keeps the shape the offer
// takes: a prompt and a list of options each carrying a name and an optional
// detail, and no reply knob — an assistant that can reply directly has no reason to
// offer anything, and a schema that says so is how a model ends up calling a tool
// to say what it could have said. The timer tools carry the bounds their refusals
// name. tool_choice is auto, so the model decides.
//
// The order is asserted because it is the prompt-cache contract: the tools array
// must be byte-identical turn after turn, which fixes the order as much as the
// declarations.
func TestTheToolsDeclarationOffersTheFiveTurnTools(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)

	ts.mustPost(conv.ID, "hello")

	req := ts.Upstream.LastRequest(t)
	if req.ToolChoiceString() != "auto" {
		t.Errorf("tool_choice = %s, want auto", req.ToolChoice)
	}
	if len(req.Tools) == 0 {
		t.Fatal("the request declares no tools at all")
	}

	var tools []struct {
		Type     string `json:"type"`
		Function struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
		} `json:"function"`
	}
	if err := json.Unmarshal(req.Tools, &tools); err != nil {
		t.Fatalf("tools is not a declaration of functions: %v\n%s", err, req.Tools)
	}
	if len(tools) != 5 {
		t.Fatalf("tools declares %d functions, want the offer tool and the four timer tools: %s", len(tools), req.Tools)
	}
	var names []string
	for _, tool := range tools {
		if tool.Type != "function" {
			t.Errorf("a tools entry is type %q, want function: %s", tool.Type, req.Tools)
		}
		names = append(names, tool.Function.Name)
	}
	if strings.Join(names, ",") != "ask_user,set_timer,set_reminder,cancel_timer,list_timers" {
		t.Errorf("tools declare %v, want ask_user, set_timer, set_reminder, cancel_timer, list_timers in that order", names)
	}
	fn := tools[0].Function
	if tools[0].Type != "function" || fn.Name != "ask_user" {
		t.Fatalf("tools[0] = %s %q, want the function ask_user", tools[0].Type, fn.Name)
	}
	if strings.Contains(strings.ToLower(fn.Description), "reply") {
		t.Errorf("ask_user is described with a word about replying: %q", fn.Description)
	}

	decl := decodeSchema(t, fn.Parameters)
	props := schemaProperties(t, decl)
	for _, name := range []string{"prompt", "options"} {
		if _, ok := props[name]; !ok {
			t.Errorf("ask_user parameters have no %q: %s", name, fn.Parameters)
		}
	}
	// The knob that must not exist, checked against the whole declaration rather
	// than the property list, because a reply knob smuggled into a description or
	// a nested schema is the same mistake — and the check now covers the timer
	// tools too, which are no place for one either.
	if strings.Contains(strings.ToLower(string(req.Tools)), "reply") {
		t.Errorf("the tools declaration mentions reply: %s", req.Tools)
	}

	required := schemaStringList(decl, "required")
	if !containsAll(required, "prompt", "options") {
		t.Errorf("required = %v, want prompt and options both asked for", required)
	}

	items := schemaOf(t, props["options"], "items")
	itemProps := schemaProperties(t, items)
	for _, name := range []string{"name", "detail"} {
		if _, ok := itemProps[name]; !ok {
			t.Errorf("an option has no %q: %s", name, props["options"])
		}
	}
	if got := schemaStringList(items, "required"); !containsAll(got, "name") || containsAll(got, "detail") {
		t.Errorf("an option's required = %v, want name only: detail is the optional line", got)
	}
}

// An ask_user call becomes an offer: a choice entry in the log with an id of its
// own, ids minted for every option, and an answer shape that says offer rather
// than entry. The call id the router invented is not among them — the log mints
// call_<offer_id> for the round trip, which is the id the projection will hand
// back on later turns and the only one worth storing.
func TestAnAskUserCallBecomesAnOffer(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)

	ts.Upstream.Reply = func(fakeUpstreamRequest) (int, string) {
		return http.StatusOK, toolCallReply("call_upstream_999", "ask_user",
			`{"prompt":"Which one should I delete?","options":[`+
				`{"name":"the draft","detail":"unfinished since March"},`+
				`{"name":"the backup","detail":"the copy"}]}`)
	}

	rec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages",
		map[string]string{"content": "clean the folder"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST = %d %s, want 201", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "call_upstream_999") {
		t.Errorf("the answer carries the router's own call id: %s", rec.Body)
	}
	var out messageReply
	mustDecode(t, rec, &out)
	if out.Entry != nil {
		t.Fatalf("the reply carries an entry %+v beside the offer", out.Entry)
	}
	if out.Offer == nil {
		t.Fatal("the reply carries no offer")
	}
	offer := *out.Offer

	if offer.Role != store.RoleChoice || offer.Author != store.AuthorApp {
		t.Errorf("offer = %s by %s, want a %s by %s", offer.Role, offer.Author, store.RoleChoice, store.AuthorApp)
	}
	if offer.OfferID == "" || offer.OfferID == offer.ID {
		t.Errorf("offer_id = %q, entry id = %q: the offer needs its own id, and it is not the entry's", offer.OfferID, offer.ID)
	}
	if !offer.Reply {
		t.Error("the offer does not ask for an answer")
	}
	if offer.Prompt != "Which one should I delete?" {
		t.Errorf("prompt = %q, want the model's question", offer.Prompt)
	}
	if len(offer.Options) != 2 {
		t.Fatalf("the offer has %d options, want the two the model listed", len(offer.Options))
	}
	wantNames := []string{"the draft", "the backup"}
	wantDetails := []string{"unfinished since March", "the copy"}
	seen := map[string]bool{}
	for i, o := range offer.Options {
		if o.Name != wantNames[i] {
			t.Errorf("option %d name = %q, want %q", i, o.Name, wantNames[i])
		}
		if o.Detail != wantDetails[i] {
			t.Errorf("option %d detail = %q, want %q", i, o.Detail, wantDetails[i])
		}
		if o.ID == "" {
			t.Errorf("option %d has no id: an answer comes back carrying it", i)
		}
		if seen[o.ID] || o.ID == offer.OfferID || o.ID == offer.ID {
			t.Errorf("option %d has id %q, which is not one of its own", i, o.ID)
		}
		seen[o.ID] = true
	}
	if out.LastPromptTokens != testPromptTokens {
		t.Errorf("last_prompt_tokens = %d, want %d", out.LastPromptTokens, testPromptTokens)
	}

	// Nothing of the upstream's call id reached the log either.
	if body := ts.request(http.MethodGet, "/v1/conversations/"+conv.ID, nil).Body.String(); strings.Contains(body, "call_upstream_999") {
		t.Errorf("the transcript carries the router's call id: %s", body)
	}

	// The log holds the message and the offer, and the conversation knows the
	// offer is the one waiting on.
	entries := ts.entries(conv.ID)
	if len(entries) != 2 {
		t.Fatalf("the log holds %d entries, want the message and the offer", len(entries))
	}
	stored := entries[1]
	if stored.Role != store.RoleChoice || stored.OfferID != offer.OfferID {
		t.Errorf("entry 1 = %s offer_id %q, want the stored offer %q", stored.Role, stored.OfferID, offer.OfferID)
	}
	if stored.Seq != 1 {
		t.Errorf("the offer has seq %d, want it right after the message", stored.Seq)
	}
	if m := ts.meta(conv.ID); m.LiveOffer != offer.OfferID {
		t.Errorf("live_offer = %q, want the offer the model just made", m.LiveOffer)
	}

	// And once the offer is answered, the round trip is projected under the id this
	// application minted for it. This is the convention the log and the projection
	// have to agree on: the pair is call_<offer_id>, and the id the upstream
	// invented for its own call is not in it — which is why storing that one would
	// only be a second name for something the log already names.
	if _, err := ts.Store.Append(conv.ID, store.Entry{
		Role:     store.RoleUser,
		Author:   store.AuthorApp,
		AnswerTo: offer.OfferID,
		OptionID: offer.Options[0].ID,
		Content:  offer.Options[0].Name,
	}); err != nil {
		t.Fatalf("append the answer to the offer: %v", err)
	}
	messages, err := transcript.Project(ts.entries(conv.ID))
	if err != nil {
		t.Fatalf("Project: %v", err)
	}
	var ids []string
	for _, msg := range messages {
		for _, c := range msg.ToolCalls {
			ids = append(ids, c.ID)
		}
	}
	if len(ids) == 0 || ids[0] != "call_"+offer.OfferID {
		t.Errorf("the projected tool calls are %v, want the first of them call_%s", ids, offer.OfferID)
	}
	for _, id := range ids {
		if id == "call_upstream_999" {
			t.Errorf("the projection is answering the router's own call id: %v", ids)
		}
	}
}

// A tool call the application cannot turn into a choice is not an error and is not
// dropped. What the model said is stored as an ordinary assistant turn and the
// conversation id goes to the log, so the turn is readable and the oddity is
// findable. Every shape of it is the same decision: arguments that are not JSON,
// a question with no text, a question with no buttons, and a function nobody
// declared.
func TestAToolCallThatIsNotAWorkableAskUserIsStoredAsText(t *testing.T) {
	for _, tc := range []struct {
		name  string
		body  string
		want  string
		logIn string
	}{
		{
			name:  "arguments that are not JSON",
			body:  toolCallReply("call_1", "ask_user", `{"prompt": `),
			want:  `{"prompt": `,
			logIn: "ask_user refused",
		},
		{
			name:  "a question with no text",
			body:  toolCallReply("call_1", "ask_user", `{"prompt":"","options":[{"name":"left"},{"name":"right"}]}`),
			want:  `{"prompt":"","options":[{"name":"left"},{"name":"right"}]}`,
			logIn: "ask_user refused",
		},
		{
			name:  "a question with no options",
			body:  toolCallReply("call_1", "ask_user", `{"prompt":"Which one?","options":[]}`),
			want:  `{"prompt":"Which one?","options":[]}`,
			logIn: "ask_user refused",
		},
		{
			name:  "a question with no options field at all",
			body:  toolCallReply("call_1", "ask_user", `{"prompt":"Which one?"}`),
			want:  `{"prompt":"Which one?"}`,
			logIn: "ask_user refused",
		},
		{
			name:  "a function nobody declared",
			body:  toolCallReply("call_1", "delete_everything", `{"yes":true}`),
			want:  `{"yes":true}`,
			logIn: "which is not a tool this application offers",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := newTestServer(t)
			conv := open(t, ts)
			ts.Upstream.Reply = func(fakeUpstreamRequest) (int, string) { return http.StatusOK, tc.body }

			out := ts.mustPost(conv.ID, "do something")
			if out.Offer != nil {
				t.Fatalf("the reply is an offer %+v, want an entry holding what the model said", out.Offer)
			}
			if out.Entry == nil {
				t.Fatal("the reply carries no entry")
			}
			if out.Entry.Role != store.RoleAssistant {
				t.Errorf("role = %q, want %q", out.Entry.Role, store.RoleAssistant)
			}
			if out.Entry.Content != tc.want {
				t.Errorf("content = %q, want the raw call kept: %q", out.Entry.Content, tc.want)
			}

			entries := ts.entries(conv.ID)
			if len(entries) != 2 {
				t.Fatalf("the log holds %d entries, want the message and the text", len(entries))
			}
			if entries[1].OfferID != "" || len(entries[1].Options) != 0 {
				t.Errorf("the stored entry carries offer fields %+v, want plain text", entries[1])
			}
			if m := ts.meta(conv.ID); m.LiveOffer != "" {
				t.Errorf("live_offer = %q, want nothing to answer", m.LiveOffer)
			}

			warned := ts.Warns.joined()
			if !strings.Contains(warned, tc.logIn) || !strings.Contains(warned, conv.ID) {
				t.Errorf("the log says %q, want %q named against conversation %s", warned, tc.logIn, conv.ID)
			}
		})
	}
}

// What the model said beside a call that is kept as text is the turn. Dropping it
// to store the arguments instead would lose the sentence and keep the JSON.
func TestTextBesideAnUnworkableCallIsWhatGetsStored(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)
	ts.Upstream.Reply = func(fakeUpstreamRequest) (int, string) {
		return http.StatusOK, completionBody(
			`{"role":"assistant","content":"I cannot choose for you.","tool_calls":[{"id":"call_1",`+
				`"type":"function","function":{"name":"ask_user","arguments":"{}"}}]}`, "tool_calls", 0)
	}

	out := ts.mustPost(conv.ID, "which one?")
	if out.Entry == nil || out.Entry.Content != "I cannot choose for you." {
		t.Fatalf("reply = %+v, want the sentence the model said", out.Entry)
	}
}

// Every response's usage is stored on the conversation and answered with it. It
// replaces the previous figure: the number describes the call that just happened,
// and a sum of a conversation's calls is a different quantity that nobody asked
// for.
func TestPromptTokensAreStoredReplacedAndAnswered(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)

	ts.Upstream.PromptTokens = 101
	first := ts.mustPost(conv.ID, "one")
	if first.LastPromptTokens != 101 {
		t.Errorf("first reply says %d, want the 101 the router reported", first.LastPromptTokens)
	}
	if m := ts.meta(conv.ID); m.LastPromptTokens != 101 {
		t.Errorf("meta last_prompt_tokens = %d, want 101", m.LastPromptTokens)
	}

	// A longer conversation measures more tokens. The stored figure is the new
	// one, not 101 + 4024.
	ts.Upstream.PromptTokens = 4024
	second := ts.mustPost(conv.ID, "two")
	if second.LastPromptTokens != 4024 {
		t.Errorf("second reply says %d, want 4024", second.LastPromptTokens)
	}
	if m := ts.meta(conv.ID); m.LastPromptTokens != 4024 {
		t.Errorf("meta last_prompt_tokens = %d, want 4024 replacing the earlier figure", m.LastPromptTokens)
	}

	// And the figure is in the answer even when it is nothing: a router that
	// reported no usage is a fact worth seeing, not a key to omit.
	ts.Upstream.PromptTokens = 0
	ts.Upstream.Reply = func(fakeUpstreamRequest) (int, string) {
		return http.StatusOK, `{"id":"chatcmpl-fake","object":"chat.completion","model":"` + testModel + `",` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":"quiet"},"finish_reason":"stop"}]}`
	}
	rec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages", map[string]string{"content": "three"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST = %d %s, want 201", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `"last_prompt_tokens":0`) {
		t.Errorf("response %s omits the token count instead of saying it was zero", rec.Body)
	}
	var out messageReply
	mustDecode(t, rec, &out)
	if out.LastPromptTokens != 0 {
		t.Errorf("last_prompt_tokens = %d, want 0", out.LastPromptTokens)
	}
}

// A refusal naming a context length is the one failure with a next step, so it has
// to be told apart from every other refusal: a typed error the caller can test,
// and a body marked as one. Nothing is appended, and the conversation stays the
// length it was — shortening it is not this endpoint's decision.
func TestAContextOverflowIsMarkedAsOne(t *testing.T) {
	for _, body := range []string{
		`{"error":{"message":"the prompt is 31000 tokens, which exceeds the available context size of 4096 tokens"}}`,
		`{"error":{"message":"context_length_exceeded","code":"context_length_exceeded"}}`,
		`{"error":{"message":"llama.cpp: server_context_full"}}`,
		`plain text: this model's maximum context length is 4096 tokens`,
	} {
		ts := newTestServer(t)
		conv := open(t, ts)
		ts.mustPost(conv.ID, "an earlier turn")
		ts.Warns.reset()

		ts.Upstream.Reply = func(fakeUpstreamRequest) (int, string) {
			return http.StatusBadRequest, body
		}
		before := ts.Upstream.Completions()

		rec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages", map[string]string{"content": "and a very long one"})
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("POST = %d %s, want 502", rec.Code, rec.Body)
		}
		got := upstreamErrorOf(t, rec)
		if !strings.Contains(got.Error, conv.ID) {
			t.Errorf("error %q does not name the conversation", got.Error)
		}
		if !got.Overflow {
			t.Errorf("body %s is not marked context_overflow", rec.Body)
		}
		if got.Detail == "" {
			t.Error("the router's own words did not reach the detail")
		}

		if len(ts.entries(conv.ID)) != 2 {
			t.Errorf("the log grew after a refusal: %+v", ts.entries(conv.ID))
		}
		if m := ts.meta(conv.ID); m.LastPromptTokens != testPromptTokens {
			t.Errorf("meta last_prompt_tokens = %d, want the earlier call's figure left alone", m.LastPromptTokens)
		}
		if ts.Upstream.Completions() != before+1 {
			t.Errorf("the refused call was retried %d times over, want one attempt", ts.Upstream.Completions()-before)
		}
	}
}

// Every other refusal — a policy decline, a bad key, a model name the router does
// not have, a body it would not take, a rate limit, a crash — is one answer here:
// 502, the conversation named, the router's words passed through. Which of them it
// was changes what a person should do and is their decision to make, not this
// server's guess.
func TestAnUpstreamRefusalBecomesA502NamingTheConversation(t *testing.T) {
	for _, tc := range []struct {
		status     int
		body, want string
	}{
		{http.StatusBadRequest, `{"error":{"message":"content policy: the request was declined"}}`, "content policy"},
		{http.StatusUnauthorized, `{"error":{"message":"invalid or missing API key"}}`, "invalid or missing API key"},
		{http.StatusForbidden, `{"error":{"message":"this key may not use that model"}}`, "may not use that model"},
		{http.StatusNotFound, `{"error":{"message":"model "` + testModel + `" is not loaded"}}`, "is not loaded"},
		{http.StatusRequestEntityTooLarge, `{"error":{"message":"request body too large"}}`, "request body too large"},
		{http.StatusTooManyRequests, `{"error":{"message":"rate limit exceeded, retry in 30s"}}`, "rate limit exceeded"},
		// Load, not length. The sentence a bare "too many tokens" marker used to
		// catch, and the one a false context_overflow mark here would turn into a
		// compaction caused by a busy router.
		{http.StatusTooManyRequests, `{"error":{"message":"Rate limit reached: too many tokens per minute. Try again in 12 seconds."}}`, "too many tokens per minute"},
		{http.StatusInternalServerError, `<html><body>500 Internal Server Error</body></html>`, "Internal Server Error"},
		{http.StatusServiceUnavailable, ``, "the router gave no reason"},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			ts := newTestServer(t)
			conv := open(t, ts)

			ts.Upstream.Reply = func(fakeUpstreamRequest) (int, string) { return tc.status, tc.body }

			rec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages", map[string]string{"content": "hello"})
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("POST = %d %s, want 502", rec.Code, rec.Body)
			}
			got := upstreamErrorOf(t, rec)
			if !strings.Contains(got.Error, conv.ID) {
				t.Errorf("error %q does not name the conversation %s", got.Error, conv.ID)
			}
			if !strings.Contains(got.Detail, tc.want) {
				t.Errorf("detail %q does not carry the router's words %q", got.Detail, tc.want)
			}
			if got.Overflow {
				t.Errorf("body %s is marked context_overflow, which it is not", rec.Body)
			}
			if len(ts.entries(conv.ID)) != 0 {
				t.Errorf("the log holds %+v after a refusal, want nothing appended — not even the message", ts.entries(conv.ID))
			}
			if m := ts.meta(conv.ID); m.LastPromptTokens != 0 {
				t.Errorf("meta last_prompt_tokens = %d, want the conversation untouched", m.LastPromptTokens)
			}
			if warned := ts.Warns.joined(); !strings.Contains(warned, conv.ID) {
				t.Errorf("the failure never reached the log: %q", warned)
			}
		})
	}
}

// The timeout is honoured, and a call that gives up is the same kind of failure as
// a refusal — except that nobody is waiting on a router that is not answering. A
// person who set model.timeout to 2s should not be waiting on a socket.
func TestTheTimeoutIsHonouredAndAnsweredAsAFailedCall(t *testing.T) {
	ts := newServed(t, func(c *model.Config) { c.Timeout = 200 * time.Millisecond })
	conv := open(t, ts)

	ts.Upstream.Reply = func(fakeUpstreamRequest) (int, string) {
		time.Sleep(2 * time.Second)
		return http.StatusOK, `{"choices":[]}`
	}

	start := time.Now()
	rec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages", map[string]string{"content": "hello"})
	waited := time.Since(start)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("POST = %d %s, want 502", rec.Code, rec.Body)
	}
	if waited > 1*time.Second {
		t.Errorf("the call took %v with a 200ms timeout, want it given up on", waited)
	}
	got := upstreamErrorOf(t, rec)
	if !strings.Contains(got.Error, conv.ID) {
		t.Errorf("error %q does not name the conversation", got.Error)
	}
	if !strings.Contains(got.Detail, "200ms") {
		t.Errorf("detail %q does not say the wait ran out at 200ms", got.Detail)
	}
	if len(ts.entries(conv.ID)) != 0 {
		t.Errorf("a timed-out turn left %+v in the log", ts.entries(conv.ID))
	}
}

// A caller who hangs up is honoured too: the model call goes with them rather than
// running to completion for nobody. The fake never answers, so the only thing that
// can end this turn is the caller going away — and nothing is stored when it does.
func TestACallerWhoHangsUpStopsTheModelCall(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)

	inFlight := make(chan struct{})
	hang := make(chan struct{})
	defer close(hang)
	ts.Upstream.Reply = func(fakeUpstreamRequest) (int, string) {
		close(inFlight)
		<-hang
		return http.StatusOK, `{"choices":[]}`
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages",
			strings.NewReader(`{"content":"hello"}`))
		req.Header.Set("X-Requested-With", "fetch") // the page's header; this request is the page
		req = req.WithContext(ctx)
		rec := httptest.NewRecorder()
		ts.handler.ServeHTTP(rec, req)
		done <- rec.Code
	}()

	select {
	case <-inFlight:
	case <-time.After(5 * time.Second):
		t.Fatal("the model call never reached the fake upstream")
	}

	cancel()
	select {
	case code := <-done:
		if code == http.StatusCreated {
			t.Errorf("a caller who hung up was still answered 201, want a failure: nothing happened for them")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the handler is still waiting on a router after its caller went away")
	}

	if entries := ts.entries(conv.ID); len(entries) != 0 {
		t.Errorf("a turn nobody waited for left %+v in the log", entries)
	}
}

// A conversation a refusal touched is the conversation it was: the same entries,
// the same length, the same token figure. Retrying it is an ordinary next message.
func TestAFailedTurnLeavesTheConversationExactlyAsItWas(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)
	ts.mustPost(conv.ID, "a turn that worked")
	before := ts.entries(conv.ID)

	ts.Upstream.Reply = func(fakeUpstreamRequest) (int, string) {
		return http.StatusBadGateway, `{"error":{"message":"upstream exploded"}}`
	}
	rec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages", map[string]string{"content": "the one that did not"})
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("POST = %d %s, want 502", rec.Code, rec.Body)
	}

	after := ts.entries(conv.ID)
	if len(after) != len(before) {
		t.Fatalf("the log grew to %d entries, want the %d it had", len(after), len(before))
	}
	for i := range before {
		if after[i].ID != before[i].ID || after[i].Content != before[i].Content {
			t.Errorf("entry %d changed: %+v became %+v", i, before[i], after[i])
		}
	}

	// And the conversation still works afterwards.
	ts.Upstream.Reply = nil
	out := ts.mustPost(conv.ID, "retry")
	if out.Entry == nil || out.Entry.Content != "the model said hello" {
		t.Fatalf("after a failure the reply is %+v, want an ordinary turn", out.Entry)
	}
}

// The router says what pinned the conversation's cache, once per conversation:
// enough to see whether prompt_cache_key is doing anything, not one line per turn
// in a conversation of hundreds.
func TestTheSessionSourceIsLoggedOncePerConversation(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)

	ts.mustPost(conv.ID, "one")
	lines := ts.Logs.all()
	if len(lines) != 1 {
		t.Fatalf("the session was reported %d times, want once: %v", len(lines), lines)
	}
	if !strings.Contains(lines[0], conv.ID) || !strings.Contains(lines[0], "body:prompt_cache_key") {
		t.Errorf("session line %q does not name the conversation and what pinned it", lines[0])
	}

	ts.mustPost(conv.ID, "two")
	ts.mustPost(conv.ID, "three")
	if got := ts.Logs.all(); len(got) != 1 {
		t.Errorf("after three turns the session was reported %d times, want once: %v", len(got), got)
	}
	if got := ts.Warns.all(); len(got) != 0 {
		t.Errorf("the session line came out of the server's warnings: %v", got)
	}

	// A second conversation is a second cache key, so it gets its own line.
	other := open(t, ts)
	ts.mustPost(other.ID, "one")
	found := false
	for _, line := range ts.Logs.all() {
		if strings.Contains(line, other.ID) {
			found = true
		}
	}
	if !found {
		t.Errorf("the second conversation was never reported: %v", ts.Logs.all())
	}
}

// A router that answers without a source header is ignoring the cache key, which
// from the outside looks like a conversation that works and gets slowly more
// expensive. That is the case the line exists for.
func TestARouterThatGivesNoSessionSourceSaysSoOnce(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)
	ts.Upstream.OmitSessionHeaders = true

	ts.mustPost(conv.ID, "one")
	ts.mustPost(conv.ID, "two")

	lines := ts.Logs.all()
	if len(lines) != 1 {
		t.Fatalf("the missing source was reported %d times, want once: %v", len(lines), lines)
	}
	if !strings.Contains(lines[0], conv.ID) || !strings.Contains(lines[0], "X-Local-Router-Session-Source") {
		t.Errorf("line %q does not name the conversation and the header that was missing", lines[0])
	}
}

// The key is optional, and where it goes is exact: the bearer form of it rides on
// every call to the router's own API root, the model list included, because the
// list belongs to the same router and one that protects it answers a bare request
// with a 401. Where it must not go is anywhere a person or a log reads.
func TestTheAPIKeyRidesEveryRouterCallAndSaysNothingElsewhere(t *testing.T) {
	const key = "sk-test-key-not-a-real-one"

	ts := newServed(t, func(c *model.Config) { c.APIKey = key })
	conv := open(t, ts)

	ts.mustPost(conv.ID, "hello")

	req := ts.Upstream.LastRequest(t)
	if req.Auth != "Bearer "+key {
		t.Errorf("the completion carried Authorization %q, want the bearer form of the configured key", req.Auth)
	}
	if ts.Upstream.ModelAuth() != "Bearer "+key {
		t.Errorf("the model list carried Authorization %q, want the same bearer form", ts.Upstream.ModelAuth())
	}

	// And nothing said it. The response body, the warnings and the session line
	// are everything this path writes.
	if body := ts.request(http.MethodGet, "/v1/conversations/"+conv.ID, nil).Body.String(); strings.Contains(body, key) {
		t.Errorf("the transcript carries the key: %s", body)
	}
	for _, w := range append(ts.Warns.all(), ts.Logs.all()...) {
		if strings.Contains(w, key) {
			t.Errorf("a log line carries the key: %q", w)
		}
	}
}

func TestNoConfiguredKeyMeansNoAuthorizationHeader(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)

	ts.mustPost(conv.ID, "hello")

	if req := ts.Upstream.LastRequest(t); req.Auth != "" {
		t.Errorf("the completion carried Authorization %q, want no header at all when router.api_key is empty", req.Auth)
	}
	if auth := ts.Upstream.ModelAuth(); auth != "" {
		t.Errorf("the model list carried Authorization %q, want no header", auth)
	}
}

// The length the conversation is measured against is read for the model about to be
// called, on the way to that call — not once when the server booted. A conversation
// that names a different model from the default gets that model's number, and a
// router that reloads a model with a new n_ctx is reflected in the next turn.
func TestEveryCallReadsTheLengthOfTheModelItIsAboutToCall(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)

	ts.mustPost(conv.ID, "one")
	if got := ts.Upstream.ModelCalls(); got != 1 {
		t.Errorf("the model list was read %d times for one message, want the once that budgets it", got)
	}

	ts.mustPost(conv.ID, "two")
	if got := ts.Upstream.ModelCalls(); got != 2 {
		t.Errorf("the model list has been read %d times for two messages, want once per call", got)
	}
	if got := ts.Upstream.Completions(); got != 2 {
		t.Errorf("%d completions were attempted, want two", got)
	}
}

// A router that echoes the key back in its own error must not have it written into
// a log line or a response body on the way past. The redaction sits in the client,
// so the whole path is what is tested: the 502 body, and the line about it.
func TestAKeyTheRouterEchoesBackIsNotRepeated(t *testing.T) {
	const key = "sk-super-secret-value"

	ts := newServed(t, func(c *model.Config) { c.APIKey = key })
	conv := open(t, ts)

	ts.Upstream.Reply = func(fakeUpstreamRequest) (int, string) {
		return http.StatusUnauthorized, `{"error":{"message":"invalid API key: ` + key + `"}}`
	}

	rec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages", map[string]string{"content": "hello"})
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("POST = %d %s, want 502", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), key) {
		t.Errorf("the answer repeats the key: %s", rec.Body)
	}
	got := upstreamErrorOf(t, rec)
	if !strings.Contains(got.Detail, "invalid API key") {
		t.Errorf("detail %q lost the router's reason along with the key", got.Detail)
	}
	for _, w := range append(ts.Warns.all(), ts.Logs.all()...) {
		if strings.Contains(w, key) {
			t.Errorf("a log line repeats the key: %q", w)
		}
	}
}

// model.max_context_tokens is a working window, not an override: passing it makes a
// line on the log naming both numbers and the ticket that shortens the conversation.
// Nothing here shortens anything, and a conversation with no window set says
// nothing at all.
func TestAWorkingWindowPassedIsPutOnTheLog(t *testing.T) {
	ts := newServed(t, func(c *model.Config) { c.MaxContextTokens = 8 })
	conv := open(t, ts)

	ts.Upstream.PromptTokens = 11
	ts.mustPost(conv.ID, "hello")

	lines := ts.Warns.all()
	if len(lines) != 1 {
		t.Fatalf("the window was reported %d times, want once: %v", len(lines), lines)
	}
	for _, want := range []string{conv.ID, "11", "8", "conversation-compaction-e421c72c"} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("the line %q does not mention %s", lines[0], want)
		}
	}
	// The turn still happened: an over-window conversation is a conversation with
	// a future problem, not a failed request.
	if len(ts.entries(conv.ID)) != 2 {
		t.Errorf("the turn was not stored: %+v", ts.entries(conv.ID))
	}
}

// A window wider than the model is not an override of it. The router's n_ctx is
// the length the model was loaded with; a config asking for more cannot make the
// model hold more, so the smaller of the two is the window and the smaller is what
// a warning names.
func TestAWindowWiderThanTheModelIsNotAnOverride(t *testing.T) {
	ts := newServed(t, func(c *model.Config) { c.MaxContextTokens = 10 * testNCtx })
	conv := open(t, ts)

	ts.Upstream.PromptTokens = testNCtx - 1
	ts.mustPost(conv.ID, "hello")
	if lines := ts.Warns.all(); len(lines) != 0 {
		t.Errorf("a prompt inside the model's own %d warned %v", testNCtx, lines)
	}

	ts.Upstream.PromptTokens = testNCtx + 1
	ts.mustPost(conv.ID, "one more")

	lines := ts.Warns.all()
	if len(lines) != 1 {
		t.Fatalf("a prompt past n_ctx warned %v, want one line", lines)
	}
	if !strings.Contains(lines[0], strconv.Itoa(testNCtx)) {
		t.Errorf("the line %q does not name the model's own length %d", lines[0], testNCtx)
	}
	if strings.Contains(lines[0], strconv.Itoa(10*testNCtx)) {
		t.Errorf("the line %q names the configured window as though it were the limit", lines[0])
	}
}

// A conversation whose whole n_ctx is the window says nothing until the prompt
// passes n_ctx itself, which is the same rule with the router's number in it.
func TestAWindowOfTheRouterOwnLength(t *testing.T) {
	ts := newTestServer(t)
	conv := open(t, ts)

	ts.Upstream.PromptTokens = testNCtx - 1
	ts.mustPost(conv.ID, "hello")
	if lines := ts.Warns.all(); len(lines) != 0 {
		t.Errorf("a prompt inside n_ctx %d warned %v", testNCtx, lines)
	}

	ts.Upstream.PromptTokens = testNCtx + 1
	ts.mustPost(conv.ID, "one more")
	lines := ts.Warns.all()
	if len(lines) != 1 {
		t.Fatalf("a prompt past n_ctx warned %v, want one line", lines)
	}
	if !strings.Contains(lines[0], strconv.Itoa(testNCtx)) {
		t.Errorf("the line %q does not name the model's own length %d", lines[0], testNCtx)
	}
}

// A server built without the thing that answers is a wiring mistake, and it says
// so to the log rather than pretending the person's message was fine.
func TestAMessageWithoutAnyModelWiringIsRefused(t *testing.T) {
	st := store.New(t.TempDir())
	srv := New(st, nil)
	warns := &warnings{}
	srv.Warn = warns.logf
	mux := http.NewServeMux()
	srv.Register(mux)
	ts := &testServer{t: t, Store: st, Warns: warns, handler: mux}

	conv := ts.mustCreate(nil)
	rec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/messages", map[string]string{"content": "hello"})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("POST = %d %s, want 500: this server cannot answer, and finding that out is not the person's job",
			rec.Code, rec.Body)
	}
	if entries, err := st.Read(conv.ID); err != nil || len(entries) != 0 {
		t.Errorf("the message was stored although nothing could answer it: %+v (%v)", entries, err)
	}
	if !strings.Contains(warns.joined(), conv.ID) {
		t.Errorf("the wiring mistake was not put on the log against conversation %s: %q", conv.ID, warns.joined())
	}
}

// Errors from the model package are typed and their identity survives the HTTP
// layer's needs: this test pins the two the endpoint branches on, so a client that
// stopped wrapping them fails somewhere other than a front end.
func TestTheModelErrorsAreWhatTheEndpointBranchesOn(t *testing.T) {
	overflow := &model.UpstreamError{Kind: model.ErrContextOverflow, Detail: "over"}
	if !errors.Is(overflow, model.ErrContextOverflow) || !errors.Is(overflow, model.ErrUpstream) {
		t.Errorf("a marked overflow %v is not both an overflow and an upstream failure", overflow)
	}
	plain := &model.UpstreamError{Detail: "nope"}
	if errors.Is(plain, model.ErrContextOverflow) {
		t.Error("an ordinary upstream failure reads as an overflow")
	}
	if !errors.Is(&model.UpstreamError{Kind: model.ErrUnknownModel}, model.ErrUnknownModel) {
		t.Error("an unknown model does not report itself as one")
	}
	if !errors.Is(&model.UpstreamError{Kind: model.ErrNoContextLength}, model.ErrNoContextLength) {
		t.Error("a model entry with no n_ctx does not report itself as one")
	}
}

// decodeSchema reads a JSON Schema object enough to ask about its keys.
func decodeSchema(t *testing.T, raw json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	var out map[string]json.RawMessage
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("parameters are not a JSON object: %v\n%s", err, raw)
	}
	if got := string(out["type"]); got != `"object"` {
		t.Errorf("parameters type = %s, want \"object\"", got)
	}
	return out
}

// schemaProperties is the properties map of a schema object.
func schemaProperties(t *testing.T, schema map[string]json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	var props map[string]json.RawMessage
	if err := json.Unmarshal(schema["properties"], &props); err != nil {
		t.Fatalf("no properties object in %v: %v", schema, err)
	}
	return props
}

// schemaOf digs one named subschema out, e.g. the items of an array.
func schemaOf(t *testing.T, raw json.RawMessage, key string) map[string]json.RawMessage {
	t.Helper()
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("%s is not an object: %v\n%s", key, err, raw)
	}
	var sub map[string]json.RawMessage
	if err := json.Unmarshal(obj[key], &sub); err != nil {
		t.Fatalf("%s has no %q object: %v\n%s", key, key, err, obj[key])
	}
	return sub
}

// schemaStringList reads a string array field of a schema object, e.g. required.
func schemaStringList(schema map[string]json.RawMessage, key string) []string {
	var out []string
	json.Unmarshal(schema[key], &out)
	return out
}

// containsAll reports whether every needle appears in the list.
func containsAll(haystack []string, needles ...string) bool {
	for _, n := range needles {
		found := false
		for _, h := range haystack {
			if h == n {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
