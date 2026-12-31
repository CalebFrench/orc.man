// The gate's own semantics, tested where they live: the table answers "does
// this change anything", unknown names answer yes, the endpoint's hints can
// tighten that answer and never loosen it, and the ask lifecycle — ask, claim,
// decline, expire, grant, revoke, restart, interrupt — keeps its promises
// against the real store, because the store's lock is what makes the claims
// exclusive and a fake store would test nothing that matters.
package approvals

import (
	"errors"
	"sync"
	"testing"
	"time"

	"orc.man/internal/store"
)

type fixture struct {
	m    *Manager
	st   *store.Store
	dir  string
	conv string
}

func newManager(t *testing.T, expiry time.Duration, extraNever ...string) *fixture {
	t.Helper()
	dir := t.TempDir()
	st := store.New(dir)
	conv, err := st.Create(store.NewConversation{Title: "gate test"})
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	return &fixture{m: New(st, expiry, extraNever), st: st, dir: dir, conv: conv.ID}
}

func TestKnownReadsDoNotChangeThings(t *testing.T) {
	for _, name := range []string{"status", "task_show", "watch", "agents", "project_list", "file_read", "file_grep"} {
		if ChangesThings(name) {
			t.Errorf("ChangesThings(%q) = true; the named reads are the free set", name)
		}
		if NeedsApproval(name, Annotations{}) {
			t.Errorf("NeedsApproval(%q) = true; the named reads are the free set", name)
		}
	}
}

func TestEverythingElseChangesThings(t *testing.T) {
	// The writes named in the brief, and the names the client has never seen:
	// being unknown is not being trusted.
	for _, name := range []string{
		"complete", "project_add", "task_create", "task_comment", "task_remove",
		"task_cancel", "approve", "task_send",
		"the_fifteenth_command_they_add_next_week", "", "Status", " status",
	} {
		if !ChangesThings(name) {
			t.Errorf("ChangesThings(%q) = false; anything off the read table is a change", name)
		}
	}
}

func TestHintsTightenAndNeverLoosen(t *testing.T) {
	readOnly := ParseAnnotations([]byte(`{"readOnlyHint":true}`))
	destructive := ParseAnnotations([]byte(`{"destructiveHint":true}`))

	if !NeedsApproval("complete", readOnly) {
		t.Error("a known write stopped needing approval because the endpoint called it read-only")
	}
	if !NeedsApproval("status", destructive) {
		t.Error("a read named destructive by the endpoint still ran free; hints must only tighten")
	}
	if NeedsApproval("status", Annotations{}) {
		t.Error("an unannotated read needs approval; the table must answer first")
	}
	if !ContradictsKnownWrite("complete", readOnly) {
		t.Error("the endpoint calling a known write read-only is a contradiction worth logging")
	}
	if ContradictsKnownWrite("status", readOnly) {
		t.Error("the endpoint agreeing with the table is not a contradiction")
	}
	// A stranger the endpoint calls read-only contradicts the default too:
	// not being on the table is being a write, and the claim says otherwise.
	if !ContradictsKnownWrite("task_novel", readOnly) {
		t.Error("a readOnlyHint on an unknown name should read as a contradiction, because the default for unknowns is write")
	}
}

func TestParseAnnotationsIsForgiving(t *testing.T) {
	cases := map[string]string{
		"empty":         "",
		"broken json":   `{"readOnlyHint":`,
		"not an object": `"yes really"`,
		"junk keys":     `{"what":true}`,
	}
	for name, raw := range cases {
		if a := ParseAnnotations([]byte(raw)); a.ReadOnlyHint != nil || a.DestructiveHint != nil {
			t.Errorf("%s produced an opinion: %+v", name, a)
		}
	}
	a := ParseAnnotations([]byte(`{"readOnlyHint":true,"openWorldHint":false}`))
	if !a.ClaimsReadOnly() || a.OpenWorldHint == nil || *a.OpenWorldHint {
		t.Errorf("full annotations parsed wrong: %+v", a)
	}
}

func TestRefNamesTheProjectOrTicket(t *testing.T) {
	cases := map[string]string{
		`{"project":"orc.man","ticket":"7c4eacc0"}`: "orc.man/7c4eacc0",
		`{"project":"orc.man","id":"42"}`:           "orc.man/42",
		`{"project":"orc.man"}`:                     "orc.man",
		`{"ticket":"9"}`:                            "9",
		`{"branch":"fix/header"}`:                   "fix/header",
		`{"note":"nowhere"}`:                        "",
		`not json`:                                  "",
		``:                                          "",
	}
	for args, want := range cases {
		if got := Ref(args); got != want {
			t.Errorf("Ref(%s) = %q, want %q", args, got, want)
		}
	}
}

