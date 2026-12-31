// The fan-out: what the worker does with a conversation whose questions
// changed, who it tells, who it forgets, and what it never does — block a
// request, retry a refusal, or keep a question count of its own.
//
// The counting lives in questions.go and has its own tests. What this file is
// about is the delivery of what it worked out: one payload per handoff to every
// subscription, carrying the conversation's state rather than a transition's.
// That is why no test here can hand the notifier a count: NotifyQuestions names
// a conversation, and the payload says what the store said when the note was
// delivered. A bell that can drift is a bell that counts somewhere else.
//
// The fake Pusher here is the "fake push endpoint" the whole design is
// written against: it records calls, sleeps on request, and answers whatever
// status a test needs. The real sender's own behaviour is webpush_test's
// problem; this file is about the Notifier over a channel.

package push

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"orc.man/internal/store"
)

// fakePusher is the push service a test can program: a delay per send, a
// status (or a status per endpoint), and a log of what arrived.
type fakePusher struct {
	mu sync.Mutex

	delay  time.Duration
	status int            // the answer for everyone, when perEndpoint says nothing
	gone   map[string]int // endpoint -> status, for the endpoints named here

	sent  []sentPush
	calls map[string]int // endpoint -> times asked, for the no-retry claim
}

type sentPush struct {
	endpoint string
	payload  []byte
}

func (f *fakePusher) Send(_ context.Context, sub Subscription, payload []byte) (int, error) {
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls == nil {
		f.calls = map[string]int{}
	}
	f.calls[sub.Endpoint]++
	f.sent = append(f.sent, sentPush{endpoint: sub.Endpoint, payload: append([]byte(nil), payload...)})
	if s, ok := f.gone[sub.Endpoint]; ok {
		return s, nil
	}
	if f.status != 0 {
		return f.status, nil
	}
	return http.StatusCreated, nil
}

func (f *fakePusher) count(endpoint string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[endpoint]
}

func (f *fakePusher) sends() []sentPush {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sentPush(nil), f.sent...)
}

// offerConversation puts one committed choice offer into a fresh store and
// returns (conversation id, offer id) — the conversation NotifyQuestions is
// handed, and the question the worker must find again by reading the log.
func offerConversation(t *testing.T) (*store.Store, string, string) {
	t.Helper()
	st := store.New(t.TempDir())
	meta, err := st.Create(store.NewConversation{Title: "deploy 7c4e"})
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	e, err := st.Append(meta.ID, store.Entry{
		Role:    store.RoleChoice,
		Author:  store.AuthorApp,
		OfferID: store.NewID(),
		Prompt:  "Deploy the release now?",
		Options: []store.Option{{ID: store.NewID(), Name: "yes"}},
		Reply:   true,
	})
	if err != nil {
		t.Fatalf("append the offer: %v", err)
	}
	return st, meta.ID, e.OfferID
}

// startNotifier runs n in its own goroutine and returns a stop function that
// cancels the worker and waits for Run to return. A test that wants the whole
// set of warnings the worker produced calls stop before it reads: the wait is
// the happens-before edge between the last warnf on the worker's goroutine
// and the read on the test's, which is what turns "the log says 410" from a
// coin flip into a fact. The cleanup stops and joins too, so a test that
// never calls stop still never leaves Run racing the end of the test.
func startNotifier(t *testing.T, n *Notifier) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-done
	})
	go func() {
		defer close(done)
		n.Run(ctx)
	}()
	return func() {
		cancel()
		<-done
	}
}

// warnRecorder is the Warn hook for tests that want the lines. Notifier calls
// the hook synchronously on the goroutine that logs — Run's delivery worker,
// or a test calling NotifyQuestions — so a bare slice behind it is a data race
// with that goroutine, not a warning list. Every append here is under the
// mutex; drain() hands over what has been recorded, and a test that has
// stopped the notifier first (see startNotifier) sees exactly the lines the
// delivery produced and no chance of another.
type warnRecorder struct {
	mu    sync.Mutex
	lines []string
}

func (r *warnRecorder) record(format string, v ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, fmt.Sprintf(format, v...))
}

