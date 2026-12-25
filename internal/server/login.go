// The login: the form, the password check, the session cookie, and the two
// guards around the person's surface.
//
// One user, one password, several devices. The password arrives from the
// config as a bcrypt hash — this package never sees clear text in the
// configuration and never stores one — and POST /login is the only place that
// reads a typed password at all. A wrong one answers 403 after bcrypt's own
// constant-time comparison and creates nothing; five wrong ones in a minute
// from one address and the address gets a plain 429 before any hashing runs.
// There is nothing to enumerate: one user exists or login is off, and both
// failures a stranger can produce say the same single sentence.
//
// A right password mints a session (internal/auth): the id goes into the
// orcman_session cookie — HttpOnly, SameSite=Strict, Path=/ — and only its
// SHA-256 hash into data_dir/sessions.json, where it waits out a restart.
// `Secure` rides along when the request arrived over TLS, or when
// server.trust_proxy_headers is on and the proxy said `https` in
// X-Forwarded-Proto or Forwarded. With trust off those headers are not read at
// all, so a client cannot claim https to a plain-http listener and be handed a
// cookie it would only send to a real one, nor talk this server out of its own
// scheme — which is what /health reports, alongside whether trust is on, so a
// misconfigured start shows in one curl.
//
// The two guards the person's /v1 calls carry: the session check (a 401 in the
// JSON shape every other /v1 error already uses), and `X-Requested-With:
// fetch` on every state-changing one — a value no HTML form can set as a CORS
// safelist header, so a cross-site page cannot answer an offer. SameSite=Strict
// already stops the browser from sending the cookie there; the header check
// does not rely on that, because "the browser obeyed SameSite" is a fact about
// the browser, and a guard that fails closed is cheaper than a promise.

package server

import (
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"strings"
	"time"

	"orc.man/internal/auth"
)

const (
	// LoginPage is where the form is served and where an unauthenticated
	// visitor is sent. LogoutPage is where a browser posts to leave.
	LoginPage  = "/login"
	LogoutPage = "/logout"

	// loginFormName is the login page's file inside the embed. It is a plain
	// file like the rest of web/ — the handler serves those bytes, so there is
	// no place a form gets stitched together with Sprintf and a password.
	loginFormName = "login.html"

	// maxLoginBodyBytes caps POST /login's body: one password field (bcrypt
	// itself refuses anything past 72 bytes) plus the envelope of a form, so a
	// body past this cannot be a login whoever sent it.
	maxLoginBodyBytes = 8 << 10
)

// loginEnabled reports whether this server has a login at all: a password hash
// to check against and a session table to hand out entries from. The pair is
// wired together by serve (or by a test) or not at all; half of it is treated
// as none, because a password nobody can pass and a table nothing writes are
// both the same locked door with a different reason.
func (s *Server) loginEnabled() bool {
	return s.PasswordHash != "" && s.Sessions != nil
}

// guard wraps one of the person's routes: `X-Requested-With: fetch` first on
// anything state-changing — before the session is even looked at, because the
// header check is a string compare and the session check is a file read — and
// then the session check, only where a login is configured. Without one the
// surface behaves as it did before this ticket: whoever can reach the listener
// is the one user, and serve is the place that decides whether reaching this
// line without a password is allowed at all.
func (s *Server) guard(next http.HandlerFunc, stateChanging bool) http.HandlerFunc {
	if s.loginEnabled() {
		next = s.requireUser(next)
	}
	if stateChanging {
		next = s.requireFetch(next)
	}
	return next
}

// requireUser answers a request with no live session with the API's own 401
// shape: like the source surface's 401, it never distinguishes a missing
// cookie from an expired one from a forged one.
func (s *Server) requireUser(next http.HandlerFunc) http.HandlerFunc {
	gate := auth.RequireUser(s.Sessions, func(w http.ResponseWriter, _ *http.Request) {
		s.replyError(w, http.StatusUnauthorized, "unauthorized: a login session is required")
	})
	return gate(next).ServeHTTP
}

// requireLoginRedirect is what the site's copy of the session check answers
// with: the browser is looking at a page, so send it to the form rather than
// hand it JSON it will not render.
func requireLoginRedirect(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, LoginPage, http.StatusFound)
}

// requireFetch demands the header web/app.js puts on every state-changing
// call. Its absence is 403 rather than 401: the session (if any) is fine, and
// what is refused is the request's shape — a form, or any client that never
// read this far into the API.
func (s *Server) requireFetch(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Requested-With") != "fetch" {
			s.replyError(w, http.StatusForbidden,
				"state-changing calls to this API require the header X-Requested-With: fetch")
			return
		}
		next(w, r)
	}
}

