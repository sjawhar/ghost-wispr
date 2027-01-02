package main

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/google/uuid"

	"github.com/sjawhar/ghost-wispr/internal/brokertoken"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// unitAgents follows the session lifetime rather than retaining a closed session.
type unitAgents struct {
	lifetime *envoyLifetime
	listener *envoy.Listener
}

func newUnitAgents(cfg *config.Config, lifetime *envoyLifetime, logger *slog.Logger) *unitAgents {
	if cfg.Voice.EnvoyURL == "" {
		return nil
	}
	var hub *brokertoken.Source
	if lifetime != nil {
		hub = lifetime.opener.hub
	}
	listener, err := envoy.NewListener(cfg.Voice.EnvoyURL, newEnvoyHTTP(logger, hub))
	if err != nil {
		logger.Warn("envoy: cannot configure agent functions", "error", err)
	}
	return &unitAgents{lifetime: lifetime, listener: listener}
}

func (a *unitAgents) session() (envoySession, error) {
	if a != nil && a.lifetime != nil {
		if s := a.lifetime.current(); s != nil {
			return s, nil
		}
	}
	return nil, fmt.Errorf("envoy session is not open: %w", dispatch.ErrUnreachable)
}

func (a *unitAgents) ID() string {
	s, err := a.session()
	if err != nil {
		return ""
	}
	return s.ID()
}

func (a *unitAgents) Lookup(ctx context.Context, id string) (envoy.SessionInfo, error) {
	s, err := a.session()
	if err != nil {
		return envoy.SessionInfo{}, err
	}
	return s.Lookup(ctx, id)
}

func (a *unitAgents) Sessions(ctx context.Context, title, dir string) ([]envoy.ListedSession, error) {
	if _, err := a.session(); err != nil {
		return nil, err
	}
	if a.listener == nil {
		return nil, fmt.Errorf("envoy listener is not configured: %w", dispatch.ErrUnreachable)
	}
	return a.listener.Sessions(ctx, title, dir)
}

func (a *unitAgents) Role(ctx context.Context, role string) (envoy.RoleHolder, error) {
	if _, err := a.session(); err != nil {
		return envoy.RoleHolder{}, err
	}
	if a.listener == nil {
		return envoy.RoleHolder{}, fmt.Errorf("envoy listener is not configured: %w", dispatch.ErrUnreachable)
	}
	return a.listener.Role(ctx, role)
}

func (a *unitAgents) Send(ctx context.Context, r *envoy.SendRequest) (envoy.SendResult, error) {
	s, err := a.session()
	if err != nil {
		return envoy.SendResult{}, err
	}
	return s.Send(ctx, r)
}

func (a *unitAgents) Publish(ctx context.Context, r *envoy.PublishRequest) (envoy.PublishResult, error) {
	s, err := a.session()
	if err != nil {
		return envoy.PublishResult{}, err
	}
	return s.Publish(ctx, r)
}

// notice tells the sender of a message that the room never heard it. Each
// notice is its own send, under a key of its own.
func (a *unitAgents) notice(ctx context.Context, to, inReplyTo, text string) error {
	return a.noticeOnce(ctx, to, inReplyTo, text, uuid.NewString())
}

// noticeOnce sends a notice the unit may send again: key names the send, so
// Envoy stores one message however often it is sent. The queued notices of
// the messages the room never heard go this way (internal/voice,
// UnheardNotices), under the key the queue keeps.
func (a *unitAgents) noticeOnce(ctx context.Context, to, inReplyTo, text, key string) error {
	_, err := a.Send(ctx, &envoy.SendRequest{Target: to, Message: text, InReplyTo: inReplyTo, Reply: envoy.ReplyNone, IdempotencyKey: key})
	return err
}
