package main

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/concierge"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

func TestVoiceOffClosesEnvoyWhenConciergeStoreIsBlocked(t *testing.T) {
	store := conciergeStore(t)
	if err := store.CreateSession("meeting", time.Now()); err != nil {
		t.Fatal(err)
	}
	cfg := geminiKeyConfig(strings.Repeat("k", 8))
	lazy := newLazyConcierge(func() (*concierge.Concierge, func(context.Context), error) {
		return startConcierge(t.Context(), &cfg, store, discardLogger, nil, nil)
	}, nil, discardLogger)
	if _, err := lazy.start(); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateVoiceTask(&storage.VoiceTask{ID: "q1", SessionID: "meeting", AskedAt: time.Now(), Holder: "session:agent-7"}); err != nil {
		t.Fatal(err)
	}
	opened := make(chan *fakeEnvoySession, 2)
	original := openEnvoySession
	t.Cleanup(func() { openEnvoySession = original })
	openEnvoySession = func(context.Context, *envoy.Listener, *envoy.SessionConfig) (envoySession, error) {
		s := &fakeEnvoySession{}
		opened <- s
		return s, nil
	}
	life := &envoyLifetime{ctx: t.Context(), url: "http://127.0.0.1:1", store: conciergeStore(t), logger: discardLogger}
	t.Cleanup(func() { lazy.Stop(context.Background()); life.Stop(context.Background()) })
	life.followEnabled(true)
	var first *fakeEnvoySession
	select {
	case first = <-opened:
	case <-time.After(2 * time.Second):
		t.Fatal("control: Envoy did not open")
	}
	waitUntil(t, "Envoy session installed", func() bool { return life.current() == first })
	conn, err := store.DB().Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var release sync.Once
	releaseStore := func() { release.Do(func() { _ = conn.Close() }) }
	t.Cleanup(releaseStore)
	waits := store.DB().Stats().WaitCount
	var link voiceLink
	timerRequested := make(chan time.Duration, 1)
	deadline := make(chan time.Time, 1)
	hook := followVoiceEnabledWithTimer(&link, lazy, life, func(d time.Duration) <-chan time.Time {
		timerRequested <- d
		return deadline
	})
	cfg.Voice.Enabled = false
	done := make(chan struct{})
	go func() { hook(&cfg); close(done) }()
	waitUntil(t, "Concierge cancellation waits for the store", func() bool { return store.DB().Stats().WaitCount > waits })
	select {
	case d := <-timerRequested:
		if d != 20*time.Second {
			t.Fatalf("cancellation notice deadline = %v, want 20s", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("control: cancellation notice deadline was not armed")
	}
	select {
	case <-done:
		t.Fatal("voice-off returned before the cancellation deadline")
	default:
	}
	first.mu.Lock()
	closedBeforeDeadline := first.closed
	first.mu.Unlock()
	if closedBeforeDeadline {
		t.Fatal("Envoy closed before the cancellation deadline")
	}
	deadline <- time.Now()
	select {
	case <-done:
	case <-time.After(shutdownWait):
		t.Fatal("voice-off hook remained blocked past the shutdown deadline")
	}
	first.mu.Lock()
	closed := first.closed
	first.mu.Unlock()
	if !closed {
		t.Fatal("Envoy stayed registered while Concierge cancellation was blocked")
	}
	cfg.Voice.Enabled = true
	hook(&cfg)
	select {
	case second := <-opened:
		if second == first {
			t.Fatal("turn-on reused the stopped Envoy session")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("turn-on did not open a new Envoy session")
	}
	releaseStore()
	waitUntil(t, "working question cancelled", func() bool {
		task, err := store.VoiceTask("q1")
		return err == nil && task.State == storage.VoiceTaskCancelled
	})
}

type noticeEnvoySession struct {
	fakeEnvoySession
	notices chan envoy.SendRequest
	entered chan struct{}
	release <-chan struct{}
}

func (s *noticeEnvoySession) ID() string { return "unit-session" }

func (s *noticeEnvoySession) Lookup(_ context.Context, id string) (envoy.SessionInfo, error) {
	return envoy.SessionInfo{SessionID: id, State: envoy.StateLive}, nil
}

func (s *noticeEnvoySession) Send(ctx context.Context, request *envoy.SendRequest) (envoy.SendResult, error) {
	if s.entered != nil {
		close(s.entered)
		select {
		case <-s.release:
		case <-ctx.Done():
			return envoy.SendResult{}, ctx.Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return envoy.SendResult{}, context.Canceled
	}
	s.notices <- *request
	return envoy.SendResult{EventID: "notice", RecipientState: envoy.StateLive}, nil
}

func TestVoiceOffNotifiesHolderBeforeEnvoyClosesWhenStoreIsFree(t *testing.T) {
	store := conciergeStore(t)
	if err := store.CreateSession("meeting", time.Now()); err != nil {
		t.Fatal(err)
	}
	cfg := geminiKeyConfig(strings.Repeat("k", 8))
	lazy := newLazyConcierge(func() (*concierge.Concierge, func(context.Context), error) {
		return startConcierge(t.Context(), &cfg, store, discardLogger, nil, nil)
	}, nil, discardLogger)
	c, err := lazy.start()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateVoiceTask(&storage.VoiceTask{ID: "q1", SessionID: "meeting", AskedAt: time.Now(), Holder: "session:agent-7"}); err != nil {
		t.Fatal(err)
	}
	session := &noticeEnvoySession{notices: make(chan envoy.SendRequest, 1)}
	c.SetAgents(session)
	original := openEnvoySession
	t.Cleanup(func() { openEnvoySession = original })
	openEnvoySession = func(context.Context, *envoy.Listener, *envoy.SessionConfig) (envoySession, error) {
		return session, nil
	}
	life := &envoyLifetime{ctx: t.Context(), url: "http://127.0.0.1:1", store: conciergeStore(t), logger: discardLogger}
	t.Cleanup(func() { lazy.Stop(context.Background()); life.Stop(context.Background()) })
	life.followEnabled(true)
	waitUntil(t, "Envoy session installed", func() bool { return life.current() == session })
	var link voiceLink
	followVoiceEnabled(&link, lazy, life)(&cfg)
	select {
	case notice := <-session.notices:
		if notice.Target != "agent-7" || notice.Reply != envoy.ReplyNone || !strings.Contains(notice.Message, "voice was turned off") {
			t.Fatalf("wrong cancellation notice: %+v", notice)
		}
	default:
		t.Fatal("control: holder did not receive its cancellation notice while Envoy was open")
	}
}

func TestVoiceOffWaitsForSlowCancellationNoticeBeforeClosingEnvoy(t *testing.T) {
	store := conciergeStore(t)
	if err := store.CreateSession("meeting", time.Now()); err != nil {
		t.Fatal(err)
	}
	cfg := geminiKeyConfig(strings.Repeat("k", 8))
	lazy := newLazyConcierge(func() (*concierge.Concierge, func(context.Context), error) {
		return startConcierge(t.Context(), &cfg, store, discardLogger, nil, nil)
	}, nil, discardLogger)
	c, err := lazy.start()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateVoiceTask(&storage.VoiceTask{ID: "q1", SessionID: "meeting", AskedAt: time.Now(), Holder: "session:agent-7"}); err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	session := &noticeEnvoySession{notices: make(chan envoy.SendRequest, 1), entered: make(chan struct{}), release: release}
	c.SetAgents(session)
	original := openEnvoySession
	t.Cleanup(func() { openEnvoySession = original })
	openEnvoySession = func(context.Context, *envoy.Listener, *envoy.SessionConfig) (envoySession, error) {
		return session, nil
	}
	life := &envoyLifetime{ctx: t.Context(), url: "http://127.0.0.1:1", store: conciergeStore(t), logger: discardLogger}
	t.Cleanup(func() { unblock(); lazy.Stop(context.Background()); life.Stop(context.Background()) })
	life.followEnabled(true)
	waitUntil(t, "Envoy session installed", func() bool { return life.current() == session })
	var link voiceLink
	done := make(chan struct{})
	go func() { followVoiceEnabled(&link, lazy, life)(&cfg); close(done) }()
	select {
	case <-session.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("control: cancellation notice did not start")
	}
	select {
	case <-done:
		t.Fatal("Envoy closed before the slow notice completed")
	case <-time.After(250 * time.Millisecond):
	}
	unblock()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Envoy did not close after the notice completed")
	}
	select {
	case notice := <-session.notices:
		if notice.Target != "agent-7" {
			t.Fatalf("notice sent to %q", notice.Target)
		}
	default:
		t.Fatal("slow cancellation notice was not delivered while Envoy was open")
	}
}
