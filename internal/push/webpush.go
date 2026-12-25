// The wire half: one push, as the push services on the other end expect it.
//
// Two RFCs meet in this file. RFC 8292 (VAPID) is the Authorization header:
// a JWT signed ES256 by the server's key pair, its audience the push
// service's origin, its expiry twelve hours out (half of what the spec
// allows), its sub the contact from push.subject — plus the public key
// beside it in `k=` so the service can verify without a lookup. RFC 8291
// is the body: the payload encrypted so that only the browser holding the
// subscription's private key can read it, in the aes128gcm content encoding
// every push service speaks.
//
// The encryption, end to end: the server generates a one-use P-256 key,
// ECDHs it against the subscription's p256dh, mixes in the subscription's
// auth secret as the HKDF salt, and derives an AES-128-GCM key and nonce.
// The body is the salt, a record size, the ephemeral public point and the
// ciphertext — everything a receiver needs except the two secrets that
// already live in the subscription. The browser's own implementation
// decrypts it, and what pins this side to the browser rather than to itself
// is rfc8291_test.go: the RFC's own worked example, intermediate values and
// all, reproduced through the functions below. A second reader of the spec
// — the decryption in webpush_test.go, Node's WebCrypto in
// node_interop_test.go — is agreement worth having, but two readers can
// agree on a misreading, and one did here; only the published vector cannot
// be misread the same way and still match.
//
// Nothing here retries. A push service answers in milliseconds or not at
// all; a status outside 2xx is reported to the caller — the Notifier — to
// log or prune by, and the connection is done.

package push

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// vapidHeaderPrefix is the auth-scheme name of a VAPID Authorization
	// header: `vapid t=<jwt>, k=<public key>`.
	vapidHeaderPrefix = "vapid "

	// vapidLifetime is a minted token's life — a choice, not the spec's
	// limit (see vapidMaxLifetime). A push is a moment, not a session, so a
	// fresh token per push well inside the allowance never wastes a
	// signature and never outlives the request it was signed for.
	vapidLifetime = 12 * time.Hour

	// vapidMaxLifetime is the ceiling RFC 8292 section 4 puts on the exp
	// claim: it "MUST NOT be more than 24 hours from the time of the
	// request", and section 6.3 lists a token further out than that among
	// the ones a push service rejects. A verifier that does not enforce it
	// lets a stolen token outlive its theft by however long the minter
	// wished, so the ceiling is a constant of its own rather than whatever
	// this sender happens to mint.
	vapidMaxLifetime = 24 * time.Hour

	// pushTTL is the TTL header: how long a push service should hold an
	// undeliverable message. A day — a notification about a decision on
	// something that already happened is worse than none, and the offer
	// itself waits safely in the conversation.
	pushTTL = 24 * time.Hour

	// recordSize is the aes128gcm record field: the largest plaintext the
	// sender produces, 4096 as every interop document uses. Payloads here
	// are a sentence and two ids; they fit in one record with room to
	// spare, and a payload over the record size is refused rather than
	// silently split — nobody is expecting a multi-record notification.
	recordSize = 4096

	// bodySaltLength is the aes128gcm body salt, fresh per message: the
	// encryption salt RFC 8291 section 3.4 spreads the content key and
	// nonce out of, beside the IKM — the receiver reads it back off the
	// front of the body, which is the whole point of putting it there.
	bodySaltLength = 16

	// cekInfo and nonceInfo are the two info strings of the content encoding,
	// RFC 8188 section 2.2 as RFC 8291 section 3.4 quotes it: the
	// content-encoding name, one zero byte, nothing else. RFC 8291's appendix
	// prints both as base64url — Q29udGVudC1FbmNvZGluZzogYWVzMTI4Z2NtAA and
	// Q29udGVudC1FbmNvZGluZzogbm9uY2UA — and rfc8291_test.go pins these
	// constants to those bytes, because the superseded aesgcm encoding did put
	// the curve name in its labels, and a suffix carried over from it derives
	// a key schedule no browser can follow.
	cekInfo   = "Content-Encoding: aes128gcm\x00"
	nonceInfo = "Content-Encoding: nonce\x00"

	// payloadBudget is the largest plaintext this sender will seal: the
	// record minus its delimiter byte and GCM's authentication tag, so
	// that the ciphertext record the service carries fits inside the
	// record size the body advertises.
	payloadBudget = recordSize - 1 - 16

	// senderTimeout bounds one push request. The worker behind the channel
	// makes a slow service merely late, but "late" still needs a ceiling:
	// a push service that accepts the connection and never answers must
	// not park the notifier forever.
	senderTimeout = 10 * time.Second
)

