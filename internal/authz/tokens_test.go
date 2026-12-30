package authz

// Tests for the token table: the shape of a minted token and of tokens.json,
// what verification will and will not accept, the once-a-minute last_used
// gate, the corruption refusal that names the file, and the rule that no log
// line ever carries a token or a hash.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"orc.man/internal/store"
)

// table is a Tokens over a throwaway dir, with its warnings caught.
func table(t *testing.T) (*Tokens, *strings.Builder) {
	t.Helper()
	var caught strings.Builder
	tk := NewTokens(t.TempDir())
	tk.Warn = func(format string, v ...any) {
		fmt.Fprintf(&caught, format+"\n", v...)
	}
	return tk, &caught
}

var tokenShape = regexp.MustCompile(`^orcsk_[A-Za-z0-9_-]{32}$`)

func TestMintPrintsOnceShapeAndStoresOnlyItsHash(t *testing.T) {
	tk, _ := table(t)

	secret, err := tk.Mint("orc.ai", "https://orc.ai/callbacks/orc-man")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if !tokenShape.MatchString(secret) {
		t.Errorf("token %q is not orcsk_ plus 32 base64url characters", secret)
	}

	raw, err := os.ReadFile(tk.path)
	if err != nil {
		t.Fatalf("read tokens.json: %v", err)
	}
	sum := sha256.Sum256([]byte(secret))
	if want := hex.EncodeToString(sum[:]); !strings.Contains(string(raw), want) {
		t.Errorf("tokens.json does not hold the token's SHA-256 hash:\n%s", raw)
	}
	if strings.Contains(string(raw), secret) {
		t.Errorf("tokens.json holds the plaintext token:\n%s", raw)
	}

	info, err := os.Stat(tk.path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("tokens.json mode = %#o, want 0600", perm)
	}

	list, err := tk.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("Load returned %d tokens, want 1", len(list))
	}
	got := list[0]
	if got.Name != "orc.ai" || got.Callback != "https://orc.ai/callbacks/orc-man" {
		t.Errorf("entry = %+v, want the name and callback minted with", got)
	}
	if got.Created.IsZero() {
		t.Error("created is zero; the mint stamps it")
	}
	if !got.LastUsed.IsZero() {
		t.Error("a fresh token already has last_used, before anyone used it")
	}

	// The file is the JSON this package reads back, and on the day a token is
	// minted it holds four facts and no more: name, hash, callback, created.
	// No plaintext field exists to hold a secret, and last_used is absent until
	// there is a use to record — a stamp of 0001-01-01 would be the file
	// claiming a token was used when it never was.
	assertFields(t, raw, "name", "hash", "callback", "created")

	// The fifth field appears with the first verification, and it is the stamp.
	if _, err := tk.Verify(secret); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	raw, err = os.ReadFile(tk.path)
	if err != nil {
		t.Fatalf("read tokens.json after use: %v", err)
	}
	assertFields(t, raw, "name", "hash", "callback", "created", "last_used")
}

// assertFields checks that a tokens.json holds exactly these keys in its one
// entry: every one of them, and nothing beside them.
func assertFields(t *testing.T, raw []byte, want ...string) {
	t.Helper()
	var decoded []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("tokens.json is not a JSON array: %v", err)
	}
	if len(decoded) != 1 {
		t.Fatalf("tokens.json holds %d entries, want the one minted", len(decoded))
	}
	have := map[string]bool{}
	for k := range decoded[0] {
		have[k] = true
	}
	for _, k := range want {
		if !have[k] {
			t.Errorf("tokens.json entry lacks %q; fields: %v", k, keysOf(decoded[0]))
		}
		delete(have, k)
	}
	for k := range have {
		t.Errorf("tokens.json entry carries the field %q, want only %v", k, want)
	}
}

