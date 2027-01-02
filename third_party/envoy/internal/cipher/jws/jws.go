// Package jws parses and verifies the compact JWS shared by Cipher's internal proofs.
// Callers keep their own claim checks, key binding and replay stores.
package jws

import (
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"strings"
	"unicode"

	"github.com/go-jose/go-jose/v4"
)

// Verify is full verification: Parse's checks, and then the one ES256 signature, verified with
// the embedded key. It returns that key once the signature verifies. Every reader whose answer
// establishes an identity, binds a key or grants authority calls Verify.
//
// Verify does not normalize compact: each caller applies its own reader's whitespace grammar
// first. The readers of a session proof and of a request object strip every space
// (StripSpaces), and the token endpoint's reread of a DPoP proof trims only the ends.
// It checks no audience, time, identity, enrollment or replay policy.
func Verify(compact, typ string, claims any, jti *string) (*jose.JSONWebKey, error) {
	signed, key, err := parse(compact, typ, claims, jti)
	if err != nil {
		return nil, err
	}
	if _, err := signed.Verify(key.Key); err != nil {
		return nil, errors.New("signature does not verify")
	}
	return key, nil
}

// Parse checks that compact is one compact JWS with exactly one ES256 signature, the protected
// typ, an embedded public P-256 key and claims with a nonempty string jti, and decodes those
// claims. It does not verify the signature, so nothing it reads is authenticated: anyone can
// write those claims under any key. Only a reader whose answer can refuse a caller, and never
// admits one, uses Parse alone.
//
// Claims must point to a fresh claim struct, and jti must point to that struct's string jti
// field. One encoding/json decode fills both, preserving case-insensitive and last-member
// matching. Errors never include input, key or payload bytes. Parse takes the same grammar as
// Verify and answers each refusal with the same error.
func Parse(compact, typ string, claims any, jti *string) error {
	_, _, err := parse(compact, typ, claims, jti)
	return err
}

// parse is Parse, answering the parsed object and its embedded key for Verify.
func parse(compact, typ string, claims any, jti *string) (*jose.JSONWebSignature, *jose.JSONWebKey, error) {
	signed, err := jose.ParseSignedCompact(compact, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil || len(signed.Signatures) != 1 {
		return nil, nil, errors.New("not a single compact ES256 JWS")
	}
	header := signed.Signatures[0].Protected
	if got, _ := header.ExtraHeaders[jose.HeaderType].(string); got != typ {
		return nil, nil, errors.New("protected typ does not match")
	}
	key := header.JSONWebKey
	if key == nil {
		return nil, nil, errors.New("no embedded public key")
	}
	pub, ok := key.Key.(*ecdsa.PublicKey)
	if !ok || pub.Curve.Params().Name != "P-256" {
		return nil, nil, errors.New("key is not public EC P-256")
	}
	*jti = ""
	if err := json.Unmarshal(signed.UnsafePayloadWithoutVerification(), claims); err != nil || *jti == "" {
		return nil, nil, errors.New("claims need a nonempty string jti")
	}
	return signed, key, nil
}

// StripSpaces removes every unicode.IsSpace rune from raw, for a reader whose grammar takes such a
// rune anywhere in a compact JWS. The original token remains the caller's stored or
// content-addressed text. An input without spaces is not copied.
func StripSpaces(raw string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, raw)
}