// Sender is the production Pusher: encrypt to the subscription, sign with
// the VAPID pair, POST, report the status.
//
// A Sender is safe for concurrent use — its fields are read-only after
// construction except the Client, which is itself concurrency-safe.
type Sender struct {
	// Keys is the server's VAPID pair: the JWT signer and the k= value.
	Keys *Keys

	// Subject is push.subject: the contact RFC 8292 wants in the token's
	// sub claim, so a push service with a complaint has someone to email
	// rather than a rate limit to hand out.
	Subject string

	// Client sends the request. nil gets a default one bounded by
	// senderTimeout; a test against httptest.NewTLSServer sets its own
	// trusting client here, the way every other Client field in this
	// binary works.
	Client *http.Client
}

// NewSender returns the sender for one VAPID pair and one contact string.
func NewSender(keys *Keys, subject string) *Sender {
	return &Sender{Keys: keys, Subject: subject}
}

func (s *Sender) client() *http.Client {
	if s.Client != nil {
		return s.Client
	}
	return &http.Client{Timeout: senderTimeout}
}

// Send delivers payload to one subscription and returns the push service's
// status code — 0 with an error when no status arrived. The payload must be
// what offerBody marshalled; a subscription whose keys are not a P-256
// point and an auth secret of at least sixteen bytes fails here, at the
// first push, with the Notifier's log line saying so.
func (s *Sender) Send(ctx context.Context, sub Subscription, payload []byte) (int, error) {
	u, err := url.Parse(sub.Endpoint)
	if err != nil {
		// A url.Error's text is `parse "<the URL>": reason`, and the URL in it
		// is a stored endpoint's whole string — so the reason is kept, the
		// credential dropped, and hostOf says what may be named.
		return 0, fmt.Errorf("push endpoint %s does not parse: %w",
			hostOf(sub.Endpoint), redactEndpoint(err, sub.Endpoint))
	}
	// The handler refuses a non-https endpoint at the door; this is the
	// second door, because a stored endpoint could predate that rule and a
	// VAPID token over plaintext is a gift to whoever is listening.
	if u.Scheme != "https" || u.Host == "" {
		return 0, fmt.Errorf("push endpoint %s is not an https URL", hostOf(sub.Endpoint))
	}
	if s.Subject == "" {
		// A token with no contact is a token the push service rejects on
		// someone else's behalf; failing here says which knob is unset.
		return 0, errors.New("vapid: no contact subject configured (push.subject)")
	}
	if len(payload) > payloadBudget {
		return 0, fmt.Errorf("push payload of %d bytes exceeds the %d-byte budget inside the record",
			len(payload), payloadBudget)
	}

	uaPublic, err := parseP256dh(sub.Keys.P256dh)
	if err != nil {
		return 0, fmt.Errorf("subscription %s: %w", hostOf(sub.Endpoint), err)
	}
	authSecret, err := parseAuthSecret(sub.Keys.Auth)
	if err != nil {
		return 0, fmt.Errorf("subscription %s: %w", hostOf(sub.Endpoint), err)
	}

	body, err := encryptPayload(uaPublic, authSecret, payload)
	if err != nil {
		return 0, err
	}

	token, err := s.vapidToken(u)
	if err != nil {
		return 0, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.Endpoint, bytes.NewReader(body))
	if err != nil {
		// Reached only by a URL that url.Parse accepted and net/http did not;
		// its error text quotes the URL, which is why it goes through the same
		// redaction as the one below.
		return 0, fmt.Errorf("build push request: %w", redactEndpoint(err, sub.Endpoint))
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("TTL", strconv.Itoa(int(pushTTL.Seconds())))
	req.Header.Set("Authorization", token)

	resp, err := s.client().Do(req)
	if err != nil {
		// The endpoint's path is a bearer token, so net/http's error text
		// cannot be handed on as it is: every transport failure comes back as a
		// *url.Error whose Error() opens with `Post "https://host/path"`, path
		// included. What goes back is the complaint under that wrapper — the
		// caller's line already names the host.
		return 0, fmt.Errorf("push request: %w", redactEndpoint(err, sub.Endpoint))
	}
	defer resp.Body.Close()
	// A push service's body is a receipt, not content. Draining a little
	// keeps the connection reusable and fills nobody's log with a bare
	// unread error; the limit is a courtesy against a service that answers
	// a POST with an ocean.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, nil
}

// redactEndpoint is an error from net/http in the shape this package may put
// in a log: the reason a push failed, with the endpoint out of the text.
//
// This is not a courtesy about tidier lines. Every failure of a request
// arrives as a *url.Error whose Error() opens with the method and the full URL
// — `Post "https://push.example/fcm/send/SUPERSECRET": dial tcp: connection
// refused` — and deliver prints whatever error it is handed, so a push service
// that refuses, stalls or fails its TLS wrote a live subscription capability
// into the log on every one of its bad days. Peeling the wrapper off is the
// fix; the replace below it is the belt, for an error assembled out of the URL
// by some hand other than net/http's. The cause stays reachable underneath, so
// a caller can still ask errors.Is whether it was a timeout.
func redactEndpoint(err error, endpoint string) error {
	cause := err
	msg := err.Error()
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		cause, msg = ue.Err, ue.Err.Error()
	}
	for _, s := range []string{endpoint, endpointPath(endpoint)} {
		// len > 1 keeps the empty path and a lone "/" out of it: replacing
		// those would chew through a line about dialling for no gain.
		if len(s) > 1 {
			msg = strings.ReplaceAll(msg, s, "<redacted>")
		}
	}
	return &redactedError{msg: msg, cause: cause}
}

