package cipherclient

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/oauth2"

	"github.com/sjawhar/envoy/cipheraddr"
	"github.com/sjawhar/envoy/clock"
	"github.com/sjawhar/envoy/internal/cipher/oauthwire"
	"github.com/sjawhar/envoy/internal/ctxlock"
	"github.com/sjawhar/envoy/internal/oauthrefusal"
	"github.com/sjawhar/envoy/internal/redact"
	"github.com/sjawhar/envoy/internal/redirects"
	"github.com/sjawhar/envoy/internal/serverwait"
	"github.com/sjawhar/envoy/listenerwire/native"
)

const (
	TokenPath              = "/v1/oauth/token"
	GrantTypeTokenExchange = "urn:ietf:params:oauth:grant-type:token-exchange"

	CredentialRenewBefore = 15 * time.Minute
	SignInAskEvery        = CredentialRenewBefore / 3
	liveMargin            = 10 * time.Second
	defaultRetryWait      = 15 * time.Second
	maxRetryWait          = 5 * time.Minute
	liveRetryLeast        = time.Second
	unregisteredLogEvery  = 30 * time.Minute
	maxRetryAfter         = time.Minute
	callBound             = 2 * time.Minute
	issuerUnavailable     = "ISSUER_UNAVAILABLE"

	replacedNamed = 16
)

// PathTryAgain is the Token.PathProblem of an answer that could not tell the session's mail path.
// The hub refuses such a token for good, so a Client asks for another one every PathAskEvery.
const PathTryAgain = "try_again"

// PathAnotherList is the Token.PathProblem of an answer whose list of projects differs, in the parts
// that Token.ListDiffers names, from the one that the session's connections hold. The hub admits the
// token once that list is free.
const PathAnotherList = "another_list"

// PathAskEvery is how far apart a client asks for a new token because the hub refuses the one it
// has.
const PathAskEvery = 30 * time.Second

// Token is one of the broker's access tokens. Path is the session's mail path and PathProblem why
// its program gets no mail with this token, each as the broker words it and "" where it said none:
// with a problem and no path the path is unknown, and with neither the broker told nothing of it.
// PathPlace is how many times the path was changed until the broker read it, 0 for a session that
// never moved, and nil where the broker did not say it.
// ListDiffers is one or more of the words projects, access and identity, joined by one space.
type Token struct {
	AccessToken         string
	TokenType           string
	Expiry              time.Time
	CredentialID        string
	CredentialExpiresAt time.Time
	Scope               string
	ApproveRequest      *ApproveRequest
	Path                string
	PathPlace           *int64
	PathProblem         string
	ListDiffers         string
	authority           json.RawMessage
	renewsAt            time.Time
}

// ErrNoAuthority is that the auth service answered a token without its authority, as one of a release
// before the member does, so its session cannot compute the subject of a role send.
var ErrNoAuthority = errors.New("the auth service named no authority for this token")

// Authority is what the token may do, as the answer of its trade stated it. A renewed token brings its
// own, so a caller takes the authority and whatever it computes from it from one Token. An answer with
// no authority, or with one outside the form, still gives a token that serves everything else.
//
// It reads the members' values and not the one text of native.DecodeTokenAnswer, since a JSON writer
// may escape a character such as & in an object that stands inside another.
func (t *Token) Authority() (native.TokenAnswer, error) {
	if t.authority == nil {
		return native.TokenAnswer{}, ErrNoAuthority
	}
	var authority native.TokenAnswer
	if err := json.Unmarshal(t.authority, &authority); err != nil {
		return native.TokenAnswer{}, err
	}
	return authority, nil
}

type ApproveRequest struct {
	State           string
	Code            string
	ExpiresAt       time.Time
	VerificationURI string
}

type RefusedError struct {
	Status            int
	Code, Description string
	Identity          string
	answer            oauth2.RetrieveError
}

func newRefusedError(identity string, status int, code, description string) *RefusedError {
	return &RefusedError{
		Status: status, Code: code, Description: description, Identity: identity,
		answer: oauth2.RetrieveError{
			Response:         &http.Response{StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status))},
			ErrorCode:        code,
			ErrorDescription: description,
		},
	}
}

func refusedIdentity(s Source) string {
	if person, ok := s.(*PersonIdentity); ok {
		return person.Describe()
	}
	return "this machine's identity"
}

func (e *RefusedError) Error() string { return e.PrintableText() }

