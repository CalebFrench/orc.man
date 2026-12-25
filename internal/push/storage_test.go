// The storage half of push: the VAPID pair's file and the subscription
// table. What these tests hold the code to is what the two files above them
// promise: a key minted once and trusted forever (or refused by name), a
// subscription set that dedupes by endpoint and never outlives its file
// mode, and the public/private pair verified against each other at load.

package push

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadOrCreateKeysGeneratesThenReuses(t *testing.T) {
	dir := t.TempDir()

	k1, err := LoadOrCreateKeys("", dir)
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	path := filepath.Join(dir, "vapid.json")

	if fi, err := os.Stat(path); err != nil {
		t.Fatalf("stat %s: %v", path, err)
	} else if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("%s mode = %o, want 0600: the private half lives here", path, perm)
	}

	// The file is the pair: public half an uncompressed P-256 point, private
	// half 32 bytes of scalar, both base64url.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var f keysFile
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("%s is not the JSON it claims to be: %v", path, err)
	}
	if pub, err := base64.RawURLEncoding.DecodeString(f.Public); err != nil ||
		len(pub) != p256UncompressedBytes || pub[0] != 4 {
		t.Errorf("public half is not a base64url uncompressed P-256 point")
	}
	if f.Public != k1.Public {
		t.Errorf("the file's public half %q is not what Keys reports %q", f.Public, k1.Public)
	}
	if priv, err := base64.RawURLEncoding.DecodeString(f.Private); err != nil || len(priv) != p256ScalarBytes {
		t.Errorf("private half is not 32 bytes of base64url scalar")
	}

	k2, err := LoadOrCreateKeys("", dir)
	if err != nil {
		t.Fatalf("second start: %v", err)
	}
	if k2.Public != k1.Public {
		t.Errorf("second start minted a new key (%q vs %q): every subscription the first one made "+
			"dies the moment a restart does that", k2.Public, k1.Public)
	}
	if k2.Path() != path {
		t.Errorf("Path() = %q, want %q", k2.Path(), path)
	}
}

