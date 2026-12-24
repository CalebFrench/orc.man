//go:build routercheck

// The real-router check. It is the only test in this repository that reaches
// anything outside its own process, it sits behind a build tag so that
// `go test ./...` never touches a network, and ./check.sh is how it gets run.
//
// Two things are checked against the live router, and both are about tools, because
// tools are the part of this wiring a fake upstream cannot vouch for:
//
//   - that a request declaring `tools` is accepted. A router that is OpenAI-shaped
//     about chat completions but not about tools answers the whole request with a
//     400, and that is discovered by the first person whose conversation needs a
//     button — not by a fake built out of the same assumptions.
//   - that a model asked to choose between two things actually calls ask_user. A
//     model that answers in prose instead is a model this application will never
//     offer a choice from, and no amount of offline testing says which models do.
//
// The read of the context length, the prompt_cache_key the router reports the
// session back as pinned by, and the prompt-token usage are checked here too, since
// they are facts about the real router that a stub only restates.
//
// What this is not: a benchmark, a quality judgement of any model, or part of the
// offline suite. It costs tokens and an operator's time.
//
// Base URL, key and model all arrive from the environment and none of them are
// written into this file: the address and the credential belong to whoever's router
// it is, and neither belongs in a source tree.
//
//	ORCMAN_CHECK_BASE_URL=http://router.example:8080/v1 \
//	ORCMAN_CHECK_MODEL=SomeModel-1 \
//	ORCMAN_CHECK_KEY="$(the key, however this machine keeps it)" \
//	go test -tags routercheck -v ./internal/model/
package model

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"orc.man/internal/config"
	"orc.man/internal/transcript"
)

// The environment this check reads. Naming them in one place is what keeps the
// address out of the rest of the file.
const (
	checkBaseURL = "ORCMAN_CHECK_BASE_URL"
	checkKey     = "ORCMAN_CHECK_KEY"
	checkModel   = "ORCMAN_CHECK_MODEL"
	checkTimeout = "ORCMAN_CHECK_TIMEOUT"

	// checkOverflow asks for the one case that costs a whole context: a prompt
	// deliberately longer than the model holds. It is opt-in because it is slow,
	// because it fills a router's cache with padding, and because the typed error it
	// proves is tested offline — this is confirmation that the real router's sentence
	// for the thing is one of the ones recognised.
	checkOverflow = "ORCMAN_CHECK_OVERFLOW"
)

func checkConfig(t *testing.T) Config {
	t.Helper()

	base := os.Getenv(checkBaseURL)
	if base == "" {
		t.Skipf("no router to check: set %s to the router's OpenAI-compatible root, e.g. http://router.example:8080/v1",
			checkBaseURL)
	}

	cfg := Config{
		BaseURL: base,
		Model:   os.Getenv(checkModel),
		APIKey:  os.Getenv(checkKey),
		Timeout: 5 * time.Minute,
	}
	if cfg.Model == "" {
		cfg.Model = config.Default().Model.Default
	}
	if v := os.Getenv(checkTimeout); v != "" {
		d, err := time.ParseDuration(v) // a Go duration, as 90s or 5m
		if err != nil {
			t.Fatalf("%s=%q is not a timeout: %v", checkTimeout, v, err)
		}
		cfg.Timeout = d
	}
	return cfg
}

