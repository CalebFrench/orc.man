// The push surface: three endpoints and the moment a conversation's questions
// become a notification.
//
// GET  /v1/push/public_key  — the VAPID public key, the browser's
//                             applicationServerKey.
// POST   /v1/push/subscribe — store one PushManager subscription.
// DELETE /v1/push/subscribe — forget one.
//
// The two subscriptions writes sit behind the login when the server has one
// (guard's state-change side, CSRF header and all): the set of stored
// subscriptions is "who this server will notify", and an anonymous page that
// could add to it is a notification spam relay aimed at the owner's phone.
// GET is behind the login too, like everything under /v1, although its
// answer — a public key — is not a secret; what the login keeps out is an
// anonymous caller, and the key stays off unauthenticated surfaces with them.
//
// The endpoint rules are the one place this API says no to a browser, and
// they are worth the 400 they hand out: the stored URL is one the server
// will POST to later, carrying a signed VAPID assertion and a message that
// names one person's conversation. A URL on plain http would send all of
// that in the clear, and a URL long enough to be anything other than a push
// service's endpoint has no business being stored at all. So: https or 400,
// and 2 KiB or 400, and a host or 400 — the same shape of thinking that
// keeps webhook_url off file: and localhost ports.
//
// Questions reach the notifier from every place that changes how many of them
// a conversation has outstanding, and always from after the write that changed
// it: handleSourceEvent (a source's choice offer), appendTurn (the model's
// ask_user, whether the turn was waited for, streamed or event-triggered),
// runTicketCommand (the gate recording a new ask), handleAnswer, the two
// decision routes, both expiry routes, and handleDelete. They all call notifyQuestions, which names the conversation,
// hands it to the internal/push channel and returns — this request is over when
// the log write is, not when the push services have answered.
//
// Naming the conversation and not the question is the whole of the design: the
// notification says how many questions wait in that conversation, and that
// number is read back from the store on the way out. So a path that changes
// the count and says nothing leaves a row saying last time (the next one
// restates it), a path that says something when the count did not change costs
// a payload identical to the one before it, and two tabs deciding the same ask
// send the same message twice rather than two different ones.

package server

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"orc.man/internal/push"
)

// maxPushSubscribeBytes bounds a subscription body. The endpoint alone may
// run to 2 KiB — the limit the stored value must satisfy — and JSON escapes
// can stretch a stored string up to six times its decoded length, so the
// envelope gets 16 KiB: the 2 KiB endpoint escaped, plus the key material
// and its JSON, plus room for nobody to be clever in.
const maxPushSubscribeBytes = 16 << 10

// maxEndpointBytes is the endpoint's own ceiling, the one the ticket names:
// 2 KiB. Push services' endpoints run a few hundred bytes; anything longer
// is not a push endpoint, and a cap is what keeps a hostile or buggy
// subscriber from making the server store and POST to a megabyte-sized URL.
const maxEndpointBytes = 2 << 10

// pushPublicKeyReply is GET /v1/push/public_key's whole answer. The key is
// the base64url uncompressed P-256 point, applicationServerKey-shaped as
// PushManager.subscribe wants it; the browser converts it to bytes, the
// server never sees it come back.
type pushPublicKeyReply struct {
	PublicKey string `json:"public_key"`
}

