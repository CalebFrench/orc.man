// The chat page's whole client, in one file: one state object, one render, and
// the endpoints a conversation needs. No framework, no build step, no
// dependencies — index.html loads this as a module, which buys strict mode and
// the deferral to the parsed document for free and needs nothing else from a
// loader. What lives here beyond the first waiting-state page: the conversation
// list and its switching, the streamed turn (the assistant's text arriving as
// the ndjson lines do, over the "answering…" wait), and the service worker
// registration that makes the page an installed shell (sw.js passes every
// fetch through; offline caching stays out of scope).
//
// Two rules hold this file together, unchanged from the page this grew out of:
//
// - The store is the only truth. The transcript on screen is what
//   GET /v1/conversations/{id} returned, plus while one turn is in flight the
//   message typed into it and the reply arriving over it; a reload re-reads
//   everything and the page asks for nothing else. The page uses the plain /v1
//   endpoints, not /v1/sources/...: those carry no secret, which is sound while
//   the default listen address is loopback and is single-user-login-e5a40d7f's
//   to revisit when it is not.
// - Every piece of message text reaches the DOM through textContent, inside
//   renderEntry and nowhere else. The API stores raw text on purpose — an
//   "<img src=x onerror=alert(1)>" is held exactly as typed — so the renderer
//   is the one thing between a message and a script running, and assigning
//   markup strings to nodes is the way that line gets crossed: scripts/check
//   greps web/ for that assignment and fails on a match.
//
// There are no imports: a module with no dependencies is still a module, and
// index.html asking for it with type="module" is the whole of what makes it
// one — strict mode, deferred until the document parses, no globals leaked.

// The conversation this page resumes between loads. The store is the truth, so
// a stored id the store no longer has (a wiped data dir) is not an error: a
// fresh "general" opens in its place.
const storageKey = "orc.man.conversation";

const state = {
  id: "", // the conversation's id: localStorage's, or one just created
  title: "", // for the status line only
  entries: [], // what the store holds, in seq order
  conversations: [], // the list's rows: {id, title, updated, last}, touched newest first
  sending: false, // one turn at a time, because there is one log
  streaming: null, // the in-flight turn's deltas so far, or null before the first one
  status: "", // the small line: the title, and what the last call measured
  failure: "", // the last failed turn's line, cleared by the next send
};

const transcriptEl = document.getElementById("transcript");
const statusEl = document.getElementById("status");
const composer = document.getElementById("composer");
const input = document.getElementById("input");
const conversationsEl = document.getElementById("conversations");
const newChatBtn = document.getElementById("new-chat");

const roleLabels = {
  user: "you",
  assistant: "orc.man",
  choice: "offer",
  waiting: "orc.man",
  error: "error",
};

