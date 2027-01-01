// The chat page's whole client, in one file: one state object, one render, and
// the endpoints a conversation needs. No framework, no build step, no
// dependencies — index.html loads this as a module, which buys strict mode and
// the deferral to the parsed document for free and needs nothing else from a
// loader. What lives here beyond the first waiting-state page: the conversation
// list and its switching, the streamed turn (the assistant's text arriving as
// the ndjson lines do, over the "answering…" wait), the poll that keeps the
// list and the open conversation's meta true while the tab is visible (the
// beat, below the registration), and the service worker registration that
// makes the page an installed shell (sw.js passes every fetch through; offline
// caching stays out of scope).
//
// Two rules hold this file together, unchanged from the page this grew out of:
//
// - The store is the only truth. The transcript on screen is what
//   GET /v1/conversations/{id} returned, plus while one turn is in flight the
//   message typed into it and the reply arriving over it; a reload re-reads
//   everything and the page asks for nothing else. The page uses the plain /v1
//   endpoints, not /v1/sources/...: the page holds no secret. Identity is the
//   orcman_session cookie a login set, and every state-changing call below
//   carries X-Requested-With: fetch — what a page on another origin cannot
//   forge, cookie sent or not (single-user-login-e5a40d7f).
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
// fresh conversation, named by the server, opens in its place.
const storageKey = "orc.man.conversation";

// The drawer's open/closed state rides in localStorage beside the conversation
// id, so reopening the page restores both halves of where it was left; the one
// exception is a direct link to a conversation, which opens closed (see boot).
const drawerStorageKey = "orc.man.drawer";

// The drawer's tree has one host node — this app is one server — and whether
// its branch stands open is the person's, remembered between loads the same
// way the drawer's own state is. Absent means open: a first visit should see
// its conversations, not a triangle to click.
const hostStorageKey = "orc.man.host";

// The colour theme is an attribute on <html> (ember is the default, monokai
// the alternative; app.css keeps its shapes outside both theme blocks) and
// the choice rides in localStorage beside the others.
const themeStorageKey = "orc.man.theme";

// A half-written message belongs to the conversation it was written in, and
// survives both a switch and a reload: the draft is stored per conversation,
// under this prefix beside the id it belongs to.
const draftPrefix = "orc.man.draft.";

// beatMillis is the poll's period: while the document is visible the page
// re-reads the conversation list and the open conversation's meta this often,
// and while it is hidden it re-reads nothing at all. Thirty seconds is the
// compromise the poll exists for — an answer given in another tab, or a
// thread a source just started, stops being news within half a minute, while
// two small GETs per half minute stay cheap enough to run on a phone on
// cellular without rudeness. It is a named constant because it is the whole
// tuning knob: the next person changes this number, or reads why it is this
// number, and nothing else.
const beatMillis = 30000;

const state = {
  id: "", // the conversation's id: localStorage's, or one just created
  title: "", // the conversation's name: the header above the transcript, and the status line
  entries: [], // what the store holds, in seq order
  liveOffer: "", // meta.live_offer: the one offer a click can still answer
  deliveries: {}, // meta.deliveries: how each offer's answer got back, by offer id
  pending: [], // meta.pending_actions: calls stopped at the gate, waiting on this person
  grants: [], // meta.grants: tools this chat may run without asking again
  conversations: [], // the list's rows: {id, title, updated, last}, touched newest first
  drawerOpen: false, // the left drawer; setDrawer is the only writer of this and of the DOM it means
  hostOpen: true, // the drawer tree's one branch: expanded or collapsed, remembered
  sending: false, // one turn at a time, because there is one log
  streaming: null, // the in-flight turn's deltas so far, or null before the first one
  status: "", // the small line: the title, and what the last call measured
  failure: "", // the last failed turn's line, cleared by the next send
  model: "", // meta.model: the model answering this conversation, for the header pill
  lastPromptTokens: 0, // what the last call measured, for the header pill's context share
  staleStream: false, // a stream dropped without its terminal line: the live dot dims, it does not lie
};

const transcriptEl = document.getElementById("transcript");
const announceEl = document.getElementById("announce");
const statusEl = document.getElementById("status");
const composer = document.getElementById("composer");
const input = document.getElementById("input");
const conversationsEl = document.getElementById("conversations");
const chatTitleEl = document.getElementById("chat-title");
const newChatBtn = document.getElementById("new-chat");
const pushBtn = document.getElementById("push");
const drawerEl = document.getElementById("drawer");
const menuBtn = document.getElementById("menu");
const backdropEl = document.getElementById("backdrop");
const mainEl = document.querySelector("main");
const mastheadEl = document.getElementById("masthead");
const newMessagesEl = document.getElementById("new-messages");
const pendingEl = document.getElementById("pending");
const sendBtn = document.getElementById("send");
const hostNameEl = document.getElementById("host-name");
const liveEl = document.getElementById("live");
const modelPillEl = document.getElementById("model-pill");
const drawerCloseEl = document.getElementById("drawer-close");
const themeToggleEl = document.getElementById("theme-toggle");
const themeNameEl = document.getElementById("theme-name");

// ── The transcript's one scroll owner ──────────────────────────────────────
//
// Two pieces of state answer "what should the screen be doing": `following`,
// and nothing else. The composer sits pinned to the bottom of the column by
// app.css (#transcript flexes into the remainder with min-height: 0, so it is
// the viewport's leftover space and the page's only scroll box); keeping the
// newest message inside that box is this section's whole job.
//
// - one scrollToLatest(), and after this file there is exactly one writer of
//   transcriptEl.scrollTop besides the drawer's own row list (setDrawer);
// - one `following` flag, maintained by the single scroll listener below,
//   measured against followSlackPx rather than `scrollTop === scrollHeight`,
//   so a sub-pixel rounding cannot silently stop the view from following;
// - scrolling to the latest is called from the append path (send's optimistic
//   line), from render while following (every delta, every beat redraw), from
//   every conversation open, from the new-messages affordance, and from the
//   visualViewport pin below when the keyboard changes the space available;
// - a person who has scrolled up (distance > followSlackPx) is never pulled
//   back down: render leaves scrollTop alone while !following, and the
//   affordance appears in the same breath the flag drops, so coming home is
//   one tap and following resumes on that same gesture.
//
// followSlackPx is four lines of body copy — 16px at 1.5, four of them — and
// is the whole tuning knob for "close enough to the bottom to keep following".
const followSlackPx = 4 * 16 * 1.5;

let following = true; // a fresh page lands at the bottom, where the newest words are

// setFollowing is the only writer of the flag and of the affordance's visible
// state, so the pill can never disagree with the view it describes.
function setFollowing(on) {
  following = on;
  newMessagesEl.hidden = on;
}

// scrollToLatest puts the newest line on screen and records the intent to
// keep following it. The assignment clamps to the real maximum in the browser,
// so a short transcript rests at 0 rather than at a fantasy number.
function scrollToLatest() {
  transcriptEl.scrollTop = transcriptEl.scrollHeight;
  setFollowing(true);
}

// The single scroll listener: every scroll — a thumb, a wheel, the page's own
// assignment — recomputes the flag here, so a return to the bottom resumes
// following on the same gesture that got there, with no button needed.
transcriptEl.addEventListener("scroll", () => {
  const slack = transcriptEl.scrollHeight - transcriptEl.scrollTop - transcriptEl.clientHeight;
  setFollowing(slack <= followSlackPx);
});

newMessagesEl.addEventListener("click", () => scrollToLatest());

// contentWatcher is the answer to "the first render is short and grows a
// moment later": an assignment cannot land at the right time if the content
// has not decided its height yet, so the transcript box and every entry in it
// are watched, and any growth re-asserts the bottom for as long as the view is
// following (render re-observes the fresh children on every rebuild). Markdown
// settling, an image loading, the masthead changing measure, the textarea
// growing and the keyboard opening all move one of those boxes — and none of
// them needs a timer hoping for the same news.
const contentWatcher = typeof ResizeObserver === "function"
  ? new ResizeObserver(() => {
      if (following) scrollToLatest();
    })
  : null;
if (contentWatcher) contentWatcher.observe(transcriptEl);

// pinComposerToViewport is the keyboard fallback the meta tag cannot promise:
// interactive-widget=resizes-content tells Chrome on Android to shrink the
// layout viewport to the space above the keyboard, and browsers that ignore it
// (iOS Safari does today) leave innerHeight full-grown while visualViewport
// reports the band of screen a person can actually see. When those two
// disagree, this puts main's height at the visible height so the composer
// rides up with the keyboard instead of under it; when they agree, CSS owns
// the height and nothing is corrected. The mode actually used is recorded on
// main's data-viewport-pinning attribute — the honest answer to "which half
// did the phone take", readable from a connected devtools without a rebuild.
function pinComposerToViewport() {
  const vv = window.visualViewport;
  if (!vv) {
    mainEl.style.height = "";
    mainEl.dataset.viewportPinning = "meta-only";
    return;
  }
  if (Math.abs(window.innerHeight - vv.height) <= 1) {
    // The layout viewport resized with the keyboard: resizes-content honoured.
    mainEl.style.height = "";
    mainEl.dataset.viewportPinning = "resizes-content";
    return;
  }
  mainEl.style.height = vv.height + "px";
  mainEl.dataset.viewportPinning = "visual-viewport-fallback";
  // The composer just moved into view; a view that was following stays there.
  if (following) scrollToLatest();
}
if (window.visualViewport) {
  window.visualViewport.addEventListener("resize", pinComposerToViewport);
  window.visualViewport.addEventListener("scroll", pinComposerToViewport);
}
pinComposerToViewport();

// The drawer breakpoint, named on the JS side of the pair: the same 900px the
// one media query at the bottom of app.css names — the viewport wide enough to
// hold the list beside the transcript permanently, where the drawer is a
// standing column rather than a modal toggle. Change one, change the other.
const wideViewport = window.matchMedia("(min-width: 900px)");

// roleLabels names the roles that reach the ordinary line. A choice is not among them:
// it is a block of its own (see renderOffer), and the word it answers to on the screen
// is "question" there, so the table holds no second, unreachable name for it.
const roleLabels = {
  user: "you",
  assistant: "orc.man",
  waiting: "orc.man",
  error: "error",
};

// contextWindowTokens is the working window the server ships as its default:
// what usage.prompt_tokens is measured against when the header pill says how
// full this conversation's context is. The effort half a "model:effort" pill
// would name has no source the server exposes — every conversation answers on
// the model named in its meta, at the settings that model is served with — so
// the pill names the model and the context share, and invents nothing.
const contextWindowTokens = 135168;

