// Tests for the push surface: the three endpoints, and the two moments an
// offer becomes a notification.
//
// The recording Pusher here plays the part of the push services: it records
// what the Notifier hands it, sleeps when a test wants to watch a request
// not wait for it, and answers 404, 410 or 500 when a test wants to see who
// gets pruned. Everything above it — the queue, the offer re-read, the
// pruning — is the real wiring; main.go assembles the same objects, this
// file just swaps the internet for a recorder.

package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"orc.man/internal/push"
	"orc.man/internal/store"
)

// recordPusher is the push service a test programs.
type recordPusher struct {
	mu sync.Mutex

	delay  time.Duration
	status map[string]int // endpoint -> status; absent means 201

	sent []recordedSend
}

type recordedSend struct {
	endpoint string
	payload  string
}

func (p *recordPusher) Send(_ context.Context, sub push.Subscription, payload []byte) (int, error) {
	if p.delay > 0 {
		time.Sleep(p.delay)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sent = append(p.sent, recordedSend{endpoint: sub.Endpoint, payload: string(payload)})
	if s, ok := p.status[sub.Endpoint]; ok {
		return s, nil
	}
	return http.StatusCreated, nil
}

func (p *recordPusher) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.sent)
}

func (p *recordPusher) last() recordedSend {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sent[len(p.sent)-1]
}

// withPush wires the server for push the way main wires it — VAPID pair in
// the data dir, subscriptions in the data dir, worker running — over a
// recording Pusher instead of the real sender. Returns the recorder.
func (ts *testServer) withPush() *recordPusher {
	ts.t.Helper()

	keys, err := push.LoadOrCreateKeys("", ts.Dir)
	if err != nil {
		ts.t.Fatalf("load VAPID keys: %v", err)
	}
	rec := &recordPusher{}
	notifier := push.NewNotifier(ts.Store, push.NewRegistry(ts.Dir), rec)
	notifier.Warn = ts.Warns.logf
	ts.Server.Push = notifier
	ts.Server.PushKeys = keys

	ctx, cancel := context.WithCancel(context.Background())
	ts.t.Cleanup(cancel)
	go notifier.Run(ctx)
	return rec
}

// subscribePush stores an endpoint through the endpoint itself, the way
// the page does — the notifier's fan-out only reaches subscriptions that
// are actually in the registry, so a notification test that forgot to
// subscribe is a test of silence.
func (ts *testServer) subscribePush(endpoint string) {
	ts.t.Helper()
	rec := ts.request(http.MethodPost, "/v1/push/subscribe",
		map[string]any{"endpoint": endpoint, "keys": map[string]string{"p256dh": "pk", "auth": "au"}})
	if rec.Code != http.StatusCreated {
		ts.t.Fatalf("subscribe %s = %d %s, want 201", endpoint, rec.Code, rec.Body)
	}
}

func waitPushes(t *testing.T, p *recordPusher, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if p.count() >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%d pushes still have not arrived (have %d)", want, p.count())
}

// GET /v1/push/public_key answers with the applicationServerKey — and with
// 503 on a server that has no keys, exactly as the delivery endpoints do
// with no notifier: the shape of the API is the same whether or not this
// deployment does push.
func TestPushPublicKey(t *testing.T) {
	ts := newTestServer(t)

	rec := ts.request(http.MethodGet, "/v1/push/public_key", nil)
	assertError(t, rec, http.StatusServiceUnavailable, "no VAPID keys")

	ts.withPush()
	rec2 := ts.request(http.MethodGet, "/v1/push/public_key", nil)
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET public_key = %d %s, want 200", rec2.Code, rec2.Body)
	}
	var body struct {
		PublicKey string `json:"public_key"`
	}
	mustDecode(t, rec2, &body)
	if body.PublicKey != ts.Server.PushKeys.Public {
		t.Errorf("public_key = %q, want the server's pair %q", body.PublicKey, ts.Server.PushKeys.Public)
	}
	raw, err := base64.RawURLEncoding.DecodeString(body.PublicKey)
	if err != nil || len(raw) != 65 || raw[0] != 4 {
		t.Errorf("public_key is not a base64url uncompressed P-256 point (len %d, err %v)", len(raw), err)
	}
}

