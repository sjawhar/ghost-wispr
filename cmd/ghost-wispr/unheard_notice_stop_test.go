package main

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/fakeclock"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// orderedSession is the unit's Envoy session as the stop meets it: it logs
// each send and its close in the order they came, and fails every send when
// fail is set.
type orderedSession struct {
	fail   error
	mu     sync.Mutex
	events []string
}

func (*orderedSession) ID() string { return "pi" }

func (*orderedSession) Lookup(context.Context, string) (envoy.SessionInfo, error) {
	return envoy.SessionInfo{State: envoy.StateLive}, nil
}

func (s *orderedSession) Send(_ context.Context, r *envoy.SendRequest) (envoy.SendResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, "send to "+r.Target)
	if s.fail != nil {
		return envoy.SendResult{}, s.fail
	}
	return envoy.SendResult{EventID: "event-pi", RecipientState: envoy.StateLive}, nil
}

func (*orderedSession) Publish(context.Context, *envoy.PublishRequest) (envoy.PublishResult, error) {
	return envoy.PublishResult{}, nil
}

func (s *orderedSession) Close(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, "close")
	return nil
}

// log is what the session saw, in order.
func (s *orderedSession) log() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.events)
}

// openingLifetime is the unit's Envoy session lifetime over a fake open
// that gives pi; the test's end stops it.
func openingLifetime(t *testing.T, pi envoySession) *envoyLifetime {
	t.Helper()
	lifetime := &envoyLifetime{ctx: t.Context(), url: "http://127.0.0.1:1", store: voiceStore(t), logger: discardLogger,
		opener: envoyOpener{open: func(context.Context, *envoy.Listener, *envoy.SessionConfig) (envoySession, error) {
			return pi, nil
		}}}
	t.Cleanup(func() { lifetime.Stop(context.Background()) })
	return lifetime
}

// TestAShutdownSendsTheEndsNoticeBeforeEnvoyCloses fails if the notice of the
// meeting the shutdown ends has not gone out when the unit's Envoy session
// closes. The stop closes the voice first, then ends the meeting, whose hook
// runs as work it waits for, stops that work, and only then closes the Envoy
// session (shutdownSteps).
func TestAShutdownSendsTheEndsNoticeBeforeEnvoyCloses(t *testing.T) {
	runParallel(t)
	store := voiceStore(t)
	queue := &readCountingQueue{SQLiteStore: store}
	manager := session.NewManager(store, nil, nil, nil, session.NewDetector(time.Hour), 0)
	pi := &orderedSession{}
	lifetime := openingLifetime(t, pi)
	notices := startUnheardNotices(queue, &unitAgents{lifetime: lifetime}, nil, lifetime, manager, nil)
	loop := voice.NewLoop(&voice.LoopConfig{Recorder: store, Unheard: notices})
	manager.SetSessionEndedHook(loop.SessionEnded)
	lifetime.followEnabled(true)
	// The open's round has read the queue once the outbox is open.
	waitUntil(t, "the open's round to read the queue", func() bool { return queue.reads.Load() >= 1 })
	id, err := manager.ManualStartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, inserted, err := store.AddVoiceItem(storage.VoiceItem{
		SessionID: id, Kind: "reply", At: time.Now().UTC(), Text: "The bridge is ready.",
		EventID: "event-1", Target: "worker", Held: true,
	}); err != nil || !inserted {
		t.Fatalf("hold the worker's message: inserted %v, %v", inserted, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	loop.Close()
	if err := manager.ForceEndSession(ctx); err != nil {
		t.Fatal(err)
	}
	if err := manager.StopBackground(ctx); err != nil {
		t.Fatal(err)
	}
	lifetime.Stop(ctx)
	if got := pi.log(); !slices.Equal(got, []string{"send to worker", "close"}) {
		t.Fatalf("the stop did %q, want the worker's notice sent and then the session closed", got)
	}
}

// TestNoNoticeRetryRunsAfterTheStopsWorkHasStopped fails if the unit's
// notice retries run outside the work the stop waits for: the stop would not
// wait for one in flight, and one that fires after the stop has stopped that
// work would read and write the store while it closes (backgroundWork).
func TestNoNoticeRetryRunsAfterTheStopsWorkHasStopped(t *testing.T) {
	runParallel(t)
	store := voiceStore(t)
	queueUnheardNotice(t, store, "meeting", "worker", "event-1")
	queue := &readCountingQueue{SQLiteStore: store}
	manager := session.NewManager(store, nil, nil, nil, session.NewDetector(time.Hour), 0)
	clock := fakeclock.New(t, time.Now().UTC())
	pi := &orderedSession{fail: errors.New("the listener did not answer")}
	lifetime := openingLifetime(t, pi)
	startUnheardNotices(queue, &unitAgents{lifetime: lifetime}, nil, lifetime, manager, clock)
	lifetime.followEnabled(true)
	waitUntil(t, "the open's send", func() bool { return len(pi.log()) == 1 })
	// The open's round is work the stop waits for, so it has ended once the
	// stop of that work returns.
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	if err := manager.StopBackground(ctx); err != nil {
		t.Fatal(err)
	}
	if owed, err := store.PendingUnheardNotices(); err != nil || len(owed) != 1 {
		t.Fatalf("control: the open's failed send left %v, %v owed; want the notice kept", owed, err)
	}
	reads, sends := queue.reads.Load(), len(pi.log())
	clock.Advance(time.Hour)
	if queue.reads.Load() != reads || len(pi.log()) != sends {
		t.Fatalf("after the stop's work stopped, retries read the queue %d more times and sent %d more, want none", queue.reads.Load()-reads, len(pi.log())-sends)
	}
}
