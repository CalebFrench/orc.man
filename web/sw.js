// The service worker of the installed shell: pass-through on fetch, the push
// listeners the question bell and the events need, the message that clears a
// conversation's bell when the conversation is opened, and the click that turns
// any notification — push's or the page's own — back into an open conversation.
//
// The fetch half is unchanged from the version that had nothing else to do:
// respondWith is never called and no stored copy of the site is ever read,
// so every request reaches the server exactly as it would with no worker at
// all. Offline caching stays out of scope — the page is a window onto the
// store, and a store with no server behind it is a window onto nothing.
//
// What the worker is for is the events a page cannot hear while it is shut:
// the push service waking it, and the tap of the notification that wake-up
// shows. The payload arrives already shaped by internal/push, and the worker
// turns it into exactly one notification and, on a click, one window showing
// the conversation that asked.
//
// The notifications come in two categories, and they behave differently
// because what they ask of the person differs. A question — an offer or an
// approval ask, which are one thing to the person: something waiting on them —
// arrives as the state of its conversation: a count, the oldest of them named,
// and a tag naming the conversation, so however many questions a conversation
// has it holds one row that says how many. An event — a fired timer, a fired
// reminder — arrives as itself, tagged by its own id, stacking freely, because
// two bells that rang are two things that happened.
//
// The same click handler answers the notification the page raises for itself
// while it is open (see notifyConversation in app.js): the page shows it
// through this registration, which is the call that behaves the same installed
// and in a tab, and the worker is what turns that tap back into "open that
// conversation" on a screen. The local half needs no push service, no VAPID
// keys and no subscription — it is the watchable half; reaching a device that
// is not looking stays the push listeners' work.
"use strict";

// Take effect without waiting for the old tabs to close, and take control of
// the clients that are already open. With a pass-through fetch both are safe
// in a way a caching worker could not be: there is no old copy for a new
// worker to serve beside, and no behaviour for a page to be half-upgraded
// into.
self.addEventListener("install", () => {
  self.skipWaiting();
});

self.addEventListener("activate", (event) => {
  event.waitUntil(self.clients.claim());
});

// The pass-through itself: a fetch listener that never calls respondWith.
// Registering the listener is the point (it is the worker's handshake with
// the page's future); doing nothing with the event is the promise — no read
// of a stored copy, no mirrored site, nothing the transcript could quietly be
// rendered from while the server is away.
self.addEventListener("fetch", () => {});

// questionTag is a conversation's one row for everything waiting on the
// person inside it. The tag is the conversation and never the question: a
// payload's offer_id and ask_id are fields to open or name with, and tagging
// by either would be one notification per question, which is the shape this
// replaced.
function questionTag(conversationID) {
  return "question:" + conversationID;
}

// closeTag takes down the row shown under one tag, whatever number of copies
// of it a browser is holding. It closes what is there and nothing otherwise,
// which is what lets the retraction and the opened-conversation clear be
// ordinary calls: most of the time the row they name is already gone, taken
// down by a tap, a swipe or the last retraction, and closing a row that is not
// there is not an event.
function closeTag(tag) {
  return self.registration.getNotifications({tag}).then((shown) =>
    Promise.all(shown.map((notification) => notification.close())));
}

// rowIsUp asks the one thing the sound depends on: is this conversation's row
// standing right now? The bell rings on the 0 → 1 transition and on nothing
// else, and the row is what has a 0 or a 1 to it — the server cannot know
// whether a phone is looking at the conversation, whether the person swiped
// the row away, or which of two devices already has it up. So the transition
// is measured where the row is, and a replacement of a standing row arrives
// without sound while anything after the row went down rings again.
function rowIsUp(tag) {
  return self.registration.getNotifications({tag}).then((shown) => shown.length > 0);
}

