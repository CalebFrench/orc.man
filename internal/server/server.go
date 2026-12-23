// Package server is the JSON HTTP API the front end talks to: open a
// conversation, list them, read one, post a message.
//
// Routing lives here, behind Register, so main.go stays config, listen and
// shutdown. The package owns nothing else: conversations are internal/store's,
// and the projection into model messages is internal/transcript's. A request
// body is validated and posted to the store; what the store returns is what the
// person gets back, with the envelope (seq, ts, id) the store stamped.
//
// Everything under /v1 answers with application/json, errors included, and
// every error body is written by one replyError so the shape cannot drift
// between handlers: {"error": "..."}. What a person is told stays short. The
// store says its errors may quote a path under the store root, so those go to
// Warn — a log — and never into a response; the response names the conversation
// id, which is what a person can act on.
//
// No model call happens here. A posted message is stored and comes back; the
// assistant's turn arrives with ticket model-wiring-and-budget-c97e3b18.
package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"orc.man/internal/store"
)

const (
	// DefaultTitle is the title a conversation gets when the request names
	// none, so the list always has something to show.
	DefaultTitle = "general"

	// maxEnvelopeBytes is the whole body a POST /v1/conversations may carry: a
	// title and a model name, so a body past it is a client mistake or an
	// attack rather than a request. 400, like every other malformed body.
	maxEnvelopeBytes = 4 << 10

	// maxContentBytes is the most text one message may carry. It is what the
	// limit is actually about, so it is checked against the decoded, trimmed
	// content and not against the body, and going over it is 413 naming it.
	maxContentBytes = 32 << 10

	// maxMessageBodyBytes caps the raw bytes read for a message POST. JSON can
	// turn one byte of text into six ("\u00XX"), so content of exactly the
	// limit can legitimately arrive in a body six times over; past that plus
	// the envelope there is no content under the limit left to find, and the
	// read stops there instead of buffering whatever the client felt like
	// sending.
	maxMessageBodyBytes = maxContentBytes*6 + maxEnvelopeBytes
)

// Server is the /v1 API over one conversation store.
//
// The zero value is not usable; call New. A Server holds no per-conversation
// state and is safe for concurrent use: the store owns the locks.
type Server struct {
	// Store is the conversation store the endpoints read and write.
	Store *store.Store

	// Warn receives one line per failure a person is told about in general
	// terms only — the store's detail, which may quote a path, is for the log.
	// Defaults to log.Printf; set it (tests, or a caller with its own logger)
	// after New and before use, the way store.Store does it.
	Warn func(format string, v ...any)
}

// New returns the API over st.
func New(st *store.Store) *Server { return &Server{Store: st} }

func (s *Server) warnf(format string, v ...any) {
	if s.Warn != nil {
		s.Warn(format, v...)
		return
	}
	log.Printf(format, v...)
}

// route is one line of the API table: the method and path pattern ServeMux
// registers, split into segments by noRouteHandler so an unmatched request can
// be told from a wrong-method one without a second copy of the routing.
type route struct {
	method  string
	path    string
	handler http.HandlerFunc
}

// Register adds the /v1 routes to mux, on the same method-and-path patterns
// main.go already uses. Registering twice on one mux panics: a Server is
// registered once.
func (s *Server) Register(mux *http.ServeMux) {
	routes := []route{
		{http.MethodPost, "/v1/conversations", s.handleCreate},
		{http.MethodGet, "/v1/conversations", s.handleList},
		{http.MethodGet, "/v1/conversations/{id}", s.handleGet},
		{http.MethodPost, "/v1/conversations/{id}/messages", s.handlePostMessage},
	}
	for _, rt := range routes {
		mux.HandleFunc(rt.method+" "+rt.path, rt.handler)
	}

	// A request that matched no route still answers in JSON: ServeMux's own
	// 404 and 405 are plain text, and a front end that parses an error body
	// cannot branch on a sentence. One catch-all with no method would do this
	// in a line, but ServeMux rejects a method-less pattern registered over a
	// more specific path against main.go's "GET /", so each method this API
	// speaks gets its own. The odd method (TRACE and friends) falls through to
	// ServeMux's plain-text 405; nothing the front end sends lands there.
	noRoute := s.noRouteHandler(routes)
	for _, method := range []string{
		http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch,
	} {
		mux.HandleFunc(method+" /v1", noRoute)
		mux.HandleFunc(method+" /v1/", noRoute)
	}
}

