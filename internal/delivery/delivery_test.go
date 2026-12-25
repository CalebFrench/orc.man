package delivery

// Tests for the delivery loop: the shape of the request a source receives, the
// ladder of retries and the hold at its end, the record states, the manual
// attempt, and the two promises the loop must keep no matter what a source does —
// that it never holds a conversation's lock, and that one answer is never
// attempted twice at once.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"orc.man/internal/store"
)

// seenRequest is one arrival at the fake source, in the shape the protocol says
// the answer arrives in.
type seenRequest struct {
	Method string
	Path   string
	Key    string
	Body   map[string]any
	Raw    []byte
}

// fakeSource is the other end of a delivery: it records every request, answers
// with whatever the test's status function says for attempt n, and can hold a
// request open — the source that is slow, hung, or being waited on by the test.
type fakeSource struct {
	t      *testing.T
	server *httptest.Server

	mu     sync.Mutex
	reqs   []seenRequest
	status func(n int) int
	hold   chan struct{}

	got chan int // signals "request n has arrived", buffered so the handler never blocks on it
}

func startSource(t *testing.T) *fakeSource {
	t.Helper()
	fs := &fakeSource{got: make(chan int, 64)}
	fs.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			fs.t.Errorf("delivery body is not a JSON object: %q: %v", raw, err)
		}

		fs.mu.Lock()
		fs.reqs = append(fs.reqs, seenRequest{
			Method: r.Method,
			Path:   r.URL.Path,
			Key:    r.Header.Get("Idempotency-Key"),
			Body:   body,
			Raw:    raw,
		})
		n := len(fs.reqs)
		hold := fs.hold
		status := fs.status
		fs.mu.Unlock()
		fs.got <- n

		if hold != nil {
			select {
			case <-hold:
			case <-r.Context().Done():
				return // the caller gave up; nothing left to answer
			}
		}

		code := http.StatusOK
		if status != nil {
			code = status(n)
		}
		w.WriteHeader(code)
		io.WriteString(w, "source said no")
	}))
	t.Cleanup(fs.server.Close)
	return fs
}

func (fs *fakeSource) url() string { return fs.server.URL + "/deliver" }

func (fs *fakeSource) requests() []seenRequest {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return slices.Clone(fs.reqs)
}

func (fs *fakeSource) count() int {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return len(fs.reqs)
}

// holdOpen makes every handler wait until the returned function is called. The
// timeout test and the lock test need a source that is answering without having
// finished.
func (fs *fakeSource) holdOpen() func() {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	ch := make(chan struct{})
	fs.hold = ch
	return sync.OnceFunc(func() { close(ch) })
}

