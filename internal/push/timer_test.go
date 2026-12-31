// The timer's half of the push surface. The offer path above it is untouched
// by design — these tests exist to pin both halves of that sentence: a timer
// notification reaches the subscriptions once each, and an offer notification
// still means exactly what it meant before the word "timer" existed.
//
// The fake Pusher is the one in notifier_test.go's shape: record what the
// Notifier hands over, answer what the test programs. Everything above it —
// the separate timer queue, the fan-out, the gone pruning — is the real code.

package push

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"orc.man/internal/store"
)

// timerPusher records every send and answers per-endpoint statuses.
type timerPusher struct {
	mu     sync.Mutex
	delay  time.Duration
	status map[string]int // endpoint -> status; absent means 201
	sent   []string
}

func (p *timerPusher) Send(_ context.Context, sub Subscription, payload []byte) (int, error) {
	if p.delay > 0 {
		time.Sleep(p.delay)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sent = append(p.sent, string(payload))
	if s, ok := p.status[sub.Endpoint]; ok {
		return s, nil
	}
	return http.StatusCreated, nil
}

func (p *timerPusher) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.sent)
}

func (p *timerPusher) all() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.sent...)
}

// timerHarness is main.go's assembly with the internet replaced by the
// recorder: a running Notifier, a registry holding the given endpoints (two
// by default), warnings a test can read.
type timerHarness struct {
	notifier *Notifier
	pusher   *timerPusher
	subs     *Registry

	mu    sync.Mutex
	warns []string
}

func (h *timerHarness) lines() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.warns...)
}

func timerNotifier(t *testing.T, st *store.Store, endpoints []string, statuses map[string]int) *timerHarness {
	t.Helper()
	if endpoints == nil {
		endpoints = []string{"https://push.example/fm/one", "https://push.example/fm/two"}
	}
	h := &timerHarness{pusher: &timerPusher{status: statuses}}
	h.subs = NewRegistry(t.TempDir())
	for _, e := range endpoints {
		if err := h.subs.Put(Subscription{Endpoint: e, Keys: subKeys("pk", "auth")}); err != nil {
			t.Fatalf("put subscription %s: %v", e, err)
		}
	}
	h.notifier = NewNotifier(st, h.subs, h.pusher)
	h.notifier.Warn = func(format string, v ...any) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.warns = append(h.warns, fmt.Sprintf(format, v...))
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go h.notifier.Run(ctx)
	return h
}

// One fired timer, two phones: one notification each, and the body says
// timer — a phone deciding what to show reads kind first, and the prompt it
// shows is the very line the transcript kept.
func TestTimerNotificationReachesEverySubscriptionOnce(t *testing.T) {
	st, convID, _ := offerConversation(t)
	h := timerNotifier(t, st, nil, nil)

	h.notifier.NotifyTimer(convID, "tim_abc12345", KindTimer, `timer-up: "kettle"`)

	deadline := time.Now().Add(3 * time.Second)
	for h.pusher.count() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := h.pusher.count(); got != 2 {
		t.Fatalf("%d pushes for one fired timer with two subscriptions, want 2", got)
	}
	bodies := map[string]int{}
	for _, raw := range h.pusher.all() {
		var payload map[string]any
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			t.Fatalf("payload: %v", err)
		}
		if payload["kind"] != KindTimer {
			t.Errorf("payload kind = %v, want %q: a phone cannot tell a timer from anything else without it",
				payload["kind"], KindTimer)
		}
		if payload["prompt"] != `timer-up: "kettle"` {
			t.Errorf("payload prompt = %v, want the line the transcript kept", payload["prompt"])
		}
		if payload["timer_id"] != "tim_abc12345" {
			t.Errorf("payload timer_id = %v", payload["timer_id"])
		}
		if payload["conversation_id"] != convID {
			t.Errorf("payload conversation_id = %v, want %q", payload["conversation_id"], convID)
		}
		if payload["title"] != "deploy 7c4e" {
			t.Errorf("payload title = %v, want the conversation title", payload["title"])
		}
		bodies[raw]++
	}
	// Both subscriptions got the same body, once each: two phones, one event.
	if len(bodies) != 1 {
		t.Errorf("the two subscriptions got different bodies: %v", bodies)
	}
}