func (r *warnRecorder) drain() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	got := r.lines
	r.lines = nil
	return got
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// The payload, field for field: the kind that tells the worker this is the
// conversation's question row, a label built on the count, the oldest
// question's own line, the conversation to open, the count itself, and the id
// of the question named. Nothing else belongs in a notification body, and the
// test says so by refusing a payload that grew.
//
// What is deliberately not here: any id the worker would use as a tag. The row
// is tagged by conversation, so a second question replaces it instead of
// stacking, and the ids ride along as fields to open and name with.
func TestNotifierPayloadNamesTheConversationAndItsCount(t *testing.T) {
	st, convID, offerID := offerConversation(t)
	subs := NewRegistry(t.TempDir())
	endpoint := "https://push.example/fm/abc"
	if err := subs.Put(Subscription{Endpoint: endpoint, Keys: subKeys("pk", "auth")}); err != nil {
		t.Fatalf("Put: %v", err)
	}

	p := &fakePusher{}
	n := NewNotifier(st, subs, p)
	startNotifier(t, n)
	n.NotifyQuestions(convID)

	waitFor(t, "the push to arrive", func() bool { return len(p.sends()) > 0 })

	var got map[string]any
	if err := json.Unmarshal(p.sends()[0].payload, &got); err != nil {
		t.Fatalf("the payload is not JSON: %v", err)
	}
	want := map[string]any{
		"kind":            KindQuestion,
		"title":           "1 waiting in deploy 7c4e",
		"prompt":          "Deploy the release now?",
		"conversation_id": convID,
		"count":           float64(1),
		"offer_id":        offerID,
	}
	if len(got) != len(want) {
		t.Errorf("the payload has %d fields, want exactly the 6 the service worker reads: %v", len(got), got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("payload[%q] = %v, want %v", k, got[k], v)
		}
	}
	// ask_id stays absent while the oldest question is an offer: an empty
	// field the worker has to test for is a field that will be used wrong.
	if _, ok := got["ask_id"]; ok {
		t.Errorf("an offer's payload carries an ask_id: %v", got)
	}
}

// One push per subscription per offer: two browsers subscribed, one offer
// committed, two POSTs and no more — and a second offer doubles it exactly.
func TestNotifierSendsOncePerSubscriptionPerOffer(t *testing.T) {
	st, convID, _ := offerConversation(t)
	subs := NewRegistry(t.TempDir())
	for _, e := range []string{"https://push.example/a", "https://push.example/b"} {
		if err := subs.Put(Subscription{Endpoint: e, Keys: subKeys("pk", "auth")}); err != nil {
			t.Fatalf("Put %s: %v", e, err)
		}
	}

	p := &fakePusher{}
	n := NewNotifier(st, subs, p)
	startNotifier(t, n)
	n.NotifyQuestions(convID)

	waitFor(t, "both subscriptions to be pushed", func() bool { return len(p.sends()) >= 2 })
	// The queue is empty and the worker idle by now; give the fake a moment
	// to be wrong in case it was about to double up.
	time.Sleep(50 * time.Millisecond)
	if got := len(p.sends()); got != 2 {
		t.Fatalf("%d pushes for one offer and two subscriptions, want 2", got)
	}
	seen := map[string]bool{}
	for _, s := range p.sends() {
		seen[s.endpoint] = true
	}
	if !seen["https://push.example/a"] || !seen["https://push.example/b"] {
		t.Errorf("the two subscriptions did not each get the offer: %v", seen)
	}

	// The same offer again is a second delivery by design (the caller
	// decides when an offer is news); a second offer for the same pair is
	// another 2. Two offers are what "exactly one push per offer" is about:
	// 4 POSTs, one per offer-subscription pair.
	n.NotifyQuestions(convID)
	waitFor(t, "the second round", func() bool { return len(p.sends()) >= 4 })
	time.Sleep(50 * time.Millisecond)
	if got := len(p.sends()); got != 4 {
		t.Errorf("%d pushes for two notifications of one offer, want 4", got)
	}
}

