// The byte layout, checked against the crypto family the browser actually
// speaks.
//
// webpush_test.go proves the sender is self-consistent with a second
// reading of RFC 8291; reading the same spec twice can still agree on a
// misreading, and rfc8291_test.go exists because one did. This file is the
// reading that is nobody's: Node's WebCrypto is the same implementation
// family the browser uses (BoringSSL under the hood, the same API the
// service worker's push handler runs against in Chromium), so this test
// hands it a real encrypted push and a real VAPID token and asks it to
// decrypt and verify. If a browser would ever show the notification, this
// is the crypto that makes it appear.
//
// Node is not a dependency of the binary — it is a development check that
// exists on this machine, and the test skips, noisily enough to notice,
// where it does not.

package push

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestNodeWebCryptoDecryptsOurPushAndVerifiesOurVAPID(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node on PATH: the browser-crypto cross-check needs one")
	}

	keys, err := LoadOrCreateKeys("", t.TempDir())
	if err != nil {
		t.Fatalf("server keys: %v", err)
	}
	uaPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("subscription key: %v", err)
	}
	authSecret := make([]byte, 16)
	if _, err := rand.Read(authSecret); err != nil {
		t.Fatalf("auth secret: %v", err)
	}

	const aud = "https://push.example"
	plaintext := []byte(`{"title":"deploy 7c4e","prompt":"Deploy the release now?",` +
		`"conversation_id":"m3Kp9xR2wQ","offer_id":"t7Bn4dYq8c"}`)
	body, err := encryptPayload(uaPriv.PublicKey(), authSecret, plaintext)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	token := mintVAPID(t, keys, aud, time.Now().Add(time.Hour), "mailto:ops@example.org")

	dir := t.TempDir()
	vectors := map[string]string{
		"ua_public":   base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes()),
		"ua_private":  base64.RawURLEncoding.EncodeToString(uaPriv.Bytes()),
		"auth_secret": base64.RawURLEncoding.EncodeToString(authSecret),
		"body":        base64.RawURLEncoding.EncodeToString(body),
		"token":       token,
		"vapid_pub":   keys.Public,
		"audience":    aud,
	}
	vecPath := filepath.Join(dir, "vectors.json")
	vb, err := json.Marshal(vectors)
	if err != nil {
		t.Fatalf("encode vectors: %v", err)
	}
	if err := os.WriteFile(vecPath, vb, 0o600); err != nil {
		t.Fatalf("write vectors: %v", err)
	}

	scriptPath := filepath.Join(dir, "verify.mjs")
	if err := os.WriteFile(scriptPath, []byte(nodeVerifyScript), 0o644); err != nil {
		t.Fatalf("write the node script: %v", err)
	}

	out, err := exec.Command(node, scriptPath, vecPath).CombinedOutput()
	if err != nil {
		t.Fatalf("node said: %s (%v)", out, err)
	}
	var got struct {
		Plain   string `json:"plain"`
		VapidOK bool   `json:"vapid_ok"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("node's answer is not the JSON it promised: %s (%v)", out, err)
	}

	if got.Plain != string(plaintext) {
		t.Errorf("WebCrypto decrypted %q, want %q — the byte layout would not survive a browser",
			got.Plain, plaintext)
	}
	if !got.VapidOK {
		t.Error("WebCrypto rejected our VAPID token or its audience — a push service would too")
	}
}

// nodeVerifyScript is the second half of the check, run by the test above:
// RFC 8291 decryption and RFC 8292 verification against Node's WebCrypto,
// written the way a service worker would write them.
const nodeVerifyScript = `
import { readFileSync } from "node:fs";

const b64 = (s) => Buffer.from(s, "base64url");
const subtle = globalThis.crypto.subtle;
const v = JSON.parse(readFileSync(process.argv[2], "utf8"));

const uaPublicRaw = b64(v.ua_public);
const uaPriv = await subtle.importKey(
  "jwk",
  {
    kty: "EC",
    crv: "P-256",
    x: Buffer.from(uaPublicRaw.subarray(1, 33)).toString("base64url"),
    y: Buffer.from(uaPublicRaw.subarray(33, 65)).toString("base64url"),
    d: v.ua_private,
    ext: true,
  },
  { name: "ECDH", namedCurve: "P-256" },
  false,
  ["deriveBits"],
);

const body = b64(v.body);
const salt = body.subarray(0, 16);
const idlen = body[20];
const asPublicRaw = body.subarray(21, 21 + idlen);
const ct = body.subarray(21 + idlen);
const asPublic = await subtle.importKey(
  "raw", asPublicRaw, { name: "ECDH", namedCurve: "P-256" }, false, [],
);

const sharedBits = await subtle.deriveBits(
  { name: "ECDH", public: asPublic }, uaPriv, 256,
);
const shared = new Uint8Array(sharedBits);

const keyInfo = new Uint8Array([
  ...new TextEncoder().encode("WebPush: info\u0000"), ...uaPublicRaw, ...asPublicRaw,
]);
const ikmKey = await subtle.importKey("raw", shared, "HKDF", false, ["deriveBits"]);
const ikm = new Uint8Array(await subtle.deriveBits(
  { name: "HKDF", hash: "SHA-256", salt: b64(v.auth_secret), info: keyInfo }, ikmKey, 256,
));

const ikm2 = await subtle.importKey("raw", ikm, "HKDF", false, ["deriveBits"]);
const cekBits = await subtle.deriveBits(
  { name: "HKDF", hash: "SHA-256", salt, info: new TextEncoder().encode("Content-Encoding: aes128gcm\u0000") },
  ikm2, 128,
);
const nonceBits = await subtle.deriveBits(
  { name: "HKDF", hash: "SHA-256", salt, info: new TextEncoder().encode("Content-Encoding: nonce\u0000") },
  ikm2, 96,
);

const cek = await subtle.importKey("raw", cekBits, "AES-GCM", false, ["decrypt"]);
const padded = new Uint8Array(await subtle.decrypt(
  { name: "AES-GCM", iv: new Uint8Array(nonceBits) }, cek, ct,
));
if (padded[padded.length - 1] !== 2) throw new Error("missing record delimiter");
const plain = new TextDecoder().decode(padded.subarray(0, padded.length - 1));

// VAPID: verify t='s ES256 signature under k, and read the claims.
const jwt = v.token.replace(/^vapid t=/, "").split(",")[0];
const [h, c, s] = jwt.split(".");
const pub = await subtle.importKey(
  "raw", b64(v.vapid_pub), { name: "ECDSA", namedCurve: "P-256" }, false, ["verify"],
);
const ok = await subtle.verify(
  { name: "ECDSA", hash: "SHA-256" }, pub, b64(s), new TextEncoder().encode(h + "." + c),
);
const claims = JSON.parse(Buffer.from(c, "base64url").toString("utf8"));
const audOK = claims.aud === v.audience && typeof claims.exp === "number" &&
  claims.exp > Date.now() / 1000 && claims.sub === "mailto:ops@example.org";

process.stdout.write(JSON.stringify({ plain, vapid_ok: ok && audOK }));
`