func (e *RefusedError) PrintableText() string {
	identity := e.Identity
	if identity == "" {
		identity = "the identity traded"
	}
	status := 0
	if e.answer.Response != nil {
		status = e.answer.Response.StatusCode
	}
	if e.answer.ErrorDescription == "" {
		return fmt.Sprintf("the secrets broker refused %s: HTTP %d %s", identity, status, e.answer.ErrorCode)
	}
	return fmt.Sprintf("the secrets broker refused %s: HTTP %d %s: %s", identity, status, e.answer.ErrorCode, e.answer.ErrorDescription)
}

func (e *RefusedError) Unwrap() error { return &e.answer }

func (e *RefusedError) saidCode() string {
	if redact.Cut(e.answer.Body) {
		return ""
	}
	return e.Code
}

func (e *RefusedError) Permanent() bool {
	switch {
	case oauthrefusal.Outage(e.Status), e.Code == "invalid_dpop_proof", e.Code == "use_dpop_nonce", e.PodSessionUnregistered(),
		e.Code == oauthwire.MembershipHeld:
		return false
	}
	return true
}

func (e *RefusedError) PodSessionUnregistered() bool {
	return e.Code == "invalid_grant" && strings.HasPrefix(e.Description, oauthwire.PodSessionNotRegistered+":")
}

func IsFinalRefusal(err error) bool {
	var refused *RefusedError
	return (errors.As(err, &refused) && refused.Permanent()) || errors.Is(err, ErrSignInEnded)
}

type UnavailableError struct {
	Status           int
	OAuthError, Code string
	RetryAfter       time.Duration
	text, unquoted   string
}

func (e *UnavailableError) Error() string { return e.text }

func (e *UnavailableError) IssuerUnavailable() bool { return e.Code == issuerUnavailable }

type outageGate struct {
	until  time.Time
	outage *UnavailableError
}

// Config is what a Client trades and for whom. Paths are the mail paths that the session's program
// can run; a trade that names them also asks for the word Member in the token's authority. Replaces
// are the sessions that this one replaces, the newest first: each trade names the first 16 until the
// session is admitted at the hub (Client.Admitted). A trade says nothing of either where it is empty.
type Config struct {
	BrokerURL            cipheraddr.Address
	Key                  *ecdsa.PrivateKey
	Subject              Source
	Actor                Source
	Session              string
	Projects             []string
	NoLauncherCredential bool
	Scope                string
	AsOf                 string
	ApproveRequest       bool
	Paths                []string
	Replaces             []string
	HTTP                 *http.Client
	UserAgent            string
	Log                  *slog.Logger
	Now                  func() time.Time
	After                func(time.Duration) <-chan time.Time
}

type Client struct {
	brokerURL            cipheraddr.Address
	key                  *ecdsa.PrivateKey
	subject              Source
	actor                Source
	session              string
	file                 *tokenFile
	projects             string
	noLauncherCredential bool
	scope                string
	asOf                 string
	approveRequest       bool
	paths                string
	replaces             string
	admitted             atomic.Bool
	http                 *http.Client
	userAgent            string
	log                  *slog.Logger
	now                  func() time.Time
	after                func(time.Duration) <-chan time.Time
	timeouts             clock.Timeouts
	wake                 chan struct{}

	mu      sync.Mutex
	armedMu ctxlock.Mutex
	held    atomic.Pointer[Token]
	gate    atomic.Pointer[outageGate]
}

func WithoutTrailingSlashes(raw string) string { return strings.TrimRight(raw, "/") }

func New(cfg Config) (*Client, error) {
	brokerURL := cipheraddr.New(WithoutTrailingSlashes(strings.TrimSpace(cfg.BrokerURL.Raw())))
	if err := brokerURL.RefuseProxiedLocalhost("brokerclient: the broker URL"); err != nil {
		return nil, err
	}
	switch {
	case brokerURL.Empty():
		return nil, errors.New("brokerclient: no broker URL")
	case cfg.Key == nil:
		return nil, errors.New("brokerclient: no DPoP key: a trade is judged on a proof of the caller's own key")
	case cfg.Subject == nil:
		return nil, errors.New("brokerclient: no subject token source: nothing names the identity to trade")
	}
	if oauthwire.ValidProjects(cfg.Projects) != nil {
		return nil, fmt.Errorf("brokerclient: the projects to trade for are not at most %d project keys, sorted and each named once", oauthwire.MaxProjects)
	}
	client := &Client{
		wake:                 make(chan struct{}, 1),
		brokerURL:            brokerURL,
		key:                  cfg.Key,
		subject:              cfg.Subject,
		actor:                cfg.Actor,
		session:              cfg.Session,
		projects:             oauthwire.JoinProjects(cfg.Projects),
		noLauncherCredential: cfg.NoLauncherCredential,
		scope:                cfg.Scope,
		asOf:                 cfg.AsOf,
		approveRequest:       cfg.ApproveRequest,
		paths:                strings.Join(cfg.Paths, " "),
		replaces:             strings.Join(cfg.Replaces[:min(len(cfg.Replaces), replacedNamed)], " "),
		http:                 cfg.HTTP,
		userAgent:            cfg.UserAgent,
		log:                  cfg.Log,
		now:                  cfg.Now,
		after:                cfg.After,
	}
	if client.http == nil {
		client.http = http.DefaultClient
	}
	if client.now == nil {
		client.now = time.Now
	}
	if client.after == nil {
		client.after = time.After
	}
	return client, nil
}

