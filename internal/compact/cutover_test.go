package compact

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"orc.man/internal/fakeupstream"
	"orc.man/internal/model"
	"orc.man/internal/store"
	"orc.man/internal/transcript"
)

// The cut-over, over a real store and the shared fake upstream: a parent conversation that
// has filled its window, one compaction call, and the child that carries on from it.
//
// What the strategies send is tested in compact_test.go. What is tested here is what the
// steps of a cut-over owe the two conversations — the child opened with the handoff as its
// first entry and its lineage on its meta, the parent left exactly as it was apart from one
// pointer, and the refusals creating nothing at all.

// scene is the store, the fake, the parent conversation, and every line the Compactor said.
type scene struct {
	st     *store.Store
	fake   *fakeupstream.Upstream
	parent *store.Meta
	warned []string

	// dir is the store's root, so a test that wants the bytes of a meta.json on disk has
	// the path rather than a re-derivation of it.
	dir string
}

// startParent builds that scene: a conversation with four entries in it and the number its
// last call reported on its meta, which is the state a turn leaves behind and the state a
// cut-over is asked about.
func startParent(t *testing.T, lastPromptTokens int) *scene {
	t.Helper()

	dir := t.TempDir()
	st := store.New(dir)
	fake := fakeupstream.Start(t)
	fake.DefaultModel = testModel
	fake.NCtx = testNCtx

	parent, err := st.Create(store.NewConversation{
		Title: "Wire compaction",
		Owner: "token:source-a",
		Model: testModel,
	})
	if err != nil {
		t.Fatalf("create the parent conversation: %v", err)
	}
	for _, turn := range []struct{ role, text string }{
		{store.RoleUser, "add a compaction package"},
		{store.RoleAssistant, "it will offer one interface and two methods"},
		{store.RoleUser, "and the cut-over lives outside the strategy"},
		{store.RoleAssistant, handoffSummary},
	} {
		if _, err := st.Append(parent.ID, store.Entry{
			Role: turn.role, Author: store.AuthorApp, Content: turn.text,
		}); err != nil {
			t.Fatalf("append %q: %v", turn.text, err)
		}
	}
	if err := st.UpdateMeta(parent.ID, func(m *store.Meta) error {
		m.LastPromptTokens = lastPromptTokens
		return nil
	}); err != nil {
		t.Fatalf("record last_prompt_tokens: %v", err)
	}
	return &scene{st: st, fake: fake, parent: mustMeta(t, st, parent.ID), dir: dir}
}

// metaOnDisk is the meta.json a cut-over left in the store, decoded as the JSON it is
// rather than as store.Meta. The difference between a key the encoder left out and one it
// wrote as zero exists only in that file — both decode to the same zero value in a struct
// — so a claim about what a reader gets has to be read off the file.
func metaOnDisk(t *testing.T, s *scene, id string) map[string]any {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(s.dir, "conversations", id, "meta.json"))
	if err != nil {
		t.Fatalf("read the stored meta of %s: %v", id, err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("the stored meta of %s is not JSON: %v\n%s", id, err, raw)
	}
	return fields
}

// answerWith makes the fake write the handoff summary with these usage figures: a test that
// says what the handoff measured does not have to restate the request that produced it.
func (s *scene) answerWith(promptTokens, completionTokens int) {
	s.fake.Reply = func(fakeupstream.Request) (int, string) {
		return http.StatusOK, summaryCallBody(promptTokens, completionTokens)
	}
}

// compactor is a Compactor over this scene: the strategy for method, talking to the same
// fake, with every warning kept where the test can read it.
func (s *scene) compactor(t *testing.T, method string) *Compactor {
	t.Helper()

	mc, err := model.New(model.Config{
		BaseURL: s.fake.URL() + "/v1",
		Model:   testModel,
		Timeout: 5 * time.Second,
		Warn:    func(string, ...any) {},
	})
	if err != nil {
		t.Fatalf("model.New over the fake upstream: %v", err)
	}
	strategy, err := NewStrategy(method, mc)
	if err != nil {
		t.Fatalf("NewStrategy(%s): %v", method, err)
	}
	c := NewCompactor(s.st, strategy)
	c.Warn = func(format string, v ...any) {
		s.warned = append(s.warned, fmt.Sprintf(format, v...))
	}
	return c
}

// mustMeta reads a meta back or fails.
func mustMeta(t *testing.T, st *store.Store, id string) *store.Meta {
	t.Helper()
	m, err := st.GetMeta(id)
	if err != nil {
		t.Fatalf("GetMeta %s: %v", id, err)
	}
	return m
}

