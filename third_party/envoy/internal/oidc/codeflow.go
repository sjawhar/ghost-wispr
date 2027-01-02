package oidc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/sjawhar/envoy/clock"
	"github.com/sjawhar/envoy/internal/oauthrefusal"
	"github.com/sjawhar/envoy/internal/redact"
)

const TokenTimeout = 10 * time.Second

func tokenClient(arm WaitArm) *http.Client {
	if arm != nil {
		return armedTokenClient(arm)
	}
	client := unboundedTokenClient()
	client.Timeout = TokenTimeout
	return client
}

func unboundedTokenClient() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

func armedTokenClient(arm WaitArm) *http.Client {
	client := unboundedTokenClient()
	client.Transport = NewArmedTransport(nil, arm, TokenTimeout)
	return client
}

func NewArmedTransport(base http.RoundTripper, arm WaitArm, bound time.Duration) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return armedTransport{base: base, arm: arm, bound: bound}
}

type armedTransport struct {
	base  http.RoundTripper
	arm   WaitArm
	bound time.Duration
}

func (t armedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, release := t.arm(req.Context(), t.bound)
	response, err := t.base.RoundTrip(req.WithContext(ctx))
	if err != nil {
		release()
		return nil, err
	}
	response.Body = &armedBody{ReadCloser: response.Body, release: release}
	return response, nil
}

type armedBody struct {
	io.ReadCloser
	release context.CancelFunc
}

func (b *armedBody) Close() error {
	defer b.release()
	return b.ReadCloser.Close()
}

var signInScopes = []string{gooidc.ScopeOpenID, "email", "profile"}

var ErrNonce = errors.New("oidc: the ID token's nonce is not the sign-in's")

type Session struct {
	Claims       Claims
	RefreshToken string
}

type CodeFlow struct {
	discovery     *discovery[*codeFlowIssuer]
	hostedDomain  string
	http          *http.Client
	refreshClient *http.Client
	revokeClient  *http.Client
	tokenArm      WaitArm
}

type codeFlowIssuer struct {
	verifier      *Verifier
	config        oauth2.Config
	revocationURL string
}

func NewCodeFlow(issuer, clientID, clientSecret, hostedDomain string, opts ...LazyOption) *CodeFlow {
	return NewCodeFlowOn(issuer, clientID, clientSecret, hostedDomain, clock.Real(), opts...)
}

func NewCodeFlowOn(issuer, clientID, clientSecret, hostedDomain string, c clock.Clock, opts ...LazyOption) *CodeFlow {
	settings := lazyOptionsOf(opts)
	tokenArm := settings.arm.or(c.WithTimeout)
	return &CodeFlow{
		discovery: newDiscovery(issuer, func(ctx context.Context) (*codeFlowIssuer, error) {
			return discoverCodeFlow(ctx, issuer, clientID, clientSecret, settings.arm)
		}, settings),
		hostedDomain:  hostedDomain,
		http:          tokenClient(settings.arm),
		refreshClient: armedTokenClient(tokenArm),
		revokeClient:  unboundedTokenClient(),
		tokenArm:      tokenArm,
	}
}

func (f *CodeFlow) SpaceFailuresOn(c clock.Clock) { f.discovery.now = c.Now }

