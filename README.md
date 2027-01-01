# orc.man

Chat app, installable as a PWA. Conversations can be started and appended to by registered event
sources as well as by the person using it.

An event either asks the model for a reply or is user-only: a notification with a question and
buttons, answered without a model call. The first source is orc.ai. A ticket that moves to
`blocked/` needs a human decision, so an event arrives with the options, the person picks one,
and the choice is sent back to orc.ai.

## Conversation

One append-only log per conversation. Entries are a superset of the OpenAI message schema:
`user`, `assistant`, and the kind a source contributes — `choice`, a question with options, the
option picked later, and what became of it.

One function projects the log into plain chat messages for model calls. Storage holds what a
notification needs; the model gets an ordinary transcript.

## Sources

- A source authenticates with an API token: `orc.man token mint <name> [-callback URL]` prints
  one exactly once, `token list` shows name, callback, created and last used, and `token revoke`
  retires it. `<data_dir>/tokens.json` (mode 0600) holds only the token's SHA-256 hash beside
  those facts — a token lost after minting is revoked and minted again, never recovered. The
  commands run while the server runs, because every verification reads the file afresh; a
  `tokens.json` that does not parse stops the server at start, naming the file, rather than
  serving sources on half a table.
- Requests carry the token as `Authorization: Bearer <token>` on `POST /v1/sources/conversations`
  and `POST /v1/sources/conversations/{id}/messages`. Missing, unknown and revoked tokens get one
  byte-identical 401, so the API never says which; the comparison is constant-time over the
  SHA-256 of the presented token, and a token's last-used stamp is rewritten at most once a
  minute. The person's own surface — `/v1/conversations/*`, `/v1/offers/*`, and the page —
  belongs to the login (see "Storage, notifications, auth"); `/v1/sources/*` stays token-only
  and never consults a session, because a source has no browser and no cookie, and the login
  must not be able to lock one out.
- The token owns the conversations it creates: a source create sets `meta.owner` to
  `token:<name>`, entries it writes carry that same author, and appending requires owning the
  conversation — another token's, or the person's, is 403. An `author` in a request body is an
  unknown field, refused as one: authorship is only ever what the server observed.
- A source names its conversations with its own session key rather than with an internal id, so
  it never has to remember ours. The pair `(token, session)` is the address `POST
  /v1/sources/events` resolves, and two tokens posting the same key get two conversations: the
  key is what one harness calls its run, not something global.
- A source's own id for a conversation can change under it — an orc.ai run renamed, a task
  re-keyed — and its history does not move with it. `POST /v1/sources/sessions/repoint` with
  `{from, to}` moves the key to the new string: one `meta.json` rewrite, the same conversation id,
  and the log untouched byte for byte, because a log is not about the string its source calls it
  by. **When a source's own id changes it re-points the old string at the new one and posts under
  the new string from then on. Anything still arriving under the old one is answered by the same
  conversation, so a rename is something a source can do in the middle of a run rather than only
  between two.** `from` is looked up in the presenting token's own namespace, so a string another
  token holds is the same 404 a string nobody ever opened is — the API never says a key belongs to
  somebody else — and re-pointing onto a string the same token already answers with is 409 naming
  both conversation ids: two conversations behind one key would leave the next event landing in
  whichever a scan reached first, with no rule anywhere for which that is. A re-point onto the
  string it already is (`from` equal to `to`) is answered as the no-op it is, which is what a retry
  of a rename whose response was lost needs.
- The retired key keeps resolving, and `aliased: true` in the reply is the server saying so. Each
  string a conversation answered to before a re-point is recorded in `meta.source_aliases` against
  the key that replaced it, and resolution consults that map *after* the live key: a live key is a
  claim, an alias is the trace of one, so where the two disagree the live one answers. Within one
  token's namespace a string therefore addresses at most one conversation however it is held —
  which is what the 409 protects, not just the live keys. Re-pointing twice (`a→b`, then `b→c`)
  rewrites every alias to follow the move, leaving exactly one live key and a flat record rather
  than a chain that resolves back to a string the conversation gave up.
- `POST /v1/sources/events` is where an offer comes from, and its kinds are the two there are.
  `choice` is an offer — a `prompt` and one to eight `options`, each `{id, name, detail?}`
  with the ids the source picks — and `outcome` reports what became of an offer the person
  answered. The body is a closed schema decoded with unknown fields refused, and the two kinds'
  fields are refused on each other rather than ignored: a `prompt` on an `outcome` says something
  about the client and gets an answer rather than a silent drop. Closed because what a source
  writes goes into a model's context (see the last bullet), and because there is no kind here for
  free text: the older `POST /v1/sources/conversations/{id}/messages` is what a source uses when
  it is not asking a question, so nothing has to be smuggled.
- An event's `event_id` is its idempotency key within the conversation it lands in. An event the
  app already took is answered again with the figures the first one got — same conversation, same
  offer, same `entry_seq` — and nothing is appended, so a source whose response was lost can retry
  without asking the person twice. A `choice`'s offer id *is* its `event_id`, stored as the entry's
  id as well: the outcome, the person's answer and the delivery all name the offer from the event
  that made it, and no source has to read a response to learn an id of ours. Ids are unique within
  a conversation, which is the only place they are read from, so two sources using one event key
  get one offer id in two conversations.
- A `choice` whose session was never seen opens that conversation; an `outcome` does not. An
  outcome reports on a choice, so a session holding nothing cannot hold the offer it closes: 404,
  and no empty conversation left in a person's list wondering what it was for.
- Both kinds answer `200 {conversation_id, offer_id, entry_seq}`: where it landed, which offer it
  made or closed, and the `seq` of the log line it became. `deliver_to` on a `choice` says where
  the answer goes back to (see "Choices") and is checked as a shape — http or https, a host, no
  credentials in the URL, no whitespace anywhere
  in it — because a typo
  in a callback fails at delivery time, far from the event that carried it and with only a delivery
  log to explain the missing answer. What is *not* filtered is where the host is: private, VPN and
  CGNAT addresses are accepted, since a VPS reaching a harness over a VPN is the deployment the
  field exists for. `localhost` and `host.docker.internal` are accepted too, with one log line:
  from anywhere but the machine the app itself runs on they reach the source's own box, which is
  the one place no answer ever arrives.
- `reply: true` asks the application to continue with the model after storing the event. The
  response is written first, from what was stored; the turn runs afterwards, so a router that takes
  a minute cannot leave a source unsure whether its event landed at all. The default is no call:
  an offer is a question for a person, not work to hand to a model.
- Source text goes into a model's context, so a registered source is a trusted one. The token
  controls who may write, not what the model believes.

## Choices

- One offer is live per conversation. A new offer supersedes the previous one, and the replaced
  offer is recorded `superseded` — the notifier's word for "nothing goes back to the source about
  this one" — and projects as `(no answer)`, which is what happened to it.
- An offer can be ignored but not dismissed, and it does not expire. It stays until it is
  answered or replaced.
- Answering is `POST /v1/conversations/{id}/answers` with `{offer_id, option_id}` — the two ids
  and nothing else, an unknown field refused as one. What gets stored is a `user` entry authored
  `app` whose content is the option's **name**, read off the offer rather than off the request:
  a request allowed to supply its own wording would put a person's prose in a button's clothes,
  and the round-trip result the model reads would no longer be the choice that was on screen.
  201 with the entry; 400 for an option the offer never offered, which storage does not decide
  because it is a question about what was asked; 404 for an offer this conversation does not hold,
  including another conversation's; 409 with the reason for one already answered or already
  superseded. A superseded answer is refused rather than recorded: the screen moved under whoever
  is holding it, and their pick now would put into the history a choice nothing on screen asked
  for.
- One answer is accepted per offer, so the second click is a 409 rather than a changed mind —
  the first answer stands, and the projection keeps reading one round-trip.
- An outcome closes an answered offer. It names an offer of its own conversation that has been
  answered and has not been closed, and nothing else: an offer that is not there is 404, one
  nobody answered and one already closed are both 409, and an offer of another source's
  conversation is the 404 rather than a peek at somebody else's run. It appends as an `assistant`
  entry authored by the source, which is what the projection hands back as the second
  round-trip's result.
- An answered offer is sent back to its `deliver_to`: one POST with `{offer_id, conversation_id,
  option_id, option_name, answered_at}` — the name as the offer had it, never as the request said —
  and `Idempotency-Key` set to the offer id on every attempt, so a source that has seen the answer
  once can tell a retry from a change of mind. The answer's POST does not wait for it: 201 lands
  as soon as the entry is in the log, and the source is not holding a connection open. A loop
  (internal/delivery) does the sending, 10 s per attempt; a non-2xx or a failed connection is
  retried on a doubling ladder, seven attempts in all — the first immediate, the rest after 15 s,
  30 s, 60 s, 120 s, 240 s and 480 s, which is 0, 15, 45, 105, 225, 465 and 945 seconds after the
  answer — and after the seventh failure the delivery is `held`. `delivery.attempts` is the count
  of retries after that immediate first attempt, 6 by default, and `attempts: 0` is one try and
  then `held`. No wait is ever longer than 10 minutes however large the count, a ceiling the
  default ladder never reaches. Where an answer got to lives in `meta.deliveries[offer_id]` —
  `pending`, `delivered` with its attempt count and time, or `held` with the last failure — and
  because that is meta written through the store's atomic write, a restart resumes the ladder at
  the wait the record's own attempt count is on rather than starting a new one, and the
  conversation's log never mentions the delivery at all: a source nobody can reach is invisible to
  the transcript and the model.
- `POST /v1/offers/{id}/redeliver` is the held answer's manual retry: one forced attempt, its
  outcome reported — delivered, or still held with the fresh reason, the attempt counted — without
  restarting the ladder. 409 while an attempt for that offer is already running, so two clicks
  cannot send twice; 404 for an offer with no delivery to force; and a record that is not held —
  a pending one, which the ladder already owns — is reported without a second attempt.
- The offer id is also the answer id. It links the answer to its question and dedups delivery,
  since a retry after a lost response can reach the source twice. For an offer a source made, that
  id is the `event_id` the source chose; for one the application asked for, it is minted here.

## Receiving notifications (Web Push)

A person can be told about a question by the phone itself, with the page shut. The channel is the
browser's own Web Push: the server encrypts a payload to the browser's subscription key, hands it
to the browser's push service, and the push service wakes the site's service worker, which shows
a notification. Tap it and the window lands on the conversation that asked.

**Offers and asks are one category: a question waiting on the person.** A timer and a reminder are
events, which is a different thing — something that happened, not something owed. A phone's shelf is
short, and the distinction anybody reading it makes is not "which record is this" but "does this need
an answer from me", so questions get one row per conversation and events get their own rows, and the
two never replace each other.

