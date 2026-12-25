// The auth package's own tests: the password check, the session table, and
// the login throttle. The end-to-end half of the login — handlers, cookies,
// redirects — is tested through the server in auth_login_test.go; this file
// keeps each piece honest on its own.

package auth

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// hashOf makes a bcrypt hash fast: the tests here run bcrypt dozens of times
// and none of them is testing that bcrypt is slow.
func hashOf(t *testing.T, password string) string {
	t.Helper()
	h, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("hash %q: %v", password, err)
	}
	return string(h)
}

func TestVerify(t *testing.T) {
	hash := hashOf(t, "correct horse")

	if !Verify(hash, "correct horse") {
		// Not subtle: a false here means every login fails.
		t.Fatal("Verify said no to the right password")
	}
	if Verify(hash, "correct horse ") {
		t.Error("Verify accepted the password with a trailing space")
	}
	if Verify(hash, "Correct horse") {
		t.Error("Verify accepted the password with a capital")
	}
	if Verify(hash, "") {
		t.Error("Verify accepted the empty password")
	}
	// A hash the config should never have carried answers no rather than
	// panicking or treating the input as a password.
	if Verify("hunter2", "hunter2") {
		t.Error("Verify compared against a hash that is not bcrypt-shaped")
	}
	if Verify("", "anything") {
		t.Error("Verify said yes with no configured hash")
	}
}

func TestValidHash(t *testing.T) {
	if !ValidHash(hashOf(t, "x")) {
		t.Error("ValidHash refused a hash bcrypt itself produced")
	}
	for _, bad := range []string{
		"", "hunter2", "$2b$", "$2b$12$", "$2b$12$short",
		strings.TrimSuffix(hashOf(t, "x"), "A") + "%", // one character outside bcrypt's alphabet
		"$2z$12$" + strings.Repeat("a", 53),           // a version marker bcrypt does not know
	} {
		if ValidHash(bad) {
			t.Errorf("ValidHash accepted %q", bad)
		}
	}
	// A valid hash truncated by one character — the classic bad paste — is
	// refused, so serve can say so at start instead of at the first login.
	full := hashOf(t, "x")
	if ValidHash(full[:len(full)-1]) {
		t.Error("ValidHash accepted a truncated hash")
	}
}

