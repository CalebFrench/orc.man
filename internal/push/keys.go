// The VAPID key pair: the identity this server signs push-service requests
// with.
//
// VAPID (RFC 8292) is a JWT the push service verifies: signed ES256 by a
// P-256 key pair, with the public half travelling beside the token so the
// service can check it, and a `sub` contact so the service can reach whoever
// is pushing when something is wrong. The browser asks for that same public
// half — it is the `applicationServerKey` of PushManager.subscribe — and
// stamps it into the subscription, which is how the push service knows that
// the server pushing to its endpoint is the server the page registered.
//
// One pair serves the whole server. It is generated on first start into
// <data_dir>/vapid.json at 0600 and reused from there, because the key is
// baked into every live subscription: rotate it and every browser's
// subscription starts failing verification, so a server that regenerates on
// a whim signs its own notifications to death. A person with a real
// deployment and a wish to keep the key outside the data dir — a backup
// regime, a second machine pushing the same subscriptions — points
// push.vapid_key_file at the file; the same JSON lives wherever they like.
//
// The file holds both halves (the private one is 32 bytes; there is no
// ceremony to write two files for a key that small), and the public half is
// kept in the file rather than derived at load so the bytes the browsers were
// handed are visible, diffable, and — on load — checked: the pair only loads
// when the public half is exactly the point the private scalar signs under.
// A file where they disagree is refused rather than papered over, because it
// means either the browsers or the signatures are about to be wrong, and a
// start-up refusal says which file to look at.

package push

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

const (
	// vapidFileName is the key file inside data_dir when config does not
	// name one.
	vapidFileName = "vapid.json"

	// p256ScalarBytes is a P-256 private scalar's fixed length; the file
	// stores it zero-padded, the way a JWK's d does, so a leading zero byte
	// does not shrink it.
	p256ScalarBytes = 32

	// p256UncompressedBytes is an uncompressed P-256 point: 0x04, then X,
	// then Y — the exact form PushManager.subscribe wants as
	// applicationServerKey, which is why the file stores this rather than a
	// compressed point a browser would have to unpack.
	p256UncompressedBytes = 65
)

// Keys is one VAPID key pair: the public half as the base64url string a
// browser is handed, the private half as the key that signs. The fields are
// read after construction and never written, so no lock guards them.
type Keys struct {
	// Public is applicationServerKey: the uncompressed P-256 point in
	// base64url without padding, exactly as /v1/push/public_key prints it
	// and exactly as the Authorization header's k= carries it.
	Public string

	private *ecdsa.PrivateKey

	// path is where the pair was read from, for the log line a failed
	// signature names.
	path string
}

// keysFile is vapid.json's shape. Unknown fields are refused on load: a file
// with more in it than this did not come from this program, and guessing
// which field a future version meant is not load's job.
type keysFile struct {
	Public  string `json:"public"`
	Private string `json:"private"`
}

// LoadOrCreateKeys returns the server's VAPID pair: the one in keyFile when
// it names one, else the one at <dataDir>/vapid.json, generated into that
// path on first start.
//
// A file that exists but cannot be parsed, or whose halves disagree, is an
// error naming the file — not a signal to generate a new pair. Silently
// rotating would invalidate every subscription the old public key made, so a
// damaged key file stops the server where it stands and says so.
func LoadOrCreateKeys(keyFile, dataDir string) (*Keys, error) {
	path := keyFile
	if path == "" {
		path = filepath.Join(dataDir, vapidFileName)
	}

	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return generate(path)
	}
	if err != nil {
		return nil, fmt.Errorf("read VAPID key file %s: %w", path, err)
	}

	k, err := parse(b, path)
	if err != nil {
		return nil, err
	}
	return k, nil
}

// Path is the file the pair was read from or generated into — for the
// start-up line that says where the server's push identity lives.
func (k *Keys) Path() string { return k.path }

