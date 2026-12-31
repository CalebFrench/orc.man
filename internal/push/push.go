// Package push is Web Push: the browser subscriptions a person's PWA leaves
// with this server, the VAPID key pair that signs requests to push services,
// and the fan-out of one notification per offer — one per fired timer, and
// one per approval ask the gate records, whose bodies say so (see KindTimer,
// KindReminder and KindAsk) so a phone can tell the three apart.
//
// The shape follows what the browser half can actually do. A service worker
// subscribes with the VAPID public key, the browser hands back an endpoint at
// the platform's push service and the key material to encrypt to; the server
// stores that pair and, when an offer is committed, posts one encrypted
// payload to every stored endpoint. The payload is small on purpose — a
// title, a prompt, a conversation id, an offer id — because a notification
// body is where it lands and a push service may drop anything bigger and
// anything older than a day. The conversation itself stays behind the API.
//
// Delivery never runs on the request's thread. NotifyOffer hands the offer's
// identity to a channel and returns; a single worker goroutine reads the
// committed entry, encrypts, and pushes. A push service that sleeps for half
// a minute is a notification that arrives late, not a POST /v1/messages that
// does: the request that created the offer is answered before the first byte
// of the first push leaves.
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

// Payload is what one notification carries. The notification's title is the
// conversation's, its body the offer's prompt; the two ids are what the
// service worker turns into a click target — conversation_id opens the
// conversation, offer_id is the notification's tag, so push delivery of the
// same offer replaces its earlier notification rather than stacking copies.
type Payload struct {
	Title          string `json:"title"`
	Prompt         string `json:"prompt"`
	ConversationID string `json:"conversation_id"`
	OfferID        string `json:"offer_id"`
}

// KindTimer is what a timer notification's kind field always holds. The
// offer's Payload has no kind field at all and never will — an offer is what
// a payload without one has always meant — so the field's presence is the
// discriminant: "timer" is a bell that rang, its absence is a question
// waiting.
const KindTimer = "timer"

// KindReminder is what a fired reminder's kind field holds. It is the one
// field a phone reads to tell a bell that names a place and a person's own
// wall-clock time (whose prompt carries the zone it was set in, and how late
// it rang) from a plain countdown; the ids are minted apart either way, so
// the tag already keeps them from stacking on each other.
const KindReminder = "reminder"

// KindAsk is what a pending approval ask's kind field holds — a gated tool
// call stopped before it ran, waiting on the person's decision, naming the
// conversation it waits in and the tool it waits on. It is the third and last
// kind: an absent kind is an offer's question, "timer" and "reminder" are
// bells that rang, "ask" is a decision owed. An ask is not an offer — it
// answers no source, has no option list and no delivery ladder — which is
// why it carries ask_id and tool where an offer carries offer_id and a
// prompt of its own.
const KindAsk = "ask"

// AskPayload is what one pending-ask notification carries. The title is the
// conversation's, read at delivery time the way an offer's is; the prompt is
// the one sentence the record supports — the tool waits on this person's
// decision — and tool repeats the name as a field so a phone can say what it
// waits on without reading prose. ask_id is the tag: one ask is one
// notification however many views or retries mention it, and ask ids are
// minted apart from offer and timer ids, so the three never replace each
// other.
type AskPayload struct {
	Kind           string `json:"kind"`
	Title          string `json:"title"`
	Prompt         string `json:"prompt"`
	ConversationID string `json:"conversation_id"`
	AskID          string `json:"ask_id"`
	Tool           string `json:"tool"`
}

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

// queueSize is how many offer deliveries wait in the channel. An offer costs
// a few hundred milliseconds per subscription end to end, so this is minutes
// of cushion against a slow push service; beyond it offers are dropped with
// a log line rather than backing up into the request path the channel exists
// to keep free.
const queueSize = 32

// offer names one committed offer by its conversation and its id — the whole
// of what the worker needs, because everything else it re-reads from the
// log, which is where the committed prompt and title actually live.
type offer struct {
	conversationID string
	offerID        string
}

