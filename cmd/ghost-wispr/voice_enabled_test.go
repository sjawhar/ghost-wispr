package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

func TestTurningTheVoiceOnOpensTheEnvoySession(t *testing.T) {
	cfg := geminiKeyConfig(strings.Repeat("k", 8))
	cfg.Concierge.EnvoyURL = "http://127.0.0.1:1"
	store := voiceStore(t)
	session := &fakeEnvoySession{}
	opened := make(chan struct{})
	original := openEnvoySession
	t.Cleanup(func() { openEnvoySession = original })
	openEnvoySession = func(context.Context, *envoy.Listener, *envoy.SessionConfig) (envoySession, error) {
		close(opened)
		return session, nil
	}
	sessionLife := &envoyLifetime{ctx: t.Context(), url: cfg.Concierge.EnvoyURL, store: store, logger: discardLogger}
	t.Cleanup(func() { sessionLife.Stop(context.Background()) })
	sessionLife.followEnabled(true)
	select {
	case <-opened:
	case <-time.After(2 * time.Second):
		t.Fatal("turning the voice on did not open the Envoy session")
	}
	sessionLife.followEnabled(false)
	waitUntil(t, "turning the voice off closed the Envoy session", func() bool {
		session.mu.Lock()
		defer session.mu.Unlock()
		return session.closed
	})
}

// TestTheVoiceEnabledHookReachesTheVoiceAndTheEnvoySession fails if the
// settings hook of voice.enabled, as main wires it, does not tell the voice
// of each change (it stops at once when turned off), open the unit's Envoy
// session when the voice is turned on, or close it when the voice is turned
// off.
func TestTheVoiceEnabledHookReachesTheVoiceAndTheEnvoySession(t *testing.T) {
	cfg := geminiKeyConfig(strings.Repeat("k", 8))
	cfg.Concierge.EnvoyURL = "http://127.0.0.1:1"
	session := &fakeEnvoySession{}
	opened := make(chan struct{}, 1)
	original := openEnvoySession
	t.Cleanup(func() { openEnvoySession = original })
	openEnvoySession = func(context.Context, *envoy.Listener, *envoy.SessionConfig) (envoySession, error) {
		opened <- struct{}{}
		return session, nil
	}
	life := &envoyLifetime{ctx: t.Context(), url: cfg.Concierge.EnvoyURL, store: voiceStore(t), logger: discardLogger}
	t.Cleanup(func() { life.Stop(context.Background()) })
	var link voiceLink
	heard := &closingsHeard{}
	link.set(heard)
	changes := func() int {
		heard.mu.Lock()
		defer heard.mu.Unlock()
		return heard.enabledChanges
	}

	cfg.Voice.Enabled = true
	followVoiceEnabled(&link, life)(&cfg)
	if n := changes(); n != 1 {
		t.Fatalf("turned on, the voice heard %d settings changes, want 1", n)
	}
	select {
	case <-opened:
	case <-time.After(2 * time.Second):
		t.Fatal("turning the voice on did not open the Envoy session")
	}
	waitUntil(t, "the open session installed", func() bool { return life.current() == session })

	cfg.Voice.Enabled = false
	followVoiceEnabled(&link, life)(&cfg)
	if n := changes(); n != 2 {
		t.Fatalf("turned off, the voice heard %d settings changes, want 2", n)
	}
	session.mu.Lock()
	closed := session.closed
	session.mu.Unlock()
	if !closed {
		t.Fatal("turning the voice off left the Envoy session open")
	}
}