// A fired reminder wakes the phone with kind reminder and the zone-bearing
// line the log kept. The phone tells it from a countdown by the field — a
// different field value, not a different payload shape, because one queue
// fans out both kinds and a second shape would be a second path to audit —
// and the person tells it from a waiting offer by the sentence alone.
func TestReminderNotificationSaysReminderAndCarriesItsZone(t *testing.T) {
	st, convID, _ := offerConversation(t)
	h := timerNotifier(t, st, nil, nil)

	line := `reminder-up: "call the vet" (set for 2026-11-27 09:00 Europe/Berlin)`
	h.notifier.NotifyTimer(convID, "tim_rem00001", KindReminder, line)

	deadline := time.Now().Add(3 * time.Second)
	for h.pusher.count() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := h.pusher.count(); got != 2 {
		t.Fatalf("%d pushes for one fired reminder with two subscriptions, want 2", got)
	}
	for _, raw := range h.pusher.all() {
		var payload map[string]any
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			t.Fatalf("payload: %v", err)
		}
		if payload["kind"] != KindReminder {
			t.Errorf("payload kind = %v, want %q: a phone cannot tell a reminder from a countdown without it",
				payload["kind"], KindReminder)
		}
		if payload["prompt"] != line {
			t.Errorf("payload prompt = %v, want the zone-bearing line the transcript kept", payload["prompt"])
		}
		if payload["timer_id"] != "tim_rem00001" {
			t.Errorf("payload timer_id = %v: a reminder is tagged by its own id, not a second field", payload["timer_id"])
		}
	}
}

// The two categories stay tellable apart, which is the whole of a worker being
// able to treat them differently. A question declares itself with kind
// "question" and a count; a fired row declares itself with its own kind and a
// timer_id and no count. Nothing about one is inferred from the absence of the
// other, and the ids each carry are the ones the worker must not use as a tag
// for the other's row.
func TestQuestionAndEventPayloadsDeclareThemselves(t *testing.T) {
	st, convID, offerID := offerConversation(t)
	h := timerNotifier(t, st, nil, nil)

	h.notifier.NotifyQuestions(convID)

	deadline := time.Now().Add(3 * time.Second)
	for h.pusher.count() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if h.pusher.count() != 2 {
		t.Fatalf("%d pushes for one offer, want 2", h.pusher.count())
	}
	for _, raw := range h.pusher.all() {
		var payload map[string]any
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			t.Fatalf("payload: %v", err)
		}
		if payload["kind"] != KindQuestion {
			t.Errorf("the question payload's kind = %v, want %q: a worker that cannot see it is a bell that cannot be told from an event",
				payload["kind"], KindQuestion)
		}
		if payload["offer_id"] != offerID || payload["conversation_id"] != convID {
			t.Errorf("question payload ids = %v/%v, want %q/%q",
				payload["offer_id"], payload["conversation_id"], offerID, convID)
		}
		if payload["count"] != float64(1) {
			t.Errorf("question payload count = %v, want 1", payload["count"])
		}
		// A fired row's field, absent here: a question that grew a timer_id
		// would be tagged as an event and stack instead of replacing.
		if _, ok := payload["timer_id"]; ok {
			t.Errorf("the question payload grew a timer_id: %v", payload)
		}
	}
}

// The handoff returns before the push service answers, and the two queues
// are genuinely separate: a conversation's bell may sit in the first while a
// fired row goes out of the second, and one queue's wait is never the other's
// delay.
func TestNotifyTimerDoesNotWaitAndDoesNotShareTheQuestionQueue(t *testing.T) {
	st, convID, _ := offerConversation(t)
	h := timerNotifier(t, st, []string{"https://push.example/only"}, nil)
	h.pusher.delay = 250 * time.Millisecond

	// The pusher is now holding the conversation's bell; the timer must not
	// queue behind it.
	h.notifier.NotifyQuestions(convID)
	start := time.Now()
	h.notifier.NotifyTimer(convID, "tim_now12345", KindTimer, `timer-up: "kettle"`)
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Errorf("NotifyTimer took %s against a 250ms push service: it waited for delivery", elapsed)
	}

	deadline := time.Now().Add(3 * time.Second)
	for h.pusher.count() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	kinds := map[string]int{}
	for _, raw := range h.pusher.all() {
		var payload map[string]any
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			t.Fatalf("payload: %v", err)
		}
		k, _ := payload["kind"].(string)
		if k == "" {
			k = "(kindless)"
		}
		kinds[k]++
	}
	if kinds[KindQuestion] != 1 || kinds[KindTimer] != 1 {
		t.Errorf("queue kinds = %v, want the conversation's one push and the timer's one", kinds)
	}
}

