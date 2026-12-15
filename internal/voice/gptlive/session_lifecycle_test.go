package gptlive

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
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
		s.HoldAudio(false)
		t.Cleanup(func() { _ = s.Close() })
		return s, conn
	case <-time.After(time.Second):
		t.Fatal("Open did not finish")
		return nil, nil
	}
}

func lifecycleEvent(t *testing.T, s *session, kind voice.TalkEventKind) voice.TalkEvent {
	t.Helper()
	// A speech ends 2 s after its last loud frame (D1).
	deadline := time.After(5 * time.Second)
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
	output := discardOutput(t)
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
	output := discardOutput(t)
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
	next.speeches[nextID] = next.current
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
		{"said", func(s *session) { s.said(&serverEvent{Delta: "late answer"}) },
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

// discardOutput is an Output whose every stream, the first and each reopened
// after an idle close, discards what it plays: a test Output with no Open
// would reach the default speaker (OpenSpeakerStream).
func discardOutput(t *testing.T) *audio.Output {
	t.Helper()
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return lifecycleDiscardStream{}, SampleRate, nil
	}})
	t.Cleanup(func() { _ = out.Close() })
	return out
}

func TestCloseReportsActiveTextWhosePlaybackNeverStarted(t *testing.T) {
	output, entered, release := gatedLifecycleOutput(t)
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
	said := closeLifecycleAndCollectSaid(t, s, release)
	if len(said) != 2 || said[0].Text != "The queued " || said[1].Text != "answer." || said[0].Speech != id || said[1].Speech != id {
		t.Fatalf("queued speech %d Said=%+v; want both fragments under the active owner before Closed", id, said)
	}
	saved := s.Saved()
	if len(saved) != 1 || saved[0].Role != "assistant" || saved[0].Text != "The queued answer." {
		t.Fatalf("Saved = %+v, want the complete queued answer once", saved)
	}
}

func gatedLifecycleOutput(t *testing.T) (*audio.Output, <-chan struct{}, func()) {
	t.Helper()
	gate, entered := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	enter := sync.OnceFunc(func() { close(entered) })
	output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		enter()
		<-gate
		return lifecycleDiscardStream{}, 24000, nil
	}})
	t.Cleanup(func() { release(); _ = output.Close() })
	return output, entered, release
}

func closeLifecycleAndCollectSaid(t *testing.T, s *session, release func()) []voice.TalkEvent {
	t.Helper()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	release()
	var said []voice.TalkEvent
	closed := false
	deadline := time.After(3 * time.Second)
	for {
		select {
		case event, ok := <-s.Events():
			if !ok {
				if !closed {
					t.Error("events ended without Closed")
				}
				return said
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
				t.Error("speech started during Close")
			case voice.Err:
				t.Errorf("Close emitted an error: %v", event.Err)
			}
		case <-deadline:
			t.Fatal("events did not close after output gate release")
			return nil
		}
	}
}

func lifecycleCallWithoutSaid(t *testing.T, s *session, conn *gptlivetest.Conn, callID string) {
	t.Helper()
	conn.FunctionCall("barrier", callID, "read", []byte(`{}`))
	deadline := time.After(time.Second)
	for {
		select {
		case event := <-s.Events():
			if event.Kind == voice.Said || event.Kind == voice.SpeechStarted {
				t.Fatalf("unstarted carrier reported speech before its audio: %+v", event)
			}
			if event.Kind == voice.Call && event.Call.ID == callID {
				return
			}
		case <-deadline:
			t.Fatal("carrier barrier was not delivered")
		}
	}
}

func requireTwoLifecycleTurns(t *testing.T, s *session, second string) {
	t.Helper()
	saved := s.Saved()
	if len(saved) != 2 || saved[0].Role != "assistant" || saved[0].Text != "Let me look." || saved[1].Role != "assistant" || saved[1].Text != second {
		t.Fatalf("Saved = %+v, want acknowledgement then answer %q", saved, second)
	}
}

