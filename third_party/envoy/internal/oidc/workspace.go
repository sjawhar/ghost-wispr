package oidc

import (
	"errors"
	"fmt"
	"regexp"

	"github.com/sjawhar/envoy/internal/fold"
)

var (
	ErrNoSubject        = errors.New("oidc: the Google ID token carries no subject")
	ErrNoEmail          = errors.New("oidc: the Google ID token carries no email address")
	ErrNotInDomain      = errors.New("oidc: the Google account is not in the Workspace domain")
	ErrEmailNotVerified = errors.New("oidc: the Google account's email is not verified")
)

var EmailShape = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)

func WorkspaceLogin(claims Claims, domain string) (string, error) {
	if claims.Subject == "" {
		return "", ErrNoSubject
	}
	if !EmailShape.MatchString(claims.Email) {
		return "", ErrNoEmail
	}
	login := fold.ASCII(claims.Email)
	if domain == "" || claims.HostedDomain != domain {
		return login, fmt.Errorf("%s (hd %q): %w", login, claims.HostedDomain, ErrNotInDomain)
	}
	if !claims.EmailVerified {
		return login, fmt.Errorf("%s: %w", login, ErrEmailNotVerified)
	}
	return login, nil
}
