// Package push is Web Push: the browser subscriptions a person's PWA leaves
// with this server, the VAPID key pair that signs requests to push services,
// and the fan-out of two categories of notification: the question bell (see
// KindQuestion) and events (see KindTimer, KindReminder).
//
// What tells the two categories apart is what happens when a second one
// arrives. An offer and an approval ask are the same thing to the person — a
// question waiting on them — so they are one category here, and a
// conversation gets one row for all of its questions: the row's label is the
// count of questions waiting in that conversation, not one row per question.
// A fired timer and a fired reminder are events: each keeps its own id as its
// own row, and they stack.
//
// The shape follows what the browser half can actually do. A service worker
// subscribes with the VAPID public key, the browser hands back an endpoint at
// the platform's push service and the key material to encrypt to; the server
// stores that pair and, when a conversation's questions change, posts one
// encrypted payload to every stored endpoint. The payload is small on purpose
// — a count, a title, one prompt, a conversation id — because a notification
// body is where it lands and a push service may drop anything bigger and
// anything older than a day. The conversation itself stays behind the API.
//
// Delivery never runs on the request's thread. NotifyQuestions hands the
// conversation whose questions may have changed to a channel and returns; a
// single worker goroutine reads that conversation back from the store, then
// encrypts and pushes. A push service that sleeps for half a minute is a
// notification that arrives late, not a POST /v1/messages that does: the request
// that changed the count is answered before the first byte of the first push
// leaves.
//
// Reading the conversation at delivery time, rather than being told what to say
// at the moment something happened, is what makes a note allowed to be late,
// duplicated or lost: the row is wrong about the count only between a write and
// the next note, and a note that never arrives costs a row saying last time and
// not a row saying something false. A counter kept in here would have no such
// margin — one dropped notification would be a phone permanently one question
// out, with nothing to correct it but a restart.
//
// The one platform missing is Apple. Safari and iOS can only reach push
// services Apple has registered them with, and that registration needs an
// Apple Developer account and a paid ceremony per server — a Website Push ID
// — which is a separate ticket. The subscription, storage and fan-out here
// are platform-neutral; only getting a key material from an Apple browser is
// not, so an iPhone never asks. See the README.
//
// The dependency this ticket planned is not a thing. The plan named
// golang.org/x/webpush as this binary's third non-stdlib module; that path is
// not a Go module and never was — its own vanity discovery endpoint answers
// 404, as does the module proxy — so the real choice was between RFC 8291 and
// RFC 8292 written here and someone else's version of the same two RFCs
// (github.com/SherClockHolmes/webpush-go is the one that does exist). This
// package is the hand-written half, on stdlib crypto alone, and go.mod stays
// at the two modules it had. The control that makes that carryable is
// rfc8291_test.go: the specification's own worked example, intermediate values
// included, driven through the functions that ship a notification — so the
// key schedule cannot drift without a test naming the string that drifted.
// Anyone tempted to swap a library in should know what that changes: the tests
// here prove things about the bytes these functions seal, and the day a
// library seals them instead those tests prove nothing at all.
package push

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"time"

	"orc.man/internal/store"
)

// Subscription is one browser's push subscription, exactly as PushManager
// hands it out: an endpoint at the platform's push service and the two keys
// to encrypt to. The endpoint doubles as its identity — a browser that
// renews its subscription gets a new endpoint and the old row goes — and
// both halves are bearer material: anyone holding an endpoint can notify
// that browser, so the file holding these lives at 0600 like the token and
// session tables.
type Subscription struct {
	Endpoint string  `json:"endpoint"`
	Keys     SubKeys `json:"keys"`
}

// SubKeys are the browser's two halves: P256dh is its ECDH public key (an
// uncompressed P-256 point, base64url), auth a fresh secret mixed into the
// key derivation so a push service cannot decrypt on its own.
type SubKeys struct {
	P256dh string `json:"p256dh"`
	Auth   string `json:"auth"`
}