func TestBoundedUnstartedSpeechQueuesUntilCarrierAudioOrHold(t *testing.T) {
	for _, mode := range []string{"audio", "hold"} {
		t.Run(mode, func(t *testing.T) {
			output, entered, release := gatedLifecycleOutput(t)
			s, conn := openLifecycleSession(t, output, nil)
			conn.DelegationCreated("work", "response")
			conn.OutputTranscript("Let me look.")
			conn.OutputAudio([]int16{1000, 1000})
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("output did not reach its gate")
			}
			conn.ResponseCompleted("work")
			conn.OutputTranscript("The answer ")
			conn.DelegationCreated("barrier", "barrier-response")
			lifecycleCallWithoutSaid(t, s, conn, "prefix-barrier")
			s.mu.Lock()
			active := s.current
			active.mu.Lock()
			id, started, queued, pending := active.id, active.started, len(active.texts), len(s.pendingSaid)
			active.mu.Unlock()
			s.mu.Unlock()
			if started || queued != 1 || pending != 1 {
				t.Fatalf("bounded carrier started=%t queued=%d pending=%d, want false/1/1", started, queued, pending)
			}
			requireTwoLifecycleTurns(t, s, "The answer ")
			var answer uint64
			if mode == "audio" {
				conn.OutputAudio([]int16{2000, 2000})
				lifecycleCallWithoutSaid(t, s, conn, "audio-barrier")
				s.mu.Lock()
				active.mu.Lock()
				started, queued, pending = active.started, len(active.texts), len(s.pendingSaid)
				active.mu.Unlock()
				s.mu.Unlock()
				if started || queued != 2 || pending != 0 {
					t.Fatalf("carrying audio started=%t queued=%d pending=%d, want false/2/0", started, queued, pending)
				}
				release()
				if event := lifecycleEvent(t, s, voice.SpeechStarted); event.Speech != id {
					t.Fatalf("carrying speech = %d, want %d", event.Speech, id)
				}
				ack, prefix := lifecycleEvent(t, s, voice.Said), lifecycleEvent(t, s, voice.Said)
				if ack.Text != "Let me look." || prefix.Text != "The answer " || ack.Speech != id || prefix.Speech != id {
					t.Fatalf("carrier Said = %+v / %+v, want owner %d", ack, prefix, id)
				}
				answer = id
			} else {
				s.HoldAudio(true)
				ack, prefix := lifecycleEvent(t, s, voice.Said), lifecycleEvent(t, s, voice.Said)
				if ack.Text != "Let me look." || ack.Speech != id || ack.At.IsZero() || prefix.Text != "The answer " || prefix.Speech == 0 || prefix.Speech == id || prefix.At.IsZero() {
					t.Fatalf("held Said = %+v / %+v, want old owner %d then a fresh owner", ack, prefix, id)
				}
				answer = prefix.Speech
			}
			conn.OutputTranscript("is ready.")
			if suffix := lifecycleEvent(t, s, voice.Said); suffix.Speech != answer || suffix.Text != "is ready." {
				t.Fatalf("suffix = %+v, want owner %d", suffix, answer)
			}
			requireTwoLifecycleTurns(t, s, "The answer is ready.")
			if extra := closeLifecycleAndCollectSaid(t, s, release); len(extra) != 0 {
				t.Fatalf("speech reported again at Close: %+v", extra)
			}
			requireTwoLifecycleTurns(t, s, "The answer is ready.")
		})
	}
}

func TestActHoldOmitsUnstartedBoundedSpeech(t *testing.T) {
	output, entered, release := gatedLifecycleOutput(t)
	s, conn := openLifecycleSession(t, output, nil)
	defer release()
	conn.DelegationCreated("work", "response")
	conn.OutputTranscript("Unplayed acknowledgement.")
	conn.OutputAudio([]int16{1000, 1000})
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("output did not reach its gate")
	}
	conn.ResponseCompleted("work")
	conn.OutputTranscript("Unplayed answer.")
	conn.DelegationCreated("barrier", "barrier-response")
	lifecycleCallWithoutSaid(t, s, conn, "before-hold")
	s.HoldAudioMode(true, true)
	lifecycleCallWithoutSaid(t, s, conn, "after-hold")
	for _, turn := range s.Saved() {
		if strings.Contains(turn.Text, "Unplayed") {
			t.Fatalf("unplayed text entered saved history: %+v", turn)
		}
	}
}

type secondVoiceFrameGate struct {
	mu      sync.Mutex
	writes  int
	entered chan struct{}
	release chan struct{}
}

func (g *secondVoiceFrameGate) Write(samples []int16) error {
	if !slices.ContainsFunc(samples, func(sample int16) bool { return sample != 0 }) {
		return nil
	}
	g.mu.Lock()
	g.writes++
	block := g.writes == 2
	if block {
		close(g.entered)
	}
	g.mu.Unlock()
	if block {
		<-g.release
	}
	return nil
}

func (*secondVoiceFrameGate) Close() error       { return nil }
func (*secondVoiceFrameGate) Drop() (int, error) { return 0, nil }

