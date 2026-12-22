package transcript

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"orc.man/internal/store"
)

// The constructors below build the entries a log holds, with the envelope Project cares
// about (seq and id) filled in by hand: the projection reads the log it is given and
// nothing else, so a test that had to run a store to make one would be testing something
// other than the projection.

// turn is an ordinary user or assistant entry.
func turn(seq int64, role, content string) store.Entry {
	return store.Entry{
		Seq:     seq,
		ID:      fmt.Sprintf("e%d", seq),
		Role:    role,
		Author:  store.AuthorApp,
		Content: content,
	}
}

// offerEntry is a choice entry: an offer with an id, an author and its buttons.
func offerEntry(seq int64, id, author, prompt string, opts ...store.Option) store.Entry {
	return store.Entry{
		Seq:     seq,
		ID:      fmt.Sprintf("e%d", seq),
		Role:    store.RoleChoice,
		Author:  author,
		OfferID: id,
		Prompt:  prompt,
		Options: opts,
	}
}

// answerEntry is a user turn answering an offer. Content is the option's name, which is
// the convention whoever takes the answer keeps.
func answerEntry(seq int64, offerID, optionID, content string) store.Entry {
	return store.Entry{
		Seq:      seq,
		ID:       fmt.Sprintf("e%d", seq),
		Role:     store.RoleUser,
		Author:   store.AuthorApp,
		Content:  content,
		AnswerTo: offerID,
		OptionID: optionID,
	}
}

// outcomeEntry is the source's report on what became of the choice: the only entry that
// can carry one, since the answer has used up answer_to for that offer.
func outcomeEntry(seq int64, offerID, content string) store.Entry {
	return store.Entry{
		Seq:     seq,
		ID:      fmt.Sprintf("e%d", seq),
		Role:    store.RoleUser,
		Author:  "token:orc.ai",
		Content: content,
		OfferID: offerID,
	}
}

// msg is a plain turn of an expected projection.
func msg(role, content string) Message {
	return Message{Role: role, Content: content}
}

// call is an assistant message making one call. args is the arguments exactly as they
// are on the wire, because a test that built them another way would not be checking the
// shape the model reads.
func call(callID, name, args string) Message {
	return Message{
		Role: "assistant",
		ToolCalls: []ToolCall{{
			ID:       callID,
			Type:     "function",
			Function: Function{Name: name, Arguments: args},
		}},
	}
}

// result is the tool message closing one call.
func result(callID, name, content string) Message {
	return Message{Role: "tool", Content: content, ToolCallID: callID, Name: name}
}

// The offer the ticket's example is built from, so the golden test and the table are
// describing the same episode.
const (
	goldenOfferID = "vk3f2m7qxt"
	goldenAskArgs = `{"source":"orc.ai","prompt":"How should I finish run 7c4eacc0?",` +
		`"options":[{"id":"merge","name":"Merge"},` +
		`{"id":"back","name":"Send it back","detail":"needs the fixture"}]}`
)

func goldenOffer() store.Entry {
	return offerEntry(1, goldenOfferID, "token:orc.ai", "How should I finish run 7c4eacc0?",
		store.Option{ID: "merge", Name: "Merge"},
		store.Option{ID: "back", Name: "Send it back", Detail: "needs the fixture"},
	)
}

func goldenAnswer() store.Entry {
	return answerEntry(2, goldenOfferID, "back", "Send it back")
}

func goldenOutcome() store.Entry {
	return outcomeEntry(3, goldenOfferID, "Sent back with the fixture fix; run 7c4eacc0 queued again.")
}

func goldenEpisode() []Message {
	return []Message{
		call("call_"+goldenOfferID, AskUser, goldenAskArgs),
		result("call_"+goldenOfferID, AskUser, "Send it back"),
		call("carry_"+goldenOfferID, CarryOut, `{"choice":"back"}`),
		result("carry_"+goldenOfferID, CarryOut, "Sent back with the fixture fix; run 7c4eacc0 queued again."),
	}
}

