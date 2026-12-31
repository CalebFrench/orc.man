// The two halves of a notification, met in one test.
//
// internal/push marshals a payload; web/sw.js reads it and turns it into a
// notification on a shelf. Each side is pinned by its own tests — the sender's
// bytes by RFC 8291's own worked example, the worker's source by the shape
// checks in web_test.go — and nothing between them notices if the worker reaches
// for payload.offerId while the server writes "offer_id". That is not a typo
// either side would ever see: the push service answers 201 to a payload nobody
// reads, and a tag that silently stops matching a conversation's means the same
// question stacks a second notification instead of restating its first.
//
// So this runs the shipped web/sw.js — the embedded file, unmodified, under
// Node — against a mock service-worker global, and asks what the worker made of
// what it was handed. The mock's one job is to behave like a browser's
// notification shelf: one row per tag, a close that empties a row, and
// getNotifications({tag}) reporting what stands there. Without that the
// ticket's whole client-side claim — one row per conversation, restated quietly,
// closed when nothing waits, and events stacking beside it — would be a
// description of a call rather than a test of a behaviour.
//
// What is mocked is the browser's own half, and only that: the registration that
// shows a notification, the windows a click can focus, and the event objects the
// browser would hand the listeners. A notification is not displayed here, and no
// push service is involved — see the README's "The smoke, recorded honestly" for
// the pass on a device that covers those.
// Node is a development check, not a dependency: without it this skips.

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"orc.man/internal/push"
)