// endpointPath is the bearer half of an endpoint — the part after the host.
// An endpoint that does not parse has no readable path, and its full string
// is on the redaction list anyway.
func endpointPath(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return ""
	}
	return u.EscapedPath()
}

// redactedError is an error text with the endpoint scrubbed out of it, over
// the error that text came from: the text is for the log, the cause is for
// errors.Is and errors.As.
type redactedError struct {
	msg   string
	cause error
}

func (e *redactedError) Error() string { return e.msg }

func (e *redactedError) Unwrap() error { return e.cause }

// vapidToken mints the Authorization value for one push service origin:
// the JWT of header/claims signed ES256, then the public key beside it.
func (s *Sender) vapidToken(u *url.URL) (string, error) {
	header, err := json.Marshal(map[string]string{"alg": "ES256", "typ": "JWT"})
	if err != nil {
		return "", err
	}
	claims, err := json.Marshal(vapidClaims{
		Audience: u.Scheme + "://" + u.Host,
		Expires:  time.Now().UTC().Add(vapidLifetime).Unix(),
		Subject:  s.Subject,
	})
	if err != nil {
		return "", err
	}
	signed := base64.RawURLEncoding.EncodeToString(header) + "." +
		base64.RawURLEncoding.EncodeToString(claims)
	sig, err := s.Keys.signVAPID(signed)
	if err != nil {
		return "", err
	}
	return vapidHeaderPrefix + "t=" + signed + "." +
		base64.RawURLEncoding.EncodeToString(sig) + ", k=" + s.Keys.Public, nil
}

// vapidClaims is the JWT body: the three claims RFC 8292 defines, no more.
// exp is a number, which is why Expires is an int64 and not a time.Time —
// the encoding is the spec's.
type vapidClaims struct {
	Audience string `json:"aud"`
	Expires  int64  `json:"exp"`
	Subject  string `json:"sub"`
}

// encryptPayload seals payload for one subscription in the aes128gcm
// encoding of RFC 8291: a fresh ephemeral key over encryptPayloadWith.
func encryptPayload(uaPublic *ecdh.PublicKey, authSecret, payload []byte) ([]byte, error) {
	asPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate ephemeral push key: %w", err)
	}
	return encryptPayloadWith(asPriv, uaPublic, authSecret, payload)
}

// encryptPayloadWith is encryptPayload with the sender's ephemeral key
// handed in, which is the seam a decryption test needs: anyone can read the
// sender's public point off the front of the body, but only a caller who
// chose the private half can show what the body was made from. The body salt
// stays random here — sealPayloadWithSalt is the version that fixes that too.
//
// The names are RFC 8291's and worth reading slowly, because the two halves
// of the exchange are named for their owner and there is one of each: asPriv
// is the *application server's* key — this sender's, ephemeral, its public
// point the one that travels in the body — and uaPublic is the *user agent's*,
// the subscriber's p256dh. They are not a pair and never share a secret with
// each other's owner.
func encryptPayloadWith(asPriv *ecdh.PrivateKey, uaPublic *ecdh.PublicKey, authSecret, payload []byte) ([]byte, error) {
	// The body's own salt, generated before it can be needed twice: the
	// content key and the nonce are both expanded from the IKM under it,
	// and the receiver — who reads it off the front of the body, since it
	// is the only salt that travels — derives the same two.
	salt := make([]byte, bodySaltLength)
	if _, err := rand.Read(salt); err != nil {
		return nil, fmt.Errorf("generate push salt: %w", err)
	}
	return sealPayloadWithSalt(asPriv, uaPublic, authSecret, salt, payload)
}