// renderMarkdownInto is the page's one markdown door. md.js defines
// window.renderMarkdown (Vditor, sanitized, mermaid with htmlLabels off);
// where that script is not loaded — the Node harnesses that run this file
// alone — the text still reaches the screen, as the plain text it is. The
// first-party rule holds either way: this file never assigns a node's markup
// property; the only prose that becomes HTML does it inside Vditor's own
// sanitized renderer, and everything else rides textContent.
function renderMarkdownInto(el, text) {
  if (typeof window.renderMarkdown === "function") {
    try {
      window.renderMarkdown(el, text);
      return;
    } catch (_) {
      // A renderer that throws must not eat the message; the words are the
      // part a person came for.
    }
  }
  el.textContent = text;
}

// storedToolCall is the shape this server records a tool result in. There is
// no "tool" role in a stored transcript — the projection would refuse a log
// whose entry is none of the four roles it reads — so internal/server stores
// the outcome as an assistant entry whose content opens with the command's own
// name: ticketCallResult writes `call.Function.Name + ": " + text`, which
// reaches this page as "task_new: Created ticket 7c4eacc0 …". The names are
// the server's and they all spell lower_case_with_underscores — task_new,
// set_timer, list_timers, cancel_timer — which is what makes the prefix
// tellable from a sentence: an assistant line that merely starts with a word
// and a colon has no underscore in its first word and keeps its bubble.
const storedToolCall = /^([a-z][a-z0-9]*(?:_[a-z0-9]+)+): ([\s\S]+)$/;

// renderToolLog draws one tool entry the way the design draws a log: a left
// rule, the tool's name, the command it ran, the outcome. It is not a bubble
// the assistant typed, and every piece of it — a tool name and a command line
// written by the model's world, not by this page — reaches the DOM through
// textContent. The store's tool shape is still growing, so the row reads
// whichever of tool/tool_command/tool_exit the entry carries and says no
// outcome the entry does not state: the stored sentence this server writes has
// no exit code in it, so no row claims one, and a bare content line still
// lands whole.
function renderToolLog(entry) {
  const line = document.createElement("div");
  const exitForRule = entry.tool_exit !== undefined ? entry.tool_exit : entry.exit;
  line.className = "tool" + (exitForRule === 0 || entry.tool_ok === true ? " ok" : "");

  const name = document.createElement("span");
  name.className = "name";
  name.textContent = entry.tool || entry.name || "tool";

  const cmd = document.createElement("span");
  cmd.className = "cmd";
  cmd.textContent = entry.tool_command || entry.cmd || entry.content || "";

  const outcome = document.createElement("span");
  outcome.className = "code";
  const exit = entry.tool_exit !== undefined ? entry.tool_exit : entry.exit;
  if (exit !== undefined && exit !== null) {
    outcome.textContent = "exit " + exit;
  } else if (entry.tool_ok === true) {
    outcome.textContent = "ok";
  } else if (entry.tool_ok === false) {
    outcome.textContent = "failed";
  }

  line.append(name, cmd, outcome);
  return line;
}

// renderEntry turns one entry into one line of the transcript — the only place
// this page puts text into the document. Real entries (the store's roles) and
// the three the page adds itself — "waiting" while a turn has streamed nothing
// yet, a streaming "assistant" line while it does, and "error" after a failed
// one — all come through here.
//
// A choice is the exception to "one entry, one line": an offer is a block, and the
// block needs the answer that belongs to it, so renderTranscript hands the offer's
// group in as `offer`. A timer event is the second: it is a moment that happened,
// not something the assistant typed, and the envelope on the entry names which
// moment and about which timer. Both branches, like every other piece of text on
// this page — from a prompt a source wrote to a label a model invented — reach the
// DOM through textContent and nothing else.
function renderEntry(entry, offer) {
  if (entry.role === "choice") return renderOffer(offer || {offer: entry, answer: null, superseded: false});
  if (entry.role === "timer") return renderTimerEvent(entry);
  if (entry.role === "tool") return renderToolLog(entry);
  // And the shape this server actually stores: an assistant line that opens
  // with a command's name is the same fact, drawn the same way.
  const stored = entry.role === "assistant" ? storedToolCall.exec(entry.content || "") : null;
  if (stored) return renderToolLog({tool: stored[1], content: stored[2]});

  const row = document.createElement("div");
  row.className = "entry " + entry.role;
  if (entry.streaming) row.classList.add("streaming");

  const who = document.createElement("div");
  who.className = "who";
  who.textContent = roleLabels[entry.role] || entry.role;

  const body = document.createElement("div");
  body.className = "body";
  // A streaming line stays plain text until it settles: deltas arrive faster
  // than a markdown pass can usefully follow, the partial text is not yet
  // markup anybody can read, and the stored entry — the one worth typesetting
  // — is re-rendered from the store the moment the turn ends.
  if (entry.streaming) body.textContent = entry.content || "";
  else renderMarkdownInto(body, entry.content || "");

  row.append(who, body);
  return row;
}

// renderTimerEvent is the event card: the word for what happened ("timer set",
// "reminder rang", "timer cancelled"), the label it happened to, and the armed
// moment in a zone the reader can place. What the entry holds as content — the
// sentence the scheduler answered the model with, the fired line the notification
// also carries — is written for the transcript, not for this card; the envelope
// carries the same facts in the shapes the screen wants them. An entry whose
// envelope is thinner than the schema (an event word from a newer server, no
// label, no deadline) falls back to the entry's own words, because text the log
// holds is never dropped for being unexpected — the same rule that keeps an old
// log's plain "timer-up:" assistant line on screen unchanged.
function renderTimerEvent(entry) {
  const kind = entry.timer_kind === "reminder" ? "reminder" : "timer";
  const verbs = {set: "set", rang: "rang", cancelled: "cancelled"};
  const verb = verbs[entry.timer_event] || "";

  const card = document.createElement("div");
  card.className = "entry timer" + (verb ? " timer--" + entry.timer_event : "");

  const who = document.createElement("div");
  who.className = "who";
  who.textContent = verb ? kind + " " + verb : kind;
  card.append(who);

  const label = document.createElement("p");
  label.className = "timer-label";
  label.textContent = entry.timer_label || "";
  if (entry.timer_label) card.append(label);

  const when = timerWhen(entry);
  if (when) {
    const line = document.createElement("p");
    line.className = "timer-when";
    line.textContent = when;
    card.append(line);
  }
  if (!entry.timer_label && !when) {
    const body = document.createElement("p");
    body.className = "body";
    body.textContent = entry.content || "";
    card.append(body);
  }
  return card;
}

// timerWhen says the armed moment where the reader can place it.
//
// A reminder was set to be read in one zone — the device's own, a zone the
// message named, or UTC because neither spoke — and the entry carries that
// zone, so the card shows the wall-clock time in it and names it. Showing a
// Berlin reminder in the viewer's hours would make the person do the arithmetic
// the server already refused to guess at.
//
// A countdown was read in no zone at all; its moment is shown in the zone this
// device sits in, said plainly, because "in ten minutes" is the same instant on
// every clock while "nine o'clock" is not. A browser that cannot load the
// recorded zone says so and shows UTC: an honest fallback beats a silently
// shifted time, and it is the same refusal the server makes when a stored zone
// outlives its tzdata.
function timerWhen(entry) {
  if (!entry.timer_deadline) return "";
  const at = new Date(entry.timer_deadline);
  if (Number.isNaN(at.getTime())) return "";
  const zone = entry.timer_kind === "reminder" && entry.timer_zone ? entry.timer_zone : "";
  if (zone) {
    let shown;
    try {
      shown = formatInstant(at, zone) + " · " + zone;
    } catch {
      shown = formatInstant(at, "UTC") + " UTC · the zone this was set in (" + zone + ") is not one this browser can read";
    }
    if (entry.timer_zone_source === "override") shown += " · a zone named in the message, not the device's";
    return shown;
  }
  return formatInstant(at) + " · your time";
}

// formatInstant is the one date shape every event card uses: day and clock,
// in the given zone or, with none given, the device's own.
function formatInstant(at, timeZone) {
  return new Intl.DateTimeFormat(undefined, {
    weekday: "short", month: "short", day: "numeric",
    hour: "2-digit", minute: "2-digit", hourCycle: "h23",
    timeZone,
  }).format(at);
}

// An offer is two entries and one thing on screen: the `choice` entry that asks, and
// the `user` entry whose answer_to names it. renderTranscript files them by offer_id
// before it produces a single node, which is the whole reason a question cannot
// appear twice here — the projection poses an offer's question to the model inside
// ask_user's arguments, and this page renders each offer once, by its id, and renders
// the answer entry nowhere on its own because it is the block's second half.
//
// Three states, and the block says which one it is in:
//
//   - live: the buttons are the screen's, and clicking one records the pick;
//   - answered: the buttons are replaced by the picked option's name and the word
//     "answered", with nothing left to click, because the store accepts one answer
//     per offer and the first one stands;
//   - superseded: dimmed, saying a later question replaced it, with its buttons
//     disabled rather than absent — an offer can be ignored but not dismissed.
//
// Answering is one POST to /answers and nothing else. It never calls the model: a
// source's offer with reply false ends at the record, and an offer the model asked
// through its own ask_user waits for the person's next message as well — that request
// is when the completed pair goes back into the history
// (stream-assistant-replies-7e8bc4e8). No spinner, no guess, no silent send.

// tokenPrefix is store.TokenAuthorPrefix: an author that starts with it is a source,
// and the badge shows the author with the prefix dropped, because "token:" is how the
// log says "a source" rather than part of the source's name. An offer authored `app`
// — the model's own ask_user call — is not a source and gets no badge at all; the
// question it asks is the assistant's own.
const tokenPrefix = "token:";

// sourceName is the badge's text: the asking source's name, or the empty string when
// there is no source to name.
function sourceName(author) {
  if (!author || !author.startsWith(tokenPrefix)) return "";
  return author.slice(tokenPrefix.length);
}