// clock is the injected time the ladder is measured against.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock(t0 time.Time) *clock { return &clock{t: t0} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// offerAndAnswerLog builds a conversation holding one offer with a deliver_to and
// one answer to it, exactly as the endpoints leave it, and returns the ids.
func offerAndAnswerLog(t *testing.T, st *store.Store, deliverTo string) (convID, offerID string, answer store.Entry) {
	t.Helper()

	meta, err := st.Create(store.NewConversation{Title: "run 7c4eacc0", SourceSession: "orc.ai/run-7c4eacc0"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	offerID = store.NewID()

	_, err = st.Append(meta.ID, store.Entry{
		Role:      store.RoleChoice,
		Author:    "token:orc.ai",
		OfferID:   offerID,
		Prompt:    "How should I finish run 7c4eacc0?",
		Options:   []store.Option{{ID: "merge", Name: "Merge"}, {ID: "back", Name: "Send it back"}},
		DeliverTo: deliverTo,
	})
	if err != nil {
		t.Fatalf("append offer: %v", err)
	}

	answer, err = st.Append(meta.ID, store.Entry{
		Role:     store.RoleUser,
		Author:   store.AuthorApp,
		AnswerTo: offerID,
		OptionID: "merge",
		Content:  "Merge",
	})
	if err != nil {
		t.Fatalf("append answer: %v", err)
	}
	return meta.ID, offerID, answer
}

// enqueuePending records the delivery the answer handler records: pending, stamped
// with the answer.
func enqueuePending(t *testing.T, st *store.Store, convID, offerID string, answer store.Entry) {
	t.Helper()
	err := st.UpdateMeta(convID, func(m *store.Meta) error {
		m.Deliveries = map[string]store.Delivery{
			offerID: {Status: StatusPending, UpdatedAt: answer.TS},
		}
		return nil
	})
	if err != nil {
		t.Fatalf("record pending delivery: %v", err)
	}
}

// deliveryRecord reads the offer's delivery record back.
func deliveryRecord(t *testing.T, st *store.Store, convID, offerID string) store.Delivery {
	t.Helper()
	m, err := st.GetMeta(convID)
	if err != nil {
		t.Fatalf("GetMeta: %v", err)
	}
	return m.Deliveries[offerID]
}

// testNotifier wires a notifier over st with a captured warning sink.
func testNotifier(t *testing.T, st *store.Store, clk *clock) (*Notifier, *[]string) {
	t.Helper()
	var mu sync.Mutex
	var warns []string
	n := New(st)
	if clk != nil {
		n.Now = clk.Now
	}
	n.Warn = func(format string, v ...any) {
		mu.Lock()
		defer mu.Unlock()
		warns = append(warns, strings.TrimSpace(fmt.Sprintf(format, v...)))
	}
	return n, &warns
}

func TestAnswerIsDeliveredAsTheSourcesOwnRequest(t *testing.T) {
	st := store.New(t.TempDir())
	fs := startSource(t)
	convID, offerID, answer := offerAndAnswerLog(t, st, fs.url())
	enqueuePending(t, st, convID, offerID, answer)

	t0 := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	n, warns := testNotifier(t, st, newClock(t0))
	n.Tick(context.Background())

	reqs := fs.requests()
	if len(reqs) != 1 {
		t.Fatalf("source saw %d requests, want 1 (%v)", len(reqs), warns)
	}
	req := reqs[0]
	if req.Method != http.MethodPost || req.Path != "/deliver" {
		t.Errorf("request = %s %s, want POST /deliver", req.Method, req.Path)
	}
	if req.Key != offerID {
		t.Errorf("Idempotency-Key = %q, want the offer id %q", req.Key, offerID)
	}

	keys := make([]string, 0, len(req.Body))
	for k := range req.Body {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	wantKeys := []string{"answered_at", "conversation_id", "offer_id", "option_id", "option_name"}
	if !slices.Equal(keys, wantKeys) {
		t.Errorf("body keys = %v, want exactly %v (raw %s)", keys, wantKeys, req.Raw)
	}
	if req.Body["offer_id"] != offerID {
		t.Errorf("offer_id = %v, want %q", req.Body["offer_id"], offerID)
	}
	if req.Body["conversation_id"] != convID {
		t.Errorf("conversation_id = %v, want %q", req.Body["conversation_id"], convID)
	}
	if req.Body["option_id"] != "merge" || req.Body["option_name"] != "Merge" {
		t.Errorf("answer = %v/%v, want merge/Merge", req.Body["option_id"], req.Body["option_name"])
	}
	at, err := time.Parse(time.RFC3339Nano, req.Body["answered_at"].(string))
	if err != nil || !at.Equal(answer.TS) {
		t.Errorf("answered_at = %v, want the answer's stamp %v (err %v)", req.Body["answered_at"], answer.TS, err)
	}

	rec := deliveryRecord(t, st, convID, offerID)
	if rec.Status != StatusDelivered {
		t.Errorf("status = %q, want %q (last_error %q)", rec.Status, StatusDelivered, rec.LastError)
	}
	if rec.Attempts != 1 {
		t.Errorf("attempts = %d, want 1", rec.Attempts)
	}
	if !rec.UpdatedAt.Equal(t0) {
		t.Errorf("updated_at = %v, want the injected clock %v", rec.UpdatedAt, t0)
	}
	if rec.LastError != "" {
		t.Errorf("last_error = %q, want empty after a 2xx", rec.LastError)
	}

	// A delivered answer is not sent again, however often the loop walks.
	n.Tick(context.Background())
	n.Tick(context.Background())
	if fs.count() != 1 {
		t.Errorf("source saw %d requests after delivery, want the one", fs.count())
	}
}

// The ladder, walked with an injected clock: every wait to the second, the state
// pending until the window runs out, and then held — and not one attempt more.
func TestLadderRetriesOnScheduleAndHoldsWhenTheWindowRunsOut(t *testing.T) {
	st := store.New(t.TempDir())
	fs := startSource(t)
	fs.status = func(n int) int { return http.StatusInternalServerError }
	convID, offerID, answer := offerAndAnswerLog(t, st, fs.url())
	enqueuePending(t, st, convID, offerID, answer)

	t0 := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	clk := newClock(t0)
	n, warns := testNotifier(t, st, clk) // the default 15m window

	// First attempt: due the moment the record is.
	n.Tick(context.Background())
	if got := fs.count(); got != 1 {
		t.Fatalf("first walk: %d attempts, want 1", got)
	}

	// The waits between attempts: 1s, 2s, 4s, 8s, 16s, then 60s each. Walking to
	// twenty attempts is twenty minus one waits; each is checked in two steps —
	// half the wait is not yet due, the whole wait is.
	waits := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second}
	for len(waits) < 19 {
		waits = append(waits, 60*time.Second)
	}

	for i, w := range waits {
		attempt := i + 2
		clk.Advance(w / 2)
		n.Tick(context.Background())
		if got := fs.count(); got != attempt-1 {
			t.Fatalf("after %v of the wait before attempt %d: %d attempts, want %d", w/2, attempt, got, attempt-1)
		}
		clk.Advance(w - w/2)
		n.Tick(context.Background())
		if got := fs.count(); got != attempt {
			t.Fatalf("at the full %v before attempt %d: %d attempts, want %d", w, attempt, got, attempt)
		}
		if rec := deliveryRecord(t, st, convID, offerID); rec.Status != StatusPending && attempt < 20 {
			t.Fatalf("attempt %d: status = %q, want pending while the ladder has room", attempt, rec.Status)
		}
	}

	// The twentieth failure is the one the window covers up to: 1+2+4+8+16 + 15×60
	// of scheduled waiting is past 900s, so the delivery rests here.
	rec := deliveryRecord(t, st, convID, offerID)
	if rec.Status != StatusHeld {
		t.Errorf("after the window: status = %q, want %q", rec.Status, StatusHeld)
	}
	if rec.Attempts != 20 {
		t.Errorf("attempts = %d, want 20", rec.Attempts)
	}
	if rec.LastError == "" {
		t.Errorf("held with no last_error: the reason is the record's")
	}
	if !strings.Contains(strings.Join(*warns, "\n"), "held after 20 attempts") {
		t.Errorf("no held warning among %v", *warns)
	}

	// Held means the loop leaves it alone forever.
	clk.Advance(time.Hour)
	n.Tick(context.Background())
	if fs.count() != 20 {
		t.Errorf("held delivery saw %d attempts, want the ladder's 20", fs.count())
	}
}

// The window is the configurable half of the ladder: a shorter window holds the
// delivery sooner and sends nothing new.
func TestWindowIsConfigurable(t *testing.T) {
	st := store.New(t.TempDir())
	fs := startSource(t)
	fs.status = func(n int) int { return http.StatusBadGateway }
	convID, offerID, answer := offerAndAnswerLog(t, st, fs.url())
	enqueuePending(t, st, convID, offerID, answer)

	clk := newClock(time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC))
	n, _ := testNotifier(t, st, clk)
	// 1+2+4+8+16 = 31s of ladder fits inside 45s; the next wait, the 91s point,
	// does not, so the sixth failure is the last attempt.
	n.Window = 45 * time.Second

	n.Tick(context.Background()) // attempt 1
	for _, w := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second} {
		clk.Advance(w)
		n.Tick(context.Background())
	}
	if got := fs.count(); got != 6 {
		t.Fatalf("attempts = %d, want 6 inside a 45s window", got)
	}
	if rec := deliveryRecord(t, st, convID, offerID); rec.Status != StatusHeld {
		t.Errorf("status = %q, want held once the next scheduled wait passes the window", rec.Status)
	}
}