// QuestionPayload is one conversation's question bell: the whole of that
// conversation's row, read from the store at the moment the bell is rung. It
// is a state and not an event, which is what makes a duplicated push, a lost
// push and a decision taken in another tab all land on one row — each push
// carries the count, and the count came from the store rather than from a
// tally of pushes.
//
// Title is the label ("2 waiting in <conversation>") and Prompt names the
// oldest question waiting there. Count is the number of outstanding questions
// of both kinds, and 0 is never incidental: 0 is the retraction, the payload
// that says this conversation has nothing left waiting and its row should
// close.
//
// OfferID, AskID and Tool name the oldest outstanding question and say which
// kind it is. They are fields, not tags: the row is tagged by the
// conversation (see KindQuestion), so naming a question here cannot fragment
// it into one row per question.
type QuestionPayload struct {
	Kind           string `json:"kind"`
	Title          string `json:"title"`
	Prompt         string `json:"prompt"`
	ConversationID string `json:"conversation_id"`
	Count          int    `json:"count"`
	OfferID        string `json:"offer_id,omitempty"`
	AskID          string `json:"ask_id,omitempty"`
	Tool           string `json:"tool,omitempty"`
}

// KindQuestion is what a question bell's kind field always holds: this
// payload describes a conversation's outstanding questions, offers and
// approval asks counted together. It is the payload's own claim, and the only
// thing the worker treats as a question — a payload that does not say so is
// not one, whatever else it may be, and is shown under its own tag rather
// than folded into a conversation's row (see web/sw.js).
const KindQuestion = "question"

// KindTimer is what a timer notification's kind field always holds: a bell
// that rang, an event rather than a question, and tagged by the timer's own
// id so two fired rows are two notifications.
const KindTimer = "timer"

// KindReminder is what a fired reminder's kind field holds. It is the one
// field a phone reads to tell a bell that names a place and a person's own
// wall-clock time (whose prompt carries the zone it was set in, and how late
// it rang) from a plain countdown; the ids are minted apart either way, so
// the tag already keeps them from stacking on each other.
const KindReminder = "reminder"

// TimerPayload is what one fired-row notification carries — timer or
// reminder, the kind field saying which. Its prompt is the fired entry's own
// line — `timer-up: "<label>"`, or the reminder-up line naming the zone and
// any lateness — so the notification and the transcript say the same
// sentence, and a person reading a phone screen can tell a rung bell from a
// waiting offer by the body alone, not only by the kind field. timer_id is
// the notification's tag in place of offer_id: a redelivered row replaces
// its own earlier notification, and a fired-row notification never stacks
// on, or replaces, an offer's.
type TimerPayload struct {
	Kind           string `json:"kind"`
	Title          string `json:"title"`
	Prompt         string `json:"prompt"`
	ConversationID string `json:"conversation_id"`
	TimerID        string `json:"timer_id"`
}

// Pusher delivers one already-encoded payload to one subscription and
// reports the push service's HTTP status — 0 when the request never got one.
// The production implementation is Sender; tests hand in a fake that records
// calls, sleeps, or answers 410 on cue.
type Pusher interface {
	Send(ctx context.Context, sub Subscription, payload []byte) (int, error)
}

// queueSize is how many deliveries wait in each of the two channels. A
// delivery costs a few hundred milliseconds per subscription end to end, so
// this is minutes of cushion against a slow push service; beyond it the
// handoff is dropped with a log line rather than backing up into the request
// path the channel exists to keep free.
const queueSize = 32

// questionNote names the conversation whose question bell may need saying.
// That is the whole of the note on purpose: a note naming one question would
// say "this question is new", and the bell does not work that way — what it
// says is the conversation's count, read from the store when the note is
// worked (see QuestionsFor). So a caller's job is to point at the conversation
// it changed, and a note that arrives twice, or late, or after something else
// moved the count, still says the true thing.
type questionNote struct {
	conversationID string
}

// timerNote names one fired row by its conversation, its id, its kind, and
// the line the scheduler already appended to the log. The text travels with
// the note rather than being re-read: the entry is the scheduler's, the
// notification is its echo, and one string written by the code that appended
// them both is the only way the two provably say the same thing. The kind
// travels the same way for the same reason: the scheduler's row is what says
// whether this was a countdown or a reminder, and the payload stamps that
// rather than guessing it from the wording.
type timerNote struct {
	conversationID string
	timerID        string
	kind           string
	text           string
}