// groupOffers files the entries by offer id: the offer, the one answer the store took
// for it, and whether a click can still reach it. Which question is current is the one
// pointer meta.live_offer — the same pointer the answer endpoint refuses every other
// offer with, and the only record either side keeps of what superseded what: a replaced
// offer carries no note of its replacement. Screen, projection and POST therefore cannot
// disagree, because there is one thing to read. The first entry of an id is the offer and
// the first answer is the answer, the projection's rule for a log that holds more;
// anything else with that id is an ordinary turn and still gets its line.
function groupOffers(entries) {
  const offers = new Map();
  const groupFor = (id) => {
    let group = offers.get(id);
    if (!group) {
      group = {offer: null, answer: null, superseded: false};
      offers.set(id, group);
    }
    return group;
  };

  for (const entry of entries) {
    if (entry.role !== "choice") continue;
    const group = groupFor(entry.offer_id || entry.id);
    if (!group.offer) group.offer = entry;
  }
  for (const entry of entries) {
    if (!entry.answer_to) continue;
    const group = offers.get(entry.answer_to);
    if (group && !group.answer) group.answer = entry;
  }
  // An offer the store never made live, or stopped naming, reads replaced here too —
  // which is exactly what a POST to it would find — and an answered one is finished
  // rather than replaced, whatever the pointer says about the offer after it.
  for (const [id, group] of offers) {
    group.superseded = !group.answer && id !== state.liveOffer;
  }
  return offers;
}

// renderTranscript turns the lines to show into nodes: every offer as its block, and
// the answer entry of an offer this page can see as nothing at all — it is inside
// that block. An answer naming no offer on screen keeps its own line, because text
// the store holds is never dropped for being unexpected.
function renderTranscript(lines) {
  const offers = groupOffers(lines);
  const nodes = [];
  for (const entry of lines) {
    if (entry.role === "choice") {
      nodes.push(renderEntry(entry, offers.get(entry.offer_id || entry.id)));
      continue;
    }
    // The answer half of a block already on the screen is not a line of its own. One
    // naming an offer the log does not hold is still text the store has, so it stands.
    const group = entry.answer_to ? offers.get(entry.answer_to) : null;
    if (group && group.offer) continue;
    nodes.push(renderEntry(entry));
  }
  return nodes;
}

// renderOffer is the question block: the who line with the asker's badge, the prompt,
// and either the buttons or what was picked. It builds the same shape whatever asked
// — a source and the model's ask_user tool differ by the badge and by nothing else.
function renderOffer(group) {
  const offer = group.offer;

  const row = document.createElement("div");
  row.className = "entry choice offer";
  if (group.superseded) row.classList.add("offer--superseded");
  if (group.answer) row.classList.add("offer--answered");

  const who = document.createElement("div");
  who.className = "who";
  who.textContent = "question";
  const source = sourceName(offer.author);
  if (source) {
    const badge = document.createElement("span");
    badge.className = "source";
    badge.textContent = source;
    who.append(badge);
  }

  const prompt = document.createElement("p");
  prompt.className = "prompt";
  prompt.textContent = offer.prompt || "";
  row.append(who, prompt);

  if (group.answer) {
    const picked = document.createElement("p");
    picked.className = "answer";
    picked.textContent = pickedName(group) + " — answered";
    row.append(picked);
  } else {
    const options = document.createElement("div");
    options.className = "options";
    options.setAttribute("role", "group");
    options.setAttribute("aria-label", source ? "answer " + source : "answer the question");
    for (const option of offer.options || []) options.append(optionButton(group, option));
    row.append(options);
  }

  if (group.superseded) {
    const note = document.createElement("p");
    note.className = "superseded";
    note.textContent = "replaced by a later question";
    row.append(note);
  }

  renderDelivery(row, group);
  announceOffer(group);
  return row;
}

// optionButton is one real <button>: Tab reaches it, Enter and Space activate it, and
// its label is the option's name with the detail as a second line. It is disabled —
// never removed — when there is nothing to answer with: a superseded offer, an answer
// already on its way to the server, or a model turn in flight on the one log this
// page writes to.
function optionButton(group, option) {
  const button = document.createElement("button");
  button.type = "button";
  button.className = "option";

  const name = document.createElement("span");
  name.className = "option-name";
  name.textContent = option.name || "";
  button.append(name);

  if (option.detail) {
    const detail = document.createElement("span");
    detail.className = "option-detail";
    detail.textContent = option.detail;
    button.append(detail);
  }

  if (!group.offer.offer_id || group.superseded || answering || state.sending) button.disabled = true;
  button.addEventListener("click", () => postAnswer(group.offer.offer_id, option.id));
  return button;
}

// pickedName is the answered line's words: the picked option's name, read off the
// offer by option_id the way the server read it when it stored the answer, with the
// answer's own content behind it for an answer whose option_id matches nothing.
function pickedName(group) {
  const option = (group.offer.options || []).find((o) => o.id === group.answer.option_id);
  return (option && option.name) || group.answer.content || "";
}

// announced holds the offer ids already said to a screen reader, and announcedIn the
// conversation they were said in: a new offer is announced once, and the dozen
// rebuilds one streamed turn causes must not say it a dozen times. Opening another
// conversation starts the tally again, so a question waiting in the conversation you
// just opened is said, and one waiting in the one you left is not said twice on the
// way back.
const announced = new Set();
let announcedIn = "";

// announceTurnState says the state of the one turn this page is in. The
// transcript is not a live region — a streamed answer would read itself aloud,
// delta by delta, over anything else a reader was hearing — so the three facts
// worth interrupting for are said from #announce instead: the message is going
// out, the reply has started, and a turn that was refused says why. A decision
// the page is held up on outranks both, because it is the one thing a person
// can act on. Only a change is spoken: the same words repeated on every one of
// a streamed turn's redraws would be noise, not news.
let announcedState = "";

function announceTurnState() {
  const words = state.failure ? state.failure
    : state.pending.length > 0 ? "waiting on your decision"
      : state.sending ? (state.streaming ? "answering" : "sending") : "";
  if (!words || words === announcedState) return;
  announcedState = words;
  announceEl.textContent = words;
}

// announceOffer puts a live question in front of a screen reader the first time it
// reaches the screen. An answered or superseded offer is not news: the transcript
// already holds what became of it.
function announceOffer(group) {
  if (group.answer || group.superseded) return;
  const id = group.offer.offer_id || group.offer.id;
  if (!id || announced.has(id)) return;
  announced.add(id);
  announceEl.textContent = (sourceName(group.offer.author) || "orc.man") + " asks: " + (group.offer.prompt || "");
}

// redeliverPath names the endpoint a held answer is re-posted to: the delivery
// ticket's POST /v1/offers/{id}/redeliver. The offer id is the whole address — the
// delivery record is keyed by it and the notifier finds its conversation through it —
// so the path is keyed that way too, and the conversation the button sits in is what
// gets re-read afterwards, not part of the ask.
const redeliverPath = (offerID) => "/v1/offers/" + encodeURIComponent(offerID) + "/redeliver";

// deliveryWords is meta.deliveries' status spelled for a person.
const deliveryWords = {
  pending: "delivery pending",
  delivered: "delivered",
  held: "delivery held",
};

let redelivering = "";

// renderDelivery is the delivery state of an answered offer: the notifier's record
// read from meta, spelled as one of the three states — still working its ladder, at
// home at the source, or held with its retries spent — and for a held one, the way
// out. The POST is the server's to record, so what changes afterwards is a re-read,
// not a guess; a record that names none of the states (a `superseded` note, say) is
// not a delivery and renders nothing.
function renderDelivery(row, group) {
  const record = state.deliveries[group.offer.offer_id];
  const words = deliveryWords[record && record.status];
  if (!words) return;

  const line = document.createElement("p");
  line.className = "delivery delivery--" + record.status;
  line.textContent = words;

  if (record.status === "held") {
    const again = document.createElement("button");
    again.type = "button";
    again.className = "redeliver";
    again.textContent = "send to " + (sourceName(group.offer.author) || "the source") + " again";
    again.disabled = redelivering !== "";
    again.addEventListener("click", () => redeliver(group.offer.offer_id));
    line.append(again);
  }
  row.append(line);
}

// redeliver asks for one held answer to be posted to its source again. One at a time,
// and the state on screen afterwards is the store's: the record the notifier keeps,
// read back rather than assumed.
async function redeliver(offerID) {
  if (redelivering || !offerID) return;
  const conversation = state.id;
  redelivering = offerID;
  render();
  try {
    await api("POST", redeliverPath(offerID));
    if (state.id === conversation) await refreshConversation();
  } catch (err) {
    if (state.id === conversation) state.failure = "could not send the answer again: " + describe(err);
  } finally {
    redelivering = "";
    if (state.id === conversation) render();
  }
}

// answering holds the offer whose answer POST is in flight, or the empty string.
// Setting it before the request goes out is what makes one click one POST: the second
// click on the same button, and a click on any other, finds something already on its
// way and does nothing.
let answering = "";

// postAnswer records the person's pick, and shows what the store made of it: the
// entry the POST returned, pushed as it came back, with the offer's buttons replaced
// by the picked name on the render after. Nothing is answered optimistically — an
// answer this page invented would be a choice the log does not hold and the next
// projection would read as one.
//
// A 409 is the store disagreeing with this screen: the offer was answered in another
// window, or a newer offer replaced it while this page sat open. Neither is answered
// with a button that does nothing forever. The conversation is re-read, and what
// appears is the truth the click missed — the block already answered, or the one now
// dimmed because a later question took its place.
async function postAnswer(offerID, optionID) {
  if (!offerID || !optionID || answering || state.sending) return;

  // The conversation the answer belongs to from here: switching is allowed while a
  // POST is in flight, and an answer that lands after a switch belongs to a
  // transcript that is no longer on screen.
  const conversation = state.id;
  answering = offerID;
  render();
  try {
    const out = await api(
      "POST",
      "/v1/conversations/" + encodeURIComponent(conversation) + "/answers",
      {offer_id: offerID, option_id: optionID},
    );
    if (state.id !== conversation) return;
    if (out && out.entry) state.entries.push(out.entry);
  } catch (err) {
    if (state.id !== conversation) return;
    if (err.status === 409) {
      try {
        await refreshConversation();
      } catch (reload) {
        // Said only while that conversation is still the one on screen: a switch in the
        // meantime owns the line now, and this failure is about a transcript nobody is
        // looking at. The refresh yielded on its own in that case, so nothing else here
        // has been written over the new conversation.
        if (state.id === conversation) state.failure = "could not reload the conversation: " + describe(reload);
      }
    } else {
      state.failure = "could not record the answer: " + describe(err);
    }
  } finally {
    answering = "";
    if (state.id === conversation) {
      render();
      loadConversations();
    }
  }
}