// sealPayloadWithSalt is the whole of RFC 8291's sender side with every
// input handed in and none of its own: the salt that travels in the body,
// the subscription's auth secret, the plaintext, and the two keys in the
// RFC's own names — asPriv the application server's (this sender's, one-use)
// private half, uaPublic the user agent's public half off its p256dh.
// Callers above that replace the salt and the ephemeral key with randomness
// are the reason a published test vector needs this level: a known answer
// only means something when every input is fixed, so rfc8291_test.go comes
// in here rather than at encryptPayload.
func sealPayloadWithSalt(asPriv *ecdh.PrivateKey, uaPublic *ecdh.PublicKey, authSecret, salt, payload []byte) ([]byte, error) {
	shared, err := asPriv.ECDH(uaPublic)
	if err != nil {
		return nil, fmt.Errorf("derive push shared secret: %w", err)
	}
	uaPublicBytes := uaPublic.Bytes()
	asPublicBytes := asPriv.PublicKey().Bytes()

	ikm, err := pushIKM(shared, authSecret, uaPublicBytes, asPublicBytes)
	if err != nil {
		return nil, err
	}
	cek, nonce, err := contentKeyAndNonce(ikm, salt)
	if err != nil {
		return nil, err
	}

	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, fmt.Errorf("push cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("push cipher: %w", err)
	}
	// The plaintext is the payload plus one delimiter byte — 0x02, the
	// padding rule's last-record marker; with the 4096-byte record and the
	// sender's own size check there is never a next record.
	padded := make([]byte, 0, len(payload)+1)
	padded = append(padded, payload...)
	padded = append(padded, 2)
	ct := gcm.Seal(nil, nonce, padded, nil)

	body := make([]byte, 0, bodySaltLength+4+1+len(asPublicBytes)+len(ct))
	body = append(body, salt...)
	body = binary.BigEndian.AppendUint32(body, recordSize)
	body = append(body, byte(len(asPublicBytes)))
	body = append(body, asPublicBytes...)
	body = append(body, ct...)
	return body, nil
}

// pushIKM is RFC 8291 section 3.4's first key derivation: the ECDH shared
// secret, extracted under the subscription's auth secret and expanded over
// key_info — the ASCII "WebPush: info", one zero byte, the subscriber's
// public point, the sender's public point. Both points uncompressed, both
// raw: no base64 inside a KDF input.
func pushIKM(shared, authSecret, uaPublicBytes, asPublicBytes []byte) ([]byte, error) {
	keyInfo := make([]byte, 0, len("WebPush: info")+1+len(uaPublicBytes)+len(asPublicBytes))
	keyInfo = append(keyInfo, "WebPush: info"...)
	keyInfo = append(keyInfo, 0)
	keyInfo = append(keyInfo, uaPublicBytes...)
	keyInfo = append(keyInfo, asPublicBytes...)
	return hkdfSHA256(shared, authSecret, string(keyInfo), 32)
}

// contentKeyAndNonce is RFC 8188 section 2.2's pair, the second and third
// of the three HKDF calls the key schedule is: the AES-128-GCM key and its
// nonce, both expanded from the IKM under the body's own salt, over the two
// info strings cekInfo and nonceInfo documents and rfc8291_test.go pins.
//
// Worth knowing how forgiving the other end is: a push service cannot see a
// wrong info string, so it carries the bytes and answers 201, and the only
// symptom is a browser that never shows the notification.
func contentKeyAndNonce(ikm, salt []byte) (cek, nonce []byte, err error) {
	if cek, err = hkdfSHA256(ikm, salt, cekInfo, 16); err != nil {
		return nil, nil, err
	}
	if nonce, err = hkdfSHA256(ikm, salt, nonceInfo, 12); err != nil {
		return nil, nil, err
	}
	return cek, nonce, nil
}

// hkdfSHA256 is the RFC 5869 extract-and-expand in one call: the whole of
// RFC 8291's key schedule is this function invoked three times.
func hkdfSHA256(secret, salt []byte, info string, length int) ([]byte, error) {
	out, err := hkdf.Key(sha256.New, secret, salt, info, length)
	if err != nil {
		return nil, fmt.Errorf("derive push key material: %w", err)
	}
	return out, nil
}

// parseP256dh reads a subscription's public key: an uncompressed P-256
// point, 65 bytes starting at 0x04, base64url without padding (padding
// tolerated — browsers print these unpadded, other hands add it).
func parseP256dh(s string) (*ecdh.PublicKey, error) {
	raw, err := decodeBase64URLLoose(s)
	if err != nil {
		return nil, fmt.Errorf("p256dh is not base64url: %w", err)
	}
	if len(raw) != p256UncompressedBytes || raw[0] != 4 {
		return nil, fmt.Errorf("p256dh is not a %d-byte uncompressed P-256 point", p256UncompressedBytes)
	}
	pub, err := ecdh.P256().NewPublicKey(raw)
	if err != nil {
		return nil, fmt.Errorf("p256dh is not a P-256 point: %w", err)
	}
	return pub, nil
}