**The endpoints.** `GET /v1/push/public_key` hands out the VAPID public key — base64url, an
uncompressed P-256 point — which is the `applicationServerKey` a `PushManager.subscribe()` call
needs. `POST /v1/push/subscribe` takes the browser's own `PushSubscription.toJSON()` —
`endpoint`, `keys.p256dh`, `keys.auth`, plus the `expirationTime` every browser sends and this
server accepts and ignores, because a dead subscription announces itself with a 404 or 410 rather
than with a timestamp — and `DELETE /v1/push/subscribe`, carrying `{"endpoint": …}`, forgets one.
The two writes are state-changing, so they want the session cookie and the `X-Requested-With:
fetch` header like every other `/v1` write. An endpoint that is not `https`, has no host, or runs
past 2 KiB is a 400 that says which: a stored endpoint is a URL this server will POST signed
messages to, and that list is not somewhere a stray value belongs. Subscriptions live in
`<data_dir>/push_subscriptions.json` — mode 0600, atomic rewrite, beside the session and token
files — deduplicated by endpoint, so a reload that re-subscribes replaces its row and its keys
rather than stacking a second row whose keys are already dead behind it.

**The keys.** `push.vapid_key_file` names the JSON keypair; empty means `<data_dir>/vapid.json`,
minted on first start (P-256, written 0600) and reused on every start after. A key file that is
there but unreadable, or whose public half is not the private half's point, stops the server at
start rather than minting a fresh pair: silently rotating the VAPID key would invalidate every
stored browser subscription in one go, because each was made against that key — a deployment has
to be able to lose the file on purpose, not by accident. `push.subject` is the contact the VAPID
token carries as `sub`, which is how a push service reaches whoever owns this deployment about
traffic from it; the built-in default is a placeholder worth replacing in any config that faces
the internet.

**The sending.** One conversation holds one question row. What goes out is not "this offer" or
"this ask" but the conversation restated: `NotifyQuestions(conversationID)` notes the handoff, and
the count is read off the store when the note is delivered — so a queue that gathered four notes for
one conversation sends four restatements of one number rather than four counts of four things. The
payload is `{"kind": "question", "title", "prompt", "conversation_id", "count", "offer_id", "ask_id",
"tool"}`: the title is `"3 waiting in <conversation title>"`, the prompt is the oldest question still
standing, and the last three fields name what a tap has to answer — an offer's id, or an ask's id and
the tool it waits on — only while something does wait, so a zero names nothing. `count` is recomputed
and never kept: no counter sits between the two ends of this channel that could drift out of step
with the log, so a lost push, a resent push, a second tab and a page refresh all converge on the same
row. An offer counts while its `choice` entry stands unanswered — the newest one, plus the one the
live pointer names, which is how a delivery racing that pointer's write counts it once and not twice;
a superseded offer does not count. An ask counts while it is recorded and neither running nor expired.
A conversation that is gone waits on nothing, so deleting one restates its bell at zero rather than
letting the row linger.

Every transition sends: a new offer, an answer, a new ask, an approval, a decline, an expiry, a
decision reached in another tab, a conversation deleted. A transition that changed nothing costs at
most one payload identical to the one before it, which is the price of the rule that makes the
convergence total — read the store, send what it says — and it is why no route here has to work out
which of its exits moved a count. What still does not send is a `reply: true` event, whose traffic is
inside a live model conversation; if that turn ends in its own `ask_user`, that offer sends on its own
account. A replay of a `choice` event sends nothing either, because the replay made no new offer and
the count did not move.

**Opening a conversation clears its bell in the browser, not through the server.** `web/app.js` posts
`{openedConversation: <id>}` to the worker the moment a conversation is on screen — resumed from a
link or chosen from the drawer — and the worker answers with `getNotifications({tag})` and `close()`
on that one tag. No push is asked for and no request is made, so the row goes with the transcript and
not with a round trip, and it goes whether or not the notification standing there was ever delivered.
It answers nothing either: the questions stay outstanding until the person answers them, which means
the next question in a conversation already on screen is a fresh 0 → 1 and rings.

Delivery runs on its own goroutine: the API request that changed the count answers exactly as fast as
it did before push existed, whatever the push services do afterwards. The worker tags the row
`question:<conversation_id>`, which is what keeps it one row however many questions arrive, and a
zero closes it. A push endpoint answering 404 or 410 is the push service saying the subscription is
gone, and the server forgets that row. Any other failure — a 400, a 429, a 500 — is logged once
with the endpoint's host and the status and not retried: hammering a service that just said no is
how a deployment earns throttling it did not need, and the next offer gets an attempt anyway. A
status outside the set a push service answers with — a 3xx from whatever else holds that port —
gets that same line rather than falling between the cases, because an answer that goes unlogged is
a push that quietly did nothing. A failure with no status at all — the port that refuses, the host
that will not do TLS, the answer that never comes — is logged as the reason the HTTP layer gave,
with the request URL taken out of it: that layer writes the whole URL, endpoint included, into
every transport error, and it is the ordinary production failure rather than the odd one. The
endpoint's path is a bearer secret in its own right and never reaches the log; only its host does —
and a stored value whose host cannot be read is named there by a digest of itself, because "it did
not parse" is no reason to print a credential. What a push service *accepted* leaves one line of
its own, `push of the questions in conversation <id> (2 waiting): 1 of 2 subscription(s) accepted`,
because "the server never sent it" and "the browser was told and showed nothing" are otherwise
indistinguishable from this side, and that distinction is the first thing anybody chasing a silent
notification needs. The count is in the line on purpose: a retraction is a delivery too, and the
row closing is the one thing here that looks like nothing from the outside. A conversation with no
subscription stored logs nothing: nobody listening is the ordinary state of a server nobody has
subscribed from yet. A log that cannot be read is not a conversation with no questions: the send is
dropped with a line naming the conversation, because a guessed zero would take down a row that still
has a question behind it, and a bell that failed to ring is a smaller failure than a bell that stole
an answer.

**Events keep their own rows.** A fired timer or reminder sends
`{"kind": "timer" | "reminder", "title", "prompt", "conversation_id", "timer_id"}` and is tagged with
its own id, so events stack freely beside the question row and none of them replaces it: a kettle, a
stand-up and a question are three things one shelf shows at once. A payload this worker has never
heard of still shows something, under a tag of its own — an unknown `kind` is never folded into a
conversation's question row, because a row that swallowed it would report a count that excludes the
thing it swallowed and would be closed by a zero that never mentioned it. A future kind that *is* a
question says so by carrying `"kind": "question"` and a conversation id, and joins the row then.

**The implementation is this project's own, on purpose.** The plan for this ticket named
`golang.org/x/webpush` as the binary's third non-stdlib module. That module does not exist — the
vanity path 404s at its own discovery endpoint, and the module proxy has no such path either — so
the choice was between RFC 8291 (`aes128gcm`) and RFC 8292 (VAPID) written here and somebody
else's version of the same two RFCs; `github.com/SherClockHolmes/webpush-go` is the one that does
exist. This tree keeps the hand-written half, on standard-library crypto alone, and `go.mod` still
names two modules. What makes hand-written crypto carryable is the known-answer test below — the
specification's own worked example, run through the shipped functions — and it is worth saying out
loud what that implies for anyone tempted to swap a library in later: the interop tests here assert
things about the bytes `internal/push` seals, and the day a library seals them they prove nothing.

**The page.** `web/sw.js` carries three listeners. The `push` one sorts the payload into the two
categories: a `"question"` shows under `question:<conversation_id>` — one row per conversation, so
every question after the first replaces it — with sound only where no row stood, and a zero closes
the row instead of showing anything; everything else shows under a tag of its own, which is what
lets events stack. The `message` one is the page saying *this conversation is on a screen now*: it
closes that conversation's `question:` row and nothing else, so the events keep ringing while a
person reads the transcript. And the `notificationclick` one focuses a window already on that
conversation, moves one that is on another, and opens `/?c=<id>` when there is no window at all;
the boot honours that `?c=` ahead of `localStorage`, because the tap is the most recent thing this
person did to this app. The sound rule lives in the worker rather than the server because the server
cannot know whether a phone is looking at the conversation, whether the row was swiped away, or which
of two devices already has it up; the row is the thing with a 0 or a 1 to it, and the worker is where
the rows are. `web/app.js` asks in one of two ways: a permission this browser has
already granted is silently re-subscribed at every start (same endpoint, the server replaces the
row — which also re-news rotated keys), and an undecided one sees a *Turn on notifications for new
offers* button, because a permission prompt without a user gesture is a prompt browsers suppress.
A denied permission is an answer: no button, no prompt, nothing pushed, ever again. Before any of
that, one gate on the page says whether this browser can push at all — a secure context, a worker
that can be registered, a `PushManager`, and a `Notification` interface to ask anything about. An
engine missing one of those subscribes to nothing and raises nothing, because a browser with no
notifications is a chat, not an error: `TestPushSupportedGateFollowsTheShippedPage` runs that
function as shipped against each of those browsers.

**Two plain facts about reach.**

- **Apple shows nothing.** Apple lets no website subscribe to push unless its owner has
  registered a Website Push ID, which costs a paid Apple Developer Program membership and a
  certificate tied to it. This project has not done that registration, so on iPhone and on macOS
  Safari the subscribe call fails, the page says so in the console and carries on being a chat,
  and no notification will ever appear. Android Chrome and desktop Chromium are where this
  feature lives today; the browser-agnostic parts of the installed shell still work elsewhere.
- **Subscriptions are per origin.** A subscription belongs to `https://host:port` as much as to
  the browser: move the server to a new host, a new port, or from http to https, and every stored
  subscription speaks for the origin the browser left behind. The new page subscribes afresh the
  first time somebody opens it and presses the button; the old rows wither as the push services
  report them gone. The same holds for the keypair itself — moving `vapid.json` along with the
  data dir keeps existing subscriptions meaningful; leaving it behind does not.

**The smoke, recorded honestly.** The gate runs no browser — the container has neither Chromium
nor an Android device. What it runs instead starts from the specification rather than from this
codebase: `internal/push/rfc8291_test.go` reproduces RFC 8291's own worked example — one
encryption, every intermediate value, from the RFC's appendix, through the functions that ship a
notification — and pins the two key-derivation labels to the bytes the RFC publishes for them.
That is the check a reader written by the same hands as the sender cannot be, because sender and
reader can agree on a misreading; the push service cannot catch that either, since it carries the
bytes and answers 201, so the only symptom of a wrong key schedule is a phone that stays silent.
On top of it, a Node WebCrypto script decrypts a shipped `aes128gcm` body and verifies the VAPID
JWT with the crypto family the browser itself uses
(`TestNodeWebCryptoDecryptsOurPushAndVerifiesOurVAPID`), and the page's own subscription code —
`api`, `urlBase64ToUint8Array` and `subscribeToPush`, extracted verbatim from the embedded
`web/app.js` — runs against the real mux on localhost through a mock PushManager that mints its
subscription keys with real WebCrypto P-256 (`TestSubscriptionSmokeThroughThePageScript`). And the
worker's listeners run against the payload types the server actually marshals — not a copy of them:
the shipped `web/sw.js`, unmodified, driven under a mock that models the notification shelf as a
browser holds it, one row per tag, a show under a standing tag replacing it and `getNotifications`
looking a row up by tag. The mock is the point: a test that only watched `showNotification` being
called could not tell a replacement from a stack, and "one row per conversation" is a statement
about the shelf. It drives whole sequences rather than one push — a question ringing, a second
arriving and replacing it quietly, five leaving one row, a zero taking it down, opening the
conversation clearing that row and nothing else, a question after that ringing again, events
stacking through all of it and surviving the clear
(`TestServiceWorkerRingsAConversationOnceAndTagsItByTheConversation` and its neighbours in
`sw_push_test.go`).
Clicks are driven the same way: focus the window already there, navigate one that is elsewhere, open
`/?c=` when there is none. These are worth their weight because a worker reading `payload.offerId`
while the server writes `offer_id` is invisible on both sides separately, and a question row with an
empty tag is a stack of every question in every conversation instead of one row each.
The failure paths get the same treatment across the seam a fake cannot cross: the programmable
fake writes its own error strings, so `TestRealSenderTransportFailuresKeepTheEndpointOutOfTheLog`
drives the shipped `Sender` into a port that refuses, a host that will not do TLS, and a stored
value that is not a URL, and requires the log line to name the host — or the digest of a value with
no host — and never the path the endpoint carries. Everything between the page calling
`PushManager.subscribe()` and the row landing in `push_subscriptions.json` is thus executed, except
the browser itself, and no test here reaches a
real push service. The manual pass all this stands in for is five minutes on a device, and it is an
operator's job rather than this container's: the agent environment has no browser and no way to
install one, so nothing done here can produce that evidence. What it needs is below, and the RFC's
own example is the part of the coverage above that says a notification *could* arrive — a wrong key
schedule would quietly take that away, and nothing on the push service's side would show it.