// mustRead reads a conversation's log or fails.
func mustRead(t *testing.T, st *store.Store, id string) []store.Entry {
	t.Helper()
	entries, err := st.Read(id)
	if err != nil {
		t.Fatalf("Read %s: %v", id, err)
	}
	return entries
}

// mustProject reads a conversation and projects it, which is what an assertion about "the
// same bytes every time" compares.
func mustProject(t *testing.T, st *store.Store, id string) []transcript.Message {
	t.Helper()
	msgs, err := transcript.Project(mustRead(t, st, id))
	if err != nil {
		t.Fatalf("Project %s: %v", id, err)
	}
	return msgs
}

// idsIn is every conversation the store holds, which is how "nothing was created" is
// checked: a child that was never made shows up as a count of one.
func idsIn(t *testing.T, st *store.Store) []string {
	t.Helper()
	res, err := st.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(res.Damaged) != 0 {
		t.Fatalf("the store reports damaged conversations: %+v", res.Damaged)
	}
	out := make([]string, 0, len(res.Metas))
	for _, m := range res.Metas {
		out = append(out, m.ID)
	}
	slices.Sort(out)
	return out
}

// The steps of a cut-over, checked on what they left behind: a child that says where it
// came from and how, opened by the handoff itself, and a parent pointing at it.
func TestACutOverOpensAChildWithTheHandoffAndTheLineage(t *testing.T) {
	const fromPromptTokens, handoffTokens = 6120, 184

	s := startParent(t, fromPromptTokens)
	s.answerWith(fromPromptTokens, handoffTokens)

	res, err := s.compactor(t, MethodTool).Compact(context.Background(), s.parent.ID, ReasonWindow)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if res.From != s.parent.ID {
		t.Errorf("From = %q, want the conversation read %q", res.From, s.parent.ID)
	}
	if res.To == "" || res.To == s.parent.ID {
		t.Fatalf("To = %q, want a new conversation of its own", res.To)
	}
	if res.Reason != ReasonWindow {
		t.Errorf("Reason = %q, want %q", res.Reason, ReasonWindow)
	}
	if res.Handoff.Text != handoffSummary {
		t.Errorf("the result carries a different handoff than the model wrote: %q", res.Handoff.Text)
	}
	if res.OverCap {
		t.Error("184 tokens is not over the cap")
	}

	child := mustMeta(t, s.st, res.To)
	if child.Continues != s.parent.ID {
		t.Errorf("the child's continues = %q, want the parent %q", child.Continues, s.parent.ID)
	}
	if child.ContinuedBy != "" {
		t.Errorf("the child reports itself continued by %q, want nothing: it is the end of the line",
			child.ContinuedBy)
	}

	// The handoff's provenance, recorded rather than re-derived: which method wrote it,
	// what the conversation it replaces measured, and what it measured.
	if child.Compaction == nil {
		t.Fatal("the child carries no compaction record")
	}
	if child.Compaction.Method != MethodTool {
		t.Errorf("the child's compaction.method = %q, want %q", child.Compaction.Method, MethodTool)
	}
	if child.Compaction.FromPromptTokens != fromPromptTokens {
		t.Errorf("from_prompt_tokens = %d, want the parent's last_prompt_tokens %d",
			child.Compaction.FromPromptTokens, fromPromptTokens)
	}
	if child.Compaction.HandoffTokens != handoffTokens {
		t.Errorf("handoff_tokens = %d, want the call's completion tokens %d",
			child.Compaction.HandoffTokens, handoffTokens)
	}

	// The child continues the same conversation for the same owner on the same model: a
	// source's conversation does not become the person's by being compacted.
	if child.Owner != s.parent.Owner {
		t.Errorf("owner = %q, want the parent's %q", child.Owner, s.parent.Owner)
	}
	if child.Model != s.parent.Model {
		t.Errorf("model = %q, want the parent's %q", child.Model, s.parent.Model)
	}
	// The name survives the cut-over verbatim: the child is the same
	// conversation in the list, not a renamed one — meta.continues is what
	// says it follows another.
	if child.Title != s.parent.Title {
		t.Errorf("title = %q, want the parent's title kept as it was: %q", child.Title, s.parent.Title)
	}

	entries := mustRead(t, s.st, res.To)
	if len(entries) != 1 {
		t.Fatalf("the child holds %d entries, want the handoff alone: %+v", len(entries), entries)
	}
	first := entries[0]
	if first.Content != handoffSummary {
		t.Errorf("the first entry is not the handoff verbatim:\ngot  %q\nwant %q", first.Content, handoffSummary)
	}
	if first.Role != store.RoleAssistant || first.Author != store.AuthorApp {
		t.Errorf("the handoff is %s by %s, want an assistant entry authored app", first.Role, first.Author)
	}
	if first.Seq != 0 {
		t.Errorf("the handoff's seq = %d, want the conversation's first sequence number", first.Seq)
	}

	if got := mustMeta(t, s.st, s.parent.ID).ContinuedBy; got != res.To {
		t.Errorf("the parent's continued_by = %q, want the child %q", got, res.To)
	}
}

