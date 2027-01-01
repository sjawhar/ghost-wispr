package main

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// envoyLifetime owns the unit's Envoy session: open while voice.enabled is
// on, closed when it is turned off and at shutdown.
type envoyLifetime struct {
	ctx     context.Context
	url     string
	store   envoy.AppState
	logger  *slog.Logger
	deliver func(context.Context, *envoy.Message) error
	// opener opens the session; its zero value opens it on Envoy.
	opener envoyOpener
	// openedHooks run each time the unit's Envoy session opens, once the
	// session can be reached (current). No hook may block. Every hook is
	// added before the lifetime first follows voice.enabled
	// (startJoinedAgents, then followVoiceEnabled in main), so the runs only
	// read the list.
	openedHooks []func()

	// State operations serialize across runs, without holding mu while a store
	// operation is blocked. A canceled run cannot write after a newer run.
	stateMu sync.Mutex

	mu  sync.Mutex
	run *envoyRun
	// id is the unit's own Envoy session id as the last run loaded it,
	// before that run opened the session (sessionID).
	id       string
	enabled  bool
	closed   bool
	stopping sync.WaitGroup
}

type envoyRun struct {
	cancel  context.CancelFunc
	ready   chan func(context.Context)
	session envoySession // guarded by envoyLifetime.mu
}

// whenOpened adds a hook that the open of each later run runs. It is called
// before the lifetime first follows voice.enabled.
func (l *envoyLifetime) whenOpened(hook func()) {
	l.openedHooks = append(l.openedHooks, hook)
}

// runHooks runs the open hooks.
func (l *envoyLifetime) runHooks() {
	for _, hook := range l.openedHooks {
		hook()
	}
}

// sessionID is the unit's own Envoy session id (envoy.SessionConfig's
// SessionID), "" until a run has loaded it. A run loads it before it opens
// the session, so a message that session delivers always finds it set. The
// id is kept in the unit's state across runs and restarts
// (envoy.LoadSessionID), so the one a run left stays the unit's own.
func (l *envoyLifetime) sessionID() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.id
}

type lifetimeState struct {
	lifetime *envoyLifetime
	run      *envoyRun
	ctx      context.Context
}

func (s *lifetimeState) current() error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	s.lifetime.mu.Lock()
	defer s.lifetime.mu.Unlock()
	if s.lifetime.run != s.run || !s.lifetime.enabled || s.lifetime.closed {
		return context.Canceled
	}
	return nil
}

func (s *lifetimeState) GetAppState(key string) (string, bool, error) {
	s.lifetime.stateMu.Lock()
	defer s.lifetime.stateMu.Unlock()
	if err := s.current(); err != nil {
		return "", false, err
	}
	return s.lifetime.store.GetAppState(key)
}

func (s *lifetimeState) SetAppState(key, value string) error {
	s.lifetime.stateMu.Lock()
	defer s.lifetime.stateMu.Unlock()
	if err := s.current(); err != nil {
		return err
	}
	return s.lifetime.store.SetAppState(key, value)
}

// SwapAppState is the store's SwapAppState under the same rule as
// SetAppState, so the voice and the broker token's trade keep one session id
// (envoy.LoadSessionID). A store with no SwapAppState sets the value.
func (s *lifetimeState) SwapAppState(key, old, value string) (string, error) {
	s.lifetime.stateMu.Lock()
	defer s.lifetime.stateMu.Unlock()
	if err := s.current(); err != nil {
		return "", err
	}
	if swapper, ok := s.lifetime.store.(envoy.AppStateSwap); ok {
		return swapper.SwapAppState(key, old, value)
	}
	if err := s.lifetime.store.SetAppState(key, value); err != nil {
		return "", err
	}
	return value, nil
}

func (l *envoyLifetime) followEnabled(on bool) {
	l.mu.Lock()
	if l.closed || l.enabled == on {
		l.mu.Unlock()
		return
	}
	l.enabled = on
	if on {
		ctx, cancel := context.WithCancel(l.ctx)
		run := &envoyRun{cancel: cancel, ready: make(chan func(context.Context), 1)}
		l.run = run
		go l.start(ctx, run)
		l.mu.Unlock()
		return
	}
	run := l.run
	l.run = nil
	if run != nil {
		l.stopping.Add(1)
	}
	l.mu.Unlock()
	if run != nil {
		defer l.stopping.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		l.stopRun(ctx, run)
	}
}

func (l *envoyLifetime) start(ctx context.Context, run *envoyRun) {
	if l.url == "" {
		l.logger.Warn("envoy: no voice.envoy_url; the voice cannot ask an agent")
		run.ready <- nil
		return
	}
	stateStore := &lifetimeState{lifetime: l, run: run, ctx: ctx}
	var state envoy.EnvoyState
	wait := l.opener.firstRetry()
	for {
		var err error
		state, err = envoy.LoadEnvoyState(stateStore)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			run.ready <- nil
			return
		}
		l.logger.Warn("envoy: cannot load session state; trying again", "error", err, "retry_in", wait)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			run.ready <- nil
			return
		case <-timer.C:
		}
		wait = nextEnvoyRetry(wait)
	}
	l.mu.Lock()
	l.id = state.SessionID
	l.mu.Unlock()
	stop, err := startEnvoySession(ctx, l.url, state, l.logger, l.opener, l.deliver, func(session envoySession) {
		l.mu.Lock()
		if l.run != run || !l.enabled || l.closed {
			l.mu.Unlock()
			return
		}
		run.session = session
		l.mu.Unlock()
		l.runHooks()
	})
	if err != nil {
		l.logger.Warn("envoy: cannot start session", "error", err)
	}
	run.ready <- stop
}

func (l *envoyLifetime) stopRun(ctx context.Context, run *envoyRun) {
	run.cancel()
	select {
	case stop := <-run.ready:
		if stop != nil {
			stop(ctx)
		}
		return
	default:
	}
	select {
	case stop := <-run.ready:
		if stop != nil {
			stop(ctx)
		}
	case <-ctx.Done():
		go func() {
			if stop := <-run.ready; stop != nil {
				stop(context.Background())
			}
		}()
	}
}

func (l *envoyLifetime) current() envoySession {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.run == nil {
		return nil
	}
	return l.run.session
}

func (l *envoyLifetime) Stop(ctx context.Context) {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.closed = true
	l.enabled = false
	run := l.run
	l.run = nil
	l.mu.Unlock()
	if run != nil {
		l.stopRun(ctx, run)
	}
	finished := make(chan struct{})
	go func() {
		l.stopping.Wait()
		close(finished)
	}()
	select {
	case <-finished:
	case <-ctx.Done():
	}
}