**The hand pass, and what it needs.**

- **The origin.** `http://localhost:8090/` is enough: localhost is a secure context, so the worker
  registers and `PushManager.subscribe()` works with no certificate anywhere. Plain http to a LAN
  address is not one — there the registration fails, push is off, and the page carries on as a
  chat. Subscriptions belong to an origin, so a pass run at `localhost:8090` says nothing about
  `127.0.0.1:8090`, and moving host or port invalidates what was stored (see above).
- **The login.** With `auth.password_hash` set, the two subscribe writes want the session cookie and
  `X-Requested-With: fetch` like every other `/v1` write, so log in first. An anonymous page gets a
  403 and the button simply stays where it is.
- **The permission state**, which decides what the page does unprompted: `default` shows the *Turn
  on notifications for new offers* button, and pressing it is the only thing that raises the prompt;
  `granted` re-news the subscription in silence at every boot, so there is nothing to press — to
  watch the asking again, reset the origin's notification permission in browser site settings (or
  clear site data) first; `denied` hides the button for good, because a refusal is an answer.
- **The keys**, on the server side: `push.vapid_key_file` (empty means `<data_dir>/vapid.json`,
  minted P-256 at 0600 on first start and reused after), and `push.subject`, the contact every
  VAPID assertion carries — the built-in `mailto:you@example.com` is a placeholder. The start-up
  line names the key file in use. A server with no keys answers 503 on `/v1/push/public_key`, the
  subscribe fails, and the reason is in the page's console rather than the transcript.
- **What to look at, in order.** The row: one entry in `<data_dir>/push_subscriptions.json` (0600),
  its endpoint at the platform's push service. Then one offer — ask the model something that needs
  a decision, or post a source's `choice` event to `/v1/sources/events` with that source's token —
  and the notification: the conversation's title, the offer's prompt, one copy. The server's side
  of that moment is `push of offer <id>: 1 of 1 subscription(s) accepted`, or a line naming the
  push host and the status. Tapping it focuses the window already on that conversation, or opens
  one at `/?c=<id>`.
- **Reach, both ways.** No inbound port is involved at all — the server calls *out* to the push
  service — so this can be run from a laptop behind anything. The outbound half belongs to the
  platform: Android Chrome's endpoint comes from Firebase, and desktop Chromium needs its Google
  services working, which is one place it differs from a distro Chromium built without them. Safari
  and iOS fail at the subscribe call itself, for the reason in the paragraph above.

## Timers and reminders

The model can make an appointment with itself. `set_timer` asks the server to ring a label after
a duration; `set_reminder` asks it to ring at a named local date and time. When a deadline arrives
the server appends one line to the conversation log and notifies the phones. Both are the same
server-side schedule, not a shell `sleep`: the deadlines live in one file, they survive the
restart, and either can be cancelled by id — one list, one cancel path, one fan-out for both.

- **The four tools.** `set_timer` takes `{seconds, label}` with `seconds` in `(0, 86400]` — a
  positive duration to the farthest point out the server will schedule a countdown, one day — and
  answers the model with a minted id and the absolute UTC deadline, which is the pair the model is
  told to quote back. `set_reminder` takes `{at, label, zone?}`: `at` is the wall-clock time the
  person said (`2026-11-27T09:00`, seconds optional) and never an instant — an offset or a `Z` in
  it is refused, because resolving "their 9 am" into UTC is the server's rule to apply, not the
  model's arithmetic to guess. The resolved instant must land within `365 days` ahead of now and
  no more than `5 minutes` behind it: a past time is refused naming the instant, and anything
  beyond the horizon is refused naming 365 days — never truncated. The result names the resolved
  UTC deadline, the zone the time was read in, and where that zone came from. `cancel_timer` takes
  `{timer_id}` and answers with what it took out — saying *timer* or *reminder* — or refuses an
  id that never was or already fired — naming the id and which. `list_timers` takes nothing and
  answers with the conversation's pending timers and reminders, soonest first, each with its id,
  kind, label and UTC deadline, and with the zone and its source on a reminder. These run at the server: the calls, their results and the follow-up model call happen
  inside the turn, and the endpoint sees only the final answer. The exchange is in the log: a call
  that changed something — a set, or a cancel that took a row out — appends a `timer` entry
  between the person's message and the assistant's final words, carrying the event envelope
  (`timer_event` of `set` or `cancelled`, with `timer_id`, `timer_kind`, `timer_label` and
  `timer_deadline`, and on a reminder also `timer_zone` and `timer_zone_source`) and the tool
  result as its content — the same words the model heard. A read (`list_timers`) and a refused
  call changed nothing and log nothing: the record says what happened, not what was asked. A refusal — zero seconds, one hundred thousand seconds, an id nobody is
  waiting on — goes back to the model as the tool result naming the bound or the id, and the
  model turns it into an apology; the endpoint never sees a failure it could explain better.
  The loop is bounded at four result-to-call rounds: a model that answers every result with a
  fresh timer call is stopped, its last reply stands as ordinary text, and the log says the call
  was not run. Each continuation is asked with every round the turn has made — a model on its
  second round still sees the first timer's id and deadline, so it can name both and has no
  reason to set the same bell twice. An `ask_user` mixed in with timer calls outranks them: the offer is made exactly
  as it always was, the timers are not run, and the log names what was left unrun.
- **Zones, in one order.** A reminder's wall-clock time means nothing until a zone says which
  9 pm, and the precedence is fixed: a `zone` named in the call first — the override, for when the
  conversation makes another place right ("my flight lands in Tokyo, remind me 9am there") and
  reported in the result as the override it is; then the conversation's *device zone*, the IANA
  zone the person's browser reports with every message it posts (`timezone` in the body, read off
  `Intl.DateTimeFormat().resolvedOptions().timeZone`, recorded on the conversation's meta whenever
  it changes and is a zone the server can load); then UTC — named as UTC in the result, with the
  model told to confirm the moment with the person. The server's own machine `TZ` is never a
  candidate, and neither is `time.Local`, refused in both the override and the stored position. An
  override that does not load is refused by name rather than quietly resolved against the device;
  a device zone that stops loading (a tzdata fact changing underneath it) falls back to UTC, the
  fallback's own named route. The `(wall clock, zone)` pair resolves to the instant **once, at
  creation**; the stored zone is display after that — a later travel, a renamed zone, or a moved
  `TZ` never recomputes a stored deadline.
- **Daylight-saving edges, by rule.** A local time the fall-back clock shows twice (ambiguous)
  rings at the **earlier** occurrence — a bell a person has already heard cannot ring again, and
  the wrong-direction cost of ringing early is less than ringing an hour late; the result says so.
  A local time the spring-forward skipped (nonexistent) rings at the first instant after the
  jump, which is a minute their clock did show. In 2026: `America/New_York` `2026-11-01 01:30`
  happens twice — it resolves to `05:30 UTC` (EDT), not `06:30 UTC`; `Europe/Berlin`
  `2026-03-29 02:30` never happened — it resolves to `01:30 UTC`, which Berlin's clock read as
  `03:30`. The resolution scans the zone's real transitions; no synthetic offsets are involved,
  and the tests pin both examples plus `Europe/London` `2026-10-25 01:30` → `00:30 UTC` and
  `America/New_York` `2026-03-08 02:30` → `07:30 UTC`.
- **Ringing.** A fired row appends a `timer` entry through the store's locking path: role
  `timer`, `timer_event: "rang"`, and the envelope the set entry carried — joined to it by
  `timer_id`, the way an answer joins its offer by `offer_id` — so the front end can draw an
  event rather than a reply, and `Project` can close the round-trip against the set. The content
  stays the human-readable fired line:
  `timer-up: "<label>"` for a countdown, or
  `reminder-up: "<label>" (set for 2026-11-27 09:00 Europe/Berlin)` for a reminder — the wall time
  shown in the zone the person set it in, with `, fired 2h10m late` appended when a reminder rings
  more than a minute after its instant (the restarted scheduler ringing an elapsed row says how
  late it is rather than pretending to be on time). That one wording is the log line and the push
  body's `prompt` — the same function's output, so the two cannot drift. A log written before the
  envelope existed keeps its plain assistant `timer-up:` lines and its absent sets; nothing
  rewrites history, and both shapes read. The push body carries
  `{"kind": "timer" | "reminder", "title", "prompt", "conversation_id", "timer_id"}`: `kind` is
  how a phone distinguishes the two bells from each other and from an offer, whose body has no
  `kind` at all, and no offer field rides along. One notification per
  subscription; a subscription answering 404 or 410 is pruned, a failing one is left alone and
  not retried — a bell is one event, and a later re-send would ring it twice. With nobody
  subscribed the log line still lands and the push path says nothing.
- **Persistence.** `<data_dir>/timers.json` — mode 0600, rewritten atomically through a temp
  file and rename, the push registry's discipline — holds one row per timer or reminder: `id`,
  `conversation`, `deadline` (UTC), `label`, `fired`, `kind` (`timer` or `reminder`; a row
  written before reminders existed carries no `kind` and reads as a timer, and a row of no kind
  this server cannot name starts the schedule empty with a warning, like any other damage), and on
  a reminder row also `zone` and `zone_source` — the zone the instant was read in and whether the
  call, the device, or the UTC fallback supplied it, stored for display and audit and never
  re-applied. A restart resumes against the stored
  deadlines, not fresh durations: two minutes spent of a five-minute timer before the crash are
  two minutes gone after it; a deadline that passed while the server was down fires as the
  scheduler starts, once; and a `fired: true` row is dropped at the load and never rings. The
  mark is written before the append and the notification, so the one crash in between loses a
  notification rather than duplicating one.
- **Deleting.** Deleting a conversation removes its pending timers. A timer racing the delete
  anyway — due, and the directory gone when it appends — is dropped in silence: no resurrected
  log, no notification, no line. Cancelling a timer whose conversation is gone is the same quiet
  no-pending-id refusal.

