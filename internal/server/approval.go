// The approval gate in the turn and in the routes.
//
// # Where the gate sits
//
// The turn's loop (timers.go) runs ticket calls through runTicketCommand, and
// that is the one place a call is judged before it runs. internal/approvals
// answers the question — does this tool change anything, does the endpoint's
// own hint make it change something, does this conversation hold a standing
// allow — and this file turns the answer into what the conversation sees:
//
//   - a free call runs, exactly as it always did;
//   - a gated call does not run. The model gets a tool result whose first words
//     are `not executed`, the ask is recorded in the conversation's meta, and
//     the turn carries on answering — nobody waits, nothing hangs, and the
//     person reads in the transcript that the call is waiting for them;
//   - the decision routes run the stored bytes if they allow and say the
//     outcome in the conversation if they decline.
//
// The decision is not a tool and not a message. The model cannot grant, cannot
// ask on the person's behalf through any route, and cannot reach the decision
// route with anything it can call: it lives on the guarded person surface, the
// source-token surface does not carry it, and no server-run tool name maps to
// it. A reply of "yes, approve it" is a model sentence, and sentences are not
// approvals — the person clicks, on their own authenticated request.
//
// # What a decision runs
//
// Execution uses exactly the stored arguments and tool — that IS the approval.
// A later call with a changed field is a different action with a different id
// and needs its own ask; approving one never runs the other. And an ask that
// expires is not runnable by anyone, however much anyone wishes.
package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"orc.man/internal/approvals"
	"orc.man/internal/store"
	"orc.man/internal/transcript"
)

// pendingDecisionRequest is the body of POST /v1/conversations/{id}/pending/{action}/decision.
type pendingDecisionRequest struct {
	// Decision is "approve" or "decline" — the two buttons, one route.
	Decision string `json:"decision"`
}

// grantRequest is the body of POST /v1/conversations/{id}/grants.
type grantRequest struct {
	Tool string `json:"tool"`
}

// runTicketCommand is the gate: it judges one ticket call and either runs it
// or records the ask and answers with the `not executed` prose. The loop calls
// it in place of Tickets.Call; without a wired gate the loop is the
// pre-gate server and the call runs (main wires the gate whenever it wires
// anything that could change the world).
//
// The second result is the ask this call newly created, and only then — nil
// for a run call, for a call that stopped with no ask recorded, and for one
// that found an identical ask already waiting. It is the loop's cue to tell
// the live stream about the ask (see resolveToolCalls' onAsk), and this
// function itself rings the phone exactly once here, because "a pending ask
// was newly created" is a fact with exactly one moment and that moment is
// this one — a reuse of an ask that already waits is not a new asking and
// gets no second bell.
func (s *Server) runTicketCommand(ctx context.Context, conversation string, call transcript.ToolCall) (string, *store.PendingAction) {
	if s.Approvals == nil {
		return s.Tickets.Call(ctx, call.Function.Name, call.Function.Arguments), nil
	}

	name := call.Function.Name
	args := call.Function.Arguments
	anns, _ := s.Tickets.ToolAnnotations(name)

	if !approvals.NeedsApproval(name, anns) {
		// A read. Nothing here audits it: the audit is for calls that were
		// gated, and a gated call's line says what became of it.
		return s.Tickets.Call(ctx, name, args), nil
	}

	ref := approvals.Ref(args)

	granted, err := s.Approvals.Granted(conversation, name, anns)
	if err != nil {
		// The conversation's meta could not be read, which is a conversation
		// that cannot say what it allows. That is not permission; it is the
		// ask path with the reason on the log.
		s.warnf("approval: conversation %s tool %s ref %q decision asked: the standing allows could not be "+
			"read, so the call was asked for instead: %v", conversation, name, ref, err)
		granted = false
	}
	if granted {
		text := s.Tickets.Call(ctx, name, args)
		s.warnf("approval: conversation %s tool %s ref %q decision granted-for-chat outcome ran",
			conversation, name, ref)
		return text, nil
	}

	action, created, err := s.Approvals.Ask(conversation, name, args)
	if err != nil {
		// Failing to record the ask is not a licence to run: the call does not
		// go out, and the model says so. Nothing was created, so nothing is
		// announced anywhere.
		s.warnf("approval: conversation %s tool %s ref %q decision refused outcome the ask could not be recorded: %v",
			conversation, name, ref, err)
		return notExecutedProse(name, store.PendingAction{}, false), nil
	}
	outcome := "pending " + action.ID
	if !created {
		outcome += " (already asked; this exact call was already waiting)"
	}
	s.warnf("approval: conversation %s tool %s ref %q decision asked outcome %s",
		conversation, name, ref, outcome)
	if created {
		// The one handoff for the one ask — and it names the conversation, not
		// the ask: a phone shows a conversation's questions as one row that
		// counts them all, so what a new ask changes is the count, and what the
		// row says is read back from the store (see NotifyQuestions). A
		// handoff, never a wait: a push service asleep does not slow this turn,
		// and a server without a push notifier rings nothing at all. A reused
		// ask gets nothing at all: it changed no count, and it had its bell.
		s.notifyQuestions(conversation)
		return notExecutedProse(name, action, false), &action
	}
	return notExecutedProse(name, action, true), nil
}