// swHarness loads the shipped worker source into a mock worker global and drives
// a scenario through it. A scenario is a list of steps — a push whose payload is
// the JSON the Go side marshalled, a page saying it opened a conversation, a tap
// on a notification — and the harness answers with what the worker showed, what
// is left standing on the shelf, and what the worker asked the browser for.
const swHarness = `
const fs = require("node:fs");
const [swPath, stepsJSON] = process.argv.slice(2);
const src = fs.readFileSync(swPath, "utf8");

// worker returns a fresh service-worker global with the given windows open, plus
// the record of everything the worker asked it to do.
//
// The shelf is the part with a behaviour to get right. A browser holds one
// notification per tag: showing a second with the same tag replaces the first,
// and renotify says whether the replacement makes a sound of its own. Modelled
// here as a map of tag to rows, because "one row per conversation" is exactly
// the thing under test — a mock that appended everything would let a worker that
// stacked five questions pass, and a mock that ignored tags would let one
// conversation swallow a fired timer.
function worker(windows) {
  const listeners = {};
  const log = {
    shows: [], closes: [], gets: [],
    focuses: [], navigates: [], opens: [], clientMessages: [],
  };
  const shelf = new Map();

  const self = {
    location: new URL("http://localhost:8090/sw.js"),
    skipWaiting: () => {},
    clients: {
      matchAll: async () => windows.map((url) => ({
        url,
        focus: async () => { log.focuses.push(url); },
        navigate: async (to) => { log.navigates.push(to); },
        postMessage: (message) => { log.clientMessages.push(message); },
      })),
      openWindow: async (url) => { log.opens.push(url); return {focused: true}; },
    },
    registration: {
      showNotification: async (title, options) => {
        const o = options || {};
        const tag = o.tag || "";
        // A browser holds one notification per tag: showing again under a tag
        // already standing takes the old row down first, quietly unless renotify
        // says to ring again. Recorded as "replaced" so a test can tell a
        // replacement from a first appearance — the difference the whole sound
        // rule turns on — and "rowsUnderTag" so "one row per conversation" is a
        // counted thing and not an adjective. "silent" is recorded because the
        // worker writes it beside renotify, and a row that says both "ring" and
        // "be quiet" is a row whose sound depends on which option its browser
        // happened to read first.
        const before = shelf.get(tag);
        const replaced = before !== undefined && before.size > 0;
        if (before) before.clear();
        const notification = {
          title, body: o.body, tag, data: o.data,
          renotify: o.renotify === true,
          silent: o.silent === true,
          close: async () => {
            const held = shelf.get(tag);
            if (held) held.delete(notification);
            log.closes.push(tag);
          },
        };
        if (!shelf.has(tag)) shelf.set(tag, new Set());
        shelf.get(tag).add(notification);
        log.shows.push({
          title, body: o.body, tag,
          renotify: o.renotify === true,
          silent: o.silent === true,
          replaced,
          rowsUnderTag: shelf.get(tag).size,
          data: o.data,
        });
      },
      getNotifications: async (options) => {
        const o = options || {};
        // Recorded so a test can tell a lookup by tag from a read of the whole
        // shelf: clearing one conversation's row must name that row, and
        // clearing everything looks identical in the outcome when only one
        // conversation has anything up.
        log.gets.push(Object.prototype.hasOwnProperty.call(o, "tag") ? o.tag : "(all)");
        if (Object.prototype.hasOwnProperty.call(o, "tag")) {
          return [...(shelf.get(o.tag) || [])];
        }
        const all = [];
        for (const rows of shelf.values()) all.push(...rows);
        return all;
      },
    },
    addEventListener: (name, fn) => { listeners[name] = fn; },
  };
  new Function("self", src)(self);
  return {self, listeners, log, shelf};
}

// run drives one event through a listener and waits on what it promised.
async function run(listeners, name, event) {
  const waits = [];
  event.waitUntil = (p) => { waits.push(Promise.resolve(p)); };
  if (!listeners[name]) throw new Error("the worker has no " + name + " listener");
  listeners[name](event);
  await Promise.all(waits);
}

// standing is what a person looking at the phone would count.
function standing(w) {
  const rows = [];
  for (const rowsOfType of w.shelf.values()) {
    for (const n of rowsOfType) rows.push({tag: n.tag, title: n.title, body: n.body});
  }
  rows.sort((a, b) => (a.tag < b.tag ? -1 : 1));
  return rows;
}

(async () => {
  const steps = JSON.parse(stepsJSON);
  const out = {};

  for (const [name, scenario] of Object.entries(steps)) {
    const w = worker(scenario.windows || []);
    const shown = [];
    for (const step of scenario.steps) {
      if (Object.prototype.hasOwnProperty.call(step, "push")) {
        const body = step.push === null ? null : JSON.stringify(step.push);
        await run(w.listeners, "push", {data: body === null ? null : {text: () => body}});
      } else if (Object.prototype.hasOwnProperty.call(step, "open")) {
        // The page saying this conversation is on a screen now.
        await run(w.listeners, "message", {data: {openedConversation: step.open}});
      } else if (Object.prototype.hasOwnProperty.call(step, "click")) {
        const index = step.click;
        const target = shown[index] === undefined ? w.log.shows[shown.length] : shown[index];
        await run(w.listeners, "notificationclick", {
          notification: {
            data: target ? target.data : {},
            close: () => { w.log.closes.push((target && target.tag) || ""); },
          },
        });
      } else {
        throw new Error("unknown step " + JSON.stringify(step));
      }
      shown.push(...w.log.shows.slice(shown.length));
    }
    out[name] = {
      shows: w.log.shows,
      standing: standing(w),
      gets: w.log.gets,
      closes: w.log.closes,
      focuses: w.log.focuses,
      navigates: w.log.navigates,
      opens: w.log.opens,
      clientMessages: w.log.clientMessages,
    };
  }

  process.stdout.write(JSON.stringify(out));
})().catch((err) => {
  process.stderr.write(String((err && err.stack) || err) + "\n");
  process.exit(1);
});
`

// workerRun is one scenario: the windows open when its steps run, and the steps
// themselves. A step is one of {"push": payload}, {"push": null} for a wake-up
// with nothing readable in it, {"open": conversationID} for the page opening a
// conversation, or {"click": index} for a tap on the index'th notification the
// worker showed.
type workerRun struct {
	Windows []string         `json:"windows,omitempty"`
	Steps   []map[string]any `json:"steps"`
}