func discoverCodeFlow(ctx context.Context, issuer, clientID, clientSecret string, arm WaitArm) (*codeFlowIssuer, error) {
	provider, err := gooidc.NewProvider(ctx, issuer)
	if err != nil {
		return nil, fmt.Errorf("oidc: discovering issuer %s: %w", redact.URL(issuer), issuerError(issuer, err))
	}
	endpoint := provider.Endpoint()
	if endpoint.AuthURL == "" || endpoint.TokenURL == "" {
		return nil, fmt.Errorf("oidc: issuer %s names no authorization_endpoint or token_endpoint in its discovery document, so it offers no sign-in", redact.URL(issuer))
	}
	var metadata struct {
		JWKSURI            string         `json:"jwks_uri"`
		RevocationEndpoint endpointString `json:"revocation_endpoint"`
		TokenAuthMethods   authMethods    `json:"token_endpoint_auth_methods_supported"`
	}
	if err := provider.Claims(&metadata); err != nil {
		return nil, fmt.Errorf("oidc: read issuer %s's jwks_uri, revocation_endpoint and token_endpoint_auth_methods_supported: %w", redact.URL(issuer), issuerError(issuer, err))
	}
	keys, err := keysAt(issuer, metadata.JWKSURI, arm)
	if err != nil {
		return nil, err
	}
	endpoint.AuthStyle = tokenAuthStyle(metadata.TokenAuthMethods)
	return &codeFlowIssuer{
		verifier: newWithKeys(issuer, []string{clientID}, keys, nil),
		config: oauth2.Config{
			ClientID:     clientID,
			ClientSecret: clientSecret,
			Endpoint:     endpoint,
			Scopes:       signInScopes,
		},
		revocationURL: string(metadata.RevocationEndpoint),
	}, nil
}

type endpointString string

func (s *endpointString) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		return errors.New("revocation_endpoint is null, not a string")
	}
	var endpoint string
	if err := json.Unmarshal(data, &endpoint); err != nil {
		return fmt.Errorf("revocation_endpoint is not a string: %w", err)
	}
	*s = endpointString(endpoint)
	return nil
}

type authMethods []string

func (m *authMethods) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		return errors.New("token_endpoint_auth_methods_supported is null, not an array of strings")
	}
	var elements []*string
	if err := json.Unmarshal(data, &elements); err != nil {
		return fmt.Errorf("token_endpoint_auth_methods_supported is not an array of strings: %w", err)
	}
	methods := make(authMethods, len(elements))
	for n, element := range elements {
		if element == nil {
			return fmt.Errorf("token_endpoint_auth_methods_supported[%d] is null, not a string", n)
		}
		methods[n] = *element
	}
	*m = methods
	return nil
}

func tokenAuthStyle(methods []string) oauth2.AuthStyle {
	switch {
	case slices.Contains(methods, "client_secret_basic"):
		return oauth2.AuthStyleInHeader
	case slices.Contains(methods, "client_secret_post"):
		return oauth2.AuthStyleInParams
	}
	return oauth2.AuthStyleAutoDetect
}

func (f *CodeFlow) Discover(ctx context.Context) error {
	_, err := f.discovery.discover(ctx)
	return err
}

func (f *CodeFlow) Discovered() bool { return f.discovery.done() }

func (f *CodeFlow) Run(ctx context.Context) { f.discovery.run(ctx) }

func (f *CodeFlow) AuthURL(ctx context.Context, redirectURL, state, nonce string) (string, error) {
	issuer, err := f.discovery.discover(ctx)
	if err != nil {
		return "", err
	}
	options := append(redirectTo(redirectURL), gooidc.Nonce(nonce))
	if f.hostedDomain != "" {
		options = append(options, oauth2.AccessTypeOffline, oauth2.SetAuthURLParam("prompt", "consent"), oauth2.SetAuthURLParam("hd", f.hostedDomain))
	}
	return issuer.config.AuthCodeURL(state, options...), nil
}

const MaxCallbackCode = 2048

func (f *CodeFlow) Exchange(ctx context.Context, redirectURL, code, nonce string) (Session, error) {
	session, err := f.exchange(ctx, redirectURL, code, nonce)
	if err != nil {
		return Session{}, err
	}
	if session.RefreshToken == "" {
		return Session{}, errors.New("oidc: the issuer returned no refresh token")
	}
	return session, nil
}