func TestAskClaimSettleLifecycle(t *testing.T) {
	f := newManager(t, time.Minute)

	action, created, err := f.m.Ask(f.conv, "task_comment", `{"project":"orc.man","ticket":"7c4eacc0"}`)
	if err != nil || !created {
		t.Fatalf("Ask: %v created=%v", err, created)
	}
	if action.State != StateWaiting || action.Ref != "orc.man/7c4eacc0" ||
		action.Conversation != f.conv || !action.Expires.After(action.Created) {
		t.Errorf("ask = %+v, want a waiting row naming the conversation, the ref and a deadline", action)
	}

	list, err := f.m.List(f.conv)
	if err != nil || len(list) != 1 || list[0].ID != action.ID {
		t.Fatalf("List = %+v (%v)", list, err)
	}

	// The record survives into a second Store over the same directory: the
	// process may die and the ask must still be there when it comes back.
	again := store.New(f.dir)
	meta, err := again.GetMeta(f.conv)
	if err != nil || len(meta.PendingActions) != 1 ||
		meta.PendingActions[0].Arguments != `{"project":"orc.man","ticket":"7c4eacc0"}` {
		t.Fatalf("a fresh store reads %+v (%v): the ask must live in meta.json, not in memory", meta, err)
	}

	claimed, err := f.m.Claim(f.conv, action.ID)
	if err != nil || claimed.Arguments != action.Arguments || claimed.Tool != action.Tool {
		t.Fatalf("Claim = %+v (%v), want the exact stored call", claimed, err)
	}
	if _, err := f.m.Claim(f.conv, action.ID); !errors.Is(err, ErrAlreadyClaimed) {
		t.Errorf("a second claim: %v, want ErrAlreadyClaimed — one allow runs a call once", err)
	}
	if err := f.m.Settle(f.conv, action.ID); err != nil {
		t.Fatalf("Settle: %v", err)
	}
	list, _ = f.m.List(f.conv)
	if len(list) != 0 {
		t.Errorf("after Settle the ask is still listed: %+v", list)
	}
}

func TestIdenticalAskIsAskedOnce(t *testing.T) {
	f := newManager(t, time.Minute)
	first, created, err := f.m.Ask(f.conv, "task_cancel", `{"id":"9"}`)
	if err != nil || !created {
		t.Fatalf("Ask: %v created=%v", err, created)
	}
	again, created, err := f.m.Ask(f.conv, "task_cancel", `{"id":"9"}`)
	if err != nil || created || again.ID != first.ID {
		t.Errorf("second Ask = %+v created=%v (%v), want the waiting row reused", again, created, err)
	}
	// Changed arguments are a different action: it gets its own ask.
	if _, created, err := f.m.Ask(f.conv, "task_cancel", `{"id":"10"}`); err != nil || !created {
		t.Errorf("a changed id got created=%v (%v), want a fresh ask", created, err)
	}
}

func TestDeclineRemovesTheWaitingAsk(t *testing.T) {
	f := newManager(t, time.Minute)
	action, _, _ := f.m.Ask(f.conv, "task_remove", `{"id":"9"}`)
	got, err := f.m.Decline(f.conv, action.ID)
	if err != nil || got.ID != action.ID {
		t.Fatalf("Decline = %+v (%v)", got, err)
	}
	if _, err := f.m.Decline(f.conv, action.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("declining twice: %v, want ErrNotFound", err)
	}
	if _, err := f.m.Claim(f.conv, action.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("claiming a declined ask: %v, want ErrNotFound — a declined call cannot come back", err)
	}
}