// NewWithTimeouts keeps IO give-up separate from token and proof time.
func NewWithTimeouts(cfg Config, timeouts clock.Timeouts) (*Client, error) {
	client, err := New(cfg)
	if err != nil {
		return nil, err
	}
	client.timeouts = timeouts
	return client, nil
}

func (c *Client) Key() *ecdsa.PrivateKey { return c.key }

func (c *Client) Now() time.Time { return c.now() }

func (c *Client) Token(ctx context.Context) (*Token, error) {
	if c.file != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return c.file.token(c.session, c.now)
	}
	return waitOut(ctx, c, func() (*Token, error) {
		if err := c.lock(ctx); err != nil {
			return nil, fmt.Errorf("wait for the secrets broker's token, which another call is trading: %w", err)
		}
		defer c.unlock()
		return c.token(ctx)
	})
}

func (c *Client) token(ctx context.Context) (*Token, error) {
	held := c.held.Load()
	now := c.now()
	if held != nil && now.Before(held.renewsAt) {
		return held, nil
	}
	if _, outage := c.outageLeft(now); outage != nil {
		if held != nil && now.Before(held.Expiry) {
			return held, nil
		}
		c.held.Store(nil)
		return nil, outage
	}
	token, err := c.tradeHeld(ctx)
	if err == nil {
		return token, nil
	}
	if held := c.held.Load(); held != nil && c.now().Before(held.Expiry) {
		c.logRetried(ctx, err, held, "the token in hand is still live")
		return held, nil
	}
	c.held.Store(nil)
	return nil, err
}

func waitOut[T any](ctx context.Context, c *Client, attempt func() (T, error)) (T, error) {
	started := c.now()
	end, deadlined := started.Add(callBound), false
	if deadline, ok := ctx.Deadline(); ok {
		end, deadlined = started.Add(time.Until(deadline)), true
	}
	var none T
	for {
		answer, err := attempt()
		var outage *UnavailableError
		if !errors.As(err, &outage) {
			return answer, err
		}
		now := c.now()
		left, waiting := c.outageLeft(now)
		switch {
		case waiting == nil:
			return answer, err
		case !now.Add(left).Before(end):
			bound := "this call's deadline"
			if !deadlined {
				bound = fmt.Sprintf("the %s a call with no deadline tries for", callBound)
			}
			return none, fmt.Errorf("%w; tried for %s, and the wait of %s the broker asked for runs past %s", err, now.Sub(started), left, bound)
		}
		select {
		case <-ctx.Done():
			return none, fmt.Errorf("%w; tried for %s, until the call's context ended", err, c.now().Sub(started))
		case <-c.after(left):
		}
	}
}

func (c *Client) outageLeft(now time.Time) (time.Duration, *UnavailableError) {
	if gate := c.gate.Load(); gate != nil && now.Before(gate.until) {
		return gate.until.Sub(now), gate.outage
	}
	return 0, nil
}

func (c *Client) waitOutage(ctx context.Context) bool {
	for {
		left, outage := c.outageLeft(c.now())
		if outage == nil {
			return true
		}
		if !c.sleep(ctx, left) {
			return false
		}
	}
}

func (c *Client) live() *Token {
	if held := c.held.Load(); held != nil && c.now().Add(liveMargin).Before(held.Expiry) {
		return held
	}
	return nil
}

func (c *Client) Drop(token *Token) { c.drop(context.Background(), token) }

func (c *Client) drop(ctx context.Context, token *Token) {
	if token == nil {
		return
	}
	if c.lock(ctx) != nil {
		for {
			held := c.held.Load()
			if held == nil || held.AccessToken != token.AccessToken || c.held.CompareAndSwap(held, nil) {
				return
			}
		}
	}
	defer c.unlock()
	if held := c.held.Load(); held != nil && held.AccessToken == token.AccessToken {
		c.held.Store(nil)
	}
}

// Admitted tells the client that the hub admitted a connection of its session: no later trade names
// the sessions that this one replaces. natscred.Session tells it of each admission, and a host that
// presents the client's tokens to the hub in another way tells it itself.
func (c *Client) Admitted() { c.admitted.Store(true) }