// A wake-up from the push service. Two categories reach this listener, and one
// question decides between them: does the payload say it is a question?
//
// A question — kind "question", what internal/push sends for a conversation
// whose outstanding offers and approval asks changed — carries the count of
// them, the label built on that count, the oldest question's own line as the
// body, and the conversation to open. It is a state and not an event, so it is
// shown under question:<conversation_id>: a second question in the same
// conversation replaces the row rather than joining it, and it does so quietly,
// because the row was already making the noise. A count of 0 is the retraction:
// the conversation has nothing left waiting, and the row goes away.
//
// Everything else — a fired timer, a fired reminder, and any payload whose kind
// this worker has never heard of — is shown on its own tag, stacking, and it is
// never cleared by opening a conversation. An unrecognised payload is shown
// rather than swallowed: it came from a push service for a reason, and the
// alternative is a silence somebody has to debug. It is treated as a question
// only if it says it is.
//
// A payload that is not the JSON the server promises shows a bare line rather
// than nothing, on the same reasoning.
self.addEventListener("push", (event) => {
  let payload = {};
  try {
    payload = JSON.parse(event.data ? event.data.text() : "") || {};
  } catch (_) {
    // Not JSON: the fallbacks below are the answer, and a rejected
    // showNotification is what waitUntil reports to the console.
  }
  const kind = typeof payload.kind === "string" ? payload.kind : "";
  const conversationID =
    typeof payload.conversation_id === "string" ? payload.conversation_id : "";

  if (kind === "question" && conversationID !== "") {
    const tag = questionTag(conversationID);
    const count = Number(payload.count) || 0;
    if (count <= 0) {
      // The retraction. Nothing is shown and no push is asked for: the row
      // closes on the strength of what the store already said.
      event.waitUntil(closeTag(tag));
      return;
    }
    event.waitUntil(
      rowIsUp(tag).then((replacing) =>
        self.registration.showNotification(payload.title || count + " waiting", {
          body: payload.prompt || "",
          tag,
          // Quiet when it replaces a row that stands, ringing when it is the
          // row's first appearance — including the reappearance after the
          // person opened the conversation and the row was cleared with it.
          //
          // Both axes, because browsers read different ones: renotify is the
          // one that lets a replacement be heard at all, silent is the one some
          // engines read first. Written as a pair they cannot disagree about —
          // one of the two says yes and the other no on every row, so a first
          // bell is never left to a default and a restatement never to luck.
          renotify: !replacing,
          silent: replacing,
          data: {conversationID: conversationID},
        })),
    );
    return;
  }

  event.waitUntil(
    self.registration.showNotification(payload.title || "orc.man", {
      body: payload.prompt || "Something happened.",
      tag: payload.timer_id || payload.offer_id || payload.ask_id || payload.id ||
        kind || "orc.man",
      data: {conversationID: conversationID},
    }),
  );
});

// The page telling this worker that a conversation is now on a screen — which
// is the moment its question bell has nothing left to say: the person is
// looking at the questions the row was standing for. The page posts it, the
// worker closes the tag, and that is the whole exchange: no push is asked
// for, no round trip to the server, and no dependence on any notification
// having been delivered — a row that never arrived is closed by the same call
// that closes one that did, and one that arrives a second later is the next
// first bell.
//
// Only the conversation's question row is named. Two fired reminders are two
// rows with their own tags, and they outlive this message, an open
// conversation, and every question decided in it.
self.addEventListener("message", (event) => {
  const opened = event.data && typeof event.data.openedConversation === "string"
    ? event.data.openedConversation
    : "";
  if (opened === "") return;
  event.waitUntil(closeTag(questionTag(opened)));
});

// The tap. Two kinds of notification reach it and they mean the same thing, so
// one handler answers both — two listeners would be two windows, or two
// navigations, for one tap. Push's carries `conversationID`, the field
// internal/push marshals; the page's own beat carries `id`, which is all the
// page knows a conversation by. Whichever it is, the notification closes, and
// the conversation it names is what the next window shows.
//
// A window already on that conversation is only focused. A window on something
// else is told, when it can be told: post the id and focus it, and the page
// opens the conversation through its own row-selection path, drawer included,
// with no reload — the answer for the tab that raised the notice in the first
// place. A window that cannot take a message is focused and navigated instead,
// because a focus that left the old transcript up would be a click that did
// half its job. No window at all gets one, with the id as a query the page
// honours at boot — see app.js: an opened-from-a-notification id beats the one
// localStorage remembers. A notification with no id on it is a bare "open the
// app": focus what is there, or open the start page. The fetch pass-through
// above is untouched by any of this — no cache, no interception, same as
// always.
self.addEventListener("notificationclick", (event) => {
  event.notification.close();
  const data = event.notification.data || {};
  const pushID = typeof data.conversationID === "string" ? data.conversationID : "";
  const localID = typeof data.id === "string" ? data.id : "";
  const id = pushID !== "" ? pushID : localID;
  const target = id ? "/?c=" + encodeURIComponent(id) : "/";
  event.waitUntil(
    self.clients.matchAll({type: "window", includeUncontrolled: true}).then((windows) => {
      const already = windows.find((client) => client.url === new URL(target, self.location).href);
      if (already) return already.focus();
      const client = windows[0];
      if (client && id !== "" && typeof client.postMessage === "function") {
        // The page's own half: the row tap's path, drawer and all. Where the
        // window cannot answer for itself the navigation below is the answer,
        // so a tap never leaves a person looking at the transcript they were
        // already on.
        client.postMessage({conversation: id});
        return client.focus();
      }
      if (client) return client.focus().then(() => client.navigate(target));
      return self.clients.openWindow(target);
    }),
  );
});