// refreshConversation re-reads the conversation on screen and puts what the store
// holds there. It is what a refused answer does with a screen that has moved on: the
// store's word replaces this page's, with no line about the click, because the block
// that comes back says what happened to it.
//
// It is not an open, so it claims no select token: a re-read must not take the screen
// out from under a switch somebody asked for. What it does hold is the conversation it
// started from and the open count at that moment — if either moved while the GET was in
// flight, the screen belongs to that later ask, and this one returns without writing a
// word of it. The screen it yields to is drawn by the open that won, so nothing goes
// quiet by yielding here.
async function refreshConversation() {
  const conversation = state.id;
  const opened = selectToken;
  let doc;
  try {
    doc = await api("GET", "/v1/conversations/" + encodeURIComponent(conversation));
  } catch (err) {
    // A re-read that fails twice in a row is a wire worth admitting to: the
    // live dot dims while the beat keeps trying, because a dot that keeps
    // pulsing through a dead connection is a page lying about itself.
    state.staleStream = true;
    updateLive();
    return;
  }
  if (state.id !== conversation || opened !== selectToken) return;
  state.title = (doc.meta && doc.meta.title) || state.title;
  state.entries = doc.entries || [];
  state.liveOffer = (doc.meta && doc.meta.live_offer) || "";
  state.deliveries = (doc.meta && doc.meta.deliveries) || {};
  state.pending = (doc.meta && doc.meta.pending_actions) || [];
  state.grants = (doc.meta && doc.meta.grants) || [];
  state.model = (doc.meta && doc.meta.model) || "";
  state.lastPromptTokens = (doc.meta && doc.meta.last_prompt_tokens) || 0;
  state.status = statusNote(doc.meta && doc.meta.last_prompt_tokens);
  // The store answered: whatever dropped the stream before this read is no
  // longer the state of the wire, and the live dot says so again.
  state.staleStream = false;
  render();
}

// updateLive is the quiet dot in the top bar. It says "live" while the page
// can reach the server and brightens only while a turn of this screen's own
// is streaming — and it dims the moment a stream is dropped or a re-read
// starts failing, because a dot that keeps pulsing through a dead wire is a
// page lying about itself.
function updateLive() {
  if (!liveEl) return;
  const stale = state.staleStream === true;
  liveEl.textContent = stale ? "paused" : "live";
  liveEl.classList.toggle("off", stale);
  liveEl.classList.toggle("on", state.sending && !stale);
}

// showModelPill names the model answering and how full its working window is,
// both read from the conversation's own meta — and nothing else. Effort is
// not shown because the server does not expose one per conversation: an
// "effort" here would be an invention.
function showModelPill() {
  if (!modelPillEl) return;
  const bits = [];
  if (state.model) bits.push(state.model);
  if (state.lastPromptTokens > 0) {
    const pct = Math.min(999, Math.round((state.lastPromptTokens / contextWindowTokens) * 100));
    bits.push(pct + "% ctx");
  }
  modelPillEl.textContent = bits.join(" · ");
  modelPillEl.hidden = bits.length === 0;
}

// render rebuilds the transcript and the conversation list from state alone —
// no incremental DOM surgery in a first pass. During a streamed turn that
// means one rebuild per delta, which stays cheaper than a second code path for
// keeping pieces of the screen in step: the streaming line itself is plain
// text, and settled prose that comes back through the markdown door with the
// same words is repainted from md.js's render cache rather than re-parsed,
// re-highlighted and re-diagrammed once per arriving character.
function render() {
  const lines = state.entries.slice();
  if (state.sending) {
    if (state.streaming) lines.push({role: "assistant", content: state.streaming, streaming: true});
    else lines.push({role: "waiting", content: "answering…"});
  }
  if (state.failure) lines.push({role: "error", content: state.failure});
  if (announcedIn !== state.id) {
    announced.clear();
    announcedIn = state.id;
  }
  // What the turn is doing, said out loud, before the transcript is rebuilt:
  // an offer rendered below has its own announcement and keeps it.
  announceTurnState();
  // The header above the transcript carries the conversation's own name — the
  // same stored three words the list row shows, so the page and the row agree.
  chatTitleEl.textContent = state.title;
  updateLive();
  showModelPill();
  if (contentWatcher) {
    // The outgoing children leave the watcher as the incoming ones join it:
    // one rebuild, one set of watched boxes, no pile-up of dead observations
    // across a hundred streamed renders.
    for (const node of transcriptEl.children) contentWatcher.unobserve(node);
  }
  const nodes = renderTranscript(lines);
  transcriptEl.replaceChildren(...nodes);
  if (contentWatcher) {
    for (const node of nodes) contentWatcher.observe(node);
  }
  // The redraw follows only a view that was already following: a beat's
  // re-render must leave a reader deep in the history exactly where they put
  // themselves, down to the pixel.
  if (following) scrollToLatest();
  statusEl.textContent = state.status;
  newChatBtn.disabled = state.sending;
  renderPending();
  renderConversations();
}

// renderPending draws the asks the gate left waiting on this person's decision:
// one line each — the tool, what it aims at, and until when it is runnable —
// with the two buttons that answer it, and a third that stands the tool up for
// the rest of the chat where that is even possible. The list is the store's
// meta, so a reconnect that re-reads the conversation re-draws the same asks:
// nothing here is a second copy of the truth, and an ask that expired while the
// page slept stops showing the moment the conversation is read again.
function renderPending() {
  if (state.pending.length === 0) {
    pendingEl.hidden = true;
    pendingEl.replaceChildren();
  } else {
    pendingEl.hidden = false;
    pendingEl.replaceChildren(...state.pending.map(pendingRow));
  }
  // The drawer's rows speak the same fact the panel shows: a conversation
  // held by a question or a gate's ask reads waiting on you, and stops the
  // moment it is answered. The rows are cheap to redraw and the fact is
  // this page's own, so it is redrawn here rather than waited for.
  renderConversations();
}

// addPendingAsk merges one ask streamed mid-turn (the pending_ask line the
// gate writes the moment it records one) into the panel's list, by id: a page
// that had already read the ask from meta gets its row corrected, not a second
// copy. The line is not a second truth — it is the store's own record, and
// the turn's closing refreshPending re-reads the same list and keeps or
// corrects it — so an ask the person decided in another tab between the line
// and that read disappears exactly when the read lands, as it always has.
function addPendingAsk(ask) {
  if (!ask || !ask.id) return;
  const at = state.pending.findIndex((p) => p && p.id === ask.id);
  if (at >= 0) state.pending[at] = ask;
  else state.pending.push(ask);
  render();
}

// pendingRow is one ask: a sentence and its buttons. An ask already allowed and
// on its way (state running) has no buttons — its decision was made — and says
// so; the result line arrives in the transcript as soon as it is.
function pendingRow(ask) {
  const row = document.createElement("p");
  row.className = "pending-ask";
  const label = document.createElement("span");
  label.className = "pending-label";
  label.textContent = pendingLabel(ask);
  row.append(label);
  if (ask.state === "running") return row;

  const busy = deciding !== "";
  const approve = document.createElement("button");
  approve.type = "button";
  approve.textContent = "Approve";
  approve.disabled = busy;
  approve.addEventListener("click", () => decidePending(ask.id, "approve"));
  const decline = document.createElement("button");
  decline.type = "button";
  decline.textContent = "Decline";
  decline.disabled = busy;
  decline.addEventListener("click", () => decidePending(ask.id, "decline"));
  row.append(approve, decline);

  if (!state.grants.includes(ask.tool)) {
    const allow = document.createElement("button");
    allow.type = "button";
    allow.className = "pending-grant";
    allow.textContent = "Allow " + ask.tool + " for this chat";
    allow.disabled = busy;
    allow.addEventListener("click", () => allowInChat(ask.tool));
    row.append(allow);
  }
  return row;
}

// pendingLabel says the ask in one sentence: who, at what, until when. The
// times are the browser's own — the deadlines were set by the server's clock
// and shown for reading, not for arithmetic.
function pendingLabel(ask) {
  const what = ask.ref ? ask.tool + " for " + ask.ref : ask.tool;
  if (ask.state === "running") {
    return "Running: " + what + " — you allowed it.";
  }
  const until = clockTime(ask.expires);
  return "Waiting for your decision: " + what + (until ? ", runnable until " + until : ".");
}

function clockTime(stamp) {
  if (!stamp) return "";
  const d = new Date(stamp);
  if (Number.isNaN(d.getTime())) return "";
  return d.toLocaleTimeString([], {hour: "2-digit", minute: "2-digit"});
}

// deciding holds the one decision request in flight, the way redeliver holds
// its redelivery: one click one POST, and every other button knows a decision
// is already on its way. The conversation it belongs to is claimed before the
// request, because a decision that lands after a switch belongs to a screen
// nobody is looking at.
let deciding = "";

// decidePending answers one ask with approve or decline. Afterwards the screen
// is re-read rather than imagined: the approved call's result line, or the
// decline's line, is the server's, appended to the conversation as part of the
// decision, and the transcript must show that one and not a paraphrase of the
// POST response.
async function decidePending(askID, decision) {
  if (deciding || !askID || state.sending) return;
  const conversation = state.id;
  deciding = askID + ":" + decision;
  render();
  try {
    await api("POST",
      "/v1/conversations/" + encodeURIComponent(conversation) + "/pending/" + encodeURIComponent(askID) + "/decision",
      {decision});
    if (state.id !== conversation) return;
    await refreshConversation();
  } catch (err) {
    if (state.id !== conversation) return;
    if (err.status === 404 || err.status === 409 || err.status === 410) {
      // The store knows better than this screen: the ask was decided in
      // another tab, or went stale while this page sat open. Re-read and
      // show the truth the click missed, the way a 409 answer is handled.
      try {
        await refreshConversation();
      } catch (reload) {
        if (state.id === conversation) state.failure = "could not reload the conversation: " + describe(reload);
      }
    } else {
      state.failure = "could not record the decision: " + describe(err);
    }
  } finally {
    deciding = "";
    if (state.id === conversation) render();
  }
}

// allowInChat stands one tool up for the rest of this conversation: further
// calls to it run without asking. It is a button on the person's own session,
// never something the model can do; and where the tool may never be granted,
// the server's refusal says that in its own sentence, which this page passes
// on rather than pre-guessing the set.
async function allowInChat(tool) {
  if (deciding || !tool || state.sending) return;
  const conversation = state.id;
  deciding = "grant:" + tool;
  render();
  try {
    await api("POST", "/v1/conversations/" + encodeURIComponent(conversation) + "/grants", {tool});
    if (state.id !== conversation) return;
    await refreshConversation();
  } catch (err) {
    if (state.id === conversation) state.failure = "could not allow " + tool + " for this chat: " + describe(err);
  } finally {
    deciding = "";
    if (state.id === conversation) render();
  }
}