// Every attempt — the first, the retries, the one that finally lands — carries
// the offer id as the idempotency key, so a source that already stored the answer
// can recognise the visit.
func TestEveryAttemptCarriesTheSameIdempotencyKey(t *testing.T) {
	st := store.New(t.TempDir())
	fs := startSource(t)
	fs.status = func(n int) int {
		if n < 3 {
			return http.StatusServiceUnavailable
		}
		return http.StatusOK
	}
	convID, offerID, answer := offerAndAnswerLog(t, st, fs.url())
	enqueuePending(t, st, convID, offerID, answer)

	clk := newClock(time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC))
	n, _ := testNotifier(t, st, clk)

	n.Tick(context.Background())
	clk.Advance(time.Second)
	n.Tick(context.Background())
	clk.Advance(2 * time.Second)
	n.Tick(context.Background())

	reqs := fs.requests()
	if len(reqs) != 3 {
		t.Fatalf("source saw %d requests, want 3", len(reqs))
	}
	for i, req := range reqs {
		if req.Key != offerID {
			t.Errorf("attempt %d Idempotency-Key = %q, want %q", i+1, req.Key, offerID)
		}
	}
	rec := deliveryRecord(t, st, convID, offerID)
	if rec.Status != StatusDelivered || rec.Attempts != 3 {
		t.Errorf("record = %+v, want delivered on the third attempt", rec)
	}
}