// handleLoginPage serves the form from the embed, the same way the manifest is
// served: bytes the build packed, read through io/fs, answered by hand for the
// content type. No values in, no values out — the page is the same for everyone,
// logged in or not, and holding no session, it must stay reachable without one.
func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	body, err := fs.ReadFile(s.siteFS(), loginFormName)
	if err != nil {
		// A web/ directory without login.html is a build that left it out, not
		// a request; the same 404 as any other name the embed does not carry.
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(body); err != nil {
		s.warnf("write the login page: %v", err)
	}
}

// handleLogin checks one password and, for the right one, hands the browser a
// session and sends it to the app.
//
// The throttle runs first: a blocked address costs no bcrypt, no session file,
// and one plain 429 — plain text, because /login is the browser half of the
// surface and not the JSON API, and the throttle's answer is not an API shape
// a front end branches on. Then bcrypt, always against the configured hash,
// whether a "user" conceptually matched or not: there is one user or login is
// off, and the one sentence this answers with says nothing either way.
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	addr := s.clientAddr(r)
	if s.loginLimit.Blocked(addr) {
		tooManyLogins(w)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxLoginBodyBytes)
	if err := r.ParseForm(); err != nil {
		s.replyError(w, http.StatusBadRequest, "login: the body is not the form this page posts")
		return
	}

	if !auth.Verify(s.PasswordHash, r.FormValue("password")) {
		s.loginLimit.Fail(addr)
		s.replyError(w, http.StatusForbidden, "login failed: incorrect password")
		return
	}

	id, err := s.Sessions.Create()
	if err != nil {
		// The password was right and the session file is the server's problem,
		// not the person's; the words say no more than that and the file is in
		// the log.
		s.warnf("login: %v", err)
		s.replyError(w, http.StatusInternalServerError, "login: this server could not record the session")
		return
	}
	s.loginLimit.Succeeded(addr)

	// The cookie's Secure flag answers "how did this request arrive", which is
	// s.requestScheme's question — TLS, or proxy trust plus a proxy that said
	// https. With trust off the forwarded headers are not read, so a plain-http
	// request cannot borrow an https it never arrived on.
	http.SetCookie(w, s.sessionCookie(id, RequestScheme(r, s.TrustProxyHeaders) == "https"))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// handleLogout drops the calling browser's session and clears its cookie. The
// cookie is what names the session to drop, so no session check gates this:
// without one there is nothing to drop, and refusing the request would tell an
// expired browser its own expiry is news it wanted. Other devices keep their
// entries — one user, several browsers, and a logout that signed the others
// out would be a denial of service with a password.
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(auth.CookieName); err == nil {
		s.Sessions.Drop(c.Value)
	}
	// The clear has to wear the same name, path and flags to replace the live
	// cookie; only MaxAge says "gone" this time.
	cleared := s.sessionCookie("", RequestScheme(r, s.TrustProxyHeaders) == "https")
	cleared.MaxAge = -1
	http.SetCookie(w, cleared)
	http.Redirect(w, r, LoginPage, http.StatusSeeOther)
}

// sessionCookie is the one place the cookie's shape is written: HttpOnly so the
// page's scripts never see it, Path=/ so every surface this server has gets it,
// SameSite=Strict so a cross-site request never carries it at all, and MaxAge
// matching the session's own expiry so the browser and the table agree on when
// it is over. Secure is the caller's, because it is a fact about the request.
func (s *Server) sessionCookie(id string, secure bool) *http.Cookie {
	return &http.Cookie{
		Name:     auth.CookieName,
		Value:    id,
		Path:     "/",
		MaxAge:   int(s.Sessions.ExpiryDuration() / time.Second),
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
	}
}

// tooManyLogins is the throttle's answer: one plain 429. Not the JSON shape —
// this is the browser half of the surface, and the throttle counts attempts,
// successful or not, so a caller inside the window learns one fact and nothing
// about what the window counts.
func tooManyLogins(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusTooManyRequests)
	fmt.Fprintln(w, "too many failed login attempts from this address; try again later")
}

// RequestScheme reports the scheme r arrived on: https when the listener spoke
// TLS to it, or when proxy headers are trusted and the proxy said the request
// came to it over https. With trust off, X-Forwarded-Proto and Forwarded are
// not read at all — a client that puts either on a plain-http request is
// describing a scheme this server never saw, and gets its own answer.
//
// Exported for main.go's /health, which reports the scheme of every request it
// answers: `curl http://host/health` then says, in one line and before any
// hostname points at the box, whether the server thinks it is serving http and
// whether it is listening to proxies at all.
func RequestScheme(r *http.Request, trustProxyHeaders bool) string {
	if r.TLS != nil {
		return "https"
	}
	if trustProxyHeaders && proxyProto(r) == "https" {
		return "https"
	}
	return "http"
}