func (c *Client) lock(ctx context.Context) error {
	if c.timeouts == nil {
		c.mu.Lock()
		return nil
	}
	return c.armedMu.LockContext(ctx)
}

func (c *Client) unlock() {
	if c.timeouts == nil {
		c.mu.Unlock()
		return
	}
	c.armedMu.Unlock()
}

func (c *Client) Run(ctx context.Context, onToken func(context.Context, *Token) error) error {
	if c.file != nil {
		return errTokenFileTrade
	}
	wait := defaultRetryWait
	var since, logged time.Time
	var last *Token
	for {
		if !c.waitOutage(ctx) {
			return nil
		}
		if c.lock(ctx) != nil {
			return nil
		}
		token, err := c.tradeAfter(ctx, last)
		held := c.held.Load()
		c.unlock()
		switch {
		case err == nil:
			if !since.IsZero() {
				c.logf(ctx, "the secrets broker answered this pod's session once it was registered",
					"session", c.session, "waited", c.now().Sub(since))
			}
			wait = defaultRetryWait
			since, logged = time.Time{}, time.Time{}
			last = token
			if err := onToken(ctx, token); err != nil {
				return err
			}
			if !c.sleep(ctx, token.renewsAt.Sub(c.now())) {
				return nil
			}
			continue
		case ctx.Err() != nil:
			return nil
		}
		var refused *RefusedError
		isRefusal := errors.As(err, &refused)
		now := c.now()
		left, _ := c.outageLeft(now)
		step := retryStep(wait, left, held, now)
		switch {
		case IsFinalRefusal(err):
			return err
		case isRefusal && refused.PodSessionUnregistered():
			if since.IsZero() {
				since = now
			}
			if logged.IsZero() || now.Sub(logged) >= unregisteredLogEvery {
				c.logf(ctx, "the secrets broker has no registration for this pod's session yet; trading again until it lands",
					"session", c.session, "waited", now.Sub(since), "error", err.Error(), "in", step.String())
				logged = now
			}
		default:
			c.logRetried(ctx, err, held, "asking again", "in", step.String())
		}
		if !c.sleep(ctx, step) {
			return nil
		}
		if wait *= 2; wait > maxRetryWait {
			wait = maxRetryWait
		}
	}
}

func (c *Client) tradeAfter(ctx context.Context, last *Token) (*Token, error) {
	if last != nil && last.PathProblem == PathTryAgain {
		if held := c.held.Load(); held != nil && c.now().Before(held.renewsAt) {
			return held, nil
		}
	}
	return c.tradeHeld(ctx)
}

func (c *Client) RenewalAt(token *Token) time.Time {
	if token.renewsAt.IsZero() {
		return c.renewalAt(token, c.now())
	}
	return token.renewsAt
}

func retriedTrade(err error) (string, []any) {
	var refused *RefusedError
	if errors.As(err, &refused) {
		return "the secrets broker refused a trade, which a later trade may cure",
			[]any{"status", refused.Status, "code", redact.Code(refused.saidCode()), "error", err.Error()}
	}
	return "a trade got no usable answer from the secrets broker", []any{"error", err.Error()}
}

func (c *Client) logRetried(ctx context.Context, err error, held *Token, then string, extra ...any) {
	what, attrs := retriedTrade(err)
	attrs = append(attrs, extra...)
	due, named := credentialDueAt(held)
	if !named || c.now().Before(due) {
		c.logf(ctx, what+"; "+then, attrs...)
		return
	}
	c.logAt(ctx, slog.LevelWarn, what+"; "+then+", but the launcher credential in hand expires soon: once it has, the broker renews no machine's own session and no person's sign-in session enrolled under it, and each ends one lease later unless a later trade lands first",
		append([]any{"credential_id", held.CredentialID, "credential_expires_at", held.CredentialExpiresAt.UTC().Format(time.RFC3339)}, attrs...)...)
}

func credentialDueAt(token *Token) (due time.Time, named bool) {
	if token == nil || token.CredentialExpiresAt.IsZero() {
		return time.Time{}, false
	}
	return token.CredentialExpiresAt.Add(-CredentialRenewBefore), true
}

func (c *Client) renewalAt(token *Token, now time.Time) time.Time {
	at := halfLeft(token.Expiry, now)
	if again := now.Add(PathAskEvery); token.PathProblem == PathTryAgain && again.Before(at) {
		at = again
	}
	if due, named := credentialDueAt(token); named && token.CredentialExpiresAt.After(now) {
		if credential := renewalBy(due, token.CredentialExpiresAt, now); credential.Before(at) {
			at = credential
		}
	}
	return at
}

