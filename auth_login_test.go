// The login end to end: the form, the password check, the cookie, the
// session-backed surface, the throttle, and the start-up refusals that keep a
// reachable server from ever running without a password.
//
// These run against the real newMux — the one serve builds — over throwaway
// data dirs, with the model left pointed at its default (nothing here asks it
// a question). The auth package's own pieces are tested in internal/auth;
// this file is about the wiring: what a browser sees and what the file on
// disk ends up holding.

package main

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"orc.man/internal/auth"
	"orc.man/internal/authz"
	"orc.man/internal/compact"
	"orc.man/internal/config"
	"orc.man/internal/push"
	"orc.man/internal/server"
)

// testPassword is the one password these tests log in with; the hash is made
// at MinCost so a throttle test runs fifty bcrypt rounds in milliseconds
// rather than minutes — the cost is what the person's config picks, and
// ValidHash accepts either.
const testPassword = "open the sily dome"

func testHash(t *testing.T) string {
	t.Helper()
	h, err := bcrypt.GenerateFromPassword([]byte(testPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("hash the test password: %v", err)
	}
	return string(h)
}

// loginMux is serve's wiring with a login: the mux newMux builds over a data
// dir, with the password hash and the proxy-trust flag as given. The second
// return is the tokens table of the same dir, for the test that logs in as a
// source rather than a person.
func loginMux(t *testing.T, dir, hash string, trust bool) (http.Handler, *authz.Tokens) {
	t.Helper()
	cfg := config.Default()
	cfg.Server.TrustProxyHeaders = trust
	mc, err := modelClient(cfg)
	if err != nil {
		t.Fatalf("modelClient: %v", err)
	}
	strategy, err := compact.NewStrategy(cfg.Compaction.Method, mc)
	if err != nil {
		t.Fatalf("compaction strategy: %v", err)
	}
	tokens := authz.NewTokens(dir)
	// The VAPID pair loads the way serve loads it — into the data dir on
	// first start — so the push endpoints answer with the same wiring a
	// running server has, keys and all.
	pushKeys, err := push.LoadOrCreateKeys(cfg.Push.VapidKeyFile, dir)
	if err != nil {
		t.Fatalf("LoadOrCreateKeys: %v", err)
	}
	h, _, _, _, _ := newMux(cfg, dir, mc, tokens, strategy, hash, pushKeys, nil)
	return server.RejectDotSegments(h), tokens
}

// loginForm is the form body the page posts: url.Values encoding, because the
// password is a sentence with spaces in it and a raw string would not arrive
// as one password.
func loginForm(password string) string {
	return url.Values{"password": {password}}.Encode()
}

// postLogin posts a login form from one address and returns the recorded
// reply. The address matters: the throttle keys on it, so every login in
// these tests names its own rather than sharing httptest's default.
func postLogin(h http.Handler, password, remote string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(loginForm(password)))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = remote
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// getAs sends a GET carrying, or not carrying, a session cookie.
func getAs(h http.Handler, path, session string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if session != "" {
		req.AddCookie(&http.Cookie{Name: auth.CookieName, Value: session})
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// mustLogin logs in from remote and returns the session cookie's value.
func mustLogin(t *testing.T, h http.Handler, remote string) string {
	t.Helper()
	rec := postLogin(h, testPassword, remote)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("login from %s = %d %s, want 303", remote, rec.Code, rec.Body)
	}
	id := sessionCookie(t, rec)
	return id
}

// sessionCookie pulls orcman_session out of a recorder's Set-Cookie headers,
// failing the test when the response carried none.
func sessionCookie(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	res := rec.Result()
	for _, c := range res.Cookies() {
		if c.Name == auth.CookieName {
			return c.Value
		}
	}
	t.Fatalf("no %s cookie in Set-Cookie %v", auth.CookieName, res.Header.Values("Set-Cookie"))
	return ""
}

// rawSetCookie returns the whole Set-Cookie line for the session cookie,
// because the attributes a browser obeys live in the raw text, and a test of
// "the cookie is HttpOnly" reads better off the line than off a parsed
// struct's bool.
func rawSetCookie(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	for _, line := range rec.Result().Header.Values("Set-Cookie") {
		if strings.HasPrefix(line, auth.CookieName+"=") {
			return line
		}
	}
	t.Fatalf("no %s Set-Cookie header: %v", auth.CookieName, rec.Result().Header.Values("Set-Cookie"))
	return ""
}

// The form is a plain page: reachable with no session, no values in it, the
// same bytes the build embedded.
func TestLoginPageServesTheForm(t *testing.T) {
	h, _ := loginMux(t, t.TempDir(), testHash(t), false)

	rec := getAs(h, "/login", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /login = %d, want 200 without a session", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`<form method="post" action="/login">`,
		`name="password"`,
		`type="password"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the served form does not contain %s", want)
		}
	}
}

// A right password: the session cookie with every attribute the ticket names,
// and the browser on its way to the app.
func TestLoginIssuesTheSessionCookie(t *testing.T) {
	dir := t.TempDir()
	h, _ := loginMux(t, dir, testHash(t), false)

	rec := postLogin(h, testPassword, "198.51.100.9:4001")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("login = %d %s, want 303", rec.Code, rec.Body)
	}
	if loc := rec.Header().Get("Location"); loc != "/" {
		t.Errorf("Location = %q, want /", loc)
	}

	line := rawSetCookie(t, rec)
	for _, want := range []string{"HttpOnly", "SameSite=Strict", "Path=/"} {
		if !strings.Contains(line, want) {
			t.Errorf("Set-Cookie %q lacks %s", line, want)
		}
	}
	if strings.Contains(line, "Secure") {
		t.Errorf("a plain-http login set Secure: %q", line)
	}
	// The browser's copy expires when the table's entry does: thirty days.
	// (Go's cookie writer spells the attribute Max-Age, and Max-Age — not
	// Expires — is what a browser counts.)
	if want := fmt.Sprintf("Max-Age=%d", int(auth.DefaultExpiry/time.Second)); !strings.Contains(line, want) {
		t.Errorf("Set-Cookie %q lacks %s", line, want)
	}

	// And the cookie works: the person's surface answers it.
	if got := getAs(h, "/v1/conversations", sessionCookie(t, rec), nil); got.Code != http.StatusOK {
		t.Errorf("GET /v1/conversations with the fresh session = %d %s, want 200", got.Code, got.Body)
	}
}

// A wrong password: 403 in the API's JSON shape, no cookie, no session on
// disk — and nothing that says whether a user exists, because there is one
// user and the answer for "wrong password" is the same however wrong it was.
func TestLoginWrongPassword(t *testing.T) {
	dir := t.TempDir()
	h, _ := loginMux(t, dir, testHash(t), false)

	rec := postLogin(h, "wrong+password", "203.0.113.11:1")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("wrong password = %d %s, want 403", rec.Code, rec.Body)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("403 body %s is not the JSON error shape: %v", rec.Body, err)
	}
	if len(body) != 1 || !strings.Contains(fmt.Sprint(body["error"]), "incorrect password") {
		t.Errorf("403 body %v wants one error key naming an incorrect password", body)
	}
	if strings.Contains(rec.Body.String(), "wrong password") {
		t.Error("the refused login echoed the submitted password back")
	}
	for _, line := range rec.Result().Header.Values("Set-Cookie") {
		if strings.HasPrefix(line, auth.CookieName+"=") {
			t.Errorf("a failed login set a session cookie: %q", line)
		}
	}

	// A form that also carries a username gets the byte-identical refusal:
	// there is one user, and the API neither confirms nor denies anything
	// else about identities.
	userForm := httptest.NewRequest(http.MethodPost, "/login",
		strings.NewReader("user=admin&"+loginForm("wrong password")))
	userForm.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	userForm.RemoteAddr = "203.0.113.11:1"
	again := httptest.NewRecorder()
	h.ServeHTTP(again, userForm)
	if again.Code != http.StatusForbidden || again.Body.String() != rec.Body.String() {
		t.Errorf("a username in the form changed the refusal: %d %s vs %d %s",
			again.Code, again.Body, rec.Code, rec.Body)
	}

	// Nothing was recorded: no sessions.json at all.
	if _, err := os.Stat(filepath.Join(dir, "sessions.json")); err == nil {
		t.Error("a failed login wrote the session file")
	}
}

// Five failures an address a minute, then the plain 429 — before bcrypt runs,
// so the block is cheap, and it does not spare even the right password, so
// guessing can probe "is the throttling different for a right one" and learn
// nothing. Another address is untouched by it.
func TestLoginThrottle(t *testing.T) {
	h, _ := loginMux(t, t.TempDir(), testHash(t), false)
	const addr = "203.0.113.21:1"

	for i := range 5 {
		if rec := postLogin(h, "wrong", addr); rec.Code != http.StatusForbidden {
			t.Fatalf("failure %d = %d %s, want 403", i+1, rec.Code, rec.Body)
		}
	}

	blocked := postLogin(h, "wrong", addr)
	if blocked.Code != http.StatusTooManyRequests {
		t.Fatalf("sixth failure = %d %s, want 429", blocked.Code, blocked.Body)
	}
	if ct := blocked.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("the throttle answered %q, want plain text, not the JSON API shape", ct)
	}
	// Even the right password is 429 while the window holds: the throttle
	// answers before the password is looked at.
	if rec := postLogin(h, testPassword, addr); rec.Code != http.StatusTooManyRequests {
		t.Errorf("right password inside the blocked window = %d, want 429", rec.Code)
	}
	// Another address is not the throttled one.
	if rec := postLogin(h, testPassword, "203.0.113.22:1"); rec.Code != http.StatusSeeOther {
		t.Errorf("another address = %d %s, want the 303 of a login", rec.Code, rec.Body)
	}
}

// Behind a trusted proxy RemoteAddr is the proxy and every browser shares it,
// so the throttle keys on the forwarded address — and one client has to land
// on one entry however its proxy spelled the address. RFC 7239's own example
// writes a client as `For="[2001:db8:cafe::1]:4711"`, port and all, and
// proxies emit that form; if the port survives into the key, every ephemeral
// port is its own five-free-attempts bucket and the limit is a rumour for
// exactly the clients behind a proxy that the header exists to serve.
func TestLoginThrottleKeysOnTheClientNotThePort(t *testing.T) {
	h, _ := loginMux(t, t.TempDir(), testHash(t), true)
	const proxy = "10.0.0.1:443"

	login := func(headers map[string]string, password string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(loginForm(password)))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.RemoteAddr = proxy
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// One IPv6 client, one failure per spelling: bracketed with a port in
	// X-Forwarded-For and again at a different port, bare, and twice through
	// RFC 7239's Forwarded — quoted bracket-with-port alone, and with other
	// parameters riding along. Five failures, one client, five ephemeral
	// ports. (lower-case `for=` and capital `For=` both appear because
	// proxies disagree and the parameter name is case-insensitive.)
	spellings := []map[string]string{
		{"X-Forwarded-For": "[2001:db8:cafe::1]:11111"},
		{"X-Forwarded-For": "[2001:db8:cafe::1]:22222"},
		{"X-Forwarded-For": "2001:db8:cafe::1"},
		{"Forwarded": `For="[2001:db8:cafe::1]:33333"`},
		{"Forwarded": `for="[2001:db8:cafe::1]:44444";by="[2001:db8::2]";proto=https`},
	}
	for i, headers := range spellings {
		if rec := login(headers, "wrong"); rec.Code != http.StatusForbidden {
			t.Fatalf("failure %d (%v) = %d %s, want 403", i+1, headers, rec.Code, rec.Body)
		}
	}
	// The window holds five, this is the sixth, and it is 429 whichever port
	// this seventh spelling of the client arrived on — the bucket is the
	// address, not the address-and-port.
	if rec := login(map[string]string{"Forwarded": `for="[2001:db8:cafe::1]:55555"`}, "wrong"); rec.Code != http.StatusTooManyRequests {
		t.Errorf("sixth failure from one client across five spellings = %d %s, want 429", rec.Code, rec.Body)
	}
	// A different client behind the same proxy is not the throttled one: the
	// bucket cannot be the shared RemoteAddr either, or one noisy browser
	// locks out every browser behind the proxy.
	if rec := login(map[string]string{"X-Forwarded-For": "2001:db8:cafe::2"}, "wrong"); rec.Code != http.StatusForbidden {
		t.Errorf("another client behind the same proxy = %d %s, want 403", rec.Code, rec.Body)
	}
	if rec := login(map[string]string{"Forwarded": `for="[2001:db8:cafe::2]:60000"`}, testPassword); rec.Code != http.StatusSeeOther {
		t.Errorf("another client's right password = %d %s, want the 303 of a login", rec.Code, rec.Body)
	}
}

// Secure on the cookie answers "how did this request arrive": TLS, or proxy
// trust plus a proxy that said https. With trust off, the forwarded headers
// are not read, and nobody can borrow a scheme the listener never saw.
func TestSessionCookieSecureFollowsTheScheme(t *testing.T) {
	// plainLogin logs in over what is, from the server's side, a plain-http
	// connection, with whatever forwarded headers the deployment adds.
	plainLogin := func(h http.Handler, headers map[string]string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(loginForm(testPassword)))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.RemoteAddr = "198.51.100.31:1"
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("login = %d %s, want 303", rec.Code, rec.Body)
		}
		return rawSetCookie(t, rec)
	}

	t.Run("tls listener", func(t *testing.T) {
		h, _ := loginMux(t, t.TempDir(), testHash(t), false)
		req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(loginForm(testPassword)))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.RemoteAddr = "198.51.100.31:1"
		req.TLS = &tls.ConnectionState{}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("login = %d %s", rec.Code, rec.Body)
		}
		if line := rawSetCookie(t, rec); !strings.Contains(line, "Secure") {
			t.Errorf("a TLS login did not set Secure: %q", line)
		}
	})

	t.Run("trusted proxy says https", func(t *testing.T) {
		h, _ := loginMux(t, t.TempDir(), testHash(t), true)
		line := plainLogin(h, map[string]string{"X-Forwarded-Proto": "https"})
		if !strings.Contains(line, "Secure") {
			t.Errorf("trusted X-Forwarded-Proto: https did not set Secure: %q", line)
		}
	})

	t.Run("trusted proxy says https in Forwarded", func(t *testing.T) {
		h, _ := loginMux(t, t.TempDir(), testHash(t), true)
		line := plainLogin(h, map[string]string{"Forwarded": `for="[2001:db8::1]:51203";proto=https`})
		if !strings.Contains(line, "Secure") {
			t.Errorf("trusted Forwarded proto=https did not set Secure: %q", line)
		}
	})

	t.Run("untrusted forwarded https is not https", func(t *testing.T) {
		h, _ := loginMux(t, t.TempDir(), testHash(t), false)
		line := plainLogin(h, map[string]string{"X-Forwarded-Proto": "https"})
		if strings.Contains(line, "Secure") {
			t.Errorf("with trust_proxy_headers false, X-Forwarded-Proto set Secure: %q", line)
		}
	})

	t.Run("trusted proxy says http", func(t *testing.T) {
		h, _ := loginMux(t, t.TempDir(), testHash(t), true)
		line := plainLogin(h, map[string]string{"X-Forwarded-Proto": "http"})
		if strings.Contains(line, "Secure") {
			t.Errorf("a proxy that said http produced a Secure cookie: %q", line)
		}
	})
}

// The site is the person's: an unauthenticated browser is sent to /login —
// with a 302 a browser acts on, not JSON it would display — while /health
// stays open and reports the scheme and the proxy flag in one line.
func TestSiteRedirectsAndHealthStaysOpen(t *testing.T) {
	h, _ := loginMux(t, t.TempDir(), testHash(t), false)

	rec := getAs(h, "/", "", nil)
	if rec.Code != http.StatusFound {
		t.Fatalf("GET / without a session = %d, want 302", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/login" {
		t.Errorf("Location = %q, want /login", loc)
	}
	// A whole page of assets sits behind the same check.
	if rec := getAs(h, "/app.js", "", nil); rec.Code != http.StatusFound {
		t.Errorf("GET /app.js without a session = %d, want 302", rec.Code)
	}
	// And with a session the app arrives.
	session := mustLogin(t, h, "198.51.100.41:1")
	rec = getAs(h, "/", session, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<!DOCTYPE html>") {
		t.Errorf("GET / with a session = %d, want the chat page", rec.Code)
	}

	// /health answers with no session at all.
	rec = getAs(h, "/health", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /health = %d, want 200 without a session", rec.Code)
	}
	if body := rec.Body.String(); !strings.Contains(body, "scheme=http") ||
		!strings.Contains(body, "proxy_trust=false") {
		t.Errorf("health body %q does not report the scheme and the proxy flag", body)
	}
}

func TestHealthReportsTheProxyView(t *testing.T) {
	h, _ := loginMux(t, t.TempDir(), testHash(t), true)

	rec := getAs(h, "/health", "", map[string]string{"X-Forwarded-Proto": "https"})
	if body := rec.Body.String(); !strings.Contains(body, "scheme=https") ||
		!strings.Contains(body, "proxy_trust=true") {
		t.Errorf("trusted https health body = %q", body)
	}

	rec = getAs(h, "/health", "", nil)
	if body := rec.Body.String(); !strings.Contains(body, "scheme=http") ||
		!strings.Contains(body, "proxy_trust=true") {
		t.Errorf("no-forwarded health body = %q", body)
	}
}

// The person's /v1 answers 401 in the shape every other /v1 error already
// uses — and the sources keep their bearer tokens and never meet the session
// check, logged-in browser or not.
func TestV1GatingAndSourcesUnaffected(t *testing.T) {
	dir := t.TempDir()
	h, tokens := loginMux(t, dir, testHash(t), false)

	rec := getAs(h, "/v1/conversations", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET /v1/conversations without a session = %d %s, want 401", rec.Code, rec.Body)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || len(body) != 1 {
		t.Fatalf("401 body %s is not the one-key JSON error shape", rec.Body)
	}

	// A source with a valid token and no cookie: the session check is not
	// part of its door, so this is the same 201 it got before the login
	// existed.
	secret, err := tokens.Mint("silo", "")
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	src := httptest.NewRequest(http.MethodPost, "/v1/sources/conversations", strings.NewReader(`{}`))
	src.Header.Set("Authorization", "Bearer "+secret)
	srcRec := httptest.NewRecorder()
	h.ServeHTTP(srcRec, src)
	if srcRec.Code != http.StatusCreated {
		t.Errorf("source create with a token and no cookie = %d %s, want 201", srcRec.Code, srcRec.Body)
	}

	// The token door itself is unchanged: no bearer, the source 401.
	noToken := httptest.NewRequest(http.MethodPost, "/v1/sources/conversations", strings.NewReader(`{}`))
	noTokenRec := httptest.NewRecorder()
	h.ServeHTTP(noTokenRec, noToken)
	if noTokenRec.Code != http.StatusUnauthorized {
		t.Errorf("source create with no token = %d, want the source 401", noTokenRec.Code)
	}
}

// State-changing /v1 calls answer only with X-Requested-With: fetch. The
// guard is tested exactly the way a cross-site form fails it: the same
// request, minus a header an HTML form cannot set. The cookie's
// SameSite=Strict — asserted on every Set-Cookie above — is the other half:
// a browser would not even send the cookie cross-site, and the header check
// is what keeps that from being the only thing standing between a page and
// an answer.
func TestStateChangingV1RequiresFetchHeader(t *testing.T) {
	h, _ := loginMux(t, t.TempDir(), testHash(t), false)
	session := mustLogin(t, h, "198.51.100.51:1")

	// GET needs no header.
	if rec := getAs(h, "/v1/conversations", session, nil); rec.Code != http.StatusOK {
		t.Fatalf("GET with a session = %d, want 200", rec.Code)
	}

	noHeader := httptest.NewRequest(http.MethodPost, "/v1/conversations", strings.NewReader(`{}`))
	noHeader.AddCookie(&http.Cookie{Name: auth.CookieName, Value: session})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, noHeader)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("POST with a session and no X-Requested-With = %d %s, want 403", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "X-Requested-With") {
		t.Errorf("the 403 does not name the header: %s", rec.Body)
	}

	// The wrong value is as absent as no value.
	wrong := httptest.NewRequest(http.MethodPost, "/v1/conversations", strings.NewReader(`{}`))
	wrong.AddCookie(&http.Cookie{Name: auth.CookieName, Value: session})
	wrong.Header.Set("X-Requested-With", "XMLHttpRequest")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, wrong)
	if rec.Code != http.StatusForbidden {
		t.Errorf(`X-Requested-With: XMLHttpRequest = %d, want 403`, rec.Code)
	}

	// With it, the call is the ordinary one.
	with := httptest.NewRequest(http.MethodPost, "/v1/conversations", strings.NewReader(`{}`))
	with.AddCookie(&http.Cookie{Name: auth.CookieName, Value: session})
	with.Header.Set("X-Requested-With", "fetch")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, with)
	if rec.Code != http.StatusCreated {
		t.Errorf("POST with the header = %d %s, want 201", rec.Code, rec.Body)
	}
}

// The page sends the header on every call it makes — the check here is that
// the shipped web/app.js carries it, since the guard and the page have to
// agree from the same commit.
func TestAppJSRequestsFetch(t *testing.T) {
	body := readSiteFile(t, "web/app.js")
	if got := strings.Count(body, `"X-Requested-With": "fetch"`); got < 3 {
		t.Errorf(`web/app.js carries "X-Requested-With": "fetch" %d times; api() and the streamed post must both`, got)
	}
}

// The file is the reason sessions.json exists: two processes, one data dir.
// The second one is what a restart is, and nobody should have to type a
// password again because the server was updated.
func TestSessionsSurviveRestartThroughTheHandlers(t *testing.T) {
	dir := t.TempDir()
	hash := testHash(t)

	h, _ := loginMux(t, dir, hash, false)
	before := mustLogin(t, h, "198.51.100.61:1")

	after, _ := loginMux(t, dir, hash, false)
	if rec := getAs(after, "/v1/conversations", before, nil); rec.Code != http.StatusOK {
		t.Errorf("the session did not outlive the process: GET = %d %s, want 200", rec.Code, rec.Body)
	}
}

// Logout drops the browser that asked and no other: two logins from two
// "devices", one signs out, the other does not hear about it.
func TestLogoutDropsOnlyTheCallingSession(t *testing.T) {
	dir := t.TempDir()
	h, _ := loginMux(t, dir, testHash(t), false)

	laptop := mustLogin(t, h, "198.51.100.71:1")
	phone := mustLogin(t, h, "198.51.100.72:1")

	out := httptest.NewRequest(http.MethodPost, "/logout", nil)
	out.AddCookie(&http.Cookie{Name: auth.CookieName, Value: laptop})
	out.RemoteAddr = "198.51.100.71:1"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, out)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /logout = %d, want 303", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/login" {
		t.Errorf("after logout Location = %q, want /login", loc)
	}
	line := rawSetCookie(t, rec)
	// Go writes a negative MaxAge — "delete this cookie now" — as Max-Age=0.
	if !strings.Contains(line, auth.CookieName+"=;") || !strings.Contains(line, "Max-Age=0") {
		t.Errorf("logout did not clear the cookie: %q", line)
	}
	// The cleared cookie must keep the same attributes to replace the live one.
	for _, want := range []string{"HttpOnly", "SameSite=Strict", "Path=/"} {
		if !strings.Contains(line, want) {
			t.Errorf("the cleared cookie lost %s: %q", want, line)
		}
	}

	if rec := getAs(h, "/v1/conversations", laptop, nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("the logged-out session still works: %d", rec.Code)
	}
	if rec := getAs(h, "/v1/conversations", phone, nil); rec.Code != http.StatusOK {
		t.Errorf("the other device was signed out: %d", rec.Code)
	}

	// And the file holds one entry, not the logged-out one.
	body, err := os.ReadFile(filepath.Join(dir, "sessions.json"))
	if err != nil {
		t.Fatalf("read sessions.json: %v", err)
	}
	var entries []map[string]any
	if err := json.Unmarshal(body, &entries); err != nil {
		t.Fatalf("sessions.json is not JSON: %v", err)
	}
	if len(entries) != 1 {
		t.Errorf("sessions.json holds %d entries after one logout, want 1", len(entries))
	}
	for _, e := range entries {
		if s, _ := e["hash"].(string); s == laptop {
			t.Error("sessions.json holds a session id, not its hash")
		}
	}
}

// Both browsers logged in, one file, 0600, hashes only — the end-to-end
// version of internal/auth's own checks, through two real logins.
func TestSessionsFilePerBrowser(t *testing.T) {
	dir := t.TempDir()
	h, _ := loginMux(t, dir, testHash(t), false)

	first := mustLogin(t, h, "198.51.100.81:1")
	second := mustLogin(t, h, "198.51.100.82:1")
	if first == second {
		t.Error("two logins were handed the same session id")
	}

	body, err := os.ReadFile(filepath.Join(dir, "sessions.json"))
	if err != nil {
		t.Fatalf("read sessions.json: %v", err)
	}
	fi, err := os.Stat(filepath.Join(dir, "sessions.json"))
	if err != nil {
		t.Fatalf("stat sessions.json: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("sessions.json mode = %v, want 0600", fi.Mode().Perm())
	}
	var entries []map[string]any
	if err := json.Unmarshal(body, &entries); err != nil {
		t.Fatalf("sessions.json is not JSON: %v", err)
	}
	if len(entries) != 2 {
		t.Errorf("two browsers logged in, the file holds %d entries", len(entries))
	}
	if strings.Contains(string(body), first) || strings.Contains(string(body), second) {
		t.Error("sessions.json holds a session id; only its hash belongs there")
	}
}

// A login is not the only path through the server: with no password the mux
// behaves the way it did before this ticket — the site and the /v1 surface
// open, /login simply not registered. (That this is only ever reachable on
// loopback is what TestRefuseReachableWithoutAuth is for.)
func TestNoPasswordMeansNoLoginRoutes(t *testing.T) {
	h, _ := loginMux(t, t.TempDir(), "", false)

	if rec := getAs(h, "/", "", nil); rec.Code != http.StatusOK {
		t.Errorf("GET / with no login configured = %d, want the page as always", rec.Code)
	}
	if rec := getAs(h, "/v1/conversations", "", nil); rec.Code != http.StatusOK {
		t.Errorf("GET /v1/conversations with no login configured = %d, want open as always", rec.Code)
	}
	if rec := getAs(h, "/login", "", nil); rec.Code != http.StatusNotFound {
		t.Errorf("GET /login with no login configured = %d, want 404: nothing to log into", rec.Code)
	}
}

// resolvePasswordHash: the value, the file, and every refusal a person needs
// naming before a login form can disappoint them.
func TestResolvePasswordHash(t *testing.T) {
	dir := t.TempDir()
	hash := testHash(t)
	hashFile := filepath.Join(dir, "passwd.hash")
	if err := os.WriteFile(hashFile, []byte(hash+"\n"), 0o600); err != nil {
		t.Fatalf("write hash file: %v", err)
	}

	got, err := resolvePasswordHash(config.Config{Auth: config.Auth{PasswordHash: hash}})
	if err != nil || got != hash {
		t.Fatalf("inline hash = %q, %v", got, err)
	}
	got, err = resolvePasswordHash(config.Config{Auth: config.Auth{PasswordHashFile: hashFile}})
	if err != nil || got != hash {
		t.Fatalf("file hash = %q, %v — the trailing newline must be trimmed", got, err)
	}
	got, err = resolvePasswordHash(config.Config{})
	if err != nil || got != "" {
		t.Fatalf("no auth keys = %q, %v, want empty and no error", got, err)
	}

	for name, cfg := range map[string]config.Config{
		"both keys":    {Auth: config.Auth{PasswordHash: hash, PasswordHashFile: hashFile}},
		"missing file": {Auth: config.Auth{PasswordHashFile: filepath.Join(dir, "absent")}},
		"not a hash":   {Auth: config.Auth{PasswordHash: "hunter2"}},
	} {
		_, err := resolvePasswordHash(cfg)
		if err == nil {
			t.Errorf("%s: resolvePasswordHash succeeded, want a refusal", name)
			continue
		}
		if !strings.Contains(err.Error(), "auth.password_hash") {
			t.Errorf("%s: error %q does not name the key", name, err)
		}
	}

	empty := filepath.Join(dir, "empty.hash")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatalf("write empty hash file: %v", err)
	}
	if _, err := resolvePasswordHash(config.Config{Auth: config.Auth{PasswordHashFile: empty}}); err == nil {
		t.Error("a hash file with nothing in it was accepted")
	} else if !strings.Contains(err.Error(), empty) {
		t.Errorf("error %q does not name the file", err)
	}
}

// orc.man passwd: the one way a password becomes the hash the config takes.
// Success is exactly one line — a script pipes its output straight into the
// file — and it verifies against the very bcrypt the login will run.
func TestPasswdCommand(t *testing.T) {
	var out strings.Builder
	if err := passwdCommand(&out, strings.NewReader(testPassword+"\n"), nil); err != nil {
		t.Fatalf("passwd: %v", err)
	}
	line := out.String()
	if strings.Count(line, "\n") != 1 {
		t.Errorf("passwd printed %q; success is exactly one line", line)
	}
	hash := strings.TrimSuffix(line, "\n")
	if !auth.ValidHash(hash) {
		t.Errorf("passwd printed %q, which is not a bcrypt hash", hash)
	}
	if !auth.Verify(hash, testPassword) {
		t.Error("the printed hash does not verify against the password typed")
	}
	if auth.Verify(hash, testPassword+" ") {
		t.Error("the printed hash verified a password with trailing whitespace")
	}

	// A line ending arrives from a pipe or a file; it is not part of the
	// password.
	out.Reset()
	if err := passwdCommand(&out, strings.NewReader("hunter2\r\n"), nil); err != nil {
		t.Fatalf("passwd with CRLF: %v", err)
	}
	if !auth.Verify(strings.TrimSpace(out.String()), "hunter2") {
		t.Error("the CRLF arrived in the hashed password")
	}

	// Refusals: an empty stdin, an empty password, arguments.
	for name, in := range map[string]string{
		"empty stdin": "",
		"empty line":  "\n",
	} {
		if err := passwdCommand(&out, strings.NewReader(in), nil); err == nil {
			t.Errorf("%s: passwd succeeded, want a refusal", name)
		}
	}
	if err := passwdCommand(&out, strings.NewReader(testPassword+"\n"), []string{"hunter2"}); err == nil {
		t.Error("passwd with an argument succeeded; the password belongs on stdin")
	} else if !strings.Contains(err.Error(), "read -rs") {
		t.Errorf("error %q does not carry the non-echoing usage", err)
	}
}

// What replaced the warning: a server others can reach does not start without
// a password. The bind address is one test and the proxy-trust flag the other,
// because the VPS deployment — loopback bind, public internet — is exactly
// the case an address-only test would wave through.
func TestRefuseReachableWithoutAuth(t *testing.T) {
	hash := config.Auth{PasswordHash: "$2b$12$abcdefghijklmnopqrstuvwxyzabcdefghijklmnopqr"}

	refuse := func(listen string, trust bool, a config.Auth) error {
		cfg := config.Default()
		cfg.Server.Listen = listen
		cfg.Server.TrustProxyHeaders = trust
		cfg.Auth = a
		return refuseReachableWithoutAuth(cfg)
	}

	// Loopback with no password starts: `devenv shell run` and no config.
	for _, addr := range []string{"127.0.0.1:7273", "localhost:7273", "[::1]:7273", "127.0.0.53:53"} {
		if err := refuse(addr, false, config.Auth{}); err != nil {
			t.Errorf("loopback %s was refused: %v", addr, err)
		}
	}
	// Every address beyond it is refused, and the refusal names the key to
	// fix and the tool that makes the value.
	for _, addr := range []string{":7273", "0.0.0.0:7273", "[::]:7273", "10.1.2.3:8090", "man.example"} {
		err := refuse(addr, false, config.Auth{})
		if err == nil {
			t.Errorf("listening on %s with no password started", addr)
			continue
		}
		for _, want := range []string{"server.listen", "auth.password_hash", "orc.man passwd"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("refusal for %s does not name %s: %v", addr, want, err)
			}
		}
	}

	// The proxy case: loopback bind, public internet.
	err := refuse("127.0.0.1:7273", true, config.Auth{})
	if err == nil {
		t.Fatal("trust_proxy_headers true with no password started")
	}
	for _, want := range []string{"server.trust_proxy_headers", "auth.password_hash"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the proxy refusal does not name %s: %v", want, err)
		}
	}

	// With a password — either key — both reachable starts go through.
	if err := refuse("0.0.0.0:7273", false, hash); err != nil {
		t.Errorf("a reachable start with auth.password_hash was refused: %v", err)
	}
	if err := refuse("127.0.0.1:7273", true, config.Auth{PasswordHashFile: "/etc/orc.man/pw"}); err != nil {
		t.Errorf("the proxied start with auth.password_hash_file was refused: %v", err)
	}
}

// The serve path itself refuses before binding: the built binary pointed at a
// non-loopback address and no password exits non-zero, naming the key, and
// never opens the data dir — a person gets the line before any lock file
// exists to wonder about.
func TestServeRefusesReachableWithoutPassword(t *testing.T) {
	clearEnv(t)
	cfg := config.Default()
	cfg.Server.Listen = "0.0.0.0:0" // bind answer refused before the bind happens
	cfg.Server.DataDir = filepath.Join(t.TempDir(), "data")

	err := runWithOutput(io.Discard, configArgs(t, cfg))
	if err == nil {
		t.Fatal("a reachable server without a password started")
	}
	if !strings.Contains(err.Error(), "auth.password_hash") {
		t.Errorf("refusal %q does not name auth.password_hash", err)
	}
	if _, statErr := os.Stat(filepath.Join(cfg.Server.DataDir, "orc.man.lock")); statErr == nil {
		t.Error("the refused start opened the data dir anyway")
	}
}

// The push surface behind the login. The key GET hands out is a public
// thing, and the file comment in internal/server says so; what the login is
// for is the two writes — the set of stored endpoints is literally "who
// this server will notify", and an anonymous page that could add to it is
// a notification spam relay aimed at the owner's phone. So: no session, no
// push, on all three routes; and once logged in, the whole round trip the
// page performs.
func TestPushRoutesBehindLogin(t *testing.T) {
	dir := t.TempDir()
	h, _ := loginMux(t, dir, testHash(t), false)

	// The pair serve would have minted, loginMux minted: same load, same
	// dir, same 0600.
	keyPath := filepath.Join(dir, "vapid.json")
	fi, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("the mux start did not mint %s: %v", keyPath, err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("%s mode = %o, want 0600", keyPath, perm)
	}

	anonymous := []struct{ method, path string }{
		{http.MethodGet, "/v1/push/public_key"},
		{http.MethodPost, "/v1/push/subscribe"},
		{http.MethodDelete, "/v1/push/subscribe"},
	}
	for _, c := range anonymous {
		req := httptest.NewRequest(c.method, c.path, strings.NewReader(`{"endpoint":"https://push.example/x"}`))
		req.Header.Set("X-Requested-With", "fetch")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("anonymous %s %s = %d, want 401", c.method, c.path, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "public_key") {
			t.Errorf("anonymous %s leaked the key anyway: %s", c.path, rec.Body)
		}
	}

	session := mustLogin(t, h, "10.9.9.1:5555")

	rec := getAs(h, "/v1/push/public_key", session, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET public_key with a session = %d %s, want 200", rec.Code, rec.Body)
	}
	var key struct {
		PublicKey string `json:"public_key"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &key); err != nil {
		t.Fatalf("public key reply %s: %v", rec.Body, err)
	}
	if len(key.PublicKey) < 60 {
		t.Errorf("public_key %q is not a P-256 point in base64url", key.PublicKey)
	}

	sub := func(method, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/v1/push/subscribe", strings.NewReader(body))
		req.AddCookie(&http.Cookie{Name: auth.CookieName, Value: session})
		req.Header.Set("X-Requested-With", "fetch")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	const endpoint = `"https://push.example/fm/logged-in"`
	if rec := sub(http.MethodPost, `{"endpoint":`+endpoint+`,"keys":{"p256dh":"pk","auth":"au"}}`); rec.Code != http.StatusCreated {
		t.Fatalf("subscribe with a session = %d %s, want 201", rec.Code, rec.Body)
	}
	// The subscription file the running server would push from already
	// holds this endpoint — same dir, same Registry rules as internal/push.
	if b, err := os.ReadFile(filepath.Join(dir, "push_subscriptions.json")); err != nil ||
		!strings.Contains(string(b), "push.example") {
		t.Errorf("the logged-in subscribe did not reach push_subscriptions.json: %v %s", err, b)
	}
	if rec := sub(http.MethodDelete, `{"endpoint":`+endpoint+`}`); rec.Code != http.StatusOK {
		t.Errorf("unsubscribe with a session = %d, want 200", rec.Code)
	}
}
