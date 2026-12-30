package main

// Tests for `orc.man token mint|list|revoke`: the mint prints its token once
// and once only, the list shows the four recorded facts and never a secret,
// revoke lands against a running server's data dir, and none of the three
// takes the serve lock — minting is exactly what you do while the server
// runs. The serve-side half of the story, a corrupt tokens.json refusing the
// start, is here too, because refusing at start is the same file's job.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"orc.man/internal/authz"
	"orc.man/internal/config"
)

var cliTokenShape = regexp.MustCompile(`^orcsk_[A-Za-z0-9_-]{32}$`)

// dataDirConfig is a configuration whose data dir is a throwaway directory —
// the same field precedence the real commands run on, just aimed at a test.
func dataDirConfig(t *testing.T) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.Server.DataDir = filepath.Join(t.TempDir(), "orc.man")
	cfg.Router.BaseURL = noRouter(t) // these tests are about the token table; the router stays out
	return cfg
}

func TestTokenMintPrintsTheTokenOnce(t *testing.T) {
	cfg := dataDirConfig(t)

	var out strings.Builder
	if err := runWithOutput(&out, append(configArgs(t, cfg), "token", "mint", "orc.ai")); err != nil {
		t.Fatalf("token mint: %v", err)
	}
	line := out.String()
	if strings.Count(line, "\n") != 1 {
		t.Errorf("mint printed %q, want one line ending in a newline", line)
	}
	printed := strings.TrimSpace(line)
	if !cliTokenShape.MatchString(printed) {
		t.Errorf("printed %q, want orcsk_ plus 32 base64url characters", printed)
	}

	// The printed token is the one the table authenticates: nothing else
	// was minted and the file holds only its hash.
	tokens := authz.NewTokens(cfg.Server.DataDir)
	subject, err := tokens.Verify(printed)
	if err != nil || subject != "token:orc.ai" {
		t.Errorf("the printed token does not verify: %q, %v", subject, err)
	}
	if list, err := tokens.Load(); err != nil || len(list) != 1 {
		t.Fatalf("Load = %+v, %v; want exactly one token", list, err)
	}

	raw, err := os.ReadFile(filepath.Join(cfg.Server.DataDir, "tokens.json"))
	if err != nil {
		t.Fatalf("read tokens.json: %v", err)
	}
	if strings.Contains(string(raw), printed) {
		t.Errorf("tokens.json holds the plaintext:\n%s", raw)
	}
	sum := sha256.Sum256([]byte(printed))
	if want := hex.EncodeToString(sum[:]); !strings.Contains(string(raw), want) {
		t.Errorf("tokens.json does not hold the hash:\n%s", raw)
	}
	info, err := os.Stat(filepath.Join(cfg.Server.DataDir, "tokens.json"))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("tokens.json mode = %#o, want 0600", perm)
	}

	// The token appears nowhere else in what the command wrote.
	if rest := strings.ReplaceAll(line, printed+"\n", ""); rest != "" {
		t.Errorf("mint printed besides the token: %q", rest)
	}
}

func TestTokenMintTakesACallbackInEitherSpelling(t *testing.T) {
	for _, args := range [][]string{
		{"token", "mint", "orc.ai", "-callback", "https://orc.ai/cb"},
		{"token", "mint", "orc.ai", "-callback=https://orc.ai/cb"},
		{"token", "mint", "-callback", "https://orc.ai/cb", "orc.ai"},
	} {
		cfg := dataDirConfig(t)
		var out strings.Builder
		if err := runWithOutput(&out, append(configArgs(t, cfg), args...)); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		list, err := authz.NewTokens(cfg.Server.DataDir).Load()
		if err != nil || len(list) != 1 {
			t.Fatalf("%v: Load = %+v, %v", args, list, err)
		}
		if list[0].Callback != "https://orc.ai/cb" {
			t.Errorf("%v: callback = %q, want https://orc.ai/cb", args, list[0].Callback)
		}
	}

	for _, args := range [][]string{
		{"token", "mint", "orc.ai", "-callback"},
		{"token", "mint", "orc.ai", "-bogus"},
		{"token", "mint", "one", "two"},
		{"token", "mint"},
		{"token", "mint", "Orc.AI"},
		{"token", "mint", "orc.ai", "-callback", "not-a-url"},
	} {
		cfg := dataDirConfig(t)
		err := runWithOutput(io.Discard, append(configArgs(t, cfg), args...))
		if err == nil {
			t.Errorf("%v was accepted, want refusal", args)
		}
	}
}