## Tickets (orc.ai)

The mailbox is a phone into somebody's work, and much of that work lives in orc.ai: tickets opened,
assigned, merged, dropped. With `orcai.base_url` set, the model can do that work from an ordinary
conversation, through tools discovered from the orc.ai operator endpoint rather than typed into
this repository: the endpoint's own `tools/list` is the ticket tools, **named exactly as the
endpoint names its commands** — `task_create`, `complete`, whatever it offers the day it is asked —
so an endpoint that gains a command gains it here with no rebuild, and an endpoint that renames one
takes the old name away.

- **What a turn does with them.** A ticket call is a server-run call, routed the way a timer call
  is: the call is made here, its result goes back to the model as a tool result, and the model
  answers afterwards in the same turn. `ask_user` still outranks it — a reply that asks the person
  a question *and* calls `complete` makes the offer and leaves the ticket where it is, and the log
  says so — and ticket calls share one round budget with timer calls, so a model stuck in a
  tool-call loop ends at the same four rounds either way.
- **Prose, not payloads.** The result the model hears and the line the log keeps are the same
  human-readable sentence: `complete` opens with its verdict — merged, or not merged and why, with
  the project's own checks under it — and nothing else about orc.ai's reply shape survives into
  the conversation. Raw JSON from the endpoint never reaches a phone.
- **Refused before a byte leaves.** Two of the endpoint's commands, `projects` and `agents`, are
  read at start and re-read occasionally; an endpoint that lists neither is refused as an orc.ai
  at all, because the guardrails are what they feed. A call naming a project the person does not
  operate, or an agent the named project does not run, is refused locally, with the real choices
  listed, and the refusal says plainly that nothing was sent. An endpoint without the two catalog
  commands would make that refusal impossible to honour, which is why it is not connected.
- **Once is the rule.** A ticket call is made exactly once and never retried, `complete` and
  `task_remove` least of all: a write that failed on the wire may have landed anyway, and repeating
  it on a model's second breath would do orc.ai's work with nobody's authority. Failures arrive as
  prose carrying orc.ai's own reason and the instruction not to send it again.
- **Nothing changes without a person.** The named reads — `status`, `task_show`, `watch`, `agents`,
  `project_list`, `file_read`, `file_grep` — run free; every other command, including ones this
  client has never seen, stops before it runs. The model gets a tool result opening `not executed`
  naming the tool, the turn answers on without waiting, and the ask lands in the conversation's
  own meta: tool, exact arguments, project/ticket ref, created, deadline (`approvals.ask_expiry`,
  30 m by default), state. It survives a restart and dies with the conversation, and a reconnecting
  client reads the outstanding ones straight from `GET /v1/conversations/{id}`. What the model is
  told says only that: the ask waits, its id, and that only the person can allow it — never a
  prompt that appeared or a notification that rang, because a sentence claiming somebody's screen
  showed something is a lie whenever nobody is looking, and a model that believes a prompt is up
  waits for an answer that was never asked for. And the ask arrives without anybody refreshing:
  a turn streaming to an open page writes the new ask as a `{"pending_ask": ...}` line on that
  very reply stream — the same record `meta.pending_actions` holds, at the moment the gate writes
  it — and a phone with the app closed gets one Web Push bell for it (see "The sending" under
  "Storage, notifications, auth").
- **Deciding is a person's route.** `POST /v1/conversations/{id}/pending/{action}/decision` with
  `approve` or `decline` — the guarded, person-authenticated surface only: no tool dispatches
  there, the source-token surface does not carry it, and a model's "yes, approve it" is a sentence,
  not an approval. Approval runs exactly the stored arguments — the record is settled and its
  result becomes a conversation line; a changed field is a different action needing its own ask.
  One decision wins per ask (a second is refused), an expired one is not runnable by anyone (410,
  and the conversation hears it went stale), and an ask allowed but left mid-flight by a dying
  process is said at startup, not re-sent.
- **Standing allows, with a floor.** `POST /v1/conversations/{id}/grants` (and `DELETE` to undo)
  allows one tool for the rest of that chat, visible in the transcript; `complete` and
  `project_add` — plus whatever `approvals.never_grantable` adds — can never be granted, and an
  addition to that set outranks a grant made before it. The endpoint's own `tools/list` annotations
  can only tighten this: `destructiveHint: true` forces an ask even for a named read, and a
  `readOnlyHint: true` on a known write changes nothing and is logged as the contradiction it is.
- **Starting without it.** An unset `orcai.base_url` is not a mistake and passes; the start logs
  one line saying orc.ai is not configured and the ticket tools are not offered. An endpoint that
  cannot be reached or put to use logs one line naming it and the reason, and starts the same way:
  the chat does not depend on the ticket desk. A token file that exists but cannot be trusted —
  not mode 0600, or empty — is different: that is a config mistake with an answer, and the start
  refuses it before the listener opens.

## Projection for the model

One pure function — `transcript.Project(entries)` — turns the log into the messages of one model
call. It does no I/O and reads no clock, no config and no package state, so the same log projects to
the same messages every time, byte for byte once marshalled. That is what keeps a pinned
conversation's prefix cache warm; a projection that reshuffled anything would rebuild the prompt
every turn and show up as unexplained slowness rather than as a bug.

- `user` and `assistant` entries pass through in log order. A reply cut off by a disconnect
  (`incomplete`) passes through as ordinary assistant text.
- An offer projects as **two completed tool round-trips**, so a model reading the transcript has no
  live question to re-handle:

  ```
  assistant  tool_call ask_user   {source:"orc.ai", prompt:"How should I finish run 7c4eacc0?",
                                   options:[{id:"merge",name:"Merge"},
                                            {id:"back",name:"Send it back",detail:"needs the fixture"}]}
  tool       "Send it back"
  assistant  tool_call carry_out  {choice:"back"}
  tool       "Sent back with the fixture fix; run 7c4eacc0 queued again."
  ```

  `ask_user` and `carry_out` are the only two names emitted, in one place. The call ids are
  `call_<offer id>` and `carry_<offer id>`, and the pick's result is the option's name and nothing
  else. `source` is the entry's `author` with the `token:` prefix dropped, so the truth of who asked
  is inside the structure rather than in a prose label; it is absent for a question the model asked
  through its own `ask_user` tool (`author: app`).
- Three cases for an offer, and the entries stay in the log untouched in all of them:
  - **answered** — `ask_user` and its result, plus the `carry_out` pair when the source's report is
    in the log. An answer with no report is one pair, never a half-built second one.
  - **superseded without an answer** — `ask_user` and the constant `(no answer)`. It says the
    question was asked and nobody answered, which is true, and never poses as an answer.
  - **still live and unanswered** — no message at all. It is on the screen, not in the history, and
    omitting it is what keeps the transcript valid when the person types something while an offer is
    pending. Which offer is live is read from the log: the last one, unless it has been answered.