// Notifier fans notifications out to the stored subscriptions, one worker
// behind a channel so no request ever waits on a push service.
//
// A Notifier is safe for concurrent use. Run is the goroutine; NotifyQuestions
// and NotifyTimer are the handoffs. The zero value is not usable — call
// NewNotifier.
type Notifier struct {
	// Store reads the committed conversation when a delivery runs, so the
	// pushed prompt and title are the ones that were stored rather than a
	// caller's recollection of them.
	Store *store.Store

	// Subs is the subscription set the fan-out walks and 404/410 responses
	// prune.
	Subs *Registry

	// Pusher is the transport: Sender in production, a fake in tests.
	Pusher Pusher

	// Warn is this package's log: one line per failed delivery, per dropped
	// notification, and per notification the push services accepted. It names the
	// endpoint's host and the status, never the endpoint itself — the path
	// of an endpoint is a bearer token, and a log is not where it belongs.
	// That covers an error's own text as much as its arguments: net/http
	// quotes the URL it failed on in every transport failure, so the sender
	// takes it out (redactEndpoint) before handing one up. Defaults to
	// log.Printf, like every other Warn hook here.
	//
	// The contract for an injected hook. Warn is called synchronously, on
	// whichever goroutine has the log line: Run's delivery worker calls it
	// for every delivery, pruning and receipt line, and a goroutine calling
	// NotifyQuestions calls it itself for a dropped-full-queue line — so the
	// hook can be entered from two goroutines at the same moment, though
	// the worker itself never calls it from more than one. It must not
	// block: it sits on the delivery path, where a Warn that waits is a
	// worker that delivers nothing, and on the request path through
	// NotifyQuestions, whose whole promise is never to wait for anything.
	//
	// A caller that wants the messages must record them under its own
	// synchronisation — a mutex, or a send to a buffered channel that drops
	// rather than blocks when full — and must establish a happens-before
	// edge before reading them: stop the notifier, wait for Run to return,
	// then collect what was recorded. An unsynchronised slice behind this
	// hook is a data race with the worker, which is why "pass a function
	// that appends to a slice" is not a usable hook despite looking like one.
	Warn func(format string, v ...any)

	// questionQueue is the conversations whose bell may need saying, in the
	// order they were handed over. Each entry is worked by re-reading the
	// conversation, so two entries for one conversation are two views of it
	// rather than two notifications about one thing — which is also why the
	// note carries no question id.
	questionQueue chan questionNote

	// timerQueue is the same bargain as questionQueue for fired timers:
	// NotifyTimer hands a note over and returns, and one worker delivers. The
	// two queues are separate so a question's path is untouched by an event's
	// — and the other way round: a bell for a countdown never delays the
	// recomputation of a conversation's row.
	timerQueue chan timerNote

	// Now is the clock the recompute reads the approval asks' deadlines
	// against, so a test can stand at an ask's expiry without sleeping. It is
	// read per delivery, never captured. Defaults to time.Now.
	Now func() time.Time
}

// NewNotifier returns the notifier for one store and subscription set. The
// queues are made here, so NotifyQuestions on a Notifier nobody has Run yet
// never blocks; the deliveries wait in the channel until Run starts, which is
// how a test can hand in a conversation and then decide when the worker wakes
// up.
func NewNotifier(st *store.Store, subs *Registry, p Pusher) *Notifier {
	return &Notifier{
		Store:         st,
		Subs:          subs,
		Pusher:        p,
		questionQueue: make(chan questionNote, queueSize),
		timerQueue:    make(chan timerNote, queueSize),
	}
}

// now is the clock one delivery reads the asks' deadlines against.
func (n *Notifier) now() time.Time {
	if n.Now != nil {
		return n.Now()
	}
	return time.Now()
}

func (n *Notifier) warnf(format string, v ...any) {
	if n.Warn != nil {
		n.Warn(format, v...)
		return
	}
	log.Printf(format, v...)
}

// NotifyQuestions hands the conversation whose questions may have changed to
// the queue and returns without waiting for any network. That is its whole
// contract: a question is a file write, and a person watching their phone is
// allowed to be one second late.
//
// Every path that changes a conversation's outstanding questions calls this —
// an offer arriving, an ask recorded, an answer, an approval, a decline, an
// expiry, a conversation deleted, a decision taken in another tab — and each
// calls it the same way, with the conversation id and nothing else. What the
// notification will say is not decided here: it is read back from the store
// when the note is worked, so a duplicated handoff repeats one payload, an
// out-of-order one corrects the row, and a handoff from a second tab says the
// same thing as one from the first. See QuestionsFor for the reading, and
// web/sw.js for what a phone does with the count.
//
// A full queue drops the handoff with a warning. The questions themselves are
// safe in the conversation either way; what is lost is the notification, and
// the line in the log says which one. The next handoff for that conversation
// restates the whole row, so a dropped one is a row that says last time
// rather than a row that says something false — which is what lets this
// channel stay best effort.
func (n *Notifier) NotifyQuestions(conversationID string) {
	if n == nil || conversationID == "" {
		return
	}
	select {
	case n.questionQueue <- questionNote{conversationID: conversationID}:
	default:
		n.warnf("push of the questions in conversation %s dropped: the push queue is full", conversationID)
	}
}