func TestExpiredAskIsNotRunnable(t *testing.T) {
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	f := newManager(t, time.Minute)
	f.m.Now = func() time.Time { return base }
	action, _, _ := f.m.Ask(f.conv, "task_comment", `{"id":"9"}`)

	f.m.Now = func() time.Time { return base.Add(2 * time.Minute) }
	if list, _ := f.m.List(f.conv); len(list) != 0 {
		t.Errorf("an expired ask still lists: %+v", list)
	}
	dead, err := f.m.SweepExpired()
	if err != nil || len(dead) != 1 || dead[0].Action.ID != action.ID || dead[0].Conversation != f.conv {
		t.Fatalf("SweepExpired = %+v (%v)", dead, err)
	}
	// A claim exactly at the deadline fails and hands the record back once;
	// the row is removed on the way out, so nothing claims it again.
	f2 := newManager(t, time.Minute)
	f2.m.Now = func() time.Time { return base }
	a2, _, _ := f2.m.Ask(f2.conv, "task_comment", `{"id":"9"}`)
	f2.m.Now = func() time.Time { return base.Add(time.Minute) }
	got, err := f2.m.Claim(f2.conv, a2.ID)
	if !errors.Is(err, ErrExpired) || got.ID != a2.ID {
		t.Errorf("Claim at the deadline = %+v (%v), want ErrExpired with the record", got, err)
	}
	if _, err := f2.m.Claim(f2.conv, a2.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("a second claim of an expired ask: %v, want ErrNotFound", err)
	}
	// Decline honours the deadline the same way: an expired ask is not a
	// thing anyone can decide any more, in either direction.
	f3 := newManager(t, time.Minute)
	f3.m.Now = func() time.Time { return base }
	a3, _, _ := f3.m.Ask(f3.conv, "task_comment", `{"id":"9"}`)
	f3.m.Now = func() time.Time { return base.Add(2 * time.Minute) }
	if _, err := f3.m.Decline(f3.conv, a3.ID); !errors.Is(err, ErrExpired) {
		t.Errorf("Decline past the deadline: %v, want ErrExpired", err)
	}
}

func TestRunningAskSurvivesTheSweepAndDiesAtRecovery(t *testing.T) {
	f := newManager(t, time.Minute)
	action, _, _ := f.m.Ask(f.conv, "task_cancel", `{"id":"9"}`)
	if _, err := f.m.Claim(f.conv, action.ID); err != nil {
		t.Fatalf("Claim: %v", err)
	}

	// Even past its deadline: something may genuinely be in flight. The sweep
	// must not collect a claimed ask — its decision was made.
	f.m.Now = func() time.Time { return time.Now().Add(time.Hour) }
	dead, err := f.m.SweepExpired()
	if err != nil || len(dead) != 0 {
		t.Fatalf("the sweep collected a running ask: %+v (%v)", dead, err)
	}

	// Startup recovery is what deals with it: removed, reported, and not put
	// back on the waiting shelf. Re-running it is nobody's business but a
	// person asking again.
	var announced []string
	f.m.OnInterrupted = func(c string, a store.PendingAction) {
		announced = append(announced, c+"/"+a.ID)
	}
	stranded := f.m.RecoverInterrupted()
	if len(stranded) != 1 || stranded[0].Action.ID != action.ID {
		t.Fatalf("RecoverInterrupted = %+v", stranded)
	}
	if len(announced) != 1 || announced[0] != f.conv+"/"+action.ID {
		t.Errorf("the conversation was not told: %v", announced)
	}
	if list, _ := f.m.List(f.conv); len(list) != 0 {
		t.Errorf("a recovered ask is still listed: %+v", list)
	}
	if _, err := f.m.Claim(f.conv, action.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("an interrupted ask can be claimed again: %v — it must not run on the machine's own initiative", err)
	}
}

func TestGrantLifecycleAndNeverGrantable(t *testing.T) {
	f := newManager(t, time.Minute)

	if err := f.m.Grant(f.conv, "status", Annotations{}); !errors.Is(err, ErrNothingToGrant) {
		t.Errorf("grant for a read: %v, want ErrNothingToGrant", err)
	}
	for _, name := range []string{"complete", "project_add"} {
		if err := f.m.Grant(f.conv, name, Annotations{}); !errors.Is(err, ErrNeverGrantable) {
			t.Errorf("grant for %s: %v, want ErrNeverGrantable", name, err)
		}
	}
	if err := f.m.Grant(f.conv, "task_comment", Annotations{}); err != nil {
		t.Fatalf("Grant: %v", err)
	}
	granted, err := f.m.Granted(f.conv, "task_comment", Annotations{})
	if err != nil || !granted {
		t.Errorf("Granted = %v (%v), want true", granted, err)
	}
	if g, _ := f.m.Granted(f.conv, "task_cancel", Annotations{}); g {
		t.Error("a grant for one tool let another through")
	}
	// A grant never outranks the never-set: a tool added to that set after a
	// grant was stored is refused from then on.
	m2 := New(f.m.Store, time.Minute, []string{"task_comment"})
	if g, _ := m2.Granted(f.conv, "task_comment", Annotations{}); g {
		t.Error("adding a tool to never-grantable did not outrank a grant made before it")
	}
	if err := f.m.Revoke(f.conv, "task_comment"); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if g, _ := f.m.Granted(f.conv, "task_comment", Annotations{}); g {
		t.Error("a revoked grant still grants")
	}
	if err := f.m.Revoke(f.conv, "task_comment"); !errors.Is(err, ErrNotGranted) {
		t.Errorf("revoking twice: %v, want ErrNotGranted", err)
	}
}

