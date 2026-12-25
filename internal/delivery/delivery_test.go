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
	"strconv"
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

// reset forgets what the source has already seen, for a test that wants the next
// arrival count to be one process's own.
func (fs *fakeSource) reset() {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.reqs = nil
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

// The ladder the README prints, walked with an injected clock: seven attempts, at
// 0, 15, 45, 105, 225, 465 and 945 seconds after the answer, pending the whole way
// and then held — and no eighth attempt anywhere to be found.
func TestTheDefaultLadderIsSevenAttemptsAtTheTabledOffsets(t *testing.T) {
	st := store.New(t.TempDir())
	fs := startSource(t)
	fs.status = func(n int) int { return http.StatusInternalServerError }
	convID, offerID, answer := offerAndAnswerLog(t, st, fs.url())
	enqueuePending(t, st, convID, offerID, answer)

	t0 := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	clk := newClock(t0)
	n, warns := testNotifier(t, st, clk) // New's own Attempts: the default ladder
	if n.Attempts != DefaultAttempts {
		t.Fatalf("Attempts = %d, want the default ladder of %d retries", n.Attempts, DefaultAttempts)
	}

	// The first attempt is due the moment the record is: offset 0.
	n.Tick(context.Background())
	if got := fs.count(); got != 1 {
		t.Fatalf("first walk: %d attempts, want 1", got)
	}

	// The waits between attempts, doubling all the way: 15s, 30s, 60s, 120s, 240s
	// and 480s. Each is checked in two steps — half of it is not yet due, all of it
	// is — and the record's own stamp is checked against the cumulative column, which
	// is the column a person reads off the README and the one that shows nothing was
	// cut short: attempt seven lands at 945s, past the 900s the old window stopped at.
	waits := []time.Duration{
		15 * time.Second, 30 * time.Second, 60 * time.Second,
		120 * time.Second, 240 * time.Second, 480 * time.Second,
	}
	offsets := []time.Duration{
		0, 15 * time.Second, 45 * time.Second, 105 * time.Second,
		225 * time.Second, 465 * time.Second, 945 * time.Second,
	}
	if len(offsets) != DefaultAttempts+1 {
		t.Fatalf("the table has %d attempts, the default ladder is %d", len(offsets), DefaultAttempts+1)
	}

	for i, w := range waits {
		attempt := i + 2
		clk.Advance(w / 2)
		n.Tick(context.Background())
		if got := fs.count(); got != attempt-1 {
			t.Fatalf("after %v of the %v wait before attempt %d: %d attempts, want %d", w/2, w, attempt, got, attempt-1)
		}
		clk.Advance(w - w/2)
		n.Tick(context.Background())
		if got := fs.count(); got != attempt {
			t.Fatalf("at the full %v before attempt %d: %d attempts, want %d", w, attempt, got, attempt)
		}
		rec := deliveryRecord(t, st, convID, offerID)
		if want := t0.Add(offsets[attempt-1]); !rec.UpdatedAt.Equal(want) {
			t.Errorf("attempt %d stamped %v after the answer, want %v", attempt, rec.UpdatedAt.Sub(t0), offsets[attempt-1])
		}
		if rec.Status != StatusPending && attempt < len(offsets) {
			t.Fatalf("attempt %d: status = %q, want pending while the ladder has retries left", attempt, rec.Status)
		}
	}

	// The seventh failure is the last: six retries after the immediate try, and the
	// record rests.
	rec := deliveryRecord(t, st, convID, offerID)
	if rec.Status != StatusHeld {
		t.Errorf("after the ladder: status = %q, want %q", rec.Status, StatusHeld)
	}
	if rec.Attempts != DefaultAttempts+1 {
		t.Errorf("attempts = %d, want %d", rec.Attempts, DefaultAttempts+1)
	}
	if rec.LastError == "" {
		t.Errorf("held with no last_error: the reason is the record's")
	}
	if !strings.Contains(strings.Join(*warns, "\n"), "held after 7 attempts") {
		t.Errorf("no held warning among %v", *warns)
	}

	// The eighth attempt does not exist: not at the wait a seventh retry would have
	// been scheduled for, not an hour later, not however often the loop walks.
	for _, w := range []time.Duration{delayAfter(7), time.Hour} {
		clk.Advance(w)
		n.Tick(context.Background())
		if got := fs.count(); got != 7 {
			t.Fatalf("after a further %v the source had seen %d attempts, want the ladder's 7", w, got)
		}
	}
}

// That the waits double is derived from the times the attempts actually arrived, not
// from the table above they were checked against: each wait must be exactly twice the
// one before it, which is how a ladder reaches 480s. Nothing repeats at a flat
// interval on the way — the plateau of 60s waits this ladder replaced is not merely
// shorter now, it is gone.
func TestEveryWaitIsExactlyDoubleTheWaitBeforeIt(t *testing.T) {
	st := store.New(t.TempDir())
	fs := startSource(t)
	fs.status = func(n int) int { return http.StatusServiceUnavailable }
	convID, offerID, answer := offerAndAnswerLog(t, st, fs.url())
	enqueuePending(t, st, convID, offerID, answer)

	t0 := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	clk := newClock(t0)
	n, _ := testNotifier(t, st, clk)

	// The due times are found by walking the clock one second at a time, so the waits
	// measured below are the loop's own rather than the test's arithmetic: 945 walks
	// that mostly decide nothing is due yet.
	var arrived []time.Time
	for len(arrived) < DefaultAttempts+1 && clk.Now().Sub(t0) <= LadderLength(DefaultAttempts) {
		n.Tick(context.Background())
		for fs.count() > len(arrived) {
			arrived = append(arrived, clk.Now())
		}
		clk.Advance(time.Second)
	}
	if len(arrived) != DefaultAttempts+1 {
		t.Fatalf("the ladder produced %d attempts in %v, want %d",
			len(arrived), clk.Now().Sub(t0), DefaultAttempts+1)
	}

	var waits []time.Duration
	for i := 1; i < len(arrived); i++ {
		waits = append(waits, arrived[i].Sub(arrived[i-1]))
	}
	for i, w := range waits {
		if want := FirstWait << uint(i); w != want {
			t.Errorf("wait %d = %v, want %v", i+1, w, want)
		}
		if i == 0 {
			continue
		}
		if w != 2*waits[i-1] {
			t.Errorf("wait %d is %v after a wait of %v: the ratio is not two", i+1, w, waits[i-1])
		}
		if w == waits[i-1] {
			t.Errorf("waits %d and %d are both %v: the ladder is repeating a flat interval", i, i+1, w)
		}
	}
	// The last rung, named: 480s is what the ladder ends on because the doubling ends
	// there, not because a window had that much left over.
	if last := waits[len(waits)-1]; last != 480*time.Second {
		t.Errorf("the sixth wait = %v, want 480s", last)
	}
	// 60s belongs to this ladder exactly once, as the third rung. What it must not
	// have is a run of them.
	n60 := 0
	for _, w := range waits {
		if w == 60*time.Second {
			n60++
		}
	}
	if n60 != 1 {
		t.Errorf("60s appears %d times in %v, want once as a doubling step", n60, waits)
	}
}

// The one bound on the schedule is on the spacing rather than on the count: no wait is
// over ten minutes however large the retry count, and no wait of the default ladder is
// anywhere near it — the cap is not what makes 480s the last rung of the seven.
func TestEveryWaitIsCappedAtTenMinutesAndTheDefaultLadderNeverMeetsTheCap(t *testing.T) {
	// The default ladder, spelled out and derived from the same function the loop
	// uses: doubling, and none of them capped.
	want := []time.Duration{
		15 * time.Second, 30 * time.Second, 60 * time.Second,
		120 * time.Second, 240 * time.Second, 480 * time.Second,
	}
	for i, w := range want {
		if got := delayAfter(i + 1); got != w {
			t.Errorf("the wait after %d failed attempts = %v, want %v", i+1, got, w)
		}
		if got := delayAfter(i + 1); got >= MaxWait {
			t.Errorf("the wait after %d failed attempts = %v, which is the %v ceiling: the cap touched the default ladder",
				i+1, got, MaxWait)
		}
	}
	// The first wait the ceiling replaces, and what it replaced: 960s, which is the
	// reason a ceiling exists and the reason it is not part of the default.
	if uncapped := FirstWait << 6; uncapped != 960*time.Second {
		t.Errorf("the seventh wait uncapped would be %v, want 960s", uncapped)
	}
	if got := delayAfter(7); got != MaxWait {
		t.Errorf("the wait after 7 failures = %v, want the %v ceiling", got, MaxWait)
	}

	// And past that the ceiling is all there is, however absurd the count. Startup
	// refuses a count over MaxAttempts; the wait is bounded anyway, because a schedule
	// that can be assembled in code needs the same ceiling as one read from a file.
	for _, failures := range []int{MaxAttempts, MaxAttempts + 1, 300, 1000} {
		if got := delayAfter(failures); got > MaxWait {
			t.Errorf("the wait after %d failures = %v, over the %v ceiling", failures, got, MaxWait)
		}
	}
	// What the default ladder costs in waiting, pinned: the sum of the six waits.
	if got := LadderLength(DefaultAttempts); got != 945*time.Second {
		t.Errorf("the default ladder spans %v, want 945s", got)
	}
}

// What startup refuses to run, naming the key and the value rather than quietly
// shortening the ladder: 0 is inside the range, MaxAttempts is the ceiling and so is
// allowed, and a count past it or below zero is the mistake a person has to be told
// about because the schedule they asked for is not the one the loop would run. The
// serve side of the same refusal is main_test.go.
func TestCheckAttemptsRefusesWhatTheLadderWillNotRun(t *testing.T) {
	for _, count := range []int{0, 1, 2, DefaultAttempts, MaxAttempts} {
		if err := CheckAttempts(count); err != nil {
			t.Errorf("CheckAttempts(%d) = %v, want it accepted", count, err)
		}
	}
	for _, count := range []int{-1, -7, MaxAttempts + 1, 1000} {
		err := CheckAttempts(count)
		if err == nil {
			t.Errorf("CheckAttempts(%d) = nil, want it refused", count)
			continue
		}
		if !strings.Contains(err.Error(), "delivery.attempts") || !strings.Contains(err.Error(), strconv.Itoa(count)) {
			t.Errorf("CheckAttempts(%d) = %v, want the message to name the key and the value", count, err)
		}
	}
}

// The count is the knob and it drives the schedule rather than merely sitting in a
// struct: attempts 2 is the immediate try, one at +15s, one at +45s, and then held.
// The short end is what makes held reachable in a test — and in a deployment, what
// makes it reachable in a minute and a half instead of a quarter of an hour.
func TestAttemptsTwoIsThreeTriesAtFifteenAndFortyFiveSecondsThenHeld(t *testing.T) {
	st := store.New(t.TempDir())
	fs := startSource(t)
	fs.status = func(n int) int { return http.StatusBadGateway }
	convID, offerID, answer := offerAndAnswerLog(t, st, fs.url())
	enqueuePending(t, st, convID, offerID, answer)

	t0 := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	clk := newClock(t0)
	n, warns := testNotifier(t, st, clk)
	n.Attempts = 2

	n.Tick(context.Background())
	if got := fs.count(); got != 1 {
		t.Fatalf("first walk: %d attempts, want the immediate one", got)
	}

	for i, w := range []time.Duration{15 * time.Second, 30 * time.Second} {
		clk.Advance(w - time.Second)
		n.Tick(context.Background())
		if got := fs.count(); got != i+1 {
			t.Fatalf("one second short of the %v wait before attempt %d: %d attempts, want %d", w, i+2, got, i+1)
		}
		clk.Advance(time.Second)
		n.Tick(context.Background())
		if got := fs.count(); got != i+2 {
			t.Fatalf("at %v after the answer: %d attempts, want %d", []time.Duration{15 * time.Second, 45 * time.Second}[i], got, i+2)
		}
	}

	rec := deliveryRecord(t, st, convID, offerID)
	if rec.Status != StatusHeld {
		t.Errorf("status = %q, want held once the two retries were spent", rec.Status)
	}
	if rec.Attempts != 3 {
		t.Errorf("attempts = %d, want 3", rec.Attempts)
	}
	if !strings.Contains(strings.Join(*warns, "\n"), "held after 3 attempts") {
		t.Errorf("no held warning among %v", *warns)
	}

	// And the held answer is left alone: the wait a third retry would have had is not
	// scheduled, so walking an hour of the clock adds nothing.
	clk.Advance(time.Hour)
	n.Tick(context.Background())
	if fs.count() != 3 {
		t.Errorf("held delivery saw %d attempts, want the ladder's 3", fs.count())
	}
}

// The short end of the knob, with no clock involved at all: attempts 0 is one
// immediate try and then held. Nothing is retried, and what the answer still is —
// recorded, and redeliverable by hand — does not change with the ladder's length.
func TestAttemptsZeroIsOneImmediateAttemptAndThenHeld(t *testing.T) {
	st := store.New(t.TempDir())
	fs := startSource(t)
	fs.status = func(n int) int { return http.StatusServiceUnavailable }
	convID, offerID, answer := offerAndAnswerLog(t, st, fs.url())
	enqueuePending(t, st, convID, offerID, answer)

	n, warns := testNotifier(t, st, nil) // the real clock: there is no wait to step past
	n.Attempts = 0

	n.Tick(context.Background())
	if got := fs.count(); got != 1 {
		t.Fatalf("source saw %d requests, want the one immediate attempt", got)
	}
	rec := deliveryRecord(t, st, convID, offerID)
	if rec.Status != StatusHeld {
		t.Errorf("status = %q, want held: 0 retries means the first failure is the last", rec.Status)
	}
	if rec.Attempts != 1 {
		t.Errorf("attempts = %d, want 1", rec.Attempts)
	}
	if rec.LastError == "" {
		t.Errorf("held with no last_error: the reason is still the record's")
	}
	if !strings.Contains(strings.Join(*warns, "\n"), "held after 1 attempts") {
		t.Errorf("no held warning among %v", *warns)
	}

	// Nothing is retried, however often the loop walks.
	n.Tick(context.Background())
	n.Tick(context.Background())
	if fs.count() != 1 {
		t.Errorf("held delivery saw %d requests, want the one", fs.count())
	}

	// The answer is still in the log, and the held one is still redeliverable: the
	// endpoint back up, the forced attempt lands as attempt two.
	entries, err := st.Read(convID)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	answered := 0
	for _, e := range entries {
		if e.AnswerTo == offerID {
			answered++
		}
	}
	if answered != 1 {
		t.Fatalf("the log holds %d answers, want the one the delivery was about", answered)
	}
	fs.status = func(n int) int { return http.StatusOK }
	out, err := n.Redeliver(context.Background(), offerID)
	if err != nil {
		t.Fatalf("Redeliver: %v", err)
	}
	if !out.Attempted || out.Status != StatusDelivered || out.Attempts != 2 {
		t.Errorf("forced attempt: outcome = %+v, want delivered as attempt 2", out)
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

	// Down the ladder's first two rungs: the immediate try, then +15s, then +30s.
	n.Tick(context.Background())
	clk.Advance(15 * time.Second)
	n.Tick(context.Background())
	clk.Advance(30 * time.Second)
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

// TestRestartResumesAPendingDelivery with the ladder on it: a restart resumes the
// schedule the record is in, it does not begin a new one. A record six attempts deep is on the 480s rung and
// waits that out in the new process, a record one attempt deep waits 15s, and both
// numbers come from the record rather than from anything the process remembered —
// which is what it means for the count to be the index into the ladder.
func TestARestartResumesTheLadderAtTheWaitTheRecordIsOn(t *testing.T) {
	dir := t.TempDir()
	fs := startSource(t)
	fs.status = func(n int) int { return http.StatusInternalServerError }

	st := store.New(dir)
	convID, offerID, answer := offerAndAnswerLog(t, st, fs.url())
	t0 := answer.TS

	// The state one process leaves behind: this many failures so far, the last of
	// them at t0. The source is cleared with it, so every count below is the new
	// process's own.
	seed := func(attempts int) {
		err := st.UpdateMeta(convID, func(m *store.Meta) error {
			m.Deliveries = map[string]store.Delivery{
				offerID: {Status: StatusPending, Attempts: attempts, UpdatedAt: t0, LastError: "status 500"},
			}
			return nil
		})
		if err != nil {
			t.Fatalf("seed %d attempts: %v", attempts, err)
		}
		fs.reset()
	}

	// Six failures: the next wait is the ladder's 480s, and the retry after it is the
	// last one that exists.
	seed(DefaultAttempts)
	clk := newClock(t0.Add(15 * time.Second))
	fresh, _ := testNotifier(t, store.New(dir), clk) // a new process over the same root
	fresh.Tick(context.Background())
	if got := fs.count(); got != 0 {
		t.Fatalf("a record on the 480s rung attempted %d times at +15s, want it left waiting", got)
	}
	clk.Advance(480*time.Second - 15*time.Second)
	fresh.Tick(context.Background())
	if got := fs.count(); got != 1 {
		t.Fatalf("at +480s: %d attempts, want the resumed one", got)
	}
	// And that seventh failure is the ladder's end, so the resumed process is the one
	// that says so.
	if rec := deliveryRecord(t, st, convID, offerID); rec.Status != StatusHeld || rec.Attempts != DefaultAttempts+1 {
		t.Errorf("after the resumed final attempt record = %+v, want held at %d attempts", rec, DefaultAttempts+1)
	}

	// The contrast that makes it a fact about the record and not a fixed wait: one
	// failure in, the same new process waits the 15s of the second rung and no more.
	seed(1)
	clk2 := newClock(t0.Add(14 * time.Second))
	fresh2, _ := testNotifier(t, store.New(dir), clk2)
	fresh2.Tick(context.Background())
	if got := fs.count(); got != 0 {
		t.Fatalf("a record on the 15s rung attempted %d times at +14s, want it left waiting", got)
	}
	clk2.Advance(time.Second)
	fresh2.Tick(context.Background())
	if got := fs.count(); got != 1 {
		t.Fatalf("at +15s: %d attempts, want the resumed one", got)
	}
	if rec := deliveryRecord(t, st, convID, offerID); rec.Status != StatusPending || rec.Attempts != 2 {
		t.Errorf("after the resumed attempt record = %+v, want pending at 2 attempts", rec)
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
			offerID: {Status: StatusHeld, Attempts: DefaultAttempts + 1, UpdatedAt: answer.TS},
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

	// Held, and the source is back: one attempt, delivered, the count moved. It starts
	// from the ladder's full seven and goes past them without restarting anything: a
	// manual retry is one try.
	hold(StatusHeld, DefaultAttempts+1)
	out, err = n.Redeliver(context.Background(), offerID)
	if err != nil {
		t.Fatalf("Redeliver of a held record: %v", err)
	}
	if !out.Attempted || out.Status != StatusDelivered || out.Attempts != DefaultAttempts+2 {
		t.Errorf("forced attempt: outcome = %+v, want delivered as attempt %d", out, DefaultAttempts+2)
	}
	if fs.count() != 1 {
		t.Errorf("forced attempt sent %d requests, want 1", fs.count())
	}
	if rec := deliveryRecord(t, st, convID, offerID); rec.Status != StatusDelivered || rec.LastError != "" {
		t.Errorf("record after forced success = %+v, want delivered with the stale error cleared", rec)
	}

	// Held, and the source is still down: it stays held with a fresher reason and
	// one more counted attempt — a manual retry is one try, not a new ladder.
	hold(StatusHeld, DefaultAttempts+2)
	fs.status = func(n int) int { return http.StatusBadGateway }
	out, err = n.Redeliver(context.Background(), offerID)
	if err != nil {
		t.Fatalf("Redeliver that fails: %v", err)
	}
	if !out.Attempted || out.Status != StatusHeld || out.Attempts != DefaultAttempts+3 {
		t.Errorf("failed forced attempt: outcome = %+v, want held as attempt %d", out, DefaultAttempts+3)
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
			offerID: {Status: StatusHeld, Attempts: DefaultAttempts + 1, UpdatedAt: answer.TS},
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

// A conversation can die between the walk that listed it and the attempt's first
// read of it — delete-conversations-be2e4b48 added the death. The attempt must then
// drop the record with one warning and no more: no resurrecting the conversation to
// hold a record nobody will read, and no retry loop, since the walk finds its work
// by listing metas and a deleted conversation is not on that list. The test calls
// attempt the way deliverDue does, with the conversation already gone — which is
// exactly what that window looks like from inside.
func TestADeletedConversationDropsItsDeliveryWithOneWarning(t *testing.T) {
	st := store.New(t.TempDir())
	fs := startSource(t)
	convID, offerID, answer := offerAndAnswerLog(t, st, fs.url())
	enqueuePending(t, st, convID, offerID, answer)

	if err := st.Delete(convID); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	n, warns := testNotifier(t, st, nil)
	out := n.attempt(context.Background(), convID, offerID)
	if out.Status != "" {
		t.Errorf("outcome for a deleted conversation = %+v, want a nothing-says outcome", out)
	}
	if out.OfferID != offerID || out.ConversationID != convID {
		t.Errorf("outcome names the wrong thing: %+v", out)
	}
	if fs.count() != 0 {
		t.Errorf("the source saw %d requests for a deleted conversation, want none", fs.count())
	}
	if len(*warns) != 1 || !strings.Contains((*warns)[0], "dropped") ||
		!strings.Contains((*warns)[0], offerID) || !strings.Contains((*warns)[0], convID) {
		t.Errorf("warnings = %v, want exactly one naming the dropped delivery", *warns)
	}

	// And the next walk finds nothing: the conversation is not listed, so the
	// record cannot be found again, cannot be attempted again, and cannot loop.
	n.Tick(context.Background())
	if fs.count() != 0 {
		t.Errorf("the walk attempted a deleted conversation: %d source requests", fs.count())
	}
	if len(*warns) != 1 {
		t.Errorf("warnings grew past the one drop line: %v", *warns)
	}
}
