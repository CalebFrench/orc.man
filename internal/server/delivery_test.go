package server

// Tests for the answer handoff at the API level: answering records the delivery
// and returns without waiting for the source, a source that is not there changes
// nothing about the answer, the delivered state surfaces in meta.deliveries for
// the page to read, a restart resumes what the handler recorded, and the manual
// retry at POST /v1/offers/{id}/redeliver forces exactly one attempt
// from held — reporting its outcome, refusing to run two at once, and doing
// nothing, quietly, when there is no delivery to force.

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"orc.man/internal/delivery"
	"orc.man/internal/store"
)

// choiceBodyWithDelivery is the ticket's offer wearing its deliver_to: the URL
// the answer must be posted back to.
func choiceBodyWithDelivery(eventID, deliverTo string) map[string]any {
	body := choiceBody(eventID)
	body["deliver_to"] = deliverTo
	return body
}

// newLiveSource runs a fake source on a loopback port for the test's duration.
// Its URL is what a deliver_to names; the cleanup close matters for the hung
// handler, which is written to let go when its server goes away.
func newLiveSource(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

// closedPort returns an http URL on a port with nothing behind it: the source
// that refuses connections, deterministically.
func closedPort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return "http://" + addr + "/hook"
}

// deliveryState reads one offer's record through the GET endpoint rather than
// the store, because what the page sees is the API's answer, not the file's.
func deliveryState(t *testing.T, ts *testServer, convID, offerID string) store.Delivery {
	t.Helper()
	rec := ts.request(http.MethodGet, "/v1/conversations/"+convID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET conversation = %d %s", rec.Code, rec.Body)
	}
	var body struct {
		Meta struct {
			Deliveries map[string]store.Delivery `json:"deliveries"`
		} `json:"meta"`
	}
	mustDecode(t, rec, &body)
	return body.Meta.Deliveries[offerID]
}

