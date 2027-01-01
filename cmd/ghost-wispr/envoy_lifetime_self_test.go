package main

import (
	"context"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// TestTheLifetimeNamesItsOwnSessionBeforeItOpens fails if the unit's Envoy
// lifetime does not name the id it opens its session under, or names it only
// after the open: the roster drops a JOIN from that id (voice, JoinedAgents
// Self), and the first message the session delivers can come before the open
// returns. The opener reads the lifetime's id while it opens, and once more
// after; both must be the id the session is opened under.
func TestTheLifetimeNamesItsOwnSessionBeforeItOpens(t *testing.T) {
	runParallel(t)
	type opening struct{ opened, during string }
	opened := make(chan opening, 2)
	var lifetime *envoyLifetime
	open := func(_ context.Context, _ *envoy.Listener, cfg *envoy.SessionConfig) (envoySession, error) {
		opened <- opening{opened: cfg.SessionID, during: lifetime.sessionID()}
		return &fakeEnvoySession{}, nil
	}
	lifetime = &envoyLifetime{ctx: t.Context(), url: "http://127.0.0.1:1", store: voiceStore(t), logger: discardLogger, opener: envoyOpener{open: open}}
	t.Cleanup(func() { lifetime.Stop(context.Background()) })
	if id := lifetime.sessionID(); id != "" {
		t.Fatalf("the lifetime names %q before any run loaded an id, want none", id)
	}
	lifetime.followEnabled(true)
	var got opening
	select {
	case got = <-opened:
	case <-time.After(5 * time.Second):
		t.Fatal("the unit's Envoy session did not open")
	}
	if got.opened == "" || envoy.ValidSessionID(got.opened) != nil {
		t.Fatalf("the session opened under the id %q, want a valid Envoy session id", got.opened)
	}
	if got.during != got.opened {
		t.Errorf("while the session opened under %q, the lifetime named %q; want the same id, so a message that comes before the open returns finds it", got.opened, got.during)
	}
	if after := lifetime.sessionID(); after != got.opened {
		t.Errorf("once the session is open under %q, the lifetime names %q", got.opened, after)
	}
}
