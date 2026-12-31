// The two halves of a notification, met in one test.
//
// internal/push marshals a payload of four fields; web/sw.js reads four
// fields and turns them into one notification and one click target. Each
// side is pinned by its own tests — the sender's bytes by RFC 8291's own
// worked example, the worker's source by the shape checks in web_test.go —
// and nothing between them notices if the worker reaches for
// offer.offerId while the server writes "offer_id". That is not a typo
// either side would ever see: the push service answers 201 to a payload
// nobody reads, and a tag that silently stops matching the offer id means
// the same question stacks a second notification instead of replacing its
// first.
//
// So this runs the shipped web/sw.js — the embedded file, unmodified, under
// Node — with a mock service-worker global, feeds it the JSON that
// internal/push's own Payload type marshals, and asks what the worker made
// of it: one notification with the title, body, tag and click data the offer
// carries, and the click landing on the conversation that asked.
//
// What is mocked is the browser's own half, and only that: the registration
// that shows a notification, the windows a click can focus, and the event
// objects the browser would hand the listeners. A notification is not
// displayed here, and no push service is involved — see the README's "The
// smoke, recorded honestly" for the pass on a device that covers those.
// Node is a development check, not a dependency: without it this skips.

package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"orc.man/internal/push"
)

// swHarness loads the shipped worker source into a mock worker global and
// drives its two push listeners. The payload arrives as argv, so what the
// worker parses is exactly the bytes the Go side produced.
const swHarness = `
const fs = require("node:fs");
const [swPath, payloadJSON] = process.argv.slice(2);
const src = fs.readFileSync(swPath, "utf8");

// worker returns a fresh service-worker global with the given windows open,
// plus the record of everything the worker asked it to do.
function worker(windows) {
  const listeners = {};
  const log = {notifications: [], focuses: [], navigates: [], opens: []};
  const self = {
    location: new URL("http://localhost:8090/sw.js"),
    skipWaiting: () => {},
    clients: {
      matchAll: async () => windows.map((url) => ({
        url,
        focus: async () => { log.focuses.push(url); },
        navigate: async (to) => { log.navigates.push(to); },
      })),
      openWindow: async (url) => { log.opens.push(url); return {focused: true}; },
    },
    registration: {
      showNotification: async (title, options) => {
        log.notifications.push({title, body: options.body, tag: options.tag, data: options.data});
      },
    },
    addEventListener: (name, fn) => { listeners[name] = fn; },
  };
  new Function("self", src)(self);
  return {self, listeners, log};
}

// run drives one event through a listener and waits on what it promised.
async function run(listeners, name, event) {
  const waits = [];
  event.waitUntil = (p) => { waits.push(Promise.resolve(p)); };
  listeners[name](event);
  await Promise.all(waits);
}

(async () => {
  const payload = JSON.parse(payloadJSON);
  const conv = payload.conversation_id;

  // The push event: what the wake-up shows.
  const w = worker([]);
  await run(w.listeners, "push", {data: {text: () => payloadJSON}});

  // The click, on a window already on that conversation, on one on another,
  // and on no window at all. The notification's data is the object the push
  // listener asked for, as the browser would hand it over.
  const shown = w.log.notifications[0] || {data: {}};
  const target = new URL("/?c=" + encodeURIComponent(conv), w.self.location).href;
  const other = "http://localhost:8090/?c=other-conversation";

  const clicks = {};
  for (const [name, windows] of [["same", [target]], ["other", [other]], ["none", []]]) {
    const k = worker(windows);
    let closed = false;
    await run(k.listeners, "notificationclick", {
      notification: {data: shown.data, close: () => { closed = true; }},
    });
    clicks[name] = {
      closed,
      focuses: k.log.focuses,
      navigates: k.log.navigates,
      opens: k.log.opens,
    };
  }

  // A wake-up whose payload never arrived is still news: the fallback line,
  // not silence.
  const bare = worker([]);
  await run(bare.listeners, "push", {data: null});

  process.stdout.write(JSON.stringify({
    notifications: w.log.notifications,
    fallback: bare.log.notifications,
    clicks,
  }));
})().catch((err) => {
  process.stderr.write(String((err && err.stack) || err) + "\n");
  process.exit(1);
});
`

// pushPayload is the four fields one delivery carries, fixed here so the
// assertions can name them: what internal/push reads off a committed
// conversation for one offer, in the shape offerBody marshals.
func pushPayload() push.Payload {
	return push.Payload{
		Title:          "Deploy run 7c4e",
		Prompt:         "Merge now, or send it back with the fixture?",
		ConversationID: "m3Kp9xR2wQ",
		OfferID:        "t7Bn4dYq8c",
	}
}