// Compacting appends nothing to the conversation it reads. Its log, its seq counter and
// every other meta field are what they were: the pointer is the whole of what changed, so
// the old conversation still projects exactly as it did before it was carried on, and
// whoever wants the whole history reads two logs rather than one rewritten one.
func TestACutOverAppendsNothingToTheConversationItReads(t *testing.T) {
	s := startParent(t, 6120)
	s.answerWith(6120, 184)

	// The log is compared as the bytes it stores, envelope fields and all: a compaction that
	// appended nothing but re-stamped something would still be a rewrite of the old
	// conversation, and an entry's timestamp and seq are part of what it says.
	beforeLog, err := json.Marshal(mustRead(t, s.st, s.parent.ID))
	if err != nil {
		t.Fatalf("marshal the parent's log: %v", err)
	}
	beforeProjection, err := json.Marshal(mustProject(t, s.st, s.parent.ID))
	if err != nil {
		t.Fatalf("marshal the parent's projection: %v", err)
	}
	beforeMeta := *mustMeta(t, s.st, s.parent.ID)

	if _, err := s.compactor(t, MethodTool).Compact(context.Background(), s.parent.ID, ReasonWindow); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	afterLog, err := json.Marshal(mustRead(t, s.st, s.parent.ID))
	if err != nil {
		t.Fatalf("marshal the parent's log again: %v", err)
	}
	if !bytes.Equal(beforeLog, afterLog) {
		t.Errorf("the parent's log changed:\nbefore %s\nafter  %s", beforeLog, afterLog)
	}
	// And so is the projection, the form anything downstream reads: a compacted conversation
	// projecting differently would mean the next turn of the old conversation is answered
	// out of a history nobody wrote.
	afterProjection, err := json.Marshal(mustProject(t, s.st, s.parent.ID))
	if err != nil {
		t.Fatalf("marshal the parent's projection again: %v", err)
	}
	if !bytes.Equal(beforeProjection, afterProjection) {
		t.Errorf("the parent's projection changed:\nbefore %s\nafter  %s", beforeProjection, afterProjection)
	}

	afterMeta := *mustMeta(t, s.st, s.parent.ID)
	if afterMeta.ContinuedBy == "" {
		t.Fatal("the parent does not point at its child")
	}
	// One field, counted: a cut-over that quietly re-stamped the old conversation would be
	// indistinguishable from a rewrite.
	changed := 0
	for _, f := range []struct {
		name          string
		before, after any
	}{
		{"id", beforeMeta.ID, afterMeta.ID},
		{"title", beforeMeta.Title, afterMeta.Title},
		{"owner", beforeMeta.Owner, afterMeta.Owner},
		{"model", beforeMeta.Model, afterMeta.Model},
		{"source_session", beforeMeta.SourceSession, afterMeta.SourceSession},
		{"live_offer", beforeMeta.LiveOffer, afterMeta.LiveOffer},
		{"last_prompt_tokens", beforeMeta.LastPromptTokens, afterMeta.LastPromptTokens},
		{"next_seq", beforeMeta.NextSeq, afterMeta.NextSeq},
		{"created", beforeMeta.Created, afterMeta.Created},
		{"continues", beforeMeta.Continues, afterMeta.Continues},
		{"compaction", beforeMeta.Compaction, afterMeta.Compaction},
		{"continued_by", beforeMeta.ContinuedBy, afterMeta.ContinuedBy},
	} {
		if f.before != f.after {
			if f.name != "continued_by" {
				t.Errorf("the parent's %s changed: %v then %v", f.name, f.before, f.after)
			}
			changed++
		}
	}
	if changed != 1 {
		t.Errorf("%d meta fields changed, want continued_by alone", changed)
	}
}

