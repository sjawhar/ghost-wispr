package cipherclient

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	"golang.org/x/oauth2"

	"github.com/sjawhar/envoy/internal/cipher/jws"
	"github.com/sjawhar/envoy/internal/cipher/oauthwire"
	"github.com/sjawhar/envoy/internal/oauthrefusal"
	"github.com/sjawhar/envoy/internal/redact"
)

var SignInScopes = []string{"openid", "email"}

var idTokenAlgorithms = []jose.SignatureAlgorithm{jose.RS256, jose.RS384, jose.RS512, jose.ES256, jose.ES384, jose.ES512, jose.PS256, jose.PS384, jose.PS512}

type DeviceFlow struct {
	Issuer                 string
	ClientID, ClientSecret string
	HTTP                   *http.Client

	mu     sync.Mutex
	config *oauth2.Config
}

type SignIn struct {
	Person       string
	IDToken      string
	RefreshToken string
}

func (d *DeviceFlow) discover(ctx context.Context) (*oauth2.Config, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.config != nil {
		return d.config, nil
	}
	answered := &oauthrefusal.Recorder{}
	provider, err := gooidc.NewProvider(oauthrefusal.Record(d.context(ctx), answered), d.Issuer)
	readErr := answered.ReadErr()
	switch {
	case err != nil && readErr != nil:
		return nil, fmt.Errorf("read %s: %w", d.issuer(), redact.Masked(errors.Join(err, readErr), redact.Class(readErr).Error()))
	case err != nil && answered.Status/100 > 2:
		return nil, fmt.Errorf("read %s: %w", d.issuer(), redact.Masked(err, redact.Answered(answered.Status, nil)))
	case err != nil && answered.Status != 0:
		return nil, fmt.Errorf("read %s: its discovery document names another issuer or is not one", d.issuer())
	case err != nil:
		return nil, fmt.Errorf("read %s: %w", d.issuer(), redact.Class(err))
	}
	endpoint := provider.Endpoint()
	if endpoint.DeviceAuthURL == "" || endpoint.TokenURL == "" {
		return nil, fmt.Errorf("%s names no device_authorization_endpoint or token_endpoint, so it serves no device sign-in", d.issuer())
	}
	endpoint.AuthStyle = oauth2.AuthStyleInParams
	d.config = &oauth2.Config{ClientID: d.ClientID, ClientSecret: d.ClientSecret, Endpoint: endpoint, Scopes: SignInScopes}
	return d.config, nil
}

func (d *DeviceFlow) issuer() string {
	return "the sign-in issuer (" + SignInIssuerVar + " names " + redact.URL(d.Issuer) + ")"
}

func (d *DeviceFlow) context(ctx context.Context) context.Context {
	if d.HTTP == nil {
		return ctx
	}
	return context.WithValue(ctx, oauth2.HTTPClient, d.HTTP)
}

func (d *DeviceFlow) Start(ctx context.Context) (*oauth2.DeviceAuthResponse, error) {
	config, err := d.discover(ctx)
	if err != nil {
		return nil, err
	}
	answer, err := config.DeviceAuth(d.context(ctx))
	if err != nil {
		return nil, fmt.Errorf("ask %s for a sign-in code: %w", d.issuer(), redact.Class(err))
	}
	if answer.DeviceCode == "" || answer.UserCode == "" {
		return nil, fmt.Errorf("%s answered no device code to poll or no code for the person to type", d.issuer())
	}
	return answer, nil
}

func (d *DeviceFlow) Wait(ctx context.Context, authorization *oauth2.DeviceAuthResponse) (*SignIn, error) {
	config, err := d.discover(ctx)
	if err != nil {
		return nil, err
	}
	bounded := *authorization
	BoundDeviceAuth(&bounded, time.Now())
	token, err := config.DeviceAccessToken(d.context(ctx), &bounded)
	if err != nil {
		return nil, fmt.Errorf("wait for the sign-in at %s: %w", d.issuer(), redact.Class(err))
	}
	return d.signIn(token, true)
}

const (
	defaultDeviceInterval = 5
	LeastDeviceInterval   = 1
	mostDeviceLifetime    = time.Hour
	MostDeviceInterval    = int64(mostDeviceLifetime / time.Second)
)

func BoundDeviceAuth(da *oauth2.DeviceAuthResponse, now time.Time) (hourEnds bool) {
	da.Interval = min(max(cmp.Or(da.Interval, defaultDeviceInterval), LeastDeviceInterval), MostDeviceInterval)
	hourEnds = da.Expiry.IsZero() || da.Expiry.Sub(now) > mostDeviceLifetime
	left := mostDeviceLifetime
	if !hourEnds {
		left = da.Expiry.Sub(now)
	}
	da.Expiry = now.Add(left)
	return hourEnds
}

var ErrSignInEnded = errors.New("the issuer no longer honours this sign-in")

func (d *DeviceFlow) Refresh(ctx context.Context, refreshToken string) (*SignIn, error) {
	config, err := d.discover(ctx)
	if err != nil {
		return nil, err
	}
	token, err := config.TokenSource(d.context(ctx), &oauth2.Token{RefreshToken: refreshToken}).Token()
	if err != nil {
		if oauthrefusal.EndsGrant(err) {
			return nil, WithHint(fmt.Errorf("%s: %w", d.issuer(), ErrSignInEnded), FailureSignInRefused)
		}
		return nil, fmt.Errorf("renew the sign-in at %s: %w", d.issuer(), redact.Class(err))
	}
	return d.signIn(token, false)
}

func (d *DeviceFlow) signIn(token *oauth2.Token, needRefresh bool) (*SignIn, error) {
	idToken, _ := token.Extra("id_token").(string)
	if idToken == "" {
		return nil, fmt.Errorf("%s answered no id_token: the sign-in asked for the %q scope and must be answered one", d.issuer(), "openid")
	}
	if needRefresh && token.RefreshToken == "" {
		return nil, fmt.Errorf("%s answered no refresh token, so this machine could not renew the sign-in without the person again", d.issuer())
	}
	person, err := PersonOf(idToken)
	if err != nil {
		return nil, err
	}
	return &SignIn{Person: person, IDToken: idToken, RefreshToken: token.RefreshToken}, nil
}

func PersonOf(idToken string) (string, error) {
	parsed, err := jose.ParseSignedCompact(jws.StripSpaces(idToken), idTokenAlgorithms)
	if err != nil {
		return "", errors.New("the identity token the sign-in answered is not a signed JWT this client reads")
	}
	var claims struct {
		Email string `json:"email"`
	}
	if err := json.Unmarshal(parsed.UnsafePayloadWithoutVerification(), &claims); err != nil {
		return "", errors.New("the identity token the sign-in answered carries claims that are not a JSON object of strings")
	}
	if !strings.Contains(claims.Email, "@") {
		return "", errors.New("the identity token carries no email claim of an address's shape, so it names no person")
	}
	return strings.ToLower(claims.Email), nil
}

type PersonIdentity struct {
	Flow         *DeviceFlow
	RefreshToken string
	Person       string
}

func (p *PersonIdentity) Token(ctx context.Context) (string, string, error) {
	signIn, err := p.Flow.Refresh(ctx, p.RefreshToken)
	if err != nil {
		return "", "", err
	}
	return signIn.IDToken, oauthwire.SubjectTokenTypePerson, nil
}

func (p *PersonIdentity) Describe() string {
	return p.Person + "'s sign-in on this machine"
}
