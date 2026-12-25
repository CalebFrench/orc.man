// The wire: RFC 8292's Authorization header and RFC 8291's aes128gcm body,
// checked against a TLS test server that reads both the way a push service
// would — VAPID verified with the server's public key, the payload
// decrypted with the subscription's private half. The decryption below is
// written from the RFC a second time rather than shared with the sender, so
// a sender that drifts from the receiver shows up here; but agreement
// between two readings of a spec is not proof that either read it right
// (one pair here agreed on an info string that RFC 8291 does not use, and
// everything stayed green), which is why rfc8291_test.go pins the key
// schedule against the RFC's published example instead.
//
// What this file holds is the rules the sender and the verifier must
// enforce between them: the headers, the reported status, the refusals, and
// the shape of an error a failed push may hand upward — which is not the
// shape net/http hands up, since that one quotes the endpoint it failed on.

package push

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// testSubscription is a browser's half of a push subscription: a fresh
// P-256 key and a fresh auth secret, over the endpoint a test hands.
func testSubscription(t *testing.T, endpoint string) (Subscription, *ecdh.PrivateKey, []byte) {
	t.Helper()
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("subscription key: %v", err)
	}
	auth := make([]byte, 16)
	if _, err := rand.Read(auth); err != nil {
		t.Fatalf("auth secret: %v", err)
	}
	return Subscription{
		Endpoint: endpoint,
		Keys: SubKeys{
			P256dh: base64.RawURLEncoding.EncodeToString(priv.PublicKey().Bytes()),
			Auth:   base64.RawURLEncoding.EncodeToString(auth),
		},
	}, priv, auth
}

// decryptPush is the receiving half of RFC 8291 section 3.3, written out
// again here so a mistake in the sender cannot hide behind itself. That is
// all it can do, and rfc8291_test.go supplies what it cannot: it runs this
// function on the RFC's own body under the RFC's own keys, so a misreading
// of the spec here is caught rather than certified.
func decryptPush(t *testing.T, uaPriv *ecdh.PrivateKey, authSecret, body []byte) []byte {
	t.Helper()
	if len(body) < 21 {
		t.Fatalf("body is %d bytes, shorter than the aes128gcm header", len(body))
	}
	salt := body[:16]
	rs := binary.BigEndian.Uint32(body[16:20])
	if rs == 0 {
		t.Fatal("the record size is zero")
	}
	idlen := int(body[20])
	if len(body) < 21+idlen {
		t.Fatal("the body is shorter than its sender-key header")
	}
	asPublic, err := ecdh.P256().NewPublicKey(body[21 : 21+idlen])
	if err != nil {
		t.Fatalf("sender key in the body: %v", err)
	}
	ct := body[21+idlen:]
	if uint32(len(ct)) > rs {
		t.Errorf("the ciphertext record is %d bytes, over the advertised %d-byte record", len(ct), rs)
	}

	shared, err := uaPriv.ECDH(asPublic)
	if err != nil {
		t.Fatalf("ECDH: %v", err)
	}
	// key_info = "WebPush: info" || 0x00 || ua_public || as_public
	keyInfo := append([]byte("WebPush: info\x00"), uaPriv.PublicKey().Bytes()...)
	keyInfo = append(keyInfo, asPublic.Bytes()...)

	ikm, err := hkdf.Key(sha256.New, shared, authSecret, string(keyInfo), 32)
	if err != nil {
		t.Fatalf("IKM: %v", err)
	}
	cekBytes, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		t.Fatalf("content key: %v", err)
	}
	nonce, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		t.Fatalf("nonce: %v", err)
	}

	block, err := aes.NewCipher(cekBytes)
	if err != nil {
		t.Fatalf("aes: %v", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatalf("gcm: %v", err)
	}
	padded, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		t.Fatalf("the payload does not decrypt: %v", err)
	}
	if len(padded) == 0 || padded[len(padded)-1] != 2 {
		t.Fatalf("the plaintext does not end in the record delimiter")
	}
	return padded[:len(padded)-1]
}