// NotifyTimer hands one fired row — timer or reminder — to the queue and
// returns without waiting for any network, exactly as NotifyQuestions does
// its conversations. The text is the line the scheduler appended to the conversation
// (`timer-up: "<label>"`, or the reminder-up line naming the zone), which
// the payload passes through as the notification body so the phone and the
// log say the same sentence. The kind is the scheduler row's own, handed
// over rather than guessed here: this queue stamps the payload's kind field
// with whatever it is given, and the scheduler guarantees one.
//
// A full queue drops the notification with a warning. The fired entry is
// safe in the conversation either way — the bell has already rung where it
// matters — and the line in the log says which one.
func (n *Notifier) NotifyTimer(conversationID, timerID, kind, text string) {
	select {
	case n.timerQueue <- timerNote{conversationID: conversationID, timerID: timerID, kind: kind, text: text}:
	default:
		n.warnf("push of timer %s in conversation %s dropped: the push queue is full",
			timerID, conversationID)
	}
}

// Run delivers until ctx ends: the one goroutine per server that turns queued
// handoffs into pushes. A delivery that blocks for a minute delays what is
// queued behind it in the same channel and nothing in the other one.
func (n *Notifier) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case q := <-n.questionQueue:
			n.deliverQuestions(ctx, q)
		case t := <-n.timerQueue:
			n.deliverTimer(ctx, t)
		}
	}
}

// deliverQuestions sends one conversation's question bell to every stored
// subscription: one push per subscription per handoff, no retry, the same
// receipt-and-pruning bargain the timer path strikes.
//
// What goes out is the conversation read now (see QuestionsFor), which is the
// whole of how this path copes with a channel that drops, duplicates and
// reorders: the note says only which conversation to look at, so a second
// handoff for one conversation restates its row instead of adding to it, and a
// question that stopped waiting between the handoff and this delivery is
// simply not in the count — a bell for a question nobody can answer any more
// trains a person to ignore the phone that is trying to reach them.
func (n *Notifier) deliverQuestions(ctx context.Context, note questionNote) {
	payload, err := QuestionsFor(n.Store, note.conversationID, n.now())
	if err != nil {
		n.warnf("push of the questions in conversation %s: %v", note.conversationID, err)
		return
	}
	body, err := json.Marshal(payload)
	if err != nil {
		n.warnf("push of the questions in conversation %s: %v", note.conversationID, err)
		return
	}
	// The subject of every line below carries the count, because the count is
	// what was sent and a retraction — 0 waiting, the row closing — is the one
	// delivery that looks like nothing from the outside.
	subject := fmt.Sprintf("%s (%d waiting)", questionsSubject(note.conversationID), payload.Count)

	subs := n.Subs.List()
	accepted := 0
	for _, sub := range subs {
		status, err := n.Pusher.Send(ctx, sub, body)
		switch {
		case err != nil:
			n.warnf("push of %s to %s: %v", subject, hostOf(sub.Endpoint), err)
		case status == http.StatusNotFound || status == http.StatusGone:
			// The push service says this subscription is gone — the browser
			// unsubscribed, or its endpoint aged out. The row is now a lie
			// about a browser that cannot be reached, and it goes.
			if n.Subs.Remove(sub.Endpoint) {
				n.warnf("push of %s to %s: status %d — subscription removed",
					subject, hostOf(sub.Endpoint), status)
			}
		case status >= 200 && status < 300:
			accepted++
		default:
			// Everything else the far end said — a 400, a 429, a 500, a 3xx
			// from something that is not a push service at all — is one line and
			// no second attempt. Every status has to land somewhere, or an answer
			// outside the expected set is a push that silently did nothing.
			n.warnf("push of %s to %s: status %d (not retried)",
				subject, hostOf(sub.Endpoint), status)
		}
	}
	// The receipt. A push the services accepted has no other trace, and the
	// one piece of evidence a notification that did not arrive needs is the
	// line saying the far end said yes — that is what separates "the server
	// never sent it" from "the browser was told and showed nothing". It is one
	// line per handoff, a handoff is a person being asked something, and the
	// count is per subscription so a deployment watching two browsers can see
	// one of them refuse. Nothing with no subscription to notify logs a
	// receipt: a conversation with nobody listening is the ordinary state of a
	// server that has never been subscribed to, not news.
	if accepted > 0 {
		n.warnf("push of %s: %d of %d subscription(s) accepted", subject, accepted, len(subs))
	}
}