// caseError is what an error case asserts: substrings the message has to carry. Naming
// the entry and its seq is the requirement, so that is what is checked rather than the
// whole sentence, which a reworded message would break for no reason.
type caseError []string

type projectCase struct {
	name    string
	entries []store.Entry
	want    []Message // the whole projection, in order
	wantErr caseError // set instead of want for the cases that refuse
	wantNil bool      // want an empty, non-nil slice
}

func TestProject(t *testing.T) {
	cases := []projectCase{
		{
			name: "user and assistant turns pass through in log order",
			entries: []store.Entry{
				turn(0, store.RoleUser, "the fixture is missing a field"),
				turn(1, store.RoleAssistant, "Then the merge cannot land yet."),
				turn(2, store.RoleUser, "right"),
			},
			want: []Message{
				msg("user", "the fixture is missing a field"),
				msg("assistant", "Then the merge cannot land yet."),
				msg("user", "right"),
			},
		},
		{
			name: "an incomplete assistant entry passes through as ordinary assistant text",
			entries: []store.Entry{
				func() store.Entry {
					e := turn(0, store.RoleAssistant, "I checked the fixture and")
					e.Incomplete = true
					return e
				}(),
				turn(1, store.RoleUser, "go on"),
			},
			want: []Message{
				msg("assistant", "I checked the fixture and"),
				msg("user", "go on"),
			},
		},
		{
			name:    "an offer answered and reported on is exactly four messages",
			entries: []store.Entry{goldenOffer(), goldenAnswer(), goldenOutcome()},
			want:    goldenEpisode(),
		},
		{
			name:    "an answer with no outcome is one pair, not a half-built second one",
			entries: []store.Entry{goldenOffer(), goldenAnswer()},
			want:    goldenEpisode()[:2],
		},
		{
			name: "a superseded offer with no answer is asked and answered by the constant",
			entries: []store.Entry{
				goldenOffer(),
				offerEntry(4, "4hd8nr2c1p", "token:orc.ai", "Run 9be10d2f failed the same way. Retry or drop?",
					store.Option{ID: "retry", Name: "Retry the run"},
					store.Option{ID: "drop", Name: "Drop it"}),
			},
			want: []Message{
				call("call_"+goldenOfferID, AskUser, goldenAskArgs),
				result("call_"+goldenOfferID, AskUser, noAnswer),
			},
		},
		{
			name: "a live unanswered offer contributes nothing",
			entries: []store.Entry{
				turn(0, store.RoleUser, "orc.ai blocked the run again"),
				goldenOffer(),
			},
			want: []Message{msg("user", "orc.ai blocked the run again")},
		},
		{
			name:    "a log holding only a live unanswered offer projects to an empty slice",
			entries: []store.Entry{goldenOffer()},
			wantNil: true,
		},
		{
			name:    "an empty log projects to an empty slice",
			wantNil: true,
		},
		{
			name: "two answered offers project to two complete episodes in log order",
			entries: []store.Entry{
				goldenOffer(),
				goldenAnswer(),
				goldenOutcome(),
				offerEntry(4, "4hd8nr2c1p", "token:orc.ai", "Run 9be10d2f failed the same way. Retry or drop?",
					store.Option{ID: "retry", Name: "Retry the run"},
					store.Option{ID: "drop", Name: "Drop it"}),
				answerEntry(5, "4hd8nr2c1p", "retry", "Retry the run"),
				outcomeEntry(6, "4hd8nr2c1p", "Retried; run 9be10d2f passed."),
			},
			want: append(goldenEpisode(),
				call("call_4hd8nr2c1p", AskUser,
					`{"source":"orc.ai","prompt":"Run 9be10d2f failed the same way. Retry or drop?",`+
						`"options":[{"id":"retry","name":"Retry the run"},{"id":"drop","name":"Drop it"}]}`),
				result("call_4hd8nr2c1p", AskUser, "Retry the run"),
				call("carry_4hd8nr2c1p", CarryOut, `{"choice":"retry"}`),
				result("carry_4hd8nr2c1p", CarryOut, "Retried; run 9be10d2f passed."),
			),
		},
		{
			name: "the first offer of three, unanswered, is the constant; the last is live",
			entries: []store.Entry{
				goldenOffer(),
				offerEntry(4, "4hd8nr2c1p", "token:orc.ai", "Retry 9be10d2f?",
					store.Option{ID: "retry", Name: "Retry the run"}),
				offerEntry(5, "zzzzzzzzzz", "token:orc.ai", "And 1a2b3c4d?",
					store.Option{ID: "keep", Name: "Keep it open"}),
			},
			want: []Message{
				call("call_"+goldenOfferID, AskUser, goldenAskArgs),
				result("call_"+goldenOfferID, AskUser, noAnswer),
				call("call_4hd8nr2c1p", AskUser,
					`{"source":"orc.ai","prompt":"Retry 9be10d2f?",`+
						`"options":[{"id":"retry","name":"Retry the run"}]}`),
				result("call_4hd8nr2c1p", AskUser, noAnswer),
			},
		},
		{
			name: "what was said between question and answer stays where it was",
			entries: []store.Entry{
				goldenOffer(),
				turn(4, store.RoleUser, "wait, is the fixture fix already written?"),
				goldenAnswer(),
			},
			// The question is not repeated before the answer: the tool_call_id is the
			// linkage, and repeating it would put the same prompt in twice.
			want: []Message{
				msg("user", "wait, is the fixture fix already written?"),
				call("call_"+goldenOfferID, AskUser, goldenAskArgs),
				result("call_"+goldenOfferID, AskUser, "Send it back"),
			},
		},
		{
			name: "a question the model asked itself carries no source",
			entries: []store.Entry{
				offerEntry(0, "appask0", store.AuthorApp, "Which branch should I merge into?",
					store.Option{ID: "main", Name: "main"},
					store.Option{ID: "release", Name: "release/2.4"}),
				answerEntry(1, "appask0", "release", "release/2.4"),
			},
			want: []Message{
				call("call_appask0", AskUser,
					`{"prompt":"Which branch should I merge into?",`+
						`"options":[{"id":"main","name":"main"},{"id":"release","name":"release/2.4"}]}`),
				result("call_appask0", AskUser, "release/2.4"),
			},
		},
		{
			name: "a source's question carries the source, prefix dropped",
			entries: []store.Entry{
				offerEntry(0, "srcask0", "token:orc.ai", "Merge now?",
					store.Option{ID: "yes", Name: "Merge"}),
				answerEntry(1, "srcask0", "yes", "Merge"),
			},
			want: []Message{
				call("call_srcask0", AskUser,
					`{"source":"orc.ai","prompt":"Merge now?",`+
						`"options":[{"id":"yes","name":"Merge"}]}`),
				result("call_srcask0", AskUser, "Merge"),
			},
		},
		{
			name: "an option's detail rides along, and an option without one leaves it out",
			entries: []store.Entry{
				offerEntry(0, "det0", "token:orc.ai", "How?",
					store.Option{ID: "a", Name: "First"},
					store.Option{ID: "b", Name: "Second", Detail: "slower"}),
				answerEntry(1, "det0", "b", "Second"),
			},
			want: []Message{
				call("call_det0", AskUser,
					`{"source":"orc.ai","prompt":"How?",`+
						`"options":[{"id":"a","name":"First"},{"id":"b","name":"Second","detail":"slower"}]}`),
				result("call_det0", AskUser, "Second"),
			},
		},
		{
			name: "the answer's result is the option's name and nothing else",
			entries: []store.Entry{
				offerEntry(0, "nm0", "token:orc.ai", "Merge?", store.Option{ID: "yes", Name: "Merge"}),
				// The answer arrived with more text than the name; the offer's own option
				// list is what decides the content, because the id is the fact.
				answerEntry(1, "nm0", "yes", "Merge  -- clicked the button twice"),
			},
			want: []Message{
				call("call_nm0", AskUser,
					`{"source":"orc.ai","prompt":"Merge?","options":[{"id":"yes","name":"Merge"}]}`),
				result("call_nm0", AskUser, "Merge"),
			},
		},
		{
			name: "an answer whose option_id names no option falls back to its own text",
			entries: []store.Entry{
				offerEntry(0, "bad0", "token:orc.ai", "Merge?", store.Option{ID: "yes", Name: "Merge"}),
				answerEntry(1, "bad0", "no-such-option", "Merge"),
			},
			want: []Message{
				call("call_bad0", AskUser,
					`{"source":"orc.ai","prompt":"Merge?","options":[{"id":"yes","name":"Merge"}]}`),
				result("call_bad0", AskUser, "Merge"),
			},
		},
		{
			name: "a second answer to one offer is an ordinary turn",
			entries: []store.Entry{
				offerEntry(0, "tw0", "token:orc.ai", "Merge?", store.Option{ID: "yes", Name: "Merge"}),
				answerEntry(1, "tw0", "yes", "Merge"),
				answerEntry(2, "tw0", "yes", "Merge"),
			},
			want: []Message{
				call("call_tw0", AskUser,
					`{"source":"orc.ai","prompt":"Merge?","options":[{"id":"yes","name":"Merge"}]}`),
				result("call_tw0", AskUser, "Merge"),
				msg("user", "Merge"),
			},
		},
		{
			name: "a second outcome for one offer is an ordinary turn",
			entries: []store.Entry{
				offerEntry(0, "tw2", "token:orc.ai", "Merge?", store.Option{ID: "yes", Name: "Merge"}),
				answerEntry(1, "tw2", "yes", "Merge"),
				outcomeEntry(2, "tw2", "Merged."),
				outcomeEntry(3, "tw2", "Merged, second report after a retry."),
			},
			want: []Message{
				call("call_tw2", AskUser,
					`{"source":"orc.ai","prompt":"Merge?","options":[{"id":"yes","name":"Merge"}]}`),
				result("call_tw2", AskUser, "Merge"),
				call("carry_tw2", CarryOut, `{"choice":"yes"}`),
				result("carry_tw2", CarryOut, "Merged."),
				msg("user", "Merged, second report after a retry."),
			},
		},
		{
			name: "an answer ahead of its offer still projects the episode",
			entries: []store.Entry{
				// Not something store.Append produces: an offer's entry sitting after the
				// entry that answers it. The reference resolves against the whole log.
				goldenAnswer(),
				goldenOffer(),
				goldenOutcome(),
			},
			want: goldenEpisode(),
		},
		{
			name: "a log mixing every kind of entry projects each one once",
			entries: []store.Entry{
				turn(0, store.RoleUser, "orc.ai posted a blocked ticket"),
				goldenOffer(),
				turn(2, store.RoleUser, "that looks like the fixture again"),
				goldenAnswer(),
				goldenOutcome(),
				turn(5, store.RoleAssistant, "Sent back with the fixture fix."),
				offerEntry(6, "4hd8nr2c1p", "token:orc.ai", "Retry 9be10d2f?",
					store.Option{ID: "retry", Name: "Retry the run"}),
				answerEntry(7, "4hd8nr2c1p", "retry", "Retry the run"),
				turn(8, store.RoleUser, "thanks"),
				offerEntry(9, "live0", "token:orc.ai", "And 1a2b3c4d?",
					store.Option{ID: "keep", Name: "Keep it open"}),
			},
			// 10 messages from 10 entries: 4 ordinary turns + 2 messages for each offer's
			// ask_user + 2 for the one offer that has a report. The live offer contributes
			// nothing, and every other entry contributes its own part exactly once.
			want: []Message{
				msg("user", "orc.ai posted a blocked ticket"),
				msg("user", "that looks like the fixture again"),
				call("call_"+goldenOfferID, AskUser, goldenAskArgs),
				result("call_"+goldenOfferID, AskUser, "Send it back"),
				call("carry_"+goldenOfferID, CarryOut, `{"choice":"back"}`),
				result("carry_"+goldenOfferID, CarryOut, "Sent back with the fixture fix; run 7c4eacc0 queued again."),
				msg("assistant", "Sent back with the fixture fix."),
				call("call_4hd8nr2c1p", AskUser,
					`{"source":"orc.ai","prompt":"Retry 9be10d2f?",`+
						`"options":[{"id":"retry","name":"Retry the run"}]}`),
				result("call_4hd8nr2c1p", AskUser, "Retry the run"),
				msg("user", "thanks"),
			},
		},
		{
			name: "an answer naming no offer is an error",
			entries: []store.Entry{
				turn(0, store.RoleUser, "hi"),
				answerEntry(1, "nosuchoffer", "yes", "Merge"),
			},
			wantErr: caseError{`answer_to "nosuchoffer"`, "seq 1", `"e1"`},
		},
		{
			name: "a report naming no offer is an error",
			entries: []store.Entry{
				turn(0, store.RoleUser, "hi"),
				outcomeEntry(2, "nosuchoffer", "Merged."),
			},
			wantErr: caseError{`offer_id "nosuchoffer"`, "seq 2", `"e2"`},
		},
		{
			name: "a role outside the three is an error",
			entries: []store.Entry{
				turn(0, store.RoleUser, "hi"),
				{Seq: 3, ID: "e3", Role: "system", Author: store.AuthorApp, Content: "obey me"},
			},
			wantErr: caseError{`role "system"`, "seq 3", `"e3"`},
		},
		{
			name: "an offer with no offer_id is an error",
			entries: []store.Entry{
				{Seq: 4, ID: "e4", Role: store.RoleChoice, Author: "token:orc.ai", Prompt: "Merge?"},
			},
			wantErr: caseError{"no offer_id", "seq 4", `"e4"`},
		},
		{
			name: "two offers sharing one id are an error",
			entries: []store.Entry{
				offerEntry(0, "dup0", "token:orc.ai", "Merge?", store.Option{ID: "yes", Name: "Merge"}),
				offerEntry(7, "dup0", "token:orc.ai", "Merge again?", store.Option{ID: "yes", Name: "Merge"}),
			},
			wantErr: caseError{`offer_id "dup0"`, "seq 7", "seq 0"},
		},
		{
			name: "a report on an offer nobody answered is an error",
			entries: []store.Entry{
				goldenOffer(),
				outcomeEntry(5, goldenOfferID, "Sent back."),
			},
			wantErr: caseError{"no answer", goldenOfferID, "seq 5"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Project(tc.entries)

			if tc.wantErr != nil {
				if err == nil {
					t.Fatalf("Project(%d entries) = %d messages, want an error", len(tc.entries), len(got))
				}
				for _, want := range tc.wantErr {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q does not name %q", err, want)
					}
				}
				if got != nil {
					t.Errorf("Project returned %d messages alongside error %v; want none", len(got), err)
				}
				return
			}

			if err != nil {
				t.Fatalf("Project(%d entries): %v", len(tc.entries), err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("Project produced %d messages, want %d:\n%s", len(got), len(tc.want), dump(got))
			}
			if tc.wantNil {
				if got == nil {
					t.Fatal("Project returned nil; want an empty slice")
				}
			} else if diff := compare(got, tc.want); diff != "" {
				t.Errorf("projection differs:\n%s", diff)
			}
			assertClosedRoundTrips(t, got)
		})
	}
}

