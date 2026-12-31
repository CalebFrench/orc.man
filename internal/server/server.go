// Package server is the JSON HTTP API the front end talks to: open a
// conversation, list them, read one, post a message — and the front end
// itself, the embedded files Register mounts at "/" when Server.Web is set
// (see static.go).
//
// Routing lives here, behind Register, so main.go stays config, listen and
// shutdown. The package owns nothing else: conversations are internal/store's,
// and the projection into model messages is internal/transcript's. A request
// body is validated and posted to the store; what the store returns is what the
// person gets back, with the envelope (seq, ts, id) the store stamped.
//
// Everything under /v1 answers with application/json, errors included, and
// every error body is written by one replyError so the shape cannot drift
// between handlers: {"error": "..."} — the one exception being a posted message
// that asks to be streamed, which answers application/x-ndjson through the one
// framer in stream.go. What a person is told stays short. The
// store says its errors may quote a path under the store root, so those go to
// Warn — a log — and never into a response; the response names the conversation
// id, which is what a person can act on.
//
// One posted message is one turn: the sender's words, the model's answer, and
// what the call measured. handlePostMessage is the whole of it, and it is the one
// place in this package that calls a model — see the note on turn there. The turn
// can be waited for or streamed as it is produced; both live behind that one
// handler, and both append the same two entries — streamed framing, commit points
// and terminal lines are stream.go's.
//
// The /v1/conversations/* and /v1/offers/* surface is the person's: when a
// login is configured (auth.password_hash, or the file auth.password_hash_file
// names — see login.go) every request there carries the orcman_session cookie
// an earlier POST /login set, and one without gets the JSON 401. State-changing
// /v1 calls additionally demand `X-Requested-With: fetch`, the header the
// embedded page sends, so no cross-site form can answer an offer; the cookie is
// SameSite=Strict as well, and the two guards are belt and braces precisely
// because a form can carry neither. With no login configured the surface is as
// open as it has ever been, which is a loopback-and-no-proxy thing only —
// serve refuses to start a reachable server without a password.
//
// The /v1/sources/* surface belongs to sources and demands Authorization:
// Bearer <token> — an internal/authz token — on every request; missing, unknown
// and revoked tokens all get the same 401, byte for byte, so the API never says
// which one it was. It is token-only and never consults a session: a source has
// no browser and no cookie, and the session check must not be able to lock it
// out. A source create owns what it creates (meta.owner is token:<name>) and
// may append only to its own conversations: another token's, or app's, are 403.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"orc.man/internal/approvals"
	"orc.man/internal/auth"
	"orc.man/internal/authz"
	"orc.man/internal/compact"
	"orc.man/internal/delivery"
	"orc.man/internal/model"
	"orc.man/internal/naming"
	"orc.man/internal/push"
	"orc.man/internal/store"
	"orc.man/internal/timers"
	"orc.man/internal/transcript"
)