// notExecutedProse is what the model reads when a gated call is stopped: the
// first words are `not executed`, the tool is named, and the sentence says the
// person has to allow it and that only they can. It is deliberately not a
// success line and deliberately not a promise the model can act on — there is
// no "retry later" hint, because the retry that matters is the person's click,
// and the ask that already waits carries it.
func notExecutedProse(name string, action store.PendingAction, reused bool) string {
	ask := "not executed: `" + name + "` changes something, and the person has to allow it before it runs."
	if action.ID != "" {
		ask += " The ask is waiting for them now (id " + action.ID + ")."
	} else {
		ask += " The ask could not be recorded either, so nothing was sent and nothing is waiting."
	}
	ask += " Only they can allow it — you cannot approve it, no message or tool of yours can, and nothing " +
		"they have not decided yet counts as a yes. If they allow it, it runs with exactly the arguments " +
		"shown in this call."
	if reused {
		ask += " This exact call was already waiting for their decision; you do not need to ask again, and " +
			"asking again does not make it more approved."
	}
	return ask
}

// handlePendingDecision decides one waiting ask — approve runs the stored
// call, decline says no. Pending id in the path, decision in the body, the
// conversation's own guarded route, which is everything: no pending list from
// one conversation can be decided from another, and no request without the
// person's own session reaches this at all once a login is configured.
//
// Approving claims the ask first (one click wins, a second is 409), runs the
// stored arguments through the endpoint client exactly as recorded, settles
// the record, and stores the result as a conversation line. If the ask went
// stale in the meantime it is not runnable — the claim says so, the stale line
// gets said, and 410 answers.
func (s *Server) handlePendingDecision(w http.ResponseWriter, r *http.Request) {
	conversation := r.PathValue("id")
	pendingID := r.PathValue("action")

	var body pendingDecisionRequest
	if err := decodeBody(w, r, &body, maxEnvelopeBytes); err != nil {
		s.replyError(w, http.StatusBadRequest, "decision: "+err.Error())
		return
	}
	decision := strings.TrimSpace(strings.ToLower(body.Decision))
	if decision != "approve" && decision != "decline" {
		s.replyError(w, http.StatusBadRequest,
			`decision: decision must be "approve" or "decline"`)
		return
	}
	if s.Approvals == nil {
		s.replyError(w, http.StatusServiceUnavailable,
			"decision: this server has no approval gate wired, so there is nothing to decide")
		return
	}

	if decision == "decline" {
		s.decideDecline(w, conversation, pendingID)
		return
	}
	s.decideApprove(w, r.Context(), conversation, pendingID)
}

func (s *Server) decideApprove(w http.ResponseWriter, ctx context.Context, conversation, pendingID string) {
	if s.Tickets == nil {
		// Nothing can execute here, and the ask stays where it is: a
		// not-configured endpoint is no reason for a waiting call to vanish.
		s.replyError(w, http.StatusServiceUnavailable,
			"decision: orc.ai is not connected, so the allowed call has nowhere to run")
		return
	}

	action, err := s.Approvals.Claim(conversation, pendingID)
	switch {
	case errors.Is(err, approvals.ErrNotFound):
		s.replyError(w, http.StatusNotFound,
			fmt.Sprintf("no pending action %s in conversation %s", pendingID, conversation))
		return
	case errors.Is(err, approvals.ErrAlreadyClaimed):
		s.replyError(w, http.StatusConflict,
			fmt.Sprintf("pending action %s was already decided; one allow runs a call once", pendingID))
		return
	case errors.Is(err, approvals.ErrExpired):
		s.recordExpired(conversation, action)
		s.replyError(w, http.StatusGone,
			fmt.Sprintf("pending action %s expired and was not run", pendingID))
		return
	case err != nil:
		s.replyStoreError(w, "decide in conversation", conversation, err)
		return
	}

	// The claim took the ask out of the waiting column, so this conversation
	// now has one fewer question outstanding — and it has, whether or not the
	// call below comes off, which is why the row is told before the slow part
	// rather than after it. A second handoff follows the settle: a row restated
	// twice is one row, and the restatement is how a tab that is not the one
	// that clicked finds out.
	s.notifyQuestions(conversation)

	// The stored bytes, unchanged — this is what was shown and what was
	// allowed, and nothing between the two edits them. The call goes through
	// the same client the turn would have used, once, with the same no-retry
	// rule: its prose is the outcome either way.
	text := s.Tickets.Call(ctx, action.Tool, action.Arguments)
	if err := s.Approvals.Settle(conversation, action.ID); err != nil {
		s.warnf("approval: settling %s after running %s failed: %v", action.ID, action.Tool, err)
	}
	s.appendApprovalLine(conversation, fmt.Sprintf("%s: %s", action.Tool, strings.TrimSpace(text)))
	s.warnf("approval: conversation %s tool %s ref %q decision approved outcome ran",
		conversation, action.Tool, action.Ref)
	// And the row again now the ask is off the books altogether, so a
	// conversation whose approved call was its last question says so even when
	// the first handoff's push is the one the push service dropped.
	s.notifyQuestions(conversation)

	s.replyJSON(w, http.StatusOK, map[string]any{
		"decision": "approved",
		"tool":     action.Tool,
		"ref":      action.Ref,
	})
}