// A conversation with an offer on screen is not compacted, and the refusal says which
// answer is outstanding. The offer's answer lands in the old conversation: carried on now,
// the choice the person is making would belong to no history that continues anything. The
// refusal comes before the model is asked anything, so nothing is created at all.
func TestALiveOfferRefusesCompactionAndCreatesNothing(t *testing.T) {
	const offerID = "offer_7fd21c"

	s := startParent(t, 6120)
	s.answerWith(6120, 184)
	if err := s.st.UpdateMeta(s.parent.ID, func(m *store.Meta) error {
		m.LiveOffer = offerID
		return nil
	}); err != nil {
		t.Fatalf("set the live offer: %v", err)
	}

	_, err := s.compactor(t, MethodTool).Compact(context.Background(), s.parent.ID, ReasonWindow)
	if !errors.Is(err, ErrLiveOffer) {
		t.Fatalf("Compact error = %v, want it to wrap ErrLiveOffer", err)
	}
	var live *LiveOfferError
	if !errors.As(err, &live) {
		t.Fatalf("error %v is not a *LiveOfferError", err)
	}
	if live.OfferID != offerID {
		t.Errorf("OfferID = %q, want the offer on screen %q", live.OfferID, offerID)
	}
	if live.Conversation != s.parent.ID {
		t.Errorf("Conversation = %q, want %q", live.Conversation, s.parent.ID)
	}
	// The reason is in the message a client shows, not only in the type a caller branches
	// on, and the offer's id is in it because that is the answer somebody has to go and
	// make before this conversation can be carried on.
	msg := live.Error()
	for _, want := range []string{s.parent.ID, offerID, "outstanding"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the refusal %q does not name %q", msg, want)
		}
	}

	if got := idsIn(t, s.st); len(got) != 1 || got[0] != s.parent.ID {
		t.Errorf("the store holds %v, want the parent alone: a refusal creates nothing", got)
	}
	if n := s.fake.Completions(); n != 0 {
		t.Errorf("the refusal asked the model for a handoff %d times, want never", n)
	}
	if m := mustMeta(t, s.st, s.parent.ID); m.ContinuedBy != "" {
		t.Errorf("the parent points at %q although the cut-over was refused", m.ContinuedBy)
	}
	// The offer is still the offer: refusing to compact does not answer it, clear it, or
	// spend it.
	if m := mustMeta(t, s.st, s.parent.ID); m.LiveOffer != offerID {
		t.Errorf("the live offer went from %q to %q", offerID, m.LiveOffer)
	}
}

// A conversation gets one child. Compacting one that has already been carried on answers
// with the child that exists rather than writing a second handoff and orphaning the first,
// and it does not ask the model again.
func TestACompactedConversationGetsNoSecondChild(t *testing.T) {
	s := startParent(t, 6120)
	s.answerWith(6120, 184)
	c := s.compactor(t, MethodTool)

	first, err := c.Compact(context.Background(), s.parent.ID, ReasonWindow)
	if err != nil {
		t.Fatalf("first Compact: %v", err)
	}

	second, err := c.Compact(context.Background(), s.parent.ID, ReasonOverflow)
	if !errors.Is(err, ErrAlreadyCompacted) {
		t.Fatalf("second Compact error = %v, want it to wrap ErrAlreadyCompacted", err)
	}
	if second != nil {
		t.Errorf("a refused cut-over returned a result %+v", second)
	}
	var done *AlreadyCompactedError
	if !errors.As(err, &done) {
		t.Fatalf("error %v is not an *AlreadyCompactedError", err)
	}
	if done.ContinuedBy != first.To {
		t.Errorf("the refusal names %q as the child, want %q", done.ContinuedBy, first.To)
	}
	if !strings.Contains(err.Error(), s.parent.ID) {
		t.Errorf("the refusal %q does not name the conversation", err)
	}

	if got := idsIn(t, s.st); len(got) != 2 {
		t.Errorf("the store holds %v, want the parent and its one child", got)
	}
	if n := s.fake.Completions(); n != 1 {
		t.Errorf("the model wrote %d handoffs, want one: the second request was refused before asking", n)
	}
	if got := mustMeta(t, s.st, first.To).Continues; got != s.parent.ID {
		t.Errorf("the first child's continues changed to %q", got)
	}

	// The child is not itself compactable yet, and compacting the child of a compacted
	// conversation is a normal cut-over of a different conversation — one child each.
}

