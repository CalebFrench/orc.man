package sources

// Tests for the request schema and its validation: the two kinds and nothing else,
// the field each refusal names, and the deliver_to rules — which check the shape of
// an address and pointedly do not check where it points.

import (
	"errors"
	"strings"
	"testing"

	"orc.man/internal/store"
)

// valid returns a well-formed choice event, so each case below changes exactly one
// thing about it and the failure it expects says which.
func valid() Event {
	return Event{
		Session: "orc.ai/run-7c4eacc0",
		Kind:    KindChoice,
		EventID: "b3b6",
		Prompt:  "How should I finish run 7c4eacc0?",
		Options: []store.Option{
			{ID: "merge", Name: "Merge"},
			{ID: "back", Name: "Send it back", Detail: "needs the fixture fixed"},
		},
	}
}

// validOutcome is the same conversation one turn later: the offer answered, the source
// reporting on it.
func validOutcome() Event {
	return Event{
		Session: "orc.ai/run-7c4eacc0",
		Kind:    KindOutcome,
		EventID: "c7d1",
		OfferID: "b3b6",
		Text:    "Sent back with the fixture fix; run 7c4eacc0 queued again.",
	}
}

func TestKindsAreTheTwoThereAre(t *testing.T) {
	for _, kind := range []string{KindChoice, KindOutcome} {
		ev := valid()
		if kind == KindOutcome {
			ev = validOutcome()
		}
		if err := ev.Validate(); err != nil {
			t.Errorf("kind %q refused: %v", kind, err)
		}
	}

	for _, kind := range []string{"", "message", "Choice", "ask", "outcome ", "system", "choice\n"} {
		ev := valid()
		ev.Kind = kind
		err := ev.Validate()
		var fe *FieldError
		if !errors.As(err, &fe) {
			t.Errorf("kind %q accepted, want a refusal naming the field", kind)
			continue
		}
		if fe.Field != "kind" {
			t.Errorf("kind %q refused with field %q, want kind", kind, fe.Field)
		}
	}
}

func TestChoiceValidationNamesItsField(t *testing.T) {
	cases := []struct {
		name  string
		patch func(*Event)
		field string
	}{
		{"empty prompt", func(e *Event) { e.Prompt = "" }, "prompt"},
		{"oversized prompt", func(e *Event) { e.Prompt = strings.Repeat("p", MaxPromptBytes+1) }, "prompt"},
		{"no options", func(e *Event) { e.Options = nil }, "options"},
		{"too many options", func(e *Event) {
			e.Options = make([]store.Option, MaxOptions+1)
			for i := range e.Options {
				e.Options[i] = store.Option{ID: string(rune('a' + i)), Name: "n"}
			}
		}, "options"},
		{"empty option id", func(e *Event) { e.Options[1].ID = "" }, "options[1].id"},
		{"duplicate option id", func(e *Event) { e.Options[1].ID = "merge" }, "options[1].id"},
		{"empty option name", func(e *Event) { e.Options[0].Name = "" }, "options[0].name"},
		{"empty session", func(e *Event) { e.Session = "" }, "session"},
		{"oversized session", func(e *Event) { e.Session = strings.Repeat("s", MaxSessionBytes+1) }, "session"},
		{"session with a space", func(e *Event) { e.Session = "orc.ai/run 7c4eacc0" }, "session"},
		{"session with a control byte", func(e *Event) { e.Session = "orc.ai/\x07run" }, "session"},
		{"empty event id", func(e *Event) { e.EventID = "" }, "event_id"},
		{"oversized event id", func(e *Event) { e.EventID = strings.Repeat("i", MaxEventIDBytes+1) }, "event_id"},
		{"event id with whitespace", func(e *Event) { e.EventID = "b3 b6" }, "event_id"},
		{"an outcome's fields on an offer", func(e *Event) { e.OfferID = "b3b6" }, "offer_id"},
		{"an outcome's text on an offer", func(e *Event) { e.Text = "done" }, "text"},
	}

	for _, c := range cases {
		ev := valid()
		c.patch(&ev)
		err := ev.Validate()
		var fe *FieldError
		if !errors.As(err, &fe) {
			t.Errorf("%s: accepted, want a refusal naming %q", c.name, c.field)
			continue
		}
		if fe.Field != c.field {
			t.Errorf("%s: refused field %q, want %q (%v)", c.name, fe.Field, c.field, err)
		}
	}
}