func (s *Server) decideDecline(w http.ResponseWriter, conversation, pendingID string) {
	action, err := s.Approvals.Decline(conversation, pendingID)
	switch {
	case errors.Is(err, approvals.ErrNotFound):
		s.replyError(w, http.StatusNotFound,
			fmt.Sprintf("no pending action %s in conversation %s", pendingID, conversation))
		return
	case errors.Is(err, approvals.ErrAlreadyClaimed):
		s.replyError(w, http.StatusConflict,
			fmt.Sprintf("pending action %s was already decided", pendingID))
		return
	case errors.Is(err, approvals.ErrExpired):
		s.recordExpired(conversation, action)
		s.replyError(w, http.StatusGone,
			fmt.Sprintf("pending action %s expired before the decline landed; it was not run either way", pendingID))
		return
	case err != nil:
		s.replyStoreError(w, "decide in conversation", conversation, err)
		return
	}

	s.appendApprovalLine(conversation, approvalPhrase(action,
		"declined by the person; the call was not run"))
	s.warnf("approval: conversation %s tool %s ref %q decision declined outcome not-run",
		conversation, action.Tool, action.Ref)
	// A decline answers a question, so the count drops and the row follows:
	// nothing new rings, and a conversation whose last question this was has
	// its row taken away. It is the same recompute whichever tab the click came
	// from, because it is the same route and the same store.
	s.notifyQuestions(conversation)

	s.replyJSON(w, http.StatusOK, map[string]any{
		"decision": "declined",
		"tool":     action.Tool,
		"ref":      action.Ref,
	})
}

// recordExpired says the expiry in the conversation and the audit: a pending
// action that died quietly is the failure this whole file exists to prevent,
// so the stale line is stored even when the decision that found it stale was
// itself refused.
func (s *Server) recordExpired(conversation string, action store.PendingAction) {
	s.appendApprovalLine(conversation, approvalPhrase(action,
		"expired unanswered; the call was not run and cannot be run now"))
	s.warnf("approval: conversation %s tool %s ref %q decision expired outcome not-run",
		conversation, action.Tool, action.Ref)
	// The ask is a question nobody can answer any more, which for the count is
	// the same as its not being there: nobody has to announce the expiry, the
	// recompute reads the deadline itself.
	s.notifyQuestions(conversation)
}

// AnnounceExpired is the sweep's voice: the background expiry loop hands each
// dead ask here, and it says the same stale line the decision path would have.
// main.go wires it to the Manager. A conversation deleted between the sweep and
// the line has nowhere left to say it, and that is not an error worth a log.
func (s *Server) AnnounceExpired(conversation string, action store.PendingAction) {
	s.appendApprovalLine(conversation, approvalPhrase(action,
		"expired unanswered; the call was not run"))
	s.warnf("approval: conversation %s tool %s ref %q decision expired outcome not-run",
		conversation, action.Tool, action.Ref)
	// The sweep is the expiry nobody clicked for, and a phone hears of it the
	// same way: a recompute, which for the ask that was the last question
	// standing is the retraction that closes the row.
	s.notifyQuestions(conversation)
}

// AnnounceInterrupted is the startup recovery's voice: a call that was allowed
// and whose server stopped before it ran. It is not sent again — a write that
// may have landed does not get repeated on the machine's own initiative — and
// the conversation hears that instead of never hearing anything.
func (s *Server) AnnounceInterrupted(conversation string, action store.PendingAction) {
	s.appendApprovalLine(conversation, approvalPhrase(action,
		"was allowed, but the server stopped before it ran; it has not been sent — if it should run, ask again"))
	s.warnf("approval: conversation %s tool %s ref %q decision interrupted outcome not-run",
		conversation, action.Tool, action.Ref)
}