// The subscribe endpoint is the one door through which the server is told
// a URL to POST signed messages to; the 400s it hands out are the ticket's
// rules, and each one names itself.
func TestPushSubscribeValidatesTheEndpoint(t *testing.T) {
	ts := newTestServer(t)
	ts.withPush()

	cases := []struct {
		name string
		body any
		want string // must appear in the error message
	}{
		{"no endpoint", map[string]any{"keys": map[string]string{"p256dh": "pk", "auth": "au"}}, "endpoint"},
		{"cleartext endpoint", map[string]any{
			"endpoint": "http://push.example/x", "keys": map[string]string{"p256dh": "pk", "auth": "au"}}, "https"},
		{"schemeless endpoint", map[string]any{
			"endpoint": "//push.example/x", "keys": map[string]string{"p256dh": "pk", "auth": "au"}}, "https"},
		{"not a URL", map[string]any{
			"endpoint": "push.example/x not a url", "keys": map[string]string{"p256dh": "pk", "auth": "au"}}, "URL"},
		{"oversized endpoint", map[string]any{
			"endpoint": "https://push.example/" + strings.Repeat("a", 2<<10),
			"keys":     map[string]string{"p256dh": "pk", "auth": "au"}}, "2 KiB"},
		{"no p256dh", map[string]any{"endpoint": "https://push.example/x", "keys": map[string]string{"auth": "au"}}, "p256dh"},
		{"no auth", map[string]any{"endpoint": "https://push.example/x", "keys": map[string]string{"p256dh": "pk"}}, "auth"},
		{"no keys at all", map[string]any{"endpoint": "https://push.example/x"}, "p256dh"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := ts.request(http.MethodPost, "/v1/push/subscribe", c.body)
			assertError(t, rec, http.StatusBadRequest, c.want)
		})
	}

	// A body past the envelope limit is 413, not a 400 about JSON.
	huge := `{"endpoint":"https://push.example/` + strings.Repeat("a", 20<<10) + `","keys":{"p256dh":"pk","auth":"au"}}`
	rec := ts.request(http.MethodPost, "/v1/push/subscribe", huge)
	assertError(t, rec, http.StatusRequestEntityTooLarge, "16 KiB")
}