// mintVAPID writes an Authorization header by hand — claims and all — so a
// test can ask for the token the sender would never mint: expired, too
// long-lived, or without a contact.
func mintVAPID(t *testing.T, k *Keys, aud string, expires time.Time, subject string) string {
	t.Helper()
	header, err := json.Marshal(map[string]string{"alg": "ES256", "typ": "JWT"})
	if err != nil {
		t.Fatalf("encode the JWS header: %v", err)
	}
	claims, err := json.Marshal(vapidClaims{Audience: aud, Expires: expires.Unix(), Subject: subject})
	if err != nil {
		t.Fatalf("encode the claims: %v", err)
	}
	signed := base64.RawURLEncoding.EncodeToString(header) + "." +
		base64.RawURLEncoding.EncodeToString(claims)
	sig, err := k.signVAPID(signed)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return "vapid t=" + signed + "." + base64.RawURLEncoding.EncodeToString(sig) + ", k=" + k.Public
}

func TestSenderPOSTsAnEncryptedPushWithVAPID(t *testing.T) {
	keys, err := LoadOrCreateKeys("", t.TempDir())
	if err != nil {
		t.Fatalf("server keys: %v", err)
	}

	pushed := make(chan capturedPush, 1)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		body, _ := io.ReadAll(r.Body)
		pushed <- capturedPush{
			authorization: r.Header.Get("Authorization"),
			contentEnc:    r.Header.Get("Content-Encoding"),
			ttl:           r.Header.Get("TTL"),
			body:          body,
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	sub, uaPriv, authSecret := testSubscription(t, srv.URL+"/push/abc")
	sender := NewSender(keys, "mailto:ops@example.org")
	sender.Client = srv.Client() // the client that trusts the test CA

	plaintext := []byte(`{"title":"deploy 7c4e","prompt":"Deploy now?",` +
		`"conversation_id":"m3Kp9xR2wQ","offer_id":"t7Bn4dYq8c"}`)
	status, err := sender.Send(context.Background(), sub, plaintext)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if status != http.StatusCreated {
		t.Errorf("status = %d, want the 201 the service answered", status)
	}

	p := <-pushed
	if p.contentEnc != "aes128gcm" {
		t.Errorf("Content-Encoding = %q, want aes128gcm", p.contentEnc)
	}
	if p.ttl != "86400" {
		t.Errorf("TTL = %q, want the day a held message may wait", p.ttl)
	}

	// The VAPID contract, checked the way the service checks it — the
	// audience being this push service's origin, taken from the endpoint
	// rather than handed to the sender.
	claims, err := verifyVAPID(p.authorization, srv.URL, &keys.private.PublicKey, time.Now())
	if err != nil {
		t.Fatalf("a push service would reject our Authorization: %v", err)
	}
	if claims.Audience != srv.URL {
		t.Errorf("audience = %q, want the push service's origin %q", claims.Audience, srv.URL)
	}
	if claims.Subject != "mailto:ops@example.org" {
		t.Errorf("sub = %q, want the configured contact", claims.Subject)
	}

	if plain := decryptPush(t, uaPriv, authSecret, p.body); !bytes.Equal(plain, plaintext) {
		t.Errorf("the decrypted payload is %q, want %q", plain, plaintext)
	}
}

type capturedPush struct {
	authorization string
	contentEnc    string
	ttl           string
	body          []byte
}

// What leaves a failed push, in the shape the log may carry it. net/http puts
// the whole request URL into every transport error — `Post
// "https://push.example/fcm/send/SUPERSECRET": dial tcp: …` — and an endpoint's
// path is a bearer credential, so the wrapper comes off and the reason stays.
// The three shapes here are the three the sender can produce: a *url.Error from
// a dial or a handshake, an error built by hand around the URL (the belt, for
// whoever assembles one next time), and a timeout, whose identity the caller
// still has to be able to ask about underneath the redaction.
func TestRedactEndpointKeepsTheURLOutOfTheErrorText(t *testing.T) {
	const endpoint = "https://push.example/fcm/send/1OfxqS7cKt3dVgqLZ0mY"
	const secret = "1OfxqS7cKt3dVgqLZ0mY"
	cause := errors.New("dial tcp: connect: connection refused")

	got := redactEndpoint(&url.Error{Op: "Post", URL: endpoint, Err: cause}, endpoint)
	if strings.Contains(got.Error(), secret) || strings.Contains(got.Error(), endpoint) {
		t.Errorf("the text still holds the endpoint: %q", got)
	}
	if !strings.Contains(got.Error(), "connection refused") {
		t.Errorf("the text lost the reason for the failure: %q", got)
	}
	if !errors.Is(got, cause) {
		t.Errorf("errors.Is cannot reach the cause behind %q", got)
	}

	// The belt: not a *url.Error at all, still not going anywhere near a log
	// with a credential in it.
	hand := fmt.Errorf("while delivering to %s: no route to host", endpoint)
	if s := redactEndpoint(hand, endpoint).Error(); strings.Contains(s, secret) {
		t.Errorf("the bearer path survived a hand-built error: %q", s)
	}
	if s := redactEndpoint(hand, endpoint).Error(); !strings.Contains(s, "no route to host") {
		t.Errorf("the redaction lost the reason: %q", s)
	}

	// A timeout is still a timeout under the redaction: what the log prints and
	// what a caller can ask are different questions.
	deadline := &url.Error{Op: "Post", URL: endpoint, Err: context.DeadlineExceeded}
	if !errors.Is(redactEndpoint(deadline, endpoint), context.DeadlineExceeded) {
		t.Error("redacting the URL also redacted the identity of the failure")
	}

	// An endpoint with no path to hide — and a lone "/" — is left alone rather
	// than having every slash in the line replaced.
	if s := redactEndpoint(cause, "https://push.example").Error(); s != cause.Error() {
		t.Errorf("a pathless endpoint mangled an ordinary error: %q", s)
	}
	if s := redactEndpoint(cause, "https://push.example/").Error(); s != cause.Error() {
		t.Errorf("a root-path endpoint mangled an ordinary error: %q", s)
	}
}

// A status from the push service is handed back, not swallowed: 410 is the
// Notifier's cue to prune, and the cue only arrives if Send reports it.
func TestSenderReportsThePushServiceStatus(t *testing.T) {
	keys, err := LoadOrCreateKeys("", t.TempDir())
	if err != nil {
		t.Fatalf("server keys: %v", err)
	}
	for _, code := range []int{http.StatusNotFound, http.StatusGone, http.StatusTooManyRequests, http.StatusInternalServerError} {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(code)
		}))
		sub, _, _ := testSubscription(t, srv.URL+"/p")
		sender := NewSender(keys, "mailto:a@b.example")
		sender.Client = srv.Client()
		status, err := sender.Send(context.Background(), sub, []byte("{}"))
		srv.Close()
		if err != nil {
			t.Errorf("%s: Send: %v", http.StatusText(code), err)
			continue
		}
		if status != code {
			t.Errorf("%s: status = %d, want the service's code", http.StatusText(code), status)
		}
	}
}