// keysOf spells out an entry's fields for a failure message, so a reader of
// the test output sees what the file held rather than a map's address.
func keysOf(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// Two mints are two tokens even under one name, or owner strings and revoke
// would address two subjects at once.
func TestMintRefusesANameThatIsTaken(t *testing.T) {
	tk, _ := table(t)
	if _, err := tk.Mint("orc.ai", ""); err != nil {
		t.Fatalf("first Mint: %v", err)
	}
	_, err := tk.Mint("orc.ai", "https://elsewhere.example/cb")
	if !errors.Is(err, ErrNameTaken) {
		t.Fatalf("second Mint = %v, want ErrNameTaken", err)
	}
	if !strings.Contains(err.Error(), "orc.ai") {
		t.Errorf("error %q does not name the taken name", err)
	}

	list, err := tk.Load()
	if err != nil || len(list) != 1 {
		t.Fatalf("Load after refusal = %+v, %v: want the one original token", list, err)
	}
}

func TestMintRefusesNamesItCannotRoundTrip(t *testing.T) {
	tk, _ := table(t)
	for _, name := range []string{"", "Orc.AI", "with space", "a:b", "tok/en", strings.Repeat("n", 65), "döt"} {
		if _, err := tk.Mint(name, ""); !errors.Is(err, ErrInvalidName) {
			t.Errorf("Mint(%q) = %v, want ErrInvalidName", name, err)
		}
	}
	// A refused mint leaves no table behind at all.
	if _, err := os.Stat(tk.path); !os.IsNotExist(err) {
		t.Errorf("a mint that never minted wrote %s anyway", tk.path)
	}
	// The names that must work do, including the source's own spelling.
	if _, err := tk.Mint("orc.ai", ""); err != nil {
		t.Errorf("Mint(orc.ai): %v", err)
	}
}

func TestMintRefusesCallbacksThatAreNotURLs(t *testing.T) {
	tk, _ := table(t)
	for _, cb := range []string{"not a url", "/just/a/path", "ftp://example.org/cb", "//example.org/cb"} {
		if _, err := tk.Mint("src", cb); !errors.Is(err, ErrInvalidCallback) {
			t.Errorf("Mint callback %q = %v, want ErrInvalidCallback", cb, err)
		}
	}
	if _, err := tk.Mint("src", "https://orc.ai/cb"); err != nil {
		t.Errorf("http(s) callback refused: %v", err)
	}
	if _, err := tk.Mint("src2", ""); err != nil {
		t.Errorf("no callback refused: %v", err)
	}
}

func TestVerifyReturnsSubjectForItsOwnToken(t *testing.T) {
	tk, _ := table(t)
	secret, err := tk.Mint("orc.ai", "")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}

	subject, err := tk.Verify(secret)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if want := store.TokenAuthorPrefix + "orc.ai"; subject != want {
		t.Errorf("subject = %q, want %q", subject, want)
	}
}

// Empty, wrong, right-length-wrong, and a valid token with one character
// changed: nobody, every time, and no error — an unknown token is not a
// storage failure, and the API behind this gives them all one answer.
func TestVerifyNobodyForEverythingElse(t *testing.T) {
	tk, _ := table(t)
	secret, err := tk.Mint("orc.ai", "")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}

	alt := byte('A')
	if secret[len(secret)-1] == 'A' {
		alt = 'B'
	}
	nearMiss := secret[:len(secret)-1] + string(alt)
	for _, bad := range []string{
		"",
		"  ",
		secret + "x",
		nearMiss,
		"orcsk_" + strings.Repeat("Q", 32),
		strings.TrimPrefix(secret, tokenPrefix), // the same entropy without the prefix
		"orcsk_" + strings.Repeat("!", 32),      // not base64url at all
	} {
		subject, err := tk.Verify(bad)
		if err != nil {
			t.Errorf("Verify(%q) error = %v, want nobody and no error", bad, err)
		}
		if subject != "" {
			t.Errorf("Verify(%q) = %q, want nobody", bad, subject)
		}
	}
}

