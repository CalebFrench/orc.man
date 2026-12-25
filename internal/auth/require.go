// The middleware: a request reaches a guarded handler only with a live
// session cookie on it.
//
// RequireUser is deliberately not a mux-wide wrapper. The surface that needs
// it — the person's /v1 endpoints and the site itself — is wrapped route by
// route where it is registered, and the surface that must stay reachable
// without a session (/health, /login, and the token-only /v1/sources/*, whose
// caller authenticates with a bearer token and never has a cookie) is left
// alone. Which routes wear the wrapper is visible in one registration list
// rather than something a global middleware decides by sniffing paths.

package auth

import (
	"net/http"
)

// Reject is what answers a request that carries no live session: the /v1 API
// answers 401 in its JSON shape, the site answers a redirect to /login. The
// caller owns the words and the shape; RequireUser owns the cookie.
type Reject func(w http.ResponseWriter, r *http.Request)

// RequireUser wraps a handler so only requests whose orcman_session cookie is
// a live session reach it. A missing cookie, an expired one and one this table
// has never seen all take the reject path — there is one answer for all three,
// and it never says which.
func RequireUser(s *Sessions, reject Reject) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := r.Cookie(CookieName)
			if err == nil && s.Valid(c.Value) {
				next.ServeHTTP(w, r)
				return
			}
			reject(w, r)
		})
	}
}
