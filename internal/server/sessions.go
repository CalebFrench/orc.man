// The source session endpoint: POST /v1/sources/sessions/repoint, which moves a
// conversation's session key to a new string when the source's own id for it changes.
//
// The protocol — which conversation a key names, what an alias costs, what a collision
// means — is internal/sources'; this file is the HTTP half: decode two strings, hand
// them over with the subject the bearer token authenticated as, and turn what came back
// into a status. Nothing here touches a log: a re-point is a rename, and the entries a
// conversation holds are not about the string its source calls it by.

package server

import (
	"errors"
	"fmt"
	"net/http"

	"orc.man/internal/sources"
)

// maxRepointBodyBytes caps the raw bytes read for one re-point. The largest body that
// can pass validation is two 128-byte keys, and JSON escapes one byte of text into six
// ("\u00XX"), so 2 KiB is past any request that could be accepted and short enough that
// a client cannot make this server buffer what it liked. Same reasoning as
// maxEventBodyBytes, at a thirty-second of its size: an event carries an offer, this
// carries two strings.
const maxRepointBodyBytes = 2 << 10

// repointBody is the request: the key as it is and the key as it should be. Both are
// session strings and are checked by the session's own rule, so `from` and `to` name
// themselves in a 400 the way `session` does on an event.
type repointBody struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// repointReply is what a re-point answers: the conversation, which did not change, the
// two keys, and whether the old one still resolves. `aliased` is in the reply rather
// than only in the README because a source deciding whether it can keep posting under
// the old string should not have to guess what the server decided.
type repointReply struct {
	ConversationID string `json:"conversation_id"`
	From           string `json:"from"`
	To             string `json:"to"`
	Aliased        bool   `json:"aliased"`
}

// handleSourceRepoint re-points one of the presenting token's session keys.
//
// Ownership cannot be crossed here, and that is the whole safety argument: `from` is
// resolved within the subject requireToken authenticated, so a key belonging to another
// source is the same 404 it is to a key that was never opened — the API never says a
// string is somebody else's — and no conversation id appears in the body for a source to
// guess at.
func (s *Server) handleSourceRepoint(w http.ResponseWriter, r *http.Request) {
	var body repointBody
	if err := decodeBody(w, r, &body, maxRepointBodyBytes); err != nil {
		if isOverLimit(err) {
			s.replyError(w, http.StatusRequestEntityTooLarge,
				fmt.Sprintf("session re-point: a body over %d KiB cannot be two session keys", maxRepointBodyBytes/1024))
			return
		}
		s.replyError(w, http.StatusBadRequest, "session re-point: "+err.Error())
		return
	}

	res, err := sources.Repoint(s.Store, sourceSubject(r), body.From, body.To)
	if err != nil {
		s.replyRepoint(w, res, err)
		return
	}
	s.replyJSON(w, http.StatusOK, repointReply{
		ConversationID: res.ConversationID,
		From:           res.From,
		To:             res.To,
		Aliased:        res.Aliased,
	})
}

// replyRepoint answers a refused re-point. The three refusals are sources' own words
// about ids, so they go out as written; anything behind them is storage's, and storage
// says its errors may quote a path — those go to the log with replyStoreError.
func (s *Server) replyRepoint(w http.ResponseWriter, res sources.RepointResult, err error) {
	var fieldErr *sources.FieldError
	if errors.As(err, &fieldErr) {
		s.replyError(w, http.StatusBadRequest, "session re-point: "+err.Error())
		return
	}
	var taken *sources.SessionTakenError
	if errors.As(err, &taken) {
		s.replyError(w, http.StatusConflict, err.Error())
		return
	}
	// The same 404 an event under a session nobody opened gets: this source has no
	// conversation under that key, which is all a source may be told about a key some
	// other source might hold.
	if errors.Is(err, sources.ErrNoSession) {
		s.replyError(w, http.StatusNotFound, err.Error())
		return
	}
	s.replyStoreError(w, "session re-point", res.ConversationID, err)
}
