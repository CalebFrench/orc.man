// Timer tools in a turn: set_timer, set_reminder, cancel_timer and
// list_timers are calls the model makes at the server, not offers to the
// person, so the turn that makes one has to get its answers back to the
// model before it can end. This file is that round — the loop, the four
// executors, the tool results they hand back, and the log entries the ones
// that changed something leave behind — and the store rules it leans on:
//
// A timer call that changed something lands in the log the way a choice is
// in it: one entry per successful set_timer, set_reminder or cancel_timer,
// carrying the timer envelope (see store.RoleTimer) and the tool result as
// its content, so Project can render the closed round-trip the scheduler
// answered, compaction can read a pending deadline from the log alone, and
// a fired entry has a set entry to call. A call that read (list_timers) or
// that was refused — bad arguments, an unknown id, a zone that will not
// load — changed nothing and leaves nothing: the log records what happened,
// not what the model asked for. The entries are buffered rather than
// appended where they happen because the person's message must precede them
// in the log, and on both paths that message lands after the rounds run —
// after the reply on the waited path, at the first delta on the streamed
// one. Whoever runs the turn appends the message and then flushes, so the
// timer entries land after the person's message and before the assistant's
// final entry. The offer contract is untouched: an ask_user call is an offer
// exactly as it was before these tools existed, made by appendTurn on the
// same path, and a reply that mixes ask_user with a timer call still becomes
// the offer — the ask_user outranks, the timers are not run, and the log
// line names what was left unrun so the half of the reply that was real is
// visible.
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
// pending for a conversation whose log records nothing that asked for it —
// the buffered entries go where the errored turn goes, nowhere. That is the
// accepted cost of running the effects inside the turn — the entry a fire
// appends names its label and stands on its own, joined to a set or not —
// and the round bound is what caps how many bells one broken turn can arm.
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"orc.man/internal/model"
	"orc.man/internal/store"
	"orc.man/internal/timers"
	"orc.man/internal/transcript"
)

// maxTimerToolRounds bounds the call → result → call loop described above.
// Four is generous for "set one, list them, answer" and stops a model that
// treats set_timer as a greeting before it fills a conversation with bells.
const maxTimerToolRounds = 4

// timerRounds buffers the log entries a turn's timer rounds produce. They
// are buffered rather than appended where they happen because the person's
// message has to precede them in the log and lands after the rounds run on
// both paths — after the reply waited, at the first delta streamed. Whoever
// runs the turn appends the message, flushes this, and only then appends the
// assistant's entry, so the log reads: person, timer events, answer.
type timerRounds struct {
	pending []store.Entry
}

// record holds one timer entry back for the flush.
func (t *timerRounds) record(e store.Entry) { t.pending = append(t.pending, e) }

// flush appends the recorded entries in order and empties what it managed
// to write. An error — a conversation deleted under the turn — leaves the
// failed entry and everything after it buffered: the caller either fails the
// turn outright (waited) or logs and lets the last flush before the final
// entry retry (streamed). A timer armed and unlogged is the failure the file
// header already accepts; a timer logged twice is not offered.
func (t *timerRounds) flush(st *store.Store, id string) error {
	for len(t.pending) > 0 {
		if _, err := st.Append(id, t.pending[0]); err != nil {
			return err
		}
		t.pending = t.pending[1:]
	}
	return nil
}