// 404 and 410 are the push service saying "nobody lives here any more": the
// subscription goes from the store and the log, not just from memory.
func TestNotifierDeletesGoneSubscriptions(t *testing.T) {
	st, convID, _ := offerConversation(t)
	subs := NewRegistry(t.TempDir())
	gone := "https://push.example/gone"
	live := "https://push.example/live"
	for _, e := range []string{gone, live} {
		if err := subs.Put(Subscription{Endpoint: e, Keys: subKeys("pk", "auth")}); err != nil {
			t.Fatalf("Put %s: %v", e, err)
		}
	}

	p := &fakePusher{gone: map[string]int{gone: http.StatusGone}}
	rec := &warnRecorder{}
	n := NewNotifier(st, subs, p)
	n.Warn = rec.record
	stop := startNotifier(t, n)
	n.NotifyQuestions(convID)

	waitFor(t, "the gone subscription to be pruned", func() bool { return subs.Count() == 1 })
	// Stop the worker and wait for Run to return before reading anything it
	// touched. The prune line is logged after the removal, so waiting for the
	// count alone could still overlap the warnf; waiting for Run covers every
	// line this offer produced, and the read below happens-after the last write.
	stop()
	if subs.List()[0].Endpoint != live {
		t.Errorf("the wrong subscription was pruned: %+v", subs.List())
	}
	// And it reached the file: a restart must not resurrect a dead endpoint.
	if NewRegistry(filepath.Dir(subs.path)).Count() != 1 {
		t.Error("the pruning did not reach the file")
	}
	joined := strings.Join(rec.drain(), "\n")
	if !strings.Contains(joined, "push.example") || !strings.Contains(joined, "410") {
		t.Errorf("the pruning was not logged with the host and the status: %q", joined)
	}
	if strings.Contains(joined, "/gone") {
		t.Errorf("the log line carries the endpoint path, which is the bearer half: %q", joined)
	}
}

// Every other failure — a 500, a transport error — is a log line with the
// endpoint's host and the status, and exactly one attempt. A notification
// service having a bad day must not turn the notifier into a retry storm.
func TestNotifierLogsFailuresAndDoesNotRetry(t *testing.T) {
	st, convID, _ := offerConversation(t)
	subs := NewRegistry(t.TempDir())
	endpoint := "https://grumpy.push.example/x"
	if err := subs.Put(Subscription{Endpoint: endpoint, Keys: subKeys("pk", "auth")}); err != nil {
		t.Fatalf("Put: %v", err)
	}

	p := &fakePusher{status: http.StatusInternalServerError}
	var warnings []string
	var mu sync.Mutex
	n := NewNotifier(st, subs, p)
	n.Warn = func(format string, v ...any) {
		mu.Lock()
		defer mu.Unlock()
		warnings = append(warnings, fmt.Sprintf(format, v...))
	}
	startNotifier(t, n)
	n.NotifyQuestions(convID)

	waitFor(t, "the failed attempt to be logged", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(warnings) > 0
	})
	time.Sleep(150 * time.Millisecond)
	if got := p.count(endpoint); got != 1 {
		t.Errorf("a 500 bought %d attempts, want 1: no retry ladder, no storm", got)
	}
	if subs.Count() != 1 {
		t.Error("a 500 is not a gone subscription; the row must stand")
	}
	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(warnings, "\n")
	if !strings.Contains(joined, "grumpy.push.example") || !strings.Contains(joined, "500") {
		t.Errorf("the failure was not logged with the host and the status: %q", joined)
	}
}

// The other half of that log line: what stays out of it. An endpoint's path
// is a bearer credential — whoever holds it can notify that browser — so the
// rule is "the host, nothing else", and the rule has to hold for the one
// input that has no host to read: a value some other hand wrote into
// push_subscriptions.json. Echoing an unparseable endpoint because it could
// not be parsed is the exception eating the rule, so those are described by
// digest instead — enough to find the row, not enough to use it.
func TestHostOfNeverRevealsThePath(t *testing.T) {
	const secret = "/v1/push/message/1OfxqS7cKt3dVgqLZ0mY"
	for _, c := range []struct {
		name string
		got  string
		want string
	}{
		{"a host", hostOf("https://push.example" + secret), "push.example"},
		{"a host and port", hostOf("https://push.example:443" + secret), "push.example"},
		// No scheme, so no host: this parses, and parses into nothing that
		// identifies a push service.
		{"no host at all", hostOf("/push" + secret), ""},
		// Something that is not a URL in any sense.
		{"not a URL", hostOf("https:// %%" + secret), ""},
	} {
		if c.want != "" {
			if c.got != c.want {
				t.Errorf("%s: hostOf gave %q, want %q", c.name, c.got, c.want)
			}
			continue
		}
		if strings.Contains(c.got, "1OfxqS7cKt3dVgqLZ0mY") || strings.Contains(c.got, "/") {
			t.Errorf("%s: hostOf gave %q, which carries part of the endpoint", c.name, c.got)
		}
		if !strings.Contains(c.got, "sha256") {
			t.Errorf("%s: hostOf gave %q, which does not say how to find the row", c.name, c.got)
		}
	}

	// The digest is of the endpoint, and stable: the same bad row logs the
	// same handle on every offer, which is what makes the line followable.
	bad := "https://[::1" + secret
	first, again := hostOf(bad), hostOf(bad)
	if first != again {
		t.Errorf("hostOf is not stable for one endpoint: %q then %q", first, again)
	}
	sum := sha256.Sum256([]byte(bad))
	if want := fmt.Sprintf("%x", sum[:6]); !strings.Contains(first, want) {
		t.Errorf("hostOf %q does not carry sha256(%q)'s prefix %s", first, bad, want)
	}
}