func (f *CodeFlow) exchange(ctx context.Context, redirectURL, code, nonce string, options ...oauth2.AuthCodeOption) (Session, error) {
	issuer, err := f.discovery.discover(ctx)
	if err != nil {
		return Session{}, err
	}
	answered := &oauthrefusal.Recorder{}
	token, err := issuer.config.Exchange(oauthrefusal.Record(f.tokenContext(ctx), answered), code, append(redirectTo(redirectURL), options...)...)
	if err != nil {
		readErr := answered.ReadErr()
		whole := answered.Status != 0 && readErr == nil
		refused := printedAnswer(err, issuer.config.Endpoint.TokenURL)
		switch {
		case whole && !oauthrefusal.Outage(answered.Status):
			return Session{}, fmt.Errorf("oidc: exchange code: %w", refused)
		case !whole && callerGone(ctx, errors.Join(err, readErr)):
			return Session{}, fmt.Errorf("oidc: exchange code: %w: %w", ctx.Err(), refused)
		}
		return Session{}, fmt.Errorf("oidc: exchange code: %w: %w", ErrIssuerUnavailable, refused)
	}
	session, err := f.session(ctx, issuer, token)
	if err != nil {
		return Session{}, err
	}
	if nonce == "" || session.Claims.Nonce != nonce {
		return Session{}, ErrNonce
	}
	return session, nil
}

func printedAnswer(err error, tokenURL string) error {
	var answer *oauth2.RetrieveError
	switch {
	case !errors.As(err, &answer):
		return err
	case answer.ErrorCode == "" || answer.ErrorURI != "":
		return redact.Class(err)
	}
	return redact.CauseAt(err, tokenURL, tokenURL)
}

func callerGone(ctx context.Context, err error) bool {
	cause := ctx.Err()
	return cause != nil && errors.Is(err, cause)
}

type OnlineSignIn struct {
	State         string
	Nonce         string
	Verifier      string
	LoginHint     string
	SelectAccount bool
}

func (f *CodeFlow) OnlineAuthURL(ctx context.Context, redirectURL string, signIn OnlineSignIn) (string, error) {
	issuer, err := f.discovery.discover(ctx)
	if err != nil {
		return "", err
	}
	options := append(redirectTo(redirectURL), gooidc.Nonce(signIn.Nonce), oauth2.S256ChallengeOption(signIn.Verifier))
	if f.hostedDomain != "" {
		options = append(options, oauth2.SetAuthURLParam("hd", f.hostedDomain))
	}
	if signIn.LoginHint != "" {
		options = append(options, oauth2.SetAuthURLParam("login_hint", signIn.LoginHint))
	}
	if signIn.SelectAccount {
		options = append(options, oauth2.SetAuthURLParam("prompt", "select_account"))
	}
	return issuer.config.AuthCodeURL(signIn.State, options...), nil
}

func redirectTo(redirectURL string) []oauth2.AuthCodeOption {
	if redirectURL == "" {
		return nil
	}
	return []oauth2.AuthCodeOption{oauth2.SetAuthURLParam("redirect_uri", redirectURL)}
}

func (f *CodeFlow) OnlineExchange(ctx context.Context, redirectURL, code string, signIn OnlineSignIn) (Claims, error) {
	if signIn.Nonce == "" || signIn.Verifier == "" {
		return Claims{}, errors.New("oidc: an online sign-in needs its nonce and PKCE verifier")
	}
	session, err := f.exchange(ctx, redirectURL, code, signIn.Nonce, oauth2.VerifierOption(signIn.Verifier))
	if err != nil {
		return Claims{}, err
	}
	return session.Claims, nil
}

func (f *CodeFlow) Refresh(ctx context.Context, refreshToken string) (Session, error) {
	issuer, err := f.discovery.discover(ctx)
	if err != nil {
		return Session{}, err
	}
	requestCtx := context.WithValue(ctx, oauth2.HTTPClient, f.refreshClient)
	token, err := issuer.config.TokenSource(requestCtx, &oauth2.Token{RefreshToken: refreshToken}).Token()
	if err != nil {
		refused := printedAnswer(err, issuer.config.Endpoint.TokenURL)
		if oauthrefusal.EndsGrant(err) {
			return Session{}, fmt.Errorf("oidc: refresh: %w: %w", ErrGrantRefused, refused)
		}
		return Session{}, fmt.Errorf("oidc: refresh: %w: %w", ErrIssuerUnavailable, refused)
	}
	session, err := f.session(ctx, issuer, token)
	if err != nil {
		return Session{}, fmt.Errorf("oidc: refresh: %w: %w", ErrIssuerUnavailable, err)
	}
	return session, nil
}