// resolveToolCalls answers the server-run calls of a reply — the timer tools
// and the orc.ai ticket commands alike, in this one loop — and lets the model
// speak again, until the reply says something it can end on or the round
// limit runs out.
//
// Both kinds resolve together because the turn's rules are the same for both:
// an offer outranks them, a batch is all-runnable or unrun, the round cap is
// one budget a model cannot stretch by mixing kinds, and every result — a
// timer's sentence, a ticket's rendered prose — comes back to the model as one
// tool message and to the log as one readable entry. Where the kinds differ
// is who runs a name (runTimerTool, Tickets.Call) and what the result is
// stored as (timerEntry, ticketCallResult), and that difference lives only
// inside the batch's dispatch.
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
//
// tl collects the log entries the successful calls produce; the caller owns
// one and flushes it after the person's message lands (see timerRounds).
// Every turn path passes a buffer; a nil one is a caller bug, not a mode.
// The entries then land in a private buffer that outlives nothing — quiet
// data loss — so the line below says so at the moment it becomes true, and
// the turn goes on working rather than dying over a missing slice.
//
// onAsk, when not nil, is handed every ask a gated call newly creates, at the
// moment the gate records it — the streamed turn's way of telling the live
// connection about the decision that just started, so a person watching the
// reply sees the ask without a refresh (stream.go writes the line; the
// waited and source-turn paths pass nil, having no live connection to tell,
// and their persons learn of asks from the meta the page reads). A nil onAsk
// changes nothing else about the turn: the ask is recorded, the refusal is
// said, and the bell (rung inside runTicketCommand) sounds whichever way this
// loop goes.
func (s *Server) resolveToolCalls(ctx context.Context, conversation, deviceZone string,
	tl *timerRounds, messages []transcript.Message, reply *model.Reply,
	again func(context.Context, []transcript.Message) (*model.Reply, error),
	onAsk func(store.PendingAction),
) (*model.Reply, error) {
	if tl == nil {
		s.warnf("conversation %s: a timer round ran with no log buffer; its timer events will not reach the log",
			conversation)
		tl = &timerRounds{}
	}
	if s.Timers == nil && s.Tickets == nil {
		// Neither server-run kind is wired: calls naming the tools become what
		// calls to a function this server never offered became — raw text,
		// plus the log line. Either wiring on its own resolves its own kind;
		// a timer call with no scheduler fails the gate below as a name not
		// run here, exactly as it did before the ticket tools existed.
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
			// An offer in the reply outranks the server-run calls of either
			// kind: the reply goes to the offer path unchanged, and the unrun
			// calls are named rather than silently taken or silently dropped —
			// above all the ticket commands, whose side effects live at orc.ai
			// and which no later answer to the question ever authorised.
			if unrun := s.serverRunNames(reply.ToolCalls); len(unrun) > 0 {
				hasTimer, hasTicket := s.callKinds(reply.ToolCalls)
				s.warnf("conversation %s: the model called ask_user beside %s; the offer stands, %s are not run",
					conversation, strings.Join(unrun, ", "), kindsPhrase(hasTimer, hasTicket))
			}
			return reply, nil
		}
		if !s.allServerCalls(reply.ToolCalls) {
			if names := s.serverRunNames(reply.ToolCalls); len(names) > 0 {
				// Server-run calls beside a call to some function nobody
				// offers: running the runnable half of a malformed call would
				// honour half a reply the model never finished making — and one
				// of those halves may be a write at orc.ai. The whole reply goes
				// to the existing not-an-offer path; this line says which half
				// was real.
				s.warnf("conversation %s: the model called %s; calls this server runs beside a call to a function "+
					"this server does not offer are not run", conversation, strings.Join(names, ", "))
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
			if model.IsTimerTool(call.Function.Name) {
				result, entry := s.runTimerTool(conversation, deviceZone, call)
				roundMsgs = append(roundMsgs, transcript.Message{
					Role:       "tool",
					Content:    result,
					ToolCallID: call.ID,
					Name:       call.Function.Name,
				})
				if entry != nil {
					// A call that changed something has a log entry to leave;
					// a read and a refusal have none, and neither says so here.
					tl.record(*entry)
				}
				continue
			}
			// A ticket command, gated: runTicketCommand judges it against
			// internal/approvals and either runs it — free reads and calls this
			// conversation holds a standing allow for included — or stops it, with
			// a tool result whose first words are `not executed` and an ask
			// waiting in the conversation for the person. A gated call never
			// reaches the endpoint. What does reach it is answered in prose
			// whatever happened — the rendered result, the local refusal of a
			// project or agent this endpoint does not list (made before a byte left
			// the process), or orc.ai's own reason — and it is made exactly once:
			// a write that failed may have landed, and repeating it on the model's
			// initiative would do orc.ai's work with nobody's authority. The prose
			// is a tool result here and a stored readable line there; an
			// unreachable orc.ai is a result the model tells the person about,
			// never a 502.
			//
			// When the gate records a NEW ask, onAsk is told before the next
			// model call is made: the streamed person learns of the decision mid-
			// turn rather than when the turn happens to end.
			text, asked := s.runTicketCommand(ctx, conversation, call)
			if asked != nil && onAsk != nil {
				onAsk(*asked)
			}
			roundMsgs = append(roundMsgs, transcript.Message{
				Role:       "tool",
				Content:    text,
				ToolCallID: call.ID,
				Name:       call.Function.Name,
			})
			ticketCallResult(tl, call, text)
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
	// line is what tells the log why a call is in it unanswered. The timer
	// sentence is kept for a run that was all timers — the phrase a reader of
	// this log knows — and the general one says the same fact for a mixed run.
	if timerOnlyCalls(reply.ToolCalls) {
		s.warnf("conversation %s: the model answered %d replies in a row with timer calls; "+
			"the turn ends here, and this last call is not run", conversation, maxTimerToolRounds)
		return reply, nil
	}
	s.warnf("conversation %s: the model answered %d replies in a row with calls this server runs; "+
		"the turn ends here, and this last call is not run", conversation, maxTimerToolRounds)
	return reply, nil
}

// runTimerTool executes one timer call and returns the tool result text:
// the scheduler's answer on success, the scheduler's or the parser's refusal
// on failure, each naming what it refused and why. The refusal goes back to
// the model rather than out to the person because the model is who asked; a
// refused set_timer is a turn that says "that duration is past the 24-hour
// limit", and the endpoint never sees a failure it could act on better than
// the assistant can.
//
// The second return is the entry a successful call leaves in the log: a set
// or cancel that armed or removed something has a timer envelope to record,
// with the result text as its content — the same words the model heard.
// A refusal or a read (list_timers) changed nothing and returns nil: the log
// records what happened, not what was asked.
func (s *Server) runTimerTool(conversation, deviceZone string, call transcript.ToolCall) (string, *store.Entry) {
	switch call.Function.Name {
	case model.SetTimer:
		d, label, err := model.ParseSetTimer(call)
		if err != nil {
			return err.Error(), nil
		}
		t, err := s.Timers.Set(conversation, label, d)
		if err != nil {
			return err.Error(), nil
		}
		out := fmt.Sprintf("timer set: id %s, label %q, rings at %s UTC. Tell the person both the id and the deadline.",
			t.ID, t.Label, t.Deadline.UTC().Format(time.RFC3339))
		return out, timerEntry(store.TimerSet, t, out)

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
			return err.Error(), nil
		}
		loc, zoneName, src, err := timers.ResolveZone(zoneArg, deviceZone)
		if err != nil {
			return err.Error(), nil
		}
		r := timers.ResolveLocal(loc, wall)
		t, err := s.Timers.SetReminder(conversation, label, r.Instant, zoneName, src)
		if err != nil {
			return err.Error(), nil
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
		return out, timerEntry(store.TimerSet, t, out)

	case model.CancelTimer:
		id, err := model.ParseCancelTimer(call)
		if err != nil {
			return err.Error(), nil
		}
		t, err := s.Timers.Cancel(id)
		if err != nil {
			return err.Error(), nil
		}
		out := fmt.Sprintf("%s %s cancelled: it had been set to ring at %s UTC with label %q.",
			kindWord(t.Kind), t.ID, t.Deadline.UTC().Format(time.RFC3339), t.Label)
		return out, timerEntry(store.TimerCancelled, t, out)

	case model.ListTimers:
		if err := model.ParseListTimers(call); err != nil {
			return err.Error(), nil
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
			return fmt.Sprintf("list_timers: internal error: %v", err), nil
		}
		// A read. Nothing changed, so the log gains nothing: a list_timers is
		// not a moment in the conversation's history, and an entry per glance
		// would make the log a transcript of the model looking at things.
		return string(b), nil
	}

	// Unreachable through allTimerCalls; a switch with no default is how a
	// fourth timer tool becomes a compile-visible decision here.
	return fmt.Sprintf("%s: this server cannot run that call", call.Function.Name), nil
}

// timerEntry is the log line a successful timer mutation leaves: the timer's
// envelope — id, kind, label, deadline, and for a reminder the zone and its
// source — with the tool result the model heard as the entry's content, so
// the log holds one readable sentence beside the fields the projection and
// the front end read. The fired entry joins this set entry through
// TimerID the way an answer joins its offer; the projection closes the
// round-trip with it (see transcript.Project).
func timerEntry(ev store.TimerEvent, t timers.Timer, result string) *store.Entry {
	e := &store.Entry{
		Role:          store.RoleTimer,
		Author:        store.AuthorApp,
		TimerEvent:    ev,
		TimerID:       t.ID,
		TimerKind:     kindWord(t.Kind),
		TimerLabel:    t.Label,
		TimerDeadline: t.Deadline.UTC().Format(time.RFC3339),
		// A countdown was read in no zone, so its row carries none and these
		// are empty for it — omitempty keeps them out of the stored JSON, the
		// same shape the fired entry of a countdown has (see timers.fire).
		TimerZone:       t.Zone,
		TimerZoneSource: string(t.ZoneSource),
		Content:         result,
	}
	return e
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

// timerOnlyCalls reports whether every call of a reply names a timer tool.
// It is asked only of a reply the gate already found to be all server-run
// calls, and it keeps the round-limit sentence as specific as it was before
// the ticket kinds joined the loop: "timer calls" when the whole run really
// was timers, "calls this server runs" when it was not.
func timerOnlyCalls(calls []transcript.ToolCall) bool {
	for _, c := range calls {
		if !model.IsTimerTool(c.Function.Name) {
			return false
		}
	}
	return len(calls) > 0
}
