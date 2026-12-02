package gptlive

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

func openLifecycleSession(t *testing.T, output *audio.Output, dial func(context.Context, string, string) (net.Conn, error)) (*session, *gptlivetest.Conn) {
	t.Helper()
	server := gptlivetest.NewServer(t)
	v, err := New(Config{URL: server.URL(), BackendModel: "backend", Token: func(context.Context) (string, error) { return "access-token", nil }})
	if err != nil {
		t.Fatal(err)
	}
	if dial != nil {
		v.dialer.NetDialContext = dial
	}
	opened := make(chan voice.Conversation, 1)
	go func() {
		conversation, openErr := v.Open(context.Background(), &voice.Start{Out: output, Functions: []tools.Function{{Name: "read", Parameters: []byte(`{"type":"object"}`)}}})
		if openErr != nil {
			t.Error(openErr)
		}
		opened <- conversation
	}()
	conn := server.Connection(t)
	conn.Start(t)
	select {
	case conversation := <-opened:
		if conversation == nil {
			t.Fatal("Open returned nil")
		}
		s := conversation.(*session)
		t.Cleanup(func() { _ = s.Close() })
		return s, conn
	case <-time.After(time.Second):
		t.Fatal("Open did not finish")
		return nil, nil
	}
}

func lifecycleEvent(t *testing.T, s *session, kind voice.TalkEventKind) voice.TalkEvent {
	t.Helper()
	deadline := time.After(time.Second)
	for {
		select {
		case event, ok := <-s.Events():
			if !ok {
				t.Fatalf("Events closed before %d", kind)
			}
			if event.Kind == kind {
				return event
			}
		case <-deadline:
			t.Fatalf("no lifecycle event %d", kind)
			return voice.TalkEvent{}
		}
	}
}