// workerScenario is what one scenario left on the shelf and on the log.
type workerScenario struct {
	Shows []struct {
		Title        string          `json:"title"`
		Body         string          `json:"body"`
		Tag          string          `json:"tag"`
		Renotify     bool            `json:"renotify"`
		Silent       bool            `json:"silent"`
		Replaced     bool            `json:"replaced"`
		RowsUnderTag int             `json:"rowsUnderTag"`
		Data         json.RawMessage `json:"data"`
	} `json:"shows"`
	Standing []struct {
		Tag   string `json:"tag"`
		Title string `json:"title"`
		Body  string `json:"body"`
	} `json:"standing"`
	Gets           []string         `json:"gets"`
	Closes         []string         `json:"closes"`
	Focuses        []string         `json:"focuses"`
	Navigates      []string         `json:"navigates"`
	Opens          []string         `json:"opens"`
	ClientMessages []map[string]any `json:"clientMessages"`
}

// driveWorker runs a whole set of named scenarios through one Node process over
// the shipped worker, and hands back each scenario's result. Every scenario gets
// a fresh worker global, so nothing leaks from one to the next.
func driveWorker(t *testing.T, scenarios map[string]workerRun) map[string]workerScenario {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node on PATH: the worker's push half is run under Node, and only there")
	}

	dir := t.TempDir()
	swPath := filepath.Join(dir, "sw.js")
	if err := os.WriteFile(swPath, []byte(readSiteFile(t, "web/sw.js")), 0o600); err != nil {
		t.Fatalf("stage the shipped worker: %v", err)
	}
	steps, err := json.Marshal(scenarios)
	if err != nil {
		t.Fatalf("marshal the scenarios: %v", err)
	}
	harnessPath := filepath.Join(dir, "harness.cjs")
	if err := os.WriteFile(harnessPath, []byte(swHarness), 0o600); err != nil {
		t.Fatalf("stage the worker harness: %v", err)
	}

	out, err := exec.Command(node, harnessPath, swPath, string(steps)).CombinedOutput()
	if err != nil {
		t.Fatalf("the shipped worker failed under the mock global: %v\n%s", err, out)
	}
	var got map[string]workerScenario
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("the harness answered %s: %v", out, err)
	}
	return got
}

// question builds a question bell payload the way internal/push marshals one, so
// the field names under test are the ones that go on the wire.
func question(conversationID, title, prompt string, count int) push.QuestionPayload {
	return push.QuestionPayload{
		Kind:           push.KindQuestion,
		Title:          title,
		Prompt:         prompt,
		ConversationID: conversationID,
		Count:          count,
	}
}

func tagsStanding(got workerScenario) []string {
	var out []string
	for _, row := range got.Standing {
		out = append(out, row.Tag)
	}
	return out
}

// A conversation's first question rings, and the row is tagged by the
// conversation rather than by the question: that tag is what makes everything
// after it a restatement instead of a second notification.
func TestServiceWorkerRingsAConversationOnceAndTagsItByTheConversation(t *testing.T) {
	got := driveWorker(t, map[string]workerRun{"first": {Steps: []map[string]any{
		{"push": question("m3Kp9xR2wQ", "1 waiting in Deploy run 7c4e",
			"Merge now, or send it back with the fixture?", 1)},
	}}})["first"]

	if len(got.Shows) != 1 {
		t.Fatalf("one wake-up showed %d notifications: %+v", len(got.Shows), got.Shows)
	}
	n := got.Shows[0]
	if n.Title != "1 waiting in Deploy run 7c4e" ||
		n.Body != "Merge now, or send it back with the fixture?" {
		t.Errorf("the notification is %q / %q, want the count in the label and the oldest question in the body",
			n.Title, n.Body)
	}
	if n.Tag != "question:m3Kp9xR2wQ" {
		t.Errorf("the tag is %q, want question:<conversation_id>", n.Tag)
	}
	// The first appearance of the row is the one that makes a sound.
	if !n.Renotify {
		t.Error("the conversation's first question was shown without a bell: renotify is what makes the 0 → 1 transition audible")
	}
	if n.Silent {
		t.Error("the conversation's first question was shown with silent set: the row the person has not seen cannot be the quiet one")
	}
	if len(got.Standing) != 1 || got.Standing[0].Tag != "question:m3Kp9xR2wQ" {
		t.Errorf("the shelf holds %v, want the conversation's one row", tagsStanding(got))
	}

	// The click still opens the conversation the row stands for.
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
}