// questionsSubject is how the log names one conversation's bell.
func questionsSubject(conversationID string) string {
	return "the questions in conversation " + conversationID
}

// deliverTimer sends timer t to every stored subscription: one push per
// subscription per fired timer, no retry, the same receipt-and-pruning
// bargain deliverQuestions strikes for questions. It is a separate path rather
// than a
// flag inside deliverQuestions so an event's behaviour — payload, log lines,
// the whole of it — cannot be changed by anything a question does, or the
// other way round.
//
// A conversation that has gone missing between the fire and this delivery
// (deleted while the note waited in the queue) ends quietly: the delete was
// the person's decision, and a warning about a timer racing it would be the
// scheduler complaining about a race it already lost on purpose.
func (n *Notifier) deliverTimer(ctx context.Context, t timerNote) {
	body, err := n.timerBody(t)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return
		}
		n.warnf("push timer %s: %v", t.timerID, err)
		return
	}
	subs := n.Subs.List()
	accepted := 0
	for _, sub := range subs {
		status, err := n.Pusher.Send(ctx, sub, body)
		switch {
		case err != nil:
			n.warnf("push of timer %s to %s: %v", t.timerID, hostOf(sub.Endpoint), err)
		case status == http.StatusNotFound || status == http.StatusGone:
			if n.Subs.Remove(sub.Endpoint) {
				n.warnf("push of timer %s to %s: status %d — subscription removed",
					t.timerID, hostOf(sub.Endpoint), status)
			}
		case status >= 200 && status < 300:
			accepted++
		default:
			n.warnf("push of timer %s to %s: status %d (not retried)",
				t.timerID, hostOf(sub.Endpoint), status)
		}
	}
	// The receipt, one line per timer, and only when something accepted —
	// a timer with nobody subscribed is the ordinary state of a server that
	// has never been subscribed to, not news, and the fired entry in the
	// conversation is the durable half of the promise either way.
	if accepted > 0 {
		n.warnf("push of timer %s: %d of %d subscription(s) accepted", t.timerID, accepted, len(subs))
	}
}

// timerBody renders the payload for one fired timer. The title is the live
// conversation's, read at delivery time the way a question bell's is; the prompt is
// the fired entry's own line, which no re-read needs to reconstruct because
// the code that wrote the entry handed it over.
func (n *Notifier) timerBody(t timerNote) ([]byte, error) {
	meta, err := n.Store.GetMeta(t.conversationID)
	if err != nil {
		return nil, fmt.Errorf("read conversation %s: %w", t.conversationID, err)
	}
	return json.Marshal(TimerPayload{
		Kind:           t.kind,
		Title:          meta.Title,
		Prompt:         t.text,
		ConversationID: t.conversationID,
		TimerID:        t.timerID,
	})
}

// hostOf is the endpoint's host for the log: enough to say which push
// service failed, none of the token in its path.
//
// A value whose host cannot be read is described, never echoed. The promise
// is what the promise covers: a push endpoint's path is a bearer credential
// (whoever holds it can notify that browser), so handing the whole string to
// a log because it did not parse would trade the rule for the exception. The
// digest instead lets an operator match the line to the row in
// push_subscriptions.json without the line holding the credential — and the
// handler refuses anything unparsable at the door, so this branch is a file
// edited by hand talking, which is exactly when nobody is watching what the
// log prints.
func hostOf(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		sum := sha256.Sum256([]byte(endpoint))
		return fmt.Sprintf("<endpoint with no readable host, sha256 %x>", sum[:6])
	}
	if host, _, err := net.SplitHostPort(u.Host); err == nil {
		return host
	}
	return u.Host
}
