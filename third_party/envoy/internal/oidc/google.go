package oidc

import (
	"context"
	"fmt"
)

const GoogleIssuer = "https://accounts.google.com"

const googleSchemelessIssuer = "accounts.google.com"

func (v *Verifier) namesIssuer(iss string) bool { return issuerNamed(v.issuer, iss) }

func issuerNamed(issuer, iss string) bool {
	return iss == issuer || issuer == GoogleIssuer && iss == googleSchemelessIssuer
}

func CanonicalIssuer(iss string) string {
	if iss == googleSchemelessIssuer {
		return GoogleIssuer
	}
	return iss
}

func (v *Verifier) VerifyGoogleIdentity(ctx context.Context, raw string) (Claims, error) {
	token, claims, err := v.verify(ctx, raw)
	if err != nil {
		return Claims{}, err
	}
	if err := readWorkspaceClaims(token, &claims); err != nil {
		return Claims{}, fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	return claims, nil
}