func halfLeft(end, now time.Time) time.Time {
	if left := end.Sub(now); left > 0 {
		return now.Add(left / 2)
	}
	return now
}

func renewalBy(due, end, now time.Time) time.Time {
	if !end.After(now) {
		return now
	}
	if half := halfLeft(end, now); half.After(due) {
		return half
	}
	return due
}

func retryStep(wait, outage time.Duration, held *Token, now time.Time) time.Duration {
	if held != nil && now.Before(held.Expiry) {
		if held.PathProblem == PathTryAgain {
			return max(held.renewsAt.Sub(now), outage)
		}
		wait = min(wait, max(liveRetryLeast, held.Expiry.Sub(now)/2))
	}
	return max(wait, outage)
}

func (c *Client) sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	select {
	case <-ctx.Done():
		return false
	case <-c.wake:
		return true
	case <-c.after(d):
		return true
	}
}

func (c *Client) Wake() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *Client) logf(ctx context.Context, message string, args ...any) {
	c.logAt(ctx, slog.LevelInfo, message, args...)
}

func (c *Client) logAt(ctx context.Context, level slog.Level, message string, args ...any) {
	if c.log == nil {
		return
	}
	c.log.Log(ctx, level, message, append([]any{"broker", c.brokerURL, "identity", c.subject.Describe()}, args...)...)
}

func (c *Client) tradeHeld(ctx context.Context) (*Token, error) {
	token, err := c.trade(ctx)
	switch {
	case err == nil:
		c.held.Store(token)
	case IsFinalRefusal(err):
		c.held.Store(nil)
	case ctx.Err() == nil:
		if held := c.held.Load(); held != nil && held.PathProblem == PathTryAgain {
			later := *held
			if later.renewsAt = c.now().Add(PathAskEvery); later.renewsAt.After(later.Expiry) {
				later.renewsAt = later.Expiry
			}
			c.held.Store(&later)
		}
	}
	return token, err
}

func (c *Client) trade(ctx context.Context) (*Token, error) {
	subject, subjectType, err := c.subject.Token(ctx)
	if err != nil {
		return nil, err
	}
	form := url.Values{
		"grant_type":         {GrantTypeTokenExchange},
		"client_id":          {oauthwire.ExchangeClientID},
		"subject_token":      {subject},
		"subject_token_type": {subjectType},
	}
	if c.session != "" {
		form.Set(oauthwire.FormSession, c.session)
	}
	if c.projects != "" {
		form.Set(oauthwire.FormProjects, c.projects)
	}
	if c.scope != "" {
		form.Set("scope", c.scope)
	}
	if c.asOf != "" {
		form.Set(oauthwire.FormAsOf, c.asOf)
	}
	if c.approveRequest {
		form.Set(oauthwire.FormApprove, "true")
	}
	if c.paths != "" {
		form.Set(oauthwire.FormPaths, c.paths)
		form.Set(oauthwire.FormMember, "true")
	}
	if c.replaces != "" && !c.admitted.Load() {
		form.Set(oauthwire.FormReplaces, c.replaces)
	}
	if c.noLauncherCredential {
		form.Set(oauthwire.FormLauncherCredential, oauthwire.FormLauncherCredentialDeclined)
	}
	if c.actor != nil {
		actor, actorType, err := c.actor.Token(ctx)
		if err != nil {
			return nil, fmt.Errorf("read the machine this person signed in on: %w", err)
		}
		if actorType == oauthwire.SubjectTokenTypeGoogle {
			actorType = oauthwire.ActorTokenTypeMachine
		}
		form.Set("actor_token", actor)
		form.Set("actor_token_type", actorType)
	}
	answer, err := c.post(ctx, form)
	if err != nil {
		return nil, err
	}
	c.logf(ctx, "traded an identity for one of the broker's access tokens",
		"session", c.session, "credential", answer.CredentialID, "expires", answer.Expiry.UTC().Format(time.RFC3339))
	return answer, nil
}

type tokenAnswer struct {
	AccessToken         string      `json:"access_token"`
	TokenType           string      `json:"token_type"`
	IssuedTokenType     string      `json:"issued_token_type"`
	ExpiresIn           json.Number `json:"expires_in"`
	RefreshToken        string      `json:"refresh_token"`
	CredentialID        string      `json:"credential_id"`
	CredentialExpiresAt string      `json:"credential_expires_at"`
	Scope               string      `json:"scope"`
	ApproveRequest      *struct {
		State           string          `json:"state"`
		Code            string          `json:"code"`
		ExpiresAt       json.RawMessage `json:"expires_at"`
		VerificationURI string          `json:"verification_uri"`
	} `json:"approve_request"`
	Path             string          `json:"envoy_path"`
	PathPlace        *int64          `json:"envoy_path_place"`
	PathProblem      string          `json:"envoy_path_problem"`
	ListDiffers      string          `json:"envoy_list_differs"`
	Authority        json.RawMessage `json:"authority"`
	Error            string          `json:"error"`
	ErrorDescription string          `json:"error_description"`
	Code             string          `json:"code"`
}

