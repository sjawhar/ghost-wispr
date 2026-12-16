package gptlive

import (
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// TestCloseCutsQueuedSpeechBeforeItReturns fails if audio of the session that
// the Output still holds can play once Close has returned: a pause or a
// consent close would then be heard after it. The server never confirms the
// close, so Close returns at its deadline (closeWait). The test holds the
// event queue's lock, so the rest of the teardown, which reports the queued
// speech's words, waits all the while: only what Close cuts before it
// returns is cut. The Output's stream opens once Close has returned, and its
// first writes must hold none of the speech's samples. Then, with the lock
// let go, the speech's words come as Said before Closed, and no SpeechStarted
// comes at all.
func TestCloseCutsQueuedSpeechBeforeItReturns(t *testing.T) {
	gate, entered := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	enter := sync.OnceFunc(func() { close(entered) })
	stream := &closeCutStream{written: make(chan struct{}, 64)}
	output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		enter()
		<-gate
		return stream, SampleRate, nil
	}})
	t.Cleanup(func() { release(); _ = output.Close() })
	s, conn := openLifecycleSession(t, output, nil)
	conn.OutputTranscript("The queued answer.")
	conn.OutputAudio([]int16{1000, 1000})
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("control: the Output did not start opening a stream for the queued speech")
	}
	conn.InputTranscript("barrier")
	lifecycleEvent(t, s, voice.Heard)
	s.mu.Lock()
	active := s.current
	var id uint64
	var started bool
	var queued int
	if active != nil {
		active.mu.Lock()
		id, started, queued = active.id, active.started, len(active.texts)
		active.mu.Unlock()
	}
	s.mu.Unlock()
	if active == nil || started || queued != 1 {
		t.Fatalf("control: speech %v started=%t with %d words held; want an unstarted speech holding its words", active != nil, started, queued)
	}

	s.eventMu.Lock()
	letEventsGo := sync.OnceFunc(s.eventMu.Unlock)
	t.Cleanup(letEventsGo)
	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return")
	}

	release()
	// Once its stream is open the mixer writes a frame every period: silence,
	// or what the Output still holds.
	for range 5 {
		select {
		case <-stream.written:
		case <-time.After(10 * time.Second):
			t.Fatal("control: the Output wrote no frame to its opened stream")
		}
	}
	if n := stream.voicedSamples(); n != 0 {
		t.Errorf("%d samples of the session's speech played after Close returned", n)
	}

	letEventsGo()
	var said []voice.TalkEvent
	deadline := time.After(10 * time.Second)
	for {
		select {
		case event, ok := <-s.Events():
			if !ok {
				if len(said) != 1 || said[0].Text != "The queued answer." || said[0].Speech != id {
					t.Errorf("Said = %+v before the events closed, want the queued speech's words once, under speech %d", said, id)
				}
				return
			}
			switch event.Kind {
			case voice.Said:
				said = append(said, event)
			case voice.SpeechStarted:
				t.Errorf("speech %d started after Close returned", event.Speech)
			case voice.Err:
				t.Errorf("Close emitted an error: %v", event.Err)
			}
		case <-deadline:
			t.Fatal("the events did not end after Close")
		}
	}
}

// closeCutStream counts the voiced samples written to it and signals each
// write. It takes each frame at once; the Output's pacer keeps it to real
// time.
type closeCutStream struct {
	mu      sync.Mutex
	voiced  int
	written chan struct{}
}

func (s *closeCutStream) Write(frame []int16) error {
	n := 0
	for _, sample := range frame {
		if sample != 0 {
			n++
		}
	}
	s.mu.Lock()
	s.voiced += n
	s.mu.Unlock()
	select {
	case s.written <- struct{}{}:
	default:
	}
	return nil
}

func (s *closeCutStream) voicedSamples() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.voiced
}

func (*closeCutStream) Close() error       { return nil }
func (*closeCutStream) Drop() (int, error) { return 0, nil }
