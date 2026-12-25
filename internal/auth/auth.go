// Package auth is the person's half of the trust boundary: the one user's
// hashed password, the cookie sessions that say "this browser is that user",
// and the middleware a request has to pass to reach a handler.
//
// There is one user and no user table. The password lives in the config as a
// bcrypt hash — auth.password_hash, or the file auth.password_hash_file names —
// and `orc.man passwd` is what turns a typed password into that hash, so the
// clear text never has to sit in a config file. Verify is the only thing that
// reads a password, and it is constant-time over the comparison it can be
// constant-time over (bcrypt hashes what it is given and compares the digests),
// so a wrong password costs the same full hash as a right one and says no more
// than "no".
//
// Sessions are the other half: a login mints a random id for the browser that
// logged in, the file under data_dir holds only the id's SHA-256 hash beside
// its expiry, and every request with that cookie is the same person. Several
// browsers, several entries, one user — dropping one device's session leaves
// the others alone, because nothing here is "the session" singular.
//
// Like internal/authz, this package owns who a request is, not what it may do:
// the ownership rules over conversations stay in authz. Sources keep their
// bearer tokens; this package is only ever about the person. Errors name the
// sessions file, because that is the thing a human can act on, and never a
// session id or a hash.
package auth

import (
	"regexp"

	"golang.org/x/crypto/bcrypt"
)

// bcryptHashPattern is the shape of a bcrypt hash: a `$2` version marker from
// the one family bcrypt here knows, a two-digit cost, and the 53 characters
// of bcrypt's own base64 alphabet that make up salt and digest. bcrypt's
// own prefix check is unexported, so the shape lives here — one line, and
// enough to refuse "hunter2" or a truncated paste in a config file before a
// login ever reaches it.
var bcryptHashPattern = regexp.MustCompile(`^\$2[aby]\$\d{2}\$[./A-Za-z0-9]{53}$`)

// ValidHash reports whether hash is shaped like a bcrypt hash — the `$2`
// version prefix and a parseable cost — so a config can be refused at start
// rather than at the first login. It checks the shape only; Verify is what
// decides about a password.
func ValidHash(hash string) bool {
	return bcryptHashPattern.MatchString(hash)
}

// Verify reports whether password matches the bcrypt hash hash.
//
// Every failure answers false and says nothing more: a wrong password, a hash
// this package would not have written, an empty password against a hash of an
// empty password (ValidHash refuses that shape at start, so it should not
// reach here) — the caller's answer is one bool, which is what keeps the
// response to a failed login free of anything to enumerate. The comparison
// itself is bcrypt's own: the cost function runs over the presented password
// first and only then does a constant-time compare decide, so the time a
// wrong password takes is the time the right one takes.
func Verify(hash, password string) bool {
	if !ValidHash(hash) {
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
}
