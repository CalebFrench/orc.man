// The extra turn tools: what an orc.ai wiring adds to a turn's declaration
// and what it must never touch. The ordinary five stay the head of the
// array in their fixed order — they sit in the prompt-cache prefix, and a
// byte that moves invalidates every warm conversation for nothing — the
// extras follow in the order the getter returns them, a turn with no wiring
// sends byte-identical tools to any other build, and the compaction entry
// point, whose caller declares its own tools, never grows one by accident.

package model

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"orc.man/internal/transcript"
)

// completionToolsOf reads the tools array out of a captured request body,
// in order: what the router was told the model may call.
func completionToolsOf(t *testing.T, body string) []string {
	t.Helper()
	var parsed struct {
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatalf("completion body does not parse: %v\n%s", err, body)
	}
	var names []string
	for _, tool := range parsed.Tools {
		names = append(names, tool.Function.Name)
	}
	return names
}

func extraTool(name, desc string) Tool {
	return Tool{Type: "function", Function: ToolFunction{
		Name:        name,
		Description: desc,
		Parameters:  Schema{Type: "object"},
	}}
}

func sayHi() []transcript.Message {
	return []transcript.Message{{Role: "user", Content: "hi"}}
}

// A turn with extras declares the five first and the extras after, in the
// getter's order; the same getter across two turns declares the same bytes;
// and clearing it returns the declaration to exactly what an unwired server
// sends.
func TestExtraTurnToolsFollowTheFiveAndChangeNothingElse(t *testing.T) {
	stub := startStub(t)
	c := stubClient(t, stub, nil)

	_, err := c.Complete(context.Background(), Request{Conversation: "conv-extras", Messages: sayHi()})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	baseline := stub.requests()[len(stub.requests())-1].body
	wantFive := []string{transcript.AskUser, SetTimer, SetReminder, CancelTimer, ListTimers}
	if got := completionToolsOf(t, baseline); !slices.Equal(got, wantFive) {
		t.Fatalf("an unwired turn declares %v, want the five %v", got, wantFive)
	}

	c.SetExtraTurnTools(func() []Tool {
		return []Tool{extraTool("task_list", "List tickets"), extraTool("complete", "Close one")}
	})
	if _, err := c.Complete(context.Background(), Request{Conversation: "conv-extras", Messages: sayHi()}); err != nil {
		t.Fatalf("Complete with extras: %v", err)
	}
	body := stub.requests()[len(stub.requests())-1].body
	want := append(append([]string{}, wantFive...), "task_list", "complete")
	if got := completionToolsOf(t, body); !slices.Equal(got, want) {
		t.Errorf("turn with extras declares %v, want the five then the endpoint's %v", got, want)
	}

	// Byte-stable across turns while the getter says the same thing: the
	// prefix the cache pins must not twitch between messages.
	if _, err := c.Complete(context.Background(), Request{Conversation: "conv-extras", Messages: sayHi()}); err != nil {
		t.Fatalf("second turn with extras: %v", err)
	}
	next := stub.requests()[len(stub.requests())-1].body
	toolsOf := func(s string) string {
		i := strings.Index(s, `"tools":`)
		if i < 0 {
			t.Fatalf("body carries no tools array: %s", s)
		}
		return s[i:]
	}
	// The arrays are the last thing in the body's field order except the
	// final keys; comparing the whole tools segment is the whole promise.
	if toolsOf(body) != toolsOf(next) {
		t.Errorf("the declaration changed between two turns of the same wiring")
	}

	// Cleared: back to the five, byte for byte as if the endpoint had never
	// been connected — the head of the array never moved, so the comparison
	// to the unwired body's tools segment has to hold.
	c.SetExtraTurnTools(nil)
	if _, err := c.Complete(context.Background(), Request{Conversation: "conv-extras", Messages: sayHi()}); err != nil {
		t.Fatalf("Complete after clearing: %v", err)
	}
	cleared := stub.requests()[len(stub.requests())-1].body
	if toolsOf(baseline) != toolsOf(cleared) {
		t.Errorf("a cleared wiring does not send the unwired declaration:\n%s\nvs\n%s", toolsOf(baseline), toolsOf(cleared))
	}
}

// The compaction entry point declares its own tools and gets exactly those:
// extras belong to turns, and a compaction that offered ticket tools by
// accident would summarise a conversation into a to-do list.
func TestChatSeesNoExtraTools(t *testing.T) {
	stub := startStub(t)
	c := stubClient(t, stub, nil)
	c.SetExtraTurnTools(func() []Tool { return []Tool{extraTool("task_list", "List tickets")} })

	if _, err := c.Chat(context.Background(), ChatRequest{
		Conversation: "conv-extras",
		Messages:     sayHi(),
		Tools:        []Tool{extraTool("compact", "Summarise")},
		ToolChoice:   ToolChoiceAuto,
	}); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if got := completionToolsOf(t, stub.requests()[len(stub.requests())-1].body); !slices.Equal(got, []string{"compact"}) {
		t.Errorf("Chat declared %v, want exactly the one tool it asked for", got)
	}
}