// The same promise from the worker's side, where the string is only ever
// seen in a log line: a stored endpoint with no readable host fails, the
// failure is logged, and the credential in it stays in the file.
func TestGoneSubscriptionLogLineHoldsNoEndpointPath(t *testing.T) {
	st, convID, _ := offerConversation(t)
	subs := NewRegistry(t.TempDir())
	const stored = "/push/v1/message/1OfxqS7cKt3dVgqLZ0mY"
	if err := subs.Put(Subscription{Endpoint: stored, Keys: subKeys("pk", "auth")}); err != nil {
		t.Fatalf("Put: %v", err)
	}

	var warnings []string
	var mu sync.Mutex
	n := NewNotifier(st, subs, &fakePusher{status: http.StatusBadGateway})
	n.Warn = func(format string, v ...any) {
		mu.Lock()
		defer mu.Unlock()
		warnings = append(warnings, fmt.Sprintf(format, v...))
	}
	startNotifier(t, n)
	n.NotifyQuestions(convID)

	waitFor(t, "the failed attempt to be logged", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(warnings) > 0
	})
	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(warnings, "\n")
	if strings.Contains(joined, "1OfxqS7cKt3dVgqLZ0mY") {
		t.Errorf("the log carries the endpoint's bearer path: %q", joined)
	}
	if !strings.Contains(joined, "sha256") {
		t.Errorf("the log names neither a host nor a digest for the row: %q", joined)
	}
}

// The seam between the fake and the real thing, which is where this feature's
// last two defects hid. Every log-hygiene test above hands the Notifier a fake
// whose errors are strings written by hand, and the sender's own tests never
// take its transport-error branch — so nothing joined the two, and net/http's
// habit of putting the whole request URL, bearer path included, into every
// transport failure went unseen by exactly the tests that promise it is covered
// (the `Do` error text is `Post "https://host/path": dial tcp: …`, path and
// all). Here the real Sender fails for real — a port that refuses, a host that
// does not speak TLS, a stored value that is not a URL — and what it hands back
// goes into the package log the way production would put it there.
func TestRealSenderTransportFailuresKeepTheEndpointOutOfTheLog(t *testing.T) {
	st, convID, _ := offerConversation(t)
	keys, err := LoadOrCreateKeys("", t.TempDir())
	if err != nil {
		t.Fatalf("vapid keys: %v", err)
	}

	// A port nothing listens on: a listener's address, closed. That is what a
	// push service that is down looks like to a dialler, and it fails fast.
	dead, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve a port to leave dead: %v", err)
	}
	deadAddr := dead.Addr().String()
	dead.Close()

	// A live port that speaks plain http under an https endpoint: the TLS
	// handshake fails, and net/http builds that error the same way.
	plain := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {}))
	defer plain.Close()

	const secret = "1OfxqS7cKt3dVgqLZ0mY"
	for _, tc := range []struct {
		name     string
		endpoint string
		want     string // what the line must still be able to say
	}{
		{"connection refused", "https://" + deadAddr + "/fcm/send/" + secret, "127.0.0.1"},
		{"no tls on the other end",
			"https://" + strings.TrimPrefix(plain.URL, "http://") + "/fcm/send/" + secret, "127.0.0.1"},
		// A row somebody edited into push_subscriptions.json by hand: no host to
		// read, so the digest is the handle — and the string itself stays out.
		{"endpoint that does not parse", "https:// %%" + secret, "sha256"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sub, _, _ := testSubscription(t, tc.endpoint)
			subs := NewRegistry(t.TempDir())
			if err := subs.Put(sub); err != nil {
				t.Fatalf("Put: %v", err)
			}

			var lines []string
			var mu sync.Mutex
			n := NewNotifier(st, subs, NewSender(keys, "mailto:ops@example.org"))
			n.Warn = func(format string, v ...any) {
				mu.Lock()
				defer mu.Unlock()
				lines = append(lines, fmt.Sprintf(format, v...))
			}
			startNotifier(t, n)
			n.NotifyQuestions(convID)

			waitFor(t, "the real failure to be logged", func() bool {
				mu.Lock()
				defer mu.Unlock()
				return len(lines) > 0
			})

			mu.Lock()
			defer mu.Unlock()
			joined := strings.Join(lines, "\n")
			if strings.Contains(joined, secret) {
				t.Errorf("the log holds the endpoint's bearer path:\n%s", joined)
			}
			if !strings.Contains(joined, convID) {
				t.Errorf("the log does not say which conversation failed:\n%s", joined)
			}
			if !strings.Contains(joined, tc.want) {
				t.Errorf("the log does not name the failure by %s:\n%s", tc.want, joined)
			}
		})
	}
}