func (c *Client) post(ctx context.Context, form url.Values) (*Token, error) {
	body, shown, err := c.send(ctx, form)
	if err != nil {
		return nil, err
	}
	var answer tokenAnswer
	if err := json.Unmarshal(body, &answer); err != nil {
		return nil, c.notJSON(shown, err)
	}
	return c.read(shown, answer)
}

func (c *Client) send(ctx context.Context, form url.Values) ([]byte, string, error) {
	endpoint := c.brokerURL.Raw() + TokenPath
	shown := c.brokerURL.Call(endpoint)
	if _, outage := c.outageLeft(c.now()); outage != nil {
		return nil, shown, outage
	}
	var cancel context.CancelFunc
	if c.timeouts == nil {
		ctx, cancel = context.WithTimeout(ctx, tradeTimeout)
	} else {
		ctx, cancel = c.timeouts.WithTimeout(ctx, tradeTimeout)
	}
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, shown, c.brokerURL.Error(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}
	base := c.http.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	proofed := redirects.Refused(&http.Client{Transport: NewDPoPTransport(c.key, base), Timeout: c.http.Timeout})
	resp, err := proofed.Do(req)
	if err != nil {
		return nil, shown, fmt.Errorf("trade %s at %s: %w", c.subject.Describe(), shown, c.brokerURL.Error(err))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, redact.AnswerLimit))
	if err != nil {
		return nil, shown, fmt.Errorf("read the broker's answer from %s: %w", shown, c.brokerURL.Error(err))
	}
	var answer tokenAnswer
	if err := json.Unmarshal(body, &answer); err != nil && resp.StatusCode/100 == 2 {
		return nil, shown, c.notJSON(shown, err)
	}
	if resp.StatusCode/100 != 2 {
		said := answer.Error
		if redact.Cut(body) {
			said = ""
		}
		if resp.StatusCode/100 == 4 && answer.Error != "" {
			refused := newRefusedError(refusedIdentity(c.subject), resp.StatusCode, answer.Error, answer.ErrorDescription)
			refused.answer.Body = body
			return nil, shown, c.brokerURL.Error(refused)
		}
		if resp.StatusCode/100 == 5 {
			return nil, shown, c.unavailable(shown, resp.StatusCode, resp.Header, answer, said)
		}
		sentence := fmt.Sprintf("the broker at %s answered HTTP %d", shown, resp.StatusCode)
		return nil, shown, &quotingError{text: sentence + " " + c.brokerURL.Words(redact.Code(said)), unquoted: withCode(sentence, said), status: resp.StatusCode}
	}
	return body, shown, nil
}

func (c *Client) unavailable(shown string, status int, header http.Header, answer tokenAnswer, said string) *UnavailableError {
	now := c.now()
	wait, _ := serverwait.Read(header, now)
	outage := &UnavailableError{Status: status, OAuthError: answer.Error, Code: answer.Code, RetryAfter: min(wait, maxRetryAfter)}
	sentence := fmt.Sprintf("the broker at %s answered HTTP %d", shown, status)
	if outage.IssuerUnavailable() {
		sentence = fmt.Sprintf("the secrets broker at %s could not check the token of %s, because its issuer's discovery document or key set could not be read: HTTP %d",
			shown, refusedIdentity(c.subject), status)
	}
	outage.text = sentence + " " + c.brokerURL.Words(redact.Code(said))
	outage.unquoted = withCode(sentence, said)
	if status == http.StatusServiceUnavailable && outage.RetryAfter > 0 {
		c.gate.Store(&outageGate{until: now.Add(outage.RetryAfter), outage: outage})
	}
	return outage
}

// quotingError is a failure of a trade whose text quotes the broker's answer as the address lets
// it print (cipheraddr.Address.Words), and unquoted the same failure with no text the broker chose,
// as AirlockPlaceholder answers it (unquotedAnswer).
type quotingError struct {
	text, unquoted string
	status         int
}

func (e *quotingError) Error() string { return e.text }