func TestServiceWorkerShowsTheOfferAndOpensIt(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node on PATH: the worker's push half is run under Node, and only there")
	}

	dir := t.TempDir()
	swPath := filepath.Join(dir, "sw.js")
	if err := os.WriteFile(swPath, []byte(readSiteFile(t, "web/sw.js")), 0o600); err != nil {
		t.Fatalf("stage the shipped worker: %v", err)
	}
	harnessPath := filepath.Join(dir, "harness.cjs")
	if err := os.WriteFile(harnessPath, []byte(swHarness), 0o600); err != nil {
		t.Fatalf("stage the worker harness: %v", err)
	}

	// The payload is internal/push's own type, marshalled the way offerBody
	// marshals it: the field names under test are the ones that go on the wire.
	body, err := json.Marshal(pushPayload())
	if err != nil {
		t.Fatalf("marshal the offer payload: %v", err)
	}

	out, err := exec.Command(node, harnessPath, swPath, string(body)).CombinedOutput()
	if err != nil {
		t.Fatalf("the shipped worker failed under the mock global: %v\n%s", err, out)
	}

	var got struct {
		Notifications []struct {
			Title string          `json:"title"`
			Body  string          `json:"body"`
			Tag   string          `json:"tag"`
			Data  json.RawMessage `json:"data"`
		} `json:"notifications"`
		Fallback []struct {
			Title string `json:"title"`
			Body  string `json:"body"`
			Tag   string `json:"tag"`
		} `json:"fallback"`
		Clicks map[string]struct {
			Closed    bool     `json:"closed"`
			Focuses   []string `json:"focuses"`
			Navigates []string `json:"navigates"`
			Opens     []string `json:"opens"`
		} `json:"clicks"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("the harness answered %s: %v", out, err)
	}

	if len(got.Notifications) != 1 {
		t.Fatalf("one wake-up showed %d notifications, want exactly one: %s",
			len(got.Notifications), out)
	}
	n := got.Notifications[0]
	if n.Title != "Deploy run 7c4e" || n.Body != "Merge now, or send it back with the fixture?" {
		t.Errorf("the notification is %q / %q, want the offer's title and its prompt", n.Title, n.Body)
	}
	// The tag is the offer id: it is what makes a redelivery replace this
	// notification rather than stack a second one beside it.
	if n.Tag != "t7Bn4dYq8c" {
		t.Errorf("the notification's tag is %q, want the offer id it was sent with", n.Tag)
	}
	var data struct {
		ConversationID string `json:"conversationID"`
	}
	if err := json.Unmarshal(n.Data, &data); err != nil {
		t.Fatalf("the notification carries no data object the click could read: %s (%v)", n.Data, err)
	}
	if data.ConversationID != "m3Kp9xR2wQ" {
		t.Errorf("the notification's data holds conversation %q, want the one the payload named",
			data.ConversationID)
	}

	// The three click cases: focus the window already there, take another one
	// there, open one when there is none. And in all three the notification
	// closes, because a tapped notification that stays in the tray is a
	// second way to answer something already answered.
	same, ok := got.Clicks["same"]
	if !ok || len(same.Focuses) != 1 || len(same.Navigates) != 0 || len(same.Opens) != 0 {
		t.Errorf("a click with a window already on the conversation did %+v, want one focus and nothing else", same)
	}
	if ok && !same.Closed {
		t.Error("the click on a matching window left the notification open")
	}
	other, ok := got.Clicks["other"]
	if !ok || len(other.Navigates) != 1 || other.Navigates[0] != "/?c=m3Kp9xR2wQ" {
		t.Errorf("a click with a window on another conversation navigated %+v, want it taken to /?c=m3Kp9xR2wQ", other)
	}
	if ok && (len(other.Focuses) != 1 || len(other.Opens) != 0) {
		t.Errorf("a click on another window did focuses %+v opens %+v, want the one window focused and no new one",
			other.Focuses, other.Opens)
	}
	if ok && !other.Closed {
		t.Error("the click that navigated a window left the notification open")
	}
	none, ok := got.Clicks["none"]
	if !ok || len(none.Opens) != 1 || none.Opens[0] != "/?c=m3Kp9xR2wQ" {
		t.Errorf("a click with no window open did %+v, want one window opened on /?c=m3Kp9xR2wQ", none)
	}
	if ok && (len(none.Focuses) != 0 || len(none.Navigates) != 0) {
		t.Errorf("a click with no window still touched one: %+v", none)
	}
	if ok && !none.Closed {
		t.Error("the click that opened a window left the notification open")
	}

	// The fallback: a wake-up with nothing readable in it says something
	// rather than nothing, and still tags itself so two such cannot stack.
	if len(got.Fallback) != 1 || got.Fallback[0].Title == "" || got.Fallback[0].Body == "" ||
		got.Fallback[0].Tag == "" {
		t.Errorf("a push with no payload showed %+v, want one filled-in fallback notification",
			got.Fallback)
	}
}

// A timer payload through the same shipped worker: the notification says
// timer-up in the body, tags itself with the timer id — two firings of one
// timer must stack into one notification, exactly as one offer's redelivery
// does — and the click opens the conversation whose timer rang. The offer's
// tag, tested above, is untouched by the `|| timer_id` this adds.
func TestServiceWorkerTagsATimerNotificationByItsTimer(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node on PATH: the worker's push half is run under Node, and only there")
	}

	dir := t.TempDir()
	swPath := filepath.Join(dir, "sw.js")
	if err := os.WriteFile(swPath, []byte(readSiteFile(t, "web/sw.js")), 0o600); err != nil {
		t.Fatalf("stage the shipped worker: %v", err)
	}
	harnessPath := filepath.Join(dir, "harness.cjs")
	if err := os.WriteFile(harnessPath, []byte(swHarness), 0o600); err != nil {
		t.Fatalf("stage the worker harness: %v", err)
	}

	body, err := json.Marshal(push.TimerPayload{
		Kind:           push.KindTimer,
		Title:          "Kitchen 7c4e",
		Prompt:         `timer-up: "kettle"`,
		ConversationID: "k7Xd2mB4qR",
		TimerID:        "p9Wz3hL6tN",
	})
	if err != nil {
		t.Fatalf("marshal the timer payload: %v", err)
	}

	out, err := exec.Command(node, harnessPath, swPath, string(body)).CombinedOutput()
	if err != nil {
		t.Fatalf("the shipped worker failed on a timer payload: %v\n%s", err, out)
	}

	var got struct {
		Notifications []struct {
			Title string `json:"title"`
			Body  string `json:"body"`
			Tag   string `json:"tag"`
		} `json:"notifications"`
		Clicks map[string]struct {
			Opens []string `json:"opens"`
		} `json:"clicks"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("the harness answered %s: %v", out, err)
	}
	if len(got.Notifications) != 1 {
		t.Fatalf("one timer wake-up showed %d notifications: %s", len(got.Notifications), out)
	}
	n := got.Notifications[0]
	if n.Body != `timer-up: "kettle"` || n.Title != "Kitchen 7c4e" {
		t.Errorf("the timer notification is %q / %q, want the conversation title and the fired line",
			n.Title, n.Body)
	}
	if n.Tag != "p9Wz3hL6tN" {
		t.Errorf("the tag is %q, want the timer id: two views of one ringing timer are one notification", n.Tag)
	}
	if none, ok := got.Clicks["none"]; !ok || len(none.Opens) != 1 || none.Opens[0] != "/?c=k7Xd2mB4qR" {
		t.Errorf("a click on the timer notification did %+v, want a window on the conversation that rang",
			got.Clicks["none"])
	}
}