// A source that is not there at all — a refused connection — is a retryable
// failure, not a dead one, and it stays out of the conversation log.
func TestRefusedConnectionRetriesAndKeepsTheReasonOutOfTheLog(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	dead := "http://" + ln.Addr().String() + "/deliver"
	ln.Close()

	st := store.New(t.TempDir())
	convID, offerID, answer := offerAndAnswerLog(t, st, dead)
	enqueuePending(t, st, convID, offerID, answer)

	clk := newClock(time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC))
	n, warns := testNotifier(t, st, clk)
	n.Tick(context.Background())

	rec := deliveryRecord(t, st, convID, offerID)
	if rec.Status != StatusPending {
		t.Errorf("status = %q, want pending: a refused connection is attempt one of the ladder", rec.Status)
	}
	if rec.Attempts != 1 {
		t.Errorf("attempts = %d, want 1", rec.Attempts)
	}
	if rec.LastError == "" || !strings.Contains(rec.LastError, dead) {
		t.Errorf("last_error = %q, want it to name the URL that refused", rec.LastError)
	}

	// The log holds the offer and the answer and nothing else: no delivery
	// failure line, because a source that will not answer is not the person's
	// history.
	entries, err := st.Read(convID)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(entries) != 2 {
		t.Errorf("log holds %d entries, want the offer and the answer only", len(entries))
	}
	for _, e := range entries {
		if e.Role != store.RoleChoice && e.Role != store.RoleUser {
			t.Errorf("log entry role %q is neither the offer nor the answer", e.Role)
		}
		if strings.Contains(strings.ToLower(e.Content), "deliver") || strings.Contains(strings.ToLower(e.Content), "refused") {
			t.Errorf("log entry %q talks about the delivery", e.Content)
		}
	}
	// A single failed attempt says nothing to the log: the reason lives in the
	// record, and the line is reserved for the flip into held.
	if len(*warns) != 0 {
		t.Errorf("a first failed attempt warned %v; nothing has held yet", *warns)
	}
}

// The delivery request carries the ten-second timeout the protocol specifies,
// and a source that accepts the connection and then says nothing lands in the
// record as a failed attempt rather than stalling the loop.
func TestStalledSourceIsCutOffAndCounted(t *testing.T) {
	st := store.New(t.TempDir())
	fs := startSource(t)
	release := fs.holdOpen()
	convID, offerID, answer := offerAndAnswerLog(t, st, fs.url())
	enqueuePending(t, st, convID, offerID, answer)

	// The default client is the ten-second one; the test does not spend it.
	if New(nil).defaultClient.Timeout != RequestTimeout {
		t.Errorf("default client timeout = %v, want %v", New(nil).defaultClient.Timeout, RequestTimeout)
	}

	n, _ := testNotifier(t, st, newClock(time.Now()))
	n.Client = &http.Client{Timeout: 100 * time.Millisecond}

	tickDone := make(chan struct{})
	go func() {
		n.Tick(context.Background())
		close(tickDone)
	}()
	<-fs.got
	select {
	case <-tickDone:
	case <-time.After(3 * time.Second):
		t.Fatal("a stalled source stalled the walk: the timeout did not fire")
	}

	rec := deliveryRecord(t, st, convID, offerID)
	if rec.Status != StatusPending || rec.Attempts != 1 {
		t.Errorf("record = %+v, want a pending first attempt that timed out", rec)
	}
	if rec.LastError == "" {
		t.Errorf("timed-out attempt recorded no reason")
	}
	release()
}