type revocationRefusedError struct {
	status int
	code   string
}

func (e *revocationRefusedError) Error() string {
	if e.code == "" {
		return fmt.Sprintf("oidc: revoke: the issuer answered HTTP %d", e.status)
	}
	return fmt.Sprintf("oidc: revoke: the issuer answered HTTP %d %s", e.status, e.code)
}

func (e *revocationRefusedError) RefusalLogFields() []any {
	if e.code == "" {
		return []any{"upstream_status", e.status}
	}
	return []any{"upstream_status", e.status, "upstream_code", e.code}
}

func (f *CodeFlow) Revoke(ctx context.Context, refreshToken string) error {
	issuer, err := f.discovery.discover(ctx)
	if err != nil {
		return err
	}
	if issuer.revocationURL == "" {
		return errors.New("oidc: revoke: the issuer names no revocation_endpoint in its discovery document")
	}
	ctx, cancel := f.tokenArm(ctx, TokenTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, issuer.revocationURL, strings.NewReader(url.Values{"token": {refreshToken}}.Encode()))
	if err != nil {
		return fmt.Errorf("oidc: revoke: %w", err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.SetBasicAuth(url.QueryEscape(issuer.config.ClientID), url.QueryEscape(issuer.config.ClientSecret))
	response, err := f.revokeClient.Do(request)
	if err != nil {
		return fmt.Errorf("oidc: revoke: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		return nil
	}
	var body struct {
		Error string `json:"error"`
	}
	if json.NewDecoder(io.LimitReader(response.Body, 4096)).Decode(&body) != nil {
		return &revocationRefusedError{status: response.StatusCode}
	}
	return &revocationRefusedError{status: response.StatusCode, code: redact.Code(body.Error)}
}

func (f *CodeFlow) session(ctx context.Context, issuer *codeFlowIssuer, token *oauth2.Token) (Session, error) {
	raw, ok := token.Extra("id_token").(string)
	if !ok || raw == "" {
		return Session{}, errors.New("oidc: the issuer's token response carries no id_token")
	}
	verified, claims, err := issuer.verifier.verify(ctx, raw)
	if err != nil {
		return Session{}, fmt.Errorf("oidc: ID token rejected (%s): %w", Reason(err), err)
	}
	var profile struct {
		Name json.RawMessage `json:"name"`
	}
	if err := verified.Claims(&profile); err != nil {
		return Session{}, fmt.Errorf("oidc: ID token rejected (malformed): %w", err)
	}
	claims.Name = jsonString(profile.Name)
	if f.hostedDomain != "" {
		if err := readWorkspaceClaims(verified, &claims); err != nil {
			return Session{}, fmt.Errorf("oidc: ID token rejected (malformed): %w", err)
		}
	}
	return Session{Claims: claims, RefreshToken: token.RefreshToken}, nil
}

type workspaceClaims struct {
	Email         json.RawMessage `json:"email"`
	EmailVerified json.RawMessage `json:"email_verified"`
	HostedDomain  json.RawMessage `json:"hd"`
}

func readWorkspaceClaims(token *gooidc.IDToken, claims *Claims) error {
	var workspace workspaceClaims
	if err := token.Claims(&workspace); err != nil {
		return fmt.Errorf("payload is not a claim set: %w", err)
	}
	claims.Email = jsonString(workspace.Email)
	claims.HostedDomain = jsonString(workspace.HostedDomain)
	claims.EmailVerified = string(workspace.EmailVerified) == "true" || jsonString(workspace.EmailVerified) == "true"
	return nil
}

func jsonString(value json.RawMessage) string {
	var text string
	if json.Unmarshal(value, &text) != nil {
		return ""
	}
	return text
}

func (f *CodeFlow) tokenContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, oauth2.HTTPClient, f.http)
}