// noRouteHandler answers requests under /v1 that reached no route:
//
//   - the trailing slash of a real path (a "/v1/" catch-all takes
//     /v1/conversations/ before ServeMux could redirect it), so it redirects to
//     the path it stands for, with no body: every /v1 answer is JSON or is
//     nothing;
//   - a path that is a route under another method: 405 with Allow, which is
//     what ServeMux would have said, now in the JSON shape;
//   - anything else: 404.
func (s *Server) noRouteHandler(routes []route) http.HandlerFunc {
	shapes := make([][]string, len(routes))
	for i, rt := range routes {
		shapes[i] = pathSegments(rt.path)
	}

	return func(w http.ResponseWriter, r *http.Request) {
		got := pathSegments(r.URL.Path)
		var allowed []string
		for i, rt := range routes {
			if matchShape(shapes[i], got) {
				allowed = append(allowed, rt.method)
			}
		}

		if slices.Contains(allowed, r.Method) {
			// The methods only get here when the path carried a trailing slash
			// its route does not want; send the client to the canonical path.
			target := strings.TrimSuffix(r.URL.Path, "/")
			if target == "" {
				target = "/"
			}
			// Content-Type goes out even on the bodiless redirect: every /v1
			// answer announces JSON, so a client that branches on the header
			// never has to special-case the one response with no body.
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Location", target)
			w.WriteHeader(http.StatusMovedPermanently)
			return
		}
		if len(allowed) > 0 {
			slices.Sort(allowed)
			w.Header().Set("Allow", strings.Join(allowed, ", "))
			s.replyError(w, http.StatusMethodNotAllowed,
				fmt.Sprintf("%s is not allowed on %s", r.Method, r.URL.Path))
			return
		}
		s.replyError(w, http.StatusNotFound, fmt.Sprintf("no endpoint at %s", r.URL.Path))
	}
}

// pathSegments splits a path for shape matching, with no empty first or last
// element: "/" and "/v1/" both trim away, and "/v1/conversations/x" is
// ["v1", "conversations", "x"].
func pathSegments(path string) []string {
	return strings.Split(strings.Trim(path, "/"), "/")
}

// matchShape reports whether got follows the pattern's segments, where a
// "{name}" segment stands for any single one. It is deliberately shape-only:
// whether an id names a conversation is the store's answer, given by the real
// handler, not something routing decides.
func matchShape(pattern, got []string) bool {
	if len(pattern) != len(got) {
		return false
	}
	for i, p := range pattern {
		if strings.HasPrefix(p, "{") {
			continue
		}
		if p != got[i] {
			return false
		}
	}
	return true
}

// handleCreate opens a conversation. The owner is app and the body cannot say
// otherwise: DisallowUnknownFields refuses an "owner" field rather than ignore
// it, which is the same rule that keeps a message POST from accepting an
// author.
func (s *Server) handleCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title string `json:"title"`
		Model string `json:"model"`
	}
	if err := decodeBody(w, r, &body, maxEnvelopeBytes); err != nil {
		s.replyError(w, http.StatusBadRequest, "create conversation: "+err.Error())
		return
	}

	title := strings.TrimSpace(body.Title)
	if title == "" {
		title = DefaultTitle
	}
	m, err := s.Store.Create(store.NewConversation{
		Title: title,
		Model: strings.TrimSpace(body.Model),
		Owner: store.AuthorApp,
	})
	if err != nil {
		s.replyStoreError(w, "create conversation", "", err)
		return
	}
	s.replyJSON(w, http.StatusCreated, createdConversation{
		ID:      m.ID,
		Title:   m.Title,
		Model:   m.Model,
		Created: m.Created,
	})
}

// createdConversation is the POST /v1/conversations reply. The created id is
// the store's to generate and the caller's to keep; nothing else about the meta
// is this response's to report — GET /v1/conversations/{id} is.
type createdConversation struct {
	ID      string    `json:"id"`
	Title   string    `json:"title"`
	Model   string    `json:"model"`
	Created time.Time `json:"created"`
}

