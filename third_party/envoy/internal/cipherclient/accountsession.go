package cipherclient

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"golang.org/x/oauth2"

	"github.com/sjawhar/envoy/cipheraddr"
	"github.com/sjawhar/envoy/httpoutage"
	"github.com/sjawhar/envoy/internal/cipher/oauthwire"
	"github.com/sjawhar/envoy/internal/cipher/proof"
	"github.com/sjawhar/envoy/internal/cipher/record"
	"github.com/sjawhar/envoy/internal/ctxlock"
	"github.com/sjawhar/envoy/internal/googleidentity"
	"github.com/sjawhar/envoy/internal/redirects"
	"github.com/sjawhar/envoy/internal/serverwait"
)

type AccountSessionConfig struct {
	Broker            cipheraddr.Address
	Account           string
	Session           string
	Reason            string
	IAMCredentialsURL string
	HTTP              *http.Client
	Log               *slog.Logger
	PodToken          ProjectedToken
	PodService        string
}

type AccountSession struct {
	cfg    AccountSessionConfig
	http   *http.Client
	log    *slog.Logger
	host   string
	now    func() time.Time
	access oauth2.TokenSource

	mu            ctxlock.Mutex
	current       *accountSession
	registrations int
}

type accountSession struct {
	key        *ecdsa.PrivateKey
	enrollment string
	renewAt    time.Time
}

type AirlockRelease struct {
	Placeholder   string
	ProxyPassword string
	ExpiresAt     time.Time
	Registered    bool
}

var ErrInvalidPodService = errors.New("the broker service name is not valid")

func NewAccountSession(cfg AccountSessionConfig) (*AccountSession, error) {
	cfg.Broker = cipheraddr.New(WithoutTrailingSlashes(strings.TrimSpace(cfg.Broker.Raw())))
	switch {
	case cfg.Broker.Empty():
		return nil, errors.New("cipherclient: an account session names no broker")
	case !TrustedBrokerURL(cfg.Broker.Raw()):
		return nil, errors.New("cipherclient: an account session's broker must be an https URL, or http on a loopback host")
	case cfg.PodToken.Path != "" && (cfg.PodService == "" || cfg.Account != "" || cfg.Session != ""):
		return nil, errors.New("cipherclient: a projected pod token requires a broker service and no Google account or session name")
	case cfg.PodToken.Path == "" && cfg.PodService != "":
		return nil, errors.New("cipherclient: a pod session needs a projected token file")
	case cfg.PodService != "" && !record.ValidService(cfg.PodService):
		return nil, ErrInvalidPodService
	case cfg.PodService == "" && cfg.Account == "":
		return nil, errors.New("cipherclient: an account session names no account")
	case cfg.PodService == "" && cfg.Session == "":
		return nil, errors.New("cipherclient: an account session names no session")
	case cfg.Reason == "":
		return nil, errors.New("cipherclient: an account session names no reason")
	}
	var host string
	var access oauth2.TokenSource
	if cfg.PodService == "" {
		var err error
		host, err = os.Hostname()
		if err != nil {
			return nil, fmt.Errorf("cipherclient: read this host's name, which names the session's runtime: %w", err)
		}
		access = oauth2.ReuseTokenSource(nil, googleidentity.AccessTokenSource())
	}
	httpClient := cfg.HTTP
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	return &AccountSession{
		cfg: cfg, http: redirects.Refused(httpClient), log: log, host: host, now: time.Now,
		access: access,
	}, nil
}

// TrustedBrokerURL reports whether a credential may be sent to raw: https, or http to a loopback host.
// It refuses http to a localhost not in lower case, which net/http sends to HTTP_PROXY.
func TrustedBrokerURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		return cipheraddr.ThisMachine(u.Hostname())
	}
	return false
}

func (s *AccountSession) AirlockGrant(ctx context.Context, name string) (AirlockRelease, error) {
	if err := s.mu.LockContext(ctx); err != nil {
		return AirlockRelease{}, fmt.Errorf("wait for the session, which another call holds: %w", err)
	}
	defer s.mu.Unlock()
	registrations := s.registrations
	release, err := s.airlockGrant(ctx, name)
	release.Registered = s.registrations != registrations
	return release, err
}