// A conversation long enough to need its own handoff is compacted by the same rules as any
// other: a child whose continues names the first child, and no second child for anybody.
func TestAChildCanItselfBeCarriedOn(t *testing.T) {
	s := startParent(t, 6120)
	s.answerWith(6120, 184)
	c := s.compactor(t, MethodTool)

	first, err := c.Compact(context.Background(), s.parent.ID, ReasonWindow)
	if err != nil {
		t.Fatalf("first Compact: %v", err)
	}
	// The child gets a turn, so it is a conversation like any other.
	if _, err := s.st.Append(first.To, store.Entry{
		Role: store.RoleUser, Author: store.AuthorApp, Content: "and carry on from there",
	}); err != nil {
		t.Fatalf("append to the child: %v", err)
	}

	second, err := c.Compact(context.Background(), first.To, ReasonWindow)
	if err != nil {
		t.Fatalf("Compact of the child: %v", err)
	}
	if second.To == "" || second.To == first.To {
		t.Fatalf("the grandchild id %q is not a conversation of its own", second.To)
	}
	if got := mustMeta(t, s.st, second.To).Continues; got != first.To {
		t.Errorf("the grandchild's continues = %q, want the child %q", got, first.To)
	}
	if got := idsIn(t, s.st); len(got) != 3 {
		t.Errorf("the store holds %v, want three conversations", got)
	}
	// The lineage is walked, not stored twice: the middle one names both neighbours and
	// the first still names only its child.
	if got := mustMeta(t, s.st, s.parent.ID).ContinuedBy; got != first.To {
		t.Errorf("the parent's continued_by = %q, want %q", got, first.To)
	}
}

// The handoff is stored text, never recomputed: projecting the child twice gives
// byte-identical messages, and it gives the same ones after the parent went on talking. A
// summary that changed between two reads of one conversation would undo the determinism
// internal/transcript exists to keep.
func TestTheChildProjectsTheSameBytesEveryTime(t *testing.T) {
	s := startParent(t, 6120)
	s.answerWith(6120, 184)

	res, err := s.compactor(t, MethodTool).Compact(context.Background(), s.parent.ID, ReasonWindow)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}

	first, err := json.Marshal(mustProject(t, s.st, res.To))
	if err != nil {
		t.Fatalf("marshal the child's projection: %v", err)
	}
	again, err := json.Marshal(mustProject(t, s.st, res.To))
	if err != nil {
		t.Fatalf("marshal it again: %v", err)
	}
	if !bytes.Equal(first, again) {
		t.Errorf("the child projected differently:\n%s\n%s", first, again)
	}

	// And it still does after the parent went on: the child's history is its own log, and
	// a handoff read out of the parent on demand would have moved under it.
	if _, err := s.st.Append(s.parent.ID, store.Entry{
		Role: store.RoleUser, Author: store.AuthorApp, Content: "the source is still posting here",
	}); err != nil {
		t.Fatalf("append to the parent: %v", err)
	}
	later, err := json.Marshal(mustProject(t, s.st, res.To))
	if err != nil {
		t.Fatalf("marshal it a third time: %v", err)
	}
	if !bytes.Equal(first, later) {
		t.Errorf("the child's projection changed when the parent was appended to:\n%s\n%s", first, later)
	}

	// The handoff is the whole of that projection, as written: no banner, no date, and no
	// "this conversation continues X" line added on the way out.
	msgs := mustProject(t, s.st, res.To)
	if len(msgs) != 1 || msgs[0].Role != store.RoleAssistant || msgs[0].Content != handoffSummary {
		t.Errorf("the child projects %+v, want the handoff alone as an assistant message", msgs)
	}
}

// A handoff longer than it was asked to be is stored whole and said once, naming the
// conversation. Cutting it at the cap would mean the text a conversation opens with is not
// the text its model wrote, and the tail is exactly the part a cut removes.
func TestAHandoffOverTheCapIsStoredWholeAndSaidOnce(t *testing.T) {
	const overCap = HandoffTokenCap + 401

	s := startParent(t, 9000)
	// The text method is the one that rambles, so it is the one this test asks for a long
	// answer from.
	s.fake.CannedReply = handoffSummary
	s.fake.CompletionTokens = overCap

	res, err := s.compactor(t, MethodText).Compact(context.Background(), s.parent.ID, ReasonWindow)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if !res.OverCap {
		t.Error("the result does not report the handoff as over the cap")
	}

	entries := mustRead(t, s.st, res.To)
	if len(entries) != 1 || entries[0].Content != handoffSummary {
		t.Fatalf("the handoff was not stored as it stands: %+v", entries)
	}
	m := mustMeta(t, s.st, res.To)
	if m.Compaction == nil || m.Compaction.HandoffTokens != overCap {
		t.Errorf("the record does not carry the over-cap length: %+v", m.Compaction)
	}

	if len(s.warned) != 1 {
		t.Fatalf("the over-cap handoff was said %d times, want once: %v", len(s.warned), s.warned)
	}
	// Naming the conversation is the point: a deployment with a hundred of them has to know
	// which one its model will not summarise briefly.
	for _, want := range []string{s.parent.ID, strconv.Itoa(overCap), strconv.Itoa(HandoffTokenCap)} {
		if !strings.Contains(s.warned[0], want) {
			t.Errorf("the line %q does not name %s", s.warned[0], want)
		}
	}
}