// The second question in the same conversation replaces the row and says 2. One
// notification, its label moved, no second bell — and the offer's and ask's own
// ids, which the payload still carries, never become tags that would fragment
// the conversation back into one row per question.
func TestServiceWorkerRestatesTheRowQuietlyForEveryQuestionAfterTheFirst(t *testing.T) {
	second := question("m3Kp9xR2wQ", "2 waiting in Deploy run 7c4e", "`task_new` is waiting for your decision.", 2)
	second.OfferID = "t7Bn4dYq8c"
	second.AskID = "d8Rc5jT3wP"
	second.Tool = "task_new"

	got := driveWorker(t, map[string]workerRun{"restated": {Steps: []map[string]any{
		{"push": question("m3Kp9xR2wQ", "1 waiting in Deploy run 7c4e", "Merge now?", 1)},
		{"push": second},
	}}})["restated"]

	if len(got.Shows) != 2 {
		t.Fatalf("the worker showed %d notifications for two handoffs: %+v", len(got.Shows), got.Shows)
	}
	if got.Shows[1].Renotify {
		t.Error("the second question re-rang a row that was already standing: the bell belongs to the 0 → 1 transition alone")
	}
	if !got.Shows[1].Silent {
		t.Error("the second question was shown without silent set: a restatement says quiet in one option and leaves the other to the browser")
	}
	if !got.Shows[1].Replaced {
		t.Error("the second question did not replace the row that stood: it stacked beside it, which is the shape this replaces")
	}
	if got.Shows[1].RowsUnderTag != 1 {
		t.Errorf("the shelf holds %d rows under the conversation's tag, want one",
			got.Shows[1].RowsUnderTag)
	}
	if len(got.Standing) != 1 || got.Standing[0].Title != "2 waiting in Deploy run 7c4e" {
		t.Fatalf("the shelf is %+v, want one row saying 2 waiting", got.Standing)
	}
	// Every lookup was by tag: a worker that read the whole shelf would be one
	// fired timer away from deciding a question row's fate by accident.
	for _, tag := range got.Gets {
		if tag != "question:m3Kp9xR2wQ" {
			t.Errorf("the worker looked up %q while restating a question row", tag)
		}
	}
}

// A third, fourth and fifth question leave one row. This is the ticket's title
// claim, tested as a sequence rather than as two calls.
func TestServiceWorkerHoldsOneRowHoweverManyQuestionsArrive(t *testing.T) {
	steps := []map[string]any{}
	for i := 1; i <= 5; i++ {
		steps = append(steps, map[string]any{"push": question("m3Kp9xR2wQ",
			fmt.Sprintf("%d waiting in Deploy run 7c4e", i), "Still merging?", i)})
	}
	got := driveWorker(t, map[string]workerRun{"five": {Steps: steps}})["five"]

	if len(got.Standing) != 1 {
		t.Errorf("five questions left %v, want one row", tagsStanding(got))
	}
	if !got.Shows[0].Renotify {
		t.Error("the first of the five did not ring")
	}
	for _, n := range got.Shows[1:] {
		if n.Renotify {
			t.Errorf("a replacement of a standing row re-rang: %+v", n)
		}
	}
}