func TestActHoldMarksInterruptedSpeechUncertainAndForgetsItsHistory(t *testing.T) {
	gate := &secondVoiceFrameGate{entered: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(gate.release) })
	output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return gate, 24000, nil
	}})
	t.Cleanup(func() { release(); _ = output.Close() })
	s, conn := openLifecycleSession(t, output, nil)
	samples := make([]int16, 24000)
	for i := range samples {
		samples[i] = 1000
	}
	conn.OutputTranscript("A sentence that will be interrupted.")
	conn.OutputAudio(samples)
	started := lifecycleEvent(t, s, voice.SpeechStarted)
	said := lifecycleEvent(t, s, voice.Said)
	select {
	case <-gate.entered:
	case <-time.After(time.Second):
		t.Fatal("the second played frame did not reach the gate")
	}
	done := make(chan struct{})
	go func() {
		s.HoldAudioMode(true, true)
		close(done)
	}()
	uncertain := lifecycleEvent(t, s, voice.SpeechUncertain)
	if uncertain.Speech != started.Speech || said.Speech != started.Speech {
		t.Fatalf("interrupted owner started=%+v said=%+v uncertain=%+v", started, said, uncertain)
	}
	release()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("act hold did not complete")
	}
	for _, turn := range s.Saved() {
		if strings.Contains(turn.Text, "interrupted") {
			t.Fatalf("interrupted text entered saved history: %+v", turn)
		}
	}
}

func TestUnstartedSpeechRetainsAttributionOnPlaybackFailure(t *testing.T) {
	for _, samples := range []int{2, SampleRate * 3} {
		for _, uncertain := range []bool{false, true} {
			t.Run(fmt.Sprintf("samples=%d/uncertain=%t", samples, uncertain), func(t *testing.T) {
				entered, gate := make(chan struct{}), make(chan struct{})
				release := sync.OnceFunc(func() { close(gate) })
				output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
					close(entered)
					<-gate
					return nil, 0, errors.New("test speaker unavailable")
				}})
				t.Cleanup(func() { release(); _ = output.Close() })
				s, conn := openLifecycleSession(t, output, nil)
				if uncertain {
					s.HoldAudioMode(true, true)
					s.HoldAudioMode(false, false)
				}
				conn.OutputTranscript("Queued text.")
				pcm := make([]int16, samples)
				pcm[0] = 1000
				conn.OutputAudio(pcm)
				select {
				case <-entered:
				case <-time.After(time.Second):
					t.Fatal("playback did not reach its failure gate")
				}
				conn.DelegationCreated("barrier", "barrier-response")
				lifecycleCallWithoutSaid(t, s, conn, "pre-failure")
				release()
				said := lifecycleEvent(t, s, voice.Said)
				if said.Speech == 0 || said.Text != "Queued text." || said.Uncertain != uncertain {
					t.Fatalf("playback failure said = %+v; want uncertain=%t", said, uncertain)
				}
				terminal := lifecycleTerminalWithoutDuplicateSaid(t, s, voice.Err)
				if terminal.Err == nil || terminal.Err.Error() != "gptlive: backend audio_output_failed" {
					t.Fatalf("failure terminal = %+v", terminal)
				}
			})
		}
	}
}

func TestUnstartedSpeechRetainsAttributionOnClose(t *testing.T) {
	for _, uncertain := range []bool{false, true} {
		t.Run(fmt.Sprintf("uncertain=%t", uncertain), func(t *testing.T) {
			output, entered, release := gatedLifecycleOutput(t)
			s, conn := openLifecycleSession(t, output, nil)
			if uncertain {
				s.HoldAudioMode(true, true)
				s.HoldAudioMode(false, false)
			}
			conn.OutputTranscript("Queued text.")
			conn.OutputAudio([]int16{1000, 1000})
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("playback did not reach its gate")
			}
			conn.DelegationCreated("barrier", "barrier-response")
			lifecycleCallWithoutSaid(t, s, conn, "pre-close")
			conn.SessionClosed()
			said := lifecycleEvent(t, s, voice.Said)
			if said.Speech == 0 || said.Text != "Queued text." || said.Uncertain != uncertain {
				t.Fatalf("close said = %+v; want uncertain=%t", said, uncertain)
			}
			release()
			lifecycleTerminalWithoutDuplicateSaid(t, s, voice.Closed)
		})
	}
}

func lifecycleTerminalWithoutDuplicateSaid(t *testing.T, s *session, kind voice.TalkEventKind) voice.TalkEvent {
	t.Helper()
	deadline := time.After(time.Second)
	for {
		select {
		case event, ok := <-s.Events():
			if !ok {
				t.Fatalf("events closed before terminal %d", kind)
			}
			if event.Kind == voice.Said {
				t.Fatalf("duplicate speech after fallback: %+v", event)
			}
			if event.Kind == kind {
				return event
			}
		case <-deadline:
			t.Fatalf("no terminal event %d", kind)
		}
	}
}