// A revoked token verifies as nobody immediately — from the same process that
// minted it and, because every verification reads the file afresh, from a
// second Tokens over the same directory, which is what a running server is
// when a human runs `orc.man token revoke` beside it.
func TestRevokeTakesEffectImmediatelyAndAcrossProcesses(t *testing.T) {
	dir := t.TempDir()
	tk := NewTokens(dir)
	secret, err := tk.Mint("orc.ai", "")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	keep := NewTokens(dir) // stands in for the running server

	if err := tk.Revoke("orc.ai"); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if subject, err := keep.Verify(secret); subject != "" || err != nil {
		t.Errorf("revoked token still verifies as %q (%v)", subject, err)
	}
	if _, err := tk.Verify(secret); err != nil {
		t.Errorf("Verify after revoke: %v", err)
	}

	// The entry is gone from the file, not marked deleted.
	if err := tk.Revoke("orc.ai"); !errors.Is(err, ErrNoSuchToken) {
		t.Errorf("second Revoke = %v, want ErrNoSuchToken", err)
	}
	raw, err := os.ReadFile(tk.path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if strings.Contains(string(raw), "orc.ai") {
		t.Errorf("revoked entry still in tokens.json:\n%s", raw)
	}
}

func TestRevokeOfAnUnknownNameNamesIt(t *testing.T) {
	tk, _ := table(t)
	if _, err := tk.Mint("orc.ai", ""); err != nil {
		t.Fatalf("Mint: %v", err)
	}
	err := tk.Revoke("nobody")
	if !errors.Is(err, ErrNoSuchToken) {
		t.Fatalf("Revoke(nobody) = %v, want ErrNoSuchToken", err)
	}
	if !strings.Contains(err.Error(), "nobody") {
		t.Errorf("error %q does not name the refused token", err)
	}
}

// The minute gate: a chatty source authenticating over and over rewrites the
// file once, and then not again until a minute has passed on its own stamp.
func TestLastUsedIsWrittenAtMostOnceAMinute(t *testing.T) {
	tk, _ := table(t)
	secret, err := tk.Mint("orc.ai", "")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}

	if _, err := tk.Verify(secret); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	first := readEntry(t, tk)
	if first.LastUsed.IsZero() {
		t.Fatal("first use did not stamp last_used")
	}

	for range 50 {
		if _, err := tk.Verify(secret); err != nil {
			t.Fatalf("Verify: %v", err)
		}
	}
	if got := readEntry(t, tk); !got.LastUsed.Equal(first.LastUsed) {
		t.Errorf("50 verifies in a row moved last_used from %v to %v", first.LastUsed, got.LastUsed)
	}

	// Turn the clock back by rewriting the stamp by hand: the next use is then
	// over its minute, and stamps again.
	old := first
	old.LastUsed = time.Now().UTC().Add(-2 * time.Minute)
	writeEntries(t, tk, []entry{old})
	if _, err := tk.Verify(secret); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if got := readEntry(t, tk); !got.LastUsed.After(old.LastUsed) {
		t.Errorf("last_used = %v, want it past the two-minute-old stamp", got.LastUsed)
	}
}

// A minute of chatter from token A must not stop token B's first use from
// being stamped: the gate is per token.
func TestLastUsedGateIsPerToken(t *testing.T) {
	tk, _ := table(t)
	a, err := tk.Mint("a", "")
	if err != nil {
		t.Fatalf("Mint a: %v", err)
	}
	b, err := tk.Mint("b", "")
	if err != nil {
		t.Fatalf("Mint b: %v", err)
	}

	if _, err := tk.Verify(a); err != nil {
		t.Fatalf("Verify a: %v", err)
	}
	if _, err := tk.Verify(b); err != nil {
		t.Fatalf("Verify b: %v", err)
	}
	list, err := tk.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	used := map[string]bool{}
	for _, tok := range list {
		used[tok.Name] = !tok.LastUsed.IsZero()
	}
	if !used["a"] || !used["b"] {
		t.Errorf("last_used = %v, want both tokens stamped", used)
	}
}

// A corrupt tokens.json is reported naming the file, and every way into the
// table refuses on it: the server's start check, and — so a corrupt file can
// never serve traffic — verification.
func TestCorruptTokensJSONFailsNamingTheFile(t *testing.T) {
	corrupts := map[string]string{
		"prose":           "not json at all",
		"plaintext token": jsonEntryLine(t, entry{Name: "orc.ai", Hash: "orcsk_notahash"}),
		"short hash":      jsonEntryLine(t, entry{Name: "orc.ai", Hash: "deadbeef"}),
		"unknown field":   `[{"name":"orc.ai","hash":"` + strings.Repeat("a", 64) + `","secret":"shh"}]`,
		"duplicate names": `[{"name":"a","hash":"` + strings.Repeat("a", 64) + `"},` +
			`{"name":"a","hash":"` + strings.Repeat("b", 64) + `"}]`,
		"empty name":       `[{"name":"","hash":"` + strings.Repeat("a", 64) + `"}]`,
		"two values":       `[] []`,
		"trailing garbage": `[] nonsense`,
		"object not array": `{"tokens":[]}`,
	}
	for name, body := range corrupts {
		tk, _ := table(t)
		if err := os.WriteFile(tk.path, []byte(body), 0o600); err != nil {
			t.Fatalf("write corrupt %s: %v", name, err)
		}
		if _, err := tk.Load(); err == nil {
			t.Errorf("corrupt table (%s) loaded without error", name)
		} else if !strings.Contains(err.Error(), tk.path) {
			t.Errorf("corruption error (%s) = %q does not name the file %s", name, err, tk.path)
		}
		if _, err := tk.Verify(tokenPrefix + strings.Repeat("x", 32)); err == nil {
			t.Errorf("corrupt table (%s) verified anyway", name)
		}
		if _, err := tk.Mint("fresh", ""); err == nil {
			t.Errorf("corrupt table (%s) took a mint anyway", name)
		}
		if err := tk.Revoke("fresh"); err == nil {
			t.Errorf("corrupt table (%s) took a revoke anyway", name)
		}
	}
}

