// Timer tools in a turn: set_timer, set_reminder, cancel_timer and
// list_timers are calls the model makes at the server, not offers to the
// person, so the turn that makes one has to get its answers back to the
// model before it can end. This file is that round — the loop, the four
// executors, and the tool results they hand back — and the one store rule it
// leans on:
//
// A timer tool exchange never lands in the log. The log records the turn as
// it ended — the person's message and the assistant's final words — because
// the exchange is private to the turn that made it, and Project would
// otherwise have to keep open tool calls "resolved" that the scheduler
// answered and nobody stored answers for. The offer contract is untouched:
// an ask_user call is an offer exactly as it was before these tools existed,
// made by appendTurn on the same path, and a reply that mixes ask_user with
// a timer call still becomes the offer — the ask_user outranks, the timers
// are not run, and the log line names what was left unrun so the half of the
// reply that was real is visible.
//
// The loop that feeds results back is bounded. A model that calls set_timer,
// hears "timer set", and calls it again has learned nothing new and would
// set another timer it did not ask for; after maxTimerToolRounds the turn
// ends with whatever the model last said standing on its own, and the log
// line says so.
//
// Rounds accumulate. Each continuation is asked with every exchange the turn
// has already made, so a model that set one timer in the first round still
// sees its id and deadline when it is asked again — the alternative is a
// model that answers "done" having forgotten the timer it just set, or sets
// a second copy of it because the first was never mentioned to it.
//
// The effects run while the turn is still in flight, which has a failure
// half the success story above keeps out of sight: set_timer has already
// armed a bell by the time the person's message is appended, so a turn
// whose continuation errors or whose append is refused can leave a timer
// pending for a conversation whose log records nothing that asked for it.
// That is the accepted cost of running the effects inside the turn — the
// entry a fire appends names its label and stands on its own — and the
// round bound is what caps how many bells one broken turn can arm.

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"orc.man/internal/model"
	"orc.man/internal/timers"
	"orc.man/internal/transcript"
)

// maxTimerToolRounds bounds the call → result → call loop described above.
// Four is generous for "set one, list them, answer" and stops a model that
// treats set_timer as a greeting before it fills a conversation with bells.
const maxTimerToolRounds = 4

// resolveTimerCalls answers the timer calls of a reply and lets the model
// speak again, until the reply says something it can end on or the round
// limit runs out.
//
// again is the second and later model calls, and only the caller knows what
// one is: the waited path completes, the streamed path streams (and commits
// the person's message at the continuation's first delta, the same commit
// point the first stream's deltas hit). Whatever `again` is, it is asked
// with the conversation's messages plus every round so far — each round's
// assistant tool_calls message immediately followed by one tool message per
// call it named, the projection rules Project enforces — so the model
// answering the continuation can still read the ids and deadlines of the
// timers an earlier round set. Dropping a finished round from the history
// would hand the model amnesia instead of an answer: it could not quote the
// first timer's deadline, and it had no way to know not to set it again.
//
// A reply with no calls, with an ask_user among its calls (the offer path,
// which these tools do not touch), or with calls to nothing this server
// offers, comes back unchanged with a nil error: this function changes the
// fate of timer calls only. An error from `again` comes back as the error —
// the caller's existing failure handling (upstream refusal, hung-up stream,
// commit refusal) is already shaped for a model call failing, and a timer
// round is exactly that.
// deviceZone is the conversation's recorded browser zone, carried in from
// the meta the turn already read: a set_reminder with no zone named in the
// call resolves against it, and with nothing at all it falls back to UTC —
// never to the server's own machine zone. Empty is "the browser never said".
func (s *Server) resolveTimerCalls(ctx context.Context, conversation, deviceZone string,
	messages []transcript.Message, reply *model.Reply,
	again func(context.Context, []transcript.Message) (*model.Reply, error),
) (*model.Reply, error) {
	if s.Timers == nil {
		// No scheduler wired: timer calls become what calls to a function
		// this server never offered became — raw text, plus the log line.
		return reply, nil
	}
	// history is everything the continuation is asked with: the caller's
	// messages, then each round's calls and results in the order they
	// happened. It only ever grows — a round that ends the loop takes its
	// exchange out of the world with the reply, but every round that ends in
	// another call leaves its exchange on the record for the next.
	history := messages
	for round := 0; round < maxTimerToolRounds; round++ {
		if reply.FinishReason != model.FinishReasonToolCalls {
			return reply, nil
		}
		if _, offering := model.AskUserCall(reply.ToolCalls); offering {
			// An offer in the reply outranks the timers: the reply goes to the
			// offer path unchanged, and the unrun timer calls are named rather
			// than silently taken or silently dropped.
			if anyTimerCall(reply.ToolCalls) {
				s.warnf("conversation %s: the model called ask_user beside %s; the offer stands, the timers are not run",
					conversation, droppedTimerCallsLine(reply.ToolCalls))
			}
			return reply, nil
		}
		if !allTimerCalls(reply.ToolCalls) {
			if anyTimerCall(reply.ToolCalls) {
				// Timer calls beside a call to some function nobody offers:
				// running the timers of a malformed call would honour half a
				// reply the model never finished making. The whole reply goes
				// to the existing not-an-offer path; this line says which half
				// was real.
				s.warnf("conversation %s: the model called %s; timer calls beside a call to a function "+
					"this server does not offer are not run", conversation, calledNames(reply.ToolCalls))
			}
			return reply, nil
		}

		// One round: the calls, and one result per call in the order it made
		// them. The assistant message keeps any content it said beside the
		// calls — a model narrating "setting that now" while it sets it said
		// something the next round should be able to see.
		roundMsgs := append(slices.Clone(history), transcript.Message{
			Role:      "assistant",
			Content:   reply.Content,
			ToolCalls: reply.ToolCalls,
		})
		for _, call := range reply.ToolCalls {
			roundMsgs = append(roundMsgs, transcript.Message{
				Role:       "tool",
				Content:    s.runTimerTool(conversation, deviceZone, call),
				ToolCallID: call.ID,
				Name:       call.Function.Name,
			})
		}

		next, err := again(ctx, roundMsgs)
		if err != nil {
			return nil, err
		}
		history = roundMsgs
		reply = next
	}

	// The limit, reached. Whatever the model's last reply is stands as the
	// turn; appendTurn will store it the way it stores any reply, and this
	// line is what tells the log why a timer call is in it unanswered.
	s.warnf("conversation %s: the model answered %d replies in a row with timer calls; "+
		"the turn ends here, and this last call is not run", conversation, maxTimerToolRounds)
	return reply, nil
}