func TestLoadOrCreateKeysHonoursNamedFile(t *testing.T) {
	dir := t.TempDir()
	named := filepath.Join(t.TempDir(), "elsewhere.json")

	k, err := LoadOrCreateKeys(named, dir)
	if err != nil {
		t.Fatalf("named key file: %v", err)
	}
	if k.Path() != named {
		t.Errorf("Path() = %q, want the named file %q", k.Path(), named)
	}
	if _, err := os.Stat(named); err != nil {
		t.Fatalf("the named file was not written: %v", err)
	}
	if fi, err := os.Stat(named); err == nil && fi.Mode().Perm() != 0o600 {
		t.Errorf("%s mode = %o, want 0600", named, fi.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(dir, "vapid.json")); !os.IsNotExist(err) {
		t.Errorf("a named key file still wrote %s into the data dir", filepath.Join(dir, "vapid.json"))
	}
}

// A key file the server cannot vouch for is an error naming it — never a
// fresh mint. Each shape of "cannot vouch" gets its own case: damaged JSON,
// an extra field, a missing half, a public half that is not the private
// half's point, and a private scalar that is no scalar at all.
func TestLoadOrCreateKeysRefusesDamagedFiles(t *testing.T) {
	// The shapes of wrong, built from real bytes rather than typed guesses:
	// 87 base64url characters are the 65 of an uncompressed point, 43 are
	// the 32 of a scalar. 0x04 followed by sixty-four zero bytes has the
	// right shape and the wrong point — x = 0 is not on P-256 — and a
	// scalar of all zero is the one value no private key may be.
	longPublic := base64.RawURLEncoding.EncodeToString(append([]byte{4}, make([]byte, 64)...))
	zeroScalar := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	shortPublic := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	cases := map[string]string{
		"not JSON":           "this was a key file once",
		"extra field":        `{"public": "AA", "private": "AA", "rotate_me": true}`,
		"missing private":    `{"public": "` + longPublic + `"}`,
		"public not base64":  `{"public": "!!!!", "private": "` + zeroScalar + `"}`,
		"public short":       `{"public": "` + shortPublic + `", "private": "` + zeroScalar + `"}`,
		"public not a point": `{"public": "` + longPublic + `", "private": "` + zeroScalar + `"}`,
		"zero scalar":        `{"public": "` + longPublic + `", "private": "` + zeroScalar + `"}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "vapid.json")
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatalf("seed: %v", err)
			}
			if _, err := LoadOrCreateKeys("", dir); err == nil {
				t.Fatalf("LoadOrCreateKeys accepted a damaged key file (%s)", name)
			} else if !strings.Contains(err.Error(), path) {
				t.Errorf("the refusal %q does not name the file", err)
			}
			// Refusal means refusal: the file stands, for whoever edits it.
			if now, _ := os.ReadFile(path); string(now) != body {
				t.Errorf("the refused file was rewritten — the mint that never should have shipped did ship")
			}
		})
	}
}

// The pair verified against each other: write a file whose public half is a
// valid P-256 point but not the private scalar's, and the load refuses —
// the check that means the browser's applicationServerKey and the signing
// key can never silently disagree.
func TestLoadOrCreateKeysRefusesAMismatchedPair(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "vapid.json")

	// A real, consistent pair to mint from, then swap one half for the
	// other half of a second pair.
	first, err := LoadOrCreateKeys(path, dir)
	if err != nil {
		t.Fatalf("mint the source pair: %v", err)
	}
	second, err := LoadOrCreateKeys(filepath.Join(t.TempDir(), "vapid.json"), dir)
	if err != nil {
		t.Fatalf("mint the donor pair: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the pair: %v", err)
	}
	var f keysFile
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("decode the pair: %v", err)
	}
	swapped, err := json.Marshal(keysFile{Public: second.Public, Private: f.Private})
	if err != nil {
		t.Fatalf("encode the swapped pair: %v", err)
	}
	if err := os.WriteFile(path, swapped, 0o600); err != nil {
		t.Fatalf("write the swapped pair: %v", err)
	}

	if _, err := LoadOrCreateKeys(path, dir); err == nil {
		t.Fatal("a public half that is not the private half's loaded anyway")
	} else if !strings.Contains(err.Error(), "not the private half") {
		t.Errorf("refused for the wrong reason: %v", err)
	}
	_ = first
}

func TestRegistryDedupesByEndpointAndPersists(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "push_subscriptions.json")
	subs := NewRegistry(dir)

	first := Subscription{Endpoint: "https://push.example/a", Keys: subKeys("pk-a", "auth-a")}
	if err := subs.Put(first); err != nil {
		t.Fatalf("first Put: %v", err)
	}
	if err := subs.Put(Subscription{Endpoint: "https://push.example/b", Keys: subKeys("pk-b", "auth-b")}); err != nil {
		t.Fatalf("second Put: %v", err)
	}
	// The same endpoint again — the page reloaded and re-subscribed — with
	// fresh key material: one row, the new keys, still in arrival order.
	if err := subs.Put(Subscription{Endpoint: "https://push.example/a", Keys: subKeys("pk-a2", "auth-a2")}); err != nil {
		t.Fatalf("repeat Put: %v", err)
	}
	if subs.Count() != 2 {
		t.Fatalf("Count = %d after a repeat Put, want 2: dedup by endpoint is the whole re-subscribe story", subs.Count())
	}
	list := subs.List()
	if list[0].Endpoint != "https://push.example/a" || list[0].Keys.P256dh != "pk-a2" {
		t.Errorf("the replaced row did not keep its place with its new keys: %+v", list[0])
	}

	if fi, err := os.Stat(path); err != nil {
		t.Fatalf("stat %s: %v", path, err)
	} else if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("%s mode = %o, want 0600: endpoints are bearer credentials", path, perm)
	}

	// A fresh Registry over the same dir reads the same set.
	again := NewRegistry(dir)
	if again.Count() != 2 {
		t.Fatalf("a new Registry saw %d subscriptions, want the 2 on disk", again.Count())
	}

	if !again.Remove("https://push.example/b") {
		t.Fatal("Remove said there was nothing to remove for a stored endpoint")
	}
	if again.Count() != 1 {
		t.Errorf("Count after Remove = %d, want 1", again.Count())
	}
	if again.Remove("https://push.example/never-was") {
		t.Error("Remove claimed to delete an endpoint that was never stored")
	}
	if NewRegistry(dir).Count() != 1 {
		t.Error("the removal did not reach the file")
	}
}

// List hands out a copy: a caller that sorts or edits what it got cannot
// reach the cache — or the next caller — through it.
func TestRegistryListIsACopy(t *testing.T) {
	subs := NewRegistry(t.TempDir())
	if err := subs.Put(Subscription{Endpoint: "https://push.example/a", Keys: subKeys("pk", "au")}); err != nil {
		t.Fatalf("Put: %v", err)
	}
	list := subs.List()
	list[0].Endpoint = "https://evil.example/"
	if again := subs.List(); again[0].Endpoint != "https://push.example/a" {
		t.Errorf("the cache answered to a caller's edit: %+v", again[0])
	}
}

// A subscriptions file no decoder can stand behind is damage, not a locked
// door: the set is empty, the next Put rewrites the file, and the warning
// names the file — never its credential-carrying contents.
func TestRegistryCorruptFileStartsEmptyWithAWarning(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "push_subscriptions.json")
	if err := os.WriteFile(path, []byte("[{ not json"), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}

	var warnings []string
	subs := NewRegistry(dir)
	subs.Warn = func(format string, v ...any) {
		warnings = append(warnings, strings.TrimSpace(fmt.Sprintf(format, v...)))
	}

	if subs.Count() != 0 {
		t.Fatalf("a corrupt file produced %d subscriptions, want the empty set", subs.Count())
	}
	if len(warnings) == 0 {
		t.Fatal("the corrupt file was swallowed without a word")
	}
	if !strings.Contains(warnings[0], path) {
		t.Errorf("the warning %q does not name the file", warnings[0])
	}
	if strings.Contains(warnings[0], "not json") {
		t.Errorf("the warning quoted the file's contents: %q", warnings[0])
	}

	// And the set is writable from there: the damage repairs itself on the
	// next real write.
	if err := subs.Put(Subscription{Endpoint: "https://push.example/a", Keys: subKeys("pk", "au")}); err != nil {
		t.Fatalf("Put over the corrupt file: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || !json.Valid(got) {
		t.Errorf("the rewrite left %s unreadable: %v", path, err)
	}
}

func subKeys(p256dh, auth string) SubKeys {
	return SubKeys{P256dh: p256dh, Auth: auth}
}
