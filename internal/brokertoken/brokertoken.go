// Package brokertoken gives the unit's calls to the Envoy hub a credential:
// it trades the unit's Google ID token at Theorem's secrets broker for an
// access token the hub's listener takes, and presents that token on each call
// beside a DPoP proof (RFC 9449) of the key the token is bound to. The same
// token goes on the unit's NATS connection to the hub (Fresh), beside a proof
// of that key over the server's nonce (ConnectionProof). A call with no
// credential can act as any session at the hub; one with this token acts as
// the session the trade names, and as no other.
//
// The trade is the one a machine's own client makes in legion
// (packages/envoy/internal/cipherclient/brokerclient.go, Client.trade, and
// packages/cipher-client/src/token-client.ts): an RFC 8693 token exchange at
// the broker's POST /v1/oauth/token of a Google identity token
// (urn:envoy:params:oauth:token-type:google-identity) that carries the unit's
// service account in its email claim, under the session name, declining the
// launcher credential, which only a caller that enrols a session key reads,
// and, where the unit can run Envoy's native path, naming the mail paths it
// can run (Config.Paths). The broker accepts the account only while its
// BROKER_VM_SERVICES lists it.
// The ID token's audience is the one the broker's public GET /v1/settings
// answers (google_exchange_audience), as a machine's agent-secrets reads it,
// so the unit needs the broker's URL and nothing else.
package brokertoken

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/uuid"
)

const (
	// settingsPath is the broker's public settings, which name the audience
	// of the Google ID token its exchange takes.
	settingsPath = "/v1/settings"
	// tokenPath is the broker's token endpoint, where every trade is posted.
	tokenPath = "/v1/oauth/token"

	grantTypeTokenExchange = "urn:ietf:params:oauth:grant-type:token-exchange"
	// exchangeClientID is the client every trade names
	// (legion oauthwire.ExchangeClientID).
	exchangeClientID = "dispatch-token-exchange"
	// subjectTokenTypeGoogle is the type a machine's Google identity token is
	// traded under (legion oauthwire.SubjectTokenTypeGoogle).
	subjectTokenTypeGoogle = "urn:envoy:params:oauth:token-type:google-identity"
	// tokenNotActiveCode is the code the hub answers a 401 with when the
	// broker ended the token before it lapsed (legion
	// oauthwire.TokenNotActiveCode).
	tokenNotActiveCode = "BROKER_TOKEN_NOT_ACTIVE"
	// connectionProofMethod and connectionProofTarget are the htm and htu a
	// NATS connection's proof names, in place of an HTTP request's (legion
	// oauthwire.ConnectionProofMethod and ConnectionProofTarget).
	connectionProofMethod = "CONNECT"
	connectionProofTarget = "nats:connect"
	// formPaths and formMember are the form fields a trade names the mail
	// paths the unit's program can run in, and asks for the word Member in the
	// token's authority with (legion oauthwire.FormPaths and FormMember).
	formPaths  = "envoy_paths"
	formMember = "envoy_member"
)

// tokenRenewBefore is how long before its expiry a token is traded again. A
// token that lives less than twice as long is renewed at half its life.
const tokenRenewBefore = 5 * time.Minute

// tokenExpiryMargin is how long before its expiry a token stops being
// presented: a call then waits for a trade instead.
const tokenExpiryMargin = 30 * time.Second

// renewalBackoff is how long after a failed renewal the next one starts,
// while the token held is still presented.
const renewalBackoff = 30 * time.Second

// exchangeTimeout bounds one trade's calls: the settings read, the ID token's
// mint (Google's security token service and IAM Credentials) and the
// broker's answer. The session name's read before them is the store's, which
// takes no context. A trade runs on its own context, so a caller that stops
// waiting leaves it to finish for the next caller.
const exchangeTimeout = 20 * time.Second

// answerLimit bounds what is read of a broker's answer.
const answerLimit = 1 << 20