// TestTheRouterTakesToolsAndTheModelUsesThem is the check the ticket asks for: the
// tools array accepted, and a model that was offered ask_user using it.
func TestTheRouterTakesToolsAndTheModelUsesThem(t *testing.T) {
	cfg := checkConfig(t)

	c, err := New(cfg)
	if err != nil {
		t.Fatalf("wiring the client over %s: %v", cfg.BaseURL, err)
	}
	ctx := context.Background()

	t.Run("the model list carries a context length", func(t *testing.T) {
		// The budget half of the ticket, against the router that supplies it: the
		// length is read from meta.n_ctx on the entry for the model, and the entry
		// has to be there at all.
		b, err := c.BudgetFor(ctx, "")
		if err != nil {
			t.Fatalf("the router gives no budget for %s: %v", cfg.Model, err)
		}
		if b.NCtx <= 0 {
			t.Fatalf("meta.n_ctx for %s is %d", cfg.Model, b.NCtx)
		}
		t.Logf("%s holds %d tokens; the working window this application would use is %d",
			cfg.Model, b.NCtx, b.Working)
	})

	t.Run("a request declaring tools is answered", func(t *testing.T) {
		// The bare acceptance of the array. A router that rejects it rejects every
		// turn of every conversation, so this is asked before anything subtler.
		reply, err := c.Complete(ctx, Request{
			Conversation: "routercheck-plain",
			Messages: []transcript.Message{{
				Role:    "user",
				Content: "Reply with the single word hello.",
			}},
		})
		if err != nil {
			t.Fatalf("a completion declaring tools failed: %v\n"+
				"If the router is not OpenAI-compatible about tools, every conversation this application "+
				"has would fail the same way.", err)
		}
		t.Logf("answered with finish_reason %q, %d prompt tokens, content %q",
			reply.FinishReason, reply.PromptTokens, truncateFor(reply.Content, 120))
	})

	t.Run("asked to choose, the model calls ask_user", func(t *testing.T) {
		// The one question that cannot be answered offline: a model that has ask_user
		// in front of it and a choice worth making — does it use the tool?
		reply, err := c.Complete(ctx, Request{
			Conversation: "routercheck-choice",
			Messages: []transcript.Message{{
				Role: "user",
				Content: "I cannot decide and I need you to ask me rather than pick for me. " +
					"Should the release notes for this week go in the README or in a CHANGELOG entry? " +
					"Call ask_user with exactly those two choices and a one-line detail on each. " +
					"Do not answer in prose.",
			}},
		})
		if err != nil {
			t.Fatalf("the choice turn failed: %v", err)
		}

		if reply.FinishReason != FinishReasonToolCalls {
			t.Errorf("finish_reason = %q, want %q: the model answered instead of asking",
				reply.FinishReason, FinishReasonToolCalls)
		}
		call, ok := AskUserCall(reply.ToolCalls)
		if !ok {
			t.Fatalf("the reply called no ask_user; tool_calls = %v, content = %q",
				reply.ToolCalls, truncateFor(reply.Content, 400))
		}

		opts, err := ParseAskUser(call)
		if err != nil {
			t.Fatalf("ask_user was called with arguments this application cannot store: %v\narguments: %s",
				err, call.Function.Arguments)
		}
		if len(opts.Options) < 2 {
			t.Errorf("the offer carries %d options, want the two it was asked to choose between: %+v",
				len(opts.Options), opts.Options)
		}
		t.Logf("ask_user: %q with options %+v", opts.Prompt, opts.Options)
	})
}

// TestThePromptCacheKeyPinsOneSession checks the key the router is asked to keep a
// conversation on: the reply has to report it back as the reason the session was
// pinned, and the usage has to be there to store.
func TestThePromptCacheKeyPinsOneSession(t *testing.T) {
	cfg := checkConfig(t)

	c, err := New(cfg)
	if err != nil {
		t.Fatalf("wiring the client over %s: %v", cfg.BaseURL, err)
	}

	// A conversation id of its own, so the router's cache for it is this test's to
	// observe and nobody else's.
	conv := "routercheck-cache-" + time.Now().UTC().Format("150405")
	var first string
	for i, text := range []string{"One.", "Two.", "Three."} {
		reply, err := c.Complete(context.Background(), Request{
			Conversation: conv,
			Messages: []transcript.Message{
				{Role: "user", Content: "Repeat this back to me and nothing else: " + text},
			},
		})
		if err != nil {
			t.Fatalf("turn %d: %v", i, err)
		}

		if reply.SessionSource == "" {
			t.Errorf("turn %d: the router reported no %s, so prompt_cache_key %q pinned nothing and "+
				"conversations of this one will not reuse each other's cache",
				i, sessionSourceHeader, conv)
		}
		if !strings.Contains(reply.SessionSource, "prompt_cache_key") {
			t.Errorf("turn %d: %s = %q, want it to name prompt_cache_key as what pinned the session",
				i, sessionSourceHeader, reply.SessionSource)
		}
		if reply.PromptTokens <= 0 {
			t.Errorf("turn %d: usage.prompt_tokens = %d, want the number the router charged", i, reply.PromptTokens)
		}
		if i == 0 {
			first = reply.Session
			continue
		}
		if first != "" && reply.Session != first {
			t.Errorf("turn %d is session %q and turn 0 was %q: the same conversation id was placed on "+
				"two sessions, so nothing about it was reused", i, reply.Session, first)
		}
		t.Logf("turn %d: session %q pinned by %q, %d prompt tokens", i, reply.Session, reply.SessionSource,
			reply.PromptTokens)
	}
}