func TestTokenListShowsTheFactsAndNoSecret(t *testing.T) {
	cfg := dataDirConfig(t)

	// Before any mint: an empty table is not an error, and says so.
	var empty strings.Builder
	if err := runWithOutput(&empty, append(configArgs(t, cfg), "token", "list")); err != nil {
		t.Fatalf("token list on an empty table: %v", err)
	}
	if !strings.Contains(empty.String(), "no tokens") {
		t.Errorf("empty list printed %q, want a no-tokens line", empty.String())
	}

	var minted strings.Builder
	if err := runWithOutput(&minted, append(configArgs(t, cfg), "token", "mint", "orc.ai",
		"-callback", "https://orc.ai/cb")); err != nil {
		t.Fatalf("token mint: %v", err)
	}
	secret := strings.TrimSpace(minted.String())

	var out strings.Builder
	if err := runWithOutput(&out, append(configArgs(t, cfg), "token", "list")); err != nil {
		t.Fatalf("token list: %v", err)
	}
	line := out.String()
	for _, want := range []string{"orc.ai", "https://orc.ai/cb", "CREATED", "LAST USED"} {
		if !strings.Contains(line, want) {
			t.Errorf("list missing %q:\n%s", want, line)
		}
	}
	if strings.Contains(line, secret) {
		t.Errorf("list printed the token:\n%s", line)
	}
	sum := sha256.Sum256([]byte(secret))
	if strings.Contains(line, hex.EncodeToString(sum[:])) {
		t.Errorf("list printed the hash:\n%s", line)
	}
	// Never used yet: the LAST USED column is a dash, not a stamp, and no
	// zero time leaked into the table as one either.
	if strings.Count(line, "0001-01-01") != 0 {
		t.Errorf("list stamped a zero time:\n%s", line)
	}
	if !strings.Contains(line, "-\n") {
		t.Errorf("list has no dash for the never-used token's last use:\n%s", line)
	}

	// A stray argument is refused rather than ignored.
	if err := runWithOutput(io.Discard, append(configArgs(t, cfg), "token", "list", "extra")); err == nil {
		t.Error("token list accepted an extra argument")
	}
}

func TestTokenRevokeLandsBesideALockedDataDir(t *testing.T) {
	cfg := dataDirConfig(t)

	// A server holds the data dir — and the lock is exactly the serve-path
	// promise, so mint and revoke have to work through it.
	_, hold, err := openDataDir(cfg.Server.DataDir)
	if err != nil {
		t.Fatalf("lock the data dir: %v", err)
	}
	defer hold()

	var minted strings.Builder
	if err := runWithOutput(&minted, append(configArgs(t, cfg), "token", "mint", "orc.ai")); err != nil {
		t.Fatalf("token mint while the server runs: %v", err)
	}
	secret := strings.TrimSpace(minted.String())

	tokens := authz.NewTokens(cfg.Server.DataDir)
	if subject, err := tokens.Verify(secret); err != nil || subject != "token:orc.ai" {
		t.Fatalf("fresh token verifies as %q, %v", subject, err)
	}

	var revoked strings.Builder
	if err := runWithOutput(&revoked, append(configArgs(t, cfg), "token", "revoke", "orc.ai")); err != nil {
		t.Fatalf("token revoke while the server runs: %v", err)
	}
	if !strings.Contains(revoked.String(), "revoked") || !strings.Contains(revoked.String(), "orc.ai") {
		t.Errorf("revoke printed %q, want the revoked name named", revoked.String())
	}
	if subject, err := tokens.Verify(secret); err != nil || subject != "" {
		t.Errorf("revoked token still verifies as %q, %v", subject, err)
	}

	// Revoking what is not there is an error naming the refusal, twice over.
	for range 2 {
		err := runWithOutput(io.Discard, append(configArgs(t, cfg), "token", "revoke", "orc.ai"))
		if err == nil || !strings.Contains(err.Error(), "orc.ai") {
			t.Errorf("revoke of a gone token = %v, want an error naming it", err)
		}
	}
	if err := runWithOutput(io.Discard, append(configArgs(t, cfg), "token", "revoke")); err == nil {
		t.Error("token revoke with no name was accepted")
	}
}

func TestTokenSubcommandMistakesAreRefusedWithUsage(t *testing.T) {
	cfg := dataDirConfig(t)

	for _, args := range [][]string{
		{"token"},
		{"token", "rm", "orc.ai"},
		{"serve"},
		{"nonsense"},
	} {
		var out strings.Builder
		err := runWithOutput(&out, append(configArgs(t, cfg), args...))
		if err == nil {
			t.Errorf("%v was accepted, want refusal", args)
			continue
		}
		if !strings.Contains(err.Error(), "token") {
			t.Errorf("refusal of %v = %q, want it to quote the token usage", args, err)
		}
		if out.Len() != 0 {
			t.Errorf("%v printed %q despite failing", args, out.String())
		}
	}
}

// A corrupt tokens.json stops the server at start, naming the file — checked
// through serve directly, which refuses and returns before it would ever
// listen.
func TestServeRefusesACorruptTokenTableNamingTheFile(t *testing.T) {
	cfg := dataDirConfig(t)
	if err := os.MkdirAll(cfg.Server.DataDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	corrupt := filepath.Join(cfg.Server.DataDir, "tokens.json")
	if err := os.WriteFile(corrupt, []byte("not json at all"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	err := serve(context.Background(), cfg)
	if err == nil {
		t.Fatal("serve started on a corrupt token table")
	}
	if !strings.Contains(err.Error(), corrupt) {
		t.Errorf("start refusal = %q, want it to name %s", err, corrupt)
	}
}

// configArgs turns a configuration into the flags that select its data dir:
// a config file written to the test's temp dir, the way a real deployment
// names one.
func configArgs(t *testing.T, cfg config.Config) []string {
	t.Helper()
	body := "server:\n  data_dir: " + cfg.Server.DataDir + "\n  listen: " + cfg.Server.Listen + "\n"
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return []string{"-config", path}
}