// conversationRow is one list row: enough to render the row, not the
// transcript. Title is the stored title (Create defaults it, so it is never
// empty); Last is the text of the newest entry.
type conversationRow struct {
	ID      string    `json:"id"`
	Title   string    `json:"title"`
	Updated time.Time `json:"updated"`
	Last    string    `json:"last"`
}

// handleList answers with every conversation, newest touched first — the
// store's List order, which is meta.Updated and nothing the server re-sorts.
func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	res, err := s.Store.List()
	if err != nil {
		s.warnf("list conversations: %v", err)
		s.replyError(w, http.StatusInternalServerError, "list conversations: internal error")
		return
	}

	rows := make([]conversationRow, 0, len(res.Metas))
	for _, m := range res.Metas {
		rows = append(rows, conversationRow{
			ID:      m.ID,
			Title:   m.Title,
			Updated: m.Updated,
			Last:    s.lastText(m.ID),
		})
	}
	// Damage is the store's report of a conversation directory whose meta.json
	// it could not read. There is no row to show for one, and the reason quotes
	// os errors, so it is logged and left out of the listing rather than shown.
	for _, d := range res.Damaged {
		s.warnf("conversation %s is damaged: %s", d.ID, d.Reason)
	}
	s.replyJSON(w, http.StatusOK, rows)
}

// lastText is the text of a conversation's newest entry: the last line of the
// log, because for anything the store wrote file order is seq order. A
// conversation whose log cannot be read gets an empty last and a line in the
// log — one damaged history does not take the whole list away — and an entry
// with no text of its own (an offer, say) contributes the empty string, which
// is the honest last word.
func (s *Server) lastText(id string) string {
	entries, err := s.Store.Read(id)
	if err != nil {
		s.warnf("read conversation %s for the list row: %v", id, err)
		return ""
	}
	if len(entries) == 0 {
		return ""
	}
	return entries[len(entries)-1].Content
}

// transcript is the GET /v1/conversations/{id} reply: the meta as meta.json
// holds it, and every entry. Entries is never JSON null, so the front end can
// iterate what it got: a conversation with no entries has [], and that is the
// difference between empty and absent.
type transcript struct {
	Meta    *store.Meta   `json:"meta"`
	Entries []store.Entry `json:"entries"`
}

// handleGet returns a conversation: its meta and every entry in seq order.
// Storage returns the log in file order, which is seq order for anything it
// wrote, and reordering what it holds is not this handler's to do.
func (s *Server) handleGet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	meta, err := s.Store.GetMeta(id)
	if err != nil {
		s.replyStoreError(w, "read conversation", id, err)
		return
	}
	entries, err := s.Store.Read(id)
	if err != nil {
		s.replyStoreError(w, "read conversation", id, err)
		return
	}
	if entries == nil {
		entries = []store.Entry{}
	}
	s.replyJSON(w, http.StatusOK, transcript{Meta: meta, Entries: entries})
}

// handlePostMessage appends one message. Author is app and role is user, both
// set here; the body carries content and nothing else, because
// DisallowUnknownFields refuses an author the server would then be lying
// about. The content is stored raw and comes back raw — no HTML escaping here,
// escaping is what the front end does at render time.
func (s *Server) handlePostMessage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	var body struct {
		Content string `json:"content"`
	}
	if err := decodeBody(w, r, &body, maxMessageBodyBytes); err != nil {
		// A body past the read cap cannot hold content under the 32 KiB limit
		// (see maxMessageBodyBytes), so it is the same refusal, only reached
		// before the content was decoded.
		if isOverLimit(err) {
			s.replyError(w, http.StatusRequestEntityTooLarge, contentTooLarge(0))
			return
		}
		s.replyError(w, http.StatusBadRequest, "post message: "+err.Error())
		return
	}

	content := strings.TrimSpace(body.Content)
	if content == "" {
		s.replyError(w, http.StatusBadRequest, "post message: content is required")
		return
	}
	if len(content) > maxContentBytes {
		s.replyError(w, http.StatusRequestEntityTooLarge, contentTooLarge(len(content)))
		return
	}

	e, err := s.Store.Append(id, store.Entry{
		Role:    store.RoleUser,
		Author:  store.AuthorApp,
		Content: content,
	})
	if err != nil {
		s.replyStoreError(w, "post message to conversation", id, err)
		return
	}
	s.replyJSON(w, http.StatusCreated, e)
}

