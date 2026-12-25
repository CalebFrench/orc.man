// Forcing one delivery attempt: POST /v1/offers/{id}/redeliver.
//
// The person's — or an operator's — answer to a held record: the ladder ran its
// length, the source stayed unreachable for about fifteen minutes, and the loop
// will not try again on its own. This endpoint asks for exactly one more attempt,
// waits for it, and reports the outcome, because the whole point of a manual
// retry is that a human knows whether the endpoint is back.
//
// It is a person-side route like the answers: no token; the session cookie and
// the `X-Requested-With: fetch` header guard it, as they guard every
// person-side /v1 route (see login.go). An offer id is the only address it
// takes — held records are keyed by offer, and an operator staring at a source's
// error has the offer id and nothing else; the conversation is found from the
// record.

package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"orc.man/internal/delivery"
)

// handleRedeliver forces one attempt at the offer's delivery and reports how it
// went, in the words of the record afterwards: internal/delivery's Outcome, whose
// status says where the delivery stands now and whose attempted says whether this
// call is the one that tried.
//
// Four answers, in the order they are decided:
//
//   - 400 for an empty id; a path that routed is not yet a request.
//
//   - 503 when no notifier is wired: there is nothing to force, and "200, nothing
//     happened" would be a lie about a delivery nobody runs.
//
//   - 404 when no conversation's deliveries record the offer — an offer that was
//     never answered, or one whose answer never went anywhere (a model-tool offer
//     has no deliver_to and gets no record). There is no pending delivery to do
//     anything about, and the ticket asks that this case do nothing, quietly.
//
//   - 409 while another forced attempt for this offer runs — the double-click, or
//     two windows both pressing send-again. (The loop cannot cross with it here:
//     the loop attempts only pending records, and a pending record is answered
//     without a claim.) Two requests carrying one answer at the same instant are
//     what the idempotency key exists to survive, but a server can at least not
//     manufacture them itself.
//
//   - Everything else is 200, because the call answered the question: attempted
//     true for the forced held record (outcome delivered or back to held again,
//     with the fresh last_error), attempted false for a record that put nothing on
//     the wire — one that needed no forcing (pending is already on the ladder,
//     delivered is finished, superseded has nothing to send), and one that cannot
//     be sent at all: a held record whose log holds no answer, or whose offer names
//     no deliver_to, stays held with that reason and stays unattempted, because an
//     attempt is a request and there is nothing here to request with.
func (s *Server) handleRedeliver(w http.ResponseWriter, r *http.Request) {
	offerID := strings.TrimSpace(r.PathValue("id"))
	if offerID == "" {
		s.replyError(w, http.StatusBadRequest, "redeliver: offer id is required")
		return
	}
	if s.Deliver == nil {
		s.warnf("redeliver offer %s: no delivery notifier is wired to this server", offerID)
		s.replyError(w, http.StatusServiceUnavailable,
			"redeliver: this server has no delivery notifier to attempt the send")
		return
	}

	// The attempt outlives this request if the browser gives up on it: the
	// delivery either reaches the source or does not, and the record is the
	// answer either way. WithoutCancel keeps the store writes honest under a
	// disconnect, and the per-request client timeout is what bounds the wait.
	out, err := s.Deliver.Redeliver(context.WithoutCancel(r.Context()), offerID)
	switch {
	case errors.Is(err, delivery.ErrAttemptRunning):
		s.replyError(w, http.StatusConflict,
			fmt.Sprintf("an attempt to deliver offer %s is already running; its answer will say how it went", offerID))
		return
	case err != nil:
		s.warnf("redeliver offer %s: %v", offerID, err)
		s.replyError(w, http.StatusInternalServerError, "redeliver: internal error")
		return
	case out.Status == "":
		s.replyError(w, http.StatusNotFound,
			fmt.Sprintf("no delivery recorded for offer %s: it was never answered, or its answer had nowhere to go", offerID))
		return
	}

	if out.Attempted && out.Status != delivery.StatusDelivered {
		// The retry landed where it started. The record keeps the reason; this
		// line is for whoever clicked on the operator's behalf.
		s.warnf("forced redelivery of offer %s ended %s: %s", offerID, out.Status, out.LastError)
	}
	s.replyJSON(w, http.StatusOK, out)
}