// 0 is not an absence of news, it is the news: the last question was answered,
// approved, declined, expired or deleted, and the row goes away. Nothing is
// shown, and no sound is made for a question that stopped existing.
func TestServiceWorkerClosesTheRowWhenNothingWaits(t *testing.T) {
	got := driveWorker(t, map[string]workerRun{"retract": {Steps: []map[string]any{
		{"push": question("m3Kp9xR2wQ", "1 waiting in Deploy run 7c4e", "Merge now?", 1)},
		{"push": question("m3Kp9xR2wQ", "Deploy run 7c4e", "", 0)},
	}}})["retract"]

	if len(got.Shows) != 1 {
		t.Errorf("the retraction showed %d notifications, want the first question's alone: %+v",
			len(got.Shows), got.Shows)
	}
	if len(got.Standing) != 0 {
		t.Errorf("the shelf still holds %v after the last question ended", tagsStanding(got))
	}
	if len(got.Closes) == 0 {
		t.Error("nothing was closed: the row would sit on the phone naming questions that are gone")
	}
}

// Opening a conversation is the moment its bell has nothing left to say. The row
// goes, and only it: the two events that rang are separate rows with their own
// tags, and they outlive the open conversation and every question decided in it.
func TestServiceWorkerOpensAConversationByClearingThatConversationsRow(t *testing.T) {
	got := driveWorker(t, map[string]workerRun{"open": {Steps: []map[string]any{
		{"push": question("m3Kp9xR2wQ", "2 waiting in Deploy run 7c4e", "Merge now?", 2)},
		{"push": push.TimerPayload{Kind: push.KindTimer, Title: "Deploy run 7c4e",
			Prompt: `timer-up: "kettle"`, ConversationID: "m3Kp9xR2wQ", TimerID: "p9Wz3hL6tN"}},
		{"push": push.TimerPayload{Kind: push.KindReminder, Title: "Deploy run 7c4e",
			Prompt: `reminder-up: "standup" (Europe/Oslo)`, ConversationID: "m3Kp9xR2wQ", TimerID: "r2Qm8vK5xT"}},
		{"open": "m3Kp9xR2wQ"},
	}}})["open"]

	want := []string{"p9Wz3hL6tN", "r2Qm8vK5xT"}
	gotTags := tagsStanding(got)
	if len(gotTags) != len(want) || gotTags[0] != want[0] || gotTags[1] != want[1] {
		t.Errorf("after opening the conversation the shelf holds %v, want the two fired rows %v alone",
			gotTags, want)
	}
	// The clear named the conversation's row. Reading "(all)" here is the bug
	// this is about: a worker that closed everything looks identical until a
	// reminder is among the things it closed.
	sawQuestionTag := false
	for _, tag := range got.Gets {
		if tag == "(all)" {
			t.Error("the clear read the whole shelf instead of the conversation's tag")
		}
		if tag == "question:m3Kp9xR2wQ" {
			sawQuestionTag = true
		}
	}
	if !sawQuestionTag {
		t.Errorf("the worker never looked up the conversation's row: %v", got.Gets)
	}
}

// Opening the conversation does not end the questions: the next one to arrive
// there is a row's first appearance again, so it rings. Without this a person
// who opened the app would never hear about anything again until a row happened
// to be standing.
func TestServiceWorkerRingsAgainForAQuestionAfterTheConversationWasOpened(t *testing.T) {
	got := driveWorker(t, map[string]workerRun{"reopen": {Steps: []map[string]any{
		{"push": question("m3Kp9xR2wQ", "1 waiting in Deploy run 7c4e", "Merge now?", 1)},
		{"open": "m3Kp9xR2wQ"},
		{"push": question("m3Kp9xR2wQ", "1 waiting in Deploy run 7c4e", "Rebase instead?", 1)},
	}}})["reopen"]

	if len(got.Shows) != 2 {
		t.Fatalf("the worker showed %d notifications, want the second question's: %+v", len(got.Shows), got.Shows)
	}
	if !got.Shows[1].Renotify {
		t.Error("a question arriving after the row was cleared made no sound: the row is gone, so this is 0 → 1 again")
	}
	if len(got.Standing) != 1 || got.Standing[0].Body != "Rebase instead?" {
		t.Errorf("the shelf is %+v, want the new question's row", got.Standing)
	}
}

