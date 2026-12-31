// Package approvals is the one place that decides which tools change anything,
// and the keeper of the asks that decision produces.
//
// The question it answers is asked once and answered everywhere: does running
// this tool send a change into the world? The answer is a table of the names
// known to read and a default — anything not on that table changes things,
// including tools this file has never heard of, including the fifteenth command
// an endpoint adds next week. Being unknown is not being trusted.
//
// The table holds the endpoint's read commands: the ones whose whole effect is
// an answer. Everything else — complete, project_add, task_remove, task_cancel,
// approve, task_send, and every write yet to be listed — needs the person's
// allow before a byte of it leaves.
//
// # The asks
//
// A gated call does not run; it becomes a PendingAction in the conversation's
// own meta, and this package owns that lifecycle: ask, list, claim for
// execution, decline, expire, grant, revoke. The record lives in store.Meta
// because it belongs to exactly one conversation — restart-proof, deleted with
// the conversation, and every mutation goes through Store.UpdateMeta, which
// holds that conversation's lock, so two decisions on the same pending id
// serialise here rather than at every caller.
//
// What deciding means — executing the call, saying so in the conversation, the
// audit line — is the server's, because the words and the routes are its.
// This package keeps the state honest: a waiting ask can be claimed exactly
// once, an expired one cannot be claimed at all, and a grant for a
// never-grantable tool cannot exist.
package approvals

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"orc.man/internal/store"
)

// Pending-state values for store.PendingAction.State. A state this package did
// not write reads as waiting: an ask whose state nobody recognises has not been
// claimed by anything this code knows, and the safe read of "maybe claimed" on
// a record that still waits in the list is to leave it claimable exactly once —
// the claim itself is what the lock makes exclusive.
const (
	StateWaiting = "waiting"
	StateRunning = "running"
)

// DefaultAskExpiry is how long an unanswered ask stays runnable when nothing
// configures otherwise. Long enough that a person who steps away can come back
// and decide; short enough that a stale ask is not a landmine.
const DefaultAskExpiry = 30 * time.Minute

// sweepEvery is how often the background loop checks for expired asks. Expiry
// is enforced at decision time regardless — a claim past the deadline fails —
// so this only paces when the conversation's stale line gets said.
const sweepEvery = time.Minute

// readOnlyTools is the table of endpoint commands whose whole effect is an
// answer. It is deliberately short and named one by one: the question "does
// this change anything" is answered by NOT being here, so the cost of a mistake
// is asymmetric — a write wrongly listed here runs ungated, an unknown tool
// wrongly omitted merely asks first.
//
// watch blocks for as long as it watches and mutates nothing; it belongs here.
var readOnlyTools = map[string]bool{
	"status":       true,
	"task_show":    true,
	"watch":        true,
	"agents":       true,
	"project_list": true,
	"file_read":    true,
	"file_grep":    true,
}

// ChangesThings reports whether running name is a change the person must allow.
// It is the single question this package exists for; every gate reads it, and
// the default for any name not in the table is true.
func ChangesThings(name string) bool { return !readOnlyTools[name] }

// Annotations is what MCP's tools/list may carry beside a tool's name: the
// server's hints about what calling it does. Every hint is a pointer because
// the honest third answer — the endpoint said nothing — is not the same as a
// hint that reads false, and this package must be able to tell those apart.
type Annotations struct {
	ReadOnlyHint    *bool
	DestructiveHint *bool
	IdempotentHint  *bool
	OpenWorldHint   *bool
}

