//go:build routercheck

// The live half of compaction: which `tool_choice` forms a running router actually
// honours, and what a handoff written by a real model comes back looking like.
//
// The offline suite in this package asserts what this application *sends* — one function
// named `compact`, `tool_choice` pinned to that function in the named object form
// ({"type":"function","function":{"name":"compact"}}), and, for the other method, neither
// key present at all. What it cannot assert is what a router does with those bytes. A
// forced choice a backend ignores is not a crash: the model answers in prose, this package
// refuses the reply as "no handoff", and a deployment finds out about its
// compaction.method on the first conversation that ran out of room. That is a fact about
// the router, so it is checked here, against one.
//
// Two requests, both asking for the same handoff of the same short history:
//
//   - the `tool` method's forced call. This is what `compaction.method` defaults to, so
//     the check fails when the router does not honour the named object form — and says to
//     record that and to run `compaction.method: text` meanwhile. A default that holds only
//     on some backends is worth knowing about; deleting the method is not what one router's
//     preference calls for.
//   - the `text` method's plain request, with no tools offered at all. It is the fallback,
//     and against a router that does honour the forced form it is the comparison: the same
//     history and the same words, with the shape of the answer left to the model.
//
// What this is not: a judgement of how good any model's summaries are. It reports the
// figures and the labels it saw and leaves the reading of them to whoever runs it.
//
// The environment is check.sh's — the same variables, none of them written into this file —
// and `go test ./...` never compiles this file at all, so nothing offline reaches out.
//
//	ORCMAN_CHECK_BASE_URL=http://router.example:8080/v1 ./check.sh
package compact

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"orc.man/internal/config"
	"orc.man/internal/model"
	"orc.man/internal/transcript"
)

// The environment this check reads, named once so the address stays out of the rest.
const (
	checkBaseURL = "ORCMAN_CHECK_BASE_URL"
	checkKey     = "ORCMAN_CHECK_KEY"
	checkModel   = "ORCMAN_CHECK_MODEL"
	checkTimeout = "ORCMAN_CHECK_TIMEOUT"
)

// checkClient is a real client over the router the environment names, and the model both
// requests are made for. The strategies under test are the production ones, reached the way
// `serve` reaches them — through NewStrategy — so what this checks is the path a deployment
// runs and not a copy of the request written for the check.
func checkClient(t *testing.T) (*model.Client, string) {
	t.Helper()

	base := os.Getenv(checkBaseURL)
	if base == "" {
		t.Skipf("no router to check: set %s to the router's OpenAI-compatible root, e.g. http://router.example:8080/v1",
			checkBaseURL)
	}

	modelName := os.Getenv(checkModel)
	if modelName == "" {
		modelName = config.Default().Model.Default
	}
	timeout := 5 * time.Minute
	if v := os.Getenv(checkTimeout); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			t.Fatalf("%s=%q is not a timeout: %v", checkTimeout, v, err)
		}
		timeout = d
	}

	c, err := model.New(model.Config{
		BaseURL: base,
		Model:   modelName,
		APIKey:  os.Getenv(checkKey),
		Timeout: timeout,
	})
	if err != nil {
		t.Fatalf("wiring the client over %s: %v", base, err)
	}
	return c, modelName
}

// checkHistory is the conversation both methods are asked to summarise: short enough to
// cost almost nothing, specific enough that a handoff has facts to carry — an id, a path, a
// decision and an open question, which is what the four labels ask for.
func checkHistory() []transcript.Message {
	return []transcript.Message{
		{Role: "user", Content: "We are shipping the retry logic in run 7c4eacc0. Merge it once the fixture passes."},
		{Role: "assistant", Content: "The fixture in internal/store/hygiene_test.go needed the missing newline. " +
			"It passes now, so run 7c4eacc0 is ready to merge into main."},
		{Role: "user", Content: "Hold the merge: I have not decided whether the config key is retry.max_attempts " +
			"or attempts.max. Write the reader first and leave the key open."},
		{Role: "assistant", Content: "Reader written in internal/config, key left as a placeholder. " +
			"Nothing merged, waiting on the name."},
	}
}

// handoffLabels are the four the instruction asks for, in the order it asks for them. They
// are reported rather than insisted on: a model that answers the four questions in its own
// words has still written a usable handoff, and which models keep the labels is information
// about the model, not a defect in this application.
var handoffLabels = []string{"doing:", "done:", "in the middle of:", "open questions:"}

// reportHandoff says what came back in the terms the record is kept in: the length the
// router charged for the handoff, against a rough count of the text it actually wrote.
//
// That pair is the reasoning-token caveat made visible. usage.completion_tokens counts what
// the call wrote, and a model that reasons before answering has written tokens nobody stored
// — so a reported figure far above the estimate says the router counts those in, and that
// figure is what compaction.handoff_tokens stores and what the 500-token warning is measured
// against (see Handoff.Tokens). Reported, not asserted: how far apart the two are belongs to
// the deployment's model, and only a reader can say whether it matters.
func reportHandoff(t *testing.T, method string, h Handoff) {
	t.Helper()

	// About four characters to a token is rough in every direction, which is enough to see a
	// factor of two and not enough to argue about at the edges.
	rough := len([]rune(h.Text)) / 4
	t.Logf("%s: handoff of %d characters (about %d tokens by count), usage says %d prompt and %d completion tokens "+
		"— a completion figure far above the estimate means the router counts tokens that are not in the stored text, "+
		"which is the number compaction.handoff_tokens records",
		method, len([]rune(h.Text)), rough, h.PromptTokens, h.Tokens)

	missing := []string{}
	for _, label := range handoffLabels {
		if !strings.Contains(strings.ToLower(h.Text), label) {
			missing = append(missing, label)
		}
	}
	if len(missing) > 0 {
		t.Logf("%s: the handoff carries none of %s — the shape was asked for and not kept", method, missing)
	}
}

