// The known answer: RFC 8291's own worked example, reproduced by the code
// that ships a notification.
//
// Everything else in this package compares the sender with a reader written
// by the same hands — webpush_test.go's decryption and node_interop_test.go
// both re-implement RFC 8291, and a reader that misreads it lets the sender
// misread it too. That is not hypothetical: this code once derived its
// content key and nonce over the labels
// "Content-Encoding: aes128gcm" || 0x00 || "P-256" and
// "Content-Encoding: nonce" || 0x00 || "P-256" — the curve name belongs to
// the obsolete aesgcm encoding, not to aes128gcm — and every other test in
// the package stayed green while no browser on earth could have decrypted a
// single push. A push service cannot catch it either: it carries the bytes
// and answers 201. The failure surfaces only as a phone that stays silent.
//
// So this file takes its expected values from nowhere but the specification.
// Appendix A of RFC 8291 lists the inputs and every intermediate of one
// encryption, and the sender in webpush.go can be handed those inputs exact:
// its keys, its salt, its plaintext. Each value below is transcribed from
// the RFC (base64url, whitespace removed, as the appendix itself allows),
// and each assertion is a step of the key schedule the RFC names. Get the
// key_info order wrong, the auth-secret salt wrong, the record size wrong,
// or an info string wrong — including by adding a suffix that looks harmless
// — and one of these stops matching.
//
// The PRKs the appendix lists are not asserted: they are HKDF-Extract, which
// is crypto/hkdf's business and not this package's. The values that are this
// package's business — what the RFC asks us to build the KDF inputs out of —
// are all here.

package push

import (
	"bytes"
	"crypto/ecdh"
	"encoding/base64"
	"encoding/binary"
	"testing"
)

// rfcB64 decodes one of RFC 8291's base64url values, failing the test rather
// than continuing from a nil.
func rfcB64(t *testing.T, label, s string) []byte {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		t.Fatalf("the RFC's %s is not base64url as transcribed: %v", label, err)
	}
	return raw
}

