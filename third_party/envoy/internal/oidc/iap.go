package oidc

import (
	"context"
	"fmt"
	"strings"
	"time"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	jose "github.com/go-jose/go-jose/v4"

	"github.com/sjawhar/envoy/clock"
)

const IAPIssuer = "https://cloud.google.com/iap"

const IAPKeySetURL = "https://www.gstatic.com/iap/verify/public_key-jwk"

const IAPClockSkew = 30 * time.Second

const iapGoogleAccountSubject = "accounts.google.com:"

type IAPExpiredError struct {
	Claims Claims
}

func (e *IAPExpiredError) Error() string {
	return fmt.Sprintf("%v at %s", ErrExpired, e.Claims.Expiry.UTC().Format(time.RFC3339))
}

func (e *IAPExpiredError) Unwrap() error { return ErrExpired }

type IAPVerifier struct {
	verifier *Verifier
	clock    clock.Clock
}

func NewIAPVerifier(audience string, keys *Keys) *IAPVerifier {
	return NewIAPVerifierOn(audience, keys, nil)
}

func NewIAPVerifierOn(audience string, keys *Keys, c clock.Clock) *IAPVerifier {
	return &IAPVerifier{verifier: &Verifier{
		byAudience: []audienceVerifier{{audience: audience, verifier: gooidc.NewVerifier(IAPIssuer, keySet{keys: keys}, &gooidc.Config{
			ClientID:             audience,
			SupportedSigningAlgs: []string{string(jose.ES256)},
			SkipExpiryCheck:      true,
		})}},
		issuer:     IAPIssuer,
		skipExpiry: true,
	}, clock: c}
}

func (v *IAPVerifier) Verify(ctx context.Context, raw string) (Claims, error) {
	token, claims, err := v.verifier.verify(ctx, raw)
	if err != nil {
		return Claims{}, err
	}
	var times struct {
		Expiry    *float64 `json:"exp"`
		IssuedAt  *float64 `json:"iat"`
		NotBefore *float64 `json:"nbf"`
	}
	if err := token.Claims(&times); err != nil {
		return Claims{}, fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	exp, err := numericDate("exp", times.Expiry)
	if err != nil {
		return Claims{}, err
	}
	issued, err := numericDate("iat", times.IssuedAt)
	if err != nil {
		return Claims{}, err
	}
	var notBefore time.Time
	if times.NotBefore != nil {
		if notBefore, err = numericDate("nbf", times.NotBefore); err != nil {
			return Claims{}, err
		}
	}
	now := time.Now()
	if v.clock != nil {
		now = v.clock.Now()
	}
	switch {
	case issued.After(now.Add(IAPClockSkew)):
		return Claims{}, fmt.Errorf("%w: issued at %s", ErrNotYetValid, issued.UTC().Format(time.RFC3339))
	case notBefore.After(now.Add(IAPClockSkew)):
		return Claims{}, fmt.Errorf("%w: not before %s", ErrNotYetValid, notBefore.UTC().Format(time.RFC3339))
	}
	if err := readWorkspaceClaims(token, &claims); err != nil {
		return Claims{}, fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	claims.Expiry = exp
	claims.EmailVerified = strings.HasPrefix(claims.Subject, iapGoogleAccountSubject)
	if exp.Add(IAPClockSkew).Before(now) {
		return Claims{}, &IAPExpiredError{Claims: claims}
	}
	return claims, nil
}

const maxNumericDate = 253402300799

func numericDate(name string, seconds *float64) (time.Time, error) {
	switch {
	case seconds == nil:
		return time.Time{}, fmt.Errorf("%w: the assertion carries no %s", ErrMalformed, name)
	case !(*seconds >= 0 && *seconds <= maxNumericDate):
		return time.Time{}, fmt.Errorf("%w: the assertion's %s is not a time from 1970 to 9999", ErrMalformed, name)
	}
	return time.Unix(int64(*seconds), 0), nil
}
