// The browser sessions: one entry per logged-in device, kept in
// <data_dir>/sessions.json so a restart does not sign anybody out.
//
// A session id is 32 crypto/rand bytes in base64url — the cookie's value, and
// the only place the id ever exists in full. The file holds its SHA-256 hash
// beside the expiry, the way tokens.json holds a token's hash and never the
// token: a stolen file hands over no live sessions, and a leaked backup is an
// inconvenience nobody can act on. Verification hashes what the cookie
// presented and compares with subtle.ConstantTimeCompare over every stored
// hash, so the time a request takes says nothing about which part of an id
// first differed — the same bargain internal/authz strikes for tokens.
//
// The file is small and rewritten whole, through the same temp-plus-rename as
// tokens.json: a reader sees the old set or the new one and never a mix, and
// the mode 0600 os.CreateTemp hands out comes along with the rename. Only the
// server writes it — no subcommand mints sessions — so there is no second
// process to race here.
//
// A file this package would not have written is damage, not a locked door:
// Valid says no and warns, and the next Create replaces the unreadable set with
// a fresh one. Logging nobody in until a human edits the file would trade a
// corrupt cache for an outage — sessions are re-obtainable by anyone who knows
// the password, which is the whole point of keeping only hashes.

package auth

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	// CookieName is the session cookie's name, and the only one this package
	// reads or writes.
	CookieName = "orcman_session"

	// sessionFileName is the session table inside data_dir.
	sessionFileName = "sessions.json"

	// sessionTempPattern names the temp file a rewrite goes through, in the
	// data dir itself so the rename never crosses a filesystem.
	sessionTempPattern = sessionFileName + ".tmp-*"

	// sessionIDBytes is the entropy behind a session id: 32 bytes are 43
	// base64url characters with no padding.
	sessionIDBytes = 32

	// DefaultExpiry is how long a session lives: 30 days from the login that
	// made it. Long enough that "log in on this laptop" is a once-a-term
	// event, short enough that a forgotten device stops working on its own.
	DefaultExpiry = 30 * 24 * time.Hour
)

// session is one line of sessions.json: the hash of one browser's session id
// and the moment it stops being worth anything. The id itself is not among
// these fields and never will be.
type session struct {
	Hash    string    `json:"hash"`
	Created time.Time `json:"created"`
	Expires time.Time `json:"expires"`
}

// Sessions is the session table of one data dir.
//
// The zero value is not usable; call NewSessions. A Sessions is safe for
// concurrent use: every read and rewrite of the file runs under one mutex.
type Sessions struct {
	// Expiry is how long a created session stays valid. Defaults to
	// DefaultExpiry; a test that wants a session to die soon sets it before
	// first use rather than waiting thirty days.
	Expiry time.Duration

	// Warn receives one line per storage failure on a path that must still
	// answer: a corrupt table that Valid refuses to read, say. Defaults to
	// log.Printf. It is never handed a session id or a hash value — the lines
	// here are about the file.
	Warn func(format string, v ...any)

	path string // <data_dir>/sessions.json
	mu   sync.Mutex
}

// NewSessions returns the session table stored at <dataDir>/sessions.json. The
// file need not exist yet: a data dir with no sessions is one with an empty
// table, not a broken one.
func NewSessions(dataDir string) *Sessions {
	return &Sessions{path: filepath.Join(dataDir, sessionFileName), Expiry: DefaultExpiry}
}

// ExpiryDuration is the expiry a created session gets: the field when it is
// set, DefaultExpiry when it is not. The cookie's MaxAge comes from here, so
// the browser's copy and the table's agree on when a session is over.
func (s *Sessions) ExpiryDuration() time.Duration {
	if s.Expiry > 0 {
		return s.Expiry
	}
	return DefaultExpiry
}

func (s *Sessions) warnf(format string, v ...any) {
	if s.Warn != nil {
		s.Warn(format, v...)
		return
	}
	log.Printf(format, v...)
}

// Create mints one session for one browser and returns its id — the cookie's
// value, printed nowhere and stored nowhere in the clear. The old entries
// stand: a second login adds a device, it does not sign the first one out.
// Expired entries are dropped on the way, so the table does not grow with
// every login of a thirty-day history.
func (s *Sessions) Create() (string, error) {
	raw := make([]byte, sessionIDBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generate session id: %w", err)
	}
	id := base64.RawURLEncoding.EncodeToString(raw)

	s.mu.Lock()
	defer s.mu.Unlock()

	entries := s.readKept()
	now := time.Now().UTC()
	entries = append(entries, session{
		Hash:    hashID(id),
		Created: now,
		Expires: now.Add(s.ExpiryDuration()),
	})
	if err := s.write(entries); err != nil {
		return "", err
	}
	return id, nil
}