func (s *AccountSession) airlockGrant(ctx context.Context, name string) (AirlockRelease, error) {
	answer, err := s.requestAndRelease(ctx, name, nil)
	if err != nil {
		return AirlockRelease{}, err
	}
	if _, handed := answer.Values[name]; handed {
		return AirlockRelease{}, errors.New("the broker handed the value over itself, where the caller reaches it through the airlock proxy alone")
	}
	if answer.Airlock == nil || answer.Airlock.ProxyPassword == "" || answer.Airlock.Names[name].Value == "" {
		return AirlockRelease{}, errors.New("the broker released no placeholder behind the airlock proxy")
	}
	release := AirlockRelease{Placeholder: answer.Airlock.Names[name].Value, ProxyPassword: answer.Airlock.ProxyPassword}
	if answer.ExpiresAt != nil {
		release.ExpiresAt = *answer.ExpiresAt
	}
	return release, nil
}

func (s *AccountSession) requestAndRelease(ctx context.Context, name string, locations []string) (releaseAnswer, error) {
	session, err := s.liveSession(ctx)
	if err != nil {
		return releaseAnswer{}, err
	}
	answer, err := s.request(ctx, session, name, locations)
	if notLive(err) {
		if session, err = s.register(ctx); err != nil {
			return releaseAnswer{}, err
		}
		answer, err = s.request(ctx, session, name, locations)
	}
	if err != nil {
		return releaseAnswer{}, err
	}
	switch {
	case answer.State == "granted" && answer.GrantID != nil:
	case answer.State == "pending":
		if cancelErr := s.cancel(ctx, session, answer.RequestID); cancelErr != nil {
			return releaseAnswer{}, fmt.Errorf("the broker holds the request for an approver, and cancelling it failed: %w", cancelErr)
		}
		return releaseAnswer{}, errors.New("the broker held the request for an approver, so it was cancelled")
	default:
		detail := ""
		if answer.Detail != nil {
			detail = ": " + s.cfg.Broker.Words(*answer.Detail)
		}
		return releaseAnswer{}, fmt.Errorf("the request is %s%s", s.cfg.Broker.Words(answer.State), detail)
	}
	return s.release(ctx, session, *answer.GrantID)
}

func (s *AccountSession) liveSession(ctx context.Context) (*accountSession, error) {
	if s.current == nil {
		return s.register(ctx)
	}
	if s.now().Before(s.current.renewAt) {
		return s.current, nil
	}
	err := s.renew(ctx, s.current)
	if notLive(err) {
		return s.register(ctx)
	}
	if err != nil {
		if s.cfg.PodService != "" {
			return nil, fmt.Errorf("renew the pod's session: %w", err)
		}
		s.log.WarnContext(ctx, "cipherclient: account session renewal failed", "broker", s.cfg.Broker, "session", s.cfg.Session, "enrollment", s.current.enrollment, "error", err)
	}
	return s.current, nil
}

type accountIdentity struct {
	account, audience, iamURL string
	http                      *http.Client
	access                    oauth2.TokenSource
}

func (a accountIdentity) Token(ctx context.Context) (string, string, error) {
	access, err := a.access.Token()
	if err != nil {
		return "", "", fmt.Errorf("read this machine's own access token, which mints the identity token of %s: %w", a.account, err)
	}
	token, err := generateIDToken(ctx, a.http, a.iamURL, a.account, a.account, a.audience, access.AccessToken)
	if err != nil {
		return "", "", err
	}
	return token, oauthwire.SubjectTokenTypeGoogle, nil
}

func (a accountIdentity) Describe() string {
	return "the Google identity token of " + a.account
}

func (s *AccountSession) register(ctx context.Context) (*accountSession, error) {
	s.current = nil
	s.registrations++
	if s.cfg.PodService != "" {
		return s.registerPod(ctx)
	}
	audience, err := s.audience(ctx)
	if err != nil {
		return nil, err
	}
	identity := accountIdentity{account: s.cfg.Account, audience: audience, iamURL: s.cfg.IAMCredentialsURL, http: s.http, access: s.access}
	key, err := proof.NewKey()
	if err != nil {
		return nil, err
	}
	trader, err := New(Config{
		BrokerURL: s.cfg.Broker, Key: key, Subject: identity, Session: s.cfg.Session, HTTP: s.http, Log: s.log,
	})
	if err != nil {
		return nil, err
	}
	token, err := trader.Token(ctx)
	if err != nil {
		return nil, fmt.Errorf("trade %s's identity token: %w", s.cfg.Account, err)
	}
	if token.CredentialID == "" {
		return nil, errors.New("the broker took the identity token and named no launcher credential")
	}
	return s.enroll(ctx, key, key, token.CredentialID, map[string]string{"kind": "session", "runtime_id": s.host + ":" + rand.Text()})
}