// runTimerTool executes one timer call and returns the tool result text: the
// scheduler's answer on success, the scheduler's or the parser's refusal on
// failure, each naming what it refused and why. The refusal goes back to the
// model rather than out to the person because the model is who asked; a
// refused set_timer is a turn that says "that duration is past the 24-hour
// limit", and the endpoint never sees a failure it could act on better than
// the assistant can.
func (s *Server) runTimerTool(conversation, deviceZone string, call transcript.ToolCall) string {
	switch call.Function.Name {
	case model.SetTimer:
		d, label, err := model.ParseSetTimer(call)
		if err != nil {
			return err.Error()
		}
		t, err := s.Timers.Set(conversation, label, d)
		if err != nil {
			return err.Error()
		}
		return fmt.Sprintf("timer set: id %s, label %q, rings at %s UTC. Tell the person both the id and the deadline.",
			t.ID, t.Label, t.Deadline.UTC().Format(time.RFC3339))

	case model.SetReminder:
		// The whole precedence runs here and nowhere else: the zone named in
		// the call, else the device zone on the conversation's meta, else UTC
		// named as UTC — and the wall time resolves to one absolute instant,
		// once, at this moment. Nothing later re-reads the zone to move the
		// deadline; the stored zone says only how to show the instant it
		// became (see internal/timers/reminder.go for the rules and the
		// daylight-saving decisions this delegates to).
		wall, zoneArg, label, err := model.ParseSetReminder(call)
		if err != nil {
			return err.Error()
		}
		loc, zoneName, src, err := timers.ResolveZone(zoneArg, deviceZone)
		if err != nil {
			return err.Error()
		}
		r := timers.ResolveLocal(loc, wall)
		t, err := s.Timers.SetReminder(conversation, label, r.Instant, zoneName, src)
		if err != nil {
			return err.Error()
		}
		out := fmt.Sprintf("reminder set: id %s, label %q, rings at %s UTC — %s in %s (zone from %s).",
			t.ID, t.Label, t.Deadline.UTC().Format(time.RFC3339),
			t.Deadline.In(loc).Format("Mon 2006-01-02 15:04"), zoneName, zoneSourceSaid(src))
		switch r.Edge {
		case timers.EdgeAmbiguous:
			// The person gets the bell when their clock reaches that time the
			// first time; ringing early on a repeated hour costs less than
			// ringing an hour late.
			out += " That local time happens twice in that zone — the clock fell back over it — and this rings at the first occurrence."
		case timers.EdgeNonexistent:
			out += fmt.Sprintf(" That local time does not exist in that zone — the clock jumped past it — so it rings at %s local, just after the jump.",
				t.Deadline.In(loc).Format("15:04"))
		}
		if src == timers.ZoneFromUTC {
			// Two roads lead to the fallback and the sentence has to tell them
			// apart: a conversation a browser never spoke to, and one whose
			// recorded zone this server can no longer load — a tzdata fact moved
			// under a stored preference, since only loadable zones are ever
			// recorded. Saying "no device zone was recorded" about the second
			// one would be untrue, and untrue in the one sentence whose whole
			// job is to be checked.
			if strings.TrimSpace(deviceZone) != "" {
				out += fmt.Sprintf(" The device zone on record (%q) could not be read by this server and none was named, so the time was read as UTC: tell the person which zone you read it in and confirm the moment.", deviceZone)
			} else {
				out += " No device zone was recorded and none was named, so the time was read as UTC: tell the person which zone you read it in and confirm the moment."
			}
		}
		out += " Tell the person the id and when it rings for them."
		return out

	case model.CancelTimer:
		id, err := model.ParseCancelTimer(call)
		if err != nil {
			return err.Error()
		}
		t, err := s.Timers.Cancel(id)
		if err != nil {
			return err.Error()
		}
		return fmt.Sprintf("%s %s cancelled: it had been set to ring at %s UTC with label %q.",
			kindWord(t.Kind), t.ID, t.Deadline.UTC().Format(time.RFC3339), t.Label)

	case model.ListTimers:
		if err := model.ParseListTimers(call); err != nil {
			return err.Error()
		}
		listed := s.Timers.List(conversation)
		out := make([]listedTimer, 0, len(listed))
		for _, t := range listed {
			row := listedTimer{
				ID:          t.ID,
				Label:       t.Label,
				DeadlineUTC: t.Deadline.UTC().Format(time.RFC3339),
				Kind:        kindWord(t.Kind),
			}
			if t.Kind == timers.KindReminder {
				// The zone a reminder was read in, and who supplied it — the
				// two facts that let the model say "your 9 pm Berlin" instead
				// of quoting a UTC instant at a person who never mentioned UTC.
				row.Zone = t.Zone
				row.ZoneSource = string(t.ZoneSource)
			}
			out = append(out, row)
		}
		b, err := json.Marshal(struct {
			Timers []listedTimer `json:"timers"`
		}{Timers: out})
		if err != nil {
			// A []listedTimer cannot fail to marshal; reaching here is a bug,
			// and a tool result saying so beats the turn dying over a string.
			return fmt.Sprintf("list_timers: internal error: %v", err)
		}
		return string(b)
	}

	// Unreachable through allTimerCalls; a switch with no default is how a
	// fourth timer tool becomes a compile-visible decision here.
	return fmt.Sprintf("%s: this server cannot run that call", call.Function.Name)
}

