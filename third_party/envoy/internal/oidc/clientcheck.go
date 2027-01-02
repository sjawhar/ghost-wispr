package oidc

import (
	"context"
	"errors"
	"fmt"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/sjawhar/envoy/internal/oauthrefusal"
	"github.com/sjawhar/envoy/internal/redact"
)

type ClientCheck string

const (
	ClientCheckReady             ClientCheck = "ready"
	ClientCheckRejected          ClientCheck = "client_rejected"
	ClientCheckIssuerUnreachable ClientCheck = "issuer_unreachable"
)

func CheckClient(ctx context.Context, issuer, clientID, clientSecret string, options ...LazyOption) (ClientCheck, error) {
	arm := lazyOptionsOf(options).arm
	client := tokenClient(arm)
	flow, err := discoverCodeFlow(gooidc.ClientContext(ctx, client), issuer, clientID, clientSecret, arm)
	if err != nil {
		return ClientCheckIssuerUnreachable, err
	}
	_, err = flow.config.Exchange(context.WithValue(ctx, oauth2.HTTPClient, client), oauth2.GenerateVerifier())
	var retrieve *oauth2.RetrieveError
	switch {
	case err == nil:
		return ClientCheckReady, nil
	case !errors.As(err, &retrieve) || retrieve.Response == nil:
		return ClientCheckIssuerUnreachable, fmt.Errorf("oidc: check the client at %s: %w", redact.URL(issuer), issuerError(issuer, err))
	case oauthrefusal.Refusal(err) == "invalid_grant":
		return ClientCheckReady, nil
	case oauthrefusal.Refuses(retrieve.Response.StatusCode):
		return ClientCheckRejected, fmt.Errorf("oidc: issuer %s refused the client %s: HTTP %d with the OAuth error %q",
			redact.URL(issuer), clientID, retrieve.Response.StatusCode, retrieve.ErrorCode)
	case oauthrefusal.Outage(retrieve.Response.StatusCode):
		return ClientCheckIssuerUnreachable, fmt.Errorf("oidc: issuer %s could not answer the client check: HTTP %d: %w", redact.URL(issuer), retrieve.Response.StatusCode, issuerError(issuer, err))
	}
	return ClientCheckIssuerUnreachable, fmt.Errorf("oidc: issuer %s answered the client check HTTP %d with the OAuth error %q and no refusal, which says nothing about the client: %w",
		redact.URL(issuer), retrieve.Response.StatusCode, retrieve.ErrorCode, issuerError(issuer, err))
}