func (s *AccountSession) enroll(ctx context.Context, key, launcher *ecdsa.PrivateKey, credential string, fields map[string]string) (*accountSession, error) {
	thumbprint, err := proof.Thumbprint(&key.PublicKey)
	if err != nil {
		return nil, err
	}
	fields["thumbprint"] = thumbprint
	body, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	raw, err := s.call(ctx, http.MethodPost, "/v1/enrollments", body, func(method, target string) (string, error) {
		return proof.SignLauncher(launcher, credential, method, target, s.now())
	})
	if err != nil {
		return nil, fmt.Errorf("enroll the session: %w", err)
	}
	var enrolled struct {
		EnrollmentID   string    `json:"enrollment_id"`
		LeaseExpiresAt time.Time `json:"lease_expires_at"`
	}
	if err := json.Unmarshal(raw, &enrolled); err != nil || enrolled.EnrollmentID == "" || url.PathEscape(enrolled.EnrollmentID) != enrolled.EnrollmentID {
		return nil, errors.New("the broker enrolled the session and named no usable enrollment")
	}
	s.current = &accountSession{key: key, enrollment: enrolled.EnrollmentID, renewAt: s.renewalAt(enrolled.LeaseExpiresAt)}
	s.log.InfoContext(ctx, "cipherclient: account session registered", "broker", s.cfg.Broker, "account", s.cfg.Account, "session", s.cfg.Session, "service", s.cfg.PodService, "enrollment", enrolled.EnrollmentID)
	return s.current, nil
}

func (s *AccountSession) renewalAt(end time.Time) time.Time {
	now := s.now()
	if !end.After(now) {
		return now
	}
	return now.Add(end.Sub(now) / 2)
}

func (s *AccountSession) audience(ctx context.Context) (string, error) {
	raw, err := s.call(ctx, http.MethodGet, "/v1/settings", nil, nil)
	if err != nil {
		return "", fmt.Errorf("read the broker's Google exchange audience: %w", err)
	}
	var settings struct {
		GoogleExchangeAudience string `json:"google_exchange_audience"`
	}
	if err := json.Unmarshal(raw, &settings); err != nil {
		return "", errors.New("the broker's settings are not JSON")
	}
	if settings.GoogleExchangeAudience == "" {
		return "", errors.New("the broker names no Google exchange audience, so it takes no machine's identity token")
	}
	return settings.GoogleExchangeAudience, nil
}

func (s *AccountSession) renew(ctx context.Context, session *accountSession) error {
	var body []byte
	if s.cfg.PodService != "" {
		token, _, err := s.cfg.PodToken.Token(ctx)
		if err != nil {
			return err
		}
		body, err = json.Marshal(map[string]string{"pod_token": token})
		if err != nil {
			return err
		}
	}
	raw, err := s.sessionCall(ctx, session, http.MethodPost, "/v1/enrollments/"+session.enrollment+"/renew", body)
	if err != nil {
		return err
	}
	var renewed struct {
		LeaseExpiresAt time.Time `json:"lease_expires_at"`
	}
	if err := json.Unmarshal(raw, &renewed); err != nil {
		return errors.New("the broker's renewal is not JSON")
	}
	session.renewAt = s.renewalAt(renewed.LeaseExpiresAt)
	return nil
}

type requestAnswer struct {
	RequestID string  `json:"request_id"`
	State     string  `json:"state"`
	GrantID   *string `json:"grant_id"`
	Detail    *string `json:"detail"`
}

func (s *AccountSession) request(ctx context.Context, session *accountSession, name string, locations []string) (requestAnswer, error) {
	details := record.SecretDetails([]string{name}, locations)
	raw, err := RetryPolicyStale(ctx, s.log, "request a grant", func(ctx context.Context) ([]byte, error) {
		object, err := record.Sign(session.key, s.cfg.Broker.Raw(), details, s.cfg.Reason, "", nil, s.now())
		if err != nil {
			return nil, fmt.Errorf("sign the request: %w", err)
		}
		body, err := json.Marshal(map[string]string{"request": object})
		if err != nil {
			return nil, err
		}
		return s.sessionCall(ctx, session, http.MethodPost, "/v1/requests", body)
	})
	if err != nil {
		return requestAnswer{}, err
	}
	var answer requestAnswer
	if err := json.Unmarshal(raw, &answer); err != nil {
		return requestAnswer{}, errors.New("the broker's answer to the request is not JSON")
	}
	return answer, nil
}

func (s *AccountSession) cancel(ctx context.Context, session *accountSession, id string) error {
	if id == "" || url.PathEscape(id) != id {
		return errors.New("the broker named no usable request id")
	}
	_, err := s.sessionCall(ctx, session, http.MethodPost, "/v1/requests/"+id+"/cancel", nil)
	return err
}

