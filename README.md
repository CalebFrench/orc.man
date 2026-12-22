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

- An offer reads as a question from a system user.
- The pick is a `user` turn whose content is the option's name.
- If anything was said between question and answer, the question is repeated immediately before
  the answer so it is clear what the answer answers.
- The UI renders each question once, by offer id. The repeat is for the model.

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

Hello-world HTTP server: `GET /`, `GET /health`, `-listen` (default `:8090`, or
`ORCMAN_LISTEN`), graceful shutdown on SIGINT and SIGTERM.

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
It is not wired into the server yet, and the projection over the log is still separate.

Open questions:

- Where the front end lives: embedded and dependency-free like local-router's dashboard, or a
  build step. This changes the image and the size of the PWA work.
- What a superseded, never-answered offer looks like in the projection: shown as asked and
  unanswered, or dropped.
- Whether an old session key still resolves as an alias after a re-key.
- How VAPID keys and TLS are provisioned on a headless box.

## Commands

    devenv shell run      # start the server
    devenv shell check    # build, vet, gofmt, race tests
