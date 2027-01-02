package oidc

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/sjawhar/envoy/natsurl"
)

const DiscoveryTimeout = 30 * time.Second

func ConfigFromEnv(getenv func(string) string, issuerVar, audienceVar string) (issuer, audience string, err error) {
	if issuer, audience, err = PairFromEnv(getenv, issuerVar, audienceVar); err != nil {
		return "", "", err
	}
	if err := IssuerRefusal(issuerVar, issuer); err != nil {
		return "", "", err
	}
	return issuer, audience, nil
}

func PairFromEnv(getenv func(string) string, issuerVar, audienceVar string) (issuer, audience string, err error) {
	issuer = strings.TrimSpace(getenv(issuerVar))
	audience = strings.TrimSpace(getenv(audienceVar))
	switch {
	case issuer == "" && audience == "":
		return "", "", nil
	case issuer == "":
		return "", "", fmt.Errorf("%s is required when %s is set", issuerVar, audienceVar)
	case audience == "":
		return "", "", fmt.Errorf("%s is required when %s is set", audienceVar, issuerVar)
	}
	return issuer, audience, nil
}

func IssuerRefusal(setting, issuer string) error {
	if issuer == "" {
		return nil
	}
	parsed, err := url.Parse(issuer)
	switch {
	case err != nil:
		return fmt.Errorf("%s does not parse as a URL", setting)
	case parsed.User != nil:
		return fmt.Errorf("%s cannot be read: it holds a user name or a password, which no issuer URL has", setting)
	case natsurl.UserinfoPastHost(parsed):
		return fmt.Errorf("%s cannot be read: %s", setting, natsurl.UserinfoPastHostReason)
	case parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || strings.Contains(issuer, "#"):
		return fmt.Errorf("%s cannot be read: it holds a query or a fragment, which no issuer identifier has", setting)
	}
	return nil
}