// parseAuthSecret reads the subscription's auth secret. RFC 8291 requires
// at least 16 bytes; the browsers mint 16, a hand-made subscription may pad
// its way to more, and nothing on either side benefits from a stricter rule
// than the spec's.
func parseAuthSecret(s string) ([]byte, error) {
	raw, err := decodeBase64URLLoose(s)
	if err != nil {
		return nil, fmt.Errorf("auth is not base64url: %w", err)
	}
	if len(raw) < 16 {
		return nil, fmt.Errorf("auth is %d bytes, RFC 8291 wants at least 16", len(raw))
	}
	return raw, nil
}

func decodeBase64URLLoose(s string) ([]byte, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err == nil {
		return raw, nil
	}
	return base64.URLEncoding.DecodeString(s)
}

// verifyVAPID checks an Authorization header the way a push service would:
// the shape, the key, the signature, and the claims — the check behind the
// ticket's "the public half handed to the browser is verified against the
// private half used to sign", since only the pair agreeing makes a
// signature from one verify under the other. The tests use it; a real push
// service does the same with its own copies of these five rules.
func verifyVAPID(headerValue, wantAudience string, pub *ecdsa.PublicKey, now time.Time) (vapidClaims, error) {
	var claims vapidClaims
	if !strings.HasPrefix(headerValue, vapidHeaderPrefix) {
		return claims, errors.New("Authorization is not a vapid header")
	}
	rest := strings.TrimSpace(headerValue[len(vapidHeaderPrefix):])

	// "t=" is the token, "k=" the public key; the grammar allows them in
	// either order, so this reads parts rather than positions.
	var token, key string
	for _, part := range strings.Split(rest, ",") {
		part = strings.TrimSpace(part)
		switch {
		case strings.HasPrefix(part, "t="):
			token = part[len("t="):]
		case strings.HasPrefix(part, "k="):
			key = part[len("k="):]
		}
	}
	if token == "" || key == "" {
		return claims, errors.New("vapid header is missing its t= or k= part")
	}
	pubBytes, err := pub.Bytes()
	if err != nil {
		return claims, fmt.Errorf("encode the expected public key: %w", err)
	}
	if subtle.ConstantTimeCompare([]byte(key), []byte(base64.RawURLEncoding.EncodeToString(pubBytes))) != 1 {
		return claims, errors.New("vapid header's k= is not the server's public key")
	}

	i := strings.LastIndex(token, ".")
	if i <= 0 || i == len(token)-1 {
		return claims, errors.New("vapid token is not header.payload.signature")
	}
	signed, sigPart := token[:i], token[i+1:]
	sig, err := base64.RawURLEncoding.DecodeString(sigPart)
	if err != nil || len(sig) != 64 {
		return claims, errors.New("vapid signature is not 64 bytes of raw r||s")
	}
	claimsPart := signed[strings.Index(signed, ".")+1:]
	claimsRaw, err := base64.RawURLEncoding.DecodeString(claimsPart)
	if err != nil {
		return claims, errors.New("vapid claims are not base64url")
	}
	// A token whose claims carry a fourth field is not a VAPID token either;
	// the decoder is strict so "someone added a scope" is a refusal, not a
	// silently ignored wish.
	dec := json.NewDecoder(bytes.NewReader(claimsRaw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&claims); err != nil {
		return claims, fmt.Errorf("vapid claims are not the three fields they should be: %w", err)
	}
	if claims.Audience != wantAudience {
		return claims, fmt.Errorf("vapid audience is %q, the push service is %q", claims.Audience, wantAudience)
	}
	if now.Unix() >= claims.Expires {
		return claims, errors.New("vapid token has expired")
	}
	if claims.Expires-now.Unix() > int64(vapidMaxLifetime.Seconds()) {
		return claims, fmt.Errorf("vapid token lives %ds, RFC 8292 allows at most %d",
			claims.Expires-now.Unix(), int64(vapidMaxLifetime.Seconds()))
	}
	if strings.TrimSpace(claims.Subject) == "" {
		return claims, errors.New("vapid token carries no sub — the contact is the point of VAPID")
	}

	sum := sha256.Sum256([]byte(signed))
	if !ecdsa.Verify(pub, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		return claims, errors.New("vapid signature does not verify")
	}
	return claims, nil
}
