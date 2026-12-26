package compact

import (
	"context"
	"strings"
	"testing"

	"orc.man/internal/store"
)

// A pending timer has to survive the cut-over, and it does it the way an
// answered choice does: from the log alone. The set entry is in the parent's
// log, Project renders it as the closed set_timer round-trip the scheduler
// answered — id, label and the absolute deadline in the arguments and the
// result — and the compaction model is asked over that projection, so the
// handoff it writes can name the bell the child conversation will one day
// hear. Nothing here reads the timer table; if the log were the only copy of
// the deadline left, the handoff would still see it.

func TestAPendingTimerReachesTheHandoffFromItsStoredSetEntry(t *testing.T) {
	s := startParent(t, 6120)

	if _, err := s.st.Append(s.parent.ID, store.Entry{
		Role:          store.RoleTimer,
		Author:        store.AuthorApp,
		Content:       `timer set: id kt3f2m7qxa, label "kettle", rings at 2026-03-27T09:00:00Z UTC.`,
		TimerEvent:    store.TimerSet,
		TimerID:       "kt3f2m7qxa",
		TimerKind:     "timer",
		TimerLabel:    "kettle",
		TimerDeadline: "2026-03-27T09:00:00Z",
	}); err != nil {
		t.Fatalf("append the timer set entry: %v", err)
	}

	s.answerWith(6120, 184)
	if _, err := s.compactor(t, MethodTool).Compact(context.Background(), s.parent.ID, ReasonWindow); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	req := s.fake.LastRequest(t)
	var sawCall, sawResult bool
	for _, m := range req.Messages {
		for _, c := range m.ToolCalls {
			if c.Function.Name == "set_timer" &&
				strings.Contains(c.Function.Arguments, `"deadline_utc":"2026-03-27T09:00:00Z"`) &&
				strings.Contains(c.Function.Arguments, `"label":"kettle"`) {
				sawCall = true
			}
		}
		if m.Role == "tool" && strings.Contains(m.Content, "rings at 2026-03-27T09:00:00Z") {
			sawResult = true
		}
	}
	if !sawCall || !sawResult {
		t.Errorf("the compaction request does not hold the pending timer as a closed set_timer round-trip: %+v",
			req.Messages)
	}
}
