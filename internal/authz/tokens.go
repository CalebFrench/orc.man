// Package authz is the trust boundary the source feature sits behind: the API
// tokens a source authenticates with, and what those tokens own.
//
// A token is a secret string — `orcsk_` plus 32 base64url characters from
// crypto/rand — handed out once by Mint and never stored: tokens.json under the
// data dir holds its SHA-256 hash next to the name, the callback and the
// timestamps. Verification hashes what was presented and compares it against
// every stored hash with subtle.ConstantTimeCompare, so neither the comparison
// nor any log line can tell an attacker where a wrong token first differs.
//
// The file is read afresh on every verification and written by orc.man's token
// subcommands, which never take the data dir's lock: minting is the thing you
// do while the server runs, and a revoke takes effect on the server's next
// request rather than at its next start. Writes go through the same
// temp-plus-rename as meta.json, so a reader sees the old set or the new one
// and never a mix. That also means a token command racing the server's
// once-a-minute last_used touch loses exactly one write and never corrupts the
// file. Usually the lost write is a stale minute on a timestamp. Once in a long
// while it is a mint that landed between the server's read and its rename, and
// the failure mode is then a lost secret rather than a stale field: the token
// was printed once and is not in the table. `token list` is how to notice, and
// minting the name again is the cure — the raced mint left nothing behind, so
// the name is free. At one box's scale that is the acceptable failure; anyone
// extending this file should know what that race costs before removing it.
//
// Nothing here speaks HTTP. The server extracts the bearer token, calls
// Verify, and answers every failure the same way; this package says who a
// token is, or nobody.
//
// Errors from this package name the tokens file, because that is the thing a
// human can act on, and never a token or a hash: a failed read wraps an os
// error whose path is under the data dir, which is for a log line the same way
// store's path-quotes are.
package authz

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
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"orc.man/internal/store"
)

const (
	// tokenFileName is the token table inside data_dir. One file, because the
	// set is small, read whole on every verification, and replaced whole.
	tokenFileName = "tokens.json"

	// tokenTempPattern names the temp file a tokens.json rewrite goes through,
	// in the data dir itself so the rename never crosses a filesystem.
	tokenTempPattern = tokenFileName + ".tmp-*"

	// tokenPrefix is the public face of the format: it tells a reader (and a
	// secret scanner) what kind of secret this is. It is not a check of
	// anything secret — verification hashes the whole string, prefix included.
	tokenPrefix = "orcsk_"

	// secretBytes is the entropy behind a token: 24 bytes are exactly 32
	// base64url characters with no padding, the length the ticket names.
	secretBytes = 24

	// lastUsedMinInterval is how often one token's last_used may be rewritten:
	// a chatty source authenticating ten times a second must not rewrite
	// tokens.json ten times a second to record that it is talking.
	lastUsedMinInterval = time.Minute
)

// tokenNamePattern is what a token name may be: a-z, 0-9, dot, dash and
// underscore, at most 64 characters. Names go into meta.owner and entry.author
// behind a "token:" prefix, so they stay to characters that survive every
// place those strings are read back.
var tokenNamePattern = regexp.MustCompile(`^[a-z0-9._-]{1,64}$`)

// The errors below are what a caller branches on. Mint and Revoke also fail
// with plain storage failures that name the tokens file; these are the
// refusals that are the caller's mistake rather than the disk's.
var (
	// ErrInvalidName is returned by Mint for a name outside tokenNamePattern.
	ErrInvalidName = errors.New("invalid token name")
	// ErrInvalidCallback is returned by Mint for a callback that is not an
	// absolute http(s) URL. An empty callback is not invalid, it is none.
	ErrInvalidCallback = errors.New("invalid callback URL")
	// ErrNameTaken is returned by Mint when a token already answers to the
	// name; names are what list, revoke and meta.owner speak, so two tokens
	// may not share one.
	ErrNameTaken = errors.New("token name already taken")
	// ErrNoSuchToken is returned by Revoke for a name the file does not hold.
	ErrNoSuchToken = errors.New("no token with that name")
)