// pendingAsk names one ask the gate just recorded, by its conversation, its
// id and the tool it waits on. The tool travels with the note the way a fired
// row's text does — the gate is what knows which call stopped — so the
// payload states the tool rather than re-deriving it. Whether the ask is
// still waiting when the note is worked is re-read from meta, not assumed;
// see deliverAsk.
type pendingAsk struct {
	conversationID string
	askID          string
	tool           string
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

// Notifier fans offers out to the stored subscriptions, one worker behind a
// channel so no request ever waits on a push service.
//
// A Notifier is safe for concurrent use. Run is the goroutine; NotifyOffer
// is the handoff. The zero value is not usable — call NewNotifier.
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
	// offer, and per offer the push services accepted. It names the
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
	// NotifyOffer calls it itself for a dropped-full-queue line — so the
	// hook can be entered from two goroutines at the same moment, though
	// the worker itself never calls it from more than one. It must not
	// block: it sits on the delivery path, where a Warn that waits is a
	// worker that delivers nothing, and on the request path through
	// NotifyOffer, whose whole promise is never to wait for anything.
	//
	// A caller that wants the messages must record them under its own
	// synchronisation — a mutex, or a send to a buffered channel that drops
	// rather than blocks when full — and must establish a happens-before
	// edge before reading them: stop the notifier, wait for Run to return,
	// then collect what was recorded. An unsynchronised slice behind this
	// hook is a data race with the worker, which is why "pass a function
	// that appends to a slice" is not a usable hook despite looking like one.
	Warn func(format string, v ...any)

	queue chan offer

	// timerQueue is the same bargain as queue for fired timers: NotifyTimer
	// hands a note over and returns, and one worker delivers. The two queues
	// are separate so an offer's path is untouched by a timer's — and the
	// other way round. The ask queue joins them on the same terms: a bell for
	// a waiting decision never rides on, or delays, an offer's or a timer's.
	timerQueue chan timerNote
	askQueue   chan pendingAsk
}

// NewNotifier returns the notifier for one store and subscription set. The
// queue is made here, so NotifyOffer on a Notifier nobody has Run yet never
// blocks; the deliveries wait in the channel until Run starts, which is how
// a test can hand in an offer and then decide when the worker wakes up.
func NewNotifier(st *store.Store, subs *Registry, p Pusher) *Notifier {
	return &Notifier{
		Store:      st,
		Subs:       subs,
		Pusher:     p,
		queue:      make(chan offer, queueSize),
		timerQueue: make(chan timerNote, queueSize),
		askQueue:   make(chan pendingAsk, queueSize),
	}
}

func (n *Notifier) warnf(format string, v ...any) {
	if n.Warn != nil {
		n.Warn(format, v...)
		return
	}
	log.Printf(format, v...)
}

// NotifyOffer hands one committed offer to the queue and returns without
// waiting for any network. That is its whole contract: an offer is a file
// write, and a person watching their phone is allowed to be one second late.
//
// A full queue drops the offer with a warning. The offer itself is safe in
// the conversation either way; what is lost is the notification, and the
// line in the log says which one.
func (n *Notifier) NotifyOffer(conversationID, offerID string) {
	select {
	case n.queue <- offer{conversationID: conversationID, offerID: offerID}:
	default:
		n.warnf("push of offer %s in conversation %s dropped: the push queue is full",
			offerID, conversationID)
	}
}

// NotifyTimer hands one fired row — timer or reminder — to the queue and
// returns without waiting for any network, exactly as NotifyOffer does its
// offers. The text is the line the scheduler appended to the conversation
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

