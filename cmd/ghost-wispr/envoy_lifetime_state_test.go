package main

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

type gatedEnvoyState struct {
	envoy.AppState
	key     string
	entered chan struct{}
	release chan struct{}
	blocked atomic.Bool
}

func (s *gatedEnvoyState) SetAppState(key, value string) error {
	if key == s.key && s.blocked.CompareAndSwap(false, true) {
		close(s.entered)
		<-s.release
	}
	return s.AppState.SetAppState(key, value)
}

type onceFailingEnvoyState struct {
	envoy.AppState
	reads  atomic.Int32
	failed chan struct{}
}

func (s *onceFailingEnvoyState) GetAppState(key string) (string, bool, error) {
	if s.reads.Add(1) == 1 {
		close(s.failed)
		return "", false, errors.New("temporary state read failure")
	}
	return s.AppState.GetAppState(key)
}

func TestEnabledEnvoyRecoversFromStateReadFailure(t *testing.T) {
	runParallel(t)
	state := &onceFailingEnvoyState{AppState: conciergeStore(t), failed: make(chan struct{})}
	opened := make(chan struct{}, 1)
	open := func(context.Context, *envoy.Listener, *envoy.SessionConfig) (envoySession, error) {
		opened <- struct{}{}
		return &fakeEnvoySession{}, nil
	}
	// The state read is tried again after a millisecond, not the unit's
	// second: the test is that it is tried again.
	lifetime := &envoyLifetime{ctx: t.Context(), url: "http://127.0.0.1:1", store: state, logger: discardLogger,
		opener: envoyOpener{open: open, retryFirst: time.Millisecond}}
	t.Cleanup(func() { lifetime.Stop(context.Background()) })
	lifetime.followEnabled(true)
	<-state.failed
	lifetime.followEnabled(true)
	select {
	case <-opened:
	case <-time.After(2 * time.Second):
		t.Fatal("Envoy did not recover after the first state read failed")
	}
}

func TestEnvoyStateWritesStayOrderedAcrossRestarts(t *testing.T) {
	runParallel(t)
	for _, key := range []string{"voice_envoy_session_id", "voice_envoy_resume"} {
		t.Run(key, func(t *testing.T) {
			store := conciergeStore(t)
			if key == "voice_envoy_resume" {
				if _, err := envoy.LoadEnvoyState(store); err != nil {
					t.Fatal(err)
				}
			}
			state := &gatedEnvoyState{AppState: store, key: key, entered: make(chan struct{}), release: make(chan struct{})}
			var release sync.Once
			t.Cleanup(func() { release.Do(func() { close(state.release) }) })
			opened := make(chan string, 2)
			var calls atomic.Int32
			open := func(ctx context.Context, _ *envoy.Listener, cfg *envoy.SessionConfig) (envoySession, error) {
				n := calls.Add(1)
				if key == "voice_envoy_resume" {
					if err := cfg.SaveResume(envoy.ResumePoint{StreamID: "stream", Seq: uint64(n * 10)}); err != nil {
						return nil, err
					}
				}
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				opened <- cfg.SessionID
				return &fakeEnvoySession{}, nil
			}
			lifetime := &envoyLifetime{ctx: t.Context(), url: "http://127.0.0.1:1", store: state, logger: discardLogger, opener: envoyOpener{open: open}}
			t.Cleanup(func() {
				release.Do(func() { close(state.release) })
				lifetime.Stop(context.Background())
			})
			lifetime.followEnabled(true)
			select {
			case <-state.entered:
			case <-time.After(2 * time.Second):
				t.Fatal("control: the first state write did not block")
			}
			offDone := make(chan struct{})
			go func() { lifetime.followEnabled(false); close(offDone) }()
			waitUntil(t, "the first session detached", func() bool {
				lifetime.mu.Lock()
				defer lifetime.mu.Unlock()
				return !lifetime.enabled && lifetime.run == nil
			})
			lifetime.followEnabled(true)
			var active string
			select {
			case active = <-opened:
			case <-time.After(200 * time.Millisecond):
			}
			release.Do(func() { close(state.release) })
			if active == "" {
				select {
				case active = <-opened:
				case <-time.After(2 * time.Second):
					t.Fatal("the restarted Envoy session did not open")
				}
			}
			select {
			case <-offDone:
			case <-time.After(2 * time.Second):
				t.Fatal("the old session did not stop")
			}
			persistedID, _, err := store.GetAppState("voice_envoy_session_id")
			if err != nil || persistedID != active {
				t.Fatalf("persisted identity %q, active %q, err %v", persistedID, active, err)
			}
			if key == "voice_envoy_resume" {
				raw, ok, err := store.GetAppState(key)
				var point envoy.ResumePoint
				if err != nil || !ok || json.Unmarshal([]byte(raw), &point) != nil || point.Seq != 20 {
					t.Fatalf("resume = %q, present %v, err %v; want sequence 20", raw, ok, err)
				}
			}
		})
	}
}