// entry is one line of tokens.json: the token's public record beside its hash.
// The plaintext is not among these fields and never will be — Hash is the only
// trace of the secret the file carries.
//
// LastUsed is omitted, not zeroed, while a token has never been used: omitempty
// never fires on a time.Time — a struct is never "empty" to encoding/json — so
// the tag is omitzero. Without it every tokens.json would stamp year 1 for a
// token that has no last use, and the file would be asserting something that is
// not true. read accepts a stamp and its absence alike, so a table written
// before this is still a table it can serve on.
type entry struct {
	Name     string    `json:"name"`
	Hash     string    `json:"hash"`
	Callback string    `json:"callback,omitempty"`
	Created  time.Time `json:"created"`
	LastUsed time.Time `json:"last_used,omitzero"`
}

// Token is a token's record minus its hash: what `orc.man token list` shows and
// no path to the secret.
type Token struct {
	Name     string
	Callback string
	Created  time.Time
	LastUsed time.Time
}

// Tokens is the token table of one data dir.
//
// The zero value is not usable; call NewTokens. A Tokens is safe for
// concurrent use: every read and write of the file runs under one mutex, so
// two verifications touching last_used at once cannot interleave a rewrite.
// The other writer of the file is another orc.man process running the token
// subcommands, which this package does not and cannot lock; see the package
// comment for why losing that race is acceptable.
type Tokens struct {
	// Warn receives one line per storage failure on a path that must still
	// answer: a last_used touch that did not land, for instance, costs a
	// timestamp and not the request. Defaults to log.Printf; set it (tests, or
	// a caller with its own logger) after NewTokens and before use. It is
	// never handed a token or a hash — the lines here are about the file.
	Warn func(format string, v ...any)

	path string // <data_dir>/tokens.json
	mu   sync.Mutex
}

// NewTokens returns the token table stored at <dataDir>/tokens.json. The file
// need not exist yet: a data dir with no tokens is one with an empty table,
// not a broken one.
func NewTokens(dataDir string) *Tokens {
	return &Tokens{path: filepath.Join(dataDir, tokenFileName)}
}

func (t *Tokens) warnf(format string, v ...any) {
	if t.Warn != nil {
		t.Warn(format, v...)
		return
	}
	log.Printf(format, v...)
}

// Load returns every token in the table, sorted by name. No file is an empty
// table, not an error: the server starts before the first token is minted. A
// file that is there must be one this package would write — an array of
// entries, no unknown fields, one name and a well-shaped hash each — and
// anything else is corruption, reported with the file's path so a start can
// refuse and a human knows which file to fix.
func (t *Tokens) Load() ([]Token, error) {
	entries, err := t.read()
	if err != nil {
		return nil, err
	}
	out := make([]Token, 0, len(entries))
	for _, e := range entries {
		out = append(out, Token{Name: e.Name, Callback: e.Callback, Created: e.Created, LastUsed: e.LastUsed})
	}
	slices.SortFunc(out, func(a, b Token) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// Mint creates a token called name — optionally pointing at callback, which
// storage only keeps for whoever delivers answers later — and returns its
// plaintext. That return is the plaintext's only exit: the file gets the
// SHA-256 hash, and nothing in this program prints or logs the secret again.
//
// A name is unique, because owner strings and the CLI address tokens by name.
// The callback must be an absolute http(s) URL so a typo cannot sit in it
// until the one delivery that needed it fails.
func (t *Tokens) Mint(name, callback string) (string, error) {
	if !tokenNamePattern.MatchString(name) {
		return "", fmt.Errorf("%w %q: use 1-64 characters from a-z, 0-9, dot, dash and underscore",
			ErrInvalidName, name)
	}
	if err := checkCallback(callback); err != nil {
		return "", err
	}

	secret, err := newSecret()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(secret))

	t.mu.Lock()
	defer t.mu.Unlock()

	entries, err := t.read()
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		if e.Name == name {
			return "", fmt.Errorf("%w: %s", ErrNameTaken, name)
		}
	}
	entries = append(entries, entry{
		Name:     name,
		Hash:     hex.EncodeToString(sum[:]),
		Callback: callback,
		Created:  time.Now().UTC(),
	})
	if err := t.write(entries); err != nil {
		return "", err
	}
	return secret, nil
}

