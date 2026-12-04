package gptlive

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// A natural-end callback must not retire audio queued after that Output speech
// ended. Deliver real Output callbacks explicitly to make that ordering exact.
func TestNaturalEndDoesNotRetireRenewedPlayback(t *testing.T) {
	for _, delayed := range []bool{false, true} {
		name := "control: end before continuation"
		if delayed {
			name = "delayed end after continuation starts"
		}
		t.Run(name, func(t *testing.T) {
			out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
				return &startupStream{frames: make(chan struct{}, 32)}, SampleRate, nil
			}})
			t.Cleanup(func() { _ = out.Close() })
			s, conn := openLifecycleSession(t, out, nil)
			s.removeSpeech()
			physical := make(chan audio.SpeechEvent, 16)
			remove := out.OnSpeech(func(event audio.SpeechEvent) { physical <- event })
			t.Cleanup(remove)
			nextPhysical := func(started bool) audio.SpeechEvent {
				t.Helper()
				select {
				case event := <-physical:
					if event.Started != started || event.Cancelled {
						t.Fatalf("Output callback = %+v, want Started=%t, not cancelled", event, started)
					}
					return event
				case <-time.After(5 * time.Second):
					t.Fatalf("Output did not report Started=%t", started)
					return audio.SpeechEvent{}
				}
			}
			conn.DelegationCreated("first", "first-response")
			conn.ResponseCreated("first", "first-response")
			conn.ResponseCompleted("first")
			conn.OutputTranscript("First answer.")
			conn.OutputAudio([]int16{1000, 1000})
			firstStart := nextPhysical(true)
			s.onSpeech(firstStart)
			firstEnd := nextPhysical(false)
			if firstEnd.Speech != firstStart.Speech {
				t.Fatal("Output ended a different physical speech")
			}
			if !delayed {
				s.onSpeech(firstEnd)
				if got := s.Pending(); got != 0 {
					t.Fatalf("control: Pending after first end = %d, want 0", got)
				}
			}

			conn.DelegationCreated("second", "second-response")
			conn.ResponseCreated("second", "second-response")
			conn.ResponseCompleted("second")
			conn.OutputTranscript("Second answer.")
			conn.OutputAudio([]int16{2000, 2000})
			secondStart := nextPhysical(true)
			if secondStart.Speech == firstStart.Speech {
				t.Fatal("control: Output did not start a second physical speech")
			}
			if delayed {
				s.onSpeech(firstEnd)
				s.onSpeech(firstEnd) // A repeated old end must not emit twice.
			}
			wantPending := 1
			if delayed {
				// Both responses used the renewed carrier, so neither can
				// settle while its newest Output speech is still playing.
				wantPending = 2
			}
			if got := s.Pending(); got != wantPending {
				t.Errorf("Pending after first end and second audio = %d, want %d until second end", got, wantPending)
			}
			s.onSpeech(secondStart)
			s.onSpeech(nextPhysical(false))
			s.emit(&voice.TalkEvent{Kind: voice.Heard, Text: "callback delivery barrier"})
			var starts, ends, said []voice.TalkEvent
		collect:
			for {
				select {
				case event := <-s.Events():
					switch event.Kind {
					case voice.SpeechStarted:
						starts = append(starts, event)
					case voice.SpeechEnded:
						ends = append(ends, event)
					case voice.Said:
						said = append(said, event)
					case voice.Heard:
						break collect
					}
				case <-time.After(5 * time.Second):
					t.Fatal("session callback barrier was not delivered")
				}
			}
			if len(starts) != 2 || len(ends) != 2 {
				t.Fatalf("2 physical starts/ends produced %d/%d session starts/ends, want 2/2", len(starts), len(ends))
			}
			if starts[0].Speech != firstStart.Owner || starts[1].Speech != secondStart.Owner || ends[0].Speech != starts[0].Speech || ends[1].Speech != starts[1].Speech {
				t.Fatalf("session speech owners: starts=%+v ends=%+v", starts, ends)
			}
			if len(said) != 2 || said[0].Text != "First answer." || said[1].Text != "Second answer." || said[0].Speech != starts[0].Speech || said[1].Speech != starts[1].Speech {
				t.Fatalf("transcripts do not retain their speech owners: %+v", said)
			}
			if got := s.Pending(); got != 0 {
				t.Fatalf("Pending after second end = %d, want 0", got)
			}
			saved := s.Saved()
			if len(saved) != 2 || saved[0].Text != "First answer." || saved[1].Text != "Second answer." {
				t.Fatalf("saved answers = %+v, want two separate assistant turns", saved)
			}
		})
	}
}

func TestNaturalEndDoesNotRetireQueuedContinuation(t *testing.T) {
	stream := &ownerGatedStream{
		startupStream: startupStream{frames: make(chan struct{}, 32)},
		entered:       make(chan struct{}),
		release:       make(chan struct{}),
	}
	unblock := sync.OnceFunc(func() { close(stream.release) })
	t.Cleanup(unblock)
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return stream, SampleRate, nil
	}})
	t.Cleanup(func() { unblock(); _ = out.Close() })
	s, _ := openLifecycleSession(t, out, nil)
	s.removeSpeech()
	physical := make(chan audio.SpeechEvent, 16)
	remove := out.OnSpeech(func(event audio.SpeechEvent) { physical <- event })
	t.Cleanup(remove)
	next := func(started bool) audio.SpeechEvent {
		t.Helper()
		select {
		case event := <-physical:
			if event.Started != started {
				t.Fatalf("Output callback = %+v, want Started=%t", event, started)
			}
			return event
		case <-time.After(5 * time.Second):
			t.Fatal("Output did not deliver its callback")
			return audio.SpeechEvent{}
		}
	}
	s.outputAudio(encodePCM([]int16{1000, 1000}))
	s.onSpeech(next(true))
	lifecycleEvent(t, s, voice.SpeechStarted)
	firstEnd := next(false)
	stream.hold.Store(true)
	select {
	case <-stream.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Output did not enter the gated stream write")
	}
	// The mixer is held after its first speech ended. This delta is accepted
	// synchronously, but no sample can enter a second Output generation yet.
	s.outputAudio(encodePCM([]int16{2000, 2000}))
	s.onSpeech(firstEnd)
	lifecycleEvent(t, s, voice.SpeechEnded)
	s.mu.Lock()
	active := s.current
	s.mu.Unlock()
	if active == nil {
		t.Fatal("natural end retired the writer with a continuation still queued")
	}
	unblock()
	s.onSpeech(next(true))
	lifecycleEvent(t, s, voice.SpeechStarted)
	s.onSpeech(next(false))
	lifecycleEvent(t, s, voice.SpeechEnded)
	s.mu.Lock()
	current := s.current
	s.mu.Unlock()
	if current != nil {
		t.Fatal("last natural end did not retire the renewed writer")
	}
}

type ownerGatedStream struct {
	startupStream
	hold    atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (s *ownerGatedStream) Write(pcm []int16) error {
	if s.hold.Swap(false) {
		close(s.entered)
		<-s.release
	}
	return s.startupStream.Write(pcm)
}