func TestRFC8291AppendixAKnownAnswer(t *testing.T) {
	// --- Appendix A inputs, verbatim. -------------------------------------
	const (
		asPublicB64 = "BP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIg" +
			"Dll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A8"
		asPrivateB64 = "yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"
		uaPublicB64  = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcx" +
			"aOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"
		uaPrivateB64  = "q1dXpw3UpT5VOmu_cf_v6ih07Aems3njxI-JWgLcM94"
		saltB64       = "DGv6ra1nlYgDCS1FRnbzlw"
		authSecretB64 = "BTBZMqHH6r4Tts7J_aSIgg"
		plaintextB64  = "V2hlbiBJIGdyb3cgdXAsIEkgd2FudCB0byBiZSBhIHdhdGVybWVsb24"
	)
	// --- Appendix A expected values, verbatim. ----------------------------
	const (
		ecdhSecretB64 = "kyrL1jIIOHEzg3sM2ZWRHDRB62YACZhhSlknJ672kSs"
		ikmB64        = "S4lYMb_L0FxCeq0WhDx813KgSYqU26kOyzWUdsXYyrg"
		cekB64        = "oIhVW04MRdy2XN9CiKLxTg"
		nonceB64      = "4h_95klXJ5E_qnoN"
		// The 86-octet body header: salt, record size 4096, the length of
		// the sender's point, and the point itself.
		headerB64 = "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27ml" +
			"mlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A8"
		ciphertextB64 = "8pfeW0KbunFT06SuDKoJH9Ql87S1QUrd" +
			"irN6GcG7sFz1y1sqLgVi1VhjVkHsUoEs" +
			"bI_0LpXMuGvnzQ"
		// Section 5's whole request body: that header, that ciphertext — 144
		// octets, which is what its base64 decodes to; the example's own
		// Content-Length line says 145 and is wrong in the published RFC.
		// Transcribed as a value of its own because base64url strings do not
		// concatenate: the header is 86 octets, which ends mid-triplet.
		bodyB64 = "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27ml" +
			"mlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPT" +
			"pK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"
	)

	salt := rfcB64(t, "salt", saltB64)
	authSecret := rfcB64(t, "auth_secret", authSecretB64)
	plaintext := rfcB64(t, "plaintext", plaintextB64)
	if string(plaintext) != "When I grow up, I want to be a watermelon" {
		t.Fatalf("the RFC's plaintext is %q — transcribed wrong", plaintext)
	}

	asPriv, err := ecdh.P256().NewPrivateKey(rfcB64(t, "as_private", asPrivateB64))
	if err != nil {
		t.Fatalf("the RFC's application-server private key: %v", err)
	}
	uaPublic, err := ecdh.P256().NewPublicKey(rfcB64(t, "ua_public", uaPublicB64))
	if err != nil {
		t.Fatalf("the RFC's user-agent public key: %v", err)
	}

	t.Run("the sender's own key pair is the one the appendix says", func(t *testing.T) {
		if got := base64.RawURLEncoding.EncodeToString(asPriv.PublicKey().Bytes()); got != asPublicB64 {
			t.Errorf("as_private's point is %s, want %s", got, asPublicB64)
		}
	})

	// The ECDH step: sender-side, as_private against ua_public.
	shared, err := asPriv.ECDH(uaPublic)
	if err != nil {
		t.Fatalf("ECDH: %v", err)
	}
	if got := base64.RawURLEncoding.EncodeToString(shared); got != ecdhSecretB64 {
		t.Errorf("ecdh_secret is %s, want %s", got, ecdhSecretB64)
	}

	// key_info = "WebPush: info" || 0x00 || ua_public || as_public, extracted
	// under the auth secret. Getting the two points the wrong way round, or
	// dropping the zero byte, dies here.
	ikm, err := pushIKM(shared, authSecret, uaPublic.Bytes(), asPriv.PublicKey().Bytes())
	if err != nil {
		t.Fatalf("pushIKM: %v", err)
	}
	if got := base64.RawURLEncoding.EncodeToString(ikm); got != ikmB64 {
		t.Errorf("IKM is %s, want %s", got, ikmB64)
	}

	// The two info strings, pinned by the key material they produce.
	cek, nonce, err := contentKeyAndNonce(ikm, salt)
	if err != nil {
		t.Fatalf("contentKeyAndNonce: %v", err)
	}
	if got := base64.RawURLEncoding.EncodeToString(cek); got != cekB64 {
		t.Errorf("content key is %s, want %s — the cek_info string is not RFC 8188's",
			got, cekB64)
	}
	if got := base64.RawURLEncoding.EncodeToString(nonce); got != nonceB64 {
		t.Errorf("nonce is %s, want %s — the nonce_info string is not RFC 8188's",
			got, nonceB64)
	}

	// And the whole body, built by the function every real push goes through:
	// header, then the AES-128-GCM ciphertext of the plaintext plus the 0x02
	// last-record delimiter.
	body, err := sealPayloadWithSalt(asPriv, uaPublic, authSecret, salt, plaintext)
	if err != nil {
		t.Fatalf("sealPayloadWithSalt: %v", err)
	}
	// The appendix's three output literals check each other first: its header
	// and ciphertext, joined as octets, are its request body. A mistyped
	// transcription of any one of them fails here, where it reads as a typo,
	// rather than below, where it reads as a broken sender.
	wantHeader := rfcB64(t, "body header", headerB64)
	wantCT := rfcB64(t, "ciphertext", ciphertextB64)
	wantBody := rfcB64(t, "body", bodyB64)
	if joined := append(append([]byte{}, wantHeader...), wantCT...); !bytes.Equal(joined, wantBody) {
		t.Fatalf("the transcribed header and ciphertext are not the transcribed body: %d+%d octets against %d",
			len(wantHeader), len(wantCT), len(wantBody))
	}

	if got := body[:len(wantHeader)]; !bytes.Equal(got, wantHeader) {
		t.Errorf("the body header is\n  %x\nthe RFC's is\n  %x", got, wantHeader)
	}
	if got := binary.BigEndian.Uint32(body[16:20]); got != recordSize {
		t.Errorf("the body advertises record size %d, want the %d this sender writes", got, recordSize)
	}
	if got, want := base64.RawURLEncoding.EncodeToString(body), bodyB64; got != want {
		t.Errorf("the sealed body is\n  %s\nRFC 8291 section 5 ships\n  %s", got, want)
	}

	// The reader in webpush_test.go is a second pair of hands, and the RFC's
	// own subscription is the case it should never fail: this is the exact
	// body a browser would be handed, with the exact keys it would hold.
	if got := decryptPush(t, mustUAPrivate(t, uaPrivateB64), authSecret, body); !bytes.Equal(got, plaintext) {
		t.Errorf("the reader decrypts the RFC's body to %q, want %q", got, plaintext)
	}
}

func mustUAPrivate(t *testing.T, b64 string) *ecdh.PrivateKey {
	t.Helper()
	priv, err := ecdh.P256().NewPrivateKey(rfcB64(t, "ua_private", b64))
	if err != nil {
		t.Fatalf("the RFC's user-agent private key: %v", err)
	}
	return priv
}

// TestRFC8291InfoStringsAreTranscribedExactly pins the two info strings
// against the bytes the RFC publishes for them, beside the derived key
// material that depends on them. The derivation cannot tell a wrong label
// from a wrong expectation; this one can, and its failure names the string
// rather than a mismatch somewhere downstream.
//
// The thing to get wrong here is the plausible thing: the superseded aesgcm
// encoding put the curve name in its info strings, so "P-256" after the
// label looks like a refinement and is in fact a different cipher key.
func TestRFC8291InfoStringsAreTranscribedExactly(t *testing.T) {
	for _, c := range []struct {
		label string
		got   string
		want  string
	}{
		{"cek_info", cekInfo, "Q29udGVudC1FbmNvZGluZzogYWVzMTI4Z2NtAA"},
		{"nonce_info", nonceInfo, "Q29udGVudC1FbmNvZGluZzogbm9uY2UA"},
	} {
		want := rfcB64(t, c.label, c.want)
		if got := base64.RawURLEncoding.EncodeToString([]byte(c.got)); got != c.want {
			t.Errorf("%s is %q (%d bytes: %x), the RFC's is %s (%d bytes: %x)",
				c.label, c.got, len(c.got), []byte(c.got), c.want, len(want), want)
		}
	}
}