const (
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

// Server is the /v1 API over one conversation store and one model client.
//
// The zero value is not usable; call New. A Server is safe for concurrent use:
// the store owns the locks, and the model client holds nothing a turn depends
// on. The one state it keeps is in-flight marks — which conversations have a
// model turn running, which one a delete holds — and every entry in them is a
// request that has not returned yet (see inflight.go).
type Server struct {
	// Store is the conversation store the endpoints read and write.
	Store *store.Store

	// Model is the router a posted message is answered by: the wiring internal/model
	// builds from config, with the router address, the default model, the system
	// prompt, the timeout and the working window already in it. A Server without one
	// answers every post with a 500 naming itself, because there is nothing to answer
	// with — see handlePostMessage.
	Model *model.Client

	// Web is the filesystem holding the browser page under the directory
	// SiteDir — what main.go's `//go:embed web` is, and what a test hands in
	// as an fstest.MapFS wearing the same shape. nil serves no page at all:
	// the API alone. The static handler can read nothing but this filesystem,
	// so whatever the embed left out does not exist to a request, however the
	// request spells its path — see static.go.
	Web fs.FS

	// Tokens is the table that authenticates /v1/sources/*. nil means no data
	// dir was wired to a token table, which is indistinguishable from a table
	// with no tokens: every source request gets the same 401 the table itself
	// would hand out. Set it after New and before use, the way Warn is set.
	Tokens *authz.Tokens

	// Compact carries a conversation that has filled its working window on to a new
	// one: internal/compact wired from compaction.method, which is what main does.
	//
	// nil leaves a conversation to grow. The over-window line is still said, and
	// nothing else happens — the same server as before compaction existed, which is
	// what a caller that did not ask for compaction gets, and what a test of the turn
	// wants: a turn that compacts makes two model calls, and a test about what one turn
	// sends should not be paying for a second one it is not asserting on.
	Compact *compact.Compactor

	// Deliver is the answer notifier: internal/delivery over the same store, the
	// way main.go wires it. It is a pointer to a loop, not a dependency the
	// endpoints call on their way to anything — answering only writes the record,
	// which is store work.
	//
	// nil leaves one endpoint out of the world: POST /v1/offers/{id}/redeliver
	// answers 503 saying there is no notifier to ask, because a delivery nobody
	// runs cannot be forced. Everything else — answering, the records themselves —
	// is store state and unaffected.
	Deliver *delivery.Notifier

	// Push is the browser notifier: internal/push over the same store and the
	// same data dir, the way Deliver is wired. Its subscription store backs
	// POST and DELETE /v1/push/subscribe, and a committed offer is handed to
	// its channel — a handoff, never a wait, so no request here is slower
	// because a push service is.
	//
	// nil leaves the three /v1/push/* endpoints answering 503 and notifyQuestions
	// doing nothing: a server assembled without one (a test of something
	// else) behaves exactly as it did before push existed.
	Push *push.Notifier

	// PushKeys is the server's VAPID pair, whose public half GET
	// /v1/push/public_key hands out as applicationServerKey. main.go loads
	// or generates it before building the mux, so a server without one is
	// hand-assembled, and the endpoint says 503 rather than invent a key.
	PushKeys *push.Keys

	// Timers is the durable timer scheduler the turn tools act on
	// (internal/timers), over the same store and data dir, the way Push is
	// wired. main.go builds it and runs its Run under the server context.
	//
	// nil leaves the three timer tools declared to the model but not
	// runnable: a call naming one takes the path a call to a function this
	// server never offered always took — the reply stored as text, the log
	// line naming it. A hand-assembled server (a test of something else)
	// behaves exactly as it did before timers existed.
	Timers *timers.Scheduler

	// Tickets is the orc.ai operator endpoint the ticket tools call: the
	// *orcai.Client main.go connects at startup, wired the way Timers is.
	//
	// nil — orc.ai not configured, or not reachable when the process started,
	// which is the case the startup log line announces — leaves the ticket
	// tools undeclared and unrunnable: a call naming one of the endpoint's
	// commands takes the path a call to a function this server never offered
	// always took, the reply stored as text with the log line naming it. Chat
	// itself runs identically without it; see tickets.go.
	Tickets TicketRunner

	// Approvals is the change gate: internal/approvals over the same store,
	// wired the way Tickets is, and main.go wires it whenever the server can
	// change anything at all.
	//
	// A gated call never reaches Tickets.Call: the model reads a tool result
	// that starts "not executed", the ask waits in the conversation's meta for
	// the person, and the decision routes run the stored bytes if they allow.
	// nil leaves ticket calls running as they did before the gate existed —
	// what a hand-assembled server (a test of something else) gets; no wiring
	// main.go does has that hole.
	Approvals *approvals.Manager

	// Warn receives one line per failure a person is told about in general
	// terms only — the store's detail, which may quote a path, is for the log.
	// Defaults to log.Printf; set it (tests, or a caller with its own logger)
	// after New and before use, the way store.Store does it.
	Warn func(format string, v ...any)

	// PasswordHash is the bcrypt hash of the one user's password, resolved by
	// serve from auth.password_hash or the file auth.password_hash_file names.
	// Empty means no login is configured: Register serves the /v1 surface and
	// the site exactly as they ran before a login existed — sound while only
	// loopback can reach the listener, which is what serve also checks.
	PasswordHash string

	// Sessions is the login session table of the data dir (internal/auth).
	// A Server with a PasswordHash and no Sessions has login disabled: the
	// pair arrives together or not at all, and the half of it alone is a
	// wiring mistake, not a second mode. Set it after New and before use.
	Sessions *auth.Sessions

	// TrustProxyHeaders is server.trust_proxy_headers: whether Forwarded and
	// X-Forwarded-Proto are read at all, for the cookie's Secure flag, for the
	// scheme /health reports and for which address the login throttle counts.
	// Off by default, and off is the safe answer: a client must not be able to
	// claim `https` to a plain-http listener.
	TrustProxyHeaders bool

	// loginLimit is the in-memory five-failures-a-minute window on POST /login.
	// Made by New; no caller wires it.
	loginLimit *auth.LoginLimit

	// holds is the in-flight record DELETE consults and the message paths mark:
	// model turns per conversation, and the conversation a delete is holding.
	// Made by the zero value; no caller wires it (see inflight.go).
	holds convHolds
}

// New returns the API over st, answered by mc. mc is required in everything but
// the compiler: a Server with no client stores what a person says and cannot
// answer it, which is what handlePostMessage says when it happens rather than
// something quieter.
func New(st *store.Store, mc *model.Client) *Server {
	return &Server{Store: st, Model: mc, loginLimit: auth.NewLoginLimit()}
}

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
		{http.MethodPost, "/v1/conversations", s.guard(s.handleCreate, true)},
		{http.MethodGet, "/v1/conversations", s.guard(s.handleList, false)},
		{http.MethodGet, "/v1/conversations/{id}", s.guard(s.handleGet, false)},
		{http.MethodPost, "/v1/conversations/{id}/messages", s.guard(s.handlePostMessage, true)},
		{http.MethodPost, "/v1/conversations/{id}/answers", s.guard(s.handleAnswer, true)},
		// One pending ask, decided by its id on the person's own authenticated
		// surface — the guard's rules and nothing looser, because this is the one
		// route that lets a call through that the model was stopped from making.
		// There is no model-facing door to it: no tool dispatches here, and the
		// source token surface does not carry it (see approval.go).
		{http.MethodPost, "/v1/conversations/{id}/pending/{action}/decision", s.guard(s.handlePendingDecision, true)},
		// A standing allow for one tool in this conversation, and its removal.
		{http.MethodPost, "/v1/conversations/{id}/grants", s.guard(s.handleGrantAdd, true)},
		{http.MethodDelete, "/v1/conversations/{id}/grants/{tool}", s.guard(s.handleGrantRevoke, true)},
		// Throw one conversation away for good. State-changing in the guard's sense
		// like every write: with a login configured it needs the session and the
		// fetch header, and gets the 401 and the 403 those checks already hand out.
		{http.MethodDelete, "/v1/conversations/{id}", s.guard(s.handleDelete, true)},
		// One offer's delivery, forced from `held`. Keyed by offer rather than
		// conversation because the offer id is what a held record is found by and
		// what a source's error message would quote; the conversation is looked up
		// from the record (see internal/delivery's Redeliver).
		{http.MethodPost, "/v1/offers/{id}/redeliver", s.guard(s.handleRedeliver, true)},
		// The browser push surface: the VAPID public key the page needs to
		// subscribe, and the subscription store beside it. The writes are
		// state changes in the full sense — session when there is a login,
		// CSRF header always — because "who does this server notify" is not a
		// question an unauthenticated page gets to answer. See push.go.
		{http.MethodGet, "/v1/push/public_key", s.guard(s.handlePushPublicKey, false)},
		{http.MethodPost, "/v1/push/subscribe", s.guard(s.handlePushSubscribe, true)},
		{http.MethodDelete, "/v1/push/subscribe", s.guard(s.handlePushUnsubscribe, true)},
		// The source half: the same two writes a person can make, behind a
		// bearer token, with the token's subject as owner and author.
		{http.MethodPost, "/v1/sources/conversations", s.requireToken(s.handleSourceCreate)},
		{http.MethodPost, "/v1/sources/conversations/{id}/messages", s.requireToken(s.handleSourceMessage)},
		// And the event protocol: a choice offer or an outcome, into a
		// conversation the source names with its own session key.
		{http.MethodPost, "/v1/sources/events", s.requireToken(s.handleSourceEvent)},
		// The same conversation under a different key of the source's own, for when
		// its id for it changes.
		{http.MethodPost, "/v1/sources/sessions/repoint", s.requireToken(s.handleSourceRepoint)},
	}
	for _, rt := range routes {
		mux.HandleFunc(rt.method+" "+rt.path, rt.handler)
	}

	// The page, when an embedded site was wired in: "/" is the catch-all the
	// placeholder in main.go used to be, and the /v1 routes above and /health
	// beside it are registered on more specific patterns, so they keep their
	// paths. See handleSite for what the file server can and cannot reach,
	// and RejectDotSegments for the request paths that never get to it.
	//
	// With a login configured the whole site sits behind the session check and
	// sends an unauthenticated visitor to /login — the shell is the person's,
	// not a poster for it. /login and /logout are registered on more specific
	// patterns beside it, and both stay reachable without a session: that is
	// what they are for.
	if s.Web != nil {
		var site http.Handler = s.handleSite()
		if s.loginEnabled() {
			gated := auth.RequireUser(s.Sessions, requireLoginRedirect)(site)
			shell := site
			site = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if PublicShell[r.URL.Path] {
					shell.ServeHTTP(w, r)
					return
				}
				gated.ServeHTTP(w, r)
			})
		}
		mux.Handle("GET /", site)
	}
	if s.loginEnabled() {
		mux.HandleFunc("GET "+LoginPage, s.handleLoginPage)
		mux.HandleFunc("POST "+LoginPage, s.handleLogin)
		mux.HandleFunc("POST "+LogoutPage, s.handleLogout)
	}

	// A request that matched no route still answers in JSON: ServeMux's own
	// 404 and 405 are plain text, and a front end that parses an error body
	// cannot branch on a sentence. One catch-all with no method would do this
	// in a line, but ServeMux rejects a method-less pattern registered over a
	// more specific path against the "GET /" this function registers a few lines
	// above, so each method this API speaks gets its own. The odd method (TRACE
	// and friends) falls through to ServeMux's plain-text 405; nothing the front
	// end sends lands there.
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

