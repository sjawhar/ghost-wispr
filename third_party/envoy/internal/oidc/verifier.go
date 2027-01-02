package oidc

import (
	"context"
	"crypto"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	gooidc "github.com/coreos/go-oidc/v3/oidc"

	"github.com/sjawhar/envoy/clock"
)

var (
	ErrMalformed   = errors.New("oidc: malformed token")
	ErrIssuer      = errors.New("oidc: token from another issuer")
	ErrAudience    = errors.New("oidc: token for another audience")
	ErrExpired     = errors.New("oidc: token expired")
	ErrNotYetValid = errors.New("oidc: token issued in the future")
	ErrCancelled   = errors.New("oidc: verification context ended")
	ErrSignature   = errors.New("oidc: token signature not verified")
)

func Reason(err error) string {
	switch {
	case errors.Is(err, ErrMalformed):
		return "malformed"
	case errors.Is(err, ErrIssuer):
		return "issuer"
	case errors.Is(err, ErrAudience):
		return "audience"
	case errors.Is(err, ErrExpired):
		return "expired"
	case errors.Is(err, ErrNotYetValid):
		return "not-yet-valid"
	case errors.Is(err, ErrCancelled):
		return "cancelled"
	case errors.Is(err, ErrIssuerUnavailable):
		return "unavailable"
	default:
		return "signature"
	}
}

type Claims struct {
	Subject       string
	Issuer        string
	Audience      []string
	Expiry        time.Time
	Username      string
	Groups        []string
	Providers     []string
	Nonce         string
	Name          string
	Email         string
	EmailVerified bool
	HostedDomain  string
}

type cognitoClaims struct {
	Username   string   `json:"cognito:username"`
	Groups     []string `json:"cognito:groups"`
	Nonce      string   `json:"nonce"`
	Identities []struct {
		ProviderName string `json:"providerName"`
	} `json:"identities"`
}

type Verifier struct {
	byAudience []audienceVerifier
	issuer     string
	skipExpiry bool
	clock      clock.Clock
}

func (v *Verifier) now() time.Time {
	if v.clock == nil {
		return time.Now()
	}
	return v.clock.Now()
}

type audienceVerifier struct {
	audience string
	verifier *gooidc.IDTokenVerifier
}

func New(ctx context.Context, issuer, audience string) (*Verifier, error) {
	return NewOn(ctx, issuer, audience, nil)
}

func NewOn(ctx context.Context, issuer, audience string, c clock.Clock) (*Verifier, error) {
	keys, err := NewKeys(ctx, issuer)
	if err != nil {
		return nil, err
	}
	return NewWithKeysOn(issuer, audience, keys, c), nil
}

type KeySource interface {
	Key(ctx context.Context, kid, alg string) (crypto.PublicKey, error)
}

func NewWithKeys(issuer, audience string, keys KeySource) *Verifier {
	return NewWithKeysOn(issuer, audience, keys, nil)
}

func NewWithKeysOn(issuer, audience string, keys KeySource, c clock.Clock) *Verifier {
	return newWithKeys(issuer, []string{audience}, keys, c)
}

func NewWithKeysFor(issuer string, audiences []string, keys KeySource) (*Verifier, error) {
	return NewWithKeysForOn(issuer, audiences, keys, nil)
}

func NewWithKeysForOn(issuer string, audiences []string, keys KeySource, c clock.Clock) (*Verifier, error) {
	if len(audiences) == 0 {
		return nil, errors.New("oidc: a verifier needs one or more audiences")
	}
	return newWithKeys(issuer, audiences, keys, c), nil
}

func newWithKeys(issuer string, audiences []string, keys KeySource, c clock.Clock) *Verifier {
	v := &Verifier{byAudience: make([]audienceVerifier, len(audiences)), issuer: issuer, clock: c}
	set := keySet{keys: keys}
	algs := supportedSigningAlgs()
	for i, audience := range audiences {
		config := &gooidc.Config{
			ClientID:             audience,
			SupportedSigningAlgs: algs,
			Now:                  v.now,
		}
		v.byAudience[i] = audienceVerifier{audience: audience, verifier: gooidc.NewVerifier(issuer, set, config)}
	}
	return v
}

func supportedSigningAlgs() []string {
	algs := make([]string, 0, len(keySetAlgorithms))
	for _, alg := range keySetAlgorithms {
		algs = append(algs, string(alg))
	}
	return algs
}

func UnverifiedIssuer(raw string) (string, error) {
	claims, err := decodeUnverifiedClaims(stripSpaces(raw))
	if err != nil {
		return "", err
	}
	return claims.Issuer, nil
}

func (v *Verifier) Verify(ctx context.Context, raw string) (Claims, error) {
	_, claims, err := v.verify(ctx, raw)
	return claims, err
}

func (v *Verifier) VerifyClaims(ctx context.Context, raw string, into ...any) (Claims, error) {
	token, claims, err := v.verify(ctx, raw)
	if err != nil {
		return Claims{}, err
	}
	for _, target := range into {
		if err := token.Claims(target); err != nil {
			return Claims{}, fmt.Errorf("%w: %v", ErrMalformed, err)
		}
	}
	return claims, nil
}

