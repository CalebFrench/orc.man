// The service worker of the installed shell: pass-through on fetch, the two
// push listeners the offer notifications need, and the click that turns any
// notification — push's or the page's own — back into an open conversation.
//
// The fetch half is unchanged from the version that had nothing else to do:
// respondWith is never called and no stored copy of the site is ever read,
// so every request reaches the server exactly as it would with no worker at
// all. Offline caching stays out of scope — the page is a window onto the
// store, and a store with no server behind it is a window onto nothing.
//
// What the worker is for is the events a page cannot hear while it is shut:
// the push service waking it when an offer arrives, and the tap of the
// notification that wake-up shows. The payload arrives already shaped by
// internal/push — title, prompt, conversation_id, offer_id — and the worker
// turns it into exactly one notification and, on a click, one window showing
// the conversation that asked.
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

// A wake-up from the push service. Three payload shapes reach this listener
// and the worker tells them apart without being told: an offer's carries
// conversation_id and offer_id and no kind; a fired row's carries
// conversation_id and timer_id and a kind that says which bell rang —
// "timer" for a countdown, "reminder" for a dated one whose line names the
// zone it was set in — and its prompt is the transcript's own fired line
// (`timer-up: "<label>"` or the reminder-up line), so the body of a bell that
// rang reads nothing like the question an offer asks; an approval ask's
// carries conversation_id and ask_id with kind "ask", and its prompt names
// the tool that is waiting on the person's decision. All three bodies are
// what internal/push read off the store at delivery time, not a paraphrase,
// and one wake-up is one notification either way: the server sends exactly
// one push per offer, one per timer and one per ask, and the tag is that
// offer's, timer's or ask's own id, so the browser holds a re-push of any of
// them to one notification rather than a stack — and none of the three ever
// replaces another's notification, because the three ids are minted apart.
//
// A payload that is not the JSON the server promises shows a bare line
// rather than nothing: the wake-up itself is news, and a notification that
// says only "orc.man" beats a silence the person blames on the server.
self.addEventListener("push", (event) => {
  let offer = {};
  try {
    offer = JSON.parse(event.data ? event.data.text() : "") || {};
  } catch (_) {
    // Not JSON: the fallbacks below are the answer, and a rejected
    // showNotification is what waitUntil reports to the console.
  }
  event.waitUntil(
    self.registration.showNotification(offer.title || "orc.man", {
      body: offer.prompt || "A new offer is waiting for you.",
      tag: offer.offer_id || offer.timer_id || offer.ask_id || "orc.man",
      data: {conversationID: offer.conversation_id || ""},
    }),
  );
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