// A status outside the small set a push service is expected to answer with — a
// redirect from whatever else listens on that port, an informational reply, a
// 3xx from a proxy — is still an answer about a push that did not happen. It
// gets the same line as any other refusal rather than falling between the
// cases, which is how a misconfigured endpoint could otherwise deliver nothing
// and say nothing.
func TestNotifierLogsAStatusItDidNotExpect(t *testing.T) {
	st, convID, _ := offerConversation(t)
	subs := NewRegistry(t.TempDir())
	const endpoint = "https://misconfigured.push.example/fm/PATHSECRET"
	if err := subs.Put(Subscription{Endpoint: endpoint, Keys: subKeys("pk", "auth")}); err != nil {
		t.Fatalf("Put: %v", err)
	}

	p := &fakePusher{status: http.StatusMovedPermanently}
	var lines []string
	var mu sync.Mutex
	n := NewNotifier(st, subs, p)
	n.Warn = func(format string, v ...any) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, fmt.Sprintf(format, v...))
	}
	startNotifier(t, n)
	n.NotifyQuestions(convID)

	waitFor(t, "the unexpected status to be logged", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(lines) > 0
	})
	time.Sleep(100 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "misconfigured.push.example") || !strings.Contains(joined, "301") {
		t.Errorf("the 301 was not logged with the host and the status:\n%s", joined)
	}
	if strings.Contains(joined, "PATHSECRET") {
		t.Errorf("the log carries the endpoint's bearer path:\n%s", joined)
	}
	if strings.Contains(joined, "accepted") {
		t.Errorf("a redirect was counted as an accepted push:\n%s", joined)
	}
	if subs.Count() != 1 {
		t.Error("a 301 is not the push service saying the subscription is gone")
	}
	if got := p.count(endpoint); got != 1 {
		t.Errorf("an unexpected status bought %d attempts, want 1", got)
	}
}

// The request-path promise, measured: NotifyQuestions on a push service that
// sleeps returns in microseconds, and even a full queue cannot make it
// wait. This is the half the HTTP-level latency test leans on; this half
// needs no HTTP to say it.
func TestNotifyQuestionsNeverWaitsForThePusher(t *testing.T) {
	st, convID, _ := offerConversation(t)
	subs := NewRegistry(t.TempDir())
	if err := subs.Put(Subscription{Endpoint: "https://slow.push.example/x", Keys: subKeys("pk", "auth")}); err != nil {
		t.Fatalf("Put: %v", err)
	}

	p := &fakePusher{delay: 500 * time.Millisecond}
	var warnings []string
	var mu sync.Mutex
	n := NewNotifier(st, subs, p)
	n.Warn = func(format string, v ...any) {
		mu.Lock()
		defer mu.Unlock()
		warnings = append(warnings, fmt.Sprintf(format, v...))
	}
	// Deliberately not Run: the queue backs up against a worker that never
	// drains, which is the worst case a slow push service can create.
	start := time.Now()
	for i := 0; i < queueSize+8; i++ {
		n.NotifyQuestions(convID)
	}
	elapsed := time.Since(start)

	if elapsed > 100*time.Millisecond {
		t.Errorf("NotifyQuestions took %s across %d calls with a full queue: it waits for something it must not",
			elapsed, queueSize+8)
	}
	mu.Lock()
	defer mu.Unlock()
	drops := 0
	for _, w := range warnings {
		if strings.Contains(w, "dropped") {
			drops++
		}
	}
	if drops != 8 {
		t.Errorf("%d drops logged, want the 8 past the queue's %d slots to each say so", drops, queueSize)
	}
}