// The boundaries are inclusive: exactly 4 KiB of prompt and exactly eight buttons are
// an offer, not an error.
func TestChoiceLimitsAreInclusive(t *testing.T) {
	ev := valid()
	ev.Prompt = strings.Repeat("p", MaxPromptBytes)
	ev.Options = make([]store.Option, MaxOptions)
	for i := range ev.Options {
		ev.Options[i] = store.Option{ID: string(rune('a' + i)), Name: "n"}
	}
	if err := ev.Validate(); err != nil {
		t.Errorf("an offer at every limit refused: %v", err)
	}

	out := validOutcome()
	out.Text = strings.Repeat("t", MaxTextBytes)
	if err := out.Validate(); err != nil {
		t.Errorf("an outcome at the text limit refused: %v", err)
	}
}

func TestOutcomeValidationNamesItsField(t *testing.T) {
	cases := []struct {
		name  string
		patch func(*Event)
		field string
	}{
		{"no offer id", func(e *Event) { e.OfferID = "" }, "offer_id"},
		{"no text", func(e *Event) { e.Text = "" }, "text"},
		{"oversized text", func(e *Event) { e.Text = strings.Repeat("t", MaxTextBytes+1) }, "text"},
		{"a prompt on an outcome", func(e *Event) { e.Prompt = "again?" }, "prompt"},
		{"options on an outcome", func(e *Event) {
			e.Options = []store.Option{{ID: "x", Name: "X"}}
		}, "options"},
		{"a callback on an outcome", func(e *Event) { e.DeliverTo = "http://100.64.0.3:8766/choice" }, "deliver_to"},
	}

	for _, c := range cases {
		ev := validOutcome()
		c.patch(&ev)
		err := ev.Validate()
		var fe *FieldError
		if !errors.As(err, &fe) {
			t.Errorf("%s: accepted, want a refusal naming %q", c.name, c.field)
			continue
		}
		if fe.Field != c.field {
			t.Errorf("%s: refused field %q, want %q (%v)", c.name, fe.Field, c.field, err)
		}
	}
}

// Trimmed is what the limits are measured against: a prompt the source padded is
// stored without the padding, and a session key is left alone because trimming a key
// re-points it at a different conversation.
func TestTrimmedTidiesTextAndLeavesKeys(t *testing.T) {
	ev := valid()
	ev.Prompt = "  How should I finish run 7c4eacc0?\n"
	ev.Options[1].Name = "  Send it back "
	ev.Options[1].Detail = "\tneeds the fixture fixed "
	ev.Session = "orc.ai/run-7c4eacc0"
	ev.EventID = "b3b6"

	got := ev.Trimmed()
	if got.Prompt != "How should I finish run 7c4eacc0?" {
		t.Errorf("prompt = %q, want the padded text trimmed", got.Prompt)
	}
	if got.Options[1].Name != "Send it back" || got.Options[1].Detail != "needs the fixture fixed" {
		t.Errorf("options = %+v, want each label and detail trimmed", got.Options)
	}
	if got.Session != ev.Session || got.EventID != ev.EventID {
		t.Errorf("keys were touched: session %q event_id %q", got.Session, got.EventID)
	}
	if ev.Prompt[0] != ' ' {
		t.Errorf("Trimmed edited the caller's event: prompt is now %q", ev.Prompt)
	}
	if ev.Options[1].Name[0] != ' ' {
		t.Errorf("Trimmed edited the caller's options slice: %q", ev.Options[1].Name)
	}

	// The padding is what made the offer over the limit, so trimming first is what
	// makes "1..4KiB" about the text and not about the bytes around it.
	big := valid()
	big.Prompt = "  " + strings.Repeat("p", MaxPromptBytes) + "  "
	if err := big.Validate(); err == nil {
		t.Error("a padded prompt past the limit validated before trimming")
	}
	trimmed := big.Trimmed()
	if err := trimmed.Validate(); err != nil {
		t.Errorf("the same prompt trimmed was refused: %v", err)
	}

	// And a prompt that is nothing but padding is an empty one once trimmed, which is
	// what Post measures: it trims before it validates.
	padded := valid()
	padded.Prompt = " \t "
	blank := padded.Trimmed()
	if err := blank.Validate(); err == nil {
		t.Error("a prompt of nothing but whitespace validated")
	} else {
		var fe *FieldError
		if !errors.As(err, &fe) || fe.Field != "prompt" {
			t.Errorf("a blank trimmed prompt refused with %v, want prompt", err)
		}
	}
}