- A timer event is a round-trip the same way, and closed by the same helper. A set entry with no
  rang reads as a closed `set_timer` (or `set_reminder`, by the entry's kind) pair at the set's
  position — pending, with the scheduler's confirmation as the result, so a compacted handoff still
  sees the owed bell from the log alone. A set with its rang contributes once, at the rang's
  position, closed by the fired line. A cancelled entry is its own closed `cancel_timer` pair. The
  call ids are `timer_<timer id>` and `cancel_<timer id>`, beside `call_<offer id>` and
  `carry_<offer id>`. A rang with no set half, or an old plain assistant `timer-up:` line, reads on
  as assistant text: never an open call, never dropped.
- The source's report on a choice is the entry carrying that offer's `offer_id`. It has to be: the
  answer used up `answer_to` for that offer, since one answer per offer is accepted.
- Each pair sits at the position of the entry that completes it — the answer's, or the report's.
  The old rule repeating the question immediately before its answer is gone: the `tool_call_id` is
  the linkage, so duplicating text to keep a question and its answer adjacent is not needed.
- Every `tool_calls` message is followed immediately by its result. One helper builds a pair, and a
  test asserts the invariant by walking every projection the table produces.
- A log that does not say what it means is an error naming the entry and its seq: a role outside the
  four this version defines, an `answer_to` or `offer_id` naming no offer, an offer with no id, two
  offers sharing one, a report on an offer nobody answered, and a timer entry with no id or an
  event name outside `set`, `rang` and `cancelled`.
- The UI renders each question once, by offer id: one block per offer, its answer drawn inside it
  rather than as a line of its own (see "Chatting in a browser").

## Models

`internal/model` is the whole of the router wiring: one OpenAI-compatible
`POST {router.base_url}/chat/completions` per turn — waited, or streamed as SSE when the caller
asked for it — preceded by one `GET {router.base_url}/models`. Base URL, default model, timeout and API key arrive from
config and nowhere else — the address of the router a deployment talks to is not a fact the
source gets to know. Default model comes from config; a conversation can override it with
`meta.model`, which changes which model is called and whose `n_ctx` the turn is measured
against. A failed turn names the model it was actually made for, in the log line and in the
error, so a conversation on its own model is never reported against the deployment's default.

- The request carries the conversation id as `prompt_cache_key`, the way agents already pin to a
  slot: a conversation keeps its place in the router between turns and shows up in its session and
  in-flight counts. The router answers with `X-Local-Router-Session-Source` saying what pinned the
  session, and the first reply of each conversation has that logged — once per conversation, since
  a key that pinned nothing means the whole prompt is repaid every turn and the second identical
  line says so at twice the volume. A reply carrying no such header is logged too: the case that
  needs saying is the one where the cache key did something the router ignored.
- The context length is the router's, read from `meta.n_ctx` on the entry for the model about to be
  called. An entry with no usable `n_ctx`, and a router that does not carry the model at all, are
  refused at start naming the entry, and again on the call. `model.max_context_tokens` is a working
  window and not an override: the smaller of the two decides, and a window wider than the model
  holds is a mistake that is never reached. What is done with the window is under "Compaction".
  Nothing here estimates tokens or cuts a prompt.
- Every call's system message carries one line written by the server:
  `Current UTC time: 2026-02-11T09:30Z`. Without it "in five minutes" is a guess; with it the
  model can turn the phrase into `set_timer`'s seconds. The line moves by the whole minute, so
  the prompt cache is broken by it once a minute and not once a second. With a configured prompt
  the line rides on the end of it; with no prompt configured it is the whole system message —
  the time is never withheld, because a deployment with no prompt is exactly the one where a
  timer would otherwise be anchored to the model's memory of a training date.
- An ordinary turn declares five function tools, in this fixed order — `ask_user`
  (`{prompt, options: [{name, detail?}]}`) and the four timer tools of "Timers and reminders"
  above, `set_timer`, `set_reminder`, `cancel_timer` and `list_timers` — with
  `tool_choice: "auto"`, and declares no
  `reply` knob: a model able to answer a question has no reason to ask one. The fixed order is
  the prompt cache's: a reshuffled declaration invalidates every conversation's prefix. A reply
  with `finish_reason: "tool_calls"` naming `ask_user` (alone or beside a timer call) becomes a
  `choice` entry with a minted `offer_id` and minted option ids, and the endpoint answers
  `{"offer": ...}` instead of `{"entry": ...}`. The upstream call id is not stored:
  `transcript.Project` pairs a call as `call_<offer_id>`, and a second id for one pair is a fact
  that can only fall out of agreement with the first. Arguments that do not parse, `options` with
  nothing in them, no prompt text, or a call naming some other function append an ordinary
  `assistant` entry holding the raw content and arguments and log the conversation id: a model that
  misfires is worth finding afterwards, not worth losing the turn over.
- A streamed call sends `stream: true` plus `stream_options.include_usage` — without the second a
  streaming reply carries no usage — and hands every content delta to the caller as it arrives.
  The `Reply` it returns at the end is the waited call's shape: `Content` is the deltas as they
  concatenated, `ToolCalls` are assembled from the fragments by index, and the usage chunk's
  `prompt_tokens` is the same figure the waited reply would have carried. `[DONE]` is the only
  attestation that a stream ended: a body that stops without it is `ErrUpstream`, never a short
  success, and an error from the delta callback — a person who hung up — comes back unchanged so
  the caller can tell it from a router's. The caller's context is the upstream request's: hanging
  up mid-stream cancels the router's call, not just the waiting.
- `usage.prompt_tokens` is stored on the conversation meta as `last_prompt_tokens`, replacing the
  previous value, and returned with the turn. It is the only token count kept and it is the
  router's number rather than an estimate of one.
- A refusal whose wording can only mean a context length is `model.ErrContextOverflow`, and the
  endpoint answers 502 with `context_overflow: true`. The recognition reads whole phrases —
  llama.cpp's `server_context_full`, its "exceeds the available context size" sentence, the OpenAI
  `context_length_exceeded` code — and never a bare `n_ctx`, `context_length` or "too many tokens":
  a rate limit says the last of those, a parameter complaint can say the other two, and a false mark
  would make compaction shorten a conversation that fitted. An unrecognised
  refusal is an ordinary failure, which costs a retry and no history.
  Any other 4xx, 5xx, timeout or cancelled caller is `model.ErrUpstream`, and the endpoint answers
  502 naming the conversation and passing the router's own sentence through as `detail`. A failed
  turn appends nothing: what the router did is a fact about the router, and the log is the
  conversation's.
- `router.api_key` is optional. Empty sends no `Authorization` header at all; set sends
  `Bearer <key>` with every call to the router's API root, the model list included, since a router
  that protects its completions often protects its list too. The key is cut out of anything the
  router says back — including a router that quotes the key inside its own error message — before
  that text reaches a response body or a log line.

## Compaction

A conversation that has filled its working window is carried on to a new one by a handoff: one
model call that reads the whole projected history and writes a short summary, which becomes the
first entry of the new conversation. `internal/compact` holds it — the strategy that asks for the
handoff, and the cut-over that writes what comes after it. `internal/server` decides when.

- `compaction.method` picks the strategy and defaults to `tool`. `tool` sends one request carrying
  the projected history, declares exactly one function `compact` taking `{summary: string}`, and
  pins `tool_choice` to that function so the answer cannot arrive as prose; the handoff is the
  `summary` inside the call's `arguments`. `text` sends the same history, declares no tools and
  sends no `tool_choice` at all — neither key present, not empty ones — and the handoff is the
  assistant's `content`. Neither offers `ask_user`: an offer offered to a summariser is a question
  with nobody there to answer it, and a model that invents the call anyway is ignored rather than
  answered.
- The handoff is asked for in a fixed shape — `doing:`, `done:`, `in the middle of:`,
  `open questions:` — in under 500 tokens, facts over retelling. One over the cap is stored as it
  stands and said once, naming the conversation: the text a conversation opens with stays the text
  its model wrote, and the tail is exactly what a cut at 500 would remove.
- **Why `tool` is the default, and what that was measured on.** A forced `tool_choice` is not
  honoured the same way by every OpenAI-compatible backend, so this is a claim about a router and
  not about the wire format: on the deployment this application is developed against, the named
  object form (`{"type":"function","function":{"name":"compact"}}`) **is** honoured — measured on
  `Qwen3.8-Flash-Next` on 2026-12-24, the compaction call came back `finish_reason: tool_calls` with
  `arguments.summary` holding exactly the four labelled lines, and the same history with no tools
  offered at all answered in prose in the same four lines. Both halves are re-checked by
  `./check.sh`, which fails and says to switch to `compaction.method: text` on a router that
  ignores the named form rather than leaving it to surface as a conversation that could not be
  carried on. The address of the router that answered is deliberately not in this file; the model
  and the date are, because those are what a renewal can disagree with.
- The same measurements recorded two things about that router worth stating rather than
  quietly working around, both of them about `usage`:
  - the tools declaration is charged to the prompt. One history measured 673 prompt tokens asked
    with `compact` declared and 338 with nothing declared, so switching methods saves about a
    third of a compaction call's prompt and nothing else — the compaction is not charged against
    the conversation's own `last_prompt_tokens` either way.
  - `usage.completion_tokens` counts more than the text that gets stored, because the model
    reasons before it answers and this router counts those tokens: 334 reported for a summary of
    roughly 176 tokens, 977 for one of roughly 101. So `meta.compaction.handoff_tokens` is an
    upper bound on the stored handoff rather than its length, and **the over-cap line can fire
    about a handoff that is nowhere near 500 tokens of text** — expect it on a reasoning model,
    and read it as "this call wrote a lot", not as "the summary is too long". The number stored
    is still the one the 500-token request was asked against, because it is the router's count of
    what it charged; the correction, if the noise ever matters, is
    `usage.completion_tokens_details.reasoning_tokens`, which this router reports and this
    application does not read.
- The cut-over is outside the strategy and is four steps: create a new conversation, write the
  handoff as its first entry, set the child's `meta.continues` to the old id, set the old
  `meta.continued_by` to the new one. The child inherits owner, model and the old title exactly as
  it stands — a name is fixed at creation, so a long chat keeps its place in the list across the
  cut-over and `meta.continues` is what says one conversation follows another — and records
  `meta.compaction` as `{method, from_prompt_tokens, handoff_tokens}`: the method that wrote the
  handoff, the old conversation's own `last_prompt_tokens`, and the handoff's length as the
  compaction call's `usage.completion_tokens` reported it. All three are always in the stored meta,
  zeros included — a turn that overflowed before any call of it reported a length has no earlier
  number to copy, and a key left out would read as a record that was never made rather than as a
  measurement that came out at nothing. Both pointers come back from
  `GET /v1/conversations/{id}`, so the lineage is walkable from either end.
- Compaction appends nothing to the conversation it reads. Its log, its seq counter and every other
  meta field are what they were, apart from the one pointer: the old conversation still projects
  exactly as it did before it was carried on, and the whole history is two logs rather than one
  rewritten one.
- Two refusals happen before anything is asked of the model, and create nothing. A conversation with
  a live offer is not compacted, and the refusal names the `offer_id` — that answer lands in the old
  conversation, so a choice somebody is making would end up belonging to no history that continues
  anything. A conversation that already has a child gets no second one: the refusal names the child
  that exists rather than writing a fresh handoff and orphaning the first. One conversation is cut
  over one at a time, so that second rule holds of two turns that cross the threshold together and
  not only of two requests made one after the other — without the lock both would read "no child
  yet", both would pay for a handoff, and the loser would leave a child no parent names. Two
  different conversations are cut over in parallel; the lock is per conversation.
- The handoff is stored text, never recomputed. Projecting a new conversation twice gives
  byte-identical messages, and gives the same ones after the old conversation went on talking,
  because the child's history is its own log.
- The trigger runs after a reply is appended, never instead of it. Once `last_prompt_tokens` passes
  0.8 of the working window for the model the next call will use, the conversation is carried on and
  the turn's response reports `compacted_into`. The fifth left over is room for the handoff call
  itself, whose prompt is the whole conversation: measured against the window it exists to relieve,
  compaction would overflow on the way to fixing an overflow. A turn already stored is not taken
  back because its compaction failed — that is a log line, and a turn that happened.
- A call the model refused for want of context is compacted once and retried once. The retry is
  asked of the new conversation — whose whole history is the handoff — plus the message that was
  being posted, and the turn is stored there; the old conversation never received it, because this
  happens before anything is appended. A retry that retried would turn one refused request into a
  loop against the router, and a conversation that overflows on its own handoff has a window smaller
  than the shortest summary of itself, which is a fact about the window. If the cut-over or the
  retry fails the caller keeps the overflow refusal it came with, mark and all: "compaction did not
  work" is a worse and less true reason than the one the router gave.
- Nothing to measure against is nothing to compact: a model entry that reported no usable length
  reaches the trigger with no working window and is never carried on. When `model.max_context_tokens`
  is unset the window is the model's whole `n_ctx`, so the line a conversation gets cut at is
  0.8 × `n_ctx` — and that is logged once per model, because a threshold nobody set is a decision
  somebody else made.
- **A source keeps appending to the old conversation.** `compacted_into` is a report, not a
  redirect, and `conversation` in the same response names whichever conversation the entry being
  handed back was stored in; neither changes where the next request goes. Re-pointing a session key
  renames the conversation that already holds it and moves no source anywhere, so a source holding
  an id keeps posting to the conversation it has — it is answered from the old log and stored
  there, next to the entries the handoff summarised — and
  when that log overflows there is nothing left to do with it, because that conversation already has
  its one child and the refusal says so. The lineage is on both metas precisely so a later ticket
  can move a source; who moves, and when, and what the source is told, is that ticket's decision.

## Storage, notifications, auth

- `data_dir` holds a JSONL log per conversation plus `meta.json`. Inside the image it is `/data`,
  which is a volume: what is written there outlives the container, and nothing else in the image
  is writable by the user the server runs as.
- Web Push delivers the questions and the events — keys, subscriptions, sending and the Apple
  caveat are under "Receiving notifications". It needs VAPID keys and a secure context: HTTPS, or localhost during
  development.
- One user. The app has its own login; sources use bearer tokens.
- **The login.** `orc.man passwd` reads a password and prints its bcrypt hash, and the config
  takes that hash as `auth.password_hash` — or as `auth.password_hash_file`, naming a file that
  holds it, for a deployment keeping secrets out of the config file itself. A clear
  `auth.password` key is refused whatever follows the colon, including nothing at all: a hash is
  the only value that loads, and the refusal names the keys and the tool. `GET /login` serves
  the form from the same embed as the app; `POST /login` checks the typed password against the
  hash with bcrypt's constant-time comparison and, for the right one, sets the
  `orcman_session` cookie — `HttpOnly`, `SameSite=Strict`, `Path=/`, `Max-Age` thirty days, and
  `Secure` whenever the request arrived over TLS: directly, or according to the proxy when
  `server.trust_proxy_headers` is true. The session itself lands in `data_dir/sessions.json`
  (mode 0600): one entry per browser holding only the SHA-256 hash of that browser's session id
  beside its expiry, so a restart signs nobody out, `POST /logout` clears the asking browser's
  cookie and drops only its entry, and the other devices never hear about it.
- A wrong password is a 403 that creates no session and says one sentence — the same whether a
  user "exists" or not, since there is one user and login is off without a hash; five failures a
  minute from one address and the endpoint answers a plain 429 before looking at the password
  again. The window is in memory only: a restart clears it, which is the right way round.
  Behind a trusted proxy the address counted is the first `X-Forwarded-For` (or `Forwarded`
  `for`), because RemoteAddr is then the proxy; untrusted, it is RemoteAddr and forged headers
  change nothing.
- State-changing `/v1` calls additionally require `X-Requested-With: fetch`, which `web/app.js`
  sends on every request. A cross-site page can do neither half: an HTML form cannot set that
  header — no browser will send it as a CORS safelist value — and will not carry a
  SameSite=Strict cookie there either. The two guards are deliberately redundant: a refusal that
  needs both the browser and the header to be lying is worth the one extra header.

## Not in this version

Offer expiry, multi-select, free-text answers, multiple users, editing history (a whole
conversation can be thrown away — see `DELETE /v1/conversations/{id}` — an entry inside one cannot),
search, retention, offline use, and repointing a source at the conversation a compacted one was
carried on to — see "Compaction".

## Status

HTTP server: `GET /` — the chat app, embedded from `web/` at build, its manifest and its service
worker beside it (see "Chatting in a browser") — and `GET /health` — `ok` plus the data dir it
opened, the default model, the scheme the request arrived on and whether proxy trust is on
(`ok data_dir=./data model=… scheme=http proxy_trust=false`, and it answers without a login,
beside `/login`, so the line is readable before anyone has a session) — graceful
shutdown on SIGINT and SIGTERM, and the conversation API under `/v1` described below. A request
path carrying `.` or `..` segments is 404 before routing rather than cleaned into another path and
redirected there: the static handler serves what the build embedded, under exactly the names the
build gave it, and nothing else.

Config file: `-config <path>`, or `ORCMAN_CONFIG`, default `~/.config/orc.man/config.yaml`
(`$XDG_CONFIG_HOME` respected). A file that does not exist is not an error, so the server starts
with no config at all. The repo's own `./config.yaml` belongs to the orc.ai harness and is never
read by this app.

```yaml
server:
  listen: 127.0.0.1:8090            # -listen, or ORCMAN_LISTEN
  data_dir: ./data                  # created 0700 on start
  trust_proxy_headers: false        # read Forwarded / X-Forwarded-Proto only behind a reverse proxy
auth:                               # one login, as a bcrypt hash — `orc.man passwd` prints it;
  password_hash: ""                 # a value here, or the file named below, or no login at all —
  password_hash_file: ""            # and no login is a loopback-only state (see below)
router:
  base_url: http://127.0.0.1:8000/v1  # local-router's OpenAI root, path included: the calls
                                      # go to {base_url}/chat/completions and {base_url}/models,
                                      # so the suffix belongs to the value. Or ORCMAN_ROUTER_BASE_URL,
                                      # for a caller with no file to mount - a test, a one-off
  api_key: ""                         # sent as a bearer token when set; a router that does not ask wants it empty
model:
  default: Qwen3.8-Flash-Next
  system_prompt: ""                 # the opening text of the one system message when non-empty;
                                    # the server always appends a `Current UTC time:` line, see
                                    # "Models", and sends that line alone when this is empty
  timeout: 60s                      # one call, dial to last byte; written 90, 90s or 1m30s, and 0 means the default
  max_context_tokens: 0             # working window; 0 leaves a conversation the router's whole n_ctx
compaction:
  method: tool                    # tool | text: how a handoff is asked for, see "Compaction"
delivery:
  attempts: 6                     # retries after the immediate first attempt, doubling from 15 s;
                                  # 0 means one try and then held, see "Choices"
push:
  vapid_key_file: ""              # the VAPID keypair; empty means <data_dir>/vapid.json, minted
                                  # on first start and never rotated silently, see "Receiving notifications"
  subject: mailto:you@example.com # the contact VAPID tokens carry as `sub`; replace it in production
orcai:
  base_url: ""                    # the orc.ai operator endpoint whose commands become the ticket
                                  # tools; empty means orc.ai is not used, see "Tickets (orc.ai)"
  token_file: ""                  # a file holding the bearer token for that endpoint, mode 0600
                                  # or the start is refused; the token itself never goes in this
                                  # file — an orcai.token key is refused, unread, as a mistake
approvals:
  ask_expiry: 30m                 # how long an unanswered ask to run a changing tool stays runnable;
                                  # unset means 30m, and a decision past the deadline answers 410
  never_grantable: []             # extra tools no per-conversation allow may cover, beside the
                                  # built-in complete and project_add; the list adds to that set
                                  # and can take nothing from it
```

Precedence is flag, then environment, then file, then built-in default. One YAML document per
file, and unknown keys are an error naming the key, so a typo cannot sit unnoticed in a model
name. An empty value for a key leaves that key's default in place — `timeout: 0` included, which
is a duration that means nothing rather than one that means wait forever. `delivery.attempts` is
the one key where a written 0 is not an empty value: there, 0 is a thing to ask for, the immediate
attempt and then `held`.

`router.base_url`, `model.default` and `model.timeout` are what every call needs, so a wiring
missing one is refused at start with an error naming the key to edit, before the data dir is made.
`compaction.method` is refused the same way when it names neither of the two methods — the key and
both values are in the error — because a method nobody wrote does not get to run as some other
method, and the shape of a handoff is a slow way to find out which one a deployment ran. So is
`delivery.attempts` outside its bounds — negative, or past 20 — naming the key and the value: a
negative count is no ladder at all, and past the seventh retry every wait sits at the ten-minute
ceiling, so it is the count alone that decides how many hours an answer that has failed seven
times goes on poking an endpoint which refused it. The count is bounded rather than the ladder left
to run for a week; 20 is about two and a half hours of trying.
What can be missing is worth stating plainly: no config file clears a built-in default, since an
empty value leaves the default standing. A server started with no config at all therefore calls
`DefaultRouterBaseURL` with `DefaultModel`, and the start-time refusal fires on an empty value that
arrives some other way — a `config.Config` assembled in code, or a default changed to empty.
Letting a file say "there is no router" means dropping those defaults, which changes what
`devenv shell run` does, and is a decision about this loader rather than about the model wiring.

A router that answers while carrying no usable `meta.n_ctx` for the default model is
refused too, naming the model entry, because a typo in a model name otherwise surfaces as the first
message somebody posts failing. A router that answers nothing at boot is not refused: that is a
router still starting, or one not reachable from where the app started, and the same read happens
again on every call, where the absence of an answer is a failed turn.

`listen` defaults to loopback. A server others can reach does not start without a password:
binding beyond loopback — or setting `server.trust_proxy_headers: true`, which means a reverse
proxy forwards the public to it, so the bind address is no longer the test — is refused at start,
and the refusal names `auth.password_hash`, `auth.password_hash_file` and `orc.man passwd`. This
replaces the no-login warning this ticket used to log on such a start; a loopback start with no
password still just starts, because that is one user at their own machine.

`server.trust_proxy_headers` decides whether `Forwarded` and `X-Forwarded-Proto` are read at all:
for the cookie's `Secure` flag, for the scheme `/health` reports, and for which address the login
throttle counts. False is the safe answer and the default: a client cannot claim `https` to a
plain-http listener and be handed a cookie it would then only send to a real one.

`orcai.base_url` and `orcai.token_file` are the whole of the orc.ai wiring, and the token belongs
on the second one only. `orcai.token_file` must name a file that exists, holds a non-empty token,
and is readable by nobody but its owner — mode 0600, checked rather than hoped for, because a
readable token is a published token and the file's mode is the only promise about it a config
loader can keep. Writing the token into the config itself is refused the same way a typo is: an
`orcai.token` key is an error before the file is decoded, naming the key and pointing at
`orcai.token_file`, because a key that would hold the secret in the clear is the one key this
server will never read, and it should not survive the edit that introduced it. Both keys empty —
the default — is orc.ai simply not configured: no request is ever made to any orc.ai, and the only
trace is the start's one line saying the ticket tools are not offered. See "Tickets (orc.ai)".

`data_dir` is created 0700 and holds `orc.man.lock`, removed on clean exit, so a second server on
the same data dir refuses to start and reports the pid in the lock instead of working on the same
conversations. No `SIGHUP` reload: restart to change config.

`internal/store` holds the storage half: `<data_dir>/conversations/<id>/{log.jsonl,meta.json}`
behind `Create`, `Append`, `Read`, `List` and `Delete` — the last removing a conversation's whole
directory in one `RemoveAll` under that conversation's own lock, trashless and unrecoverable — with
the entry schema (`store.Entry`) and `meta.json` (`store.Meta`) defined there for the other tickets
to refer to. A process crash is handled: a
line either ends with its newline or is dropped and keeps its seq out of circulation,
`meta.json` is replaced by rename so a reader sees the old one or the new one, and the first
answer to an offer wins. A machine crash is weaker, because the log append is not fsynced the
way the meta is: a success means the line reached the operating system, not that it outlived a
power cut. The trace one leaves is a seq gap, or an answer whose line was lost and so is
accepted a second time. A conversation whose `meta.json` cannot be read is reported by `List`;
one whose log has an undecodable line in the middle fails `Read` and `Append` rather than
reading back short. Neither is quietly repaired, and a damage reason or a returned error may
name a path in the store, so both are for the log: the id is what a person should see. Text is
taken as text: bytes that are not valid UTF-8 are refused, never rewritten into something else.
`internal/server` is the JSON API over it, mounted at `/v1` on the mux `main.go` builds: `POST
/v1/conversations` opens one (a body with no `title` gets a generated name — three lowercase words
drawn once at creation from the read-and-editable lists in `internal/naming`, stored in `meta.Title`
like any other title and never regenerated; a `title` the caller brings stays authoritative; owner
`app`), `GET /v1/conversations`
lists rows `{id, title, updated, last}` newest-touched first, `GET /v1/conversations/{id}` returns
`{meta, entries}` in `seq` order, and `POST /v1/conversations/{id}/messages` appends a message and
replies to it — `author` set by the server to `app`, never taken from the body. The body may also
carry `timezone`: the IANA zone the poster's clock reads, which the page reads off `Intl` and sends
with every message. A zone this server can load is recorded on the conversation
(`meta.device_zone`) as the zone `set_reminder` resolves against when its call names none; a name
it cannot load is refused with a log line and the previous record stands, and the message is
answered either way. `POST
/v1/conversations/{id}/answers` is the person's other write and carries the two ids of a choice;
`POST /v1/conversations/{id}/pending/{action}/decision` is the third, and the only door to a waiting
tool call — `approve` runs exactly the stored action, `decline` buries it, and neither the source-token
surface nor any model tool reaches it (see "Tickets (orc.ai)"). `POST /v1/conversations/{id}/grants`
and `DELETE /v1/conversations/{id}/grants/{tool}` stand one tool up for, or drop it from, the rest of
that chat. `POST /v1/offers/{id}/redeliver` is the held delivery's manual retry, named by its offer id alone.
`DELETE /v1/conversations/{id}` throws one conversation away for good: 204 with no body — there is
nothing left to describe — 404 for an id that names no conversation or cannot be one, and 409 naming
the reason while a model turn runs in it or another delete holds it. The removal is one `RemoveAll`
of the conversation's directory under that conversation's own store lock, so a writer holding the
lock finishes first and a later `Append` reads the absent meta and refuses rather than writing into a
conversation being destroyed; a delivery still on the wire when it lands writes nothing back, warns
once, and never retries, because its record lived in the deleted meta. There is no trash copy, no
tombstone and no undo: a later source event behind the same session key opens a fresh conversation,
because nothing survives that could tell it an older one existed. The id's shape is checked before
any path is built, so no id can aim the removal outside the store root.
`GET /v1/push/public_key` hands out the VAPID key a browser subscribes with, and `POST
/v1/push/subscribe` and `DELETE /v1/push/subscribe` keep the list of subscriptions the questions and
events get pushed to (see "Receiving notifications").
`POST /v1/sources/events` is a source's, and carries the event protocol of `choice` and `outcome`.
`POST /v1/sources/sessions/repoint` is a source renaming its own key for one of its conversations
(see "Sources"). `POST /v1/sources/conversations` and
`POST /v1/sources/conversations/{id}/messages` are the same two writes as the person's, behind a
bearer token, with owner and author `token:<name>` from the
token that presented it instead of `app` (see "Sources" and "Choices"). Content is trimmed,
non-empty, at most 32 KiB (413 names the limit) and stored raw: the front end escapes at render
time, so an `<img src=x onerror=alert(1)>` round-trips byte-identical. The message and the reply
arrive together — the projection of the log, one model call, then both entries appended, the user's
first — so a conversation's log never holds a message the model was asked about without the answer
that came back, and a failed call leaves the log exactly as it was. The reply is
`{"entry": {...}, "last_prompt_tokens": n}` for an assistant turn and `{"offer": {...}, ...}` when
the model called `ask_user`; the offer becomes the conversation's live offer. Every reply also names
the conversation its entry was stored in (`conversation`) and, when the turn left that conversation
carried on to a new one, the new id (`compacted_into`) — see "Compaction".

A body asking `{"content": ..., "stream": true}` gets that same turn arriving in pieces: the answer
is `application/x-ndjson`, a `{"delta": "..."}` line per piece as it arrives, then exactly one
terminal line — `{"entry": ...}`, `{"offer": ...}`, or `{"error": ...}` — and the body is over.
Before that terminal line the body may also carry `{"pending_ask": ...}` lines — one per ask the
approval gate records while the turn runs, the same record `meta.pending_actions` holds — so a
person watching the reply is asked the moment the call stops rather than at the end of the turn;
they are not terminal, and the one-terminal-line rule is unchanged.
Every line is flushed as written, and the entry the stream ends with holds exactly the deltas
concatenated: one turn, one append, whether the answer arrived whole or in thirty pieces. The
person's message and the response head are committed together at the first delta, so a refusal
before any text is still an ordinary JSON answer and a body that speaks deltas always has a turn
behind it. What a stream leaves when it dies is the ticket's one departure from "a failed turn
appends nothing": if the person hung up or the router went quiet mid-stream, what did reach them is
stored as one `assistant` entry marked `incomplete: true`, and `Project` reads such an entry as the
ordinary assistant text it is — the next turn sees a half-sentence as the half-sentence that was
said. `stream: false` and no `stream` key are the waited endpoint above, unchanged.

Non-JSON, an oversized envelope and unknown fields are 400, unknown ids 404, a router that refused
is 502 naming the conversation and carrying the router's words as `detail` (plus
`context_overflow: true` when that is what the refusal was), and every `/v1` answer is
`application/json` with errors all written by one `replyError`. A request whose context is
cancelled stops waiting and appends nothing.