// A conversation the store cannot answer is a log line naming it, not a worker
// that stops: what an unreadable log was about cannot be counted, and counting
// it wrong is not better than saying nothing. This is deliberately NOT the same
// as a conversation that is gone — that one has an answer (nothing waits) and
// sends the retraction — so the line here is the only thing the failure becomes,
// and the next conversation still goes out.
func TestNotifierSurvivesAConversationItCannotRead(t *testing.T) {
	root := t.TempDir()
	st := store.New(root)
	meta, err := st.Create(store.NewConversation{Title: "unreadable"})
	if err != nil {
		t.Fatalf("create the conversation: %v", err)
	}
	if _, err := st.Append(meta.ID, store.Entry{
		Role: store.RoleChoice, Author: store.AuthorApp,
		OfferID: store.NewID(), Prompt: "Push still working?",
		Options: []store.Option{{ID: store.NewID(), Name: "yes"}},
	}); err != nil {
		t.Fatalf("append the offer: %v", err)
	}
	// Turn the log into a directory. The meta still describes a conversation,
	// and reading its entries now fails with something that is not "no such
	// conversation" — which is the case that must not be answered with a count.
	logPath := filepath.Join(root, "conversations", meta.ID, "log.jsonl")
	if err := os.Remove(logPath); err != nil {
		t.Fatalf("clear the log out of the way: %v", err)
	}
	if err := os.Mkdir(logPath, 0o700); err != nil {
		t.Fatalf("put something unreadable where the log was: %v", err)
	}

	subs := NewRegistry(t.TempDir())
	if err := subs.Put(Subscription{Endpoint: "https://push.example/a", Keys: subKeys("pk", "auth")}); err != nil {
		t.Fatalf("Put: %v", err)
	}

	p := &fakePusher{}
	var warnings []string
	var mu sync.Mutex
	n := NewNotifier(st, subs, p)
	n.Warn = func(format string, v ...any) {
		mu.Lock()
		defer mu.Unlock()
		warnings = append(warnings, fmt.Sprintf(format, v...))
	}
	startNotifier(t, n)

	n.NotifyQuestions(meta.ID)
	waitFor(t, "the failed read to be logged", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(warnings) > 0
	})
	if got := len(p.sends()); got != 0 {
		t.Errorf("%d pushes for a conversation that could not be counted, want none", got)
	}

	// And now a conversation that can be read: the worker is still a worker.
	second, err := st.Create(store.NewConversation{Title: "second"})
	if err != nil {
		t.Fatalf("create the second conversation: %v", err)
	}
	if _, err := st.Append(second.ID, store.Entry{
		Role: store.RoleChoice, Author: store.AuthorApp,
		OfferID: store.NewID(), Prompt: "Still pushing?",
		Options: []store.Option{{ID: store.NewID(), Name: "yes"}},
	}); err != nil {
		t.Fatalf("append the second offer: %v", err)
	}
	n.NotifyQuestions(second.ID)
	waitFor(t, "the second conversation to arrive at the pusher", func() bool { return len(p.sends()) > 0 })
}

