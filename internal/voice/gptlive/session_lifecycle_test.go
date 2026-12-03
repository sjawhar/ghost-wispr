package gptlive

import (
	"context"
	"errors"
	"net"
	"sync"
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
		name    string
		run     func(*session)
		changed func(*session) bool
		event   voice.TalkEventKind
	}{
		{"delegation", func(s *session) {
			event := &serverEvent{}
			event.Delegation.ID, event.Delegation.Target, event.Delegation.ResponseID = "late", "responses", "late-response"
			s.delegationCreated(event)
		}, func(s *session) bool { return s.delegations["late"] != nil }, 0},
		{"response created", func(s *session) { s.responseCreated("existing", "next-response") },
			func(s *session) bool { return s.responses["next-response"] != nil }, 0},
		{"function call", func(s *session) { s.functionCall("existing", &responseItem{CallID: "late-call", Name: "read"}) },
			func(s *session) bool { return s.calls["late-call"] != nil }, voice.Call},
		{"response completed", func(s *session) { s.responseTerminal("existing", false, "") },
			func(s *session) bool { return s.responses["response"] != nil && s.responses["response"].terminal }, 0},
		{"response failed", func(s *session) { s.responseTerminal("existing", true, "failure") },
			func(s *session) bool { return s.responses["response"] != nil && s.responses["response"].failed }, voice.Err},
		{"invalid envelope", func(s *session) { s.responseEvent(&serverEvent{Event: []byte("{")}) }, nil, voice.Err},
		{"heard", func(s *session) { s.heard("late room text") },
			func(s *session) bool { return s.heardText.Len() != 0 }, voice.Heard},
		{"said", func(s *session) { s.said("late answer") },
			func(s *session) bool { return len(s.pendingSaid) != 0 || len(s.saved) != 0 }, 0},
		{"output audio", func(s *session) { s.outputAudio(encodePCM([]int16{1000, 1000})) },
			func(s *session) bool { return s.heldSpeech != 0 }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, state := range []string{"active control", "closed full maps", "closed cleared maps", "cancelled full maps"} {
				t.Run(state, func(t *testing.T) {
					output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
						return nil, 0, errors.New("test has no hardware output")
					}})
					t.Cleanup(func() { _ = output.Close() })
					s, _ := openLifecycleSession(t, output, nil)
					// Valid populated state makes each handler's own state change
					// observable, independent of backendError's separate guard.
					s.mu.Lock()
					s.delegations["existing"] = &delegationState{responseID: "response"}
					s.responses["response"] = &responseState{delegationID: "existing", calls: make(map[string]bool)}
					s.holdAudio = tc.name == "output audio"
					switch state {
					case "closed full maps", "closed cleared maps":
						s.closed = true
					case "cancelled full maps":
						s.cancel()
					}
					if state == "closed cleared maps" {
						clear(s.delegations)
						clear(s.responses)
						clear(s.calls)
					}
					s.mu.Unlock()
					t.Cleanup(func() {
						s.mu.Lock()
						s.closed = false
						s.mu.Unlock()
					})
					tc.run(s)
					s.mu.Lock()
					changed := tc.changed != nil && tc.changed(s)
					s.mu.Unlock()
					wantChange := state == "active control" && tc.changed != nil
					if changed != wantChange {
						t.Errorf("handler changed state = %t, want %t", changed, wantChange)
					}
					s.emit(&voice.TalkEvent{Kind: voice.Heard, Text: "event barrier"})
					var events []voice.TalkEvent
					deadline := time.After(time.Second)
				barrier:
					for {
						select {
						case event := <-s.Events():
							if event.Kind == voice.Heard && event.Text == "event barrier" {
								break barrier
							}
							events = append(events, event)
						case <-deadline:
							t.Fatal("event barrier was not delivered")
						}
					}
					wantEvent := state == "active control" && tc.event != 0
					if wantEvent {
						if len(events) != 1 || events[0].Kind != tc.event {
							t.Fatalf("active handler events = %+v, want one kind %d", events, tc.event)
						}
					} else if len(events) != 0 {
						t.Fatalf("ignored handler emitted events: %+v", events)
					}
				})
			}
		})
	}
}

type lifecycleDiscardStream struct{}

func (lifecycleDiscardStream) Write([]int16) error { return nil }
func (lifecycleDiscardStream) Close() error        { return nil }
func (lifecycleDiscardStream) Drop() (int, error)  { return 0, nil }

func TestCloseReportsActiveTextWhosePlaybackNeverStarted(t *testing.T) {
	gate, entered := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	enter := sync.OnceFunc(func() { close(entered) })
	output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		enter()
		<-gate
		return lifecycleDiscardStream{}, 24000, nil
	}})
	t.Cleanup(func() {
		release()
		_ = output.Close()
	})
	s, conn := openLifecycleSession(t, output, nil)
	conn.OutputTranscript("The queued ")
	conn.OutputAudio([]int16{1000, 1000})
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("output open did not reach its gate")
	}
	conn.OutputTranscript("answer.")
	conn.DelegationCreated("barrier", "response")
	conn.FunctionCall("barrier", "barrier-call", "read", []byte(`{}`))
	lifecycleEvent(t, s, voice.Call)
	s.mu.Lock()
	active := s.current
	if active == nil {
		s.mu.Unlock()
		t.Fatal("audio was not queued into a speech")
	}
	active.mu.Lock()
	id, started, queued := active.id, active.started, len(active.texts)
	active.mu.Unlock()
	s.mu.Unlock()
	if started || queued != 2 {
		t.Fatalf("control: speech started=%t, queued text fragments=%d", started, queued)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	release()
	var said []voice.TalkEvent
	closed := false
	deadline := time.After(3 * time.Second)
drained:
	for {
		select {
		case event, ok := <-s.Events():
			if !ok {
				break drained
			}
			switch event.Kind {
			case voice.Said:
				if closed {
					t.Error("Said arrived after Closed")
				}
				said = append(said, event)
			case voice.Closed:
				closed = true
			case voice.SpeechStarted:
				t.Error("unstarted queued speech emitted SpeechStarted during Close")
			case voice.Err:
				t.Errorf("Close emitted an error: %v", event.Err)
			}
		case <-deadline:
			t.Fatal("events did not close after output gate release")
		}
	}
	if !closed || len(said) != 2 || said[0].Text != "The queued " || said[1].Text != "answer." || said[0].Speech != id || said[1].Speech != id {
		t.Fatalf("Closed=%t, queued speech %d Said=%+v; want both fragments under the active owner before Closed", closed, id, said)
	}
	saved := s.Saved()
	if len(saved) != 1 || saved[0].Role != "assistant" || saved[0].Text != "The queued answer." {
		t.Fatalf("Saved = %+v, want the complete queued answer once", saved)
	}
}