func TestSessionsCreateValidDrop(t *testing.T) {
	dir := t.TempDir()
	s := NewSessions(dir)
	warn := &capture{}
	s.Warn = warn.logf

	if s.Valid("no-such-session") {
		t.Error("Valid said yes before any session existed")
	}
	if s.Valid("") {
		t.Error("Valid said yes to the empty id")
	}

	id, err := s.Create()
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if len(id) < 40 || strings.ContainsAny(id, "+/=") {
		t.Errorf("session id %q is not the base64url-of-32-bytes shape", id)
	}
	if !s.Valid(id) {
		t.Error("a session just created is not valid")
	}
	if s.Valid(id + "x") {
		t.Error("Valid said yes to a mutation of a live id")
	}

	// The file is 0600 and holds the hash, never the id.
	fi, err := os.Stat(filepath.Join(dir, sessionFileName))
	if err != nil {
		t.Fatalf("stat sessions.json: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("sessions.json mode = %v, want 0600", fi.Mode().Perm())
	}
	body, err := os.ReadFile(filepath.Join(dir, sessionFileName))
	if err != nil {
		t.Fatalf("read sessions.json: %v", err)
	}
	if strings.Contains(string(body), id) {
		t.Error("sessions.json contains the session id; it may hold only its hash")
	}

	if !s.Drop(id) {
		t.Error("Drop said no to a live session")
	}
	if s.Valid(id) {
		t.Error("the dropped session is still valid")
	}
	if s.Drop(id) {
		t.Error("Drop said yes the second time")
	}
	if out := warn.all(); len(out) != 0 {
		t.Errorf("a clean round trip warned: %q", out)
	}
}

// Several devices, one user: a second login adds an entry, and logging one
// device out leaves the others alone. A logout that signed every device out
// would be a denial of service with a password.
func TestSessionsArePerDevice(t *testing.T) {
	s := NewSessions(t.TempDir())

	laptop, err := s.Create()
	if err != nil {
		t.Fatalf("Create laptop: %v", err)
	}
	phone, err := s.Create()
	if err != nil {
		t.Fatalf("Create phone: %v", err)
	}
	tablet, err := s.Create()
	if err != nil {
		t.Fatalf("Create tablet: %v", err)
	}

	if !s.Drop(laptop) {
		t.Fatal("Drop(laptop) said no")
	}
	for _, live := range []string{phone, tablet} {
		if !s.Valid(live) {
			t.Error("dropping one device's session dropped another's")
		}
	}
}

// The reason sessions.json exists: a restart must not sign anybody out. A
// second Sessions over the same directory is what a new process is.
func TestSessionsSurviveARestart(t *testing.T) {
	dir := t.TempDir()

	id, err := NewSessions(dir).Create()
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	restarted := NewSessions(dir)
	if !restarted.Valid(id) {
		t.Error("the session did not outlive the process that made it")
	}
	// And the restarted table can still drop it.
	if !restarted.Drop(id) {
		t.Error("the restarted table could not drop the session it read")
	}
}

func TestSessionsExpire(t *testing.T) {
	s := NewSessions(t.TempDir())
	s.Expiry = 30 * time.Millisecond

	id, err := s.Create()
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !s.Valid(id) {
		t.Error("a session is not valid inside its expiry")
	}
	time.Sleep(40 * time.Millisecond)
	if s.Valid(id) {
		t.Error("a session outlived its expiry")
	}
	if got := s.ExpiryDuration(); got != 30*time.Millisecond {
		t.Errorf("ExpiryDuration = %v, want the configured 30ms", got)
	}
	if got := NewSessions(t.TempDir()).ExpiryDuration(); got != DefaultExpiry {
		t.Errorf("the default expiry is %v, want %v", got, DefaultExpiry)
	}
	if got := DefaultExpiry; got != 30*24*time.Hour {
		t.Errorf("DefaultExpiry = %v, want 30 days", got)
	}
}

// A corrupted table is damage, not a locked door: Valid says no and warns
// rather than vouching for anything, and the next Create replaces the
// unreadable set instead of waiting for a human to delete the file.
func TestSessionsCorruptFile(t *testing.T) {
	dir := t.TempDir()
	s := NewSessions(dir)
	warn := &capture{}
	s.Warn = warn.logf

	if err := os.WriteFile(filepath.Join(dir, sessionFileName), []byte("not json at all"), 0o600); err != nil {
		t.Fatalf("corrupt sessions.json: %v", err)
	}
	if s.Valid("anything") {
		t.Error("a corrupt table vouched for a session")
	}
	if warn.all() == nil || !strings.Contains(warn.joined(), sessionFileName) {
		t.Errorf("the corrupt file was not warned about by name: %q", warn.all())
	}

	// The next login works and rewrites the file.
	warn.reset()
	id, err := s.Create()
	if err != nil {
		t.Fatalf("Create over a corrupt table: %v", err)
	}
	if !s.Valid(id) {
		t.Error("the session made over a corrupt table is not valid")
	}

	// An entry with a hash that is not 32 bytes of lowercase hex is corrupt
	// the same way, even though the file is valid JSON.
	if err := os.WriteFile(filepath.Join(dir, sessionFileName),
		[]byte(`[{"hash":"ffff","created":"2026-01-01T00:00:00Z","expires":"2099-01-01T00:00:00Z"}]`), 0o600); err != nil {
		t.Fatalf("write a bogus entry: %v", err)
	}
	if s.Valid("anything") {
		t.Error("a table with a malformed hash vouched for a session")
	}
}

// The throttle: five failures in the window block, a sixth attempt gets its
// answer before bcrypt runs, the window passing unblocks, and a right
// password wipes the slate for the mistyper the count was never about.
func TestLoginLimit(t *testing.T) {
	l := NewLoginLimit()
	if l.Fails != 5 || l.Window != time.Minute {
		t.Errorf("the defaults are Fails=%d Window=%v, want 5 and a minute", l.Fails, l.Window)
	}

	for i := range 5 {
		if l.Blocked("203.0.113.7") {
			t.Fatalf("blocked before the fifth failure (had %d)", i)
		}
		l.Fail("203.0.113.7")
	}
	if !l.Blocked("203.0.113.7") {
		t.Error("not blocked after five failures inside the window")
	}
	if l.Blocked("198.51.100.2") {
		t.Error("one address's failures blocked another address")
	}

	l.Succeeded("203.0.113.7")
	if l.Blocked("203.0.113.7") {
		t.Error("a success did not forget the failures")
	}
}

func TestLoginLimitWindowPasses(t *testing.T) {
	l := NewLoginLimit()
	l.Window = 40 * time.Millisecond

	for range 5 {
		l.Fail("203.0.113.7")
	}
	if !l.Blocked("203.0.113.7") {
		t.Fatal("five failures in the window did not block")
	}
	time.Sleep(60 * time.Millisecond)
	if l.Blocked("203.0.113.7") {
		t.Error("the window passed and the address is still blocked")
	}
}

// The throttle and the table are reached from handler goroutines; the race
// detector is the only way to check the locking, and the only way a bug here
// shows up in production is a torn login attempt.
func TestConcurrentUse(t *testing.T) {
	s := NewSessions(t.TempDir())
	l := NewLoginLimit()

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id, err := s.Create()
			if err != nil {
				t.Errorf("Create: %v", err)
				return
			}
			for range 3 {
				s.Valid(id)
			}
			if i%2 == 0 {
				s.Drop(id)
			}
			l.Fail("203.0.113.7")
			l.Blocked("203.0.113.7")
			l.Succeeded("203.0.113.7")
		}(i)
	}
	wg.Wait()
}

// capture collects warnings the way the other packages' test helpers do.
type capture struct {
	mu   sync.Mutex
	msgs []string
}

func (c *capture) logf(format string, v ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.msgs = append(c.msgs, fmt.Sprintf(format, v...))
}

func (c *capture) all() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.msgs) == 0 {
		return nil
	}
	out := make([]string, len(c.msgs))
	copy(out, c.msgs)
	return out
}

func (c *capture) joined() string { return strings.Join(c.all(), "\n") }

func (c *capture) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.msgs = nil
}