// subscribeBody is POST /v1/push/subscribe's request: what
// PushSubscription.toJSON() prints, field for field — the endpoint, the
// expiry the browser reports (which this server does not act on: a push
// service's own expiry is a hint, and the 404/410 pruning is the real one),
// and keys with the browser's two public halves. decodeBody is strict about
// unknown fields, so expirationTime has to be named here even though it is
// discarded: it is in what every browser sends, and refusing it would be
// refusing the browser.
type subscribeBody struct {
	Endpoint       string `json:"endpoint"`
	ExpirationTime *int64 `json:"expirationTime"`
	Keys           struct {
		P256dh string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
}

// unsubscribeBody is DELETE /v1/push/subscribe's request. The endpoint is
// the subscription's identity — the only name a browser keeps for it — so
// the removal is keyed by it and nothing else.
type unsubscribeBody struct {
	Endpoint string `json:"endpoint"`
}

// pushStoreReply is what both writes answer: the endpoint acted on, and
// whether the set changed. The stored key material stays out of the reply —
// the caller just handed it over and has no need to see it echoed, and a
// response body is one more place credentials should not appear.
type pushStoreReply struct {
	Endpoint string `json:"endpoint"`
	Stored   bool   `json:"stored"`
}

func (s *Server) handlePushPublicKey(w http.ResponseWriter, r *http.Request) {
	if s.PushKeys == nil {
		s.replyError(w, http.StatusServiceUnavailable,
			"push: this server has no VAPID keys, so it has no push")
		return
	}
	s.replyJSON(w, http.StatusOK, pushPublicKeyReply{PublicKey: s.PushKeys.Public})
}

func (s *Server) handlePushSubscribe(w http.ResponseWriter, r *http.Request) {
	if s.Push == nil {
		s.replyError(w, http.StatusServiceUnavailable,
			"push: this server has no notifier wired, so there is nothing to subscribe to")
		return
	}
	var body subscribeBody
	if err := decodeBody(w, r, &body, maxPushSubscribeBytes); err != nil {
		if isOverLimit(err) {
			s.replyError(w, http.StatusRequestEntityTooLarge,
				fmt.Sprintf("push subscribe: a body over %d KiB is not one subscription",
					maxPushSubscribeBytes/1024))
			return
		}
		s.replyError(w, http.StatusBadRequest, "push subscribe: "+err.Error())
		return
	}
	endpoint := strings.TrimSpace(body.Endpoint)
	if problem := endpointProblem(endpoint); problem != "" {
		s.replyError(w, http.StatusBadRequest, "push subscribe: "+problem)
		return
	}
	// The keys are required but not validated beyond shape-by-absence: a
	// subscription whose p256dh is not a curve point is indistinguishable,
	// from here, from one whose push service will 500 tomorrow, and the
	// delivery log names the host and the reason the first time it fails.
	// What must not be possible is silently storing a half-subscription, so
	// an empty key is a 400 naming the field — the same bargain as every
	// required field in this API.
	if body.Keys.P256dh == "" {
		s.replyError(w, http.StatusBadRequest, "push subscribe: keys.p256dh is required")
		return
	}
	if body.Keys.Auth == "" {
		s.replyError(w, http.StatusBadRequest, "push subscribe: keys.auth is required")
		return
	}
	sub := push.Subscription{Endpoint: endpoint}
	sub.Keys.P256dh = body.Keys.P256dh
	sub.Keys.Auth = body.Keys.Auth
	if err := s.Push.Subs.Put(sub); err != nil {
		s.warnf("store push subscription: %v", err)
		s.replyError(w, http.StatusInternalServerError, "push subscribe: internal error")
		return
	}
	s.replyJSON(w, http.StatusCreated, pushStoreReply{Endpoint: endpoint, Stored: true})
}

func (s *Server) handlePushUnsubscribe(w http.ResponseWriter, r *http.Request) {
	if s.Push == nil {
		s.replyError(w, http.StatusServiceUnavailable,
			"push: this server has no notifier wired, so there is nothing to unsubscribe from")
		return
	}
	var body unsubscribeBody
	if err := decodeBody(w, r, &body, maxPushSubscribeBytes); err != nil {
		if isOverLimit(err) {
			s.replyError(w, http.StatusRequestEntityTooLarge,
				fmt.Sprintf("push unsubscribe: a body over %d KiB is not one endpoint",
					maxPushSubscribeBytes/1024))
			return
		}
		s.replyError(w, http.StatusBadRequest, "push unsubscribe: "+err.Error())
		return
	}
	endpoint := strings.TrimSpace(body.Endpoint)
	if endpoint == "" {
		s.replyError(w, http.StatusBadRequest, "push unsubscribe: endpoint is required")
		return
	}
	// Removing an endpoint that is not stored is a success with stored=false:
	// the caller's intent is "this must not receive pushes", and after this
	// call it does not, whether or not this server had heard of it.
	removed := s.Push.Subs.Remove(endpoint)
	s.replyJSON(w, http.StatusOK, pushStoreReply{Endpoint: endpoint, Stored: removed})
}

// endpointProblem is the stored-URL rule, in one place because the comment
// about why belongs in one place: the server will POST to this URL later,
// with a signed VAPID assertion and a message naming one person's
// conversation, so it must be an https URL (nothing less carries the
// assertion and the payload as far as a push service) of sane length (2 KiB
// — push endpoints are a few hundred bytes, and a longer string is not a
// URL anyone meant to store), with a host (a scheme is not a destination).
// The empty string means it may be stored.
func endpointProblem(endpoint string) string {
	if endpoint == "" {
		return "endpoint is required: the PushManager subscription's endpoint"
	}
	if len(endpoint) > maxEndpointBytes {
		return "endpoint is longer than 2 KiB"
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return "endpoint is not a URL"
	}
	if u.Scheme != "https" {
		return "endpoint must be an https URL"
	}
	return ""
}

// notifyQuestions hands the conversation whose outstanding questions may have
// changed to the push notifier, if this server has one. Every path that moves
// that count calls it and none of them waits: the notification is a courtesy
// to a phone three seconds from now, the log write is the thing that happened.
//
// What a caller does not say matters as much as what it does. There is no
// "new question" and no "question closed" to choose between, and no count to
// pass: internal/push reads the conversation and decides what the row says,
// so a caller cannot be wrong about it. A server assembled without a push
// notifier (every approval test that does not ask for one) rings nothing.
func (s *Server) notifyQuestions(conversationID string) {
	if s.Push == nil {
		return
	}
	s.Push.NotifyQuestions(conversationID)
}