`internal/transcript` holds the projection half: `Project` over a `[]store.Entry` into the OpenAI
message shape (`transcript.Message`, `transcript.ToolCall`) and the two tool-name constants,
described under "Projection for the model". No I/O, no clock, no config, no package state. The
shape was checked against the engine rather than assumed: a two-offer transcript built by `Project`
went to a running local-router as one real call and `Qwen3.8-Flash-Next` answered from what the
tool results said, so `assistant.tool_calls` and `role: tool` on input need no second projection
path. The address of the router that answered is nowhere in this file, and `./check.sh` is how that
class of claim gets renewed.
There is no `Fit`, no budget cut over these messages, and there will not be one: compaction
shortens a conversation by writing a new log for it rather than by choosing which old turns to drop,
so `Project` keeps no notion of a window and no call ever sees a projection that depends on one. The
package that does it is `internal/compact` (see "Compaction"), and what it works from are the two
numbers the router already gave — `n_ctx` and `usage.prompt_tokens`.

Open questions:

- Whether an old session key still resolves as an alias after a re-key.
- How TLS and a permanent origin arrive on the headless box — the VAPID half of that is settled:
  minted into `<data_dir>/vapid.json` on first start, or wherever `push.vapid_key_file` points, and
  never rotated silently.

## Chatting in a browser

    devenv shell run        # or go run . — listens on 127.0.0.1:8090 by default

