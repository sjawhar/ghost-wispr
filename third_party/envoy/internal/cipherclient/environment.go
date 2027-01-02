package cipherclient

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/sjawhar/envoy/cipheraddr"
	"github.com/sjawhar/envoy/internal/cipher/oauthwire"
	"github.com/sjawhar/envoy/internal/contracts"
	"github.com/sjawhar/envoy/internal/oidc"
	"github.com/sjawhar/envoy/internal/redact"
)

const (
	BrokerURLVar                  = "AGENT_SECRETS_URL"
	IdentityVar                   = "AGENT_SECRETS_MACHINE_IDENTITY"
	TokenFileVar                  = "CIPHER_TOKEN_FILE"
	IdentityTokenFile             = "token-file"
	MachineTokenFileVar           = "AGENT_SECRETS_MACHINE_TOKEN_FILE"
	MachineAudienceVar            = "AGENT_SECRETS_MACHINE_AUDIENCE"
	PoolAudienceVar               = "AGENT_SECRETS_POOL_AUDIENCE"
	PoolAccountVar                = "AGENT_SECRETS_POOL_ACCOUNT"
	ActionsIDTokenRequestURLVar   = "ACTIONS_ID_TOKEN_REQUEST_URL"
	ActionsIDTokenRequestTokenVar = "ACTIONS_ID_TOKEN_REQUEST_TOKEN"
	SessionVar                    = "AGENT_SECRETS_SESSION"
	KeyDirVar                     = "AGENT_SECRETS_KEY_DIR"
	RoleKeyFile                   = "key.pem"
	ProjectsVar                   = "AGENT_SECRETS_PROJECTS"
	SignInIssuerVar               = "AGENT_SECRETS_SIGNIN_ISSUER"
	SignInClientIDVar             = "AGENT_SECRETS_SIGNIN_CLIENT_ID"
	SignInClientSecretFileVar     = "AGENT_SECRETS_SIGNIN_CLIENT_SECRET_FILE"

	DefaultSignInIssuer = "https://accounts.google.com"

	IdentityKubernetes    = "kubernetes"
	IdentityOIDC          = "oidc"
	IdentityMetadata      = "metadata"
	IdentityPool          = "pool"
	IdentityGitHubActions = "github-actions"

	identityDeviceLogin = "device-login"
)

var callTimeout, tradeTimeout = 30 * time.Second, 30 * time.Second

var clientTransport atomic.Pointer[http.RoundTripper]

func SetTransport(rt http.RoundTripper) {
	if rt == nil {
		clientTransport.Store(nil)
		return
	}
	clientTransport.Store(&rt)
}

func HTTPClient() *http.Client {
	client := &http.Client{Timeout: callTimeout}
	if rt := clientTransport.Load(); rt != nil {
		client.Transport = *rt
	}
	return client
}

func TradeSession(getenv func(string) string, own string) string {
	if acting := strings.TrimSpace(own); acting != "" {
		return acting
	}
	return strings.TrimSpace(getenv(SessionVar))
}

func TradeProjects(getenv func(string) string) ([]string, error) {
	return ParseProjectsSetting(ProjectsVar, getenv(ProjectsVar))
}

func ParseProjectsSetting(setting, raw string) ([]string, error) {
	projects, err := oauthwire.ParseProjects(raw)
	if err != nil {
		return nil, ProjectsRefusal(setting, ProjectsSpaced)
	}
	return projects, nil
}

const (
	ProjectsSpaced = "separated by white space"
	ProjectsListed = "one in each element of the list"
)

func ProjectsRefusal(setting, held string) error {
	return fmt.Errorf("%s is not a list of project keys: at most %d keys, %s, each named once and each %s",
		setting, oauthwire.MaxProjects, held, contracts.ProjectKeyRule)
}