// An http endpoint is refused before a request leaves: a stored endpoint is
// a URL the server POSTs signed messages to, possibly on a private network,
// and cleartext hands the whole exchange to whoever holds the host.
func TestSenderRefusesCleartextEndpoints(t *testing.T) {
	var hit bool
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { hit = true }))
	defer srv.Close()

	keys, err := LoadOrCreateKeys("", t.TempDir())
	if err != nil {
		t.Fatalf("server keys: %v", err)
	}
	sender := NewSender(keys, "mailto:a@b.example")
	if _, err := sender.Send(context.Background(),
		Subscription{Endpoint: srv.URL + "/p", Keys: SubKeys{P256dh: "pk", Auth: "au"}},
		[]byte("{}")); err == nil {
		t.Fatal("Send to an http endpoint returned no error")
	} else if !strings.Contains(err.Error(), "https") {
		t.Errorf("the refusal %q does not say why", err)
	}
	if hit {
		t.Error("a request reached the cleartext endpoint anyway")
	}
}

// A sender with no contact configured fails its first push naming the
// knob, rather than shipping a token the push service will reject later.
func TestSenderRefusesAnUnconfiguredSubject(t *testing.T) {
	keys, err := LoadOrCreateKeys("", t.TempDir())
	if err != nil {
		t.Fatalf("server keys: %v", err)
	}
	sender := NewSender(keys, "")
	if _, err := sender.Send(context.Background(),
		Subscription{Endpoint: "https://push.example/x", Keys: SubKeys{P256dh: "pk", Auth: "au"}},
		[]byte("{}")); err == nil {
		t.Fatal("a sender with no push.subject minted a contactless token")
	} else if !strings.Contains(err.Error(), "push.subject") {
		t.Errorf("the refusal %q does not name the knob", err)
	}
}