// NotifyAsk hands one recorded ask to the queue and returns without waiting
// for any network, exactly as NotifyOffer does its offers. It belongs at the
// one moment an ask begins: the gate records it and calls this once. Not a
// poll, not the same call attempted again while it waits (the ask that
// already stands is the answer to that, and it already had its bell), and not
// a decline, an expiry or a decision — those are ends of an ask rather than
// askings.
//
// A full queue drops the notification with a warning. The ask itself is safe
// in the conversation either way — it survives a restart and answers to its
// id — and the line in the log says which one.
func (n *Notifier) NotifyAsk(conversationID, askID, tool string) {
	select {
	case n.askQueue <- pendingAsk{conversationID: conversationID, askID: askID, tool: tool}:
	default:
		n.warnf("push of ask %s in conversation %s dropped: the push queue is full",
			askID, conversationID)
	}
}

// Run delivers until ctx ends: the one goroutine per server that turns
// queued offers into pushes. A delivery that blocks for a minute delays the
// offers queued behind it and nothing else.
func (n *Notifier) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case o := <-n.queue:
			n.deliver(ctx, o)
		case t := <-n.timerQueue:
			n.deliverTimer(ctx, t)
		case a := <-n.askQueue:
			n.deliverAsk(ctx, a)
		}
	}
}

// deliverAsk sends ask a to every stored subscription: one push per
// subscription per ask, no retry, the same receipt-and-pruning bargain the
// offer and timer paths strike.
//
// The note is checked against the conversation before anything goes out: the
// ask must still be on the books and still waiting. A decision made between
// the recording and this delivery — clicked in another tab, on another
// screen, while this note sat in the queue — means the bell would ring for a
// question that no longer exists, and bells like that train a person to
// ignore the phone that is trying to reach them; an ask whose deadline passed
// in the meantime is the same case on a clock. A conversation that has gone
// missing between the gate and this delivery ends quietly, the way a deleted
// timer's does: the delete was the person's decision.
func (n *Notifier) deliverAsk(ctx context.Context, a pendingAsk) {
	body, waiting, err := n.askBody(a)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return
		}
		n.warnf("push of ask %s: %v", a.askID, err)
		return
	}
	if !waiting {
		return
	}
	subs := n.Subs.List()
	accepted := 0
	for _, sub := range subs {
		status, err := n.Pusher.Send(ctx, sub, body)
		switch {
		case err != nil:
			n.warnf("push of ask %s to %s: %v", a.askID, hostOf(sub.Endpoint), err)
		case status == http.StatusNotFound || status == http.StatusGone:
			if n.Subs.Remove(sub.Endpoint) {
				n.warnf("push of ask %s to %s: status %d — subscription removed",
					a.askID, hostOf(sub.Endpoint), status)
			}
		case status >= 200 && status < 300:
			accepted++
		default:
			n.warnf("push of ask %s to %s: status %d (not retried)",
				a.askID, hostOf(sub.Endpoint), status)
		}
	}
	if accepted > 0 {
		n.warnf("push of ask %s: %d of %d subscription(s) accepted", a.askID, accepted, len(subs))
	}
}

// askBody renders the payload for one ask and says whether the ask is still
// waiting in the conversation. The state string is the one approvals writes
// (approvals.StateWaiting); push reads it rather than importing the gate, the
// same way it reads the other meta fields this package already trusts.
func (n *Notifier) askBody(a pendingAsk) ([]byte, bool, error) {
	meta, err := n.Store.GetMeta(a.conversationID)
	if err != nil {
		return nil, false, fmt.Errorf("read conversation %s: %w", a.conversationID, err)
	}
	waiting := false
	for i := range meta.PendingActions {
		p := &meta.PendingActions[i]
		if p.ID == a.askID && p.State == "waiting" {
			waiting = true
			break
		}
	}
	if !waiting {
		return nil, false, nil
	}
	body, err := json.Marshal(AskPayload{
		Kind:           KindAsk,
		Title:          meta.Title,
		Prompt:         "`" + a.tool + "` is waiting for your decision.",
		ConversationID: a.conversationID,
		AskID:          a.askID,
		Tool:           a.tool,
	})
	if err != nil {
		return nil, false, fmt.Errorf("marshal the ask payload: %w", err)
	}
	return body, true, nil
}