func TestFailedContinuationAfterAnAcceptedAnswerEndsPending(t *testing.T) {
	output := audio.NewOutput(audio.OutputConfig{})
	t.Cleanup(func() { _ = output.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var armed atomic.Bool
	s, conn := openLifecycleSession(t, output, func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return &cancelAfterWrite{Conn: conn, armed: &armed, cancel: cancel}, nil
	})
	conn.DelegationCreated("delegation", "response")
	conn.FunctionCall("delegation", "call", "read", []byte(`{}`))
	lifecycleEvent(t, s, voice.Call)
	conn.ResponseCompleted("delegation")
	conn.InputTranscript("terminal barrier")
	lifecycleEvent(t, s, voice.Heard)
	armed.Store(true)
	if err := s.Answer(ctx, "call", tools.Result{Output: "accepted result"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Answer = %v, want context cancellation after the output write", err)
	}
	conn.Expect(t, gptlivetest.ResponseItemCreate)
	lifecycleEvent(t, s, voice.Closed)
	if got := s.Pending(); got != 0 {
		t.Fatalf("Pending after failed continuation = %d, want 0", got)
	}
	select {
	case <-conn.Done():
	case <-time.After(time.Second):
		t.Fatal("failed continuation left its socket open")
	}
}

type cancelAfterWrite struct {
	net.Conn
	armed  *atomic.Bool
	cancel context.CancelFunc
}

func (c *cancelAfterWrite) Write(data []byte) (int, error) {
	n, err := c.Conn.Write(data)
	if c.armed.CompareAndSwap(true, false) {
		c.cancel()
	}
	return n, err
}

func TestReopenedSessionRejectsAnEarlierSpeechCallback(t *testing.T) {
	output := audio.NewOutput(audio.OutputConfig{})
	t.Cleanup(func() { _ = output.Close() })
	old, _ := openLifecycleSession(t, output, nil)
	old.HoldAudio(true)
	old.outputAudio(encodePCM([]int16{1000, 1000}))
	old.mu.Lock()
	oldID := old.heldSpeech
	old.mu.Unlock()
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	next, _ := openLifecycleSession(t, output, nil)
	next.HoldAudio(true)
	next.outputAudio(encodePCM([]int16{2000, 2000}))
	next.mu.Lock()
	nextID := next.heldSpeech
	// No hardware worker runs: install the held speech as the active speech
	// so delayed callbacks can be delivered deterministically.
	next.current = &speech{id: nextID, savedIndex: -1, done: make(chan struct{})}
	next.mu.Unlock()
	if oldID == nextID {
		t.Errorf("reopened speech reused owner %d", oldID)
	}
	// Output chooses listeners when delivering its queue, not when queuing it.
	// Replay both old callbacks after the new listener and speech are installed.
	next.onSpeech(audio.SpeechEvent{Owner: oldID, Started: true, At: time.Now()})
	next.onSpeech(audio.SpeechEvent{Owner: oldID, At: time.Now()})
	next.mu.Lock()
	active := next.current
	next.mu.Unlock()
	if active == nil || active.id != nextID {
		t.Fatal("old callback stopped the replacement speech")
	}
	next.emit(&voice.TalkEvent{Kind: voice.Heard, Text: "callback barrier"})
	select {
	case event := <-next.Events():
		if event.Kind != voice.Heard || event.Text != "callback barrier" {
			t.Fatalf("old callback emitted an event on the replacement: %+v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("callback event barrier was not delivered")
	}
	// The replacement's own owner remains accepted.
	next.onSpeech(audio.SpeechEvent{Owner: nextID, Started: true, At: time.Now()})
	if event := lifecycleEvent(t, next, voice.SpeechStarted); event.Speech != nextID {
		t.Fatalf("own speech = %d, want %d", event.Speech, nextID)
	}
}

func TestClosedStateIgnoresAlreadyDispatchedServerEvents(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*session)
	}{
		{"delegation", func(s *session) {
			event := &serverEvent{}
			event.Delegation.ID, event.Delegation.Target, event.Delegation.ResponseID = "late", "responses", "response"
			s.delegationCreated(event)
		}},
		{"response created", func(s *session) { s.responseCreated("late", "response") }},
		{"function call", func(s *session) { s.functionCall("late", &responseItem{CallID: "call", Name: "read"}) }},
		{"response completed", func(s *session) { s.responseTerminal("late", false, "") }},
		{"response failed", func(s *session) { s.responseTerminal("late", true, "failure") }},
		{"invalid envelope", func(s *session) { s.responseEvent(&serverEvent{Event: []byte("{")}) }},
		{"heard", func(s *session) { s.heard("late room text") }},
		{"said", func(s *session) { s.said("late answer") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
				return nil, 0, errors.New("no audio expected after closure")
			}})
			t.Cleanup(func() { _ = output.Close() })
			s, _ := openLifecycleSession(t, output, nil)
			// Reproduce the teardown state after it cleared the maps but before
			// cancellation reaches a handler that already passed handle's check.
			s.mu.Lock()
			s.closed = true
			clear(s.delegations)
			clear(s.responses)
			clear(s.calls)
			s.mu.Unlock()
			t.Cleanup(func() {
				s.mu.Lock()
				s.closed = false
				s.mu.Unlock()
			})
			tc.run(s)
			s.mu.Lock()
			changed := len(s.delegations) != 0 || len(s.responses) != 0 || len(s.calls) != 0 || s.heardText.Len() != 0 || s.heldText.Len() != 0 || len(s.pendingSaid) != 0
			s.mu.Unlock()
			if changed {
				t.Error("post-close event changed conversation state")
			}
			s.emit(&voice.TalkEvent{Kind: voice.Heard, Text: "event barrier"})
			select {
			case event := <-s.Events():
				if event.Kind != voice.Heard || event.Text != "event barrier" {
					t.Fatalf("post-close event was not ignored: %+v", event)
				}
			case <-time.After(time.Second):
				t.Fatal("event barrier was not delivered")
			}
		})
	}
}