and open **http://localhost:8090/**. The app — `web/index.html`, `web/app.css`, `web/app.js` (a
plain ES module), `web/md.js` (the markdown bridge), `web/login.html`, `web/manifest.webmanifest`,
`web/sw.js`, `web/icon.svg` — is embedded into the
binary with `go:embed` and served by `internal/server`: vanilla HTML, CSS and JavaScript, no
framework, no build step, no npm, no CDN, and no files or network the binary needs beside itself
(a test runs the shipped binary from a directory holding nothing at all to keep that true). The
one dependency is vendored rather than fetched: `web/vendor/vditor/dist/` holds Vditor at the
version `mockups/vendor/fetch.sh` pins — the markdown, mermaid, KaTeX and highlight.js runtime
transcript text renders through — a copy of one released tarball's `dist/` subsetted to what the
page loads, and a test holds the copy against the pin. `GET /`
returns the app, `GET /manifest.webmanifest` returns the manifest as `application/manifest+json`
— a type Go's mime table does not know, so the static handler names it by hand — and `GET /sw.js`
the service worker at the site root, the location whose default scope is the whole site.

The app opens or resumes a conversation — created untitled on first use, so the server names it
with its generated three words, which the row, the heading above the transcript and the status line
all show — and keeps its id in `localStorage`, so a reload resumes it with the transcript rendered fresh from
`GET /v1/conversations/{id}` — the store holds the only copy of the history. The list above the
transcript is `GET /v1/conversations` and switches between conversations (each switch re-reads the
whole transcript, and an open — a switch's read or *New chat*'s creation — that lands after a later
one lands on nothing, so the screen is always the conversation asked for last; a new chat that lost
that race is created and listed all the same). Opening a conversation that cannot be read says so in
the transcript even when the list refresh that follows it fails too. the button or ⌘/Ctrl+Enter sends
(plain Enter writes the newline every other text field writes, empty sends nothing and dims the
button, and the field grows to five lines before it scrolls); the typed turn appears at once, a plain "answering…" line holds
until the first token, and the reply then arrives as it is produced: the post asks
`{"content": …, "stream": true}` and the page appends the assistant's text as each
`{"delta": …}` line of the ndjson body lands, the terminal `entry`/`offer` line replacing the
growing one with the stored record. A turn that fails never leaves a quiet screen: a refusal
before the stream began puts the server's `error` and `detail` in the transcript and hands the
message back to the composer (nothing was stored), and a stream that dies or stops short keeps
the partial text the server stored as `incomplete` and says so beside it. The small status line
carries `last_prompt_tokens`, the number `conversation-compaction-e421c72c` will one day act on;
for now it is only shown. Message text reaches the DOM through `textContent` inside one
`renderEntry` function — `<img src=x onerror=alert(1)>` typed into the composer shows as exactly
that and fires nothing — and `scripts/check` greps `web/` for the HTML-assignment alternative and
fails the build on a match. `prefers-color-scheme: dark` is honoured, and a long reply wraps
inside its line.

The page keeps a phone's viewport arranged the way a chat needs: the composer is pinned to the
bottom of the viewport's column, `#transcript` is the only scrolling region and takes exactly the
space left after masthead, status line and composer — the `min-height: 0` that floors the
scrollable flex child is what makes that arithmetic close rather than grow to the conversation —
and the newest line stays in view: the send path scrolls to your own message before the model has
started answering, a `ResizeObserver` on the transcript box and its entries re-asserts the bottom
when content settles a moment later, and while the view follows, streamed deltas keep following.
A reader scrolled up into the history is never yanked down by arriving content; a "new messages"
pill above the composer offers the way back, and tapping it resumes following. Opening or
switching conversations starts at the bottom. The viewport meta carries `viewport-fit=cover` (the
composer pads by `env(safe-area-inset-bottom)` under it) and `interactive-widget=resizes-content`,
so a Chrome-on-Android keyboard shrinks the layout viewport instead of covering the composer;
browsers that ignore that directive get a `visualViewport` fallback in `app.js` that pins the
column's height to the visible band. Which mechanism the device actually used is recorded on
`main` as `data-viewport-pinning` — the honest answer to "meta or fallback", readable from
connected devtools. The container that runs this suite has no browser and no phone, so the
on-device walk — composer bottom at rest on the viewport's bottom edge, `visualViewport.height`
with the keyboard open, and the first exchange visible without scrolling at real phone widths —
remains an operator pass, the division of labour recorded under "Smoke, and what it honestly
covers" for push.

The manifest is a real one — name, `start_url: /`, `display: standalone`, an icon — and the
service worker registers on every load and passes every `fetch` through: **this version caches
nothing**, deliberately, because the store is the only truth the page has and offline use is out
of scope; what the worker does hold is the push listeners behind "Receiving notifications" — the events
that arrive while the page is shut are exactly the ones a worker must hear. Installing wants a
non-localhost secure origin, which is `deploy-on-vps-e7121242`; localhost is already a secure
context, so the manifest, the worker and the install prompt are all checkable today at
`http://localhost:8090`.

The app talks to the plain `/v1` endpoints and holds no secret; the person's identity rides the
`orcman_session` cookie a login set (see "Storage, notifications, auth"), and every call the
page makes carries `X-Requested-With: fetch`, which is what a cross-site page cannot forge along
with a SameSite=Strict cookie it will not send there either. With a password configured the whole
site sits behind the session check: `/` without one is a redirect to `/login` — the form, served
from the same embed — `/v1` without one is a JSON 401, and only `/health` and `/login` answer
open. To try it from a phone, bind past loopback — `-listen 0.0.0.0:8090` or the machine's
address — and browse to that address; such a start now requires the password, which is the
point. (Plain http to a LAN address is not
a secure context: the page works there, but its worker registration fails, and installing wants
the HTTPS that `deploy-on-vps-e7121242` brings.)