// deliver sends offer o to every stored subscription. One push per
// subscription per offer: the loop has no retry, because a push service that
// said no to an offer about a decision that may already be made does not
// deserve a second question — the failure is logged, the offer goes on
// living in the conversation, and the person sees it there.
func (n *Notifier) deliver(ctx context.Context, o offer) {
	body, err := n.offerBody(o)
	if err != nil {
		n.warnf("push offer %s: %v", o.offerID, err)
		return
	}
	subs := n.Subs.List()
	accepted := 0
	for _, sub := range subs {
		status, err := n.Pusher.Send(ctx, sub, body)
		switch {
		case err != nil:
			n.warnf("push of offer %s to %s: %v", o.offerID, hostOf(sub.Endpoint), err)
		case status == http.StatusNotFound || status == http.StatusGone:
			// The push service says this subscription is gone — the browser
			// unsubscribed, or its endpoint aged out. The row is now a lie
			// about a browser that cannot be reached, and it goes.
			if n.Subs.Remove(sub.Endpoint) {
				n.warnf("push of offer %s to %s: status %d — subscription removed",
					o.offerID, hostOf(sub.Endpoint), status)
			}
		case status >= 200 && status < 300:
			accepted++
		default:
			// Everything else the far end said — a 400, a 429, a 500, a 3xx
			// from something that is not a push service at all — is one line and
			// no second attempt. Every status has to land somewhere, or an answer
			// outside the expected set is a push that silently did nothing.
			n.warnf("push of offer %s to %s: status %d (not retried)",
				o.offerID, hostOf(sub.Endpoint), status)
		}
	}
	// The receipt. A push the services accepted has no other trace, and the
	// one piece of evidence a notification that did not arrive needs is the
	// line saying the far end said yes — that is what separates "the server
	// never sent it" from "the browser was told and showed nothing". It is
	// one line per offer, offers are a person being asked something, and the
	// count is per subscription so a deployment watching two browsers can see
	// one of them refuse. Nothing with no subscription to notify logs a
	// receipt: an offer with nobody listening is the ordinary state of a
	// server that has never been subscribed to, not news.
	if accepted > 0 {
		n.warnf("push of offer %s: %d of %d subscription(s) accepted", o.offerID, accepted, len(subs))
	}
}

// offerBody renders the payload for one offer from the committed log: the
// conversation's title, the offer entry's prompt, and the two ids. The read
// is deliberately at delivery time — by then the write that triggered this
// is long since on disk, and re-reading is what keeps the pushed prompt the
// stored one.
func (n *Notifier) offerBody(o offer) ([]byte, error) {
	meta, err := n.Store.GetMeta(o.conversationID)
	if err != nil {
		return nil, fmt.Errorf("read conversation %s: %w", o.conversationID, err)
	}
	entries, err := n.Store.Read(o.conversationID)
	if err != nil {
		return nil, fmt.Errorf("read conversation %s: %w", o.conversationID, err)
	}
	prompt := ""
	found := false
	for i := range entries {
		e := &entries[i]
		if e.Role == store.RoleChoice && e.OfferID == o.offerID {
			prompt = e.Prompt
			found = true
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("conversation %s has no offer entry %s", o.conversationID, o.offerID)
	}
	return json.Marshal(Payload{
		Title:          meta.Title,
		Prompt:         prompt,
		ConversationID: o.conversationID,
		OfferID:        o.offerID,
	})
}

// deliverTimer sends timer t to every stored subscription: one push per
// subscription per fired timer, no retry, the same receipt-and-pruning
// bargain deliver strikes for offers. It is a separate path rather than a
// flag inside deliver so an offer's behaviour — payload, log lines, the
// whole of it — cannot be changed by anything a timer does.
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
// conversation's, read at delivery time the way an offer's is; the prompt is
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
