package main

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/sjawhar/envoy/cipherclient"
	"github.com/sjawhar/envoy/listenerwire/native"

	"github.com/sjawhar/ghost-wispr/internal/brokertoken"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/envoynative"
	"github.com/sjawhar/ghost-wispr/internal/googleauth"
)

// What the unit's Envoy session says of itself, on both paths: agents find
// the unit by its title.
const (
	envoyTitle  = "Ghost Wispr"
	envoyDir    = "ghost-wispr"
	envoyHost   = "ghost-wispr"
	envoyPlugin = "ghost-wispr"
)

// envoyCapabilities are what the unit's session advertises. steer is
// Dispatch's default delivery mode. Envoy answers a send to a session that
// advertises none with the state no_receiver, which tells the sender that
// the voice takes no message, although the message does reach the room.
func envoyCapabilities() []string { return []string{"steer"} }

// envoyNativeSetup is what the unit's session needs to follow the path its
// tokens name (internal/envoynative): the native servers' URL
// (voice.envoy_native_url), the broker the follower trades at, the unit's
// Google identity there, and the store of its record. A lifetime without one
// runs the legacy session alone.
type envoyNativeSetup struct {
	url     string
	broker  string
	subject cipherclient.Source
	store   envoynative.Store
	// client makes the follower's broker client (nil: envoynative.NewClient).
	// Tests give one that trades at a fake broker.
	client func(session string) (*cipherclient.Client, error)
	// transport is for tests (internal/envoynative.Config's Dial, Times,
	// AskEvery); the zero value is the real one.
	transport envoynative.Config
}

// newEnvoyNativeSetup is the native setup the configuration asks for: nil
// when voice.envoy_native_url is empty, and nil, with a warning, when no
// broker is named or the broker URL cannot be used, since the follower
// trades its tokens there. Then the session stays on the legacy path.
func newEnvoyNativeSetup(cfg *config.Config, store envoynative.Store, logger *slog.Logger) *envoyNativeSetup {
	url := strings.TrimSpace(cfg.Voice.EnvoyNativeURL)
	if url == "" {
		return nil
	}
	if cfg.EnvoyBrokerURL == "" {
		logger.Warn("envoy: voice.envoy_native_url is set, but no " + config.EnvPrefix + "ENVOY_BROKER_URL names the broker that tells the unit's session its path; the session stays on the legacy path")
		return nil
	}
	credentials := cfg.GoogleCredentialsFile
	subject, err := brokertoken.NewGoogleSubject(cfg.EnvoyBrokerURL, func(ctx context.Context, audience string) (string, error) {
		return googleauth.IDToken(ctx, credentials, audience)
	}, nil)
	if err != nil {
		logger.Warn("envoy: the unit's session stays on the legacy path", "error", err)
		return nil
	}
	return &envoyNativeSetup{url: url, broker: cfg.EnvoyBrokerURL, subject: subject, store: store}
}

// envoyPaths are the mail paths every token the unit asks for names
// (brokertoken.Config.Paths): both, where the configuration names the native
// servers, and none, as before, where it does not.
func envoyPaths(cfg *config.Config) []string {
	if strings.TrimSpace(cfg.Voice.EnvoyNativeURL) == "" {
		return nil
	}
	return envoynative.Paths
}

// startEnvoyFollower runs run's session on the path its tokens name. The
// legacy transport is the session startEnvoySession opens; the native one is
// envoynative's, and the listener's HTTP API serves its sends, lookups and
// publishes (envoy.Caller). It falls back to the legacy session alone where
// the follower cannot be made.
func (l *envoyLifetime) startEnvoyFollower(ctx context.Context, run *envoyRun, state envoy.EnvoyState) (func(context.Context), error) {
	n := l.native
	legacy := func(ctx context.Context, lost func()) func(context.Context) {
		generation := l.install(run, nil)
		opener := l.opener
		opener.disconnected = lost
		stop, err := startEnvoySession(ctx, l.url, state, l.logger, opener, l.deliver, func(session envoySession) {
			l.installIf(run, generation, session)
		})
		if err != nil {
			l.logger.Warn("envoy: cannot start session", "error", err)
			return func(context.Context) {}
		}
		return stop
	}
	listener, err := envoy.NewListener(l.url, newEnvoyHTTP(l.logger, l.opener.hub))
	if err != nil {
		return nil, fmt.Errorf("envoy: %w", err)
	}
	caller, err := listener.Caller(state.SessionID)
	if err != nil {
		return nil, fmt.Errorf("envoy: %w", err)
	}
	newClient := n.client
	if newClient == nil {
		newClient = func(session string) (*cipherclient.Client, error) {
			return envoynative.NewClient(n.broker, session, n.subject, nil, l.logger)
		}
	}
	client, err := newClient(state.SessionID)
	var follower *envoynative.Follower
	if err == nil {
		cfg := n.transport
		cfg.Session, cfg.Client, cfg.Server, cfg.Store, cfg.Deliver, cfg.Legacy, cfg.Log = state.SessionID, client, n.url, n.store, l.deliver, legacy, l.logger
		cfg.Presence = native.Presence{
			Title: envoyTitle, Dir: envoyDir, Host: envoyHost, MachineID: envoyHost, Plugin: envoyPlugin, PluginVersion: Version,
			Capabilities: envoyCapabilities(),
		}
		cfg.Running = func(t envoynative.Transport) {
			switch t {
			case envoynative.NativeTransport:
				l.install(run, caller)
			case envoynative.NoTransport:
				l.install(run, nil)
			}
		}
		follower, err = envoynative.New(cfg)
	}
	if err != nil {
		l.logger.Warn("envoy: the unit's session cannot follow its path, and stays on the legacy path", "error", err)
		return legacy(ctx, nil), nil
	}
	// Only the returned stop ends the follower, with the deadline its caller
	// gives: the native session's Stop takes it as the time the unit has to
	// be gone.
	return follower.Start(context.WithoutCancel(ctx)), nil
}

// install makes session run's session, unless run is no longer the one that
// runs, and answers the generation it made: a legacy session that opens later
// installs itself only under the generation its start had (installIf).
func (l *envoyLifetime) install(run *envoyRun, session envoySession) uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	run.generation++
	if l.run == run && l.enabled && !l.closed {
		run.session = session
	}
	return run.generation
}

// installIf makes session run's session where generation is still the last
// one install made.
func (l *envoyLifetime) installIf(run *envoyRun, generation uint64, session envoySession) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if run.generation == generation && l.run == run && l.enabled && !l.closed {
		run.session = session
	}
}