// Revoke removes the token called name, so a later request with it
// authenticates as nobody. The entry is gone from the file, not marked
// deleted: there is no un-revoke, and a stale hash sitting in the table would
// only be there to leak.
func (t *Tokens) Revoke(name string) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	entries, err := t.read()
	if err != nil {
		return err
	}
	kept := entries[:0]
	for _, e := range entries {
		if e.Name != name {
			kept = append(kept, e)
		}
	}
	if len(kept) == len(entries) {
		return fmt.Errorf("%w: %s", ErrNoSuchToken, name)
	}
	return t.write(kept)
}

// Verify reports the subject a presented token authenticates as: the string
// "token:<name>", which is exactly what goes into meta.owner and entry.author.
// A token that is empty, malformed, unknown or revoked returns the empty
// subject and no error — those are the same answer, and the API behind this
// one answers all of them the same way. A non-nil error is a storage failure:
// the file could not be read or is corrupt, which is not the presenter's
// fault but still authenticates nobody.
//
// The comparison is over hashes and constant-time: the presented token is
// hashed, and every stored hash is compared without early exit, so the time
// this takes says nothing about how close a wrong token was. The load is read
// afresh, which is what makes a revoke from a second orc.man process take
// effect on the server's next request.
//
// When the token is good, its last_used is stamped if the one on file is older
// than lastUsedMinInterval — or if the minute gate cannot be trusted to have
// run at all, which is what a zero last_used is after a fresh mint or a
// restart. A failed stamp is warned about and does not refuse the request: the
// token verified, and losing a timestamp minute is not the caller's problem.
func (t *Tokens) Verify(presented string) (string, error) {
	if !strings.HasPrefix(presented, tokenPrefix) {
		return "", nil
	}
	sum := sha256.Sum256([]byte(presented))

	t.mu.Lock()
	defer t.mu.Unlock()

	entries, err := t.read()
	if err != nil {
		return "", err
	}

	idx := -1
	for i := range entries {
		// read() has already refused any entry whose hash is not 32 bytes of
		// lowercase hex, so every comparison here is over equal-length inputs
		// — ConstantTimeCompare's one leak is length, and the table gives it
		// nothing.
		stored, derr := hex.DecodeString(entries[i].Hash)
		if derr != nil {
			continue
		}
		if subtle.ConstantTimeCompare(stored, sum[:]) == 1 {
			idx = i
		}
	}
	if idx < 0 {
		return "", nil
	}

	now := time.Now().UTC()
	if now.Sub(entries[idx].LastUsed) >= lastUsedMinInterval {
		entries[idx].LastUsed = now
		if err := t.write(entries); err != nil {
			t.warnf("record last use of token %s: %v", entries[idx].Name, err)
		}
	}
	return store.TokenAuthorPrefix + entries[idx].Name, nil
}

// MayWrite reports whether the authenticated subject may append to a
// conversation whose meta records owner. The rule is ownership, plainly: the
// subject equals the owner, and an owner of "" is app's own, because Create
// defaults an empty one that way. A source's subject is always "token:<name>",
// so this refuses a source writing to a conversation the person started, and
// to any other source's; an empty subject writes nothing anywhere.
func MayWrite(subject, owner string) bool {
	if owner == "" {
		owner = store.AuthorApp
	}
	return subject != "" && subject == owner
}