// refreshPending re-reads just the asks and grants after a turn: a turn that
// tried to change something left an ask waiting, and the buttons should be
// there the moment the reply finishes. The transcript is not touched — the
// turn's own lines are already on screen — only this panel's list is replaced
// by the store's, and a failed read leaves the old one standing with a
// console line, the way the conversation list's refresh does.
async function refreshPending() {
  const conversation = state.id;
  try {
    const doc = await api("GET", "/v1/conversations/" + encodeURIComponent(conversation));
    if (state.id !== conversation) return;
    state.pending = (doc.meta && doc.meta.pending_actions) || [];
    state.grants = (doc.meta && doc.meta.grants) || [];
    render();
  } catch (err) {
    console.warn("the pending asks did not reload: " + describe(err));
  }
}

// hostLabel names the tree's one node. This app is one server — there is no
// federation to discover and no second host to hang a branch under — so the
// tree has exactly one branch, and its name is the machine this page was
// served from, which is the one honest name there is for it.
function hostLabel() {
  return (window.location && window.location.hostname) || "this host";
}

// toggleHost expands or collapses the one branch, and remembers. A person who
// folds the tree away before putting the phone in a pocket finds it folded on
// the next load; the drawer's own open/closed state is a separate fact and
// stays setDrawer's alone.
function toggleHost() {
  state.hostOpen = !state.hostOpen;
  localStorage.setItem(hostStorageKey, state.hostOpen ? "1" : "0");
  renderConversations();
}

// rowState is what a row honestly knows about its conversation: this page
// streams one conversation at a time and reads one conversation's meta, so
// only the conversation on screen can truthfully say streaming or waiting on
// you — every other row is idle as far as this client can see, and says that
// rather than a guess. The list endpoint carries no per-row state to say
// otherwise with, and inventing one would be the dot that pulses on chats
// where nothing is happening.
function rowState(id) {
  if (id !== state.id) return {word: "idle", cls: "g"};
  if (state.sending) return {word: "streaming", cls: "g run"};
  if (state.pending.length > 0 || state.liveOffer) return {word: "waiting on you", cls: "g q"};
  return {word: "idle", cls: "g"};
}

// renderConversations draws the drawer's tree: one host node, and beneath it
// one row per conversation. A row shows the conversation's name and nothing
// else from the transcript — the name is fixed at creation, so it is what
// distinguishes rows, and the row is a locator, not a preview pane — beside
// the name sits the row's real state, the one fact that changes faster than
// the list refreshes: streaming while its turn answers, waiting on you while
// a question or a gate's ask holds it, idle otherwise. The streaming row
// sorts itself to the top of the branch (a hundred chats and the one moving
// is the one worth seeing first); the rest keep the store's newest-first
// order. `last` still rides in GET /v1/conversations for anything else that
// wants it; the row stops printing it.
// The rows are redrawn when what they say has changed — the list's members,
// the open host, which conversation is streaming, which one waits — and not
// merely when some other part of the page re-rendered: the beat re-reads the
// conversation every few seconds, and rebuilding the drawer on each read
// would yank focus off whatever row a thumb was reaching for.
let rowsSignature = "";

function renderConversations() {
  const signature = [
    state.hostOpen ? "1" : "0",
    state.sending ? "streaming" : "",
    state.pending.length > 0 || state.liveOffer ? "waiting" : "",
    state.id,
    state.conversations.map((row) => row.id + ",").join(""),
  ].join("|");
  if (signature === rowsSignature) return;
  rowsSignature = signature;

  const kids = [];

  const host = document.createElement("button");
  host.type = "button";
  host.className = "host" + (state.hostOpen ? "" : " closed");
  host.setAttribute("aria-expanded", String(state.hostOpen));
  const caret = document.createElement("span");
  caret.className = "caret";
  caret.textContent = "▾";
  const hostName = document.createElement("span");
  hostName.className = "node-name";
  hostName.textContent = hostLabel();
  // The branch's own tally: how many chats hang off this host, and, while a
  // turn is running, how many of them are streaming. The client is the one
  // page that knows what it is streaming, so the number it prints is its own
  // — it is not a claim about the host's other clients, which the page has no
  // way to see and would be lying about.
  const streaming = state.conversations.filter((row) => row.id === state.id && state.sending).length;
  const count = document.createElement("span");
  count.className = "node-meta" + (streaming > 0 ? " run" : "");
  count.textContent = state.conversations.length + " chats" +
    (streaming > 0 ? " · " + streaming + " streaming" : "");
  host.append(caret, hostName, count);
  host.addEventListener("click", toggleHost);
  kids.push(host);

  // A collapsed branch is drawn empty on purpose: the row list is folded
  // away, and the tally beside the host is the whole of what it hides.
  if (!state.hostOpen) {
    conversationsEl.replaceChildren(...kids);
    return;
  }

  // An empty list says so; a blank drawer would read as a broken one.
  if (state.conversations.length === 0) {
    const empty = document.createElement("p");
    empty.className = "drawer-empty";
    empty.textContent = "No conversations yet. Start one with New chat.";
    kids.push(empty);
    conversationsEl.replaceChildren(...kids);
    return;
  }

  // Newest first is the order the list already arrives in; the one row whose
  // turn is streaming right now is lifted above it, and nothing else moves.
  const ordered = state.conversations.map((row) => row);
  const liveAt = ordered.findIndex((row) => row.id === state.id && state.sending);
  if (liveAt > 0) ordered.unshift(ordered.splice(liveAt, 1)[0]);

  const rows = ordered.map((row) => {
    const tab = document.createElement("button");
    tab.type = "button";
    tab.className = "conversation" + (row.id === state.id ? " active" : "");
    if (row.id === state.id) tab.setAttribute("aria-current", "true");
    tab.textContent = row.title;
    tab.addEventListener("click", () => selectConversation(row.id));

    // The state word rides beside the chip, never inside it: the chip's text
    // is the conversation's name and nothing else.
    const st = document.createElement("span");
    const seen = rowState(row.id);
    st.className = seen.cls;
    st.textContent = seen.word;

    // The delete control is its own button beside the chip, never the chip itself:
    // clicking a conversation opens it, and only this × destroys — and it destroys
    // exactly the one row it was rendered for. aria-label says which, in the words
    // a screen reader gets; a chip's title text alone would not.
    const del = document.createElement("button");
    del.type = "button";
    del.className = "conversation-delete";
    del.textContent = "×";
    del.setAttribute("aria-label", "Delete conversation " + row.title);
    del.addEventListener("click", () => deleteConversation(row.id));

    const cell = document.createElement("span");
    cell.className = "conversation-row";
    cell.append(tab, st, del);
    return cell;
  });
  conversationsEl.replaceChildren(...kids, ...rows);
}

// deleteConversation throws one conversation away for good. The ask comes first —
// window.confirm, the plain page's idiom for "this cannot be undone" — because the
// server really does not keep it: no trash, no tombstone, no undo. A refusal (a turn
// still running in it, a conversation already gone) is said in the transcript and the
// list is re-read, the same way a failed open is; a success takes the row off the
// screen without a reload, and if it was the conversation on screen, the transcript
// clears and a fresh one opens exactly the way the New chat button does — the page
// never keeps showing, or re-resumes from localStorage, a conversation that no longer
// exists.
async function deleteConversation(id) {
  if (state.sending) return; // one turn at a time; the server would refuse this with 409 anyway
  if (!window.confirm("Delete this conversation? It is gone for good, with no way to undo it.")) return;
  try {
    await api("DELETE", "/v1/conversations/" + encodeURIComponent(id));
  } catch (err) {
    state.failure = "could not delete the conversation: " + describe(err);
    render();
    loadConversations(); // whatever the row showed, the store is the truth about it now
    return;
  }
  state.conversations = state.conversations.filter((row) => row.id !== id);
  if (id !== state.id) {
    render();
    return;
  }
  // The conversation on screen was just destroyed: blank the view first, so a slow
  // create below is an empty chat and never the dead transcript, and drop the stored
  // id before anything can read it back. Then new conversation, new screen — the
  // "new" control's own path, with its own select token.
  state.id = "";
  state.title = "";
  state.entries = [];
  state.liveOffer = "";
  state.deliveries = {};
  state.pending = [];
  state.grants = [];
  state.status = "";
  state.failure = "";
  localStorage.removeItem(storageKey);
  localStorage.removeItem(draftPrefix + id); // a draft whose conversation is gone is nothing to keep
  render();
  await newConversation();
}

// setDrawer is the only thing that moves the drawer. Open or closed, every
// path — the hamburger, Escape, the backdrop, a tapped row, a new chat — comes
// through here, so the body class, the button's aria-expanded, the inert pair
// and the stored state cannot disagree about which one this is. On a viewport
// wide enough for both the list and the transcript the drawer counts as shown
// whatever the stored toggle says: not modal, no backdrop, nothing behind it
// inert, because there is a place for everything on screen at once.
function setDrawer(open) {
  state.drawerOpen = open;
  const wide = wideViewport.matches;
  const shown = open || wide;
  const modal = open && !wide;
  document.body.classList.toggle("drawer-open", open);
  menuBtn.setAttribute("aria-expanded", String(open));
  drawerEl.setAttribute("aria-hidden", String(!shown));
  drawerEl.inert = !shown; // the reader's and the keyboard's "not here"
  // Behind a modal drawer the chat is "not here" too — region by region, with
  // the top bar the one exception. inert covers the whole subtree, and the
  // hamburger lives inside #masthead inside main: inerting main as a whole
  // would take the button that opens the drawer out of the hit test and the
  // tab order along with everything else behind it, so nothing on the bar
  // could close what the bar opened.
  for (const region of mainEl.children) region.inert = modal && region !== mastheadEl;
  backdropEl.hidden = !modal;
  if (open) drawerEl.scrollTop = 0; // the newest row sits at the top on every open
  localStorage.setItem(drawerStorageKey, open ? "1" : "0");
}

// The two gestures, each with the focus it owes: opening moves focus into the
// drawer, and every close returns it to the hamburger — the control that
// opened it — rather than dumping it on document.body.
function openDrawer() {
  setDrawer(true);
  drawerEl.focus();
}

function closeDrawer() {
  setDrawer(false);
  menuBtn.focus();
}

function toggleDrawer() {
  if (state.drawerOpen) {
    closeDrawer();
  } else {
    openDrawer();
  }
}

menuBtn.addEventListener("click", toggleDrawer);
backdropEl.addEventListener("click", closeDrawer);

// Escape closes the open drawer; with it closed, Escape is left alone.
document.addEventListener("keydown", (event) => {
  if (event.key === "Escape" && state.drawerOpen) closeDrawer();
});

