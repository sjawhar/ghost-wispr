package main

import (
	"context"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

type deliveringSide struct {
	sideCalls
	messages chan string
}

func (s *deliveringSide) Deliver(_ context.Context, message *envoy.Message) error {
	s.messages <- message.EventID
	return nil
}

// TestEnvoyMessageReachesTheExchangeLoop fails if a message to the unit's
// Envoy session, as main delivers it (voiceLink.Deliver), does not reach the
// exchange loop, a join message of the old skill included: it is a message
// like any other now.
func TestEnvoyMessageReachesTheExchangeLoop(t *testing.T) {
	loop := &deliveringSide{messages: make(chan string, 2)}
	var link voiceLink
	if err := link.Deliver(t.Context(), &envoy.Message{EventID: "before"}); err == nil {
		t.Fatal("control: a link with no voice took the message")
	}
	link.set(loop)
	for _, m := range []*envoy.Message{{EventID: "event-1", Text: "The tap is merged."}, {EventID: "event-2", Text: "ghost-wispr join\nissue: ABC-12"}} {
		if err := link.Deliver(t.Context(), m); err != nil {
			t.Fatal(err)
		}
		select {
		case id := <-loop.messages:
			if id != m.EventID {
				t.Fatalf("received event %q, want %s", id, m.EventID)
			}
		default:
			t.Fatalf("the exchange loop did not receive %s", m.EventID)
		}
	}
}

func TestTurningTheVoiceOffClosesItWithinTheDeadline(t *testing.T) {
	opened := make(chan *fakeEnvoySession, 2)
	original := openEnvoySession
	t.Cleanup(func() { openEnvoySession = original })
	openEnvoySession = func(context.Context, *envoy.Listener, *envoy.SessionConfig) (envoySession, error) {
		session := &fakeEnvoySession{}
		opened <- session
		return session, nil
	}
	lifetime := &envoyLifetime{ctx: t.Context(), url: "http://127.0.0.1:1", store: voiceStore(t), logger: discardLogger}
	t.Cleanup(func() { lifetime.Stop(context.Background()) })
	lifetime.followEnabled(true)
	var first *fakeEnvoySession
	select {
	case first = <-opened:
	case <-time.After(2 * time.Second):
		t.Fatal("the first Envoy session did not open")
	}
	done := make(chan struct{})
	go func() { lifetime.followEnabled(false); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("turning the voice off did not close the session")
	}
	first.mu.Lock()
	closed := first.closed
	first.mu.Unlock()
	if !closed {
		t.Fatal("the first session is still open")
	}
	lifetime.followEnabled(true)
	select {
	case second := <-opened:
		if first == second {
			t.Fatal("turning the voice back on reused the closed session")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("turning the voice back on did not open a new session")
	}
}

type heldEnvoyClose struct {
	fakeEnvoySession
	entered chan struct{}
	release chan struct{}
}

func (s *heldEnvoyClose) Close(ctx context.Context) error {
	close(s.entered)
	select {
	case <-s.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestShutdownWaitsForEnvoyTurnOffWithinItsDeadline(t *testing.T) {
	for _, held := range []bool{false, true} {
		name := "close finishes before shutdown"
		if held {
			name = "close remains blocked past shutdown deadline"
		}
		t.Run(name, func(t *testing.T) {
			session := &heldEnvoyClose{entered: make(chan struct{}), release: make(chan struct{})}
			original := openEnvoySession
			t.Cleanup(func() { openEnvoySession = original })
			openEnvoySession = func(context.Context, *envoy.Listener, *envoy.SessionConfig) (envoySession, error) {
				return session, nil
			}
			lifetime := &envoyLifetime{ctx: t.Context(), url: "http://127.0.0.1:1", store: voiceStore(t), logger: discardLogger}
			lifetime.followEnabled(true)
			waitUntil(t, "Envoy session installed", func() bool { return lifetime.current() == session })
			offDone := make(chan struct{})
			go func() { lifetime.followEnabled(false); close(offDone) }()
			<-session.entered
			if !held {
				close(session.release)
				<-offDone
			}
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			done := make(chan struct{})
			go func() { lifetime.Stop(ctx); close(done) }()
			if held {
				select {
				case <-done:
					t.Fatal("shutdown returned before its deadline while turn-off was still closing")
				case <-time.After(20 * time.Millisecond):
				}
			}
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("shutdown waited past its deadline for Envoy turn-off")
			}
			if held {
				close(session.release)
				<-offDone
			}
		})
	}
}

func TestEnvoyTurnOffHeldInStoreDoesNotBlockShutdown(t *testing.T) {
	for _, held := range []bool{false, true} {
		name := "control: store is available"
		if held {
			name = "state load waits for the store"
		}
		t.Run(name, func(t *testing.T) {
			store := voiceStore(t)
			if store.DB().Stats().MaxOpenConnections != 1 {
				t.Fatal("control: expected the store's single connection")
			}
			var release func()
			if held {
				conn, err := store.DB().Conn(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				release = func() { _ = conn.Close() }
			} else {
				release = func() {}
			}
			defer release()
			original := openEnvoySession
			t.Cleanup(func() { openEnvoySession = original })
			opened := make(chan struct{}, 1)
			openEnvoySession = func(ctx context.Context, _ *envoy.Listener, _ *envoy.SessionConfig) (envoySession, error) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				opened <- struct{}{}
				return &fakeEnvoySession{}, nil
			}
			waitCount := store.DB().Stats().WaitCount
			lifetime := &envoyLifetime{ctx: t.Context(), url: "http://127.0.0.1:1", store: store, logger: discardLogger}
			lifetime.followEnabled(true)
			if held {
				waitUntil(t, "Envoy state load waiting for the store", func() bool {
					return store.DB().Stats().WaitCount > waitCount
				})
			} else {
				select {
				case <-opened:
				case <-time.After(2 * time.Second):
					t.Fatal("control: Envoy did not open with the store available")
				}
			}
			offDone := make(chan struct{})
			go func() { lifetime.followEnabled(false); close(offDone) }()
			if held {
				waitUntil(t, "turn-off detaches the Envoy session", func() bool {
					lifetime.mu.Lock()
					defer lifetime.mu.Unlock()
					return !lifetime.enabled && lifetime.run == nil
				})
			} else {
				<-offDone
			}
			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			defer cancel()
			done := make(chan struct{})
			go func() { lifetime.Stop(ctx); close(done) }()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("shutdown waited past its deadline for Envoy state")
			}
			release()
			select {
			case <-offDone:
			case <-time.After(2 * time.Second):
				t.Fatal("turn-off did not finish after the store was released")
			}
		})
	}
}