// generate makes a fresh pair and writes it to path at 0600, through the
// same temp-and-rename as every other table: two first starts must not each
// mint a key and call the loser's file corrupt. A pair that wins the rename
// is the pair; a process that finds the file already there loses quietly and
// loses nothing, because the other process's file is exactly as good.
func generate(path string) (*Keys, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate VAPID key: %w", err)
	}
	// Both halves in their SEC 1 forms: the fixed-length scalar and the
	// uncompressed point, which is what a file a human can diff and a
	// browser that speaks base64url both want.
	pubBytes, err := priv.PublicKey.Bytes()
	if err != nil {
		return nil, fmt.Errorf("encode generated VAPID public key: %w", err)
	}
	privBytes, err := priv.Bytes()
	if err != nil {
		return nil, fmt.Errorf("encode generated VAPID private key: %w", err)
	}
	k := &Keys{
		Public:  base64.RawURLEncoding.EncodeToString(pubBytes),
		private: priv,
		path:    path,
	}

	b, err := json.MarshalIndent(keysFile{
		Public:  k.Public,
		Private: base64.RawURLEncoding.EncodeToString(privBytes),
	}, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode VAPID key file %s: %w", path, err)
	}
	b = append(b, '\n')

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create dir for VAPID key file %s: %w", path, err)
	}
	tmp, err := os.CreateTemp(dir, vapidFileName+".tmp-*")
	if err != nil {
		return nil, fmt.Errorf("create VAPID key temp for %s: %w", path, err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return nil, fmt.Errorf("write VAPID key temp for %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return nil, fmt.Errorf("close VAPID key temp for %s: %w", path, err)
	}
	if err := os.Link(tmpName, path); err == nil {
		// The hard link either took the 0600 temp file into the world under
		// its final name — no window where a reader sees a half-written
		// key — or the file already existed. os.Rename would have replaced
		// an existing file, which is exactly what must not happen to a VAPID
		// pair: whoever already wrote one owns it.
		os.Remove(tmpName)
		syncDir(dir)
		return k, nil
	} else if !errors.Is(err, fs.ErrExist) {
		os.Remove(tmpName)
		return nil, fmt.Errorf("install VAPID key file %s: %w", path, err)
	}
	os.Remove(tmpName)

	// The file exists: the other process's pair is the server's, and the
	// freshly minted one is thrown away unsigned and unread.
	b, err = os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read VAPID key file %s: %w", path, err)
	}
	return parse(b, path)
}

// parse reads vapid.json and verifies the pair is a pair: 32 bytes of scalar
// that lands on the curve as a private key of order N, a public half that is
// an uncompressed P-256 point, and the two consistent with each other.
// Failures name the file and the half, never the key material.
func parse(b []byte, path string) (*Keys, error) {
	var f keysFile
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("decode VAPID key file %s: %w", path, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("VAPID key file %s holds more than the one object it should", path)
	}

	if f.Private == "" || f.Public == "" {
		return nil, fmt.Errorf("VAPID key file %s is missing its public or private half", path)
	}

	raw, err := decodeScalar(f.Private)
	if err != nil {
		return nil, fmt.Errorf("VAPID key file %s: private half: %w", path, err)
	}
	// ParseRawPrivateKey is the parser that also refuses the scalars a key
	// must never be: zero, and anything at or past the curve order.
	priv, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), raw)
	if err != nil {
		return nil, fmt.Errorf("VAPID key file %s: private half: %w", path, err)
	}

	pub, err := base64.RawURLEncoding.DecodeString(f.Public)
	if err != nil {
		return nil, fmt.Errorf("VAPID key file %s: public half is not base64url: %w", path, err)
	}
	if len(pub) != p256UncompressedBytes || pub[0] != 4 {
		return nil, fmt.Errorf("VAPID key file %s: public half is not a %d-byte uncompressed P-256 point",
			path, p256UncompressedBytes)
	}
	// The check the ticket asks for: the half handed to browsers must be the
	// half this private key signs under. Both halves came from the same
	// generation when this program wrote the file; a mismatch means a hand
	// edited one and every subscription made against the other is doomed to
	// fail verification — so refuse the file, loudly, at start-up. The
	// point's own validity (on the curve, not the identity) comes free with
	// the parse.
	if _, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), pub); err != nil {
		return nil, fmt.Errorf("VAPID key file %s: public half: %w", path, err)
	}
	want, err := priv.PublicKey.Bytes()
	if err != nil {
		return nil, fmt.Errorf("VAPID key file %s: encode the private half's public point: %w", path, err)
	}
	if subtle.ConstantTimeCompare(pub, want) != 1 {
		return nil, fmt.Errorf("VAPID key file %s: the public half is not the private half's — "+
			"browsers hold a key this server cannot sign for", path)
	}

	return &Keys{Public: f.Public, private: priv, path: path}, nil
}

// decodeScalar reads the private half's bytes: exactly p256ScalarBytes of
// base64url (padded or not — a hand-written file may carry '=' the
// generator's output does not). Whether the scalar is one a P-256 private
// key can be — non-zero, under the curve order — is ParseRawPrivateKey's
// question, asked right after this.
func decodeScalar(s string) ([]byte, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		raw, err = base64.URLEncoding.DecodeString(s)
		if err != nil {
			return nil, errors.New("not base64url")
		}
	}
	if len(raw) != p256ScalarBytes {
		return nil, fmt.Errorf("a P-256 private key is %d bytes, this is %d", p256ScalarBytes, len(raw))
	}
	return raw, nil
}

// signVAPID is the JWT's signature: SHA-256 over the signed text, ECDSA over
// P-256, and the raw r||s the JOSE specs want — 64 bytes, not the DER a
// plain ecdsa.Sign would have produced.
func (k *Keys) signVAPID(signedText string) ([]byte, error) {
	sum := sha256.Sum256([]byte(signedText))
	r, s, err := ecdsa.Sign(rand.Reader, k.private, sum[:])
	if err != nil {
		return nil, fmt.Errorf("sign VAPID token: %w", err)
	}
	sig := make([]byte, 2*p256ScalarBytes)
	r.FillBytes(sig[:p256ScalarBytes])
	s.FillBytes(sig[p256ScalarBytes:])
	return sig, nil
}