func TestDeliverToShape(t *testing.T) {
	good := []string{
		"http://100.64.0.3:8766/choice",
		"https://harness.example/choice",
		"http://10.0.0.5/choice",
		"http://192.168.1.7:8080/",
		"http://[fd00::1]:8766/choice",
		"http://vpn.internal/choice",
		"http://localhost:8090/choice",
		"http://host.docker.internal:8766/choice",
	}
	for _, raw := range good {
		if err := CheckDeliverTo(raw); err != nil {
			t.Errorf("deliver_to %q refused: %v", raw, err)
		}
	}

	bad := map[string]string{
		"empty":          "",
		"no scheme":      "100.64.0.3:8766/choice",
		"ftp":            "ftp://harness.example/choice",
		"javascript":     "javascript:alert(1)",
		"opaque":         "http:",
		"userinfo":       "http://user:pass@harness.example/choice",
		"whitespace":     "http://harness.example/the choice",
		"trailing space": "http://harness.example/choice ",
		"tab":            "http://harness.example/\tchoice",
		"newline":        "http://harness.example/choice\n",
	}
	for name, raw := range bad {
		err := CheckDeliverTo(raw)
		if raw == "" {
			if err != nil {
				t.Errorf("no deliver_to at all refused: %v", err)
			}
			continue
		}
		var fe *FieldError
		if !errors.As(err, &fe) {
			t.Errorf("%s: deliver_to %q accepted, want a refusal naming deliver_to", name, raw)
			continue
		}
		if fe.Field != "deliver_to" {
			t.Errorf("%s: refused field %q, want deliver_to", name, fe.Field)
		}
	}

	// An event carries the refusal of a bad callback the same way it carries any
	// other field error, on either kind's path.
	ev := valid()
	ev.DeliverTo = "harness.example/choice"
	if err := ev.Validate(); err == nil {
		t.Error("an offer with a callback that is not a URL validated")
	}
}

// Private and VPN ranges are not filtered: a VPS reaches the harness over the VPN and
// that address is the point of the field (deliver-choice-answers-0099577f). What is
// noticed instead is a callback that only reaches the machine it was typed on.
func TestDeliverToLocalHostIsNoticedButNotRefused(t *testing.T) {
	local := []string{
		"http://localhost:8766/choice",
		"http://LOCALHOST:8766/choice",
		"http://127.0.0.1:8766/choice",
		"http://[::1]/choice",
		"http://host.docker.internal:8766/choice",
	}
	for _, raw := range local {
		if err := CheckDeliverTo(raw); err != nil {
			t.Errorf("localhost-ish deliver_to %q refused: %v", raw, err)
		}
		if !DeliverToLocalHost(raw) {
			t.Errorf("DeliverToLocalHost(%q) = false, want true", raw)
		}
	}

	notLocal := []string{
		"http://100.64.0.3:8766/choice",
		"http://10.8.0.5/choice",
		"http://192.168.1.7/choice",
		"http://harness.example/choice",
		"http://[fd00::1234]/choice",
		"",
		"not a url at all",
	}
	for _, raw := range notLocal {
		if raw != "" && !strings.Contains(raw, " ") {
			if err := CheckDeliverTo(raw); err != nil {
				t.Errorf("deliver_to %q refused: %v", raw, err)
			}
		}
		if DeliverToLocalHost(raw) {
			t.Errorf("DeliverToLocalHost(%q) = true, want false: a VPN address is not loopback", raw)
		}
	}
}