// The subscription round-trip: a browser's PushSubscription.toJSON() shape
// is stored (expirationTime accepted and discarded, since it is what every
// browser sends and the server acts on 404/410 instead), and the same
// endpoint re-subscribed with new keys replaces rather than stacks — the
// reload case, which must not grow a second row with the old keys dead
// behind it.
func TestPushSubscribeStoresDedupesByEndpoint(t *testing.T) {
	ts := newTestServer(t)
	ts.withPush()

	body := func(p256dh string, extra map[string]any) map[string]any {
		m := map[string]any{
			"endpoint": "https://push.example/fm/abc",
			"keys":     map[string]string{"p256dh": p256dh, "auth": "authsecret"},
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}

	rec := ts.request(http.MethodPost, "/v1/push/subscribe", body("pk-first", map[string]any{"expirationTime": 1780000000}))
	if rec.Code != http.StatusCreated {
		t.Fatalf("subscribe = %d %s, want 201", rec.Code, rec.Body)
	}
	var out struct {
		Endpoint string `json:"endpoint"`
		Stored   bool   `json:"stored"`
	}
	mustDecode(t, rec, &out)
	if out.Endpoint != "https://push.example/fm/abc" || !out.Stored {
		t.Errorf("reply = %+v, want the endpoint and stored=true", out)
	}
	if keys := keysOf(t, rec); len(keys) != 2 {
		t.Errorf("reply keys = %v, want endpoint and stored: the key material stays out", keys)
	}

	if got := ts.request(http.MethodPost, "/v1/push/subscribe", body("pk-second", nil)); got.Code != http.StatusCreated {
		t.Fatalf("re-subscribe = %d %s, want 201", got.Code, got.Body)
	}
	list := ts.Server.Push.Subs.List()
	if len(list) != 1 {
		t.Fatalf("%d subscriptions stored, want 1: a reload renews, it does not multiply", len(list))
	}
	if list[0].Keys.P256dh != "pk-second" {
		t.Errorf("stored p256dh = %q, want the fresher one", list[0].Keys.P256dh)
	}

	// And it reached the data dir, so the next start still knows this phone.
	if push.NewRegistry(ts.Dir).Count() != 1 {
		t.Error("the subscription did not reach push_subscriptions.json")
	}
}

// DELETE forgets by endpoint; forgetting one the server never heard of is a
// success with stored=false, because the caller's intent — this endpoint
// gets nothing further — is satisfied either way.
func TestPushUnsubscribe(t *testing.T) {
	ts := newTestServer(t)
	ts.withPush()

	body := map[string]any{"endpoint": "https://push.example/fm/abc"}
	if rec := ts.request(http.MethodPost, "/v1/push/subscribe",
		map[string]any{"endpoint": body["endpoint"], "keys": map[string]string{"p256dh": "pk", "auth": "au"}}); rec.Code != http.StatusCreated {
		t.Fatalf("subscribe = %d %s, want 201", rec.Code, rec.Body)
	}

	rec := ts.request(http.MethodDelete, "/v1/push/subscribe", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("unsubscribe = %d %s, want 200", rec.Code, rec.Body)
	}
	var out struct {
		Endpoint string `json:"endpoint"`
		Stored   bool   `json:"stored"`
	}
	mustDecode(t, rec, &out)
	if !out.Stored {
		t.Error("stored = false on removing a subscription that was there")
	}
	if ts.Server.Push.Subs.Count() != 0 || push.NewRegistry(ts.Dir).Count() != 0 {
		t.Error("the removal did not reach memory or the file")
	}

	// The second removal: nothing to remove, and still a success — with
	// stored saying so.
	rec = ts.request(http.MethodDelete, "/v1/push/subscribe", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("a second unsubscribe = %d, want 200: the caller wants a gone state, not an error", rec.Code)
	}
	mustDecode(t, rec, &out)
	if out.Stored {
		t.Error("stored = true for an endpoint this server had already forgotten")
	}
	if rec := ts.request(http.MethodDelete, "/v1/push/subscribe", map[string]any{}); rec.Code != http.StatusBadRequest {
		t.Errorf("unsubscribe without an endpoint = %d, want 400", rec.Code)
	}
}

// The two subscription writes change state, so they demand the fetch
// header every other state-changing route does; the key read does not, and
// a curl of the public key stays possible for a human.
func TestPushWritesRequireTheFetchHeader(t *testing.T) {
	ts := newTestServer(t)
	ts.withPush()

	post := httptest.NewRequest(http.MethodPost, "/v1/push/subscribe", strings.NewReader(
		`{"endpoint":"https://push.example/x","keys":{"p256dh":"pk","auth":"au"}}`))
	rec := httptest.NewRecorder()
	ts.handler.ServeHTTP(rec, post)
	assertError(t, rec, http.StatusForbidden, "X-Requested-With")

	del := httptest.NewRequest(http.MethodDelete, "/v1/push/subscribe", strings.NewReader(`{"endpoint":"https://push.example/x"}`))
	rec = httptest.NewRecorder()
	ts.handler.ServeHTTP(rec, del)
	assertError(t, rec, http.StatusForbidden, "X-Requested-With")

	if ts.Server.Push.Subs.Count() != 0 {
		t.Error("a refused subscribe still stored a subscription")
	}
}

// The model's ask_user offer notifies exactly once — and answering it
// notifies nothing: the answer closes a question, it does not ask one.
func TestModelOfferNotifiesOnceAndAnswerStaysQuiet(t *testing.T) {
	ts := newTestServer(t)
	rec := ts.withPush()
	ts.subscribePush("https://push.example/fm/one")

	convID, offerID, options := ts.offeredConversation()

	waitPushes(t, rec, 1)
	time.Sleep(50 * time.Millisecond)
	if got := rec.count(); got != 1 {
		t.Fatalf("%d pushes for one ask_user offer, want exactly 1", got)
	}

	var payload map[string]string
	if err := json.Unmarshal([]byte(rec.last().payload), &payload); err != nil {
		t.Fatalf("the pushed payload is not JSON: %v", err)
	}
	if payload["offer_id"] != offerID || payload["conversation_id"] != convID {
		t.Errorf("payload ids = %q/%q, want %q/%q",
			payload["conversation_id"], payload["offer_id"], convID, offerID)
	}
	if payload["prompt"] != "Which one should I delete?" {
		t.Errorf("payload prompt = %q, want the offer's committed prompt", payload["prompt"])
	}
	if payload["title"] == "" {
		t.Error("payload carries no title for the notification")
	}

	// Answer: the conversation keeps moving, no notification.
	ans := ts.answer(convID, map[string]string{"offer_id": offerID, "option_id": options[0].ID})
	if ans.Code != http.StatusCreated {
		t.Fatalf("answer = %d %s, want 201", ans.Code, ans.Body)
	}
	time.Sleep(100 * time.Millisecond)
	if got := rec.count(); got != 1 {
		t.Errorf("%d pushes after answering an offer, want the offer's single one", got)
	}
}

// A streamed offer notifies once too: the offer lands in appendTurn whether
// it arrived whole or event by event, and both paths are the same line of
// notification code — the test says the stream actually takes it.
func TestStreamedOfferNotifiesOnce(t *testing.T) {
	ts := newTestServer(t)
	rec := ts.withPush()
	ts.subscribePush("https://push.example/fm/one")

	ts.Upstream.StreamScript = &streamScript{
		Deltas:   []string{"Let me ", "think — "},
		ToolName: "ask_user",
		ToolArgs: `{"prompt":"Restart the worker now?","options":[{"name":"yes"},{"name":"no"}]}`,
	}
	conv := open(t, ts)
	live := ts.live()
	resp, br, cancel := streamPost(t, ts, live, conv.ID, "restart it?")
	defer cancel()
	defer resp.Body.Close()

	// Read to the terminal line — the one carrying the stored offer.
	// The notification fires before that line is written, so its absence
	// by the end of the stream is a missing push, not a slow one.
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("the stream ended before its terminal line: %v (last %q)", err, line)
		}
		var out messageReply
		if json.Unmarshal([]byte(line), &out) == nil && (out.Offer != nil || out.Entry != nil) {
			if out.Offer == nil {
				t.Fatalf("the streamed turn ended in an entry, want an offer")
			}
			break
		}
	}

	// The streamed turn's offer is in the log; one push follows it.
	waitPushes(t, rec, 1)
	time.Sleep(100 * time.Millisecond)
	if got := rec.count(); got != 1 {
		t.Fatalf("%d pushes for one streamed offer, want exactly 1", got)
	}
	var payload map[string]string
	if err := json.Unmarshal([]byte(rec.last().payload), &payload); err != nil {
		t.Fatalf("payload: %v", err)
	}
	if payload["prompt"] != "Restart the worker now?" {
		t.Errorf("payload prompt = %q, want the streamed offer's prompt", payload["prompt"])
	}
}