// Config configures a Source.
type Config struct {
	// BrokerURL is the secrets broker's base URL, such as
	// https://broker.example.test (CheckBrokerURL).
	BrokerURL string
	// Session reads the session name the token acts as, at each trade. The
	// broker holds a name for the first identity that trades under it, and
	// the hub refuses a call that acts as any other session. A read that
	// fails fails the trade, so no call goes out without the token.
	Session func() (string, error)
	// Subject mints the unit's Google ID token for audience, with the
	// service account's email claim, as googleauth.IDToken does with the
	// unit's credential file.
	Subject func(ctx context.Context, audience string) (string, error)
	// Paths are the Envoy mail paths the unit's program can run, such as
	// {"legacy", "native"}. When there are any, each trade names them in
	// envoy_paths, joined by one space, and asks for envoy_member=true, as legion's
	// own client does (cipherclient's Config.Paths): Envoy's move tool moves
	// only a session whose last sign-in named the native path. Empty, a trade
	// names neither.
	Paths []string
	// Client asks the broker; nil means one with exchangeTimeout. It follows
	// no redirect: a trade carries the ID token.
	Client *http.Client
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Logger gets one line for each trade, never a token; nil logs nothing.
	Logger *slog.Logger
}

// Source holds the unit's broker token and the key it is bound to, trades for
// it when there is none, and trades again before it lapses. It never logs or
// reports a token. The key never leaves the process: a restart makes a new one
// and trades again.
type Source struct {
	cfg    Config
	broker *url.URL
	key    *ecdsa.PrivateKey
	jwk    map[string]string
	// refused, when set, is every Token's answer (Refusing).
	refused error

	mu       sync.Mutex
	audience string // read by the one trade in flight alone
	token    string
	renewAt  time.Time
	expireAt time.Time
	margin   time.Duration // the token stops being presented this long before expireAt
	retryAt  time.Time     // no renewal starts before it, after one failed
	renewErr error         // the failure that set retryAt, the answer of a Fresh inside it with no live token
	flight   *flight       // the trade in flight, or nil
	issued   string        // the last token a trade answered, held or dropped: no text prints it
}

// Refusing is a Source whose every Token answers err, so its Transport sends
// no call: the unit was told to use a broker it cannot use, and a call with no
// credential would act as any session at the hub.
func Refusing(err error) *Source { return &Source{refused: err} }

// flight is one trade, which every caller with no live token waits for.
type flight struct {
	done     chan struct{}
	token    string
	expireAt time.Time // the token's expiry, when the trade landed one
	err      error
	waiters  int // the callers that waited for it, counted under Source.mu
}

// CheckBrokerURL parses raw as a broker's base URL: https, or http to a
// loopback host alone, with no user info, query or fragment. The broker's
// settings choose the audience the unit's Google ID token is minted for, so
// a broker on plain http that anyone on the path could answer could have the
// unit mint a token for another service.
func CheckBrokerURL(raw string) (*url.URL, error) {
	broker, err := url.Parse(strings.TrimRight(strings.TrimSpace(raw), "/"))
	switch {
	case err != nil || broker.Host == "":
		return nil, errors.New("it is not an absolute URL")
	case broker.User != nil || broker.RawQuery != "" || broker.ForceQuery || broker.Fragment != "":
		return nil, errors.New("it carries user info, a query or a fragment")
	case broker.Scheme == "https":
		return broker, nil
	case broker.Scheme == "http" && loopback(broker.Hostname()):
		return broker, nil
	}
	return nil, errors.New("it is not https, or http to a loopback host")
}

func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// brokerClient is a copy of client, or one with exchangeTimeout when it is
// nil, that follows no redirect: a trade carries the ID token, and a settings
// read chooses the audience it is minted for.
func brokerClient(client *http.Client) *http.Client {
	if client == nil {
		client = &http.Client{Timeout: exchangeTimeout}
	}
	copied := *client
	copied.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &copied
}

// NewSource makes a Source with a fresh P-256 key. It asks the broker nothing
// until the first Token.
func NewSource(config *Config) (*Source, error) {
	cfg := *config
	broker, err := CheckBrokerURL(cfg.BrokerURL)
	if err != nil {
		return nil, fmt.Errorf("broker token: the broker URL is refused: %w", err)
	}
	if cfg.Session == nil {
		return nil, errors.New("broker token: no session name source")
	}
	if cfg.Subject == nil {
		return nil, errors.New("broker token: no subject token source")
	}
	cfg.Client = brokerClient(cfg.Client)
	cfg.Paths = slices.Clone(cfg.Paths)
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("broker token: make the proof key: %w", err)
	}
	point, err := key.PublicKey.Bytes()
	if err != nil {
		return nil, fmt.Errorf("broker token: read the proof key: %w", err)
	}
	// An uncompressed P-256 point: 0x04, then x and y, 32 bytes each.
	jwk := map[string]string{"kty": "EC", "crv": "P-256", "x": encode(point[1:33]), "y": encode(point[33:65])}
	return &Source{cfg: cfg, broker: broker, key: key, jwk: jwk}, nil
}

