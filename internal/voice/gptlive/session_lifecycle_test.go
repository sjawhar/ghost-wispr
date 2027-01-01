package gptlive

import (
	"context"
	"errors"
	"fmt"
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
	v, err := New(&Config{URL: server.URL(), BackendModel: "backend", OpenBound: gptlivetest.NoOpenBound, Dial: dial, Token: func(context.Context) (string, error) { return "access-token", nil }})
	if err != nil {
		t.Fatal(err)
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

// TestFailedContinuationAfterAnAcceptedAnswerEndsPending fails if an answer
// whose context ends before its response continues leaves the session open or
// pending, or if Answer's error does not follow what the client can vouch for:
// an error when the context ended while the output was written, as the client
// then closes the connection (the test server gets the output all the same),
// and none once that write ended in time and only the response.create after it
// failed: in its own write, or while it waited behind another write, where no
// write closes the connection and Answer ends the session itself.
func TestFailedContinuationAfterAnAcceptedAnswerEndsPending(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write int32 // the write of the answer in which the context ends; 0: as the continuation waits
		want  error
	}{
		{"in the output's write", 1, context.Canceled},
		{"in the continuation's write", 2, nil},
		{"while the continuation waits to write", 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := discardOutput(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var left atomic.Int32
			s, conn := openLifecycleSession(t, output, func(ctx context.Context, network, address string) (net.Conn, error) {
				conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
				if err != nil {
					return nil, err
				}
				return &cancelAfterWrite{Conn: conn, left: &left, cancel: cancel}, nil
			})
			conn.DelegationCreated("delegation", "response")
			conn.FunctionCall("delegation", "call", "read", []byte(`{}`))
			lifecycleEvent(t, s, voice.Call)
			conn.ResponseCompleted("delegation")
			conn.InputTranscript("terminal barrier")
			lifecycleEvent(t, s, voice.Heard)
			left.Store(tc.write)
			answerCtx := context.Context(ctx)
			var held *writerHeldContext
			if tc.write == 0 {
				held = &writerHeldContext{Context: ctx, s: s, cancel: cancel}
				answerCtx = held
			}
			err := s.Answer(answerCtx, "call", tools.Result{Output: "accepted result"})
			if held != nil {
				held.release()
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("Answer = %v, want %v", err, tc.want)
			}
			if ctx.Err() == nil {
				t.Fatal("control: the answer's context did not end")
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
			for len(conn.Events()) != 0 {
				if event := <-conn.Events(); event.Type == gptlivetest.ResponseItemCreate {
					t.Fatalf("the server got the output again: %s", event.Raw)
				}
			}
		})
	}
}

// cancelAfterWrite calls cancel as the write that left counts down to ends.
type cancelAfterWrite struct {
	net.Conn
	left   *atomic.Int32
	cancel context.CancelFunc
}

func (c *cancelAfterWrite) Write(data []byte) (int, error) {
	n, err := c.Conn.Write(data)
	if c.left.Add(-1) == 0 {
		c.cancel()
	}
	return n, err
}

// writerHeldContext ends as the answer's second write, the response.create,
// asks for its deadline (sendContext derives its write's context from it),
// with the session's writer held as by another write; release ends that write.
type writerHeldContext struct {
	context.Context
	s      *session
	cancel context.CancelFunc
	asked  atomic.Int32
	held   atomic.Bool
}

func (c *writerHeldContext) Deadline() (time.Time, bool) {
	if c.asked.Add(1) == 2 {
		c.s.writer <- struct{}{}
		c.held.Store(true)
		c.cancel()
	}
	return c.Context.Deadline()
}

func (c *writerHeldContext) release() {
	if c.held.Load() {
		<-c.s.writer
	}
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
	next.current = &speech{id: nextID, done: make(chan struct{})}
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
		{"said", func(s *session) {
			start, end := int64(0), int64(100)
			s.said(&serverEvent{Delta: "late answer", StartMS: &start, EndMS: &end, EventID: "late"})
		}, func(s *session) bool { return len(s.frags) != 0 }, voice.Said},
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

// lifecycleDiscardStream discards what it is given: it holds nothing once a
// write returns, and says so (Delay), so what it took settles.
type lifecycleDiscardStream struct{}

func (lifecycleDiscardStream) Write([]int16) error           { return nil }
func (lifecycleDiscardStream) Close() error                  { return nil }
func (lifecycleDiscardStream) Drop() (int, error)            { return 0, nil }
func (lifecycleDiscardStream) Delay() (time.Duration, error) { return 0, nil }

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
	s, conn := openLifecycleSession(t, output, dialClockSocket)
	log := logEvents(s)
	conn.OutputTranscriptAt("The queued ", 0, 100, "queued-1")
	conn.OutputAudio([]int16{1000, 1000})
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("output open did not reach its gate")
	}
	conn.OutputTranscriptAt("answer.", 100, 200, "queued-2")
	log.barrier(t, conn, "queued text received")
	s.mu.Lock()
	active := s.current
	if active == nil {
		s.mu.Unlock()
		t.Fatal("audio was not queued into a speech")
	}
	active.mu.Lock()
	id, started := active.id, active.started
	active.mu.Unlock()
	s.mu.Unlock()
	said := log.of(voice.Said)
	if started || len(said) != 2 || said[0].Speech != id || said[1].Speech != id ||
		said[0].Text != "The queued " || said[1].Text != "answer." {
		t.Fatalf("unstarted speech %d, started=%t, Said=%+v", id, started, said)
	}
	if len(recordedOutcomes(log.all())) != 0 {
		t.Fatal("unplayed text was decided before close")
	}
	closeWithinBound(t, s, "the speaker's stream had not opened")
	release()
	events := log.wait(t, "closed event", 3*time.Second, func(events []timedEvent) bool {
		return len(ofKind(events, voice.Closed)) == 1
	})
	outcomes := recordedOutcomes(events)
	if outcomes["queued-1"] != 3 || outcomes["queued-2"] != 3 || len(ofKind(events, voice.Said)) != 2 {
		t.Fatalf("closed unplayed fragments = %v, events %+v", outcomes, events)
	}
	for _, turn := range s.Saved() {
		if turn.Role == "assistant" {
			t.Fatalf("unplayed words entered Saved: %+v", turn)
		}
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

func TestBoundedUnstartedSpeechReportsProvisionalFragments(t *testing.T) {
	for _, mode := range []string{"audio", "hold"} {
		t.Run(mode, func(t *testing.T) {
			output, entered, release := gatedLifecycleOutput(t)
			s, conn := openLifecycleSession(t, output, nil)
			log := logEvents(s)
			conn.DelegationCreated("work", "response")
			conn.OutputTranscriptAt("Let me look.", 0, 100, "ack")
			conn.OutputAudio([]int16{1000, 1000})
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("output did not reach its gate")
			}
			conn.ResponseCompleted("work")
			conn.OutputTranscriptAt("The answer ", 100, 200, "answer")
			log.barrier(t, conn, "bounded text")
			s.mu.Lock()
			active := s.current
			bounded := active != nil && active.transcriptBounded
			s.mu.Unlock()
			said := log.of(voice.Said)
			if !bounded || len(said) != 2 || said[0].Text != "Let me look." ||
				said[1].Text != "The answer " || said[0].Speech != active.id || said[1].Speech != active.id {
				t.Fatalf("bounded provisional fragments = %+v, bounded=%t", said, bounded)
			}
			if mode == "hold" {
				s.HoldAudio(true)
			} else {
				conn.OutputAudio([]int16{2000, 2000})
				log.barrier(t, conn, "continuing audio")
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			release()
			events := log.wait(t, "close", 3*time.Second, func(events []timedEvent) bool {
				return len(ofKind(events, voice.Closed)) != 0
			})
			outcomes := recordedOutcomes(events)
			if outcomes["ack"] != 3 || outcomes["answer"] != 3 || len(ofKind(events, voice.Said)) != 2 {
				t.Fatalf("unplayed fragments after close: outcomes=%v events=%+v", outcomes, events)
			}
			for _, turn := range s.Saved() {
				if turn.Role == "assistant" {
					t.Fatalf("unplayed text entered Saved: %+v", turn)
				}
			}
		})
	}
}

func TestUnstartedSpeechRetainsAttributionOnPlaybackFailure(t *testing.T) {
	for _, samples := range []int{2, SampleRate * 3} {
		for _, previousHold := range []bool{false, true} {
			t.Run(fmt.Sprintf("samples=%d/previous-hold=%t", samples, previousHold), func(t *testing.T) {
				entered, gate := make(chan struct{}), make(chan struct{})
				release := sync.OnceFunc(func() { close(gate) })
				output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
					close(entered)
					<-gate
					return nil, 0, errors.New("test speaker unavailable")
				}})
				t.Cleanup(func() { release(); _ = output.Close() })
				s, conn := openLifecycleSession(t, output, nil)
				log := logEvents(s)
				if previousHold {
					s.HoldAudio(true)
					s.HoldAudio(false)
				}
				conn.OutputTranscriptAt("Queued text.", 0, 100, "queued")
				pcm := make([]int16, samples)
				pcm[0] = 1000
				conn.OutputAudio(pcm)
				select {
				case <-entered:
				case <-time.After(time.Second):
					t.Fatal("playback did not reach its failure gate")
				}
				log.barrier(t, conn, "pre-failure")
				if said := log.of(voice.Said); len(said) != 1 || said[0].Speech == 0 || said[0].Text != "Queued text." {
					t.Fatalf("provisional text = %+v", said)
				}
				release()
				log.wait(t, "speaker failure", 5*time.Second, func(events []timedEvent) bool {
					for _, event := range events {
						if event.Kind == voice.Err && event.Err != nil && event.Err.Error() == "gptlive: backend audio_output_failed" {
							return true
						}
					}
					return false
				})
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				events := log.wait(t, "closed event", 3*time.Second, func(events []timedEvent) bool {
					return len(ofKind(events, voice.Closed)) != 0
				})
				if got := recordedOutcomes(events)["queued"]; got != 3 || len(ofKind(events, voice.Said)) != 1 {
					t.Fatalf("failed playback outcome=%d events=%+v", got, events)
				}
			})
		}
	}
}

func TestUnstartedSpeechRetainsAttributionOnClose(t *testing.T) {
	for _, previousHold := range []bool{false, true} {
		t.Run(fmt.Sprintf("previous-hold=%t", previousHold), func(t *testing.T) {
			output, entered, release := gatedLifecycleOutput(t)
			s, conn := openLifecycleSession(t, output, nil)
			log := logEvents(s)
			if previousHold {
				s.HoldAudio(true)
				s.HoldAudio(false)
			}
			conn.OutputTranscriptAt("Queued text.", 0, 100, "queued")
			conn.OutputAudio([]int16{1000, 1000})
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("playback did not reach its gate")
			}
			log.barrier(t, conn, "pre-close")
			conn.SessionClosed()
			events := log.wait(t, "closed event", 3*time.Second, func(events []timedEvent) bool {
				return len(ofKind(events, voice.Closed)) != 0
			})
			release()
			said := ofKind(events, voice.Said)
			if len(said) != 1 || said[0].Speech == 0 || said[0].Text != "Queued text." || recordedOutcomes(events)["queued"] != 3 {
				t.Fatalf("closed unstarted speech: %+v", events)
			}
		})
	}
}