// The restart case the whole design exists for: a process that died with an
// answer pending comes back to the same state and finishes it, because the
// pending record is meta and not a goroutine.
func TestRestartResumesAPendingDelivery(t *testing.T) {
	dir := t.TempDir()
	fs := startSource(t)

	st1 := store.New(dir)
	convID, offerID, answer := offerAndAnswerLog(t, st1, fs.url())
	enqueuePending(t, st1, convID, offerID, answer)

	// A notifier that never runs: the answer sat pending when the process died.
	n2, _ := testNotifier(t, store.New(dir), newClock(time.Date(2026, 8, 1, 13, 0, 0, 0, time.UTC)))
	n2.Tick(context.Background())

	if fs.count() != 1 {
		t.Fatalf("new process attempted %d deliveries, want the pending one", fs.count())
	}
	rec := deliveryRecord(t, st1, convID, offerID)
	if rec.Status != StatusDelivered || rec.Attempts != 1 {
		t.Errorf("after restart record = %+v, want delivered on the first resumed attempt", rec)
	}
}

// The promise the loop must keep while a source does its worst: the
// conversation's lock is not held across a delivery attempt.
func TestAttemptDoesNotBlockTheConversation(t *testing.T) {
	st := store.New(t.TempDir())
	fs := startSource(t)
	release := fs.holdOpen()
	convID, offerID, answer := offerAndAnswerLog(t, st, fs.url())
	enqueuePending(t, st, convID, offerID, answer)

	n, _ := testNotifier(t, st, newClock(time.Now()))
	tickDone := make(chan struct{})
	go func() {
		n.Tick(context.Background())
		close(tickDone)
	}()
	<-fs.got // the attempt is in flight, handler hanging

	done := make(chan error, 1)
	go func() {
		_, err := st.Append(convID, store.Entry{Role: store.RoleUser, Author: store.AuthorApp, Content: "while you were out"})
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Append during a delivery attempt: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Append waited on the delivery attempt: the lock was held across the HTTP call")
	}

	release()
	<-tickDone
	if rec := deliveryRecord(t, st, convID, offerID); rec.Status != StatusDelivered {
		t.Errorf("after release record = %+v, want delivered", rec)
	}
}

// `held` and `superseded` are both records the loop does not attempt: one ran its
// ladder, the other has no answer to send.
func TestLoopAttemptsNothingButPending(t *testing.T) {
	st := store.New(t.TempDir())
	fs := startSource(t)
	convID, offerID, answer := offerAndAnswerLog(t, st, fs.url())

	err := st.UpdateMeta(convID, func(m *store.Meta) error {
		m.Deliveries = map[string]store.Delivery{
			offerID: {Status: StatusHeld, Attempts: 20, UpdatedAt: answer.TS},
		}
		return nil
	})
	if err != nil {
		t.Fatalf("UpdateMeta: %v", err)
	}

	n, _ := testNotifier(t, st, newClock(answer.TS.Add(24*time.Hour)))
	n.Tick(context.Background())
	if fs.count() != 0 {
		t.Fatalf("held record attempted %d times by the loop, want 0", fs.count())
	}

	// internal/sources' fourth state: superseded with no answer, nobody's to send.
	err = st.UpdateMeta(convID, func(m *store.Meta) error {
		m.Deliveries[offerID] = store.Delivery{Status: "superseded", UpdatedAt: answer.TS}
		return nil
	})
	if err != nil {
		t.Fatalf("UpdateMeta superseded: %v", err)
	}
	n.Tick(context.Background())
	if fs.count() != 0 {
		t.Errorf("superseded record attempted by the loop, want nothing to send")
	}
}