// notJSON is the failure of an answer the decoder could not read: err, the decoder's error, quotes
// the value it could not read, which is the answer's own text.
func (c *Client) notJSON(shown string, err error) *quotingError {
	sentence := fmt.Sprintf("the broker's answer from %s is not JSON", shown)
	return &quotingError{text: sentence + ": " + c.brokerURL.Words(err.Error()), unquoted: sentence + "; the decoder's error, which quotes it, is not printed"}
}

// withCode is sentence followed by code, the error member of the broker's answer, where it is a
// registered one (redact.RegisteredCode), which is the specification's constant and no text the
// broker chose; sentence saying the member is not printed where it is any other; and sentence
// alone where the answer named none.
func withCode(sentence, code string) string {
	switch {
	case code == "":
		return sentence
	case redact.RegisteredCode(code):
		return sentence + " " + code
	}
	return sentence + "; its error is not printed"
}

type AirlockGrant struct {
	Placeholder, GrantID string
	ExpiresAt            time.Time
	Release              oauthwire.AirlockRelease
}

type placeholderAnswer struct {
	AccessToken     string                    `json:"access_token"`
	IssuedTokenType string                    `json:"issued_token_type"`
	ExpiresIn       json.Number               `json:"expires_in"`
	GrantID         string                    `json:"grant_id"`
	Proxy           *oauthwire.AirlockRelease `json:"proxy"`
}

var resultsPrefix = cipheraddr.MintedPlaceholderPrefix(oauthwire.AirlockResultsWord)

var ErrPlaceholderForm = fmt.Errorf("the broker answered a placeholder that is not of the form it mints a result grant's in (%s and %d letters and digits)", resultsPrefix, cipheraddr.PlaceholderLength)

func (c *Client) AirlockPlaceholder(ctx context.Context) (*AirlockGrant, error) {
	if c.file != nil {
		return nil, errTokenFileTrade
	}
	return waitOut(ctx, c, func() (*AirlockGrant, error) {
		grant, err := c.placeholder(ctx)
		return grant, unquotedAnswer(err)
	})
}

// unquotedAnswer is err, a failure of AirlockPlaceholder's trade, with no text the broker chose in
// its own: a refusal (RefusedError) names the identity, the status and a registered error code
// (withCode), and it, an outage (UnavailableError) and every other failure that quotes the answer
// (quotingError) say what they leave out. Any other failure quotes no answer, and is err itself.
// It unwraps to err, so errors.As still reads a RefusedError or an UnavailableError beneath.
func unquotedAnswer(err error) error {
	var refused *RefusedError
	var outage *UnavailableError
	var quoting *quotingError
	switch {
	case errors.As(err, &refused):
		text := withCode(fmt.Sprintf("the secrets broker refused %s: HTTP %d", refused.Identity, refused.Status), refused.saidCode())
		if refused.Description != "" {
			text += "; its error_description is not printed"
		}
		return &unquotedError{text, err}
	case errors.As(err, &outage):
		return &unquotedError{outage.unquoted, err}
	case errors.As(err, &quoting):
		return &unquotedError{quoting.unquoted, err}
	}
	return err
}

// unquotedError is err printed as text, which quotes none of the broker's answer that err quotes.
type unquotedError struct {
	text string
	err  error
}

func (e *unquotedError) Error() string { return e.text }
func (e *unquotedError) Unwrap() error { return e.err }