// The receipt: questions the push services accepted leave one line behind,
// because "the server sent it and the browser showed nothing" and "the
// server never sent it" are otherwise indistinguishable from the outside —
// and telling them apart is exactly what somebody running the notification
// path by hand needs to know. The count is per subscription, the hosts are
// already in their own failure lines, and no line of it holds an endpoint
// path, which is a bearer credential like any other.
func TestDeliveredQuestionsLeaveAReceiptLine(t *testing.T) {
	st, convID, _ := offerConversation(t)
	const (
		live   = "https://push-live.example/fm/LIVEPATHSECRET"
		refuse = "https://push-refusing.example/fm/REFUSEPATHSECRET"
	)
	subs := NewRegistry(t.TempDir())
	for _, e := range []string{live, refuse} {
		if err := subs.Put(Subscription{Endpoint: e, Keys: subKeys("pk", "auth")}); err != nil {
			t.Fatalf("Put %s: %v", e, err)
		}
	}

	p := &fakePusher{gone: map[string]int{refuse: http.StatusInternalServerError}}
	var lines []string
	var mu sync.Mutex
	n := NewNotifier(st, subs, p)
	n.Warn = func(format string, v ...any) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, fmt.Sprintf(format, v...))
	}
	startNotifier(t, n)

	n.NotifyQuestions(convID)
	waitFor(t, "the receipt line", func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, l := range lines {
			if strings.Contains(l, "accepted") {
				return true
			}
		}
		return false
	})

	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(lines, "\n")
	if want := fmt.Sprintf("push of the questions in conversation %s (1 waiting): 1 of 2 subscription(s) accepted", convID); !strings.Contains(joined, want) {
		t.Errorf("no receipt counting one accepted of two; the log was:\n%s", joined)
	}
	for _, secret := range []string{"LIVEPATHSECRET", "REFUSEPATHSECRET"} {
		if strings.Contains(joined, secret) {
			t.Errorf("a log line holds the endpoint path %q:\n%s", secret, joined)
		}
	}
}

// The receipt's two silences. Nobody subscribed is the ordinary state of a
// server nobody has notified yet, and nobody accepting already has a line per
// failure — a "0 of 2" on top of those is a second line saying the first.
func TestReceiptLineOnlyWhenSomethingWasAccepted(t *testing.T) {
	st, convID, _ := offerConversation(t)

	for _, tc := range []struct {
		name  string
		subs  func() *Registry
		probe *fakePusher
	}{
		{
			name:  "no subscription stored",
			subs:  func() *Registry { return NewRegistry(t.TempDir()) },
			probe: &fakePusher{},
		},
		{
			name: "every push refused",
			subs: func() *Registry {
				r := NewRegistry(t.TempDir())
				if err := r.Put(Subscription{Endpoint: "https://push.example/x", Keys: subKeys("pk", "auth")}); err != nil {
					t.Fatalf("Put: %v", err)
				}
				return r
			},
			probe: &fakePusher{status: http.StatusBadGateway},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lines []string
			var mu sync.Mutex
			n := NewNotifier(st, tc.subs(), tc.probe)
			n.Warn = func(format string, v ...any) {
				mu.Lock()
				defer mu.Unlock()
				lines = append(lines, fmt.Sprintf(format, v...))
			}
			startNotifier(t, n)

			n.NotifyQuestions(convID)
			// The worker's own signal, when it has one to give: a refused push
			// logs. An empty subscription set gives nothing to wait on, so that
			// case settles on a fixed grace — generous against a fake that
			// answers instantly, and it only ever has to prove an absence.
			if tc.name == "every push refused" {
				waitFor(t, "the refusal to be logged", func() bool {
					mu.Lock()
					defer mu.Unlock()
					return len(lines) > 0
				})
			} else {
				time.Sleep(200 * time.Millisecond)
			}

			mu.Lock()
			defer mu.Unlock()
			for _, l := range lines {
				if strings.Contains(l, "accepted") {
					t.Errorf("a receipt was logged where nothing was accepted: %q", l)
				}
			}
			if tc.name == "every push refused" && len(lines) == 0 {
				t.Error("a refused push logged nothing: the failure still needs its line")
			}
		})
	}
}