// requestScheme is RequestScheme with this server's trust setting.
func (s *Server) requestScheme(r *http.Request) string {
	return RequestScheme(r, s.TrustProxyHeaders)
}

// proxyProto asks the two headers a reverse proxy may have said the scheme in,
// and only ever called with trust already on. X-Forwarded-Proto is the de
// facto one and is read first; Forwarded is RFC 7239's, where the scheme rides
// as the `proto` parameter of the first element. Both may hold a list — only
// the first element is the hop that faced the client's scheme, and anything a
// client appended behind a comma is not this server's to believe.
func proxyProto(r *http.Request) string {
	if p := firstForwardedValue(r.Header.Get("X-Forwarded-Proto")); p != "" {
		return p
	}
	for _, param := range strings.Split(firstForwardedValue(r.Header.Get("Forwarded")), ";") {
		k, v, ok := strings.Cut(param, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "proto") {
			continue
		}
		return strings.ToLower(strings.Trim(strings.TrimSpace(v), `"`))
	}
	return ""
}

// clientAddr is the address the login throttle counts. Behind a trusted proxy
// RemoteAddr is the proxy and every browser in the world shares it, so the
// first element of X-Forwarded-For (or Forwarded's first `for`) is the address
// the throttle has to key on; untrusted, RemoteAddr is the only address worth
// counting and forged forwarded headers change nothing.
//
// Best-effort normalising, not a resolver: quotes off, port off, brackets off.
// An address spelled two ways still lands on one throttle entry; "unknown",
// which RFC 7239 allows, steps aside to RemoteAddr rather than merging every
// such client into one.
func (s *Server) clientAddr(r *http.Request) string {
	if s.TrustProxyHeaders {
		if addr := forwardedClientAddr(r); addr != "" {
			return addr
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return strings.TrimSpace(r.RemoteAddr)
	}
	return host
}

// forwardedClientAddr reads the client address off the two forwarded headers,
// in the same first-element-only spirit as proxyProto, and normalises the one
// it reads: an address whose port a proxy spelled out — RFC 7239's own example
// is `For="[2001:db8:cafe::1]:4711"` — has to land on the same throttle entry
// as the bare address, or every ephemeral port is its own attempt counter.
func forwardedClientAddr(r *http.Request) string {
	if v := firstForwardedValue(r.Header.Get("X-Forwarded-For")); v != "" {
		return normalizeForwardedAddr(v)
	}
	for _, param := range strings.Split(firstForwardedValue(r.Header.Get("Forwarded")), ";") {
		k, v, ok := strings.Cut(param, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "for") {
			continue
		}
		return normalizeForwardedAddr(v)
	}
	return ""
}

// firstForwardedValue takes the first comma-separated element of a forwarded
// header: lower case, whitespace and surrounding quotes gone. "unknown" — the
// spelling RFC 7239 allows for a lost address — is answered as absent, so the
// caller falls back rather than throttling every such client together. This
// is the element, not yet an address: address values go one step further,
// through normalizeForwardedAddr.
func firstForwardedValue(header string) string {
	if header == "" {
		return ""
	}
	v := strings.Trim(strings.ToLower(strings.TrimSpace(strings.Split(header, ",")[0])), `"`)
	if v == "" || v == "unknown" {
		return ""
	}
	return v
}

// normalizeForwardedAddr turns one address value out of a forwarded header
// into the throttle's key: quotes gone, and the port dropped where one is
// present. net.SplitHostPort understands the bracketed `[v6]:port` form only
// with its brackets still on, so the split runs first and what is left of the
// brackets comes off after; unbracketing first leaves the closing `]` in the
// middle, which SplitHostPort refuses, and the ephemeral port survives into
// the key — the five-fails-a-minute limit then counts per port, not per
// client. "unknown" is absent, as in firstForwardedValue, so the caller falls
// back to RemoteAddr rather than merging every such client into one entry.
func normalizeForwardedAddr(v string) string {
	v = strings.ToLower(strings.Trim(strings.TrimSpace(v), `"`))
	if v == "" || v == "unknown" {
		return ""
	}
	if host, _, err := net.SplitHostPort(v); err == nil {
		v = host
	}
	return strings.TrimSuffix(strings.TrimPrefix(v, "["), "]")
}
