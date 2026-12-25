// The service worker of the installed shell: pass-through on fetch, and the
// two push listeners the offer notifications need.
//
// The fetch half is unchanged from the version that had nothing else to do:
// respondWith is never called and no stored copy of the site is ever read,
// so every request reaches the server exactly as it would with no worker at
// all. Offline caching stays out of scope — the page is a window onto the
// store, and a store with no server behind it is a window onto nothing.
//
// What the worker is for is the events a page cannot hear while it is shut:
// the push service waking it when an offer arrives, and the tap of the
// notification that wake-up shows. That is all this file adds; the payload
// arrives already shaped by internal/push — title, prompt, conversation_id,
// offer_id — and the worker turns it into exactly one notification and, on
// a click, one window showing the conversation that asked.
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
// of a stored copy, no mirrored site, nothing the transcript could quietly
// be rendered from while the server is away.
self.addEventListener("fetch", () => {});

// A wake-up from the push service. The payload is what internal/push
// committed for this offer — the offer's own title and prompt read off the
// store at delivery time, not a paraphrase — and one wake-up is one
// notification: the server sends exactly one push per offer, and the tag is
// that offer's id, so the browser also holds a re-push of a question to one
// notification rather than a stack of the same asking.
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
      tag: offer.offer_id || "orc.man",
      data: {conversationID: offer.conversation_id || ""},
    }),
  );
});

// The tap. A window already on that conversation is only focused; a window
// on another one is focused and taken there, because a click on "this is
// waiting for you" is a request to look at it, and a focus that left the old
// transcript up would be a click that did half its job. No window at all
// gets one, with the id as a query the page honours at boot — see app.js:
// an opened-from-a-notification id beats the one localStorage remembers.
self.addEventListener("notificationclick", (event) => {
  event.notification.close();
  const id = (event.notification.data && event.notification.data.conversationID) || "";
  const target = id ? "/?c=" + encodeURIComponent(id) : "/";
  event.waitUntil(
    self.clients.matchAll({type: "window", includeUncontrolled: true}).then((windows) => {
      const already = windows.find((client) => client.url === new URL(target, self.location).href);
      if (already) return already.focus();
      const any = windows[0];
      if (any) return any.focus().then(() => any.navigate(target));
      return self.clients.openWindow(target);
    }),
  );
});