// Broken key material is a clean per-subscription error, and nothing leaves
// the process against it.
func TestSenderRefusesBadSubscriptionKeys(t *testing.T) {
	keys, err := LoadOrCreateKeys("", t.TempDir())
	if err != nil {
		t.Fatalf("server keys: %v", err)
	}
	sender := NewSender(keys, "mailto:a@b.example")

	good, _, _ := testSubscription(t, "https://push.example/x")
	notBase64 := "!!!!"
	short := base64.RawURLEncoding.EncodeToString([]byte("not sixty-five bytes"))
	notAPoint := base64.RawURLEncoding.EncodeToString(append([]byte{4}, make([]byte, 64)...))

	for _, k := range []SubKeys{
		{P256dh: notBase64, Auth: "au"},
		{P256dh: short, Auth: "au"},
		{P256dh: notAPoint, Auth: "au"},
		{P256dh: good.Keys.P256dh, Auth: notBase64},
		{P256dh: good.Keys.P256dh, Auth: base64.RawURLEncoding.EncodeToString(make([]byte, 8))},
	} {
		if _, err := sender.Send(context.Background(),
			Subscription{Endpoint: "https://push.example/x", Keys: k}, []byte("{}")); err == nil {
			t.Errorf("Send accepted key material %+v", k)
		}
	}
}

// A payload that cannot fit one record is refused at Send. The alternative
// — sending a truncated notification — is the silent failure this refuses;
// the budget is the record minus the delimiter byte and the GCM tag, so a
// payload exactly at it seals and ships, and one byte more does not.
func TestSenderRefusesOversizePayloads(t *testing.T) {
	keys, err := LoadOrCreateKeys("", t.TempDir())
	if err != nil {
		t.Fatalf("server keys: %v", err)
	}
	sender := NewSender(keys, "mailto:a@b.example")

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	sender.Client = srv.Client()

	if _, err := sender.Send(context.Background(),
		Subscription{Endpoint: srv.URL + "/p", Keys: goodKeys(t)},
		make([]byte, payloadBudget+1)); err == nil {
		t.Fatal("an oversized payload was accepted for a wire that cannot carry it")
	}
	if _, err := sender.Send(context.Background(),
		Subscription{Endpoint: srv.URL + "/p", Keys: goodKeys(t)},
		make([]byte, payloadBudget)); err != nil {
		t.Errorf("a payload exactly at the budget was refused: %v", err)
	}
}

func goodKeys(t *testing.T) SubKeys {
	t.Helper()
	sub, _, _ := testSubscription(t, "https://push.example/x")
	return sub.Keys
}

