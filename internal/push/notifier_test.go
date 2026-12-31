// The fan-out: what the worker does with an offer, who it tells, who it
// forgets, and what it never does — block a request, retry a refusal, or
// stack two notifications for one offer.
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
// returns (conversation id, offer id) — the pair NotifyOffer is handed, and
// the pair the worker must find again by reading the log.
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
// or a test calling NotifyOffer — so a bare slice behind it is a data race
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

// The payload, field for field: the conversation's title, the offer's
// committed prompt, and the two ids the service worker turns into a click
// target and a tag. Nothing else belongs in a notification body, and the
// test says so by refusing a payload that grew.
func TestNotifierPayloadCarriesTitlePromptAndIDs(t *testing.T) {
	st, convID, offerID := offerConversation(t)
	subs := NewRegistry(t.TempDir())
	endpoint := "https://push.example/fm/abc"
	if err := subs.Put(Subscription{Endpoint: endpoint, Keys: subKeys("pk", "auth")}); err != nil {
		t.Fatalf("Put: %v", err)
	}

	p := &fakePusher{}
	n := NewNotifier(st, subs, p)
	startNotifier(t, n)
	n.NotifyOffer(convID, offerID)

	waitFor(t, "the push to arrive", func() bool { return len(p.sends()) > 0 })

	var got map[string]any
	if err := json.Unmarshal(p.sends()[0].payload, &got); err != nil {
		t.Fatalf("the payload is not JSON: %v", err)
	}
	want := map[string]string{
		"title":           "deploy 7c4e",
		"prompt":          "Deploy the release now?",
		"conversation_id": convID,
		"offer_id":        offerID,
	}
	if len(got) != len(want) {
		t.Errorf("the payload has %d fields, want exactly the 4 the service worker reads: %v", len(got), got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("payload[%q] = %v, want %q", k, got[k], v)
		}
	}
}

// One push per subscription per offer: two browsers subscribed, one offer
// committed, two POSTs and no more — and a second offer doubles it exactly.
func TestNotifierSendsOncePerSubscriptionPerOffer(t *testing.T) {
	st, convID, offerID := offerConversation(t)
	subs := NewRegistry(t.TempDir())
	for _, e := range []string{"https://push.example/a", "https://push.example/b"} {
		if err := subs.Put(Subscription{Endpoint: e, Keys: subKeys("pk", "auth")}); err != nil {
			t.Fatalf("Put %s: %v", e, err)
		}
	}

	p := &fakePusher{}
	n := NewNotifier(st, subs, p)
	startNotifier(t, n)
	n.NotifyOffer(convID, offerID)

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
	n.NotifyOffer(convID, offerID)
	waitFor(t, "the second round", func() bool { return len(p.sends()) >= 4 })
	time.Sleep(50 * time.Millisecond)
	if got := len(p.sends()); got != 4 {
		t.Errorf("%d pushes for two notifications of one offer, want 4", got)
	}
}