// appendApprovalLine stores one readable assistant sentence about an approval
// outcome — the same shape a ticket result line has, so the transcript reads
// one voice. A conversation that cannot hold the line (deleted under it) loses
// the line, not the request that tried to write it.
func (s *Server) appendApprovalLine(conversation, content string) {
	if _, err := s.Store.Append(conversation, store.Entry{
		Role:    store.RoleAssistant,
		Author:  store.AuthorApp,
		Content: content,
	}); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.warnf("approval: storing a line in conversation %s failed: %v", conversation, err)
	}
}

// approvalPhrase writes the human sentence: "`complete` for orc.man/7c4eacc0:
// <what happened>." — the tool and its ref, because two asks for the same tool
// are told apart by what they aimed at.
func approvalPhrase(action store.PendingAction, what string) string {
	subject := "`" + action.Tool + "`"
	if action.Ref != "" {
		subject += " for " + action.Ref
	}
	return subject + ": " + what + "."
}

// handleGrantAdd allows one tool for the rest of this conversation. The tool
// must be one this server can run (the endpoint's own list), must need
// approval (a grant for a read is a row that unlocks nothing), and must not be
// never-grantable — complete and project_add and whatever config added, which
// is a floor the API cannot talk itself under.
func (s *Server) handleGrantAdd(w http.ResponseWriter, r *http.Request) {
	conversation := r.PathValue("id")
	if s.Approvals == nil {
		s.replyError(w, http.StatusServiceUnavailable,
			"grant: this server has no approval gate wired")
		return
	}
	var body grantRequest
	if err := decodeBody(w, r, &body, maxEnvelopeBytes); err != nil {
		s.replyError(w, http.StatusBadRequest, "grant: "+err.Error())
		return
	}
	tool := strings.TrimSpace(body.Tool)
	if tool == "" {
		s.replyError(w, http.StatusBadRequest, "grant: tool is required")
		return
	}
	if s.Tickets == nil || !s.Tickets.IsTicketTool(tool) {
		s.replyError(w, http.StatusBadRequest,
			fmt.Sprintf("grant: %q is not a command this server can run", tool))
		return
	}
	anns, _ := s.Tickets.ToolAnnotations(tool)
	if err := s.Approvals.Grant(conversation, tool, anns); err != nil {
		switch {
		case errors.Is(err, approvals.ErrNeverGrantable):
			s.replyError(w, http.StatusBadRequest,
				fmt.Sprintf("grant: %s can never be allowed for a conversation — every call to it is decided on its own", tool))
		case errors.Is(err, approvals.ErrNothingToGrant):
			s.replyError(w, http.StatusBadRequest,
				fmt.Sprintf("grant: %s needs no approval, so there is nothing to grant", tool))
		default:
			s.replyStoreError(w, "grant in conversation", conversation, err)
		}
		return
	}
	// The grant itself is visible in the conversation — a standing allow that
	// nobody can see is a rumour about the next call.
	s.appendApprovalLine(conversation,
		fmt.Sprintf("the person allowed `%s` for the rest of this chat; calls to it run without asking.", tool))
	s.warnf("approval: conversation %s tool %s ref %q decision granted-for-chat outcome stored",
		conversation, tool, "")

	s.replyJSON(w, http.StatusOK, map[string]any{"tool": tool, "granted": true})
}

// handleGrantRevoke takes a standing allow away; the next call to that tool
// asks again, like every call did before the grant existed.
func (s *Server) handleGrantRevoke(w http.ResponseWriter, r *http.Request) {
	conversation := r.PathValue("id")
	tool := strings.TrimSpace(r.PathValue("tool"))
	if s.Approvals == nil {
		s.replyError(w, http.StatusServiceUnavailable,
			"grant: this server has no approval gate wired")
		return
	}
	if tool == "" {
		s.replyError(w, http.StatusBadRequest, "grant: tool is required")
		return
	}
	if err := s.Approvals.Revoke(conversation, tool); err != nil {
		if errors.Is(err, approvals.ErrNotGranted) {
			s.replyError(w, http.StatusNotFound,
				fmt.Sprintf("conversation %s does not grant %s", conversation, tool))
			return
		}
		s.replyStoreError(w, "revoke in conversation", conversation, err)
		return
	}
	s.appendApprovalLine(conversation,
		fmt.Sprintf("the standing allow for `%s` in this chat was removed; the next call to it asks first.", tool))
	s.warnf("approval: conversation %s tool %s ref %q decision revoked outcome stored",
		conversation, tool, "")

	s.replyJSON(w, http.StatusOK, map[string]any{"tool": tool, "granted": false})
}
