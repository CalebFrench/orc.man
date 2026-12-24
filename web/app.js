// The chat page's whole client, in one file: one state object, one render, and
// the three endpoints a conversation needs. No framework, no build step, no
// service worker, no streaming — a short turn measured 0.5–1.3s end to end,
// and a wait whose length you can see is not what streaming solves yet. The
// tickets that add those (pwa-chat-shell-2a6fd54c, single-user-login-e5a40d7f,
// choice-offer-ui-d0948655, stream-assistant-replies-7e8bc4e8) start from
// here, not against anything invented in this file.
//
// Two rules hold this file together:
//
// - The store is the only truth. The transcript on screen is what
//   GET /v1/conversations/{id} returned, plus while one turn is in flight the
//   message typed into it; a reload re-reads everything and the page asks for
//   nothing else. The page uses the plain /v1 endpoints, not /v1/sources/...:
//   those carry no secret, which is sound while the default listen address is
//   loopback and is single-user-login-e5a40d7f's to revisit when it is not.
// - Every piece of message text reaches the DOM through textContent, inside
//   renderEntry and nowhere else. The API stores raw text on purpose — an
//   "<img src=x onerror=alert(1)>" is held exactly as typed — so the renderer
//   is the one thing between a message and a script running, and assigning
//   markup strings to nodes is the way that line gets crossed: scripts/check
//   greps web/ for that assignment and fails on a match.
"use strict";

// The conversation this page resumes between loads. The store is the truth, so
// a stored id the store no longer has (a wiped data dir) is not an error: a
// fresh "general" opens in its place.
const storageKey = "orc.man.conversation";

const state = {
  id: "", // the conversation's id: localStorage's, or one just created
  title: "", // for the status line only
  entries: [], // what the store holds, in seq order
  sending: false, // one turn at a time, because there is one log
  status: "", // the small line: the title, and what the last call measured
  failure: "", // the last failed turn's line, cleared by the next send
};

const transcriptEl = document.getElementById("transcript");
const statusEl = document.getElementById("status");
const composer = document.getElementById("composer");
const input = document.getElementById("input");

const roleLabels = {
  user: "you",
  assistant: "orc.man",
  choice: "offer",
  waiting: "orc.man",
  error: "error",
};

// renderEntry turns one entry into one line of the transcript — the only place
// this page puts text into the document. Real entries (the store's roles) and
// the two the page adds itself, "waiting" while a turn is in flight and
// "error" after a failed one, all come through here.
function renderEntry(entry) {
  const row = document.createElement("div");
  row.className = "entry " + entry.role;

  const who = document.createElement("div");
  who.className = "who";
  who.textContent = roleLabels[entry.role] || entry.role;

  const body = document.createElement("div");
  body.className = "body";
  // A choice is an offer, and an offer's question is its prompt; buttons are
  // choice-offer-ui-d0948655's to add. Everything else speaks through content.
  body.textContent = entry.role === "choice" ? entry.prompt || "" : entry.content || "";

  row.append(who, body);
  return row;
}

function render() {
  const lines = state.entries.slice();
  if (state.sending) lines.push({role: "waiting", content: "answering…"});
  if (state.failure) lines.push({role: "error", content: state.failure});
  transcriptEl.replaceChildren(...lines.map(renderEntry));
  transcriptEl.scrollTop = transcriptEl.scrollHeight;
  statusEl.textContent = state.status;
}

// api sends one request and returns the parsed body. A refusal keeps the
// server's own words — error, and for a failed model call detail — because
// those are what a person has to read; the status rides along for the one
// case a caller branches on: a stored id whose conversation is gone.
async function api(method, path, body) {
  const res = await fetch(path, {
    method,
    headers: body === undefined ? {} : {"Content-Type": "application/json"},
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  let payload = null;
  try {
    payload = await res.json();
  } catch (_) {
    // A body that is not JSON — a proxy's error page, an empty reply — leaves
    // the status as the only thing this page can say about it.
  }
  if (!res.ok) {
    const err = new Error((payload && payload.error) || "HTTP " + res.status);
    err.status = res.status;
    err.detail = (payload && payload.detail) || "";
    throw err;
  }
  return payload;
}

// describe is a failed turn's line: what the server said, plus the router's
// words when the failure carried them, plus an honest sentence for a fetch
// that never got an answer at all.
function describe(err) {
  const message = err instanceof TypeError ? "the server could not be reached" : err.message;
  return err.detail ? message + " — " + err.detail : message;
}

// statusNote is the small line under the transcript: which conversation this
// is, and what the last model call measured. last_prompt_tokens is the number
// conversation-compaction-e421c72c will one day act on; here it is only shown,
// so somebody sees it grow before anyone has to act.
function statusNote(tokens) {
  const parts = [];
  if (state.title) parts.push(state.title);
  if (tokens) parts.push(tokens + " prompt tokens");
  return parts.join(" · ");
}

// openConversation resumes the stored conversation when the store still has
// it, and creates "general" when it does not. A store that cannot be reached
// is not a store that has lost the id: the line says so and the id stays.
async function openConversation() {
  const stored = localStorage.getItem(storageKey);
  if (stored) {
    try {
      const doc = await api("GET", "/v1/conversations/" + encodeURIComponent(stored));
      state.id = stored;
      state.title = (doc.meta && doc.meta.title) || "";
      state.entries = doc.entries || [];
      state.status = statusNote(doc.meta && doc.meta.last_prompt_tokens);
      return;
    } catch (err) {
      if (err.status !== 404) throw err;
    }
  }
  const created = await api("POST", "/v1/conversations", {title: "general"});
  state.id = created.id;
  state.title = created.title || "";
  localStorage.setItem(storageKey, created.id);
  state.entries = [];
}

// send posts one turn. The typed words appear in the transcript at once and
// the page says plainly that the answer is coming — about a second of idle
// screen reads as a hang, which is what the waiting line is for.
//
// A turn that failed left no trace in the log (the server appends nothing
// until the router has answered), so on a failure this withdraws the optimist
// line, shows the server's error and detail as their own transcript line, and
// puts the words back in the composer. The page never goes quiet, and nobody
// loses what they typed.
async function send() {
  if (state.sending) return;
  const text = input.value.trim();
  if (!text) return; // empty sends nothing; the server would refuse it anyway

  input.value = "";
  input.focus();
  state.failure = "";
  state.sending = true;
  state.entries.push({role: "user", author: "app", content: text});
  render();

  try {
    const reply = await api(
      "POST",
      "/v1/conversations/" + encodeURIComponent(state.id) + "/messages",
      {content: text},
    );
    // The reply is the turn's second entry: the assistant's text, or an offer
    // awaiting a choice. The user's own entry is the one this page already
    // shows — the same record the next reload will read back from the store.
    if (reply.offer) state.entries.push(reply.offer);
    else if (reply.entry) state.entries.push(reply.entry);
    state.status = statusNote(reply.last_prompt_tokens);
  } catch (err) {
    state.entries.pop();
    state.failure = describe(err);
    input.value = text;
  } finally {
    state.sending = false;
    render();
  }
}

// Enter sends; Shift+Enter is left to the textarea as a newline.
input.addEventListener("keydown", (event) => {
  if (event.key === "Enter" && !event.shiftKey) {
    event.preventDefault();
    send();
  }
});

// The button, for anyone not on a keyboard's Enter.
composer.addEventListener("submit", (event) => {
  event.preventDefault();
  send();
});

// A boot that cannot reach the server is a line in the transcript, not a
// silent page.
openConversation()
  .catch((err) => {
    state.failure = "could not open the conversation: " + describe(err);
  })
  .finally(render);