func TestGrantsDisappearWithTheConversation(t *testing.T) {
	f := newManager(t, time.Minute)
	if err := f.m.Grant(f.conv, "task_comment", Annotations{}); err != nil {
		t.Fatalf("Grant: %v", err)
	}
	if _, _, err := f.m.Ask(f.conv, "task_comment", `{"id":"9"}`); err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if err := f.st.Delete(f.conv); err != nil {
		t.Fatalf("delete conversation: %v", err)
	}
	// The conversation is gone, so are its asks and its allows: they lived in
	// its meta and nowhere else.
	if _, err := f.m.Granted(f.conv, "task_comment", Annotations{}); err == nil {
		t.Error("a deleted conversation still has a grant, readable from nowhere")
	}
	if list, err := f.m.List(f.conv); err == nil && len(list) != 0 {
		t.Errorf("the deleted conversation still lists asks: %+v", list)
	}
}

func TestClaimsOfOneAskSerialise(t *testing.T) {
	// Two people click Approve at once: exactly one runs. The store's
	// conversation lock is the mechanism; this is the race it holds.
	f := newManager(t, time.Minute)
	action, _, _ := f.m.Ask(f.conv, "task_cancel", `{"id":"9"}`)

	var wg sync.WaitGroup
	var mu sync.Mutex
	var wins int
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := f.m.Claim(f.conv, action.ID); err == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Errorf("%d claims won one ask; exactly one must", wins)
	}
}

func TestSweepAnnouncesEachDeadAskOnce(t *testing.T) {
	f := newManager(t, time.Minute)
	f.m.Now = func() time.Time { return time.Unix(1000, 0) }
	for _, id := range []string{"1", "2", "3"} {
		if _, _, err := f.m.Ask(f.conv, "task_cancel", `{"id":"`+id+`"}`); err != nil {
			t.Fatalf("Ask: %v", err)
		}
	}

	f.m.Now = func() time.Time { return time.Unix(2000, 0) }
	var announced []string
	f.m.OnExpired = func(c string, a store.PendingAction) {
		announced = append(announced, c+":"+a.ID)
	}
	dead, err := f.m.SweepExpired()
	if err != nil {
		t.Fatalf("SweepExpired: %v", err)
	}
	if len(dead) != 3 {
		t.Fatalf("sweep found %d dead, want 3", len(dead))
	}
	// A second sweep says nothing: the dead have been spoken for.
	if dead, err := f.m.SweepExpired(); err != nil || len(dead) != 0 {
		t.Errorf("second sweep: %+v (%v)", dead, err)
	}
	if len(announced) != 0 {
		t.Errorf("announced the dead twice: %v", announced)
	}
}

func TestStillRunnableKeepsRunningRows(t *testing.T) {
	now := time.Unix(5000, 0)
	dead := store.PendingAction{ID: "d", State: StateWaiting, Expires: now}
	alive := store.PendingAction{ID: "a", State: StateWaiting, Expires: now.Add(time.Second)}
	running := store.PendingAction{ID: "r", State: StateRunning, Expires: now.Add(-time.Hour)}
	out := StillRunnable([]store.PendingAction{dead, alive, running}, now)
	if len(out) != 2 || out[0].ID != "a" || out[1].ID != "r" {
		t.Errorf("StillRunnable = %+v, want the live waiting row and the running one", out)
	}
}

func TestDefaultExpiryIsHalfAnHour(t *testing.T) {
	f := newManager(t, 0, "project_archive") // zero expiry means the default
	action, _, _ := f.m.Ask(f.conv, "task_comment", `{}`)
	if d := action.Expires.Sub(action.Created); d != 30*time.Minute {
		t.Errorf("default expiry = %v, want %v", d, DefaultAskExpiry)
	}
	if !f.m.NeverGrantable("complete") || !f.m.NeverGrantable("project_add") {
		t.Error("complete and project_add must be never-grantable by default")
	}
	if !f.m.NeverGrantable("project_archive") {
		t.Error("a name joined from config is never-grantable too")
	}
}