// Events are the other category and they behave the other way: two fired rows
// are two notifications, a redelivery of one of them replaces itself alone, and
// opening the conversation whose timer rang leaves both.
func TestServiceWorkerStacksEventsAndKeepsThemOutOfTheQuestionRow(t *testing.T) {
	got := driveWorker(t, map[string]workerRun{"events": {Steps: []map[string]any{
		{"push": push.TimerPayload{Kind: push.KindTimer, Title: "Kitchen 7c4e",
			Prompt: `timer-up: "kettle"`, ConversationID: "k7Xd2mB4qR", TimerID: "p9Wz3hL6tN"}},
		{"push": push.TimerPayload{Kind: push.KindReminder, Title: "Kitchen 7c4e",
			Prompt: `reminder-up: "standup" (Europe/Oslo)`, ConversationID: "k7Xd2mB4qR", TimerID: "r2Qm8vK5xT"}},
		{"push": push.TimerPayload{Kind: push.KindTimer, Title: "Kitchen 7c4e",
			Prompt: `timer-up: "kettle"`, ConversationID: "k7Xd2mB4qR", TimerID: "p9Wz3hL6tN"}},
		{"push": question("k7Xd2mB4qR", "1 waiting in Kitchen 7c4e", "Open the window?", 1)},
		{"open": "k7Xd2mB4qR"},
	}}})["events"]

	if len(got.Shows) != 4 {
		t.Fatalf("the worker showed %d notifications, want four: %+v", len(got.Shows), got.Shows)
	}
	// The kettle's second view replaced its own row rather than joining it, and
	// the reminder's arrival replaced nothing: different tags, stacking freely.
	if !got.Shows[2].Replaced || got.Shows[2].RowsUnderTag != 1 {
		t.Errorf("a redelivered timer did not replace its own row: %+v", got.Shows[2])
	}
	if got.Shows[1].Replaced {
		t.Error("a reminder fired under a tag that was already standing, so it replaced something it should not touch")
	}
	// Before the conversation was opened: two fired rows and the question row.
	if len(got.Standing) != 2 || got.Standing[0].Tag != "p9Wz3hL6tN" || got.Standing[1].Tag != "r2Qm8vK5xT" {
		t.Errorf("after opening the conversation the shelf holds %v, want both fired rows", tagsStanding(got))
	}
	// No event was ever looked up under a question tag, and no event row is one.
	for _, row := range got.Standing {
		if len(row.Tag) > 9 && row.Tag[:9] == "question:" {
			t.Errorf("an event ended up inside the conversation's question row: %+v", row)
		}
	}
}

// An unknown kind is shown under its own tag and survives an opened
// conversation. Two shapes matter: a payload whose kind the worker has never
// heard of, and one that carries a conversation and a count without ever
// claiming to be a question — a future server field must not be folded into the
// bell by resemblance, because a wrong row is worse than a plain one.
func TestServiceWorkerShowsWhatItDoesNotKnowUnderItsOwnTag(t *testing.T) {
	// A payload that looks question-shaped but does not say it is one.
	lookalike := map[string]any{
		"title":           "Something else 7c4e",
		"prompt":          "A payload from a server this worker predates.",
		"conversation_id": "m3Kp9xR2wQ",
		"count":           3,
	}
	unknown := map[string]any{
		"kind":            "siren",
		"title":           "The siren",
		"prompt":          "Whatever this is, it happened.",
		"conversation_id": "m3Kp9xR2wQ",
		"id":              "siren-1",
	}

	got := driveWorker(t, map[string]workerRun{"unknown": {Steps: []map[string]any{
		{"push": lookalike},
		{"push": unknown},
		{"open": "m3Kp9xR2wQ"},
	}}})["unknown"]

	if len(got.Shows) != 2 {
		t.Fatalf("two wake-ups showed %d notifications: %+v", len(got.Shows), got.Shows)
	}
	for _, n := range got.Shows {
		if n.Tag == "" {
			t.Error("an unrecognised payload was shown with no tag: two of them would stack into each other")
		}
		if n.Tag == "question:m3Kp9xR2wQ" {
			t.Errorf("an unrecognised payload was shown as the conversation's question row: %+v", n)
		}
	}
	if len(got.Standing) != 2 {
		t.Errorf("opening the conversation left %v, want both unrecognised rows: %+v", tagsStanding(got), got.Standing)
	}
}