// The source's choice event notifies once per offer: the first post does,
// the retry of it does not (the offer is the same offer), an outcome closes
// something rather than asking anything, and a reply: true event is traffic
// inside a live model conversation whose notification — if any — belongs to
// the ask_user offer the turn ends in, not to the event.
func TestSourceChoiceEventNotifiesOncePerOffer(t *testing.T) {
	ts := newTestServer(t)
	rec := ts.withPush()
	ts.subscribePush("https://push.example/fm/one")
	token := ts.mint("orc.ai")

	first := ts.mustSourceEvent(token, choiceBody("ev-1"))
	waitPushes(t, rec, 1)
	if got := rec.last(); !strings.Contains(got.payload, first.OfferID) {
		t.Errorf("the push names %q, want offer %q", got.payload, first.OfferID)
	}

	// The same event_id again: the response is the same, no second offer,
	// no second notification.
	again := ts.mustSourceEvent(token, choiceBody("ev-1"))
	if again.OfferID != first.OfferID {
		t.Fatalf("the replay produced a different offer %q vs %q", again.OfferID, first.OfferID)
	}
	time.Sleep(100 * time.Millisecond)
	if got := rec.count(); got != 1 {
		t.Fatalf("%d pushes for one choice event posted twice, want 1", got)
	}

	// A person answers the offer: an answer closes a question and must
	// not ping; then the source reports the outcome, which closes it
	// again in the log — also silent.
	ts.mustAnswer(first.ConversationID, first.OfferID, "merge")
	time.Sleep(50 * time.Millisecond)
	if got := rec.count(); got != 1 {
		t.Errorf("%d pushes after answering a source offer, want the one it arrived with", got)
	}
	ts.mustSourceEvent(token, outcomeBody("ev-2", first.OfferID))
	time.Sleep(100 * time.Millisecond)
	if got := rec.count(); got != 1 {
		t.Errorf("%d pushes after an outcome, want the choice event's single one", got)
	}

	// A reply: true event — a source handing the model something to chew
	// on. The model's answer here is plain text (no ask_user), so nothing
	// should notify.
	ts.Upstream.Reply = func(fakeUpstreamRequest) (int, string) {
		return http.StatusOK, completionBody("Noted.", "stop", testPromptTokens)
	}
	// The choice half of a reply: true event is an offer, but it is traffic
	// inside a live model conversation — the ticket's exclusion, so no ping
	// here whatever the turn does next.
	body := choiceBody("ev-3")
	body["reply"] = true
	ts.mustSourceEvent(token, body)
	time.Sleep(150 * time.Millisecond)
	if got := rec.count(); got != 1 {
		t.Errorf("%d pushes after a reply: true event, want none new", got)
	}
}