// waitForDelivery polls until the record leaves `pending` or the deadline
// passes, and returns the record it ended on.
func waitForDelivery(t *testing.T, ts *testServer, convID, offerID string, within time.Duration) store.Delivery {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		rec := deliveryState(t, ts, convID, offerID)
		if rec.Status != delivery.StatusPending || time.Now().After(deadline) {
			return rec
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// Answering an offer with a deliver_to records the delivery and returns at once;
// the send happens on the loop, after the person has their 201.
func TestAnswerRecordsTheDeliveryAndDoesNotWaitForTheSource(t *testing.T) {
	// The source is a slow one: two seconds per hook. If the handler waited for
	// it, the POST would cost that two seconds; the assertion is on the clock.
	var hits int
	var mu sync.Mutex
	srv := newLiveSource(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	ts := newTestServer(t)
	token := ts.mint("orc.ai")
	reply := ts.mustSourceEvent(token, choiceBodyWithDelivery("b3b6", srv.URL))
	offerID := reply.OfferID
	convID := reply.ConversationID

	ts.startDelivery()

	start := time.Now()
	answer := ts.mustAnswer(convID, offerID, "merge")
	elapsed := time.Since(start)
	if elapsed > 1*time.Second {
		t.Errorf("answer took %v with a source that sleeps 2s: the handler waited for the delivery", elapsed)
	}

	// Right after the 201, before the send can have finished: pending.
	rec := deliveryState(t, ts, convID, offerID)
	if rec.Status != delivery.StatusPending {
		t.Fatalf("immediately after answering: status = %q, want pending", rec.Status)
	}

	// And then the answer arrives at the source — after the response, with the
	// idempotency key and the option's name.
	deadline := time.Now().Add(15 * time.Second)
	for {
		mu.Lock()
		n := hits
		mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the slow source never got the delivery")
		}
		time.Sleep(25 * time.Millisecond)
	}
	rec = waitForDelivery(t, ts, convID, offerID, 15*time.Second)
	if rec.Status != delivery.StatusDelivered {
		t.Errorf("record = %+v, want delivered once the slow source answered", rec)
	}
	if rec.Attempts < 1 {
		t.Errorf("delivered with %d attempts counted", rec.Attempts)
	}
	if answer.AnswerTo != offerID {
		t.Errorf("answer entry = %+v, want answer_to %q", answer, offerID)
	}
}

// The restart, end to end and through the API: an answer the handler recorded, and
// then a new process over the same data — a second Store and its own notifier,
// sharing no lock, no cache and no memory with the one that answered — reaching the
// source with the same answer. That works because what was pending is a record in
// meta.json and not a goroutine; internal/delivery has its own version of this at
// the package level, and this is the one that starts from a real POST.
func TestRestartResumesWhatTheHandlerRecorded(t *testing.T) {
	var keys []string
	var mu sync.Mutex
	srv := newLiveSource(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})

	ts := newTestServer(t)
	token := ts.mint("orc.ai")
	reply := ts.mustSourceEvent(token, choiceBodyWithDelivery("b3b6", srv.URL))
	offerID, convID := reply.OfferID, reply.ConversationID

	// The loop deliberately not started: this is the process that stopped with the
	// answer still pending, so the record is all that survives into the next one.
	ts.mustAnswer(convID, offerID, "merge")
	if state := deliveryState(t, ts, convID, offerID); state.Status != delivery.StatusPending {
		t.Fatalf("after answering: status = %q, want pending", state.Status)
	}
	mu.Lock()
	early := len(keys)
	mu.Unlock()
	if early != 0 {
		t.Fatalf("the source saw %d requests with no loop running, want 0", early)
	}

	// The new process, then its first walk. Tick is synchronous, so it returns
	// once the attempt has been made and the record rewritten.
	ts.Warns.reset()
	reopened := store.New(ts.Dir)
	next := delivery.New(reopened)
	next.Warn = ts.Warns.logf
	next.Tick(context.Background())

	mu.Lock()
	got, key := len(keys), ""
	if got > 0 {
		key = keys[0]
	}
	mu.Unlock()
	if got != 1 || key != offerID {
		t.Errorf("after the restart the source saw %d requests (key %q), want one keyed %q", got, key, offerID)
	}

	m, err := reopened.GetMeta(convID)
	if err != nil {
		t.Fatalf("GetMeta over the reopened store: %v", err)
	}
	if rec := m.Deliveries[offerID]; rec.Status != delivery.StatusDelivered || rec.Attempts != 1 {
		t.Errorf("record read back over the reopened store = %+v, want delivered on the resumed attempt", rec)
	}
	if w := ts.Warns.joined(); w != "" {
		t.Errorf("the resumed delivery had something to say: %q", w)
	}
}

// A deliver_to on a closed port changes nothing the person can see: the answer
// still lands with a 201, the offer shows pending, and the conversation log
// holds no word about the failure.
func TestUnreachableDeliverToStillAnswersAndOnlyTheRecordKnows(t *testing.T) {
	dead := closedPort(t)

	ts := newTestServer(t)
	token := ts.mint("orc.ai")
	// The localhost warning is expected here and said by the source endpoint,
	// not by anything in this test's scope.
	reply := ts.mustSourceEvent(token, choiceBodyWithDelivery("b3b6", dead))
	offerID := reply.OfferID
	convID := reply.ConversationID

	// The loop deliberately not started: even a delivery nobody has attempted
	// yet reads the same from the outside as one being retried.
	rec := ts.answer(convID, map[string]string{"offer_id": offerID, "option_id": "back"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("answer with a dead deliver_to = %d %s, want 201", rec.Code, rec.Body)
	}

	state := deliveryState(t, ts, convID, offerID)
	if state.Status != delivery.StatusPending {
		t.Errorf("offer shows %q, want pending", state.Status)
	}

	// The conversation log is the offer and the answer and nothing else: no
	// "delivery failed" line, no role that is not one of the two.
	entries := ts.entries(convID)
	if len(entries) != 2 {
		t.Fatalf("log holds %d entries, want the offer and the answer only", len(entries))
	}
	for _, e := range entries {
		if strings.Contains(strings.ToLower(e.Content), "deliver") {
			t.Errorf("the log talks about the delivery: %q", e.Content)
		}
	}

	// And the same once the loop does try, and fail, and be seen failing: the
	// failure is the record's and the operator's, never the conversation's.
	// The ladder set to its shortest: one immediate attempt, and the failure is the
	// end of it. What this test is about is a delivery seen failing from the outside,
	// which needs a held record rather than a wait — a real rung of the ladder would
	// have cost fifteen seconds of the clock for the same assertion, and
	// internal/delivery walks those rungs by the second.
	ts.Deliver.Attempts = 0
	ts.startDelivery()
	deadline := time.Now().Add(20 * time.Second)
	for {
		state = deliveryState(t, ts, convID, offerID)
		if state.Status == delivery.StatusHeld || time.Now().After(deadline) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if state.Status != delivery.StatusHeld {
		t.Fatalf("after the ladder ran out the record = %+v, want held", state)
	}
	if state.LastError == "" {
		t.Errorf("held with no last_error")
	}
	if entries := ts.entries(convID); len(entries) != 2 {
		t.Errorf("after failed deliveries the log holds %d entries, want still 2", len(entries))
	}
}

// The manual retry endpoint, end to end.
func TestRedeliverEndpoint(t *testing.T) {
	ts := newTestServer(t)
	var hits int
	var mu sync.Mutex
	srv := newLiveSource(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})

	token := ts.mint("orc.ai")
	reply := ts.mustSourceEvent(token, choiceBodyWithDelivery("b3b6", srv.URL))
	offerID := reply.OfferID
	convID := reply.ConversationID
	ts.mustAnswer(convID, offerID, "merge")

	// Nothing pending to force from a record that does not exist: a different
	// offer id answers 404 and the endpoint's answer says why.
	unknown := ts.request(http.MethodPost, "/v1/offers/"+store.NewID()+"/redeliver", nil)
	assertError(t, unknown, http.StatusNotFound, "never answered")

	// Pending is not held: the ladder already has it, and forcing does nothing
	// and says so without attempting.
	rec := ts.request(http.MethodPost, "/v1/offers/"+offerID+"/redeliver", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("redeliver a pending delivery = %d %s, want 200 reporting the state", rec.Code, rec.Body)
	}
	var out delivery.Outcome
	mustDecode(t, rec, &out)
	if out.Attempted || out.Status != delivery.StatusPending || out.OfferID != offerID {
		t.Errorf("forced pending: outcome = %+v, want unattempted pending", out)
	}
	mu.Lock()
	n := hits
	mu.Unlock()
	if n != 0 {
		t.Errorf("forcing a pending record sent %d requests, want 0", n)
	}

	// Held, and the source is back: 200, delivered, attempted, and the source
	// saw the answer with the offer id as its idempotency key. The count it is held
	// at is the ladder's end, so a forced attempt is one past the ladder rather than a
	// resumption of it.
	ts.holdDelivery(convID, offerID, delivery.DefaultAttempts+1, "dial tcp: connection refused")
	rec = ts.request(http.MethodPost, "/v1/offers/"+offerID+"/redeliver", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("redeliver a held delivery = %d %s, want 200", rec.Code, rec.Body)
	}
	mustDecode(t, rec, &out)
	if !out.Attempted || out.Status != delivery.StatusDelivered ||
		out.Attempts != delivery.DefaultAttempts+2 || out.ConversationID != convID {
		t.Errorf("forced held: outcome = %+v, want delivered as attempt %d in %s",
			out, delivery.DefaultAttempts+2, convID)
	}
	mu.Lock()
	n = hits
	mu.Unlock()
	if n != 1 {
		t.Errorf("forced attempt sent %d requests, want 1", n)
	}
	if state := deliveryState(t, ts, convID, offerID); state.Status != delivery.StatusDelivered {
		t.Errorf("record after forced success = %+v, want delivered", state)
	}

	// A second click on a delivered answer attempts nothing further.
	rec = ts.request(http.MethodPost, "/v1/offers/"+offerID+"/redeliver", nil)
	mustDecode(t, rec, &out)
	if out.Attempted || out.Status != delivery.StatusDelivered {
		t.Errorf("second forced click on a delivered answer: %+v", out)
	}
	mu.Lock()
	n = hits
	mu.Unlock()
	if n != 1 {
		t.Errorf("the source saw %d requests after a double click on delivered, want 1", n)
	}

	// Held again, and the source is still down: 200 with the outcome reported —
	// still held, one more counted attempt, the reason fresh — and no warning
	// swallowed: the failed forced attempt is on the server's log.
	ts.holdDelivery(convID, offerID, delivery.DefaultAttempts+2, "dial tcp: connection refused")
	broken := newLiveSource(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	})
	reply = ts.mustSourceEvent(token, choiceBodyWithDelivery("b4b7", broken.URL))
	offerB := reply.OfferID
	convB := reply.ConversationID
	ts.mustAnswer(convB, offerB, "merge")
	ts.holdDelivery(convB, offerB, delivery.DefaultAttempts+1, "gateway refused")
	ts.Warns.reset()

	rec = ts.request(http.MethodPost, "/v1/offers/"+offerB+"/redeliver", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("forced attempt that fails = %d %s, want 200 with the outcome", rec.Code, rec.Body)
	}
	mustDecode(t, rec, &out)
	if !out.Attempted || out.Status != delivery.StatusHeld ||
		out.Attempts != delivery.DefaultAttempts+2 || out.LastError == "" {
		t.Errorf("failed forced attempt: %+v, want held as attempt %d with a reason",
			out, delivery.DefaultAttempts+2)
	}
	if !strings.Contains(ts.Warns.joined(), "redelivery of offer "+offerB) {
		t.Errorf("the failed forced attempt left no log line: %q", ts.Warns.joined())
	}
}

// Two clicks at once: while one forced attempt is in flight, the second click
// gets the 409 that says so, and the source sees the answer once.
func TestRedeliverWhileAnotherAttemptRuns(t *testing.T) {
	ts := newTestServer(t)
	release := make(chan struct{})
	arrived := make(chan struct{}, 1)
	srv := newLiveSource(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case arrived <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	token := ts.mint("orc.ai")
	reply := ts.mustSourceEvent(token, choiceBodyWithDelivery("b3b6", srv.URL))
	offerID := reply.OfferID
	convID := reply.ConversationID
	ts.mustAnswer(convID, offerID, "merge")
	ts.holdDelivery(convID, offerID, delivery.DefaultAttempts+1, "dial tcp: connection refused")

	base := ts.live()
	// The click this test replays is the page's, so it carries the page's
	// X-Requested-With: single-user-login-e5a40d7f made redeliver one of the
	// state-changing calls that answer only with that header.
	redeliver := func() (*http.Response, error) {
		req, err := http.NewRequest(http.MethodPost, base.URL+"/v1/offers/"+offerID+"/redeliver", nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("X-Requested-With", "fetch")
		return http.DefaultClient.Do(req)
	}

	first := make(chan int, 1)
	go func() {
		resp, err := redeliver()
		if err != nil {
			t.Errorf("first redeliver: %v", err)
			first <- 0
			return
		}
		resp.Body.Close()
		first <- resp.StatusCode
	}()
	<-arrived // the first attempt is in flight with the source

	second, err := redeliver()
	if err != nil {
		t.Fatalf("second redeliver: %v", err)
	}
	defer second.Body.Close()
	if second.StatusCode != http.StatusConflict {
		t.Errorf("second click during the first = %d, want 409", second.StatusCode)
	}
	var body map[string]string
	json.NewDecoder(second.Body).Decode(&body)
	if !strings.Contains(body["error"], "already running") {
		t.Errorf("409 body %v does not say an attempt is already running", body)
	}

	close(release)
	if code := <-first; code != http.StatusOK {
		t.Errorf("first attempt ended %d, want 200", code)
	}
	if state := deliveryState(t, ts, convID, offerID); state.Status != delivery.StatusDelivered {
		t.Errorf("record = %+v, want delivered after the first attempt completed", state)
	}
}

// Without a notifier wired, the endpoint refuses rather than pretending: there
// is no delivery loop to force, and "200, nothing happened" would be a lie.
func TestRedeliverWithoutANotifier(t *testing.T) {
	ts := newTestServer(t)
	token := ts.mint("orc.ai")
	reply := ts.mustSourceEvent(token, choiceBodyWithDelivery("b3b6", closedPort(t)))
	ts.mustAnswer(reply.ConversationID, reply.OfferID, "merge")
	ts.holdDelivery(reply.ConversationID, reply.OfferID, 3, "dial tcp: connection refused")

	ts.Server.Deliver = nil
	rec := ts.request(http.MethodPost, "/v1/offers/"+reply.OfferID+"/redeliver", nil)
	assertError(t, rec, http.StatusServiceUnavailable, "no delivery notifier")
}