// Valid reports whether id is a live session: in the table and past its
// expiry. A missing file, a corrupt one, an empty id and an unknown id are
// all the same no — the caller's job is to ask for a login, not to know why.
func (s *Sessions) Valid(id string) bool {
	if id == "" {
		return false
	}
	sum := sha256.Sum256([]byte(id))

	s.mu.Lock()
	defer s.mu.Unlock()

	entries, err := s.read()
	if err != nil {
		// The presented cookie is not the problem, but nobody can vouch for
		// it either: no, and the file in the log.
		s.warnf("verify session: %v", err)
		return false
	}
	now := time.Now().UTC()
	for _, e := range entries {
		stored, derr := hex.DecodeString(e.Hash)
		if derr != nil || !now.Before(e.Expires) {
			continue
		}
		// read() has refused any hash that is not 32 bytes of lowercase hex,
		// so every comparison here is over equal-length inputs — length is
		// ConstantTimeCompare's one leak and the table gives it nothing.
		if subtle.ConstantTimeCompare(stored, sum[:]) == 1 {
			return true
		}
	}
	return false
}

// Drop removes the session with this id — the calling browser's, when the
// caller is /logout — and reports whether there was one to remove. The entry
// is gone from the file, not marked logged out: no other request carries this
// id, so keeping its hash would only keep something to leak. The other
// devices keep their entries and their logins.
func (s *Sessions) Drop(id string) bool {
	if id == "" {
		return false
	}
	sum := sha256.Sum256([]byte(id))

	s.mu.Lock()
	defer s.mu.Unlock()

	entries, err := s.read()
	if err != nil {
		s.warnf("drop session: %v", err)
		return false
	}
	kept := make([]session, 0, len(entries))
	dropped := false
	for _, e := range entries {
		stored, derr := hex.DecodeString(e.Hash)
		if derr == nil && subtle.ConstantTimeCompare(stored, sum[:]) == 1 {
			dropped = true
			continue
		}
		kept = append(kept, e)
	}
	if !dropped {
		return false
	}
	if err := s.write(kept); err != nil {
		// The caller's cookie is being cleared either way; the entry outlives
		// it by at most an expiry, and the write failure is on the record.
		s.warnf("drop session: %v", err)
		return false
	}
	return true
}

// readKept loads the table for a rewrite: the corrupt case becomes the empty
// one with a warning, because a write is about to replace the file anyway, and
// expired entries are dropped — a rewrite is the moment to forget them.
func (s *Sessions) readKept() []session {
	entries, err := s.read()
	if err != nil {
		s.warnf("start over on %s: %v", s.path, err)
		return nil
	}
	now := time.Now().UTC()
	kept := make([]session, 0, len(entries))
	for _, e := range entries {
		if !now.Before(e.Expires) {
			continue
		}
		kept = append(kept, e)
	}
	return kept
}

// read loads and validates sessions.json. A missing file is the empty table.
// Anything else must be what write could have written: one JSON array of
// entries with no unknown fields and a hash that is 32 bytes of lowercase
// hex. Every failure names the file, never an entry.
func (s *Sessions) read() ([]session, error) {
	b, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read sessions %s: %w", s.path, err)
	}

	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var entries []session
	if err := dec.Decode(&entries); err != nil {
		return nil, fmt.Errorf("decode sessions %s: %w", s.path, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("sessions %s holds more than the one JSON array it should", s.path)
	}

	for i, e := range entries {
		if raw, derr := hex.DecodeString(e.Hash); derr != nil || len(raw) != sha256.Size ||
			hex.EncodeToString(raw) != e.Hash {
			return nil, fmt.Errorf("sessions %s: entry %d carries a hash that is not 64 characters of lowercase hex",
				s.path, i)
		}
	}
	return entries, nil
}

// write replaces sessions.json atomically: temp file in the data dir, fsync,
// rename, fsync of the directory. os.CreateTemp is 0600 whatever the umask,
// and the rename carries that mode onto the result.
func (s *Sessions) write(entries []session) error {
	if entries == nil {
		entries = []session{}
	}
	b, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return fmt.Errorf("encode sessions %s: %w", s.path, err)
	}
	b = append(b, '\n')

	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create data dir for %s: %w", s.path, err)
	}
	tmp, err := os.CreateTemp(dir, sessionTempPattern)
	if err != nil {
		return fmt.Errorf("create sessions temp for %s: %w", s.path, err)
	}
	tmpName := tmp.Name()

	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return fmt.Errorf("write sessions temp for %s: %w", s.path, err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return fmt.Errorf("sync sessions temp for %s: %w", s.path, err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("close sessions temp for %s: %w", s.path, err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("rename sessions %s: %w", s.path, err)
	}
	syncDir(dir)
	return nil
}

// syncDir flushes a directory entry so a rename survives a crash. Best
// effort: not every filesystem lets directories be opened for sync. (Same
// bargain as authz's and store's; each package keeps its own copy rather than
// exporting one for the others to borrow.)
func syncDir(dir string) {
	f, err := os.Open(dir)
	if err != nil {
		return
	}
	defer f.Close()
	_ = f.Sync()
}

// hashID is the SHA-256 of a session id, hex: what the table stores and
// Verification compares. The id itself never appears in the file.
func hashID(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])
}