// TestARouterOverflowIsRecognisedAsOne sends a prompt deliberately longer than the
// model holds, to confirm that the sentence the real router uses when it refuses is
// one of the ones this application recognises. It is opt-in: it costs a full
// context's worth of tokens and it is slow.
//
// Getting this wrong in either direction is what the check is for. A refusal that
// is not recognised is an ordinary 502, which is survivable; a refusal that is
// recognised wrongly is a conversation rewritten when nobody asked for it.
func TestARouterOverflowIsRecognisedAsOne(t *testing.T) {
	cfg := checkConfig(t)
	if os.Getenv(checkOverflow) == "" {
		t.Skipf("%s is not set: this sends a prompt longer than the model holds, which costs a full context",
			checkOverflow)
	}

	c, err := New(cfg)
	if err != nil {
		t.Fatalf("wiring the client over %s: %v", cfg.BaseURL, err)
	}

	b, err := c.BudgetFor(context.Background(), "")
	if err != nil {
		t.Fatalf("the router gives no budget for %s: %v", cfg.Model, err)
	}

	// Roughly four characters to a token, and then some, so that the request is over
	// the length whatever the tokenizer makes of it.
	padding := strings.Repeat("the quick brown fox jumps over the lazy dog. ", b.NCtx/8+64)
	_, err = c.Complete(context.Background(), Request{
		Conversation: "routercheck-overflow",
		Messages: []transcript.Message{
			{Role: "user", Content: padding},
			{Role: "assistant", Content: "I am reading it."},
			{Role: "user", Content: "Now summarise all of the above."},
		},
	})
	if err == nil {
		t.Fatalf("%s accepted a prompt of about %d tokens with a context of %d and said nothing",
			cfg.Model, len(padding)/4, b.NCtx)
	}
	if !errors.Is(err, ErrContextOverflow) {
		t.Errorf("the refusal is %v and is not recognised as a context overflow.\n"+
			"Nothing breaks, but a conversation that is genuinely too long would be reported as a plain "+
			"failure, so add the router's wording to contextOverflowMarkers.", err)
	}
	t.Logf("refused as expected: %v", err)
}

// TestTheKeyIsOnlySentWhereItIsWanted is the offline rule re-checked against a
// router that actually enforces one: with a key configured the calls are authorised,
// and without it the same call is refused — which is the reason the key is sent with
// the model list too, rather than the list failing at start as an empty one.
func TestTheKeyIsOnlySentWhereItIsWanted(t *testing.T) {
	cfg := checkConfig(t)
	if cfg.APIKey == "" {
		t.Skipf("%s is not set, so there is no key to check the sending of", checkKey)
	}

	c, err := New(cfg)
	if err != nil {
		t.Fatalf("wiring the client over %s: %v", cfg.BaseURL, err)
	}
	if _, err := c.BudgetFor(context.Background(), ""); err != nil {
		t.Fatalf("the model list failed with a key configured: %v", err)
	}

	bare := cfg
	bare.APIKey = ""
	bc, err := New(bare)
	if err != nil {
		t.Fatalf("wiring the client without the key: %v", err)
	}
	_, err = bc.BudgetFor(context.Background(), "")
	if err == nil {
		t.Log("the router answers its model list unauthenticated; the key is still sent with it, which is harmless")
		return
	}
	var ue *UpstreamError
	if errors.As(err, &ue) && (ue.Status == http.StatusUnauthorized || ue.Status == http.StatusForbidden) {
		t.Logf("the router protects its model list too: %v", ue)
		return
	}
	t.Errorf("the keyless model list failed as %v, want a refusal to authorise or a success", err)
}

// Nothing a turn leaves behind — the error an endpoint hands back, the line the
// client logs — repeats the key, even for the text the router wrote itself. The
// offline suite checks the same rule against a stub that quotes the key back; here
// it is a real router's own sentences that have to come out clean.
func TestNothingADeploymentLeavesBehindRepeatsTheKey(t *testing.T) {
	cfg := checkConfig(t)
	if cfg.APIKey == "" {
		t.Skipf("%s is not set, so there is no key to look for", checkKey)
	}

	var logged []string
	cfg.Warn = func(format string, v ...any) {
		logged = append(logged, format+fmt.Sprint(v...))
	}

	c, err := New(cfg)
	if err != nil {
		t.Fatalf("wiring the client: %v", err)
	}

	_, err = c.Complete(context.Background(), Request{
		Conversation: "routercheck-secret",
		Model:        "AModelNobodyHasLoaded-0",
		Messages:     []transcript.Message{{Role: "user", Content: "hello"}},
	})
	if err == nil {
		t.Fatal("a completion for a model nobody has loaded was answered")
	}
	if !errors.Is(err, ErrUpstream) {
		t.Errorf("error %v is not an upstream failure", err)
	}
	if strings.Contains(err.Error(), cfg.APIKey) {
		t.Errorf("the error handed to whoever posted carries the key: %v", err)
	}
	t.Logf("refused as expected: %v", err)

	// And the successful path, whose session line is the one thing this client logs.
	if _, err := c.Complete(context.Background(), Request{
		Conversation: "routercheck-secret-2",
		Messages:     []transcript.Message{{Role: "user", Content: "Reply with the word hello."}},
	}); err != nil {
		t.Fatalf("the successful turn failed: %v", err)
	}
	for _, line := range logged {
		if strings.Contains(line, cfg.APIKey) {
			t.Errorf("the log carries the configured key: %s", line)
		}
	}
}

// truncateFor keeps a model's prose short enough to read in a test log.
func truncateFor(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