type releaseAnswer struct {
	grantID       string
	Values        map[string]string              `json:"values"`
	ExpiresAt     *time.Time                     `json:"expires_at"`
	Locations     []string                       `json:"locations"`
	GitHubLeftOut map[string]map[string][]string `json:"github_left_out"`
	Airlock       *struct {
		ProxyPassword string `json:"proxy_password"`
		Names         map[string]struct {
			Value string `json:"value"`
		} `json:"names"`
	} `json:"airlock"`
}

func (s *AccountSession) release(ctx context.Context, session *accountSession, id string) (releaseAnswer, error) {
	if id == "" || url.PathEscape(id) != id {
		return releaseAnswer{}, errors.New("the broker named no usable grant id")
	}
	path := "/v1/grants/" + id + "/values"
	raw, err := RetryPolicyStale(ctx, s.log, "release a grant", func(ctx context.Context) ([]byte, error) {
		return s.sessionCall(ctx, session, http.MethodPost, path, nil)
	})
	if err != nil {
		return releaseAnswer{}, fmt.Errorf("release the grant: %w", err)
	}
	var answer releaseAnswer
	if err := json.Unmarshal(raw, &answer); err != nil {
		return releaseAnswer{}, errors.New("the broker's release is not JSON")
	}
	answer.grantID = id
	return answer, nil
}

func (s *AccountSession) sessionCall(ctx context.Context, session *accountSession, method, path string, body []byte) ([]byte, error) {
	return s.call(ctx, method, path, body, func(method, target string) (string, error) {
		return proof.Sign(session.key, session.enrollment, method, target, s.now())
	})
}

type SessionRefusal struct {
	Status     int
	Code       string
	said       string
	shown      string
	retryAfter time.Duration
}

func (r *SessionRefusal) Error() string {
	if r.Code == "" {
		return fmt.Sprintf("the broker answered HTTP %d", r.Status)
	}
	return fmt.Sprintf("the broker answered HTTP %d %s", r.Status, r.shown)
}

func (r *SessionRefusal) PolicyStaleRetryAfter() (time.Duration, bool) {
	return r.retryAfter, IsPolicyStale(r.Status, r.Code)
}

// Unanswered reports a failed call in which nobody decided: no answer came, or one with the status
// of an outage. A refusal is none, and neither is a certificate that the caller does not trust.
func Unanswered(err error) bool {
	var refused *RefusedError
	var quoting *quotingError
	var session *SessionRefusal
	var unavailable *UnavailableError
	var identity *googleidentity.StatusError
	var certificate *tls.CertificateVerificationError
	var network net.Error
	switch {
	case errors.As(err, &refused):
		return httpoutage.Is(refused.Status)
	case errors.As(err, &quoting):
		return httpoutage.Is(quoting.status)
	case errors.As(err, &session):
		return httpoutage.Is(session.Status)
	case errors.As(err, &identity):
		return httpoutage.Is(identity.Status)
	case errors.As(err, &unavailable):
		return true
	case errors.Is(err, context.Canceled), errors.As(err, &certificate):
		return false
	}
	var request *url.Error
	if errors.As(err, &request) {
		err = request.Err
	}
	return errors.As(err, &network) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func notLive(err error) bool {
	var refusal *SessionRefusal
	return errors.As(err, &refusal) && (refusal.Code == "ENROLLMENT_NOT_LIVE" ||
		refusal.Code == "PROOF_INVALID" && strings.Contains(refusal.said, "not live"))
}

func (s *AccountSession) call(ctx context.Context, method, path string, body []byte, sign func(method, target string) (string, error)) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	broker := s.cfg.Broker
	target := broker.Raw() + path
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, broker.Error(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if sign != nil {
		signed, err := sign(method, target)
		if err != nil {
			return nil, fmt.Errorf("sign the proof: %w", err)
		}
		req.Header.Set("Proof", signed)
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, broker.Call(target), broker.Cause(err))
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("%s %s: read the answer: %w", method, broker.Call(target), broker.Cause(err))
	}
	if resp.StatusCode/100 == 2 {
		return raw, nil
	}
	var envelope struct {
		Code  string `json:"code"`
		Error string `json:"error"`
	}
	_ = json.Unmarshal(raw, &envelope)
	var retryAfter time.Duration
	if IsPolicyStale(resp.StatusCode, envelope.Code) {
		retryAfter, _ = serverwait.Read(resp.Header, time.Now())
	}
	return nil, fmt.Errorf("%s %s: %w", method, broker.Call(target), &SessionRefusal{
		Status: resp.StatusCode, Code: envelope.Code, said: envelope.Error,
		shown:      broker.Words(envelope.Code + ": " + envelope.Error),
		retryAfter: retryAfter,
	})
}