// The request that creates an offer is timed against a push service that
// takes a quarter second to answer. If the response comes back in a tenth,
// the request never waited for the push — which is what "asynchronous"
// promises in the ticket's terms.
func TestOfferRequestDoesNotWaitForPushDelivery(t *testing.T) {
	ts := newTestServer(t)
	rec := ts.withPush()
	rec.delay = 250 * time.Millisecond

	ts.subscribePush("https://push.example/slow")
	start := time.Now()
	_, _, _ = ts.offeredConversation()
	elapsed := time.Since(start)

	if elapsed > 150*time.Millisecond {
		t.Errorf("creating an offer took %s against a 250ms push service: the request waited for the push", elapsed)
	}
	waitPushes(t, rec, 1)
}

// A phone whose app is closed learns of a new ask exactly one bell later:
// one notification for the one ask it is, naming the conversation it waits
// in and the tool it waits on. A bell means "a decision is now owed" — so
// the moment the gate records a new ask is its one and only ringing.
func TestPendingAskRingsOneBellNamingConversationAndTool(t *testing.T) {
	ts := newTestServer(t)
	ts.withTickets("task_comment")
	ts.withGate(time.Minute)
	rec := ts.withPush()
	ts.subscribePush("https://push.example/fm/ask")

	conv := ts.mustCreate(nil)
	arguments := `{"project":"orc.man","ticket":"7c4eacc0","body":"nice work"}`
	ts.gateTurn(t, conv.ID, "task_comment", arguments)

	waitPushes(t, rec, 1)
	time.Sleep(100 * time.Millisecond)
	if got := rec.count(); got != 1 {
		t.Fatalf("%d bells for one recorded ask, want exactly 1", got)
	}
	var payload map[string]string
	if err := json.Unmarshal([]byte(rec.last().payload), &payload); err != nil {
		t.Fatalf("the ask's payload is not JSON: %v", err)
	}
	as := ts.meta(conv.ID).PendingActions
	if len(as) != 1 {
		t.Fatalf("pending actions = %+v, want the one ask", as)
	}
	askID := as[0].ID
	if payload["kind"] != "ask" {
		t.Errorf("payload kind = %q, want ask: a phone tells the three bells apart on this field", payload["kind"])
	}
	if payload["conversation_id"] != conv.ID || payload["ask_id"] != askID {
		t.Errorf("payload ids = %q/%q, want conversation %s and ask %s",
			payload["conversation_id"], payload["ask_id"], conv.ID, askID)
	}
	if payload["tool"] != "task_comment" {
		t.Errorf("payload tool = %q, want the tool the ask waits on", payload["tool"])
	}
	if payload["title"] != conv.Title {
		t.Errorf("payload title = %q, want the conversation's %q", payload["title"], conv.Title)
	}
	if !strings.Contains(payload["prompt"], "task_comment") || !strings.Contains(payload["prompt"], "waiting") {
		t.Errorf("payload prompt = %q, want a line naming the tool and the waiting", payload["prompt"])
	}

	// The same call attempted again while its ask waits reuses that ask —
	// which already had its bell. A phone does not buzz afresh every time
	// the model nudges the same stopped call.
	ts.gateTurn(t, conv.ID, "task_comment", arguments)
	time.Sleep(150 * time.Millisecond)
	if got := rec.count(); got != 1 {
		t.Errorf("%d bells after the waiting ask was reused, want the one it began with", got)
	}

	// Allowing it runs the stored call and closes the ask: an ending asks
	// nothing, and the phone says nothing.
	dec := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/pending/"+askID+"/decision",
		map[string]string{"decision": "approve"})
	if dec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s, want 200", dec.Code, dec.Body)
	}
	time.Sleep(150 * time.Millisecond)
	if got := rec.count(); got != 1 {
		t.Errorf("%d bells after an approval, want the ask's single one", got)
	}
}