// TestTheRouterHonoursTheForcedCompactChoice asks the live router the one question the
// default rests on: does it take a `tool_choice` naming one function and answer with that
// call? A router that answers in prose instead is one this application can still compact —
// with `compaction.method: text` — and the finding belongs in the README, which is where the
// claim about the default is kept.
func TestTheRouterHonoursTheForcedCompactChoice(t *testing.T) {
	c, modelName := checkClient(t)

	strategy, err := NewStrategy(MethodTool, c)
	if err != nil {
		t.Fatalf("NewStrategy(%q): %v", MethodTool, err)
	}

	// A conversation id of its own, so the router's cache slot for it is this check's alone.
	conv := "routercheck-compact-tool-" + time.Now().UTC().Format("150405")
	h, err := strategy.Handoff(context.Background(), conv, modelName, checkHistory())
	if err != nil {
		if errors.Is(err, ErrNoHandoff) {
			t.Fatalf("the router did not honour the forced compact call, so %q is not this router's method: %v\n"+
				"Record that against model %s and run compaction.method: %s until it does. The method stays: "+
				"another backend may honour it and this one may learn to.", MethodTool, err, modelName, MethodText)
		}
		t.Fatalf("the compaction call failed: %v", err)
	}

	if h.Method != MethodTool {
		t.Errorf("the handoff reports method %q, want %q", h.Method, MethodTool)
	}
	if strings.TrimSpace(h.Text) == "" {
		t.Fatal("the call came back with an empty summary")
	}
	if h.Tokens > HandoffTokenCap {
		// Not a failure: this is the case the handoff is stored whole and warned about, and
		// seeing it on a live router says the warning is not hypothetical.
		t.Logf("the handoff measured %d tokens, over the %d it was asked for: stored as it stands and warned once",
			h.Tokens, HandoffTokenCap)
	}

	reportHandoff(t, MethodTool, h)
	t.Logf("the forced compact call was honoured by %s; the handoff reads:\n%s", modelName, h.Text)
}

// TestTheRouterWritesAHandoffWithNoToolsOffered is the same request with nothing offered: no
// tools array, no tool_choice. It is the fallback method, and on a router that honours the
// forced form it is also the comparison.
func TestTheRouterWritesAHandoffWithNoToolsOffered(t *testing.T) {
	c, modelName := checkClient(t)

	strategy, err := NewStrategy(MethodText, c)
	if err != nil {
		t.Fatalf("NewStrategy(%q): %v", MethodText, err)
	}

	conv := "routercheck-compact-text-" + time.Now().UTC().Format("150405")
	h, err := strategy.Handoff(context.Background(), conv, modelName, checkHistory())
	if err != nil {
		if errors.Is(err, ErrNoHandoff) {
			t.Fatalf("the router answered a tools-free request with nothing this application can store as a handoff: %v\n"+
				"A model that answers with a call when offered none is a router putting its own defaults in front "+
				"of the request, which is the case the method refuses rather than stores.", err)
		}
		t.Fatalf("the compaction call failed: %v", err)
	}
	if h.Method != MethodText {
		t.Errorf("the handoff reports method %q, want %q", h.Method, MethodText)
	}

	reportHandoff(t, MethodText, h)
	t.Logf("%s answered with no tools offered; the handoff reads:\n%s", modelName, h.Text)
}

// TestBothMethodsAskTheSameHistoryOfThisRouter is the comparison the second method exists to
// make: two calls, one history, the two handoffs and their figures side by side in the log.
// It fails only when one of the two produced nothing at all; everything past that is a
// reading, and the reading belongs to whoever is holding a router they depend on.
func TestBothMethodsAskTheSameHistoryOfThisRouter(t *testing.T) {
	c, modelName := checkClient(t)
	ctx := context.Background()
	stamp := time.Now().UTC().Format("150405")

	got := map[string]Handoff{}
	for _, method := range Methods() {
		strategy, err := NewStrategy(method, c)
		if err != nil {
			t.Fatalf("NewStrategy(%q): %v", method, err)
		}
		h, err := strategy.Handoff(ctx, "routercheck-compact-both-"+method+"-"+stamp, modelName, checkHistory())
		if err != nil {
			// The two tests above fail on this with the advice attached, so here it is a skip,
			// which ends the test: reporting a comparison of one handoff against nothing would
			// be the same refusal written out a third time.
			t.Skipf("%s produced nothing to compare: %v", method, err)
		}
		got[method] = h
	}

	t.Logf("%s: %s sent %d prompt tokens and wrote %d; %s sent %d and wrote %d",
		modelName,
		MethodTool, got[MethodTool].PromptTokens, got[MethodTool].Tokens,
		MethodText, got[MethodText].PromptTokens, got[MethodText].Tokens)
	if got[MethodTool].PromptTokens != 0 && got[MethodText].PromptTokens != 0 &&
		got[MethodTool].PromptTokens != got[MethodText].PromptTokens {
		// The same history in both, so a difference is the tools declaration being part of
		// the prompt — which a router is entitled to do, and which is worth seeing as a
		// number rather than as a surprise.
		t.Logf("the two methods measured one history differently: %s %d tokens, %s %d — the tools declaration is charged to the prompt",
			MethodTool, got[MethodTool].PromptTokens, MethodText, got[MethodText].PromptTokens)
	}
	for _, method := range Methods() {
		reportHandoff(t, method+" (comparison)", got[method])
	}
}