// 404 and 410 forget the subscription — the same bargain the offer path
// makes — and a 500 keeps it and gives up without a retry: the timer's
// notification is one event, and re-sending it later would ring the same
// event twice on a phone that was merely busy.
func TestTimerDeliveryPrunesGoneAndDoesNotRetryErrors(t *testing.T) {
	st, convID, _ := offerConversation(t)

	endpoints := []string{"https://push.example/gone", "https://push.example/unsent", "https://push.example/busy"}
	statuses := map[string]int{
		"https://push.example/gone":   http.StatusNotFound,
		"https://push.example/unsent": http.StatusGone,
		"https://push.example/busy":   http.StatusInternalServerError,
	}
	h := timerNotifier(t, st, endpoints, statuses)

	h.notifier.NotifyTimer(convID, "tim_multi001", KindTimer, `timer-up: "kettle"`)

	deadline := time.Now().Add(3 * time.Second)
	for h.pusher.count() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := h.pusher.count(); got != 3 {
		t.Fatalf("%d sends, want one per subscription", got)
	}
	time.Sleep(200 * time.Millisecond)
	if got := h.pusher.count(); got != 3 {
		t.Errorf("%d sends after the round: the 500 was retried, which would re-ring one event", got)
	}
	if h.subs.Count() != 1 {
		t.Errorf("%d subscriptions left, want only the 500's: 404 and 410 are gone", h.subs.Count())
	}
	if !slices.ContainsFunc(h.subs.List(), func(s Subscription) bool { return s.Endpoint == "https://push.example/busy" }) {
		t.Error("the server-error subscription was pruned; only gone subscriptions are")
	}
	traced := false
	for _, l := range h.lines() {
		if strings.Contains(l, "500") {
			traced = true
		}
	}
	if !traced {
		t.Errorf("the 500 gave up without a trace: %v", h.lines())
	}
}

// Nobody is listening: the delivery pass says nothing at all. The transcript
// keeps the fired line either way — that is the scheduler's job, not this
// one's — but the push path on an empty registry owes no receipt, no
// warning, and no noise.
func TestTimerNotificationWithNoSubscribersStaysSilent(t *testing.T) {
	st, convID, _ := offerConversation(t)

	subs := NewRegistry(t.TempDir())
	rec := &timerPusher{}
	var warns []string
	n := NewNotifier(st, subs, rec)
	n.Warn = func(format string, v ...any) { warns = append(warns, fmt.Sprintf(format, v...)) }
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go n.Run(ctx)

	n.NotifyTimer(convID, "tim_lonely01", KindTimer, `timer-up: "kettle"`)

	time.Sleep(200 * time.Millisecond)
	if rec.count() != 0 {
		t.Errorf("%d pushes with no subscriptions", rec.count())
	}
	if len(warns) != 0 {
		t.Errorf("the empty fan-out said things: %v", warns)
	}
}

// A timer whose conversation is gone before the notification is built is
// delivered to nobody and says nothing: the racing delete's silence.
func TestTimerNotificationIntoADeletedConversationIsSilent(t *testing.T) {
	st, convID, _ := offerConversation(t)
	h := timerNotifier(t, st, nil, nil)

	if err := st.Delete(convID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	h.notifier.NotifyTimer(convID, "tim_orphan01", KindTimer, `timer-up: "kettle"`)

	time.Sleep(200 * time.Millisecond)
	if h.pusher.count() != 0 {
		t.Errorf("%d pushes for a deleted conversation: %+v", h.pusher.count(), h.pusher.all())
	}
	if got := h.lines(); len(got) != 0 {
		t.Errorf("the lost notification said things: %v", got)
	}
}