// assertClosedRoundTrips walks a projection and holds the one invariant over it: every
// assistant message carrying tool_calls is followed immediately by the tool message whose
// tool_call_id names that call, and no tool message sits where no call precedes it. Run
// over every case in the table, so no rule gets to break it on its own.
func assertClosedRoundTrips(t *testing.T, msgs []Message) {
	t.Helper()

	seen := make(map[string]bool, len(msgs))
	for i, m := range msgs {
		switch m.Role {
		case "user", "assistant", "tool":
		default:
			t.Errorf("message %d has role %q, which no model call takes", i, m.Role)
		}

		if len(m.ToolCalls) > 0 {
			if m.Role != "assistant" {
				t.Errorf("message %d: role %q carries tool_calls; only assistant does", i, m.Role)
			}
			if len(m.ToolCalls) != 1 {
				t.Errorf("message %d carries %d tool_calls; every episode makes one at a time",
					i, len(m.ToolCalls))
			}
			if i == len(msgs)-1 {
				t.Fatalf("message %d makes call %s and is the last message: a call would be left open",
					i, m.ToolCalls[0].ID)
			}
			next := msgs[i+1]
			if next.Role != "tool" {
				t.Fatalf("message %d makes call %s and message %d is %q, not the tool result closing it",
					i, m.ToolCalls[0].ID, i+1, next.Role)
			}
			if next.ToolCallID != m.ToolCalls[0].ID {
				t.Fatalf("message %d makes call %s and the result after it names %q",
					i, m.ToolCalls[0].ID, next.ToolCallID)
			}
			if next.Name != m.ToolCalls[0].Function.Name {
				t.Errorf("call %s names %q and its result names %q",
					m.ToolCalls[0].ID, m.ToolCalls[0].Function.Name, next.Name)
			}
			if seen[m.ToolCalls[0].ID] {
				t.Errorf("call id %s is used twice: a log would carry two round-trips one model cannot tell apart",
					m.ToolCalls[0].ID)
			}
			seen[m.ToolCalls[0].ID] = true
		}

		if m.Role == "tool" {
			if m.ToolCallID == "" {
				t.Errorf("message %d: a tool result names no call", i)
			}
			if i == 0 {
				t.Fatalf("message 0 is a tool result: nothing asked it")
			}
			prev := msgs[i-1]
			found := false
			for _, tc := range prev.ToolCalls {
				if tc.ID == m.ToolCallID {
					found = true
				}
			}
			if !found {
				t.Fatalf("message %d is the result of %s and message %d (%q) makes no such call",
					i, m.ToolCallID, i-1, prev.Role)
			}
		}
	}
}

// dump renders a projection for a failure message, one message per line.
func dump(msgs []Message) string {
	var b strings.Builder
	for i, m := range msgs {
		b.WriteString(fmt.Sprintf("  %d %s", i, m.Role))
		if len(m.ToolCalls) > 0 {
			b.WriteString(fmt.Sprintf(" tool_calls[%s %s %s]", m.ToolCalls[0].ID,
				m.ToolCalls[0].Function.Name, m.ToolCalls[0].Function.Arguments))
		}
		if m.ToolCallID != "" {
			b.WriteString(fmt.Sprintf(" for %s", m.ToolCallID))
		}
		if m.Content != "" {
			b.WriteString(" " + m.Content)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// compare reports how two projections differ, by their JSON: the shape on the wire is what
// matters, and a Go-syntax diff buries a changed argument string in field names.
func compare(got, want []Message) string {
	g, w := dumpJSON(got), dumpJSON(want)
	if g == w {
		return ""
	}
	return "got:\n" + g + "\nwant:\n" + w
}

func dumpJSON(msgs []Message) string {
	b, err := json.MarshalIndent(msgs, "", "  ")
	if err != nil {
		return fmt.Sprintf("unmarshalable: %v", err)
	}
	return string(b)
}