// The focus trap for the open, modal drawer: Tab from the last control in the
// drawer wraps to the first, Shift+Tab the other way, so the transcript behind
// cannot collect a tab stop — it is inert while the drawer is modal, which is
// the same promise a pointer gets. On a wide viewport the drawer is not modal
// and Tab is left to walk the whole page.
drawerEl.addEventListener("keydown", (event) => {
  if (event.key !== "Tab" || !state.drawerOpen || wideViewport.matches) return;
  const focusables = drawerEl.querySelectorAll("button:not([disabled]), a[href], input, textarea");
  if (focusables.length === 0) {
    event.preventDefault();
    drawerEl.focus();
    return;
  }
  const first = focusables[0];
  const last = focusables[focusables.length - 1];
  if (event.shiftKey && (document.activeElement === first || document.activeElement === drawerEl)) {
    event.preventDefault();
    last.focus();
  } else if (!event.shiftKey && document.activeElement === last) {
    event.preventDefault();
    first.focus();
  }
});

// Crossing the breakpoint — rotating a tablet — changes what "open" means
// (modal toggle or standing column) without changing the person's choice, so
// the whole state is recomputed when the media query flips.
wideViewport.addEventListener("change", () => setDrawer(state.drawerOpen));

// The design says a swipe right anywhere on the open drawer puts it away, so
// the page does exactly that: the hand travelling more than sixty pixels
// sideways, and more sideways than up, means "away" — a reader scrolling the
// list goes up and down and never loses the drawer by accident. Passive
// listeners throughout: this gesture observes and closes, it never cancels
// the drawer's own scrolling.
drawerEl.addEventListener("touchstart", (event) => {
  swipeFrom.x = event.touches[0].clientX;
  swipeFrom.y = event.touches[0].clientY;
}, {passive: true});
drawerEl.addEventListener("touchend", (event) => {
  const dx = event.changedTouches[0].clientX - swipeFrom.x;
  const dy = Math.abs(event.changedTouches[0].clientY - swipeFrom.y);
  if (dx > 60 && dy < 45 && state.drawerOpen) closeDrawer();
}, {passive: true});
const swipeFrom = {x: 0, y: 0};