// A compaction call that failed leaves the conversation alone: still long, still usable,
// still not compacted, and nothing half-created in the store.
func TestAFailedCompactionCallCreatesNothing(t *testing.T) {
	for _, method := range Methods() {
		s := startParent(t, 6120)
		s.fake.Reply = func(fakeupstream.Request) (int, string) {
			return http.StatusBadRequest, `{"error":{"message":"the model is loaded elsewhere"}}`
		}

		if _, err := s.compactor(t, method).Compact(context.Background(), s.parent.ID, ReasonOverflow); !errors.Is(err, model.ErrUpstream) {
			t.Fatalf("%s: Compact error = %v, want the upstream error", method, err)
		}
		if got := idsIn(t, s.st); len(got) != 1 || got[0] != s.parent.ID {
			t.Errorf("%s: the store holds %v, want the parent alone", method, got)
		}
		if m := mustMeta(t, s.st, s.parent.ID); m.ContinuedBy != "" {
			t.Errorf("%s: the parent points at %q although nothing was written", method, m.ContinuedBy)
		}
	}
}

// The trigger: four fifths of the working window, measured against the window the next call
// will use. The remaining fifth is room for the handoff call itself, whose prompt is the
// whole conversation — a compaction measured against the window it exists to relieve is a
// request that overflows on the way to fixing an overflow.
func TestADueConversationIsOnePastFourFifthsOfItsWindow(t *testing.T) {
	c := &Compactor{}
	window := 1000

	for _, tc := range []struct {
		tokens int
		due    bool
	}{
		{Threshold(window) - 1, false},
		{Threshold(window), false}, // at the line is not past it
		{Threshold(window) + 1, true},
		{window, true},
		{0, false},
	} {
		if got := c.Due(model.Budget{Model: testModel, NCtx: window * 2, Working: window}, tc.tokens); got != tc.due {
			t.Errorf("a prompt of %d tokens against a window of %d: Due = %v, want %v",
				tc.tokens, window, got, tc.due)
		}
	}
	if Threshold(1000) != 800 {
		t.Errorf("Threshold(1000) = %d, want 800", Threshold(1000))
	}

	// A budget with no window is not a conversation to compact every turn of. A router
	// whose model entry carried no n_ctx reaches here with Working at zero, and refusing to
	// compact is the alternative to compounding a broken model list with a handoff per
	// message.
	if c.Due(model.Budget{Model: testModel}, 1_000_000) {
		t.Error("a budget with no working window reported itself as due")
	}
}

// The fallback is said once and not twice: running on the router's n_ctx instead of a
// configured model.max_context_tokens is a decision somebody else made, and the threshold a
// conversation gets cut at came from somewhere the operator did not set.
func TestTheWindowFallbackIsSaidOncePerModel(t *testing.T) {
	var warned []string
	c := &Compactor{Warn: func(format string, v ...any) {
		warned = append(warned, fmt.Sprintf(format, v...))
	}}

	// Inside the model's own length, with nothing configured: the fallback is in effect from
	// the first measurement, whether or not anything is compacted.
	budget := model.Budget{Model: testModel, NCtx: 4096, Working: 4096}
	for _, tokens := range []int{10, 3277, 3278} {
		want := tokens > 3276
		if got := c.Due(budget, tokens); got != want {
			t.Errorf("Due(%d tokens of a %d window) = %v, want %v", tokens, budget.Working, got, want)
		}
	}
	if len(warned) != 1 {
		t.Fatalf("the fallback was said %d times, want once: %v", len(warned), warned)
	}
	for _, want := range []string{"model.max_context_tokens", testModel, "4096", "3276"} {
		if !strings.Contains(warned[0], want) {
			t.Errorf("the fallback line %q does not name %s", warned[0], want)
		}
	}

	// A second model on the same compactor is worth its own line: two models can be
	// configured differently, and the line says which one it is talking about.
	if c.Due(model.Budget{Model: "SecondModel-1", NCtx: 1000, Working: 1000}, 10) {
		t.Error("10 tokens is not due")
	}
	if len(warned) != 2 {
		t.Fatalf("a second model produced %v, want one more line", warned)
	}
	if !strings.Contains(warned[1], "SecondModel-1") {
		t.Errorf("the second line %q does not name the second model", warned[1])
	}

	// A configured window inside the model's length says nothing at all: the operator set
	// that number, so there is no fallback to report.
	warned = nil
	if c.Due(model.Budget{Model: testModel, NCtx: 4096, Working: 2048}, 10) {
		t.Error("10 tokens is not due")
	}
	if len(warned) != 0 {
		t.Errorf("a configured window warned %v, want silence", warned)
	}
}