// unauthorizedMessage is every 401 this API gives, and the only wording any
// of them can have: missing, unknown and revoked tokens get byte-identical
// bodies, so the API never says which one it was. What a client may be told —
// that a bearer token is wanted — is the same in all three cases anyway.
const unauthorizedMessage = "unauthorized: a bearer token is required"

// requireToken wraps a source handler with bearer authentication. A request
// that does not carry a token internal/authz recognises gets the 401 and its
// handler never runs; one that does carries its subject — "token:<name>" — on
// the context for the handler to set as owner and author.
//
// The failure is not warned about: an unauthenticated poke is client noise,
// not a server problem, and a request flooded with wrong tokens must not
// become a flooded log. What is warned about is a token store that cannot be
// read, and that line names the file, never the token.
func (s *Server) requireToken(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		subject, ok := s.authenticate(r)
		if !ok {
			w.Header().Set("WWW-Authenticate", "Bearer")
			s.replyError(w, http.StatusUnauthorized, unauthorizedMessage)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), subjectKey{}, subject)))
	}
}

// authenticate extracts the bearer token from Authorization and returns the
// subject it authenticates as. Anything that is not a Bearer scheme with a
// token after it, any token the table does not accept, and a table that is
// missing or unreadable all answer ("", false) — the caller's single 401.
func (s *Server) authenticate(r *http.Request) (string, bool) {
	scheme, presented, found := strings.Cut(strings.TrimSpace(r.Header.Get("Authorization")), " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	presented = strings.TrimSpace(presented)
	if presented == "" || s.Tokens == nil {
		return "", false
	}
	subject, err := s.Tokens.Verify(presented)
	if err != nil {
		// The presenter is not the one at fault, but nobody else can answer
		// for what the file says either: no subject, and the file in the log.
		s.warnf("verify source token: %v", err)
		return "", false
	}
	if subject == "" {
		return "", false
	}
	return subject, true
}

// subjectKey is the context key for the authenticated source's subject. A
// dedicated empty struct so no other package's value can collide with it.
type subjectKey struct{}

// sourceSubject is the subject requireToken put on the request. It returns ""
// for a request that never went through the middleware, and authz.MayWrite
// refuses an empty subject, so a handler wired without authentication fails
// closed rather than writing as everybody.
func sourceSubject(r *http.Request) string {
	subject, _ := r.Context().Value(subjectKey{}).(string)
	return subject
}

// handleCreate opens a conversation for the person. The owner is app and the
// body cannot say otherwise: DisallowUnknownFields refuses an "owner" field
// rather than ignore it, which is the same rule that keeps a message POST from
// accepting an author.
func (s *Server) handleCreate(w http.ResponseWriter, r *http.Request) {
	s.createConversation(w, r, store.AuthorApp)
}

// handleSourceCreate opens a conversation owned by the authenticated source:
// meta.owner is its subject, token:<name>, which is what gates its later
// appends and no other token's. The body is the same envelope as the person's
// create, and the same rule holds — owner and author are the server's to set.
func (s *Server) handleSourceCreate(w http.ResponseWriter, r *http.Request) {
	s.createConversation(w, r, sourceSubject(r))
}

// createConversation is POST /v1/conversations and POST
// /v1/sources/conversations as one code path: the owner is passed in, never
// parsed, so neither body can put an owner on the record the server did not
// set.
func (s *Server) createConversation(w http.ResponseWriter, r *http.Request, owner string) {
	var body struct {
		Title string `json:"title"`
		Model string `json:"model"`
	}
	if err := decodeBody(w, r, &body, maxEnvelopeBytes); err != nil {
		s.replyError(w, http.StatusBadRequest, "create conversation: "+err.Error())
		return
	}

	// A request that names none gets a generated name — three words from the
	// lists in internal/naming, drawn once here and stored in meta.Title like
	// any other title, so every later read reports the same name and nothing
	// regenerates it. The body's own title stays authoritative: sources and any
	// caller that names its conversation get the name it asked for.
	title := strings.TrimSpace(body.Title)
	if title == "" {
		title = naming.Name()
	}
	m, err := s.Store.Create(store.NewConversation{
		Title: title,
		Model: strings.TrimSpace(body.Model),
		Owner: owner,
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
// transcript. Title is the stored title — the caller's own, or the generated
// three words Create drew when the request named none, so it is never empty;
// Last is the text of the newest entry, which the page shows elsewhere and
// not in the row.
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

// transcriptBody is the GET /v1/conversations/{id} reply: the meta as meta.json
// holds it, and every entry. Entries is never JSON null, so the front end can
// iterate what it got: a conversation with no entries has [], and that is the
// difference between empty and absent.
type transcriptBody struct {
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
	// The asks are shown runnable, not merely stored: an expired ask whose
	// sweep has not come round yet is not a thing this person can answer, and
	// a reconnecting client offered one would click into a 410. The sweep
	// still removes the row and says the stale line; this only declines to
	// present what the deadline has already decided.
	now := time.Now()
	if s.Approvals != nil {
		now = s.Approvals.Current()
	}
	meta.PendingActions = approvals.StillRunnable(meta.PendingActions, now)
	s.replyJSON(w, http.StatusOK, transcriptBody{Meta: meta, Entries: entries})
}

// handleDelete throws one conversation away for good: its directory, its log and
// its meta together, with no trash, no tombstone and no undo.
//
// The refusal comes before the filesystem does: a conversation with a model turn
// running in it, or another delete already holding it, is 409 naming which — the
// turn's caller is mid-answer and its person has not been told their conversation is
// gone, and nothing is removed on the way to saying no. An id that is not one, or
// names no conversation, is the same 404 sentence every other handler gives for those.
// Success is 204 with no body: there is nothing left to describe — the conversation
// has no meta to report, no entries, not even a last word — and an empty JSON object
// would claim a thing about an absence. The store checks the id's shape before any
// path is built, so no id can aim this removal outside the data dir.
func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	if reason, ok := s.holds.claimDelete(id); !ok {
		s.replyError(w, http.StatusConflict, "delete conversation "+id+" refused: "+reason)
		return
	}
	defer s.holds.endDelete(id)

	if err := s.Store.Delete(id); err != nil {
		s.replyStoreError(w, "delete conversation", id, err)
		return
	}
	// The conversation is gone, so its timers go with it: no pending bell is
	// left owed to a log nobody will read again. Deleting first and dropping
	// the timers second means a fire racing from here on loses on the store's
	// own lock — the append answers ErrNotFound and the scheduler drops the
	// timer quietly (see internal/timers' fire) — rather than resurrecting
	// the directory through the store's create-on-append.
	if s.Timers != nil {
		s.Timers.RemoveConversation(id)
	}
	// And its pending questions go with them, including on the phone that was
	// told about one: the conversation is gone, so its count is 0, and the
	// recompute that says so is the retraction that closes the row.
	s.notifyQuestions(id)
	// 204, and no body to go with it — the one /v1 answer that declares nothing,
	// because a Content-Type would speak of a body this response does not have.
	w.WriteHeader(http.StatusNoContent)
}

// handlePostMessage takes the person's message and answers it: the person's turn
// and the model's turn land together, and the response is what was added. It is
// one line: the work is postMessage, shared with the source endpoint so both
// surfaces answer a turn the same way and differ only in who authored it.
//
// Author is app and role is user, both set by the server; the body carries content
// and nothing else, because DisallowUnknownFields refuses an author the server would
// then be lying about. The content is stored raw and comes back raw — no HTML
// escaping here, escaping is what the front end does at render time.
//
// # The order, and why nothing lands when the call fails
//
// The transcript sent is the log as stored plus this message, and neither entry is
// appended until the router has answered. A turn that failed is therefore not in
// the log at all: the person's words are not stored behind an answer that never
// came, and a client that retries the post does not append them a second time.
// The cost of that is honest — a failure loses what was typed, and the front end
// holds it — and it is the alternative to a log that can hold a question with no
// reply beside it. Once the answer is in hand the user entry goes first and the
// model's turn second, because that is the order the next projection has to read.
//
// One window is not covered by that, and it belongs to the store rather than to the
// turn: when the second Append fails after the first landed, the log holds the
// person's message with no reply beside it. The endpoint answers 500, the next
// projection shows a question the model was asked and never answered, and the repair
// is the same repair as any other damaged log — not something this handler can undo
// without rewriting a conversation it has no business rewriting.
//
// # What the model's turn is
//
// An ordinary reply is one assistant entry authored app. A call that answered with
// ask_user is instead one choice entry: the offer, with an id minted here and one
// id per option, and the response says {"offer": …} where it would have said
// {"entry": …}. A call that cannot be made into an offer — arguments that do not
// parse, no usable option, a function nobody offered — is an assistant entry
// holding what the model said raw, plus a log line naming the conversation, which
// is how a model that invented a tool becomes visible instead of becoming silence.
//
// The id the upstream gave the call is not stored anywhere: Project mints
// call_<offer_id> for the round-trip an answered offer becomes, and that is the
// only id a transcript of it needs. See appendTurn.
func (s *Server) handlePostMessage(w http.ResponseWriter, r *http.Request) {
	s.postMessage(w, r, store.AuthorApp)
}

// handleSourceMessage appends a source's message, and ownership is decided
// before the body is read: a conversation the presented token does not own —
// another token's, or the person's — is 403 whatever the body claims, and a
// conversation that does not exist is 404 whatever the token. What lands is
// the shape the person's posts get, with author set to the token's subject and
// never to anything the body brought.
func (s *Server) handleSourceMessage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	meta, err := s.Store.GetMeta(id)
	if err != nil {
		s.replyStoreError(w, "read conversation", id, err)
		return
	}
	subject := sourceSubject(r)
	if !authz.MayWrite(subject, meta.Owner) {
		// One message for another token's conversation and for app's: which
		// kind it is tells a source nothing it may act on, and naming the
		// owner would name another source's token to it.
		s.replyError(w, http.StatusForbidden,
			fmt.Sprintf("conversation %s belongs to another owner", id))
		return
	}
	s.postMessage(w, r, subject)
}

// postMessage is the shared append behind both message endpoints: the author
// comes from the handler that authenticated the request, and the body
// contributes content and nothing else.
func (s *Server) postMessage(w http.ResponseWriter, r *http.Request, author string) {
	id := r.PathValue("id")

	var body struct {
		Content string `json:"content"`
		// Stream asks for the answer as it is produced instead of all at once:
		// an application/x-ndjson body of delta lines and one terminal line,
		// written by streamTurn. Absent or false is the waited answer, unchanged
		// down to its bytes; a source's post may ask for it too, since it is
		// the same shared turn.
		Stream bool `json:"stream"`
		// Timezone is the IANA zone the poster's browser clock reads — the
		// page's Intl-resolved answer, sent with every message so a reminder's
		// "9 pm" is read against the clock the person actually wears. It is
		// recorded on the conversation (store.Meta.DeviceZone) and never
		// decides anything on its own: set_reminder resolves against it only
		// when the call names no zone. Absent, empty, or not a zone this
		// binary can load, the previous record stands — a message is answered
		// on its content whatever its clock claims, and the server's own
		// machine zone is never the fallback (see internal/timers.ResolveZone).
		Timezone string `json:"timezone"`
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

	if s.Model == nil {
		// Not the poster's problem and not the router's: this server was built without
		// the thing that answers, which is a wiring mistake someone made.
		s.warnf("post message to conversation %s: no model client is configured, so nothing can answer", id)
		s.replyError(w, http.StatusInternalServerError, "post message: this server has no model configured")
		return
	}

	// The turn this handler is about to run is marked for its whole length — read,
	// call, appends and all — so a delete that arrives meanwhile is refused (see
	// handleDelete) rather than removing the conversation under an answer in flight,
	// and so a post reaching a conversation already held for deletion is refused here
	// before it has written anything. This covers the streamed path too, which
	// streamTurn runs inside this frame.
	if !s.holds.beginTurn(id) {
		s.replyError(w, http.StatusConflict,
			"post message to conversation "+id+": this conversation is being deleted")
		return
	}
	defer s.holds.endTurn(id)

	meta, err := s.Store.GetMeta(id)
	if err != nil {
		s.replyStoreError(w, "post message to conversation", id, err)
		return
	}

	// The zone the page reported is recorded before the turn runs, so a
	// reminder set by this very message resolves against the clock the person
	// was holding while they typed — not against the zone some earlier message
	// left behind. A zone that cannot be loaded is refused with a log line
	// and the old record stands: the field is the browser's claim about its
	// clock, and a claim the tz database does not know is worth one line and
	// no more.
	if z := strings.TrimSpace(body.Timezone); z != "" && z != meta.DeviceZone {
		// Storing a name the scheduler cannot resolve would put a zone on the
		// meta that every later reminder has to explain away, so the gate is
		// the scheduler's own rule — "Local" and unloadable names included
		// in the no.
		if !timers.ZoneIsLoadable(z) {
			s.warnf("post message to conversation %s: the reported zone %q is not a zone this server can load; %q stands",
				id, z, meta.DeviceZone)
		} else if err := s.Store.UpdateMeta(id, func(m *store.Meta) error {
			m.DeviceZone = z
			return nil
		}); err != nil {
			// The turn answers anyway: a reminder this turn reads the zone
			// meta still holds, and the next message gets another chance to
			// record the one the browser is on now.
			s.warnf("post message to conversation %s: could not record the device zone %q: %v", id, z, err)
		} else {
			meta.DeviceZone = z
		}
	}

	entries, err := s.Store.Read(id)
	if err != nil {
		s.replyStoreError(w, "post message to conversation", id, err)
		return
	}

	messages, err := transcript.Project(entries)
	if err != nil {
		// A log the projection refuses is damage on disk, and it fails every model
		// call for this conversation until it is repaired. The reason names entry ids
		// and seqs, so it is a log line and not a page.
		s.warnf("project conversation %s: %v", id, err)
		s.replyError(w, http.StatusInternalServerError, "post message to conversation "+id+": its history cannot be read as a transcript")
		return
	}
	// This message is part of the transcript being answered and is not in the log
	// yet: see the note on the order above.
	messages = append(messages, transcript.Message{Role: store.RoleUser, Content: content})

	// The catalog check a turn's start makes when ticket tools are wired, and
	// a timestamp subtraction when they are not: a command this turn goes on
	// to call is then checked against project and agent names read minutes
	// ago, not against the ones read at process start (see TicketRunner).
	s.refreshTickets(r.Context())

	if body.Stream {
		// The same call and the same turn, answered through an ndjson body that
		// commits at the first delta and terminates once; the doc comment on
		// streamTurn owns when each entry lands and what a half stream leaves.
		s.streamTurn(w, r, author, id, meta, messages, content)
		return
	}

	// The conversation this turn belongs to, which the rest of the handler writes to.
	// It is the one the request named, and one path below is the exception: a call the
	// model refused for want of context is answered by carrying the conversation on and
	// asking again, and the turn that comes back then lives in the new conversation.
	conversation := id

	// The conversation this turn compacted into, which the response reports. The overflow
	// path below fills it in as it moves the turn; the trigger at the end fills it in for a
	// turn that answered and left the conversation too long.
	compactedInto := ""

	reply, err := s.Model.Complete(r.Context(), model.Request{
		// A conversation that names a model is called with it, so the router's
		// n_ctx for that model and not the default one is what the call is
		// budgeted against; empty hands the choice to the configured default.
		Model:        meta.Model,
		Conversation: conversation,
		Messages:     messages,
	})
	if err != nil && errors.Is(err, model.ErrContextOverflow) {
		// The one failure this handler can answer with work of its own. The transcript
		// did not fit; a handoff is what fits, so the conversation is compacted once and
		// the call made again once, against the new conversation — whose whole history is
		// the handoff, plus this message, which is all of the old transcript the retry
		// needs beyond it. Nothing has been appended yet, so a turn that ends up in the
		// new conversation leaves the old one exactly as it was.
		//
		// Once, and only once: a conversation that overflows on a handoff cannot be fixed
		// by a second handoff of the same handoff, and a retry that retries turns one
		// refused request into a loop against the router.
		if retried, next, retriedMessages, ok := s.compactAndRetry(r.Context(), conversation, meta.Model, content); ok {
			conversation, reply, err = next, retried, nil
			// The messages advance with the conversation: the reply now in hand
			// was asked out of the handoff, and a timer round continuing it must
			// continue from that transcript, not from the pre-compaction copy
			// this handler still holds — the one the router refused for length.
			messages = retriedMessages
			compactedInto = next
		}
	}
	if err != nil {
		s.replyUpstream(w, conversation, err)
		return
	}

	// A reply that called the timer tools is a turn not yet finished: the
	// calls are run, the results go back, and the answer that ends the turn is
	// whatever comes back after. This happens before either entry lands; the
	// entries the successful calls produced are buffered (tl) and land right
	// after the person's message, so the log reads person, timer events,
	// answer — the exchange is in the log now, and closed there the way a
	// answered offer is (see internal/server/timers.go for the rules, and for
	// the failure half: a turn that dies after arming a timer leaves that
	// timer pending, unheard-of by the log, because a buffer nobody flushes
	// goes where the errored turn goes).
	tl := &timerRounds{}
	// No live connection to tell, so no onAsk: the ask this turn may record
	// still lands in the meta, still gets its bell, and the page's post-turn
	// read finds it.
	reply, err = s.resolveToolCalls(r.Context(), conversation, meta.DeviceZone, tl, messages, reply,
		func(ctx context.Context, msgs []transcript.Message) (*model.Reply, error) {
			return s.Model.Complete(ctx, model.Request{Model: meta.Model, Conversation: conversation, Messages: msgs})
		}, nil)
	if err != nil {
		s.replyUpstream(w, conversation, err)
		return
	}

	if _, err := s.Store.Append(conversation, store.Entry{
		Role:    store.RoleUser,
		Author:  author,
		Content: content,
	}); err != nil {
		s.replyStoreError(w, "post message to conversation", conversation, err)
		return
	}
	if err := tl.flush(s.Store, conversation); err != nil {
		s.replyStoreError(w, "store the timer events of conversation", conversation, err)
		return
	}

	turn, isOffer, err := s.appendTurn(conversation, reply)
	if err != nil {
		s.replyStoreError(w, "store the reply in conversation", conversation, err)
		return
	}

	// The count the router reported goes on the meta, and so does any offer the
	// turn left live — noteTurn, shared with the streamed path so the two
	// cannot record the same turn two different ways. It is written to the
	// conversation the turn landed in, which is the one the request named except
	// after an overflow, where the retry answered out of the new one.
	s.noteTurn(conversation, reply, turn, isOffer)

	// The turn is stored and the caller has their answer in hand, so this is where a
	// conversation that has filled its working window is carried on to a new one —
	// after the reply, never instead of it: a compaction that failed leaves a turn that
	// happened, and the person reading this response has what they asked for either way.
	//
	// Measured against the window of the model this turn used, because that is the
	// model the next call in this conversation will use. The count compared is the one
	// the router reported for the call that just landed, which is the only measurement of
	// this conversation's length that anybody has.
	switch {
	case compactedInto != "":
		// The turn already moved. Measuring the retry again against a conversation that opens
		// with one handoff would be a check of a number that means nothing yet, and a second
		// cut-over of the same turn is not a thing a turn needs.
	case s.Compact == nil:
		// No compaction wired, so the conversation keeps growing — and noteTurn has
		// already said so, one line naming the number and the window it passed, which
		// is what the waited and streamed paths share.
	case s.Compact.Due(reply.Budget, reply.PromptTokens):
		compactedInto = s.compactConversation(r.Context(), conversation, compact.ReasonWindow)
	}

	out := messageReply{
		LastPromptTokens: reply.PromptTokens,
		Conversation:     conversation,
		CompactedInto:    compactedInto,
	}
	if isOffer {
		out.Offer = &turn
	} else {
		out.Entry = &turn
	}
	s.replyJSON(w, http.StatusCreated, out)
}

// messageReply is what a posted message answers with: the entry this turn added,
// and what the call measured. Exactly one of Entry and Offer is set — a turn is
// either the assistant saying something or an offer waiting to be answered — and
// LastPromptTokens is always there, including when it is 0, because a router that
// reported no usage is a fact worth seeing rather than one to omit.
//
// The person's own entry is not in it. The turn it answers is what is new; the
// message they sent is in GET /v1/conversations/{id} like everything else.
type messageReply struct {
	Entry *store.Entry `json:"entry,omitempty"`
	Offer *store.Entry `json:"offer,omitempty"`

	// LastPromptTokens mirrors the same value on the conversation's meta: what
	// usage.prompt_tokens said about the call that just answered.
	LastPromptTokens int `json:"last_prompt_tokens"`

	// Conversation is the conversation the entry above was stored in. It is the one the
	// request posted to, except when the model refused the first call for want of
	// context: that turn answered out of the new conversation the overflow was compacted
	// into, and the id is the only place a caller can learn that the entry it is holding
	// is not in the conversation it asked about.
	Conversation string `json:"conversation"`

	// CompactedInto is the conversation created to carry this one on after the turn that
	// is being answered here — a conversation that filled its working window, which is
	// where the next message belongs. It is absent whenever nothing was created, and it
	// is a report rather than a redirect: nothing in this response makes the next post go
	// anywhere it was not already going, and until the repoint ticket the source of a
	// compacted conversation keeps appending to the old one.
	CompactedInto string `json:"compacted_into,omitempty"`
}

// appendTurn stores what the model said and says which kind of entry it was.
//
// A call that ended in a tool call naming ask_user, whose arguments say a
// question and at least one labelled button, becomes a choice entry authored app:
// the offer. Its id is minted here (the id an answer carries back, the deliveries
// key, and the name Project gives the round-trip) and so is one id per option,
// because the model names buttons and does not number them.
//
// Reply is set, and the model has no say in it: an answer to a question the
// application's own tool asked goes back to the model, which is the difference
// between this offer and a source's, where whether an answer starts a turn is the
// source's to have asked for. It is stored on the entry rather than passed in the
// schema for exactly that reason.
//
// Everything else — a call whose arguments are unusable, a call with no labelled
// option, a call naming a function this application never offered — becomes an
// ordinary assistant entry holding what the model said raw, with the refusal
// logged against the conversation id. That entry is a turn that happened: the
// model spoke, the person saw it, and dropping it from the log would leave a hole
// where its own next reply is answering something nobody said.
func (s *Server) appendTurn(id string, reply *model.Reply) (store.Entry, bool, error) {
	if reply.FinishReason != model.FinishReasonToolCalls {
		e, err := s.appendAssistant(id, reply.Content)
		return e, false, err
	}

	call, ok := model.AskUserCall(reply.ToolCalls)
	if !ok {
		if names := s.recognizedCallNames(reply.ToolCalls); len(names) > 0 {
			// The calls are offered and were recognised; reaching here means
			// resolveToolCalls did not run them — its round limit ran out, an
			// offer stood beside them, or the wiring for that kind is not in.
			// Either way this is not the mistake below, and a log line calling
			// set_timer "not a tool this application offers" after the
			// application offered it would send a reader hunting a config that
			// is not wrong. Timer names count as recognised whether or not a
			// scheduler is wired — the application offers them either way —
			// while a ticket command is only recognised where an endpoint
			// listed it: an unwired server never offered one, and a name from
			// somewhere else is exactly the mistake below.
			s.warnf("conversation %s: the model's call to %s was not run; storing what it said as text",
				id, strings.Join(names, ", "))
		} else {
			s.warnf("conversation %s: the model called %s, which is not a tool this application offers; "+
				"storing what it said as text", id, calledNames(reply.ToolCalls))
		}
		e, err := s.appendAssistant(id, rawOf(reply, reply.ToolCalls))
		return e, false, err
	}

	opts, err := model.ParseAskUser(call)
	if err != nil {
		s.warnf("conversation %s: ask_user refused: %v; storing what the model said as text", id, err)
		e, err := s.appendAssistant(id, rawOf(reply, reply.ToolCalls))
		return e, false, err
	}

	e, err := s.Store.Append(id, store.Entry{
		Role:    store.RoleChoice,
		Author:  store.AuthorApp,
		OfferID: store.NewID(),
		Prompt:  opts.Prompt,
		Options: offerOptions(opts.Options),
		Reply:   true,
	})
	if err == nil {
		// The offer is on disk, so the phone may hear about it now: a
		// handoff to the push channel, which returns immediately and delivers
		// on its own goroutine — this call answers as fast with a notifier as
		// without one. It fires here rather than at each caller so the
		// waited turn, the streamed turn and the event-triggered turn all
		// announce a new question the same way and exactly once, and it names
		// the conversation rather than this offer because what the phone gets
		// is the conversation's count, read back from the log on the way out.
		s.notifyQuestions(id)
	}
	return e, true, err
}

// appendAssistant stores one assistant turn of text.
func (s *Server) appendAssistant(id, content string) (store.Entry, error) {
	return s.Store.Append(id, store.Entry{
		Role:    store.RoleAssistant,
		Author:  store.AuthorApp,
		Content: content,
	})
}

// rawOf is the text of a tool call that is not being made into an offer: what the
// model said, unedited. Its content when it said any — a call can arrive with
// text beside it, and that text is the turn — and the raw arguments of the call
// when it said nothing but that, because an entry holding neither is an entry that
// records no turn at all, and the arguments are the only words the model spoke.
func rawOf(reply *model.Reply, calls []transcript.ToolCall) string {
	if strings.TrimSpace(reply.Content) != "" {
		return reply.Content
	}
	if len(calls) > 0 {
		return calls[0].Function.Arguments
	}
	return reply.Content
}

// calledNames lists what a reply called, for the log line about a call this
// application cannot act on.
func calledNames(calls []transcript.ToolCall) string {
	names := make([]string, 0, len(calls))
	for _, c := range calls {
		names = append(names, c.Function.Name)
	}
	if len(names) == 0 {
		return "nothing"
	}
	return strings.Join(names, ", ")
}

// offerOptions gives each option an id. store.NewID is the same generator that
// made the offer id, so an option id is the shape an entry id is: an answer
// carries it back in option_id and nobody has to know which kind it is.
func offerOptions(opts []model.AskOption) []store.Option {
	out := make([]store.Option, 0, len(opts))
	for _, o := range opts {
		out = append(out, store.Option{ID: store.NewID(), Name: o.Name, Detail: o.Detail})
	}
	return out
}

// replyUpstream answers a model call that did not produce a completion: a
// refusal, a timeout, a router that is not there, a model the router cannot give a
// length for.
//
// It is a 502 because the failure belongs to the router and not to this server or
// to the person: 400 would blame them for a prompt the router did not like, and
// 500 would say this server is broken when it answered exactly as well as it
// could. The body names the conversation, because that is what a person can act
// on and report, and carries the router's own words as detail — "the router said
// no" tells nobody whether to retry, shorten the message, or fix a model name.
//
// Nothing was appended: see the order in handlePostMessage. The failure goes to
// the log in full, since the detail may quote a path and the caller's context may
// be the reason.
func (s *Server) replyUpstream(w http.ResponseWriter, id string, err error) {
	s.warnf("model call for conversation %s: %v", id, err)
	s.replyJSON(w, http.StatusBadGateway, upstreamErrorBody(id, err))
}

// upstreamErrorBody is the body of a failed model call — the one shape both
// answers share: replyUpstream writes it with a 502 status, and streamTurn
// writes it as the terminal line of a stream that died mid-flight. Building it
// in one place is what keeps the streamed failure telling the client exactly
// what the waited one would have, overflow mark and the router's own words
// included.
func upstreamErrorBody(id string, err error) errorBody {
	subject := "model call for conversation " + id

	detail := err.Error()
	var ue *model.UpstreamError
	if errors.As(err, &ue) && ue.Detail != "" {
		detail = ue.Detail
	}

	if errors.Is(err, model.ErrContextOverflow) {
		// The one refusal that says what to do about it, which is why it is marked:
		// a conversation over its length needs shortening, and every other failure
		// needs waiting or fixing. Ticket conversation-compaction-e421c72c is what
		// reads the mark and acts; here it is the difference between an error page
		// and an error page with a future.
		return errorBody{
			Error:    subject + ": the conversation is longer than the model can hold",
			Detail:   detail,
			Overflow: true,
		}
	}
	return errorBody{
		Error:  subject + ": the router could not answer",
		Detail: detail,
	}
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

// replyError is the only writer of a plain error body, which is what keeps the
// shape from drifting between handlers: whatever went wrong, a client parses
// {"error": "..."} and reads one sentence. Only a model failure adds the two
// fields below, and only replyUpstream writes those.
func (s *Server) replyError(w http.ResponseWriter, status int, msg string) {
	s.replyJSON(w, status, errorBody{Error: msg})
}

// errorBody is every error response, and the only thing an error handler can
// write. Error is always there; the other two are a failed model call's, and are
// absent from every rejection this API makes on its own.
type errorBody struct {
	Error string `json:"error"`

	// Detail is what the router said, passed through. See replyUpstream.
	Detail string `json:"detail,omitempty"`

	// Overflow marks the refusal as a context-length one, which is the difference
	// a front end can branch on: offer to shorten, rather than to retry.
	Overflow bool `json:"context_overflow,omitempty"`
}