// api sends one request and returns the parsed body. A refusal keeps the
// server's own words — error, and for a failed model call detail — because
// those are what a person has to read; the status rides along for the one
// case a caller branches on: a stored id whose conversation is gone.
//
// Every call carries X-Requested-With: fetch. The server demands it on its
// state-changing endpoints: no HTML form can set that header, so a cross-site
// page cannot answer an offer with the session this browser holds — the guard
// is the pair the server's SameSite=Strict cookie cannot be alone, because a
// guard that fails closed beats a promise a browser made. It rides GETs too,
// where it costs nothing and keeps the rule one line.
async function api(method, path, body) {
  const res = await fetch(path, {
    method,
    headers: body === undefined
      ? {"X-Requested-With": "fetch"}
      : {"Content-Type": "application/json", "X-Requested-With": "fetch"},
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
// it, and asks for a new one when it does not — with no title, so the server
// names it. A store that cannot be reached is not a store that has lost the
// id: the line says so and the id stays. The hint is the direct link's id (see
// boot): where one is present it is resumed in place of the stored one, and it
// is remembered from then on exactly as a row tap is — the boot writes it to
// localStorage before calling here.
//
// The link this page gets most often is the one a notification tap left
// behind (see sw.js's notificationclick). That is the reason the hint beats
// localStorage rather than decorating it: the person who tapped "a new offer
// is waiting" means that conversation, not wherever the browser last sat.
async function openConversation(idHint) {
  const stored = idHint || localStorage.getItem(storageKey);
  if (stored) {
    try {
      const doc = await api("GET", "/v1/conversations/" + encodeURIComponent(stored));
      state.id = stored;
      state.title = (doc.meta && doc.meta.title) || "";
      state.entries = doc.entries || [];
      state.liveOffer = (doc.meta && doc.meta.live_offer) || "";
      state.deliveries = (doc.meta && doc.meta.deliveries) || {};
      state.pending = (doc.meta && doc.meta.pending_actions) || [];
      state.grants = (doc.meta && doc.meta.grants) || [];
      state.model = (doc.meta && doc.meta.model) || "";
      state.lastPromptTokens = (doc.meta && doc.meta.last_prompt_tokens) || 0;
      state.status = statusNote(doc.meta && doc.meta.last_prompt_tokens);
      restoreDraft(stored);
      // Resumed is opened: the questions this row was counting are now on the
      // screen, including when the resume is the direct link a notification tap
      // left behind — the tap that is the commonest way here.
      clearQuestionBell(state.id);
      return;
    } catch (err) {
      if (err.status !== 404) throw err;
    }
  }
  const created = await api("POST", "/v1/conversations", {});
  state.id = created.id;
  state.title = created.title || "";
  localStorage.setItem(storageKey, created.id);
  state.entries = [];
  state.liveOffer = "";
  state.deliveries = {};
  state.pending = [];
  state.grants = [];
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
  // The half-written message stays with the conversation it was written in:
  // the draft is put away under the old id before the new one is read.
  storeDraft();
  if (id === state.id) {
    closeDrawer(); // the row already open: dismissing the drawer was the whole tap
    return;
  }
  if (state.sending) {
    // Opening mid-turn stays refused — hanging up a stream stores a partial
    // reply, and an install demo has no business doing that to somebody's
    // answer on their behalf — but the tap is not left silent: the drawer
    // steps aside as it would for any row, and the small line says why the
    // transcript did not change.
    closeDrawer();
    state.status = "a turn is still answering — open that row when it finishes";
    render();
    return;
  }
  const token = ++selectToken;
  try {
    const doc = await api("GET", "/v1/conversations/" + encodeURIComponent(id));
    if (token !== selectToken) return;
    state.id = id;
    state.title = (doc.meta && doc.meta.title) || "";
    // A re-read that lands is a wire that answers: the dimmed live dot comes
    // back up with the transcript it just proved.
    state.staleStream = false;
    state.entries = doc.entries || [];
    state.liveOffer = (doc.meta && doc.meta.live_offer) || "";
    state.deliveries = (doc.meta && doc.meta.deliveries) || {};
    state.pending = (doc.meta && doc.meta.pending_actions) || [];
    state.grants = (doc.meta && doc.meta.grants) || [];
    state.model = (doc.meta && doc.meta.model) || "";
    state.lastPromptTokens = (doc.meta && doc.meta.last_prompt_tokens) || 0;
    state.failure = "";
    state.status = statusNote(doc.meta && doc.meta.last_prompt_tokens);
    localStorage.setItem(storageKey, id);
    // The row is on screen now, which is the moment its bell stops being news.
    clearQuestionBell(id);
    restoreDraft(id);
    render();
    scrollToLatest(); // opening a conversation puts you at the bottom, where it left off
    closeDrawer(); // opening a row from the drawer closes it: the transcript is the screen now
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

// newConversation starts another conversation and opens it. The name is the
// server's to generate — three words drawn at creation — because the app has
// no name for a chat until a person gives it one, and the list now tells two
// chats apart by those names rather than by the first thing said in them. The
// token is taken at entry rather than when the POST lands, because creating is
// an open like any other: click *New chat*,
// then a conversation chip, and the chip was asked for last. A new chat that
// loses that race still gets made — and gets its row in the list — but it
// does not take the screen or the stored id out from under the switch.
async function newConversation() {
  if (state.sending) return;
  storeDraft(); // the old conversation keeps its own half-written words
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
    state.liveOffer = "";
    state.deliveries = {};
    state.pending = [];
    state.grants = [];
    state.failure = "";
    state.status = statusNote();
    localStorage.setItem(storageKey, created.id);
    restoreDraft(created.id);
    render();
    scrollToLatest(); // a fresh chat opens at its bottom — which is its nothing, and its top
    // The drawer steps aside before the composer takes focus: the composer is
    // one of the regions main leaves inert while the drawer is open modally,
    // so the focus below would land nowhere while the transcript stays
    // covered. Closing first stays correct with the top bar the one region
    // left live — the hamburger — because it is the composer, not the bar,
    // that needs to be reachable here.
    setDrawer(false);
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
// deviceTimezone names the place this browser's clock reads, as an IANA
// zone. Every message carries it so a reminder's "9 pm" resolves against
// the clock on the person's own wrist rather than the server's machine:
// resolvedOptions() answers "UTC" when the browser has nothing better, and
// a browser that throws at Intl sends nothing and is answered all the same.
function deviceTimezone() {
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || "";
  } catch (_) {
    return "";
  }
}

async function send() {
  if (state.sending) return;
  const text = input.value.trim();
  if (!text) return; // empty sends nothing; the server would refuse it anyway

  input.value = "";
  storeDraft(); // the sent text leaves the draft shelf with the textarea
  input.focus();
  autosizeComposer();
  state.failure = "";
  state.sending = true;
  state.streaming = null;
  state.entries.push({role: "user", author: "app", content: text});
  render();
  // The drawer's rows say what this turn says: the row for the conversation
  // now streaming lifts to the top of the branch and reads streaming while
  // the reply arrives. No fetch is needed to say it — the rows are already
  // here, and the streaming flag is this page's own fact.
  renderConversations();
  // Unconditionally, not just while following: pressing send is the gesture of
  // a person who wants to see their own words, and they see them before the
  // model has started — the first exchange is on screen even though the reply
  // it provokes has not been thought yet.
  scrollToLatest();

  // Switching and new chats are refused while sending, so this id is the
  // conversation the turn belongs to from here to the render in the finally.
  const conversation = state.id;
  let res = null;
  let terminalSeen = false;
  try {
    res = await fetch("/v1/conversations/" + encodeURIComponent(conversation) + "/messages", {
      method: "POST",
      headers: {"Content-Type": "application/json", "X-Requested-With": "fetch"},
      body: JSON.stringify({content: text, stream: true, timezone: deviceTimezone()}),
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
        const stored = line.entry || line.offer;
        state.entries.push(stored);
        // The turn that ends in a question leaves that question live, and stream.go
        // points meta.live_offer at this very offer as it writes this line. The screen
        // has to learn it here or in the same breath: groupOffers reads liveness off
        // state.liveOffer alone, so an ask_user offer arriving over the tail would
        // otherwise render dimmed and "replaced by a later question", its buttons
        // disabled, until somebody reloaded — the model's own question answered only by
        // leaving the page. An ordinary reply line says nothing about liveness, which is
        // why the assignment is inside the offer test and not beside it.
        if (line.offer) state.liveOffer = stored.offer_id || "";
        state.streaming = null;
        if (line.last_prompt_tokens) state.lastPromptTokens = line.last_prompt_tokens;
        state.status = statusNote(line.last_prompt_tokens);
        return;
      }
      if (line.pending_ask) {
        // The gate stopped a call mid-turn: the ask and its buttons appear
        // the moment the line lands — while the reply is still streaming,
        // without a refresh and without waiting for the turn to end. This is
        // the arrival the panel used to hope for from the closing
        // refreshPending and the beat alone.
        addPendingAsk(line.pending_ask);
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
    // The wire gave up before the terminal line. The live dot dims — the
    // page does not keep claiming a live stream it lost — and the closing
    // re-read (the beat, and refreshPending below) resumes from the store:
    // the transcript is replaced whole from what the log holds, so what
    // comes back has neither the duplicated tail this browser guessed at
    // nor a hole where the dropped chunks were.
    state.staleStream = true;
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
    // A turn that tried to change something left an ask waiting in the store;
    // its buttons appear as soon as this line re-reads the conversation's
    // meta, without waiting for anybody to reload the page.
    refreshPending();
  }
}

// The composer is a text field first: Enter writes the newline every other
// text field on the phone writes — typing paragraphs is the ordinary thing a
// person does here, and a field that fires on every Enter makes the ordinary
// thing an accident. The send is the button's, and ⌘/Ctrl+Enter is the
// keyboard hand's shortcut for the same one action.
input.addEventListener("keydown", (event) => {
  if (event.key === "Enter" && (event.metaKey || event.ctrlKey)) {
    event.preventDefault();
    send();
  }
});

// The button, for anyone not on a keyboard's Enter.
composer.addEventListener("submit", (event) => {
  event.preventDefault();
  send();
});
// The send button needs no click listener of its own: it is the form's
// submit button, so its click arrives through the listener above — one path,
// one send, whether the tap, the chord or (later, when the server can tell a
// first message from a follow-up and the button splits in two) both of them
// drive it.

// The composer is one line tall and grows to five, then scrolls inside its
// own box. The growth is measured off the field's own computed line height,
// so the arithmetic matches the sheet instead of guessing at it; past the
// ceiling a fifth line of drafting stops stealing the transcript's world.
// The same pass keeps the composer's two shapes honest: a single line of
// text keeps the send as the field's end cap, and the moment the text wraps —
// by a newline or by width — the button drops to a full-width row, while an
// empty field dims the button and its chevron together.
//
// The one-line measure has to carry the field's padding with the line box.
// scrollHeight is content plus padding (a browser excludes only the border),
// so a single line of text already reports a line box plus two paddings:
// compare it against the bare line box, as `lineHeight × 1.6` did, and every
// message of more than a dozen characters is "wrapped", the composer ships
// in its two-row shape from the first keystroke, and the single-line design
// never appears. So: one line is the line box plus the box's own chrome,
// which is padding and border — read off the field where it reports them,
// and off the sheet's own declarations where a harness has no boxes to give.
function autosizeComposer() {
  const maxLines = 5;
  const styles = window.getComputedStyle ? window.getComputedStyle(input) : null;
  const lineHeight = (styles && parseFloat(styles.lineHeight)) || 22;
  const fromBox = input.offsetHeight - input.clientHeight;
  const fromSheet = ["paddingTop", "paddingBottom", "borderTopWidth", "borderBottomWidth"]
    .reduce(function (sum, key) { return sum + (parseFloat(styles && styles[key]) || 0); }, 0);
  // A box that reports a plausible chrome wins: it is what the field actually
  // is wearing. Outside that range (a detached node, a harness with no boxes)
  // the sheet's own numbers answer, and 0 keeps the threshold honest rather
  // than accidentally large.
  const chrome = fromBox > 0 && fromBox < lineHeight * maxLines ? fromBox : fromSheet;
  const oneLine = lineHeight + chrome;
  const max = lineHeight * maxLines + chrome;
  input.style.height = "auto";
  const natural = input.scrollHeight;
  input.style.height = Math.min(natural > 0 ? natural : lineHeight, max) + "px";
  const wrapped = input.value.includes("\n") || natural > oneLine + 1;
  composer.classList.toggle("multi", wrapped);
  composer.classList.toggle("empty", input.value.trim() === "");
}
input.addEventListener("input", autosizeComposer);

// A half-written message belongs to the conversation it was written in: it
// waits there, per conversation, through a switch and through a reload, and
// nothing but that conversation picks it up again.
function storeDraft() {
  if (!state.id) return;
  const key = draftPrefix + state.id;
  if (input.value) localStorage.setItem(key, input.value);
  else localStorage.removeItem(key);
}

function restoreDraft(id) {
  input.value = id ? localStorage.getItem(draftPrefix + id) || "" : "";
  autosizeComposer();
}

// The flush that makes "through a reload" in the comment above actually true.
// Nothing writes the shelf while a person types — the shelf is per-conversation
// bookkeeping, not a keystroke log, and switching or sending already flush it —
// so the words typed into the open conversation exist only in the textarea
// until an unload takes them. pagehide is the hook that fires on every way a
// page ends: reload, closing the tab, navigating away, and the mobile
// backgrounding that may never hand the process back at all.
window.addEventListener("pagehide", storeDraft);

// Two themes, the pair the chosen design ships: ember by default, monokai
// for whoever asks, and the ask is remembered. The theme is an attribute on
// <html>, because the theme blocks in the sheet hold colour only — flipping
// it repaints the page and never re-lays it out.
function applyTheme(name) {
  const theme = name === "monokai" ? "monokai" : "ember";
  document.documentElement.setAttribute("data-theme", theme);
  // The code colours live in one stylesheet Vditor loads once and then never
  // revisits, so the attribute alone would leave a monokai page painting code
  // with ember's tokens. md.js owns that link and moves it here.
  if (typeof window.setMarkdownTheme === "function") window.setMarkdownTheme(theme);
  if (themeNameEl) themeNameEl.textContent = theme;
  return theme;
}

function toggleTheme() {
  const next = document.documentElement.getAttribute("data-theme") === "monokai" ? "ember" : "monokai";
  localStorage.setItem(themeStorageKey, applyTheme(next));
}

if (themeToggleEl) themeToggleEl.addEventListener("click", toggleTheme);
applyTheme(localStorage.getItem(themeStorageKey));

// The drawer's own ✕, for a thumb that would rather dismiss than reach for
// the hamburger under it. The scrim and the swipe close it too; this is the
// one that is visible while the drawer is.
if (drawerCloseEl) drawerCloseEl.addEventListener("click", closeDrawer);

// The wire, as the page can actually know it: the browser says offline, and
// the live dot stops claiming a stream it cannot have; it says online, and
// the conversation is re-read whole from the store — never a guessed tail
// stitched on, so the resume carries neither a duplicate nor a hole.
window.addEventListener("offline", () => {
  state.staleStream = true;
  updateLive();
});
window.addEventListener("online", () => {
  state.staleStream = false;
  updateLive();
  if (state.id) refreshConversation();
});

newChatBtn.addEventListener("click", newConversation);

// The service worker, registered on every load because that is the cheap,
// idempotent way to have one: the browser keeps the already-installed worker
// and checks it for updates on its own. It passes every fetch through (see
// sw.js), so nothing about the chat changes by its being there; what it buys
// is an app that can be installed, a worker that controls its clients, the
// push listeners that wake a shut page when an offer arrives, and the
// registration the beat shows its own notifications through. A worker wants a
// secure context: localhost and https both are one, plain http to a LAN
// address is not — there the registration fails, push and the beat's notices
// are out, and the page runs fully as the page it already was, with the reason
// in the console and the transcript left alone.
//
// workerRegistration is that same registration once it lands, and it is what
// notifyConversation shows its notification through: the worker's call is the
// one that behaves the same installed and in a tab. The registration itself
// is exactly what it was — root scope, pass-through, one warn if the context
// refuses it.
let workerRegistration = null;
if ("serviceWorker" in navigator) {
  navigator.serviceWorker
    .register("/sw.js", {scope: "/"})
    .then((registration) => {
      workerRegistration = registration;
    })
    .catch((err) => {
      console.warn("service worker did not register: " + err.message);
    });

  // The worker's one message to this page: a tapped notification named a
  // conversation, and this window took the focus. Opening it is the row
  // tap's own path — selectConversation, refusal-to-switch mid-turn and all —
  // and the drawer opens behind it, because the notification said "look at
  // this one", and the row standing in its list beside the transcript is the
  // screen that says where.
  navigator.serviceWorker.addEventListener("message", (event) => {
    const id = event.data && event.data.conversation;
    if (typeof id !== "string" || id === "") return;
    selectConversation(id).then(openDrawer);
  });
}

// clearQuestionBell tells the worker a conversation is on a screen now, so the
// row it holds for that conversation has nothing left to say: the questions it
// was counting are the ones now in front of the person.
//
// The message is the whole exchange — no request to the server, so the row goes
// as fast as the transcript is drawn, and no dependence on any notification
// having been delivered: a row that stands closes, a row that never arrived
// closes nothing, and both are the same call. It answers nothing either: the
// questions stay outstanding until the person answers them, and the next
// question to arrive in a conversation they are already looking at rings, because
// its row is no longer standing.
//
// Events are not part of this. A fired reminder's row carries the timer's own
// tag, and nothing here names it — opening a conversation is not a reason a bell
// that rang stops being visible.
//
// The registration is awaited rather than assumed: on a cold boot the worker may
// not control this page yet at the moment the stored conversation opens, and a
// message to a worker that is not there would be the silence this is meant to
// end. A context that refuses workers (plain http on a LAN address) has no bell
// of this kind, and `ready` simply never resolves there.
function clearQuestionBell(id) {
  if (typeof id !== "string" || id === "") return;
  if (!("serviceWorker" in navigator)) return;
  navigator.serviceWorker.ready
    .then((registration) => {
      if (registration.active) registration.active.postMessage({openedConversation: id});
    })
    .catch((err) => {
      // A row left standing is a row the next retraction takes down, and a
      // message that could not be sent is no reason for the transcript to say
      // anything about it.
      console.warn("the question bell could not be cleared: " + err);
    });
}

// ── Web Push ─────────────────────────────────────────────────────────────
//
// The server does the sending (internal/push); this half is the asking:
// take the browser's subscription and tell the server about it, so the next
// offer reaches the phone with the page shut. Three rules keep it honest:
//
// - A denied permission is an answer. No button, no prompt, no retrying
//   behind somebody's back.
// - Asking "default" needs a gesture — browsers suppress a prompt without
//   one — so the ask lives behind the button in the status line, and boot
//   only re-news a permission that was already granted, in silence.
// - The POST is safe to repeat: the server dedupes by endpoint, so every
//   boot of a granted browser replaces its row rather than stacking rows —
//   which also re-news the keys after a browser that rotated them.
//
// None of it is on the transcript: a chat that cannot push is still a chat.

// pushSupported is the one gate every push call passes through. Notification
// is asked for by name as well as assumed: it is an interface secure contexts
// expose and some engines simply do not have (a notification-less browser
// build, a webview compiled without one), and reaching past an absent
// Notification on every boot is a console error for no behaviour at all.
function pushSupported() {
  return self.isSecureContext && "PushManager" in self && "serviceWorker" in navigator &&
    typeof Notification !== "undefined" && "permission" in Notification;
}

// urlBase64ToUint8Array: the server hands out the VAPID public key as
// base64url without padding, and PushManager wants the uncompressed P-256
// point as bytes; remapping the alphabet and padding is what turns one into
// the other for atob.
function urlBase64ToUint8Array(value) {
  const b64 = value.replace(/-/g, "+").replace(/_/g, "/");
  const padded = atob(b64.padEnd(b64.length + ((4 - (b64.length % 4)) % 4), "="));
  const bytes = new Uint8Array(padded.length);
  for (let i = 0; i < padded.length; i++) {
    bytes[i] = padded.charCodeAt(i);
  }
  return bytes;
}

// subscribeToPush is the round trip: wait for the worker, reuse the
// subscription the browser may already hold (asking again would mint a
// second endpoint at the push service for nothing), and hand the server the
// browser's own PushSubscription JSON — endpoint, keys, and the
// expirationTime every browser sends and this server deliberately ignores,
// because it learns of a dead endpoint from the push service's 404 and 410
// rather than from a timestamp.
async function subscribeToPush() {
  const registration = await navigator.serviceWorker.ready;
  let subscription = await registration.pushManager.getSubscription();
  if (!subscription) {
    const key = await api("GET", "/v1/push/public_key");
    subscription = await registration.pushManager.subscribe({
      userVisibleOnly: true,
      applicationServerKey: urlBase64ToUint8Array(key.public_key),
    });
  }
  await api("POST", "/v1/push/subscribe", await subscription.toJSON());
  return subscription;
}

async function enablePush(userGesture) {
  if (!pushSupported()) return;
  if (Notification.permission === "denied") {
    pushBtn.hidden = true;
    return;
  }
  if (!userGesture && Notification.permission !== "granted") {
    pushBtn.hidden = false;
    return;
  }
  if (Notification.permission === "default") {
    // Only reachable with a gesture, which is exactly when a prompt may show.
    const answer = await Notification.requestPermission();
    if (answer !== "granted") {
      pushBtn.hidden = true;
      return;
    }
  }
  try {
    await subscribeToPush();
    pushBtn.hidden = true;
  } catch (err) {
    // The button stays: a subscription that failed once can be asked for
    // again, and the failure is a console line, not a transcript line.
    console.warn("push subscription did not take: " + describe(err));
  }
}

pushBtn.addEventListener("click", () => enablePush(true));

// The silent half of the boot. A browser that already said yes re-news its
// subscription with no prompt and no button; one that has not says nothing
// until its person presses the button, and one that said no never hears
// from this page again.
enablePush(false);

// notificationAsked records that the ask happened: permission is requested
// the first time a notification is actually wanted and never on load, because
// a page that greets a stranger with a dialog earns a "no" it did not
// deserve. Once asked it is not asked again this load — refused means the beat
// goes on beating and nothing but the notification is skipped, and a page
// that prompts a second time after a refusal is a page browsers stop
// honouring anyway.
//
// It is the same permission the push button asks for above, and the two do not
// queue behind each other: a person who pressed "turn on notifications" is
// already granted, so the beat's first notice needs no ask of its own, and a
// beat that wanted a notice while permission is still "default" asks once on
// the beat's own account. Nothing here subscribes anything — the beat's notice
// is the worker's local showNotification, no push service and no VAPID key in
// sight, which is the half push cannot cover while the page is standing open.
let notificationAsked = false;

// notifyConversation shows one local notification through the service worker's
// registration — never the page's own Notification constructor, which is the
// call that differs between an installed shell and a tab. Nothing here needs
// a push service, VAPID keys or a subscription: the app is open, the worker is
// right there, and the conversation id rides in the notification's own data
// to the click handler in sw.js. Every failure is swallowed on purpose — a
// notification that cannot be shown must not reject on the beat, and the
// screen the beat already drew is the part a person actually reads.
async function notifyConversation(id, title, body) {
  if (!("Notification" in window)) return; // no notifications, and no opinion about it either
  if (Notification.permission !== "granted") {
    if (Notification.permission === "denied" || notificationAsked) return;
    notificationAsked = true;
    let answer = "";
    try {
      answer = await Notification.requestPermission();
    } catch (_) {
      return; // a browser that will not take the ask at all is answered with silence, not a rejection
    }
    if (answer !== "granted") return;
  }
  if (!workerRegistration) return; // no worker (plain http on a LAN address): the beat's own work is already on screen
  try {
    await workerRegistration.showNotification(title, {
      body,
      tag: "orc.man." + id, // one notification per conversation, replaced rather than stacked
      data: {id},
    });
  } catch (_) {
    // A notification this worker could not draw changes nothing on the page.
  }
}

// The beat: while this document is visible, the page re-reads the two things
// nothing tells it about — the conversation list, so a thread a source posted
// (or another tab started) appears in the drawer without a reload, in the
// newest-first order the list already keeps; and the open conversation's meta,
// so an offer answered elsewhere stops rendering as answerable here and a
// delivery that has moved to held shows the state it now has. A poll and not
// a stream: a chat opened twice a day does not warrant a held-open connection
// through the proxy, and two small GETs per half minute stay cheap on cellular.
//
// beating is the no-overlap rule, the same shape the composer holds a turn
// with: a beat still in flight when the next is due is abandoned at the guard,
// never overlapped — one request pair on the wire at a time — and the interval
// keeps its rhythm through it. One refused request drops one beat and nothing
// else: the list keeps its stale rows (loadConversations' own rule), the
// transcript keeps its words, the console keeps the reason, and the finally
// hands the guard back so the next beat runs anyway.
let beating = false;

async function beat() {
  if (beating) return;
  beating = true;
  try {
    // "New" is a fact about the response, not about a timer: the diff runs
    // against the previous set, captured before either request rewrites it.
    // The conversation already on screen is never news — the person is
    // looking at it.
    const seen = new Set(state.conversations.map((row) => row.id));
    const open = state.id;
    const wasLive = state.liveOffer;

    // Two requests per beat and no more: the list, and the open
    // conversation's meta travelling with its transcript. Both callers keep
    // their own rules about stale answers and stale screens; the beat asks
    // for nothing of its own.
    await loadConversations();
    for (const row of state.conversations) {
      if (seen.has(row.id) || row.id === state.id) continue;
      // Fire-and-forget, on purpose: a permission dialog left unanswered
      // must not hold the guard, or the beat would stop for the dialog
      // instead of for the network alone.
      notifyConversation(row.id, row.title || "a new conversation", "a conversation you had not seen opened here");
    }

    // No conversation open — a first-run page, or one whose every chat was
    // deleted — is one cheap request and no second one.
    if (!state.id) return;
    try {
      await refreshConversation();
    } catch (err) {
      console.warn("the open conversation did not refresh: " + describe(err));
      return; // the screen keeps what it showed; the next beat tries again
    }
    // meta.live_offer moved and the screen did not: still the same
    // conversation open (a switch in flight owns the pointer now), and it
    // holds a question that was not live a beat ago. A turn this page asked
    // through its own composer is already silent — the stream tail sets the
    // live pointer as it writes the offer, so the beat finds it where the
    // stream left it. The open conversation's meta is the only place a poll
    // can see an offer at all, which is why the stay-silent-about-what-is-on-
    // screen rule is not applied here: the question is on the screen, but
    // nothing on it says HERE, and that is exactly what the notice is for.
    if (state.id === open && state.liveOffer && state.liveOffer !== wasLive) {
      notifyConversation(state.id, "a question is waiting", (state.title || "This conversation") + " has a question to answer");
    }
  } finally {
    beating = false;
  }
}

// startBeat and stopBeat are the only writers of beatTimer, and both are
// idempotent: starting a page that already beats, or stopping one whose timer
// is gone, changes nothing. Ten hide/show cycles therefore leave exactly one
// timer, not ten — there is one variable, one guard on each side of the pair,
// and one caller of the pair, the listener below.
let beatTimer = null;

function startBeat() {
  if (beatTimer !== null) return;
  beatTimer = setInterval(beat, beatMillis);
}

function stopBeat() {
  if (beatTimer === null) return;
  clearInterval(beatTimer);
  beatTimer = null;
}

// visibilitychange drives start and stop, registered exactly once, here: a
// listener that re-registers is a double refresh waiting to happen. Hidden
// stops the timer outright — a backgrounded tab on a phone sends nothing at
// all. Shown starts it again and beats once on the spot, so coming back to
// the tab refreshes it now instead of holding a stale screen for another beat.
document.addEventListener("visibilitychange", () => {
  if (document.visibilityState === "hidden") {
    stopBeat();
    return;
  }
  startBeat();
  beat();
});

// A page that loads visible starts beating from here on; one that loads in a
// background tab starts on its first show, through the listener above. The
// load itself needs no immediate beat — boot reads both of the things the
// beat re-reads, seconds ago.
if (document.visibilityState !== "hidden") startBeat();

// A boot that cannot reach the server is a line in the transcript, not a
// silent page. A link that names a conversation (/?c=<id>) is opened directly
// and with the drawer closed — whoever followed it came for one transcript,
// not for the list — and it becomes the resumed conversation from here on, the
// same as a row tap made it. Any other load restores what was left: the
// conversation localStorage resumes as it always has, and the drawer opens
// open if that is how it was closed.
//
// The link a notification tap produces (sw.js's notificationclick) is exactly
// this shape, so an offer that woke somebody up lands on its own transcript
// instead of the one the browser happened to remember.
// The tree's one host node is named for the machine this page was served
// from, and its branch opens or folds as the person left it: absent means
// open, because a first visit should see its conversations, not a triangle.
state.hostOpen = localStorage.getItem(hostStorageKey) !== "0";
if (hostNameEl) hostNameEl.textContent = hostLabel();

const directLink = new URLSearchParams(window.location.search).get("c") || "";
if (directLink) localStorage.setItem(storageKey, directLink);

openConversation(directLink)
  .catch((err) => {
    state.failure = "could not open the conversation: " + describe(err);
  })
  .finally(() => {
    render();
    scrollToLatest(); // the page opens at the newest line, never at the top of the history
    loadConversations();
    setDrawer(directLink === "" && localStorage.getItem(drawerStorageKey) === "1");
  });