// listedTimer is one entry of list_timers' answer: the facts a model needs
// to speak about a pending row, with the deadline in the same shape
// set_timer and set_reminder returned it. Kind names which tool armed it;
// Zone and ZoneSource ride only on reminders, because a countdown was read
// in no zone and naming one for it would be a fact the tool never had.
type listedTimer struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	DeadlineUTC string `json:"deadline_utc"`
	Kind        string `json:"kind"`

	Zone       string `json:"zone,omitempty"`
	ZoneSource string `json:"zone_source,omitempty"`
}

// kindWord names a row for a tool result: "reminder" for one the reminder
// tool armed, "timer" for every other row — which is every row a pre-kind
// file ever held, so an old timer cancelled today is cancelled in the words
// it was set in.
func kindWord(kind string) string {
	if kind == timers.KindReminder {
		return "reminder"
	}
	return "timer"
}

// zoneSourceSaid phrases where the zone came from for the model, because
// "device" and "utc" as bare words would have the model tell the person
// about fields of a tool result rather than about the place the time is
// right in.
func zoneSourceSaid(src timers.ZoneSource) string {
	switch src {
	case timers.ZoneFromCall:
		return "the zone you named, in place of the device's"
	case timers.ZoneFromDevice:
		return "the person's own device"
	case timers.ZoneFromUTC:
		// Spelled out rather than left as "nowhere": read straight, "(zone
		// from nowhere)" looks like a bug report, and the one sentence that
		// lets a person catch a wrong zone has to read like a decision — the
		// fallback, named, with what was assumed beside it.
		return "no zone at all — UTC was assumed"
	default:
		return "nowhere"
	}
}

// allTimerCalls reports whether every call names a timer tool and there is
// at least one. Mixed calls are not resolved (see resolveTimerCalls); this
// distinguishes "the whole reply is timer business" from "half of it is".
func allTimerCalls(calls []transcript.ToolCall) bool {
	if len(calls) == 0 {
		return false
	}
	for _, c := range calls {
		if !model.IsTimerTool(c.Function.Name) {
			return false
		}
	}
	return true
}

// anyTimerCall reports whether any call names a timer tool, for the log
// lines that need to tell timer calls from invented ones.
func anyTimerCall(calls []transcript.ToolCall) bool {
	return len(timerCallNames(calls)) > 0
}

// timerCallNames is the names of the calls that are timer tools, in order.
func timerCallNames(calls []transcript.ToolCall) []string {
	var names []string
	for _, c := range calls {
		if model.IsTimerTool(c.Function.Name) {
			names = append(names, c.Function.Name)
		}
	}
	return names
}

// droppedTimerCallsLine is the log sentence for appendTurn's raw-text path
// when the calls were timer tools: it names the situation — offered,
// recognised, and not run — because a log line that called set_timer "not a
// tool this application offers" after the application offered it would send
// whoever reads it looking for a config that is not wrong.
func droppedTimerCallsLine(calls []transcript.ToolCall) string {
	return strings.Join(timerCallNames(calls), ", ")
}