// contentTooLarge is the 413 message. The limit is named in it because the
// person needs to know what "too long" was measured against; got is the size
// after trimming, or 0 when the body was refused before its content could be
// read.
func contentTooLarge(got int) string {
	if got == 0 {
		return fmt.Sprintf("message is over the %d KiB content limit", maxContentBytes/1024)
	}
	return fmt.Sprintf("message of %d bytes is over the %d KiB content limit",
		got, maxContentBytes/1024)
}

// decodeBody reads one JSON object of v's shape from the request body, at most
// limit bytes of it. The request has to be exactly that and nothing else:
//
//   - anything that is not one JSON object — empty, prose, a number, two
//     objects back to back — is refused, so a body cannot hide a second value
//     the handler never looked at;
//   - a field v does not declare is refused rather than ignored: an unknown
//     field means the client meant something, and dropping it quietly (an
//     author, a seq, a role) is how a lie gets stored;
//   - past the limit the read stops with *http.MaxBytesError, which is the
//     caller's to turn into the right status.
func decodeBody(w http.ResponseWriter, r *http.Request, v any, limit int64) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("body is not a JSON object")
		}
		return err
	}
	if dec.More() {
		return errors.New("body holds more than one JSON value")
	}
	return nil
}

// isOverLimit reports a body stopped by http.MaxBytesReader.
func isOverLimit(err error) bool {
	var over *http.MaxBytesError
	return errors.As(err, &over)
}

// replyStoreError answers a store failure. A conversation the store does not
// have and an id that is not one in the first place get the same 404: an id
// that cannot exist must not answer differently from one that does not, or the
// API leaks which shapes are taken. ErrInvalidEntry is the one a validated
// request should never reach (JSON hands valid UTF-8, and role and author are
// set here), so it is a 400 kept honest rather than a promise that cannot
// break. Everything else is this server's failure to answer and says no more
// than that, with the store's own words — which may quote a path under the
// store root — in the log.
func (s *Server) replyStoreError(w http.ResponseWriter, action, id string, err error) {
	subject := action
	if id != "" {
		subject += " " + id
	}
	switch {
	case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrInvalidID):
		s.replyError(w, http.StatusNotFound, fmt.Sprintf("no conversation %s", id))
	case errors.Is(err, store.ErrInvalidEntry), errors.Is(err, store.ErrAlreadyAnswered):
		s.warnf("%s: %v", subject, err)
		s.replyError(w, http.StatusBadRequest, subject+": refused")
	default:
		s.warnf("%s: %v", subject, err)
		s.replyError(w, http.StatusInternalServerError, subject+": internal error")
	}
}

// replyJSON is the only place a /v1 response writes status and body, so
// Content-Type is never the one a handler forgot.
func (s *Server) replyJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	enc := json.NewEncoder(w)
	// EscapeHTML(false): stored text comes back byte for byte, so an
	// "<img src=x onerror=alert(1)> that round-trips really does — Go's
	// default would turn it into \u003cimg …, which decodes to the same string
	// but is the server quietly rewriting what it holds in every raw body and
	// every log line of one. Escaping is the front end's job at render time.
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		// The status went out already, so all that is left is to say so: a
		// truncated response is on the record rather than silent.
		s.warnf("encode response (%d): %v", status, err)
	}
}

// replyError is the only writer of an error body, which is what keeps the shape
// from drifting between handlers: whatever went wrong, a client parses
// {"error": "..."} and reads one sentence.
func (s *Server) replyError(w http.ResponseWriter, status int, msg string) {
	s.replyJSON(w, status, errorBody{Error: msg})
}

// errorBody is every error response, and the only thing replyError can write.
type errorBody struct {
	Error string `json:"error"`
}