func TestVerifyVAPIDRejectsWhatAPushServiceMustReject(t *testing.T) {
	keys, err := LoadOrCreateKeys("", t.TempDir())
	if err != nil {
		t.Fatalf("server keys: %v", err)
	}
	other, err := LoadOrCreateKeys("", t.TempDir())
	if err != nil {
		t.Fatalf("another server's keys: %v", err)
	}
	const aud = "https://push.example"
	now := time.Now()

	good := mintVAPID(t, keys, aud, now.Add(vapidLifetime), "mailto:a@b.example")
	t.Run("a fresh token verifies and says who it is for", func(t *testing.T) {
		claims, err := verifyVAPID(good, aud, &keys.private.PublicKey, now)
		if err != nil {
			t.Fatalf("verify: %v", err)
		}
		if claims.Audience != aud || claims.Subject != "mailto:a@b.example" {
			t.Errorf("claims = %+v", claims)
		}
	})

	// swapKey replaces the k= half of an otherwise fine header.
	swapKey := func(header, newKey string) string {
		i := strings.Index(header, ", k=")
		if i < 0 {
			t.Fatalf("the token we minted is not the header shape we send: %q", header)
		}
		return header[:i] + ", k=" + newKey
	}

	cases := map[string]struct {
		header string
		aud    string
		pub    *Keys
	}{
		"not a vapid scheme":         {header: "Bearer something", aud: aud, pub: keys},
		"no token":                   {header: "vapid t=, k=" + keys.Public, aud: aud, pub: keys},
		"token is not JWS":           {header: "vapid t=one.two, k=" + keys.Public, aud: aud, pub: keys},
		"audience is elsewhere":      {header: good, aud: "https://other.example", pub: keys},
		"signed by another server":   {header: good, aud: aud, pub: other},
		"k is another server's":      {header: swapKey(good, other.Public), aud: aud, pub: keys},
		"claims grew a fourth field": {header: mintExtraClaim(t, keys, aud), aud: aud, pub: keys},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := verifyVAPID(c.header, c.aud, &c.pub.private.PublicKey, now); err == nil {
				t.Fatal("verified what it must reject")
			}
		})
	}

	t.Run("expired", func(t *testing.T) {
		// The push service's clock, one second past the token's death.
		short := mintVAPID(t, keys, aud, now.Add(time.Minute), "mailto:a@b.example")
		if _, err := verifyVAPID(short, aud, &keys.private.PublicKey, now); err != nil {
			t.Fatalf("a live token must verify: %v", err)
		}
		if _, err := verifyVAPID(short, aud, &keys.private.PublicKey,
			now.Add(time.Minute+time.Second)); err == nil {
			t.Error("an expired token verified")
		}
	})

	t.Run("lifetime over the ceiling", func(t *testing.T) {
		// RFC 8292 section 4: an exp claim "MUST NOT be more than 24 hours
		// from the time of the request", and section 6.3 makes a token further
		// out than that one a push service rejects. The ceiling is the
		// service's rule, not this sender's, so a verifier enforces the spec's
		// day rather than the twelve hours we happen to mint — a deployment
		// that reuses a token to spare is within its rights, one that mints a
		// year is not.
		//
		// The spec's number is written here rather than read from
		// vapidMaxLifetime: a test that mints its illegal token from the very
		// constant it polices passes whatever that constant is set to, which
		// is how a ceiling check can certify itself and police nothing. The
		// comparison below is what ties the two together, so a production
		// constant that drifts from this literal — in either direction — fails
		// as "vapidMaxLifetime is 12h0m0s", not as a passing test.
		const rfc8292MaxExp = 24 * time.Hour
		if vapidMaxLifetime != rfc8292MaxExp {
			t.Errorf("vapidMaxLifetime is %s, RFC 8292 section 4 allows at most %s",
				vapidMaxLifetime, rfc8292MaxExp)
		}

		// Up to the ceiling is legal, and the ceiling's own edge is included:
		// the spec forbids more than 24 hours, not 24 hours.
		for _, life := range []time.Duration{rfc8292MaxExp - time.Minute, rfc8292MaxExp} {
			token := mintVAPID(t, keys, aud, now.Add(life), "mailto:a@b.example")
			if _, err := verifyVAPID(token, aud, &keys.private.PublicKey, now); err != nil {
				t.Errorf("a token good for %s — inside RFC 8292's %s — was rejected: %v", life, rfc8292MaxExp, err)
			}
		}
		over := mintVAPID(t, keys, aud, now.Add(rfc8292MaxExp+time.Second), "mailto:a@b.example")
		if _, err := verifyVAPID(over, aud, &keys.private.PublicKey, now); err == nil {
			t.Errorf("a token good for more than RFC 8292's %s verified", rfc8292MaxExp)
		}
		// What this binary mints has to sit inside the spec's ceiling — the
		// sender's choice checked against the specification, not against
		// itself.
		if vapidLifetime > rfc8292MaxExp {
			t.Errorf("this sender mints %s tokens, over RFC 8292's %s ceiling", vapidLifetime, rfc8292MaxExp)
		}
	})

	t.Run("no contact", func(t *testing.T) {
		blank := mintVAPID(t, keys, aud, now.Add(time.Minute), "   ")
		if _, err := verifyVAPID(blank, aud, &keys.private.PublicKey, now); err == nil {
			t.Error("a token with a blank sub verified — the contact is the point of VAPID")
		}
	})
}

// mintExtraClaim signs a token whose claims grew a field VAPID does not
// define: strictness there is what turns "someone added a scope" from a
// silently ignored wish into a refusal.
func mintExtraClaim(t *testing.T, k *Keys, aud string) string {
	t.Helper()
	header, err := json.Marshal(map[string]string{"alg": "ES256", "typ": "JWT"})
	if err != nil {
		t.Fatalf("encode the JWS header: %v", err)
	}
	claims, err := json.Marshal(map[string]any{
		"aud": aud,
		"exp": time.Now().Add(time.Hour).Unix(),
		"sub": "mailto:a@b.example",
		"scp": "everything",
	})
	if err != nil {
		t.Fatalf("encode the claims: %v", err)
	}
	signed := base64.RawURLEncoding.EncodeToString(header) + "." +
		base64.RawURLEncoding.EncodeToString(claims)
	sig, err := k.signVAPID(signed)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return "vapid t=" + signed + "." + base64.RawURLEncoding.EncodeToString(sig) + ", k=" + k.Public
}