// The retraction is delivered, not skipped. A conversation whose questions all
// ended — answered, approved, declined, expired, deleted — still gets its push,
// with 0 in it, because the row on the phone is what has to go away and the
// worker only learns that from a message. Deleting the conversation is the
// clearest case of all: the questions died with it, and the bell goes with them.
//
// The old code had the opposite rule for an ended question and was right to have
// it: per-question notifications would have rung for questions that stopped
// existing between the record and the delivery. Once the row is the
// conversation's, a question that ended is the reason to speak, not the reason
// to keep quiet.
func TestDeliveryOfADeletedConversationSendsTheRetraction(t *testing.T) {
	st, convID := askStore(t)
	if err := st.Delete(convID); err != nil {
		t.Fatalf("delete the conversation: %v", err)
	}
	subs := NewRegistry(t.TempDir())
	if err := subs.Put(Subscription{Endpoint: "https://push.example/a", Keys: subKeys("pk", "auth")}); err != nil {
		t.Fatalf("Put: %v", err)
	}

	p := &fakePusher{}
	warns := &warnRecorder{}
	n := NewNotifier(st, subs, p)
	n.Warn = warns.record
	n.deliverQuestions(context.Background(), questionNote{conversationID: convID})

	sent := p.sends()
	if len(sent) != 1 {
		t.Fatalf("%d pushes for a deleted conversation, want the one retraction", len(sent))
	}
	var got struct {
		Kind  string `json:"kind"`
		Count int    `json:"count"`
	}
	if err := json.Unmarshal(sent[0].payload, &got); err != nil {
		t.Fatalf("the payload is not JSON: %v", err)
	}
	if got.Kind != KindQuestion || got.Count != 0 {
		t.Errorf("the payload is kind %q with count %d, want a question retraction at 0", got.Kind, got.Count)
	}
	// The receipt is welcome — that is the line saying the row was told — but
	// nothing else is: the delete was a decision, not a failure, and a warning
	// here would be the store complaining about a race it lost on purpose.
	for _, l := range warns.drain() {
		if strings.Contains(l, "accepted") {
			continue
		}
		t.Errorf("a deleted conversation said something beyond the receipt: %q", l)
	}
}

// Every handoff carries the whole conversation, which is what makes the
// re-read at delivery time the payload's only source. A handoff queued while
// the worker is not yet running, with a second question added to the
// conversation in the meantime, delivers 2 — not the 1 that was true when the
// note went in. And the same state handed over twice sends the same payload
// twice: no counter anywhere, so no counter to drift.
func TestDeliveryReadsTheConversationAtDeliveryTime(t *testing.T) {
	st, convID := askStore(t)
	meta, err := st.GetMeta(convID)
	if err != nil || len(meta.PendingActions) != 1 {
		t.Fatalf("the conversation should hold exactly the one ask: %v %+v", err, meta)
	}
	askID := meta.PendingActions[0].ID
	subs := NewRegistry(t.TempDir())
	if err := subs.Put(Subscription{Endpoint: "https://push.example/a", Keys: subKeys("pk", "auth")}); err != nil {
		t.Fatalf("Put: %v", err)
	}

	p := &fakePusher{}
	n := NewNotifier(st, subs, p)
	// Standing at the instant the ask was set for, so the ask is a question and
	// not an expiry: the clock is a test's, exactly as the store is.
	n.Now = func() time.Time { return questionTestNow }
	// Queued, not delivered: Run has not started, so nothing reads the store
	// yet. This is the whole of the test's staging.
	n.NotifyQuestions(convID)

	// The offer arrives after the handoff and before the delivery. A notifier
	// that counted would say 1; this one cannot.
	if _, err := st.Append(convID, store.Entry{
		Role: store.RoleChoice, Author: store.AuthorApp,
		OfferID: store.NewID(), Prompt: "Deploy the release now?",
		Options: []store.Option{{ID: store.NewID(), Name: "yes"}},
	}); err != nil {
		t.Fatalf("append the offer: %v", err)
	}

	startNotifier(t, n)
	waitFor(t, "the handoff to be delivered", func() bool { return len(p.sends()) > 0 })

	var first struct {
		Count  int    `json:"count"`
		Prompt string `json:"prompt"`
		AskID  string `json:"ask_id"`
	}
	if err := json.Unmarshal(p.sends()[0].payload, &first); err != nil {
		t.Fatalf("the payload is not JSON: %v", err)
	}
	if first.Count != 2 {
		t.Errorf("the payload says %d questions, want the 2 the store holds at delivery: %v", first.Count, first)
	}
	// The oldest is the ask, so the ask is what the body names and the ask's id
	// is what rides along — the count does not buy a different question to name.
	if first.AskID != askID || !strings.Contains(first.Prompt, "task_new") {
		t.Errorf("the oldest question is not the one the payload names: %+v", first)
	}
}
