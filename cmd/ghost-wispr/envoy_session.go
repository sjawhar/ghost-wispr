package main

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/brokertoken"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// envoySession is the unit's Envoy session. *envoy.Session implements it.
type envoySession interface {
	ID() string
	Lookup(context.Context, string) (envoy.SessionInfo, error)
	Send(context.Context, *envoy.SendRequest) (envoy.SendResult, error)
	Publish(context.Context, *envoy.PublishRequest) (envoy.PublishResult, error)
	Close(context.Context) error
}

// envoyOpener opens the unit's Envoy session: open opens it (nil:
// envoy.OpenSession), and a failed open, or a failed read of the session's
// state, is tried again after retryFirst (zero: envoyRetryFirst), then after
// each wait doubled up to envoyRetryMax. Tests give a fake open and a shorter
// first wait. hub is the broker token the session's listener calls and its
// NATS connection present (newEnvoyCredential), traded under the session's own
// id; nil presents none.
type envoyOpener struct {
	open       func(ctx context.Context, listener *envoy.Listener, cfg *envoy.SessionConfig) (envoySession, error)
	retryFirst time.Duration
	hub        *brokertoken.Source
}

// natsCredential is hub as the session's NATS credential: the same token and
// key the listener's HTTP client presents. A nil hub is no credential, never a
// credential that holds a nil source.
func (o envoyOpener) natsCredential() envoy.NATSCredential {
	if o.hub == nil {
		return nil
	}
	return o.hub
}

func (o envoyOpener) openSession(ctx context.Context, listener *envoy.Listener, cfg *envoy.SessionConfig) (envoySession, error) {
	if o.open != nil {
		return o.open(ctx, listener, cfg)
	}
	return envoy.OpenSession(ctx, listener, cfg)
}

func (o envoyOpener) firstRetry() time.Duration {
	if o.retryFirst > 0 {
		return o.retryFirst
	}
	return envoyRetryFirst
}

const envoyRetryFirst = time.Second

const envoyRetryMax = time.Minute

func nextEnvoyRetry(wait time.Duration) time.Duration { return min(2*wait, envoyRetryMax) }

// startEnvoySession opens the Pi's Envoy session with opener, retrying until
// it opens, tells opened of it, and returns what closes it.
func startEnvoySession(ctx context.Context, url string, state envoy.EnvoyState, logger *slog.Logger, opener envoyOpener, deliver func(context.Context, *envoy.Message) error, opened func(envoySession)) (func(context.Context), error) {
	if url == "" {
		logger.Warn("envoy: no voice.envoy_url; the voice cannot ask an agent")
		return func(context.Context) {}, nil
	}
	listener, err := envoy.NewListener(url, newEnvoyHTTP(logger, opener.hub))
	if err != nil {
		return nil, fmt.Errorf("envoy: %w", err)
	}
	sessions := make(chan envoySession, 1)
	sessionCtx, cancel := context.WithCancel(ctx)
	go func() {
		defer close(sessions)
		wait := opener.firstRetry()
		for {
			session, err := opener.openSession(sessionCtx, listener, &envoy.SessionConfig{
				SessionID: state.SessionID, Resume: state.Resume, SaveResume: state.SaveResume,
				Title: "Ghost Wispr", Dir: "ghost-wispr", Host: "ghost-wispr", Plugin: "ghost-wispr", PluginVersion: Version,
				// steer is Dispatch's default delivery mode. Envoy answers a
				// send to a session that advertises none with the state
				// no_receiver, which tells the sender that the voice takes no
				// message, although the message does reach the room.
				Capabilities: []string{"steer"},
				Deliver:      deliver, Logger: logger, Credential: opener.natsCredential(),
			})
			if err == nil {
				opened(session)
				logger.Info("envoy: session is open")
				sessions <- session
				return
			}
			logger.Warn("envoy: session did not open; trying again", "error", err, "retry_in", wait)
			select {
			case <-sessionCtx.Done():
				return
			case <-time.After(wait):
			}
			wait = nextEnvoyRetry(wait)
		}
	}()
	closeSession := func(ctx context.Context, session envoySession) {
		closeCtx, done := context.WithTimeout(ctx, 5*time.Second)
		defer done()
		if err := session.Close(closeCtx); err != nil {
			logger.Warn("envoy: close session", "error", err)
		}
	}
	return func(ctx context.Context) {
		cancel()
		select {
		case session := <-sessions:
			if session != nil {
				closeSession(ctx, session)
			}
			return
		default:
		}
		select {
		case session := <-sessions:
			if session != nil {
				closeSession(ctx, session)
			}
		case <-ctx.Done():
			logger.Warn("envoy: opening did not finish before shutdown deadline", "error", context.Cause(ctx))
			go func() {
				if session := <-sessions; session != nil {
					closeSession(context.Background(), session)
				}
			}()
		}
	}, nil
}
