package main

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/brokertoken"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/googleauth"
)

// newEnvoyCredential is the broker token each of the unit's calls to the
// Envoy hub presents: the event publisher's, the voice session's and the agent
// functions' registry reads. It is traded for the unit's Google identity, from
// its credential file, at the broker GHOST_WISPR_ENVOY_BROKER_URL names, under
// the unit's Envoy session id (envoy.LoadSessionID, read at each trade): the
// session the voice registers, so the hub takes that session's registration
// and sends as its own. A publish names no session, and the same token is good
// for it. The start reads the URL and the credential file once. A trade that
// fails, the session id's read included, sends no call.
//
// It is nil when no broker is named: those calls then carry no credential,
// which it logs whenever the unit calls the hub at all. A broker named that
// cannot be used gives a credential that fails each call (brokertoken.Refusing):
// the calls stop rather than go out with no credential, and recording goes on.
func newEnvoyCredential(cfg *config.Config, state envoy.AppState, logger *slog.Logger) *brokertoken.Source {
	callsHub := envoyPublishingOn(cfg) || strings.TrimSpace(cfg.Concierge.EnvoyURL) != ""
	if cfg.EnvoyBrokerURL == "" {
		if callsHub {
			logger.Warn("envoy: no " + config.EnvPrefix + "ENVOY_BROKER_URL, so the unit's calls to the Envoy hub carry no credential")
		}
		return nil
	}
	source, err := envoyBrokerSource(cfg, func() (string, error) { return envoy.LoadSessionID(state) }, logger)
	if err != nil {
		logger.Error("envoy: no call goes to the Envoy hub until "+config.EnvPrefix+"ENVOY_BROKER_URL is fixed", "error", err)
		return brokertoken.Refusing(err)
	}
	return source
}

// envoyBrokerSource is a broker token traded for the unit's Google identity,
// from its credential file, at the broker GHOST_WISPR_ENVOY_BROKER_URL names,
// under the session id session reads at each trade.
func envoyBrokerSource(cfg *config.Config, session func() (string, error), logger *slog.Logger) (*brokertoken.Source, error) {
	credentials := cfg.GoogleCredentialsFile
	return brokertoken.NewSource(&brokertoken.Config{
		BrokerURL: cfg.EnvoyBrokerURL,
		Session:   session,
		Subject: func(ctx context.Context, audience string) (string, error) {
			return googleauth.IDToken(ctx, credentials, audience)
		},
		Logger: logger,
	})
}

// envoyHubTransport is the transport of each call to the Envoy hub: the envoy
// package's hub transport (envoy.NewHubTransport), presenting credential's
// token when there is one.
func envoyHubTransport(credential *brokertoken.Source) http.RoundTripper {
	if credential == nil {
		return envoy.NewHubTransport()
	}
	return credential.Transport(envoy.NewHubTransport())
}

// noRedirect has a hub client hand a 3xx back as the answer: a call that
// presents the broker token is never sent on to another origin.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// envoyPublishHTTP is the event publisher's client for the hub: the envoy
// package's own when there is no credential, else the same 10 s bound with
// the credential's transport, following no redirect.
func envoyPublishHTTP(credential *brokertoken.Source) *http.Client {
	if credential == nil {
		return nil
	}
	return &http.Client{Timeout: 10 * time.Second, Transport: envoyHubTransport(credential), CheckRedirect: noRedirect}
}