// An approval ask's payload through the same shipped worker: the body names
// the tool the decision is owed for, the tag is the ask's own id — two views
// or retries of one waiting ask are one notification, and an ask never
// replaces the offer or timer notification beside it, because the three ids
// are minted apart — and the click opens the conversation that is waiting.
// The offer's tag and the timer's, tested above, are untouched by the
// `|| ask_id` this adds.
func TestServiceWorkerTagsAnAskNotificationByItsAsk(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node on PATH: the worker's push half is run under Node, and only there")
	}

	dir := t.TempDir()
	swPath := filepath.Join(dir, "sw.js")
	if err := os.WriteFile(swPath, []byte(readSiteFile(t, "web/sw.js")), 0o600); err != nil {
		t.Fatalf("stage the shipped worker: %v", err)
	}
	harnessPath := filepath.Join(dir, "harness.cjs")
	if err := os.WriteFile(harnessPath, []byte(swHarness), 0o600); err != nil {
		t.Fatalf("stage the worker harness: %v", err)
	}

	body, err := json.Marshal(push.AskPayload{
		Kind:           push.KindAsk,
		Title:          "warm cedar lamp",
		Prompt:         "`task_new` is waiting for your decision.",
		ConversationID: "q4Vn8sZ2mK",
		AskID:          "d8Rc5jT3wP",
		Tool:           "task_new",
	})
	if err != nil {
		t.Fatalf("marshal the ask payload: %v", err)
	}

	out, err := exec.Command(node, harnessPath, swPath, string(body)).CombinedOutput()
	if err != nil {
		t.Fatalf("the shipped worker failed on an ask payload: %v\n%s", err, out)
	}

	var got struct {
		Notifications []struct {
			Title string `json:"title"`
			Body  string `json:"body"`
			Tag   string `json:"tag"`
		} `json:"notifications"`
		Clicks map[string]struct {
			Opens []string `json:"opens"`
		} `json:"clicks"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("the harness answered %s: %v", out, err)
	}
	if len(got.Notifications) != 1 {
		t.Fatalf("one ask wake-up showed %d notifications: %s", len(got.Notifications), out)
	}
	n := got.Notifications[0]
	if n.Title != "warm cedar lamp" {
		t.Errorf("the ask notification's title is %q, want the conversation it waits in", n.Title)
	}
	if n.Body != "`task_new` is waiting for your decision." {
		t.Errorf("the ask notification's body is %q, want the line naming the tool", n.Body)
	}
	if n.Tag != "d8Rc5jT3wP" {
		t.Errorf("the tag is %q, want the ask id: one waiting ask is one notification", n.Tag)
	}
	if none, ok := got.Clicks["none"]; !ok || len(none.Opens) != 1 || none.Opens[0] != "/?c=q4Vn8sZ2mK" {
		t.Errorf("a click on the ask notification did %+v, want a window on the conversation that waits",
			got.Clicks["none"])
	}
}