// 404 and 410 are the push service saying "nobody lives here any more": the
// subscription goes from the store and the log, not just from memory.
func TestNotifierDeletesGoneSubscriptions(t *testing.T) {
	st, convID, offerID := offerConversation(t)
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
	n.NotifyOffer(convID, offerID)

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
	st, convID, offerID := offerConversation(t)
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
	n.NotifyOffer(convID, offerID)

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
	st, convID, offerID := offerConversation(t)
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
	n.NotifyOffer(convID, offerID)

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
	st, convID, offerID := offerConversation(t)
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
			n.NotifyOffer(convID, offerID)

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
			if !strings.Contains(joined, offerID) {
				t.Errorf("the log does not say which offer failed:\n%s", joined)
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
	st, convID, offerID := offerConversation(t)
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
	n.NotifyOffer(convID, offerID)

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

// The request-path promise, measured: NotifyOffer on a push service that
// sleeps returns in microseconds, and even a full queue cannot make it
// wait. This is the half the HTTP-level latency test leans on; this half
// needs no HTTP to say it.
func TestNotifyOfferNeverWaitsForThePusher(t *testing.T) {
	st, convID, offerID := offerConversation(t)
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
		n.NotifyOffer(convID, offerID)
	}
	elapsed := time.Since(start)

	if elapsed > 100*time.Millisecond {
		t.Errorf("NotifyOffer took %s across %d calls with a full queue: it waits for something it must not",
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

// A store read that fails — the conversation is gone, the log is unreadable —
// is a log line naming the conversation, not a worker that stops: the offer
// behind a failed read cannot be pushed, and the next offer still goes out.
func TestNotifierSurvivesAnUnreadableOffer(t *testing.T) {
	st, _, offerID := offerConversation(t)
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

	// No conversation with this id: the read fails and the worker says so.
	n.NotifyOffer("nosuchconv", offerID)
	waitFor(t, "the failed read to be logged", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(warnings) > 0
	})

	// And now a real offer: the worker is still a worker.
	meta, err := st.Create(store.NewConversation{Title: "second"})
	if err != nil {
		t.Fatalf("create the second conversation: %v", err)
	}
	e, err := st.Append(meta.ID, store.Entry{
		Role: store.RoleChoice, Author: store.AuthorApp,
		OfferID: store.NewID(), Prompt: "Still pushing?",
		Options: []store.Option{{ID: store.NewID(), Name: "yes"}},
	})
	if err != nil {
		t.Fatalf("append the second offer: %v", err)
	}
	n.NotifyOffer(meta.ID, e.OfferID)
	waitFor(t, "the second offer to arrive at the pusher", func() bool { return len(p.sends()) > 0 })
}

// The receipt: an offer the push services accepted leaves one line behind,
// because "the server sent it and the browser showed nothing" and "the
// server never sent it" are otherwise indistinguishable from the outside —
// and telling them apart is exactly what somebody running the notification
// path by hand needs to know. The count is per subscription, the hosts are
// already in their own failure lines, and no line of it holds an endpoint
// path, which is a bearer credential like any other.
func TestDeliveredOfferLeavesAReceiptLine(t *testing.T) {
	st, convID, offerID := offerConversation(t)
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

	n.NotifyOffer(convID, offerID)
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
	if want := fmt.Sprintf("push of offer %s: 1 of 2 subscription(s) accepted", offerID); !strings.Contains(joined, want) {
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
	st, convID, offerID := offerConversation(t)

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

			n.NotifyOffer(convID, offerID)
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

// askConversation puts a conversation on the books with one ask recorded on
// its meta — the shape internal/approvals writes when the gate stops a call —
// and returns (store, conversation id, ask id), the pair NotifyAsk is handed.
func askConversation(t *testing.T) (*store.Store, string, string) {
	t.Helper()
	st := store.New(t.TempDir())
	meta, err := st.Create(store.NewConversation{Title: "warm cedar lamp"})
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	ask := store.PendingAction{
		ID:           store.NewID(),
		Tool:         "task_new",
		Arguments:    `{"project":"orc.man","title":"refill"}`,
		Ref:          "orc.man",
		Conversation: meta.ID,
		Created:      time.Now().UTC(),
		Expires:      time.Now().UTC().Add(30 * time.Minute),
		State:        "waiting",
	}
	if err := st.UpdateMeta(meta.ID, func(m *store.Meta) error {
		m.PendingActions = append(m.PendingActions, ask)
		return nil
	}); err != nil {
		t.Fatalf("record the ask: %v", err)
	}
	return st, meta.ID, ask.ID
}

// The ask payload, field for field: the conversation's title and id, the
// ask's id, and the tool it waits on named twice over — once as a field a
// phone can act on, once in the sentence — and nothing else. Delivering one
// ask to two subscriptions is two POSTs and no more, on the same terms as
// the offer and timer paths.
func TestDeliverAskPayloadNamesTheConversationAndTheTool(t *testing.T) {
	st, convID, askID := askConversation(t)
	subs := NewRegistry(t.TempDir())
	for _, e := range []string{"https://push.example/a", "https://push.example/b"} {
		if err := subs.Put(Subscription{Endpoint: e, Keys: subKeys("pk", "auth")}); err != nil {
			t.Fatalf("Put %s: %v", e, err)
		}
	}

	p := &fakePusher{}
	n := NewNotifier(st, subs, p)
	n.deliverAsk(context.Background(), pendingAsk{conversationID: convID, askID: askID, tool: "task_new"})

	sent := p.sends()
	if len(sent) != 2 {
		t.Fatalf("%d pushes for one ask and two subscriptions, want 2", len(sent))
	}
	var got map[string]any
	if err := json.Unmarshal(sent[0].payload, &got); err != nil {
		t.Fatalf("the payload is not JSON: %v", err)
	}
	want := map[string]string{
		"kind":            "ask",
		"title":           "warm cedar lamp",
		"prompt":          "`task_new` is waiting for your decision.",
		"conversation_id": convID,
		"ask_id":          askID,
		"tool":            "task_new",
	}
	if len(got) != len(want) {
		t.Errorf("the payload has %d fields, want exactly the 6 an ask notification needs: %v", len(got), got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("payload[%q] = %v, want %q", k, got[k], v)
		}
	}
}

// A bell is for an ask that waits. If the decision landed between the gate's
// record and this delivery — a click in another tab, a sweep on its way —
// the question no longer exists, and ringing for it would train a person to
// ignore the phone that was trying to help. So: no row, a row already
// running, and a conversation that has gone missing are all silence, and the
// gone conversation is silence without a warning — the delete was a decision,
// not a failure.
func TestDeliverAskRingsNothingForAnEndedAsk(t *testing.T) {
	cases := []struct {
		name      string
		setup     func(t *testing.T, st *store.Store, convID, askID string)
		wantWarns bool
	}{
		{"decided elsewhere", func(t *testing.T, st *store.Store, convID, askID string) {
			if err := st.UpdateMeta(convID, func(m *store.Meta) error {
				m.PendingActions = nil
				return nil
			}); err != nil {
				t.Fatalf("settle the ask: %v", err)
			}
		}, false},
		{"already running", func(t *testing.T, st *store.Store, convID, askID string) {
			if err := st.UpdateMeta(convID, func(m *store.Meta) error {
				m.PendingActions[0].State = "running"
				return nil
			}); err != nil {
				t.Fatalf("claim the ask: %v", err)
			}
		}, false},
		{"conversation deleted", func(t *testing.T, st *store.Store, convID, askID string) {
			if err := st.Delete(convID); err != nil {
				t.Fatalf("delete the conversation: %v", err)
			}
		}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st, convID, askID := askConversation(t)
			c.setup(t, st, convID, askID)

			subs := NewRegistry(t.TempDir())
			if err := subs.Put(Subscription{Endpoint: "https://push.example/a", Keys: subKeys("pk", "auth")}); err != nil {
				t.Fatalf("Put: %v", err)
			}
			p := &fakePusher{}
			warns := &warnRecorder{}
			n := NewNotifier(st, subs, p)
			n.Warn = warns.record

			n.deliverAsk(context.Background(), pendingAsk{conversationID: convID, askID: askID, tool: "task_new"})

			if got := len(p.sends()); got != 0 {
				t.Errorf("%d pushes for an ask that %s, want none", got, c.name)
			}
			if lines := warns.drain(); c.wantWarns != (len(lines) > 0) {
				t.Errorf("the warnings were %v, want any: %v", lines, c.wantWarns)
			}
		})
	}
}