func (v *Verifier) verify(ctx context.Context, raw string) (*gooidc.IDToken, Claims, error) {
	compact := stripSpaces(raw)
	if !compactSerialization(compact) {
		return nil, Claims{}, fmt.Errorf("%w: not a JWS compact serialization", ErrMalformed)
	}
	keyCtx, keySetErr := withKeySetError(ctx)
	token, err := v.verifierOf(compact).Verify(keyCtx, compact)
	if err != nil {
		return nil, Claims{}, v.classify(ctx, raw, err, keySetErr.err)
	}
	var person cognitoClaims
	if err := token.Claims(&person); err != nil {
		return nil, Claims{}, fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	var providers []string
	for _, identity := range person.Identities {
		providers = append(providers, identity.ProviderName)
	}
	return token, Claims{
		Subject:   token.Subject,
		Issuer:    token.Issuer,
		Audience:  token.Audience,
		Expiry:    token.Expiry,
		Username:  person.Username,
		Groups:    person.Groups,
		Providers: providers,
		Nonce:     person.Nonce,
	}, nil
}

func (v *Verifier) verifierOf(compact string) *gooidc.IDTokenVerifier {
	if len(v.byAudience) > 1 {
		if claims, err := decodeUnverifiedClaims(compact); err == nil {
			if i := slices.IndexFunc(v.byAudience, func(listed audienceVerifier) bool { return slices.Contains(claims.Audience, listed.audience) }); i >= 0 {
				return v.byAudience[i].verifier
			}
		}
	}
	return v.byAudience[0].verifier
}

func (v *Verifier) classify(ctx context.Context, raw string, err, keySetErr error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("%w: %v", ErrCancelled, ctxErr)
	}
	var expired *gooidc.TokenExpiredError
	if errors.As(err, &expired) {
		return fmt.Errorf("%w at %s", ErrExpired, expired.Expiry.UTC().Format(time.RFC3339))
	}
	claims, decodeErr := decodeUnverifiedClaims(raw)
	switch {
	case decodeErr != nil:
		return fmt.Errorf("%w: %v", ErrMalformed, decodeErr)
	case !v.namesIssuer(claims.Issuer):
		return fmt.Errorf("%w: %q, want %q", ErrIssuer, claims.Issuer, v.issuer)
	case !slices.ContainsFunc(claims.Audience, v.lists):
		if len(v.byAudience) == 1 {
			return fmt.Errorf("%w: %q, want %q", ErrAudience, []string(claims.Audience), v.byAudience[0].audience)
		}
		listed := make([]string, len(v.byAudience))
		for i, each := range v.byAudience {
			listed[i] = each.audience
		}
		return fmt.Errorf("%w: %q, want one of %q", ErrAudience, []string(claims.Audience), listed)
	case !v.skipExpiry && claims.Expiry != 0 && time.Unix(int64(claims.Expiry), 0).Before(v.now()):
		return fmt.Errorf("%w at %s", ErrExpired, time.Unix(int64(claims.Expiry), 0).UTC().Format(time.RFC3339))
	case errors.Is(keySetErr, ErrIssuerUnavailable):
		return keySetErr
	case errors.Is(keySetErr, ErrKeySet):
		return fmt.Errorf("%w: %w", ErrIssuerUnavailable, keySetErr)
	default:
		return ErrSignature
	}
}

func (v *Verifier) lists(audience string) bool {
	return slices.ContainsFunc(v.byAudience, func(listed audienceVerifier) bool { return listed.audience == audience })
}

func LooksLikeJWT(s string) bool {
	header := strings.IndexByte(s, '.')
	if header <= 0 {
		return false
	}
	payload := strings.IndexByte(s[header+1:], '.')
	if payload <= 0 {
		return false
	}
	signature := s[header+1+payload+1:]
	return signature != "" && !strings.Contains(signature, ".")
}

type tokenClaims struct {
	Issuer   string   `json:"iss"`
	Audience audience `json:"aud"`
	Expiry   float64  `json:"exp"`
}

type audience []string

func (a *audience) UnmarshalJSON(data []byte) error {
	var one string
	if err := json.Unmarshal(data, &one); err == nil {
		*a = audience{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(data, &many); err != nil {
		return err
	}
	*a = many
	return nil
}

func decodeUnverifiedClaims(raw string) (tokenClaims, error) {
	var claims tokenClaims
	payload, err := tokenPayload(raw)
	if err != nil {
		return claims, err
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return claims, fmt.Errorf("payload is not a claim set: %w", err)
	}
	return claims, nil
}

func tokenPayload(raw string) ([]byte, error) {
	if !LooksLikeJWT(raw) {
		return nil, errors.New("not three dot-separated segments")
	}
	payload, err := base64.RawURLEncoding.DecodeString(raw[strings.IndexByte(raw, '.')+1 : strings.LastIndexByte(raw, '.')])
	if err != nil {
		return nil, fmt.Errorf("payload is not base64url: %w", err)
	}
	return payload, nil
}

func stripSpaces(raw string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, raw)
}

func compactSerialization(raw string) bool {
	if !LooksLikeJWT(raw) {
		return false
	}
	for _, r := range raw {
		if r != '.' && r != '-' && r != '_' && (r < '0' || r > '9') && (r < 'A' || r > 'Z') && (r < 'a' || r > 'z') {
			return false
		}
	}
	return true
}
