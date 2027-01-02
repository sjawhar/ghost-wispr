package cipherclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/sjawhar/envoy/internal/cipher/oauthwire"
	"github.com/sjawhar/envoy/internal/googleidentity"
	"github.com/sjawhar/envoy/internal/redact"
)

const (
	DefaultSecurityTokenServiceURL = "https://sts.googleapis.com/v1/token"
	DefaultIAMCredentialsURL       = "https://iamcredentials.googleapis.com"
	poolRequestedTokenType         = oauthwire.SubjectTokenTypeAccessToken
	poolScope                      = "https://www.googleapis.com/auth/cloud-platform"
	poolTimeout                    = 20 * time.Second
)

type PoolIdentity struct {
	Subject                 Source
	Audience                string
	ServiceAccount          string
	TokenAudience           string
	SecurityTokenServiceURL string
	IAMCredentialsURL       string
	HTTP                    *http.Client
}

func (p *PoolIdentity) Describe() string {
	pool := "that " + PoolAudienceVar + " names"
	if poolProvider.MatchString(p.Audience) {
		pool = p.Audience + " (" + PoolAudienceVar + " names it)"
	}
	return "a Google identity token for " + redact.URL(p.TokenAudience) + " (" + MachineAudienceVar + " names the audience) minted through the workload identity pool " + pool + " as " + ServiceAccountWords(p.ServiceAccount, PoolAccountVar)
}

var poolProvider = regexp.MustCompile(`^//iam\.googleapis\.com/projects/[0-9]+/locations/global/workloadIdentityPools/[a-z0-9-]+/providers/[a-z0-9-]+$`)

var (
	serviceAccountEmail = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}@[a-z][a-z0-9-]*(?:\.[a-z][a-z0-9-]*)*\.gserviceaccount\.com$`)
	serviceAccountID    = regexp.MustCompile(`^[0-9]{1,32}$`)
)

func ServiceAccountShaped(account string) bool {
	return serviceAccountEmail.MatchString(account) || serviceAccountID.MatchString(account)
}

func ServiceAccountWords(account, setting string) string {
	if ServiceAccountShaped(account) {
		return account
	}
	return "the service account " + setting + " names (not printed: it has neither the shape of a service account's email nor of its unique id)"
}

func (p *PoolIdentity) Token(ctx context.Context) (string, string, error) {
	subject, subjectType, err := p.Subject.Token(ctx)
	if err != nil {
		return "", "", fmt.Errorf("read the credential the workload identity pool federates: %w", err)
	}
	federated, err := p.federate(ctx, subject, subjectType)
	if err != nil {
		return "", "", err
	}
	token, err := generateIDToken(ctx, p.HTTP, p.IAMCredentialsURL, p.ServiceAccount, ServiceAccountWords(p.ServiceAccount, PoolAccountVar), p.TokenAudience, federated)
	if err != nil {
		return "", "", err
	}
	return token, oauthwire.SubjectTokenTypeGoogle, nil
}

func (p *PoolIdentity) federate(ctx context.Context, subject, subjectType string) (string, error) {
	endpoint := p.SecurityTokenServiceURL
	if endpoint == "" {
		endpoint = DefaultSecurityTokenServiceURL
	}
	body, err := json.Marshal(map[string]string{
		"audience":           p.Audience,
		"grantType":          GrantTypeTokenExchange,
		"requestedTokenType": poolRequestedTokenType,
		"scope":              poolScope,
		"subjectTokenType":   poolSubjectTokenType(subjectType),
		"subjectToken":       subject,
	})
	if err != nil {
		return "", fmt.Errorf("build the security token service request: %w", err)
	}
	var answer struct {
		AccessToken string `json:"access_token"`
	}
	if err := postGoogle(ctx, p.HTTP, endpoint, "", body, &answer); err != nil {
		return "", fmt.Errorf("trade this machine's credential at the security token service %s: %w", redact.URL(endpoint), err)
	}
	if answer.AccessToken == "" {
		return "", fmt.Errorf("the security token service %s answered no access_token", redact.URL(endpoint))
	}
	return answer.AccessToken, nil
}

func generateIDToken(ctx context.Context, client *http.Client, iamURL, serviceAccount, named, audience, bearer string) (string, error) {
	origin := iamURL
	if origin == "" {
		origin = DefaultIAMCredentialsURL
	}
	endpoint := strings.TrimSuffix(origin, "/") + "/v1/projects/-/serviceAccounts/" +
		url.PathEscape(serviceAccount) + ":generateIdToken"
	body, err := json.Marshal(map[string]any{"audience": audience, "includeEmail": true})
	if err != nil {
		return "", fmt.Errorf("build the generateIdToken request: %w", err)
	}
	var answer struct {
		Token string `json:"token"`
	}
	at := "IAM Credentials' generateIdToken at " + redact.URL(origin) + " for " + named
	if err := postGoogle(ctx, client, endpoint, bearer, body, &answer); err != nil {
		return "", fmt.Errorf("mint this machine's identity token with %s: %w", at, err)
	}
	if answer.Token == "" {
		return "", fmt.Errorf("%s answered no token", at)
	}
	return answer.Token, nil
}

func postGoogle(ctx context.Context, client *http.Client, endpoint, bearer string, body []byte, out any) error {
	ctx, cancel := context.WithTimeout(ctx, poolTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return redact.Class(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return redact.Class(err)
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return redact.Class(err)
	}
	if resp.StatusCode/100 != 2 {
		return &googleidentity.StatusError{Status: resp.StatusCode, Text: redact.Answered(resp.StatusCode, answer)}
	}
	if json.Unmarshal(answer, out) != nil {
		return errors.New("the answer is not the JSON this call reads")
	}
	return nil
}

func poolSubjectTokenType(brokerType string) string {
	if brokerType == oauthwire.SubjectTokenTypeKubernetes {
		return "urn:ietf:params:oauth:token-type:jwt"
	}
	return brokerType
}