// A conversation's record always carries all three numbers, including when one of them is
// zero. A turn that overflowed before any call of it had reported a length has a
// from_prompt_tokens of 0 — the true answer, not a missing one — and a router that answered
// without usage leaves handoff_tokens at 0. Either written as an absent key would leave a
// reader told "a compacted conversation says these three things" counting two and
// inventing the third.
func TestTheRecordCarriesAllThreeNumbersEvenWhenOneIsZero(t *testing.T) {
	s := startParent(t, 0) // no call of this conversation has ever reported a length

	// A completion that wrote the handoff and said nothing about what it measured: no
	// usage key at all, which is what a router not reporting usage answers with.
	call := fmt.Sprintf(`{"id":"call_nousage","type":"function","function":{"name":%s,"arguments":%s}}`,
		fakeupstream.JSONString(ToolName),
		fakeupstream.JSONString(`{"summary":"doing: the first turn, which overflowed."}`))
	noUsage := fmt.Sprintf(`{"choices":[{"index":0,"message":{"role":"assistant",`+
		`"content":null,"tool_calls":[%s]},"finish_reason":"tool_calls"}]}`, call)
	s.fake.Reply = func(fakeupstream.Request) (int, string) { return http.StatusOK, noUsage }

	res, err := s.compactor(t, MethodTool).Compact(context.Background(), s.parent.ID, ReasonOverflow)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if res.Handoff.Tokens != 0 || res.OverCap {
		t.Errorf("a call that reported no usage measured %d tokens, over cap: %v",
			res.Handoff.Tokens, res.OverCap)
	}

	stored := metaOnDisk(t, s, res.To)
	rec, _ := stored["compaction"].(map[string]any)
	if rec == nil {
		t.Fatalf("the child's stored meta carries no compaction record: %+v", stored)
	}
	for _, field := range []struct {
		name  string
		value any
	}{{"method", MethodTool}, {"from_prompt_tokens", float64(0)}, {"handoff_tokens", float64(0)}} {
		got, ok := rec[field.name]
		if !ok {
			t.Errorf("the stored record has no %q key at all: %v", field.name, rec)
			continue
		}
		if got != field.value {
			t.Errorf("the stored record's %s = %v, want %v", field.name, got, field.value)
		}
	}
}