An offer is a question block, one per `offer_id`: the prompt, one real `<button>` per option showing
its name with `detail` as a secondary line, and the badge of whoever asked — a source's `author` with
the `token:` prefix dropped, and no badge for an offer authored `app`, which is the model asking
through its own `ask_user` tool. The answer entry is drawn inside that block rather than as a line of
its own, so a question the projection repeats for the model's benefit is never said twice on screen.
Pressing a button posts `POST /v1/conversations/{id}/answers` once and draws the entry the server
returned: the buttons are replaced by the picked option's name and the word "answered", with nothing
left to press. Nothing is answered optimistically, and nothing is asked of the model — a source's
`reply: false` offer ends at the record, and an offer the model asked waits for the person's next
message, which is when the completed pair goes back into the history. A 409 — answered in another
window, or replaced by a later question while this page sat open — re-reads the conversation, so what
is on screen is what is stored. A superseded offer is dimmed, says it was replaced, and keeps its
buttons disabled rather than absent: an offer can be ignored but not dismissed. A new offer is
announced once to a screen reader through a visually hidden `aria-live` region, and the choice branch
puts its text through `textContent` like everything else, so the rule `scripts/check` enforces still
holds. What an answer's delivery did — pending, delivered, or held, with a *send to \<source\> again*
button for a held one — is drawn under the answer from the conversation's own `meta.deliveries`, and
the button posts to `/v1/offers/{id}/redeliver` and re-reads the conversation afterwards: the state
on screen is the store's, never the page's guess about a POST. Each row of the conversation list
carries its own × beside the chip — a separate button, never the chip, so clicking a conversation
still only opens it — and pressing it asks `confirm` first, because the server keeps nothing: on a
204 the row leaves the list without a reload, and if the row was the conversation on screen, the
transcript clears, the stored id goes, and a fresh conversation opens the way *New chat* does. A
refusal — a turn still running, a conversation already gone — is said in the transcript and the list
is re-read against the store.

## Container

```console
docker build --build-arg ORCMAN_VERSION=$(git describe --always --dirty) \
             --build-arg ORCMAN_BUILD_TIME=$(date -u +%Y-%m-%dT%H:%M:%SZ) \
             --build-arg SOURCE_DATE_EPOCH=$(git log -1 --format=%ct) \
             -t orc-man-server:$(git rev-parse --short HEAD) .
docker run -d --name orc.man -p 127.0.0.1:8090:8090 -v orc-man-data:/data \
             orc-man-server:$(git rev-parse --short HEAD)
```

Two stages. The first is `golang:<go.mod's version>` and runs `./scripts/check` — the same file
`devenv shell check` runs — so a tree that does not build, vet, format and test clean has no
image; then it links the binary with `CGO_ENABLED=0 -trimpath -buildvcs=false -ldflags "-s -w
-X main.commit=$ORCMAN_VERSION -X main.buildTime=$ORCMAN_BUILD_TIME"`, which is where the two
build args go: into the file, so the running server can say which build it is. The second is
`FROM scratch` and holds five paths: `/orc.man`, the CA bundle (outbound calls may
be https, and a certificate the image cannot verify is a failed delivery), the zone database as
the zip the Go distribution carries — with `ZONEINFO` pointing at it, because scratch has no
`/usr/share/zoneinfo` of its own and a reminder for `Europe/Berlin` resolves through
`time.LoadLocation` — `/etc/orc.man/config.yaml` and an empty `/data`. Nothing else: no shell, no
package manager, no toolchain. Measured on linux/amd64 with the Go version `go.mod` pins: the
stripped static binary is 18,215,072 bytes — a test rebuilds it with the Dockerfile's own build
line and holds this sentence near the result; the vendored Vditor accounts for roughly 9.1 MiB of
it, uncompressed, most of that mermaid and KaTeX — and the builder's CA bundle, the 408,467-byte
zoneinfo zip and the shipped config add around 0.6 MiB between them; the final stage is about 18 MiB uncompressed
and nearer 6.2 MiB once gzipped — a zip inside a layer does not compress again. docker is not installed
where the gate runs, so those are measured files rather than a `docker image ls` line: the first
number is the files plus their tar headers, the second an idea of what a registry reports for a
layer. Replace both with the docker line the first time you have one.

**`/data` is where the conversations live.** It is a declared volume, so even a `docker run`
with no `-v` at all gets a volume rather than a directory on the container's own overlay — one
`docker volume ls` shows and `docker run --rm` does not take away. Bind-mount a directory over it
for anything worth keeping; it has to be writable by uid 65532 (`chown 65532:65532 ./data`), and
if it is not, the server says so on its way out with a permission error naming `/data` rather than
writing somewhere it will not be read back. That uid is the user the container runs as — nothing
in the image runs as root, and nothing outside `/data` is writable at all, which is what makes
`docker run --read-only` work.

The default config path in the image is **`/etc/orc.man/config.yaml`**, named by `ORCMAN_CONFIG`
and shipped in `deploy/container-config.yaml`: `listen 0.0.0.0:8090`, because a listener on a
container's loopback reaches nothing outside it, and `data_dir /data`. Your own config replaces
that file rather than merging over it — mount over it with
`-v ./config.yaml:/etc/orc.man/config.yaml:ro`, or name it somewhere else with
`-e ORCMAN_CONFIG=/data/config.yaml` or `-config`. `ORCMAN_LISTEN` still overrides `listen` the
way it overrides everything below it. A run with no config file anywhere still starts too, and
still writes to the volume: the built-in defaults are `./data`, which with `/` as the working
directory is `/data` again, and `127.0.0.1:8090`, which the published port then cannot reach —
so a container with no config of its own answers its health check and nothing else. Name a
config, or set `ORCMAN_LISTEN=0.0.0.0:8090`. `0.0.0.0` wants a password rather than a warning — a
reachable server with no hash is refused at start — so either publish to loopback, as above, and
put the reverse proxy in front (then set `server.trust_proxy_headers: true`, so cookies and
`/health` believe the proxy about https), or publish `0.0.0.0:8090` with `auth.password_hash`
configured. `router.base_url` stays
at `http://127.0.0.1:8000`, and inside a container that is the container itself — point it at
wherever local-router actually lives before a model call is expected to work.

`HEALTHCHECK` is `/orc.man -healthcheck`: the same binary reading the same config and asking that
address's `/health`, so it follows the port instead of duplicating it, and no curl is shipped to
be the thing that breaks. `--interval=30s --timeout=3s --start-period=45s --retries=3` — a first
start that takes half a minute on a cold box is not an unhealthy container, and one missed probe
is not either.

`ENTRYPOINT` is exec form, so the server is PID 1 and `docker stop` sends SIGTERM to the process
that handles it: in-flight requests finish, the lock is removed, the process exits and the command
returns in well under its ten seconds. A shell wrapper would be the process docker signals, and
the container would be killed instead of shut down. The stop is legible in `docker logs`: the last
lines are `orc.man shutting down`, printed when the signal arrives, and `orc.man stopped in …`,
printed when the drain finishes. A `shutdown: …` between them means a request was still in flight
when the server's own five-second budget ran out; the first line without the second means the
container was killed mid-drain. The first line of that same log says which build produced the
rest of it, below. Two things to check on a real host: that `docker stop orc.man`
returns in a couple of seconds, and that both lines are in the log.

**Which build is serving** is the question `docker logs` is read to answer, and a tag is not an
answer to it: two images can carry one tag and neither is the file on disk. So the server's first
log line is its own stamp — `orc.man commit=0d2e1ab-dirty built=2026-12-29T04:37:11Z` — written
before the reachability check, the data dir and the port, so a server that came up only to refuse
— a lock it would not break, a port already taken, no password behind a reachable address — says
what it was on the way out. What it cannot say is the case where the config never loaded, which
is why `orc.man version` prints the same line on stdout and reads nothing at all: no config, no
data dir, no lock, no socket. So it answers beside a running server — `docker exec orc.man
/orc.man version` — and it answers about one that is not running, which is the case the log cannot
ever cover: `docker exec` needs a live container, so an exited one is asked through its image,
`docker run --rm --entrypoint /orc.man orc-man-server:<tag> version`. Reading no config is what
makes that the right command for a container brought down by its mounted config: the file that
stopped the server has nothing to refuse on. `commit` is what `git describe --always --dirty`
said at link time, and the `-dirty` is part of the answer rather than noise: it is the difference
between "built from that commit" and "built from a tree that differs from it", and a report that
leaves it out is a guess.

A build nobody stamped says `commit=dev built=dev` — `go build`, `go test`, a `docker build .`
with no `--build-arg` — and that is the point of the default: an untraceable binary admitting it
is untraceable. `scripts/build` stamps what `git describe` says and writes `./bin/orc.man`,
saying so on stderr when there is no history to ask; `scripts/install` runs `version` on what it
is about to install and refuses one that says `dev`, so the unstamped file has to be installed on
purpose and not by habit. Tag what you deploy (`-t orc-man-server:$(git rev-parse --short HEAD)`)
and the rollback is the previous tag: `docker rm -f orc.man && docker run … orc-man-server:<the
previous short hash>`, no rebuild, no waiting for a toolchain.

A container that is SIGKILLed mid-run — one that did not stop inside docker's ten seconds, an OOM
kill, a host that rebooted under a mounted `/data` — leaves its `orc.man.lock` behind naming a pid
that no longer exists. That is not a reason the next one cannot start, and it no longer is one:
what makes a lock someone's is the advisory lock the holder still has on the file, and the new
server takes over a file nobody holds, logging `orc.man took over data dir lock …, left behind by
pid N` so the log records the takeover. What that pid is worth depends on where the old server
ran: outside a container it names the one that stopped holding the directory, and inside one the
server is PID 1, so the line says that a takeover happened — the thing worth knowing — and
nothing about which container. The takeover **rewrites that file** — the pid in it, and its mode,
which a rewritten file inherits from whoever left it — rather than deleting it and creating a
fresh one: the lock is the advisory lock on an inode, and a name that moves off the inode being
held is how two servers come to share one data dir. A lock a *running* server holds is still a
refusal, with that server's pid in the message, and the refusal leaves the file alone down to its
inode.

Rebuilds are meant to be boring. `--build-arg SOURCE_DATE_EPOCH=$(git log -1 --format=%ct)` clamps
every layer timestamp to the commit's, and the binary is byte-identical across builds of one
commit — `-trimpath` keeps the build machine's paths out of it, `-buildvcs=false` keeps the
*toolchain's* reading of a repository out of it (the build context carries no `.git` anyway, which
is why the commit has to be handed in), and the build time is a value the caller chose rather than
the minute the build happened, so an unchanged tree hashes to the same sha256 (a test builds it
twice and compares). Leave `ORCMAN_BUILD_TIME` out and it is `dev`, which is stable too, and
stable for the wrong reason.

Dockerfile.agent is a different image and a different job: the toolchain an agent works in and the
merge check runs in. The two share nothing, which is why they are two files.

## Commands

    devenv shell run      # start the server — then point a browser at http://127.0.0.1:8090/
    orc.man passwd        # reads a password, prints its bcrypt hash for auth.password_hash; do it
                          # as `read -rs pw | orc.man passwd`, since a typed line is echoed
    devenv shell check    # build, vet, gofmt, race tests (./scripts/check, which the image builds with too)
    ./scripts/build       # the binary, stamped with `git describe --always --dirty` and the build time
    ./scripts/install     # build and install it, refusing one that says commit=dev (-b for a file, -d for a dir)
    orc.man version       # which build this is: commit and build time, opening nothing
    go test ./...         # offline: every model test runs against a fake upstream in the process
    ./check.sh            # the real-router check; needs ORCMAN_CHECK_BASE_URL, header of the script explains it