// Token returns a token that is good now. While the token held is outside its
// margin (tokenExpiryMargin, or half the token's life for one shorter than a
// minute) it is returned at once, also when it is due for renewal: the
// renewal then runs behind the call, one at a time, and a failed one is tried
// again after renewalBackoff. With no such token the call waits for the one
// trade in flight, which it shares with every other such caller, until ctx
// ends. A final refusal from the broker drops the token held, since the broker
// no longer trades this identity; any other failure keeps it.
func (s *Source) Token(ctx context.Context) (string, error) {
	if s.refused != nil {
		return "", s.refused
	}
	s.mu.Lock()
	now := s.cfg.Now()
	if s.token != "" && now.Before(s.expireAt.Add(-s.margin)) {
		token := s.token
		if !now.Before(s.renewAt) && !now.Before(s.retryAt) && s.flight == nil {
			s.start()
		}
		s.mu.Unlock()
		return token, nil
	}
	f := s.flight
	if f == nil {
		f = s.start()
	}
	f.waiters++
	s.mu.Unlock()
	select {
	case <-f.done:
		return f.token, f.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// Fresh returns a token that is not yet due for renewal, with its expiry, for
// a NATS connection to present: the hub's auth service admits the connection
// only until the token it presented lapses. The token held is returned at once
// before its renewal moment. While a failed renewal's backoff runs no trade
// starts: the token held is returned while it is outside its margin, and the
// failure that started the backoff once it is not. Otherwise the call waits,
// until ctx ends, for the one trade in flight, which it starts when none is;
// when that trade fails, or ctx ends first, and the token held is still
// outside its margin, it returns the token held, so a renewal the broker did
// not answer refuses no connection. A final refusal drops the token held, and
// then the refusal is the answer.
func (s *Source) Fresh(ctx context.Context) (string, time.Time, error) {
	token, expireAt, _, err := s.fresh(ctx, true)
	return token, expireAt, err
}

// Held is the token held, as Fresh answers it, renewing it first when its
// renewal is due, and true; it answers false, and trades nothing, when no
// token is held. It is what a NATS connection's keeper reads: the token an
// HTTP call renewed too, which the connection has yet to present, and never a
// trade for a token nobody holds. The token is empty when the one held has
// entered its margin and could not be renewed, or ctx ended first.
func (s *Source) Held(ctx context.Context) (string, bool) {
	token, _, held, err := s.fresh(ctx, false)
	if !held || err != nil {
		return "", held
	}
	return token, true
}

// fresh is Fresh, and whether a token was held when it was called; with trade
// false it answers at once, with nothing, when none is.
func (s *Source) fresh(ctx context.Context, trade bool) (token string, expireAt time.Time, held bool, err error) {
	if s.refused != nil {
		return "", time.Time{}, false, s.refused
	}
	s.mu.Lock()
	held = s.token != ""
	if !held && !trade {
		s.mu.Unlock()
		return "", time.Time{}, false, nil
	}
	now := s.cfg.Now()
	live := held && now.Before(s.expireAt.Add(-s.margin))
	if now.Before(s.retryAt) {
		current, currentExpiry, failure := s.token, s.expireAt, s.renewErr
		s.mu.Unlock()
		if live {
			return current, currentExpiry, held, nil
		}
		return "", time.Time{}, held, failure
	}
	if live && now.Before(s.renewAt) {
		current, currentExpiry := s.token, s.expireAt
		s.mu.Unlock()
		return current, currentExpiry, held, nil
	}
	f := s.flight
	if f == nil {
		f = s.start()
	}
	f.waiters++
	s.mu.Unlock()
	select {
	case <-f.done:
		if f.err == nil {
			return f.token, f.expireAt, held, nil
		}
	case <-ctx.Done():
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token != "" && s.cfg.Now().Before(s.expireAt.Add(-s.margin)) {
		return s.token, s.expireAt, held, nil
	}
	select {
	case <-f.done:
		if f.err == nil {
			return f.token, f.expireAt, held, nil
		}
		return "", time.Time{}, held, f.err
	default:
		return "", time.Time{}, held, ctx.Err()
	}
}

// RenewalAt is when a renewal of the token held may start: its renewal moment,
// or the end of a failed renewal's backoff when that comes later. It is the
// zero time when no token is held.
func (s *Source) RenewalAt() time.Time {
	if s.refused != nil {
		return time.Time{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token == "" {
		return time.Time{}
	}
	if s.retryAt.After(s.renewAt) {
		return s.retryAt
	}
	return s.renewAt
}

// ConnectionProof is the proof of the source's key a NATS connection presents
// beside token, a token this source traded, to the hub's auth service: a DPoP
// proof whose htm is CONNECT and htu nats:connect, naming the token's hash and
// nonce, the nonce the server sent that one connection (legion's
// cipherclient.ConnectionProof, which ciphertoken.VerifyConnectionProof
// checks). A server sends a nonce whenever it runs an auth service, so a
// connection sent none has nothing that checks a token, and gets no proof.
func (s *Source) ConnectionProof(token, nonce string) (string, error) {
	switch {
	case s.refused != nil:
		return "", s.refused
	case token == "":
		return "", errors.New("broker token: no token to prove a NATS connection for")
	case nonce == "":
		return "", errors.New("broker token: the NATS server sent no nonce, so it runs no auth service and takes no broker token")
	}
	return s.proof(connectionProofMethod, connectionProofTarget, nonce, tokenHash(token))
}

// start begins a trade in flight. The caller holds s.mu.
func (s *Source) start() *flight {
	f := &flight{done: make(chan struct{})}
	s.flight = f
	go s.run(f, s.issued)
	return f
}

// run makes f's trade and keeps what it answers. issued is the last token
// this source got, which no text of the trade may print.
func (s *Source) run(f *flight, issued string) {
	ctx, cancel := context.WithTimeout(context.Background(), exchangeTimeout)
	defer cancel()
	token, lifetime, session, err := s.trade(ctx, issued)
	var refused *refusal
	s.mu.Lock()
	now := s.cfg.Now()
	switch {
	case err == nil:
		s.token, s.issued, s.expireAt = token, token, now.Add(lifetime)
		f.expireAt = s.expireAt
		s.renewAt = s.expireAt.Add(-min(tokenRenewBefore, lifetime/2))
		s.margin = min(tokenExpiryMargin, lifetime/2)
		s.retryAt, s.renewErr = time.Time{}, nil
	case errors.As(err, &refused):
		s.token = ""
	default:
		s.retryAt, s.renewErr = now.Add(renewalBackoff), err
	}
	expireAt := s.expireAt
	s.flight = nil
	f.token, f.err = token, err
	s.mu.Unlock()
	close(f.done)
	if err != nil {
		s.cfg.Logger.Warn("envoy: the broker token trade failed", "error", err)
		return
	}
	s.cfg.Logger.Info("envoy: traded the unit's Google identity for a broker token", "session", session, "expires", expireAt.UTC().Format(time.RFC3339))
}

// Drop forgets token, when it is the one held, so the next call trades again:
// a token the hub said the broker ended, or one its NATS auth service refused
// twice. It reports whether it forgot it.
func (s *Source) Drop(token string) bool {
	if s.refused != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if token == "" || s.token != token {
		return false
	}
	s.token = ""
	return true
}

// refusal is the broker's final refusal of a trade, which no retry of the same
// identity cures: an OAuth error on a 4xx that is no outage (408 or 429), and
// not a refusal of the proof alone, as legion's client reads one
// (cipherclient.RefusedError.Permanent).
type refusal struct{ text string }

func (r *refusal) Error() string { return r.text }

// finalRefusal reports whether a broker's answer of status with the OAuth
// error code is a refusal.
func finalRefusal(status int, code string) bool {
	if status/100 != 4 || status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || code == "" {
		return false
	}
	switch code {
	case "invalid_dpop_proof", "use_dpop_nonce", "membership_held":
		return false
	}
	return true
}

// tokenAnswer is the broker's answer to a trade, as far as this client reads
// it, with the OAuth error of a refusal.
type tokenAnswer struct {
	AccessToken      string `json:"access_token"`
	TokenType        string `json:"token_type"`
	ExpiresIn        int64  `json:"expires_in"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

// trade is one RFC 8693 exchange: the unit's Google ID token for the broker's
// audience, under the session name, declining the launcher credential, with a
// DPoP proof of the source's key. It answers the token, its lifetime and the
// session it acts as. No text it answers holds the ID token or issued.
func (s *Source) trade(ctx context.Context, issued string) (token string, lifetime time.Duration, session string, err error) {
	session, err = s.cfg.Session()
	if err != nil {
		return "", 0, "", fmt.Errorf("broker token: read the session name: %w", err)
	}
	if strings.TrimSpace(session) == "" {
		return "", 0, "", errors.New("broker token: the session name is empty")
	}
	audience, err := s.exchangeAudience(ctx)
	if err != nil {
		return "", 0, session, err
	}
	subject, err := s.cfg.Subject(ctx, audience)
	if err != nil {
		return "", 0, session, fmt.Errorf("broker token: mint the Google ID token: %w", err)
	}
	form := url.Values{
		"grant_type":          {grantTypeTokenExchange},
		"client_id":           {exchangeClientID},
		"subject_token":       {subject},
		"subject_token_type":  {subjectTokenTypeGoogle},
		"session":             {session},
		"launcher_credential": {"false"},
	}
	if len(s.cfg.Paths) > 0 {
		form.Set(formPaths, strings.Join(s.cfg.Paths, " "))
		form.Set(formMember, "true")
	}
	endpoint := s.broker.JoinPath(tokenPath)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, session, fmt.Errorf("broker token: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	proof, err := s.proof(http.MethodPost, proofTarget(endpoint), "", "")
	if err != nil {
		return "", 0, session, err
	}
	req.Header.Set("DPoP", proof)
	resp, err := s.cfg.Client.Do(req)
	if err != nil {
		return "", 0, session, fmt.Errorf("broker token: trade at %s: %s", s.shown(), withheld(urlError(err).Error(), subject, issued))
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, answerLimit))
	if err != nil {
		return "", 0, session, fmt.Errorf("broker token: read the answer of %s: %s", s.shown(), withheld(urlError(err).Error(), subject, issued))
	}
	var answer tokenAnswer
	decodeErr := json.Unmarshal(data, &answer)
	if resp.StatusCode != http.StatusOK {
		text := fmt.Sprintf("broker token: %s refused the trade under session %s: HTTP %d%s",
			s.shown(), session, resp.StatusCode, refusalText(answer, subject, issued))
		if finalRefusal(resp.StatusCode, answer.Error) {
			return "", 0, session, &refusal{text: text}
		}
		return "", 0, session, errors.New(text)
	}
	if decodeErr != nil {
		return "", 0, session, fmt.Errorf("broker token: the answer of %s is not JSON", s.shown())
	}
	if answer.AccessToken == "" {
		return "", 0, session, fmt.Errorf("broker token: the answer of %s has no access_token", s.shown())
	}
	// The hub takes the token under the DPoP scheme alone, beside a proof of
	// the key the broker bound it to.
	if !strings.EqualFold(answer.TokenType, "DPoP") {
		return "", 0, session, fmt.Errorf("broker token: the answer of %s is not a DPoP token", s.shown())
	}
	if answer.ExpiresIn <= 0 {
		return "", 0, session, fmt.Errorf("broker token: the answer of %s names no expiry", s.shown())
	}
	return answer.AccessToken, time.Duration(answer.ExpiresIn) * time.Second, session, nil
}

// exchangeAudience is the audience the broker's exchange takes a machine's
// Google identity token for, read once from its public settings.
func (s *Source) exchangeAudience(ctx context.Context) (string, error) {
	if s.audience != "" {
		return s.audience, nil
	}
	audience, err := readExchangeAudience(ctx, s.cfg.Client, s.broker)
	if err != nil {
		return "", err
	}
	s.audience = audience
	return s.audience, nil
}

// readExchangeAudience reads the audience the broker at broker takes a
// machine's Google identity token for (google_exchange_audience), from its
// public settings, with client.
func readExchangeAudience(ctx context.Context, client *http.Client, broker *url.URL) (string, error) {
	shown := broker.Redacted()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, broker.JoinPath(settingsPath).String(), http.NoBody)
	if err != nil {
		return "", fmt.Errorf("broker token: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("broker token: read the settings of %s: %w", shown, urlError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, answerLimit))
	if err != nil {
		return "", fmt.Errorf("broker token: read the settings of %s: %w", shown, urlError(err))
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("broker token: %s answered its settings HTTP %d", shown, resp.StatusCode)
	}
	var settings struct {
		Audience string `json:"google_exchange_audience"`
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		return "", fmt.Errorf("broker token: the settings of %s are not JSON", shown)
	}
	if strings.TrimSpace(settings.Audience) == "" {
		return "", fmt.Errorf("broker token: %s names no google_exchange_audience, so it trades no machine's Google identity", shown)
	}
	return settings.Audience, nil
}

// GoogleSubject is the unit's Google identity as the subject of a trade at
// the broker, minted as each trade of a Source mints it: an ID token for the
// audience the broker's public settings name, with the unit's service
// account in its email claim, of the type a machine's Google identity is
// traded under. Its Token and Describe are those of legion's cipherclient
// Source, so that client's trades present the same identity as a Source's.
// The audience is read once.
type GoogleSubject struct {
	broker *url.URL
	client *http.Client
	mint   func(ctx context.Context, audience string) (string, error)

	mu       sync.Mutex
	audience string
}

// NewGoogleSubject is the unit's Google identity for trades at the broker at
// brokerURL (CheckBrokerURL): mint mints its ID token for an audience, as
// Config.Subject does. client nil is one with exchangeTimeout; it follows no
// redirect.
func NewGoogleSubject(brokerURL string, mint func(ctx context.Context, audience string) (string, error), client *http.Client) (*GoogleSubject, error) {
	broker, err := CheckBrokerURL(brokerURL)
	if err != nil {
		return nil, fmt.Errorf("broker token: the broker URL is refused: %w", err)
	}
	if mint == nil {
		return nil, errors.New("broker token: no subject token source")
	}
	return &GoogleSubject{broker: broker, client: brokerClient(client), mint: mint}, nil
}

// Token is a fresh Google ID token for the broker's exchange audience, and
// the subject token type it is traded under.
func (g *GoogleSubject) Token(ctx context.Context) (token, tokenType string, err error) {
	g.mu.Lock()
	audience := g.audience
	g.mu.Unlock()
	if audience == "" {
		if audience, err = readExchangeAudience(ctx, g.client, g.broker); err != nil {
			return "", "", err
		}
		g.mu.Lock()
		g.audience = audience
		g.mu.Unlock()
	}
	token, err = g.mint(ctx, audience)
	if err != nil {
		return "", "", fmt.Errorf("broker token: mint the Google ID token: %w", err)
	}
	return token, subjectTokenTypeGoogle, nil
}

// Describe names the identity, for a trade's error: never a token.
func (g *GoogleSubject) Describe() string { return "the unit's Google identity" }

// oauthCodes are the OAuth error codes a refusal prints: those RFC 6749, RFC
// 8693 and RFC 9449 define, and the broker's own. Any other code is the
// broker's text, and prints as other_error.
var oauthCodes = map[string]bool{
	"invalid_request": true, "invalid_client": true, "invalid_grant": true, "unauthorized_client": true,
	"unsupported_grant_type": true, "invalid_scope": true, "invalid_target": true, "access_denied": true,
	"server_error": true, "temporarily_unavailable": true, "invalid_dpop_proof": true, "use_dpop_nonce": true,
	"membership_held": true,
}

// jwtPattern finds a JSON Web Token in a text: two base64url segments after a
// JOSE header's first bytes, which a token or an ID token begins with.
var jwtPattern = regexp.MustCompile(`eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+`)

// refusalText is the broker's OAuth error and its description, after a
// colon, for an error the operator reads. The description is the broker's
// own sentence about the identity or the session, such as an account it does
// not list, as one printable line; one that holds one of secrets (the ID
// token, the last token issued) or any JSON Web Token is left out.
func refusalText(answer tokenAnswer, secrets ...string) string {
	code := strings.TrimSpace(answer.Error)
	if code == "" {
		return ""
	}
	if !oauthCodes[code] {
		return ": other_error"
	}
	description := strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, answer.ErrorDescription)), " ")
	if description == "" || len(description) > 512 || withheld(description, secrets...) != description {
		return ": " + code
	}
	return ": " + code + ": " + description
}

// withheld is text, or "(withheld)" where it holds one of secrets or any JSON
// Web Token: a broker, or a redirect's Location, can repeat one. An empty
// secret is none.
func withheld(text string, secrets ...string) string {
	for _, secret := range secrets {
		if secret != "" && strings.Contains(text, secret) {
			return "(withheld)"
		}
	}
	if jwtPattern.MatchString(text) {
		return "(withheld)"
	}
	return text
}

// shown is the broker's URL as an error may print it, without user info.
func (s *Source) shown() string { return s.broker.Redacted() }

// urlError is err without the URL a *url.Error names, which a caller's error
// names already, as shown.
func urlError(err error) error {
	var failed *url.Error
	if errors.As(err, &failed) {
		return failed.Err
	}
	return err
}

// Transport returns a RoundTripper that presents the source's token on every
// request it sends through base: `Authorization: DPoP <token>` and a DPoP
// proof of the source's key that names the request's method, its URL without
// query or fragment, and the token's hash (ath). A request whose trade fails
// is not sent: it answers the trade's error, so no call goes out without the
// token once a broker is configured. An answer that is no success has each
// copy of the token in its body replaced by "(withheld)", since its error
// text reaches the unit's log. A 401 whose code is BROKER_TOKEN_NOT_ACTIVE,
// the hub's answer to a token the broker ended, drops that token, so the next
// request trades again.
func (s *Source) Transport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return &transport{source: s, base: base}
}

type transport struct {
	source *Source
	base   http.RoundTripper
}

func (t *transport) RoundTrip(r *http.Request) (*http.Response, error) {
	presented, token, err := t.present(r)
	if err != nil {
		// A RoundTripper closes the body it is given, whether it sends the
		// request or not.
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, err
	}
	resp, err := t.base.RoundTrip(presented)
	if err != nil {
		// Go's errors quote a peer's malformed status or header line.
		return nil, withoutToken(err, token)
	}
	if resp.StatusCode/100 == 2 {
		// The body is handed on as it is; an error reading it, such as one
		// quoting a malformed chunk trailer, is not.
		resp.Body = &scrubbedReads{ReadCloser: resp.Body, token: token}
		return resp, nil
	}
	// The caller follows no redirect, and Go's client quotes a Location it
	// cannot parse in its error before it asks the caller's policy.
	resp.Header.Del("Location")
	if code := scrubbed(resp, token); resp.StatusCode == http.StatusUnauthorized && code == tokenNotActiveCode {
		t.source.Drop(token)
	}
	return resp, nil
}

// withoutToken is err, or an error of its text with each copy of token
// replaced by "(withheld)" where it holds one.
func withoutToken(err error, token string) error {
	if text := err.Error(); strings.Contains(text, token) {
		return errors.New(strings.ReplaceAll(text, token, "(withheld)"))
	}
	return err
}

// scrubbedReads is a successful answer's body whose read errors carry no copy
// of token; its bytes are the answer's own.
type scrubbedReads struct {
	io.ReadCloser
	token string
}

func (b *scrubbedReads) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		err = withoutToken(err, b.token)
	}
	return n, err
}

// present is a copy of r that carries the source's token and a proof of its
// key for r, and the token.
func (t *transport) present(r *http.Request) (*http.Request, string, error) {
	token, err := t.source.Token(r.Context())
	if err != nil {
		return nil, "", err
	}
	proof, err := t.source.proof(r.Method, proofTarget(r.URL), "", tokenHash(token))
	if err != nil {
		return nil, "", err
	}
	presented := r.Clone(r.Context())
	presented.Header.Set("Authorization", "DPoP "+token)
	presented.Header.Set("DPoP", proof)
	return presented, token, nil
}

// withheldAnswer is the body a refusal that is not one JSON value is handed
// on as: its own bytes could hold the token in a form no scrub here reads.
const withheldAnswer = `{"error":"(the hub's answer is withheld: it is not JSON)"}`

// scrubbed replaces resp's body with at most answerLimit of it, with no copy
// of token, and answers the JSON code the body names, if any. A JSON body is
// read as its decoded value (numbers kept as written), its strings and keys
// scrubbed, and handed on as that value written again, so the caller reads
// exactly what was scrubbed: an escaped copy or a repeated key cannot bring the
// token back. Any other body is handed on as withheldAnswer. The rest of a
// longer body is dropped unread: the hub's refusals are small JSON, and its
// client reads no more than that limit.
func scrubbed(resp *http.Response, token string) string {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, answerLimit))
	_ = resp.Body.Close()
	read := []byte(withheldAnswer)
	if doc, ok := oneJSONValue(raw); err == nil && ok {
		clean, _ := scrubValue(doc, token)
		if out, marshalErr := json.Marshal(clean); marshalErr == nil {
			read = out
		}
	}
	resp.Body = io.NopCloser(bytes.NewReader(read))
	resp.ContentLength = int64(len(read))
	resp.Header.Set("Content-Length", strconv.Itoa(len(read)))
	var answer struct {
		Code string `json:"code"`
	}
	if json.Unmarshal(read, &answer) != nil {
		return ""
	}
	return answer.Code
}

// oneJSONValue decodes data as exactly one JSON value, its numbers kept as
// written (json.Number), or reports that it is not one.
func oneJSONValue(data []byte) (any, bool) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var doc any
	if decoder.Decode(&doc) != nil {
		return nil, false
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, false
	}
	return doc, true
}

// scrubValue is v, a decoded JSON value, with each copy of token in its
// strings and object keys replaced by "(withheld)", and whether any was.
func scrubValue(v any, token string) (any, bool) {
	switch v := v.(type) {
	case string:
		if strings.Contains(v, token) {
			return strings.ReplaceAll(v, token, "(withheld)"), true
		}
		return v, false
	case []any:
		changed := false
		for i, item := range v {
			var itemChanged bool
			v[i], itemChanged = scrubValue(item, token)
			changed = changed || itemChanged
		}
		return v, changed
	case map[string]any:
		out := make(map[string]any, len(v))
		changed := false
		for key, item := range v {
			cleanKey, keyChanged := scrubValue(key, token)
			cleanItem, itemChanged := scrubValue(item, token)
			out[cleanKey.(string)] = cleanItem
			changed = changed || keyChanged || itemChanged
		}
		return out, changed
	}
	return v, false
}

// proofTarget is a DPoP proof's htu for target: no user info, query or
// fragment (RFC 9449 Section 4.2).
func proofTarget(target *url.URL) string {
	htu := *target
	htu.User, htu.RawQuery, htu.ForceQuery, htu.Fragment, htu.RawFragment = nil, "", false, "", ""
	return htu.String()
}

// tokenHash is a proof's ath for token: the base64url SHA-256 of its value.
func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return encode(sum[:])
}

// proof is one DPoP proof of the source's key (typ dpop+jwt, ES256, the
// public key embedded) naming a fresh jti, htm, htu and the time, and nonce
// and ath when each is not empty.
func (s *Source) proof(method, htu, nonce, ath string) (string, error) {
	header, err := json.Marshal(map[string]any{"typ": "dpop+jwt", "alg": "ES256", "jwk": s.jwk})
	if err != nil {
		return "", fmt.Errorf("broker token: encode the proof header: %w", err)
	}
	claims := map[string]any{"jti": uuid.NewString(), "htm": strings.ToUpper(method), "htu": htu, "iat": s.cfg.Now().Unix()}
	if nonce != "" {
		claims["nonce"] = nonce
	}
	if ath != "" {
		claims["ath"] = ath
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("broker token: encode the proof: %w", err)
	}
	signed := encode(header) + "." + encode(payload)
	digest := sha256.Sum256([]byte(signed))
	r, sig, err := ecdsa.Sign(rand.Reader, s.key, digest[:])
	if err != nil {
		return "", fmt.Errorf("broker token: sign the proof: %w", err)
	}
	// JWS ES256 is r and s, each 32 bytes big-endian (RFC 7518 Section 3.4).
	raw := make([]byte, 64)
	r.FillBytes(raw[:32])
	sig.FillBytes(raw[32:])
	return signed + "." + encode(raw), nil
}

func encode(data []byte) string { return base64.RawURLEncoding.EncodeToString(data) }