// A pending record whose log cannot support it is damage, not a delivery: it
// rests in held with the reason, once, instead of being attempted forever — and
// forcing one answers with that reason rather than with an attempt that never
// happened, because an attempt is a request and there is nothing to request with.
func TestPendingRecordWithNothingToSendHoldsOnce(t *testing.T) {
	st := store.New(t.TempDir())
	fs := startSource(t)

	// One conversation answered an offer that named no deliver_to (a model-tool
	// offer should never get a record, so one that does is exactly this damage).
	convA, offerA, answerA := offerAndAnswerLog(t, st, "")
	enqueuePending(t, st, convA, offerA, answerA)

	// Another holds a pending record for a real offer whose log holds no answer
	// to it: the record promises a send that has nothing behind it.
	metaB, err := st.Create(store.NewConversation{Title: "no answer"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	convB := metaB.ID
	offerB := store.NewID()
	if _, err := st.Append(convB, store.Entry{
		Role: store.RoleChoice, Author: "token:orc.ai", OfferID: offerB, Prompt: "which?",
		Options: []store.Option{{ID: "x", Name: "X"}}, DeliverTo: "http://127.0.0.1:1/never",
	}); err != nil {
		t.Fatalf("append unanswered offer: %v", err)
	}
	if err := st.UpdateMeta(convB, func(m *store.Meta) error {
		m.Deliveries = map[string]store.Delivery{
			offerB: {Status: StatusPending, UpdatedAt: time.Now().UTC()},
		}
		return nil
	}); err != nil {
		t.Fatalf("record pending without answer: %v", err)
	}

	n, warns := testNotifier(t, st, newClock(time.Now()))
	n.Tick(context.Background())

	recA := deliveryRecord(t, st, convA, offerA)
	if recA.Status != StatusHeld || !strings.Contains(recA.LastError, "deliver_to") {
		t.Errorf("no-deliver_to record = %+v, want held naming the missing deliver_to", recA)
	}
	recB := deliveryRecord(t, st, convB, offerB)
	if recB.Status != StatusHeld || !strings.Contains(recB.LastError, "no answer") {
		t.Errorf("no-answer record = %+v, want held naming the missing answer", recB)
	}
	// Neither damage counts an attempt: nothing was sent and nothing failed to
	// send — the delivery was impossible.
	if recA.Attempts != 0 || recB.Attempts != 0 {
		t.Errorf("damage counted attempts (%d, %d), want neither to pretend an attempt", recA.Attempts, recB.Attempts)
	}
	if fs.count() != 0 {
		t.Errorf("damage put %d requests on the wire, want 0", fs.count())
	}
	// Once held, the walk says nothing more: the line is per flip, not per tick.
	before := len(*warns)
	n.Tick(context.Background())
	if len(*warns) != before {
		t.Errorf("held damage warned again: %v", (*warns)[before:])
	}

	// Forcing either one reports the hold and its reason, and says plainly that it
	// attempted nothing: a click that reports an attempt the source never saw would
	// send someone looking for a request that does not exist.
	for _, offer := range []string{offerA, offerB} {
		out, err := n.Redeliver(context.Background(), offer)
		if err != nil {
			t.Fatalf("redeliver damaged offer: %v", err)
		}
		if out.Attempted || out.Status != StatusHeld || out.LastError == "" || out.Attempts != 0 {
			t.Errorf("forcing damaged offer %s = %+v, want held, unattempted, with the reason", offer, out)
		}
	}
	if fs.count() != 0 {
		t.Errorf("forcing damage put %d requests on the wire, want 0", fs.count())
	}
}

// Redeliver forces exactly one attempt from held and reports the outcome; every
// other record state, and the absence of one, answers without attempting.
func TestRedeliverForcesOneAttemptAndReports(t *testing.T) {
	st := store.New(t.TempDir())
	fs := startSource(t)
	convID, offerID, answer := offerAndAnswerLog(t, st, fs.url())

	n, _ := testNotifier(t, st, newClock(time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)))
	hold := func(status string, attempts int) {
		err := st.UpdateMeta(convID, func(m *store.Meta) error {
			m.Deliveries = map[string]store.Delivery{
				offerID: {Status: status, Attempts: attempts, UpdatedAt: answer.TS, LastError: "earlier trouble"},
			}
			return nil
		})
		if err != nil {
			t.Fatalf("UpdateMeta: %v", err)
		}
	}

	// No record at all: nothing to redeliver, and no error to say it with.
	out, err := n.Redeliver(context.Background(), store.NewID())
	if err != nil {
		t.Fatalf("Redeliver of an unknown offer: %v", err)
	}
	if out.Status != "" || out.Attempted || fs.count() != 0 {
		t.Errorf("unknown offer outcome = %+v, want the empty status with no attempt", out)
	}

	// Pending is already on the ladder; delivered is finished; superseded has
	// nothing to send. None of them gets a request.
	for _, status := range []string{StatusPending, StatusDelivered, "superseded"} {
		hold(status, 3)
		out, err = n.Redeliver(context.Background(), offerID)
		if err != nil {
			t.Fatalf("Redeliver of a %s record: %v", status, err)
		}
		if out.Attempted || out.Status != status || fs.count() != 0 {
			t.Errorf("%s record: outcome = %+v, want the status reported unchanged, unattempted", status, out)
		}
	}

	// Held, and the source is back: one attempt, delivered, the count moved.
	hold(StatusHeld, 20)
	out, err = n.Redeliver(context.Background(), offerID)
	if err != nil {
		t.Fatalf("Redeliver of a held record: %v", err)
	}
	if !out.Attempted || out.Status != StatusDelivered || out.Attempts != 21 {
		t.Errorf("forced attempt: outcome = %+v, want delivered as attempt 21", out)
	}
	if fs.count() != 1 {
		t.Errorf("forced attempt sent %d requests, want 1", fs.count())
	}
	if rec := deliveryRecord(t, st, convID, offerID); rec.Status != StatusDelivered || rec.LastError != "" {
		t.Errorf("record after forced success = %+v, want delivered with the stale error cleared", rec)
	}

	// Held, and the source is still down: it stays held with a fresher reason and
	// one more counted attempt — a manual retry is one try, not a new ladder.
	hold(StatusHeld, 21)
	fs.status = func(n int) int { return http.StatusBadGateway }
	out, err = n.Redeliver(context.Background(), offerID)
	if err != nil {
		t.Fatalf("Redeliver that fails: %v", err)
	}
	if !out.Attempted || out.Status != StatusHeld || out.Attempts != 22 {
		t.Errorf("failed forced attempt: outcome = %+v, want held as attempt 22", out)
	}
	if out.LastError == "" {
		t.Errorf("failed forced attempt reported no reason")
	}
	n.Tick(context.Background())
	if fs.count() != 2 {
		t.Errorf("held after a forced failure got loop attention: %d requests", fs.count())
	}
}

// The double-click: a second forced attempt while one is in flight is refused
// while the first runs, and the source sees the answer once.
func TestRedeliverRefusesToAttemptTwiceAtOnce(t *testing.T) {
	st := store.New(t.TempDir())
	fs := startSource(t)
	release := fs.holdOpen()
	convID, offerID, answer := offerAndAnswerLog(t, st, fs.url())
	err := st.UpdateMeta(convID, func(m *store.Meta) error {
		m.Deliveries = map[string]store.Delivery{
			offerID: {Status: StatusHeld, Attempts: 20, UpdatedAt: answer.TS},
		}
		return nil
	})
	if err != nil {
		t.Fatalf("UpdateMeta: %v", err)
	}

	n, _ := testNotifier(t, st, newClock(time.Now()))

	first := make(chan Outcome, 1)
	go func() {
		out, err := n.Redeliver(context.Background(), offerID)
		if err != nil {
			t.Errorf("first Redeliver: %v", err)
		}
		first <- out
	}()
	<-fs.got // the first attempt is in flight

	cross := make(chan error, 1)
	go func() {
		_, err := n.Redeliver(context.Background(), offerID)
		cross <- err
	}()
	if err := <-cross; !errors.Is(err, ErrAttemptRunning) {
		t.Errorf("second Redeliver during the first: %v, want ErrAttemptRunning", err)
	}

	release()
	out := <-first
	if !out.Attempted || out.Status != StatusDelivered {
		t.Errorf("first attempt after release = %+v, want delivered", out)
	}
	if fs.count() != 1 {
		t.Errorf("the source saw %d requests for one answer, want 1", fs.count())
	}
}

// The loop's own scheduled attempt and a click on "send again" cannot put two
// requests on the wire either: a record that is pending — the only state the loop
// attempts — is answered by Redeliver with "already on its way", without claiming
// or sending, so while the loop's attempt is in flight the forced one asks for
// nothing.
func TestRedeliverDoesNotDuplicateTheLoopsOwnAttempt(t *testing.T) {
	st := store.New(t.TempDir())
	fs := startSource(t)
	release := fs.holdOpen()
	convID, offerID, answer := offerAndAnswerLog(t, st, fs.url())
	enqueuePending(t, st, convID, offerID, answer)

	n, _ := testNotifier(t, st, newClock(time.Now()))

	tickDone := make(chan struct{})
	go func() {
		n.Tick(context.Background())
		close(tickDone)
	}()
	<-fs.got

	out, err := n.Redeliver(context.Background(), offerID)
	if err != nil {
		t.Fatalf("Redeliver during the loop's own attempt: %v", err)
	}
	if out.Attempted || out.Status != StatusPending {
		t.Errorf("outcome = %+v, want the pending status reported without a second attempt", out)
	}
	release()
	<-tickDone
	if fs.count() != 1 {
		t.Errorf("source saw %d requests, want the loop's one", fs.count())
	}
}