// newSecret draws a fresh token: the prefix, plus 24 crypto/rand bytes in
// unpadded base64url, which is exactly 32 characters.
func newSecret() (string, error) {
	raw := make([]byte, secretBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generate token: %w", err)
	}
	return tokenPrefix + base64.RawURLEncoding.EncodeToString(raw), nil
}

// checkCallback accepts "" (no callback) or an absolute http(s) URL, and
// refuses anything else. The callback is where an answer is later POSTed, so
// "not-a-url" would fail at delivery time, far from the mint that typed it.
func checkCallback(cb string) error {
	if cb == "" {
		return nil
	}
	u, err := url.Parse(cb)
	if err != nil || !u.IsAbs() || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("%w %q: want an absolute http or https URL", ErrInvalidCallback, cb)
	}
	return nil
}

// read loads and validates tokens.json. A missing file is the empty table.
// Anything else must be what write could have written: one JSON array of
// entries with no unknown fields, names that match tokenNamePattern, unique
// names, and a hash that is 32 bytes of lowercase hex. Every failure names the
// file, because "the token table is broken, here is which file" is the whole
// message a start needs and the whole message a human can act on.
func (t *Tokens) read() ([]entry, error) {
	b, err := os.ReadFile(t.path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read tokens %s: %w", t.path, err)
	}

	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var entries []entry
	if err := dec.Decode(&entries); err != nil {
		return nil, fmt.Errorf("decode tokens %s: %w", t.path, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("tokens %s holds more than the one JSON array it should", t.path)
	}

	seen := make(map[string]bool, len(entries))
	for i, e := range entries {
		if !tokenNamePattern.MatchString(e.Name) {
			return nil, fmt.Errorf("tokens %s: entry %d carries the name %q, which is not one",
				t.path, i, e.Name)
		}
		if seen[e.Name] {
			return nil, fmt.Errorf("tokens %s: two entries answer to the name %s", t.path, e.Name)
		}
		seen[e.Name] = true
		if raw, derr := hex.DecodeString(e.Hash); derr != nil || len(raw) != sha256.Size ||
			hex.EncodeToString(raw) != e.Hash {
			// The entry is named, never its hash: the point of storing a hash
			// is that it does not travel, log lines included.
			return nil, fmt.Errorf("tokens %s: entry %s carries a hash that is not 64 characters of lowercase hex",
				t.path, e.Name)
		}
	}
	return entries, nil
}

// write replaces tokens.json atomically: temp file in the data dir, fsync,
// rename, fsync of the directory, so a reader — this process's next
// verification, or a token command — sees the old table or the new one. The
// temp file comes from os.CreateTemp, which is 0600 whatever the umask, and
// the rename carries that mode onto the result: tokens.json is 0600 because
// hashes are worth keeping to the owner even when the file is not the secret.
func (t *Tokens) write(entries []entry) error {
	if entries == nil {
		entries = []entry{}
	}
	b, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return fmt.Errorf("encode tokens %s: %w", t.path, err)
	}
	b = append(b, '\n')

	dir := filepath.Dir(t.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create data dir for %s: %w", t.path, err)
	}
	tmp, err := os.CreateTemp(dir, tokenTempPattern)
	if err != nil {
		return fmt.Errorf("create tokens temp for %s: %w", t.path, err)
	}
	tmpName := tmp.Name()

	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return fmt.Errorf("write tokens temp for %s: %w", t.path, err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return fmt.Errorf("sync tokens temp for %s: %w", t.path, err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("close tokens temp for %s: %w", t.path, err)
	}
	if err := os.Rename(tmpName, t.path); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("rename tokens %s: %w", t.path, err)
	}
	syncDir(dir)
	return nil
}

// syncDir flushes a directory entry so a rename survives a crash. Best
// effort: not every filesystem lets directories be opened for sync. (Same
// bargain as store's; this package takes its own copy rather than exporting
// one package's helper for the other to borrow.)
func syncDir(dir string) {
	f, err := os.Open(dir)
	if err != nil {
		return
	}
	defer f.Close()
	_ = f.Sync()
}
