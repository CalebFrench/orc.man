# orc.man

Chat app, installable as a PWA. Conversations can be started and appended to by registered event
sources as well as by the person using it.

An event either asks the model for a reply or is user-only: a notification with a question and
buttons, answered without a model call. The first source is orc.ai. A ticket that moves to
`blocked/` needs a human decision, so an event arrives with the options, the person picks one,
and the choice is sent back to orc.ai.

## Conversation

One append-only log per conversation. Entries are a superset of the OpenAI message schema:
`user`, `assistant`, and the kinds a source contributes — today `choice`, a question with options
and the option picked later.

One function projects the log into plain chat messages for model calls. Storage holds what a
notification needs; the model gets an ordinary transcript.

## Sources

- A source authenticates with an API token. The token owns the conversations it creates, and
  appending to one requires the owning token.
- A source names its conversations with its own session key. Internal ids are separate, and an
  endpoint re-points a key when the source's own id changes, so the history stays put.
- Event bodies are a fixed schema. `choice` is the only kind injected into a conversation;
  arbitrary messages are not accepted.
- Source text goes into a model's context, so a registered source is a trusted one. The token
  controls who may write, not what the model believes.

## Choices

- One offer is live per conversation. A new offer supersedes the previous one.
- An offer can be ignored but not dismissed, and it does not expire. It stays until it is
  answered or replaced.
- Answering sends the choice to the source with retries and backoff, then holds it with a manual
  retry button. The source is not holding a connection open, so answering does not wait for it to
  be reachable.
- The offer id is also the answer id. It links the answer to its question and dedups delivery,
  since a retry after a lost response can reach the source twice. One answer is accepted per
  offer.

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
- The source's report on a choice is the entry carrying that offer's `offer_id`. It has to be: the
  answer used up `answer_to` for that offer, since one answer per offer is accepted.
- Each pair sits at the position of the entry that completes it — the answer's, or the report's.
  The old rule repeating the question immediately before its answer is gone: the `tool_call_id` is
  the linkage, so duplicating text to keep a question and its answer adjacent is not needed.
- Every `tool_calls` message is followed immediately by its result. One helper builds a pair, and a
  test asserts the invariant by walking every projection the table produces.
- A log that does not say what it means is an error naming the entry and its seq: a role outside the
  three, an `answer_to` or `offer_id` naming no offer, an offer with no id, two offers sharing one,
  and a report on an offer nobody answered.
- The UI renders each question once, by offer id.

## Models

Default model comes from config; a conversation can override it. Today that is
Qwen3.8-Flash-Next through local-router, which is a config value, not a dependency.

Model calls go to local-router with the conversation id as the cache key, the same way agents
already pin to a slot. These conversations keep their slot between turns and appear in the
router's session and in-flight counts.

## Storage, notifications, auth

- `data_dir` holds a JSONL log per conversation plus `meta.json`. That path is writable inside the
  container, so it is temporary unless a volume is mounted over it.
- Web Push delivers offers. It needs VAPID keys and a secure context: HTTPS, or localhost during
  development.
- One user. The app has its own login; sources use bearer tokens.

## Not in this version

Offer expiry, multi-select, free-text answers, multiple users, editing or deleting history,
search, retention, offline use.

## Status

Hello-world HTTP server: `GET /`, `GET /health` — `ok` plus the data dir it opened and the
default model — graceful shutdown on SIGINT and SIGTERM.

Config file: `-config <path>`, or `ORCMAN_CONFIG`, default `~/.config/orc.man/config.yaml`
(`$XDG_CONFIG_HOME` respected). A file that does not exist is not an error, so the server starts
with no config at all. The repo's own `./config.yaml` belongs to the orc.ai harness and is never
read by this app.

```yaml
server:
  listen: 127.0.0.1:8090            # -listen, or ORCMAN_LISTEN
  data_dir: ./data                  # created 0700 on start
router:
  base_url: http://127.0.0.1:8000   # local-router
model:
  default: Qwen3.8-Flash-Next
  system_prompt: ""
```

Precedence is flag, then environment, then file, then built-in default. One YAML document per
file, and unknown keys are an error naming the key, so a typo cannot sit unnoticed in a model
name. An empty value for a key leaves that key's default in place.

`listen` defaults to loopback because there is no login yet; binding anywhere else starts anyway
but logs one warning naming the missing auth and the ticket that fixes it,
`single-user-login-e5a40d7f`.

`data_dir` is created 0700 and holds `orc.man.lock`, removed on clean exit, so a second server on
the same data dir refuses to start and reports the pid in the lock instead of working on the same
conversations. No `SIGHUP` reload: restart to change config.

`internal/store` holds the storage half: `<data_dir>/conversations/<id>/{log.jsonl,meta.json}`
behind `Append`, `Read` and `List`, with the entry schema (`store.Entry`) and `meta.json`
(`store.Meta`) defined there for the other tickets to refer to. A process crash is handled: a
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
/v1/conversations` opens one (`title` defaults to `general`, owner `app`), `GET /v1/conversations`
lists rows `{id, title, updated, last}` newest-touched first, `GET /v1/conversations/{id}` returns
`{meta, entries}` in `seq` order, and `POST /v1/conversations/{id}/messages` appends a message —
`author` set by the server to `app`, never taken from the body. Content is trimmed, non-empty, at
most 32 KiB (413 names the limit) and stored raw: the front end escapes at render time, so an
`<img src=x onerror=alert(1)>` round-trips byte-identical. Non-JSON, an oversized envelope and
unknown fields are 400, unknown ids 404, and every `/v1` answer is `application/json` with errors
all written by one `replyError` as `{"error": "..."}`. No model call yet: a posted message is
stored and comes back; the assistant's turn is ticket `model-wiring-and-budget-c97e3b18`.

`internal/transcript` holds the projection half: `Project` over a `[]store.Entry` into the OpenAI
message shape (`transcript.Message`, `transcript.ToolCall`) and the two tool-name constants,
described under "Projection for the model". No I/O, no clock, no config, no package state. The
shape was checked against the engine rather than assumed: a two-offer transcript built by `Project`
went to `fwd1:8192/v1` as one real call and `Qwen3.8-Flash-Next` answered from what the tool
results said, so `assistant.tool_calls` and `role: tool` on input need no second projection path.
`Fit`, the budget cut over these messages, lands in this same package and must never split a pair.

Open questions:

- Where the front end lives: embedded and dependency-free like local-router's dashboard, or a
  build step. This changes the image and the size of the PWA work.
- Whether an old session key still resolves as an alias after a re-key.
- How VAPID keys and TLS are provisioned on a headless box.

## Commands

    devenv shell run      # start the server
    devenv shell check    # build, vet, gofmt, race tests