// ParseAnnotations reads the annotations object of one tools/list entry. It is
// forgiving by design: an endpoint that spells the hints badly or not at all
// must still be usable, and hints are an opinion layered on the table, never a
// replacement for it. A nil or broken object is the zero Annotations — no
// opinion at all.
func ParseAnnotations(raw []byte) Annotations {
	if len(raw) == 0 {
		return Annotations{}
	}
	var a struct {
		ReadOnlyHint    *bool `json:"readOnlyHint"`
		DestructiveHint *bool `json:"destructiveHint"`
		IdempotentHint  *bool `json:"idempotentHint"`
		OpenWorldHint   *bool `json:"openWorldHint"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return Annotations{}
	}
	return Annotations{
		ReadOnlyHint:    a.ReadOnlyHint,
		DestructiveHint: a.DestructiveHint,
		IdempotentHint:  a.IdempotentHint,
		OpenWorldHint:   a.OpenWorldHint,
	}
}

// ClaimsReadOnly says the endpoint marked this tool readOnlyHint: true.
func (a Annotations) ClaimsReadOnly() bool {
	return a.ReadOnlyHint != nil && *a.ReadOnlyHint
}

// ClaimsDestructive says the endpoint marked this tool destructiveHint: true.
func (a Annotations) ClaimsDestructive() bool {
	return a.DestructiveHint != nil && *a.DestructiveHint
}

// NeedsApproval is the gate's whole question: does calling name require the
// person's allow? The table answers first; the endpoint's hints can only ever
// tighten the answer, never loosen it. A destructiveHint on a name the table
// calls read forces approval; a readOnlyHint on a name the table calls a write
// changes nothing (see ContradictsKnownWrite).
func NeedsApproval(name string, a Annotations) bool {
	return ChangesThings(name) || a.ClaimsDestructive()
}

// ContradictsKnownWrite reports the case worth a log line: the endpoint claims
// a tool is read-only that this client's table knows is a write. The claim is
// refused — the ask stays — but saying nothing about a server quietly
// reclassifying complete as harmless is not an option either.
func ContradictsKnownWrite(name string, a Annotations) bool {
	return a.ClaimsReadOnly() && ChangesThings(name)
}

// DefaultNeverGrantable are the tools no per-conversation grant ever covers:
// the ones where "allow this for the rest of the chat" would let one click
// authorise an unlimited supply of merges or new projects. Config can add to
// the set; nothing takes from it.
var DefaultNeverGrantable = []string{"complete", "project_add"}

// Errors the decision routes turn into answers.
var (
	// ErrNotFound: no ask with that id is waiting in that conversation.
	ErrNotFound = errors.New("approvals: no pending action with that id")
	// ErrAlreadyClaimed: the ask exists and someone decided it already — a
	// second approve on the same id never means a second execution.
	ErrAlreadyClaimed = errors.New("approvals: that pending action was already decided")
	// ErrExpired: the ask is still listed but past its deadline; it is not
	// runnable and never will be again.
	ErrExpired = errors.New("approvals: that pending action has expired")
	// ErrNeverGrantable: the tool is on the set no conversation grant covers.
	ErrNeverGrantable = errors.New("approvals: that tool can never be granted for a conversation")
	// ErrNothingToGrant: the tool needs no approval anyway, so a grant for it
	// would be a row that unlocks nothing.
	ErrNothingToGrant = errors.New("approvals: that tool needs no approval, so there is nothing to grant")
	// ErrNotGranted: no grant by that name existed to revoke.
	ErrNotGranted = errors.New("approvals: that tool is not granted in this conversation")
)

// Manager is the ask-keeper over one conversation store. The zero value is not
// usable; call New. Every method is safe for concurrent use — the store holds
// each conversation's lock across every read-modify-write done here.
type Manager struct {
	Store *store.Store

	// Expiry is how long a fresh ask stays runnable. Zero means
	// DefaultAskExpiry.
	Expiry time.Duration

	// Now reads the clock; tests set it. Defaults to time.Now.
	Now func() time.Time

	// Warn receives the audit and notice lines. Defaults to log.Printf.
	Warn func(format string, v ...any)

	// OnExpired is called for each ask the sweep found dead, so the server can
	// say the stale line in its conversation. It is called from the sweep
	// loop, never from a request.
	OnExpired func(conversation string, action store.PendingAction)

	// OnInterrupted is called by RecoverInterrupted for each allowed call the
	// previous process left mid-flight, so the server can say so in its
	// conversation. It is called at startup, before anything is served.
	OnInterrupted func(conversation string, action store.PendingAction)

	never map[string]bool
}

// New returns a Manager over st. extraNever joins DefaultNeverGrantable (the
// config's additions); expiry of zero is DefaultAskExpiry.
func New(st *store.Store, expiry time.Duration, extraNever []string) *Manager {
	m := &Manager{Store: st, Expiry: expiry, never: map[string]bool{}}
	for _, name := range DefaultNeverGrantable {
		m.never[name] = true
	}
	for _, name := range extraNever {
		if name = strings.TrimSpace(name); name != "" {
			m.never[name] = true
		}
	}
	return m
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

// Current reads the manager's clock. Readers that must agree with the gate —
// the conversation GET, which drops dead asks from what it shows — ask it
// rather than reaching past the manager to their own time, so a manager with a
// set clock and a server reading the wall do not disagree about what is dead.
func (m *Manager) Current() time.Time { return m.now() }

func (m *Manager) expiry() time.Duration {
	if m.Expiry > 0 {
		return m.Expiry
	}
	return DefaultAskExpiry
}

func (m *Manager) warnf(format string, v ...any) {
	if m.Warn != nil {
		m.Warn(format, v...)
		return
	}
	log.Printf(format, v...)
}

// NeverGrantable reports whether name is on the set no grant covers — the
// defaults plus whatever config added.
func (m *Manager) NeverGrantable(name string) bool { return m.never[strings.TrimSpace(name)] }

// Ask records that a call to tool with arguments is waiting for the person, and
// returns the record. An identical call already waiting — same tool, the exact
// same argument bytes — is reused rather than asked twice: the person deciding
// one ask decides that exact call, and a pile of identical rows asks them the
// same question over and over. The second result says whether this call created
// the ask.
//
// Recording nothing is not an option: a store failure comes back as an error
// and the caller must not run the call. Failing to ask means failing to run.
func (m *Manager) Ask(conversation, tool, arguments string) (store.PendingAction, bool, error) {
	now := m.now()
	var (
		out     store.PendingAction
		created bool
	)
	err := m.Store.UpdateMeta(conversation, func(meta *store.Meta) error {
		for i := range meta.PendingActions {
			a := &meta.PendingActions[i]
			if a.Tool == tool && a.Arguments == arguments && a.State == StateWaiting && now.Before(a.Expires) {
				out = *a
				return nil
			}
		}
		fresh := store.PendingAction{
			ID:           store.NewID(),
			Tool:         tool,
			Arguments:    arguments,
			Ref:          Ref(arguments),
			Conversation: conversation,
			Created:      now.UTC(),
			Expires:      now.Add(m.expiry()).UTC(),
			State:        StateWaiting,
		}
		meta.PendingActions = append(meta.PendingActions, fresh)
		out = fresh
		created = true
		return nil
	})
	if err != nil {
		return store.PendingAction{}, false, err
	}
	return out, created, nil
}

// List returns the asks still outstanding in a conversation — waiting and
// running both — in the order they were asked, with the dead already past
// dropped: an expired ask is not "still outstanding" and should not render as
// a button. It does not rewrite anything; the sweep is what says the stale
// line, so a GET stays a GET.
func (m *Manager) List(conversation string) ([]store.PendingAction, error) {
	meta, err := m.Store.GetMeta(conversation)
	if err != nil {
		return nil, err
	}
	return StillRunnable(meta.PendingActions, m.now()), nil
}

// StillRunnable reports the asks a reader should be shown: running ones — the
// decision is already made and the call is in flight — and waiting ones whose
// deadline has not passed. The sweep is a minute-level cleaner and the
// deadline is the real gate, so both the list route and the conversation GET
// answer from this filter rather than from raw rows: an ask nobody can run any
// more must not be offered for an answer, expired or not yet swept.
func StillRunnable(as []store.PendingAction, now time.Time) []store.PendingAction {
	var out []store.PendingAction
	for _, a := range as {
		if a.State == StateRunning || now.Before(a.Expires) {
			out = append(out, a)
		}
	}
	return out
}

// Claim takes a waiting ask for execution: exactly one caller moves it from
// waiting to running, and the record returned carries the exact arguments to
// run. ErrNotFound for an id that is not there, ErrAlreadyClaimed when someone
// got there first (including this caller's own double click), and ErrExpired
// past the deadline — an expired ask is removed here so the caller can say the
// stale line once.
func (m *Manager) Claim(conversation, id string) (store.PendingAction, error) {
	var (
		out store.PendingAction
		err error
	)
	setErr := m.Store.UpdateMeta(conversation, func(meta *store.Meta) error {
		out, err = m.claimLocked(meta, conversation, id)
		return nil
	})
	if setErr != nil {
		return store.PendingAction{}, setErr
	}
	return out, err
}

func (m *Manager) claimLocked(meta *store.Meta, conversation, id string) (store.PendingAction, error) {
	now := m.now()
	for i := range meta.PendingActions {
		a := &meta.PendingActions[i]
		if a.ID != id {
			continue
		}
		if a.State != StateWaiting {
			return *a, ErrAlreadyClaimed
		}
		if !now.Before(a.Expires) {
			meta.PendingActions = append(meta.PendingActions[:i], meta.PendingActions[i+1:]...)
			return *a, ErrExpired
		}
		a.State = StateRunning
		return *a, nil
	}
	return store.PendingAction{}, ErrNotFound
}

// Settle removes an ask that finished running. The execution's line in the log
// is what remains of it.
func (m *Manager) Settle(conversation, id string) error {
	return m.Store.UpdateMeta(conversation, func(meta *store.Meta) error {
		for i := range meta.PendingActions {
			if meta.PendingActions[i].ID == id {
				meta.PendingActions = append(meta.PendingActions[:i], meta.PendingActions[i+1:]...)
				return nil
			}
		}
		return nil // raced with a sweep or a delete; nothing left to settle
	})
}

// Decline removes a waiting ask unrun: the person said no. Same claim rules as
// approval — one decision, no reviving an expired ask, nothing to decline
// twice.
func (m *Manager) Decline(conversation, id string) (store.PendingAction, error) {
	var (
		out store.PendingAction
		err error
	)
	setErr := m.Store.UpdateMeta(conversation, func(meta *store.Meta) error {
		out, err = m.removeWaitingLocked(meta, conversation, id)
		return nil
	})
	if setErr != nil {
		return store.PendingAction{}, setErr
	}
	return out, err
}

func (m *Manager) removeWaitingLocked(meta *store.Meta, conversation, id string) (store.PendingAction, error) {
	now := m.now()
	for i := range meta.PendingActions {
		a := &meta.PendingActions[i]
		if a.ID != id {
			continue
		}
		if a.State != StateWaiting {
			return *a, ErrAlreadyClaimed
		}
		meta.PendingActions = append(meta.PendingActions[:i], meta.PendingActions[i+1:]...)
		if !now.Before(a.Expires) {
			return *a, ErrExpired
		}
		return *a, nil
	}
	return store.PendingAction{}, ErrNotFound
}

// Grants lists the tool names this conversation may run without asking.
func (m *Manager) Grants(conversation string) ([]string, error) {
	meta, err := m.Store.GetMeta(conversation)
	if err != nil {
		return nil, err
	}
	return append([]string(nil), meta.Grants...), nil
}

// Granted reports whether tool may run in this conversation without asking:
// a grant must exist, the tool must need approval at all (the table and the
// endpoint's hints together, so a grant for a name that needs no approval is
// inert), and it must not be never-grantable — a tool added to that set by
// config outranks any grant made before the addition, which is the whole point
// of the set.
func (m *Manager) Granted(conversation, tool string, a Annotations) (bool, error) {
	if !NeedsApproval(tool, a) || m.NeverGrantable(tool) {
		return false, nil
	}
	meta, err := m.Store.GetMeta(conversation)
	if err != nil {
		return false, err
	}
	return containsName(meta.Grants, tool), nil
}

// Grant allows tool for the rest of this conversation, given the endpoint's
// hints for it. It refuses the two mistakes: a tool that needs no approval in
// the first place (the grant would unlock nothing and mislead whoever reads the
// list), and a never-grantable tool — complete and project_add, plus whatever
// config added, and no edit of the conversation's files is honoured outside
// these methods.
func (m *Manager) Grant(conversation, tool string, a Annotations) error {
	tool = strings.TrimSpace(tool)
	if tool == "" {
		return fmt.Errorf("approvals: a grant needs a tool name")
	}
	if !NeedsApproval(tool, a) {
		return ErrNothingToGrant
	}
	if m.NeverGrantable(tool) {
		return ErrNeverGrantable
	}
	return m.Store.UpdateMeta(conversation, func(meta *store.Meta) error {
		if !containsName(meta.Grants, tool) {
			meta.Grants = append(meta.Grants, tool)
		}
		return nil
	})
}

// Revoke takes a grant away; the next call of that tool asks again.
func (m *Manager) Revoke(conversation, tool string) error {
	tool = strings.TrimSpace(tool)
	var err error
	setErr := m.Store.UpdateMeta(conversation, func(meta *store.Meta) error {
		for i, name := range meta.Grants {
			if name == tool {
				meta.Grants = append(meta.Grants[:i], meta.Grants[i+1:]...)
				return nil
			}
		}
		err = ErrNotGranted
		return nil
	})
	if setErr != nil {
		return setErr
	}
	return err
}

// ExpiredAsk is one dead ask the sweep removed, reported so the caller can say
// the conversation's stale line and the audit's expiry.
type ExpiredAsk struct {
	Conversation string
	Action       store.PendingAction
}

// SweepExpired removes every ask past its deadline from every conversation and
// reports them. A running ask is left alone: something may genuinely be in
// flight with it, and the restart recovery is what deals with a running row
// nobody is running any more.
func (m *Manager) SweepExpired() ([]ExpiredAsk, error) {
	now := m.now()
	var dead []ExpiredAsk
	list, err := m.Store.List()
	if err != nil {
		return nil, err
	}
	for _, row := range list.Metas {
		var got []store.PendingAction
		err := m.Store.UpdateMeta(row.ID, func(meta *store.Meta) error {
			keep := meta.PendingActions[:0]
			for _, a := range meta.PendingActions {
				if a.State == StateRunning || now.Before(a.Expires) {
					keep = append(keep, a)
					continue
				}
				got = append(got, a)
			}
			meta.PendingActions = keep
			return nil
		})
		if err != nil {
			// A conversation deleted mid-sweep is not a sweep failure; a real
			// read failure says so once and the next sweep tries again.
			if !errors.Is(err, store.ErrNotFound) {
				m.warnf("approvals: sweeping expired asks for conversation %s failed: %v", row.ID, err)
			}
			continue
		}
		for _, a := range got {
			dead = append(dead, ExpiredAsk{Conversation: row.ID, Action: a})
		}
	}
	return dead, nil
}

// RecoverInterrupted runs at startup, before anything is served: a running row
// is a call that was claimed and whose process died mid-flight. It is not
// re-run — a write that may have landed does not get sent again on the
// machine's own initiative, the same rule internal/orcai holds every failed
// call to — and it is not left claiming to run. Each one is removed and
// reported so the conversation says the truth about it.
func (m *Manager) RecoverInterrupted() []ExpiredAsk {
	var stranded []ExpiredAsk
	list, err := m.Store.List()
	if err != nil {
		m.warnf("approvals: startup recovery could not read the conversations: %v", err)
		return nil
	}
	for _, row := range list.Metas {
		var got []store.PendingAction
		err := m.Store.UpdateMeta(row.ID, func(meta *store.Meta) error {
			keep := meta.PendingActions[:0]
			for _, a := range meta.PendingActions {
				if a.State == StateRunning {
					got = append(got, a)
					continue
				}
				keep = append(keep, a)
			}
			meta.PendingActions = keep
			return nil
		})
		if err != nil {
			continue // deleted between List and here
		}
		for _, a := range got {
			stranded = append(stranded, ExpiredAsk{Conversation: row.ID, Action: a})
			if m.OnInterrupted != nil {
				m.OnInterrupted(row.ID, a)
			}
		}
	}
	return stranded
}

// Run sweeps for expired asks on a tick until ctx ends — the shape
// timers.Scheduler runs on. A sweep that removed something hands each dead ask
// to OnExpired; everything else about expiry is quiet.
func (m *Manager) Run(ctx context.Context) {
	t := time.NewTicker(sweepEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			dead, err := m.SweepExpired()
			if err != nil {
				m.warnf("approvals: sweeping expired asks failed: %v", err)
				continue
			}
			for _, d := range dead {
				if m.OnExpired != nil {
					m.OnExpired(d.Conversation, d.Action)
				}
			}
		}
	}
}

// Ref reads the project or ticket a call points at out of its argument JSON,
// for the human line and the audit: "orc.man/7c4eacc0" when the arguments name
// both, one of them when they name one, and the empty string when they name
// neither — a call over a project the arguments do not spell is audited with
// no ref rather than an invented one. Unparseable arguments get the empty
// string too: Ref never fails, because a call whose arguments do not read will
// be refused by the endpoint client anyway.
func Ref(arguments string) string {
	var args map[string]any
	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		return ""
	}
	project, _ := args["project"].(string)
	var item string
	for _, key := range []string{"ticket", "id", "task", "branch"} {
		if s, ok := args[key].(string); ok && strings.TrimSpace(s) != "" {
			item = strings.TrimSpace(s)
			break
		}
	}
	project, item = strings.TrimSpace(project), strings.TrimSpace(item)
	switch {
	case project != "" && item != "":
		return project + "/" + item
	case project != "":
		return project
	default:
		return item
	}
}

func containsName(names []string, want string) bool {
	for _, n := range names {
		if n == want {
			return true
		}
	}
	return false
}