// A conversation gets one child even when two of its turns cross the threshold together.
// Without a per-conversation lock both read "no child yet" while neither has written one,
// both pay a model call for a handoff, and the loser's write is refused — which leaves a
// conversation holding a handoff that no parent names, breaking the one-child property the
// repoint ticket will want to rely on. The lock is what makes that pair of turns into two
// sequential ones: the second sees the first's child and is refused before it asks.
func TestTwoCutOversOfOneConversationLeaveOneChild(t *testing.T) {
	s := startParent(t, 6120)

	// The fake holds the first handoff open until the test lets it go, so the second
	// cut-over arrives while the first is inside its model call — the only moment the two
	// can disagree about whether a child exists.
	inFlight := make(chan struct{}, 1)
	release := make(chan struct{})
	s.fake.Reply = func(fakeupstream.Request) (int, string) {
		select {
		case inFlight <- struct{}{}:
		default:
		}
		<-release
		return http.StatusOK, summaryCallBody(6120, 184)
	}
	c := s.compactor(t, MethodTool)
	// Two cut-overs say things on this one compactor, so the lines are collected under a
	// lock: the shared helper's plain append is right for the sequential tests and would be
	// a data race between two of them.
	var warnMu sync.Mutex
	c.Warn = func(format string, v ...any) {
		warnMu.Lock()
		defer warnMu.Unlock()
		s.warned = append(s.warned, fmt.Sprintf(format, v...))
	}

	type outcome struct {
		res *Result
		err error
	}
	run := make(chan outcome, 2)
	start := func(reason Reason) {
		res, err := c.Compact(context.Background(), s.parent.ID, reason)
		run <- outcome{res, err}
	}
	go start(ReasonWindow)

	// Wait for the first call to be with the model, then start the second and give it time
	// to reach the lock. The sleep is not what the test asserts on — it only lets the
	// goroutine arrive — and with no lock in place the second cut-over would have reached
	// the fake by now, which the assertions below would show as two handoffs.
	select {
	case <-inFlight:
	case <-time.After(5 * time.Second):
		t.Fatal("the first cut-over never asked the model for a handoff")
	}
	go start(ReasonOverflow)
	time.Sleep(150 * time.Millisecond)
	close(release)

	var got []outcome
	for i := 0; i < 2; i++ {
		select {
		case o := <-run:
			got = append(got, o)
		case <-time.After(10 * time.Second):
			t.Fatal("a cut-over never finished after the fake was released")
		}
	}

	var won, lost *outcome
	for i := range got {
		switch {
		case got[i].err == nil:
			won = &got[i]
		case errors.Is(got[i].err, ErrAlreadyCompacted):
			lost = &got[i]
		default:
			t.Errorf("Compact failed as %v, want either the cut-over or the no-second-child refusal", got[i].err)
		}
	}
	if won == nil || lost == nil {
		t.Fatalf("the two cut-overs came back as %v: want one done and one refused", got)
	}
	if won.res.To == "" {
		t.Fatal("the cut-over that happened named no child")
	}

	// The refusal names the child that exists, which is what the loser was trying to make.
	var done *AlreadyCompactedError
	if !errors.As(lost.err, &done) || done.ContinuedBy != won.res.To {
		t.Errorf("the refused cut-over says %v, want it to name %q", lost.err, won.res.To)
	}

	// One handoff was paid for, one child exists, and it is the one the parent names: no
	// orphan holding a handoff nobody points at.
	if n := s.fake.Completions(); n != 1 {
		t.Errorf("the model wrote %d handoffs for one conversation, want one", n)
	}
	if ids := idsIn(t, s.st); len(ids) != 2 {
		t.Errorf("the store holds %v, want the parent and one child", ids)
	}
	if got := mustMeta(t, s.st, s.parent.ID).ContinuedBy; got != won.res.To {
		t.Errorf("the parent's continued_by = %q, want the child that exists %q", got, won.res.To)
	}
	if got := mustMeta(t, s.st, won.res.To); got.Continues != s.parent.ID {
		t.Errorf("the child's continues = %q, want the parent %q", got.Continues, s.parent.ID)
	}
	if entries := mustRead(t, s.st, won.res.To); len(entries) != 1 || entries[0].Content != handoffSummary {
		t.Errorf("the child holds %d entries, want the one handoff: %+v", len(entries), entries)
	}

	// Neither cut-over had anything to warn about: the handoff is under the cap, and the
	// window was configured rather than taken from the router.
	if len(s.warned) != 0 {
		t.Errorf("the two cut-overs warned %v, want silence", s.warned)
	}

	// And the lock did not stay held: the child is an ordinary conversation, compactable
	// on its own account.
	if _, err := c.Compact(context.Background(), won.res.To, ReasonWindow); err != nil {
		t.Errorf("compacting the child afterwards: %v", err)
	}
}

// The method recorded is the one that wrote the handoff, not the one config says now: a
// conversation compacted with `tool` stays a `tool` conversation after the deployment moves
// to `text`.
func TestTheMethodWrittenIsTheMethodRecorded(t *testing.T) {
	for _, method := range Methods() {
		s := startParent(t, 6120)
		if method == MethodTool {
			s.answerWith(6120, 100)
		} else {
			s.fake.CannedReply = handoffSummary
		}

		res, err := s.compactor(t, method).Compact(context.Background(), s.parent.ID, ReasonWindow)
		if err != nil {
			t.Fatalf("Compact with %s: %v", method, err)
		}
		if got := mustMeta(t, s.st, res.To).Compaction.Method; got != method {
			t.Errorf("the %s cut-over recorded method %q", method, got)
		}
		if got := res.Handoff.Method; got != method {
			t.Errorf("the %s cut-over reported method %q", method, got)
		}
		if entries := mustRead(t, s.st, res.To); len(entries) != 1 || entries[0].Content != handoffSummary {
			t.Errorf("the %s cut-over stored %+v", method, entries)
		}
	}
}