// A token that has never been used carries no last_used at all, and one whose
// file still spells it as the zero time — the shape written before the field
// learned omitzero — is read as the same never-used token. A table on disk is
// never rewritten just because a new orc.man started reading it.
func TestUnusedTokenCarriesNoStampAndALegacyZeroStampStillReads(t *testing.T) {
	tk, _ := table(t)
	secret, err := tk.Mint("orc.ai", "")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	raw, err := os.ReadFile(tk.path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if strings.Contains(string(raw), "last_used") {
		t.Errorf("a never-used token's file carries a last_used:\n%s", raw)
	}

	legacy := strings.Replace(string(raw), `"created"`,
		`"last_used":"0001-01-01T00:00:00Z","created"`, 1)
	writeRaw(t, tk, legacy)

	list, err := tk.Load()
	if err != nil || len(list) != 1 {
		t.Fatalf("Load of a legacy table = %+v, %v", list, err)
	}
	if !list[0].LastUsed.IsZero() {
		t.Errorf("legacy zero stamp read as %v, want never used", list[0].LastUsed)
	}
	if subject, err := tk.Verify(secret); err != nil || subject != "token:orc.ai" {
		t.Errorf("Verify over a legacy table = %q, %v", subject, err)
	}
	// And the next stamp is now, not year 1.
	if got := readEntry(t, tk); got.LastUsed.IsZero() {
		t.Error("a use over a legacy table left last_used zero")
	}
}

// writeRaw puts a hand-written table on disk, for shapes this package would
// not write itself but must still read.
func writeRaw(t *testing.T, tk *Tokens, body string) {
	t.Helper()
	tk.mu.Lock()
	defer tk.mu.Unlock()
	if err := os.WriteFile(tk.path, []byte(body), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
}

// A file that is not there is the empty table: a server starts before the
// first token is minted, and Load says nobody and no error.
func TestMissingTableIsEmpty(t *testing.T) {
	tk, _ := table(t)
	list, err := tk.Load()
	if err != nil || len(list) != 0 {
		t.Errorf("Load with no file = %+v, %v; want empty and no error", list, err)
	}
	if subject, err := tk.Verify(tokenPrefix + strings.Repeat("x", 32)); subject != "" || err != nil {
		t.Errorf("Verify with no file = %q, %v; want nobody and no error", subject, err)
	}
}

// Minting into a data dir that does not exist yet creates it, private.
func TestMintCreatesTheDataDirPrivate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	tk := NewTokens(dir)
	if _, err := tk.Mint("orc.ai", ""); err != nil {
		t.Fatalf("Mint: %v", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Errorf("data dir mode = %#o, want 0700", perm)
	}
}

// Nothing this package warns about ever carries a token or a hash: the lines
// are about the file and the names in it.
func TestWarningsCarryNoTokenAndNoHash(t *testing.T) {
	tk, caught := table(t)
	secret, err := tk.Mint("orc.ai", "")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	sum := sha256.Sum256([]byte(secret))
	hash := hex.EncodeToString(sum[:])

	// Honest use warns nothing: a good token, a bad one, no lines.
	if subject, err := tk.Verify(secret); err != nil || subject == "" {
		t.Fatalf("Verify = %q, %v", subject, err)
	}
	if _, err := tk.Verify("orcsk_wrong_wrong_wrong_wrong_wron"); err != nil {
		t.Fatalf("Verify wrong: %v", err)
	}
	if caught.String() != "" {
		t.Fatalf("clean use warned:\n%s", caught.String())
	}

	// A last_used touch that cannot land: wind the stamp back two minutes so
	// the next use wants to write, then make the data dir unwritable. The
	// file still reads, the rename cannot rename; the token must still
	// authenticate — a lost minute of timestamps is not the caller's fault —
	// and the warning line may name the token's name and the file, nothing
	// else.
	//
	// That refusal is a permission one, and root is not refused: a directory at 0500
	// renames fine for uid 0, so in the image build - where the gate runs as root -
	// the touch lands, nothing is warned, and this half of the test reports a failure
	// of the code rather than of the premise. The clean half above runs everywhere.
	if os.Geteuid() == 0 {
		t.Skip("the unwritable directory is a refusal root does not take")
	}

	e := readEntry(t, tk)
	e.LastUsed = time.Now().UTC().Add(-2 * time.Minute)
	writeEntries(t, tk, []entry{e})
	dir := filepath.Dir(tk.path)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("chmod %s: %v", dir, err)
	}
	defer os.Chmod(dir, 0o700)

	if subject, err := tk.Verify(secret); subject != "token:orc.ai" || err != nil {
		t.Errorf("Verify with a failed touch = %q, %v; want the token still accepted", subject, err)
	}
	line := caught.String()
	if line == "" {
		t.Error("a last_used touch that could not land warned about nothing")
	}
	if strings.Contains(line, secret) || strings.Contains(line, hash) {
		t.Errorf("warnings carry the token or its hash:\n%s", line)
	}
}

// MayWrite is the ownership rule: subject equals owner, the empty owner is
// app's, and an empty subject writes nothing.
func TestMayWrite(t *testing.T) {
	cases := []struct {
		subject, owner string
		want           bool
		why            string
	}{
		{"token:orc.ai", "token:orc.ai", true, "its own conversation"},
		{"token:orc.ai", "token:other", false, "another token's"},
		{"token:orc.ai", "app", false, "the person's"},
		{"token:orc.ai", "", false, "an unowned (so app's) conversation"},
		{"", "", false, "nobody authenticated"},
		{"", "token:orc.ai", false, "nobody authenticated into a source conversation"},
		{"app", "app", true, "the person's own (no source subject is ever app)"},
	}
	for _, tc := range cases {
		if got := MayWrite(tc.subject, tc.owner); got != tc.want {
			t.Errorf("MayWrite(%q, %q) = %v, want %v (%s)", tc.subject, tc.owner, got, tc.want, tc.why)
		}
	}
}

// The table under concurrency: a server verifying a chatty token from several
// goroutines must not race itself into a corrupt file or a lost token.
// (The real bar is `devenv shell check`'s -race; this is the same workload.)
func TestConcurrentVerifiesKeepTheTableReadable(t *testing.T) {
	tk, _ := table(t)
	secret, err := tk.Mint("orc.ai", "")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}

	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				if subject, err := tk.Verify(secret); err != nil || subject != "token:orc.ai" {
					t.Errorf("Verify = %q, %v", subject, err)
					return
				}
			}
		}()
	}
	wg.Wait()

	list, err := tk.Load()
	if err != nil || len(list) != 1 || list[0].Name != "orc.ai" {
		t.Errorf("after concurrent use the table is %+v, %v; want the one token still readable", list, err)
	}
}

// readEntry reads the one entry of the table directly, bypassing Load, so the
// last_used tests can see exactly what is on disk.
func readEntry(t *testing.T, tk *Tokens) entry {
	t.Helper()
	entries, err := tk.read()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("table has %d entries, want 1", len(entries))
	}
	return entries[0]
}

// writeEntries replaces the table directly: the tests turn the clock by hand,
// and only this package's own writer knows the format.
func writeEntries(t *testing.T, tk *Tokens, entries []entry) {
	t.Helper()
	tk.mu.Lock()
	defer tk.mu.Unlock()
	if err := tk.write(entries); err != nil {
		t.Fatalf("write: %v", err)
	}
}

// jsonEntryLine marshals one entry as the file would hold it, for the corrupt
// table cases that need a nearly-valid entry.
func jsonEntryLine(t *testing.T, e entry) string {
	t.Helper()
	b, err := json.Marshal([]entry{e})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(b)
}
