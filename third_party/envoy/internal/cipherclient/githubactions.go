package cipherclient

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"time"

	"github.com/sjawhar/envoy/internal/cipher/oauthwire"
	"github.com/sjawhar/envoy/internal/redact"
	"github.com/sjawhar/envoy/internal/redirects"
)

const githubActionsTimeout = 20 * time.Second

type GitHubActionsIdentity struct {
	RequestURL   string
	RequestToken string
	Audience     string
	HTTP         *http.Client
}

func (g *GitHubActionsIdentity) Describe() string {
	return "this GitHub Actions run's OIDC token for " + audienceText(g.Audience) + ", asked for at the URL " +
		ActionsIDTokenRequestURLVar + " names with the token " + ActionsIDTokenRequestTokenVar + " names"
}

func (g *GitHubActionsIdentity) Token(ctx context.Context) (string, string, error) {
	asking := "ask GitHub for this run's OIDC token at the URL " + ActionsIDTokenRequestURLVar + " names"
	endpoint, err := url.Parse(g.RequestURL)
	if err != nil || endpoint.Host == "" || !(endpoint.Scheme == "https" || endpoint.Scheme == "http" && loopbackHost(endpoint.Hostname())) {
		return "", "", fmt.Errorf("%s is not an https URL: the request token is sent there, so it takes https, or http to 127.0.0.1, ::1 or localhost", ActionsIDTokenRequestURLVar)
	}
	query := endpoint.Query()
	query.Set("audience", g.Audience)
	endpoint.RawQuery = query.Encode()

	ctx, cancel := context.WithTimeout(ctx, githubActionsTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return "", "", fmt.Errorf("%s: %w", asking, redact.Class(err))
	}
	req.Header.Set("Authorization", "bearer "+g.RequestToken)
	client := g.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := redirects.Refused(client).Do(req)
	if err != nil {
		return "", "", fmt.Errorf("%s: %w", asking, redact.Class(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", "", fmt.Errorf("%s: the server answered HTTP %d", asking, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", "", fmt.Errorf("%s: %w", asking, redact.Class(err))
	}
	var answer struct {
		Value string `json:"value"`
	}
	if json.Unmarshal(body, &answer) != nil {
		return "", "", fmt.Errorf("%s: the answer is not the JSON this call reads", asking)
	}
	if answer.Value == "" {
		return "", "", fmt.Errorf("%s: the answer holds no value", asking)
	}
	return answer.Value, oauthwire.SubjectTokenTypeGitHub, nil
}

func loopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Zone() == "" && !addr.Is4In6() && addr.IsLoopback()
}