// The other endings stay quiet too — decline, a decision found expired, the
// sweep's stale line — and a genuinely new ask does ring again: the bell is
// per ask, not per tool, and not per conversation. This is the "no bell on
// decline, expiry, or a decision made in another tab" of the ticket; every
// decision route lands in this server whichever tab clicked it, and none of
// them asks anything of a phone.
func TestEndingAnAskRingsNothingAndANewAskRings(t *testing.T) {
	ts := newTestServer(t)
	ts.withTickets("task_comment")
	gate := ts.withGate(time.Minute)
	rec := ts.withPush()
	ts.subscribePush("https://push.example/fm/ask")

	conv := ts.mustCreate(nil)
	arguments := `{"project":"orc.man","ticket":"7c4eacc0","body":"nice work"}`
	ts.gateTurn(t, conv.ID, "task_comment", arguments)
	waitPushes(t, rec, 1)
	askID := ts.meta(conv.ID).PendingActions[0].ID

	decl := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/pending/"+askID+"/decision",
		map[string]string{"decision": "decline"})
	if decl.Code != http.StatusOK {
		t.Fatalf("decline = %d %s, want 200", decl.Code, decl.Body)
	}
	time.Sleep(150 * time.Millisecond)
	if got := rec.count(); got != 1 {
		t.Errorf("%d bells after a decline, want the declined ask's single one", got)
	}

	// A fresh call after the decline is a fresh ask — a new decision owed is
	// a new bell, and a bell that only rang once per conversation's lifetime
	// would leave the person never hearing about the second decision.
	ts.gateTurn(t, conv.ID, "task_comment", arguments)
	waitPushes(t, rec, 2)
	if got := rec.last(); !strings.Contains(got.payload, `"ask"`) {
		t.Errorf("the second bell is %q, want another ask payload", got.payload)
	}

	// Past the deadline, the decision path finds the ask stale: 410, the
	// stale line in the conversation — and silence on the phone. A bell for
	// a question that can no longer be answered rings for nobody.
	askID = ts.meta(conv.ID).PendingActions[0].ID
	gate.Now = func() time.Time { return time.Now().Add(time.Hour) }
	exp := ts.request(http.MethodPost, "/v1/conversations/"+conv.ID+"/pending/"+askID+"/decision",
		map[string]string{"decision": "approve"})
	if exp.Code != http.StatusGone {
		t.Fatalf("approving an expired ask = %d %s, want 410", exp.Code, exp.Body)
	}
	// And the sweep, which is the expiry nobody clicked for, speaks the same
	// way: a transcript line, no bell.
	ts.Server.AnnounceExpired(conv.ID, store.PendingAction{
		ID: askID, Tool: "task_comment", Conversation: conv.ID,
	})
	time.Sleep(150 * time.Millisecond)
	if got := rec.count(); got != 2 {
		t.Errorf("%d bells after an expiry, want the two asks' and nothing for their endings", got)
	}
}