func MachineIdentity(getenv func(string) string) (Source, error) {
	kind := strings.TrimSpace(getenv(IdentityVar))
	switch kind {
	case "":
		return nil, nil
	case IdentityKubernetes:
		path, err := required(getenv, MachineTokenFileVar, kind)
		if err != nil {
			return nil, err
		}
		return NewProjectedToken(path), nil
	case IdentityOIDC:
		path, err := required(getenv, MachineTokenFileVar, kind)
		if err != nil {
			return nil, err
		}
		return NewOIDCToken(path), nil
	case IdentityMetadata:
		audience, err := required(getenv, MachineAudienceVar, kind)
		if err != nil {
			return nil, err
		}
		return NewMetadataIdentity(audience), nil
	case IdentityPool:
		path, err := required(getenv, MachineTokenFileVar, kind)
		if err != nil {
			return nil, err
		}
		audience, err := required(getenv, MachineAudienceVar, kind)
		if err != nil {
			return nil, err
		}
		pool, err := required(getenv, PoolAudienceVar, kind)
		if err != nil {
			return nil, err
		}
		account, err := required(getenv, PoolAccountVar, kind)
		if err != nil {
			return nil, err
		}
		return &PoolIdentity{
			Subject: NewProjectedToken(path), Audience: pool, ServiceAccount: account,
			TokenAudience: audience, HTTP: HTTPClient(),
		}, nil
	case IdentityGitHubActions:
		requestURL := strings.TrimSpace(getenv(ActionsIDTokenRequestURLVar))
		if requestURL == "" {
			if path := strings.TrimSpace(getenv(MachineTokenFileVar)); path != "" {
				return NewWorkflowRunTokenFile(path), nil
			}
			return nil, fmt.Errorf("%s is required by %s=%s", ActionsIDTokenRequestURLVar, IdentityVar, kind)
		}
		requestToken, err := required(getenv, ActionsIDTokenRequestTokenVar, kind)
		if err != nil {
			return nil, err
		}
		audience, err := required(getenv, MachineAudienceVar, kind)
		if err != nil {
			return nil, err
		}
		return &GitHubActionsIdentity{RequestURL: requestURL, RequestToken: requestToken, Audience: audience, HTTP: HTTPClient()}, nil
	case IdentityTokenFile:
		return nil, errTokenFileTrade
	case identityDeviceLogin:
		return nil, fmt.Errorf("%s=%s is a device login, which only the TypeScript client of the Dispatch and Envoy plugins trades and no Go tool does; unset it for this command, or name %s, %s, %s, %s or %s",
			IdentityVar, identityDeviceLogin, IdentityKubernetes, IdentityOIDC, IdentityMetadata, IdentityPool, IdentityGitHubActions)
	default:
		return nil, fmt.Errorf("%s names no identity this machine can prove; it takes %s, %s, %s, %s or %s",
			IdentityVar, IdentityKubernetes, IdentityOIDC, IdentityMetadata, IdentityPool, IdentityGitHubActions)
	}
}

// NewMachineClient trades the identity that the environment names for a login of one session.
func NewMachineClient(getenv func(string) string, session string) (*Client, error) {
	subject, err := MachineIdentity(getenv)
	if err != nil {
		return nil, err
	}
	if subject == nil {
		return nil, fmt.Errorf("%s names no identity, so the agent has no login at Envoy", IdentityVar)
	}
	projects, err := TradeProjects(getenv)
	if err != nil {
		return nil, err
	}
	key, err := MachineKey(getenv)
	if err != nil {
		return nil, err
	}
	return New(Config{
		BrokerURL: cipheraddr.New(getenv(BrokerURLVar)), Key: key, Subject: subject, Session: session,
		Projects: projects, NoLauncherCredential: true, HTTP: HTTPClient(),
	})
}

func MachineKey(getenv func(string) string) (*ecdsa.PrivateKey, error) {
	kind := strings.TrimSpace(getenv(IdentityVar))
	dir := strings.TrimSpace(getenv(KeyDirVar))
	if kind == IdentityTokenFile && dir == "" {
		return nil, fmt.Errorf("%s is required by %s=%s", KeyDirVar, IdentityVar, kind)
	}
	if kind != IdentityTokenFile && ((kind != IdentityKubernetes && kind != IdentityOIDC) || dir == "") {
		return ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	}
	data, err := os.ReadFile(filepath.Join(dir, RoleKeyFile))
	if err != nil {
		return nil, fmt.Errorf("read this role's agent-secrets key in the directory %s names: %w", KeyDirVar, redact.File(err))
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("this role's agent-secrets key in the directory %s names holds no PEM block", KeyDirVar)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("this role's agent-secrets key in the directory %s names is no PKCS#8 private key", KeyDirVar)
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, fmt.Errorf("this role's agent-secrets key in the directory %s names is not a P-256 key, and a DPoP proof is signed ES256", KeyDirVar)
	}
	return key, nil
}

func SignInFlow(getenv func(string) string) (*DeviceFlow, error) {
	clientID := strings.TrimSpace(getenv(SignInClientIDVar))
	secretFile := strings.TrimSpace(getenv(SignInClientSecretFileVar))
	if clientID == "" && secretFile == "" {
		return nil, nil
	}
	if clientID == "" || secretFile == "" {
		return nil, fmt.Errorf("a person's sign-in needs both %s and %s; this machine has one of them",
			SignInClientIDVar, SignInClientSecretFileVar)
	}
	secret, err := os.ReadFile(secretFile)
	if err != nil {
		return nil, fmt.Errorf("read the sign-in client's secret from the file %s names: %w", SignInClientSecretFileVar, redact.File(err))
	}
	issuer := strings.TrimSpace(getenv(SignInIssuerVar))
	if issuer == "" {
		issuer = DefaultSignInIssuer
	}
	if err := oidc.IssuerRefusal(SignInIssuerVar, issuer); err != nil {
		return nil, err
	}
	return &DeviceFlow{
		Issuer: strings.TrimSuffix(issuer, "/"), ClientID: clientID,
		ClientSecret: strings.TrimSpace(string(secret)), HTTP: HTTPClient(),
	}, nil
}

func required(getenv func(string) string, name, kind string) (string, error) {
	value := strings.TrimSpace(getenv(name))
	if value == "" {
		return "", fmt.Errorf("%s is required by %s=%s", name, IdentityVar, kind)
	}
	return value, nil
}
