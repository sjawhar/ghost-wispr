package cipherclient

import (
	"crypto/ecdsa"
	"net/http"

	"github.com/sjawhar/envoy/internal/cipher/oauthwire"
	"github.com/sjawhar/envoy/internal/cipher/record"
	internal "github.com/sjawhar/envoy/internal/cipherclient"
)

type (
	Client                 = internal.Client
	Config                 = internal.Config
	Token                  = internal.Token
	Source                 = internal.Source
	RefusedError           = internal.RefusedError
	LifetimeBoundError     = internal.LifetimeBoundError
	GrantNeverEndsError    = internal.GrantNeverEndsError
	SuccessorNotLaterError = internal.SuccessorNotLaterError
	AccountSession         = internal.AccountSession
	AccountSessionConfig   = internal.AccountSessionConfig
	AirlockRelease         = internal.AirlockRelease
	GitHubInstallation     = internal.GitHubInstallation
	GitHubRepositoryTarget = internal.GitHubRepositoryTarget
	PolicyRetry            = internal.PolicyRetry
	ProjectedToken         = internal.ProjectedToken
)

const GrantRequiresLifetimeCode = internal.GrantRequiresLifetimeCode

const GrantNeverEndsCode = internal.GrantNeverEndsCode

const SuccessorNotLaterCode = internal.SuccessorNotLaterCode

const (
	BrokerURLVar                  = internal.BrokerURLVar
	IdentityVar                   = internal.IdentityVar
	TokenFileVar                  = internal.TokenFileVar
	IdentityTokenFile             = internal.IdentityTokenFile
	MachineTokenFileVar           = internal.MachineTokenFileVar
	MachineAudienceVar            = internal.MachineAudienceVar
	PoolAudienceVar               = internal.PoolAudienceVar
	PoolAccountVar                = internal.PoolAccountVar
	ActionsIDTokenRequestURLVar   = internal.ActionsIDTokenRequestURLVar
	ActionsIDTokenRequestTokenVar = internal.ActionsIDTokenRequestTokenVar
	SessionVar                    = internal.SessionVar
	KeyDirVar                     = internal.KeyDirVar
	RoleKeyFile                   = internal.RoleKeyFile
	IdentityKubernetes            = internal.IdentityKubernetes
	IdentityOIDC                  = internal.IdentityOIDC
	IdentityMetadata              = internal.IdentityMetadata
	IdentityPool                  = internal.IdentityPool
	IdentityGitHubActions         = internal.IdentityGitHubActions
)

const (
	TokenPath                         = internal.TokenPath
	GrantTypeTokenExchange            = internal.GrantTypeTokenExchange
	ExchangeClientID                  = oauthwire.ExchangeClientID
	SubjectTokenTypeRegisteredSession = oauthwire.SubjectTokenTypeRegisteredSession
	SubjectTokenTypeAccessToken       = oauthwire.SubjectTokenTypeAccessToken
)

func New(cfg Config) (*Client, error) { return internal.New(cfg) }

func NewTokenFileClient(getenv func(string) string, read bool, asOf string) (*Client, error) {
	return internal.NewTokenFileClient(getenv, read, asOf)
}

func MachineIdentity(getenv func(string) string) (Source, error) {
	return internal.MachineIdentity(getenv)
}

func MachineKey(getenv func(string) string) (*ecdsa.PrivateKey, error) {
	return internal.MachineKey(getenv)
}

func TradeSession(getenv func(string) string, own string) string {
	return internal.TradeSession(getenv, own)
}

func HTTPClient() *http.Client { return internal.HTTPClient() }

func SetTransport(rt http.RoundTripper) { internal.SetTransport(rt) }

func NewDPoPTransport(key *ecdsa.PrivateKey, base http.RoundTripper) http.RoundTripper {
	return internal.NewDPoPTransport(key, base)
}

func NewTokenTransport(client *Client, base http.RoundTripper) http.RoundTripper {
	return internal.NewTokenTransport(client, base)
}

func LifetimeBound(body []byte) *LifetimeBoundError { return internal.LifetimeBound(body) }

func GrantNeverEnds(body []byte) *GrantNeverEndsError { return internal.GrantNeverEnds(body) }

func SuccessorNotLater(body []byte) *SuccessorNotLaterError { return internal.SuccessorNotLater(body) }

var ErrInvalidPodService = internal.ErrInvalidPodService

func NewAccountSession(cfg AccountSessionConfig) (*AccountSession, error) {
	return internal.NewAccountSession(cfg)
}

func NewGitHubRepositoryTarget(repository string) (GitHubRepositoryTarget, error) {
	return internal.NewGitHubRepositoryTarget(repository)
}

func IsPolicyStale(status int, code string) bool { return internal.IsPolicyStale(status, code) }

func NewPolicyRetry() PolicyRetry { return internal.NewPolicyRetry() }

// Unanswered reports a failed call in which nobody decided: no answer came, or one with the status
// of an outage. A refusal is none, and neither is a certificate that the caller does not trust.
func Unanswered(err error) bool { return internal.Unanswered(err) }

func NewProjectedToken(path string) *ProjectedToken { return internal.NewProjectedToken(path) }

func TrustedBrokerURL(raw string) bool { return internal.TrustedBrokerURL(raw) }

func WithoutTrailingSlashes(raw string) string { return internal.WithoutTrailingSlashes(raw) }

func ValidService(service string) bool { return record.ValidService(service) }

// MayDecide is record.MayDecide for a decider whose groups are not read: Dispatch relays decisions
// and reads no group of the broker's.
func MayDecide(kind, approver, service, login string) bool {
	return record.MayDecide(kind, approver, service, login, nil)
}
