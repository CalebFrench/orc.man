// The service worker of the installed shell, registered and idle on purpose.
//
// This version passes every fetch through: respondWith is never called and
// the Cache API is never touched, so every request reaches the server exactly
// as it would with no worker at all. That is not an empty file — it is the
// deliberate answer to "what should the worker do today": nothing. Offline
// caching is out of scope (the page is a window onto the store, and a store
// with no server behind it is a window onto nothing), and a pass-through is
// the one behaviour a later version can add to without changing what the page
// does between now and then.
//
// What the worker is for: an installed app only gets push, background events
// and friends through a worker that exists and controls its clients. Register
// it now, hand out nothing but pass-through, and the push ticket has somewhere
// to hang later without a second kind of install.
"use strict";

// Take effect without waiting for the old tabs to close, and take control of
// the clients that are already open. With a pass-through fetch both are safe
// in a way a caching worker could not be: there is no old cache for a new
// worker to serve beside, and no behaviour for a page to be half-upgraded into.
self.addEventListener("install", () => {
  self.skipWaiting();
});

self.addEventListener("activate", (event) => {
  event.waitUntil(self.clients.claim());
});

// The pass-through itself: a fetch listener that never calls respondWith.
// Registering the listener is the point (it is the worker's handshake with
// the page's future); doing nothing with the event is the promise — no cache
// read, no mirrored site, nothing the transcript could quietly be rendered
// from while the server is away.
self.addEventListener("fetch", () => {});