// The three click cases on a question row: focus the window already there, take
// another one there, open one when there is none — and in all three the tapped
// notification closes, because one that stays in the tray is a second way to
// answer something already answered.
func TestServiceWorkerClicksStillOpenTheConversation(t *testing.T) {
	const conv = "m3Kp9xR2wQ"
	target := "http://localhost:8090/?c=" + conv
	cases := map[string]struct {
		windows []string
	}{
		"same":  {windows: []string{target}},
		"other": {windows: []string{"http://localhost:8090/?c=other-conversation"}},
		"none":  {},
	}
	for name, c := range cases {
		got := driveWorker(t, map[string]workerRun{name: {Windows: c.windows, Steps: []map[string]any{
			{"push": question(conv, "1 waiting in Deploy run 7c4e", "Merge now?", 1)},
			{"click": 0},
		}}})[name]

		if len(got.Closes) == 0 {
			t.Errorf("%s: the tap left the notification up", name)
		}
		switch name {
		case "same":
			if len(got.Focuses) != 1 || len(got.Navigates) != 0 || len(got.Opens) != 0 {
				t.Errorf("a tap with a window already on the conversation did focuses %v navigates %v opens %v, want one focus",
					got.Focuses, got.Navigates, got.Opens)
			}
		case "other":
			if len(got.Opens) != 0 {
				t.Errorf("a tap with a window open opened another: %v", got.Opens)
			}
			// The page is told, so the drawer and the refusal-to-switch-mid-turn
			// rules stay the page's own; a window that cannot be told is
			// navigated instead.
			if len(got.ClientMessages) == 0 && len(got.Navigates) != 1 {
				t.Errorf("a tap on another window neither told it (%v) nor navigated it (%v)",
					got.ClientMessages, got.Navigates)
			}
			if len(got.ClientMessages) > 0 {
				msg := got.ClientMessages[0]
				if msg["conversation"] != conv {
					t.Errorf("the window was told %v, want the conversation the row stands for", msg)
				}
			}
		case "none":
			if len(got.Opens) != 1 || got.Opens[0] != "/?c="+conv {
				t.Errorf("a tap with no window did opens %v, want one window on /?c=%s", got.Opens, conv)
			}
			if len(got.Focuses) != 0 || len(got.Navigates) != 0 {
				t.Errorf("a tap with no window still touched one: %v %v", got.Focuses, got.Navigates)
			}
		}
	}
}

// A wake-up whose payload never arrived is still news: the fallback line, not
// silence, and tagged so two such wake-ups do not stack.
func TestServiceWorkerStillSaysSomethingWithNothingToRead(t *testing.T) {
	got := driveWorker(t, map[string]workerRun{"bare": {Steps: []map[string]any{
		{"push": nil},
	}}})["bare"]

	if len(got.Shows) != 1 {
		t.Fatalf("a push with no payload showed %d notifications", len(got.Shows))
	}
	n := got.Shows[0]
	if n.Title == "" || n.Body == "" || n.Tag == "" {
		t.Errorf("a push with no payload showed %+v, want a filled-in fallback", n)
	}
	if n.Tag == "question:" {
		t.Error("the fallback landed on a conversation's question row with no conversation named")
	}
}