func (c *Client) placeholder(ctx context.Context) (*AirlockGrant, error) {
	if _, outage := c.outageLeft(c.now()); outage != nil {
		return nil, outage
	}
	subject, subjectType, err := c.subject.Token(ctx)
	if err != nil {
		return nil, err
	}
	form := url.Values{
		"grant_type":           {GrantTypeTokenExchange},
		"client_id":            {oauthwire.ExchangeClientID},
		"subject_token":        {subject},
		"subject_token_type":   {subjectType},
		"requested_token_type": {oauthwire.TokenTypeProxyPlaceholder},
	}
	if c.noLauncherCredential {
		form.Set(oauthwire.FormLauncherCredential, oauthwire.FormLauncherCredentialDeclined)
	}
	body, shown, err := c.send(ctx, form)
	if err != nil {
		return nil, err
	}
	var answer placeholderAnswer
	if err := json.Unmarshal(body, &answer); err != nil {
		return nil, c.notJSON(shown, err)
	}
	seconds, secondsErr := answer.ExpiresIn.Int64()
	const maxProxyPasswordBytes = 57 - len(cipheraddr.AirlockProxyUser) - 1
	switch {
	case answer.IssuedTokenType != oauthwire.TokenTypeProxyPlaceholder:
		return nil, fmt.Errorf("the broker at %s answered an issued_token_type other than the proxy placeholder's; its value is not printed", shown)
	case answer.AccessToken == "" || answer.GrantID == "" || answer.Proxy == nil ||
		answer.Proxy.Names[oauthwire.AirlockResultsName].Value != answer.AccessToken:
		return nil, fmt.Errorf("the broker at %s answered no placeholder of a result grant with its proxy release", shown)
	case answer.Proxy.ProxyPassword != answer.AccessToken &&
		(len(answer.Proxy.ProxyPassword) < 22 || len(answer.Proxy.ProxyPassword) > maxProxyPasswordBytes ||
			strings.Trim(answer.Proxy.ProxyPassword, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-") != ""):
		return nil, fmt.Errorf("the broker at %s answered an invalid proxy_password", shown)
	case secondsErr != nil || seconds <= 0:
		return nil, fmt.Errorf("the broker at %s answered no usable expires_in; its value is not printed", shown)
	case !cipheraddr.WholePlaceholder(answer.AccessToken, resultsPrefix):
		return nil, ErrPlaceholderForm
	}
	c.logf(ctx, "traded a workflow run's identity for a proxy placeholder", "grant", answer.GrantID)
	return &AirlockGrant{Placeholder: answer.AccessToken, GrantID: answer.GrantID, ExpiresAt: c.now().Add(time.Duration(seconds) * time.Second), Release: *answer.Proxy}, nil
}

func isPathPlace(place *int64) bool { return place == nil || *place >= 0 }

func (c *Client) read(shown string, answer tokenAnswer) (*Token, error) {
	quoted := func(value string) string { return c.brokerURL.Words(strconv.Quote(value)) }
	switch {
	case answer.AccessToken == "":
		return nil, fmt.Errorf("the broker at %s answered no access token", shown)
	case !strings.EqualFold(answer.TokenType, "DPoP"):
		return nil, fmt.Errorf("the broker at %s answered token_type %s, and this grant mints DPoP-bound tokens alone", shown, quoted(answer.TokenType))
	case answer.RefreshToken != "":
		return nil, fmt.Errorf("the broker at %s answered a refresh token, which this grant never issues; a renewal trades a fresh identity token instead", shown)
	case !isPathPlace(answer.PathPlace):
		return nil, fmt.Errorf("the broker at %s answered an %s that is no count (%d)", shown, oauthwire.ExtraPathPlace, *answer.PathPlace)
	}
	seconds, err := answer.ExpiresIn.Int64()
	if err != nil || seconds <= 0 {
		return nil, fmt.Errorf("the broker at %s answered no usable expires_in (%s)", shown, quoted(answer.ExpiresIn.String()))
	}
	now := c.now()
	token := &Token{
		AccessToken:  answer.AccessToken,
		TokenType:    answer.TokenType,
		Expiry:       now.Add(time.Duration(seconds) * time.Second),
		CredentialID: answer.CredentialID,
		Scope:        answer.Scope,
		Path:         answer.Path,
		PathPlace:    answer.PathPlace,
		PathProblem:  answer.PathProblem,
		ListDiffers:  answer.ListDiffers,
		authority:    answer.Authority,
	}
	if answer.CredentialExpiresAt != "" {
		expires, err := time.Parse(time.RFC3339, answer.CredentialExpiresAt)
		if err != nil {
			return nil, fmt.Errorf("the broker at %s answered a %s that is no RFC 3339 time (%s)", shown, oauthwire.ExtraCredentialExpiresAt, quoted(answer.CredentialExpiresAt))
		}
		token.CredentialExpiresAt = expires.UTC()
	}
	if request := answer.ApproveRequest; request != nil {
		switch request.State {
		case oauthwire.ApproveRequestPending, oauthwire.ApproveRequestApproved,
			oauthwire.ApproveRequestRefused, oauthwire.ApproveRequestExpired:
		default:
			return nil, fmt.Errorf("the broker at %s answered an invalid %s.state", shown, oauthwire.ExtraApproveRequest)
		}
		parsed := &ApproveRequest{State: request.State, Code: request.Code, VerificationURI: request.VerificationURI}
		if request.ExpiresAt != nil {
			var value string
			var expires time.Time
			err := json.Unmarshal(request.ExpiresAt, &value)
			if err == nil {
				expires, err = time.Parse(time.RFC3339, value)
			}
			if err != nil {
				return nil, fmt.Errorf("the broker at %s answered a %s.expires_at that is no RFC 3339 time", shown, oauthwire.ExtraApproveRequest)
			}
			parsed.ExpiresAt = expires.UTC()
		}
		token.ApproveRequest = parsed
	}
	token.renewsAt = c.renewalAt(token, now)
	return token, nil
}