// renderEntry turns one entry into one line of the transcript — the only place
// this page puts text into the document. Real entries (the store's roles) and
// the three the page adds itself — "waiting" while a turn has streamed nothing
// yet, a streaming "assistant" line while it does, and "error" after a failed
// one — all come through here.
function renderEntry(entry) {
  const row = document.createElement("div");
  row.className = "entry " + entry.role;
  if (entry.streaming) row.classList.add("streaming");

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

// render rebuilds the transcript and the conversation list from state alone —
// no incremental DOM surgery in a first pass. During a streamed turn that
// means one rebuild per delta, which at one conversation's size is cheaper
// than a second code path for keeping pieces of the screen in step.
function render() {
  const lines = state.entries.slice();
  if (state.sending) {
    if (state.streaming) lines.push({role: "assistant", content: state.streaming, streaming: true});
    else lines.push({role: "waiting", content: "answering…"});
  }
  if (state.failure) lines.push({role: "error", content: state.failure});
  transcriptEl.replaceChildren(...lines.map(renderEntry));
  transcriptEl.scrollTop = transcriptEl.scrollHeight;
  statusEl.textContent = state.status;
  newChatBtn.disabled = state.sending;
  renderConversations();
}

// snippet is a conversation row's last word, first line and capped: the row is
// a locator, not a preview pane, and one long reply must not turn the list
// into a column of paragraphs.
function snippet(text) {
  const first = (text || "").split("\n")[0];
  return first.length > 60 ? first.slice(0, 59) + "…" : first;
}

function renderConversations() {
  const tabs = state.conversations.map((row) => {
    const tab = document.createElement("button");
    tab.type = "button";
    tab.className = "conversation" + (row.id === state.id ? " active" : "");
    if (row.id === state.id) tab.setAttribute("aria-current", "true");
    tab.textContent = row.last ? row.title + " — " + snippet(row.last) : row.title;
    tab.addEventListener("click", () => selectConversation(row.id));
    return tab;
  });
  conversationsEl.replaceChildren(...tabs);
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

// loadConversations refreshes the list. It runs at boot and after each turn —
// the row just got a new last line and moved up — and a failed refresh leaves
// the stale rows standing rather than emptying the nav or interrupting the
// transcript with a line about bookkeeping; the console keeps the reason.
async function loadConversations() {
  try {
    state.conversations = (await api("GET", "/v1/conversations")) || [];
  } catch (err) {
    console.warn("conversation list did not load: " + describe(err));
    return;
  }
  render();
}

// selectToken counts conversation opens that are in flight. A read — or a
// creation, which opens what it made — that lands after the page has since
// opened another conversation lands on nothing: the last open won, and the
// transcript on screen is the one that was asked for last. Keeping the
// transcript straight across switches is that much — and only that — because
// the network may answer two opens out of order, and both of them write the
// screen and the stored id.
let selectToken = 0;

// selectConversation switches to a listed conversation: read the whole
// transcript from the store, then show it and remember where we landed, so a
// reload resumes here too. Switching is refused while a turn is in flight —
// hanging up mid-stream stores a partial reply, and an install demo has no
// business doing that to somebody's answer on their behalf.
async function selectConversation(id) {
  if (state.sending || id === state.id) return;
  const token = ++selectToken;
  try {
    const doc = await api("GET", "/v1/conversations/" + encodeURIComponent(id));
    if (token !== selectToken) return;
    state.id = id;
    state.title = (doc.meta && doc.meta.title) || "";
    state.entries = doc.entries || [];
    state.failure = "";
    state.status = statusNote(doc.meta && doc.meta.last_prompt_tokens);
    localStorage.setItem(storageKey, id);
    render();
  } catch (err) {
    if (token !== selectToken) return;
    state.failure = "could not open the conversation: " + describe(err);
    // The line is said here, not left to the refresh below: loadConversations
    // renders when the list lands and warns when it does not, and a failure to
    // open is exactly the moment the list is likely to fail with it — that is
    // one request to the same dead server after another.
    render();
    loadConversations(); // whatever the row was showing, the store disagrees
  }
}

// newConversation starts another conversation and opens it. The title is the
// server's default — "general" — because the app has no name for a chat until
// a person gives it one, and the list tells identical titles apart by the
// first thing said in them. The token is taken at entry rather than when the
// POST lands, because creating is an open like any other: click *New chat*,
// then a conversation chip, and the chip was asked for last. A new chat that
// loses that race still gets made — and gets its row in the list — but it
// does not take the screen or the stored id out from under the switch.
async function newConversation() {
  if (state.sending) return;
  const token = ++selectToken; // this open, and no older one, owns the screen
  try {
    const created = await api("POST", "/v1/conversations", {});
    if (token !== selectToken) {
      loadConversations(); // the chat exists; somebody else's open is on screen
      return;
    }
    state.id = created.id;
    state.title = created.title || "";
    state.entries = [];
    state.failure = "";
    state.status = statusNote();
    localStorage.setItem(storageKey, created.id);
    render();
    input.focus();
    await loadConversations();
  } catch (err) {
    if (token !== selectToken) return; // a later open owns the screen and its line
    state.failure = "could not open the conversation: " + describe(err);
    render();
  }
}

// readNDJSON feeds one streamed response body to onLine, one parsed JSON
// value per line. The splitter matches the server's framing (stream.go): one
// value per line, "\n"-terminated, and a network chunk boundary may fall
// anywhere — mid-line, or mid-UTF-8 character, which is what the decoder's
// stream mode holds a partial character over from one chunk to the next.
// Leftover text with no newline at the end of the body is a stream cut off
// mid-line and says so; a line that is not JSON says so; either way the turn
// is the caller's to narrate, and this never goes quiet on its own.
async function readNDJSON(body, onLine) {
  const reader = body.getReader();
  const decoder = new TextDecoder();
  let buffer = "";

  const take = (text) => {
    buffer += text;
    let cut;
    while ((cut = buffer.indexOf("\n")) >= 0) {
      const line = buffer.slice(0, cut);
      buffer = buffer.slice(cut + 1);
      if (line.trim() === "") continue;
      let value;
      try {
        value = JSON.parse(line);
      } catch (_) {
        throw new Error("the reply stream carried a line that is not JSON");
      }
      onLine(value);
    }
  };

  for (;;) {
    const {done, value} = await reader.read();
    if (done) break;
    take(decoder.decode(value, {stream: true}));
  }
  take(decoder.decode()); // any character split by the last chunk's end
  if (buffer.trim() !== "") throw new Error("the reply ended before its last line did");
}

// refusalOf turns a pre-stream JSON refusal — the same 400/404/413/500/502
// shape api raises for the waited post, and for exactly the same reasons —
// into an Error carrying the server's words and the router's detail.
async function refusalOf(res) {
  let payload = null;
  try {
    payload = await res.json();
  } catch (_) {
    // Same as api(): a body that is not JSON leaves the status alone to speak.
  }
  const err = new Error((payload && payload.error) || "HTTP " + res.status);
  err.status = res.status;
  err.detail = (payload && payload.detail) || "";
  return err;
}

// send posts one turn and lets it arrive as it is produced: the typed words
// appear at once, "answering…" holds the line until the first delta, the
// assistant's text then grows line by line, and the terminal {"entry": …} /
// {"offer": …} line replaces the streamed line with the stored record — the
// same text, now with the envelope the store stamped on it.
//
// Where a turn went wrong decides what is kept, and the head of the response
// is the line: stream.go commits the person's message as it writes that head,
// so a request refused before it (a JSON 400/404/413/500/502, a fetch that
// never reached the server) appended nothing — the optimistic line is
// withdrawn and the words go back to the composer, as the waited page did.
// Once the head said ok, the store holds the message and, if anything
// streamed, a partial assistant entry beside it; the transcript keeps both —
// it matches the store either way — and the failure gets its own line. The
// page never goes quiet, and nobody loses what they typed when the loss was
// the page's to prevent.
async function send() {
  if (state.sending) return;
  const text = input.value.trim();
  if (!text) return; // empty sends nothing; the server would refuse it anyway

  input.value = "";
  input.focus();
  state.failure = "";
  state.sending = true;
  state.streaming = null;
  state.entries.push({role: "user", author: "app", content: text});
  render();

  // Switching and new chats are refused while sending, so this id is the
  // conversation the turn belongs to from here to the render in the finally.
  const conversation = state.id;
  let res = null;
  let terminalSeen = false;
  try {
    res = await fetch("/v1/conversations/" + encodeURIComponent(conversation) + "/messages", {
      method: "POST",
      headers: {"Content-Type": "application/json"},
      body: JSON.stringify({content: text, stream: true}),
    });
    if (!res.ok) throw await refusalOf(res);
    if (!res.body) throw new Error("the reply stream had no body to read");

    await readNDJSON(res.body, (line) => {
      if (typeof line.delta === "string") {
        state.streaming = (state.streaming || "") + line.delta;
        render();
        return;
      }
      if (line.entry || line.offer) {
        terminalSeen = true;
        state.entries.push(line.entry || line.offer);
        state.streaming = null;
        state.status = statusNote(line.last_prompt_tokens);
        return;
      }
      if (line.error) {
        // A stream that died after the head: the partial text is in the store
        // as an incomplete entry too, so it stays on screen, and the server's
        // — and router's — words say what stopped it.
        terminalSeen = true;
        if (state.streaming) state.entries.push({role: "assistant", content: state.streaming});
        state.streaming = null;
        state.failure = line.detail ? line.error + " — " + line.detail : line.error;
        return;
      }
      throw new Error("the reply stream carried a line the page cannot read");
    });
    if (!terminalSeen) throw new Error("the reply ended before it finished");
  } catch (err) {
    if (res && res.ok) {
      // Committed: keep the turn as far as it got, exactly as the stream
      // handler stored it.
      if (state.streaming) state.entries.push({role: "assistant", content: state.streaming});
    } else {
      // Nothing reached the log: withdraw the optimistic line and hand the
      // words back.
      state.entries.pop();
      input.value = text;
    }
    state.failure = describe(err);
  } finally {
    state.sending = false;
    state.streaming = null;
    render();
    loadConversations();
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

newChatBtn.addEventListener("click", newConversation);

// The service worker, registered on every load because that is the cheap,
// idempotent way to have one: the browser keeps the already-installed worker
// and checks it for updates on its own. It passes every fetch through (see
// sw.js), so nothing about the chat changes by its being there; what it buys
// is an app that can be installed and a worker that controls its clients,
// which is where push hangs later. A worker wants a secure context: localhost
// and https both are one, plain http to a LAN address is not — there the
// registration fails and the page runs fully as the page it already was, with
// the reason in the console and the transcript left alone.
if ("serviceWorker" in navigator) {
  navigator.serviceWorker.register("/sw.js", {scope: "/"}).catch((err) => {
    console.warn("service worker did not register: " + err.message);
  });
}

// A boot that cannot reach the server is a line in the transcript, not a
// silent page.
openConversation()
  .catch((err) => {
    state.failure = "could not open the conversation: " + describe(err);
  })
  .finally(() => {
    render();
    loadConversations();
  });
