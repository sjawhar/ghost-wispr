package gptlive

import (
	"errors"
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

// A stale natural end may retain a renewed writer only while its Playback is
// valid. Cancel and device failure can end it before its next physical speech.
func TestNaturalEndDoesNotRetireQueuedContinuation(t *testing.T) {
	for _, how := range []string{"control: live continuation", "cancel", "stream failure"} {
		t.Run(how, func(t *testing.T) {
			deviceErr := errors.New("test speaker disconnected before continuation")
			stream := &ownerGatedStream{
				startupStream: startupStream{frames: make(chan struct{}, 32)},
				entered:       make(chan struct{}),
				release:       make(chan struct{}),
			}
			if how == "stream failure" {
				stream.err = deviceErr
			}
			unblock := sync.OnceFunc(func() { close(stream.release) })
			t.Cleanup(unblock)
			closed := make(chan struct{})
			markClosed := sync.OnceFunc(func() { close(closed) })
			out := audio.NewOutput(audio.OutputConfig{
				Open: func(string) (audio.PlaybackStream, int, error) {
					return stream, SampleRate, nil
				},
				Closing: func(closeStream func() error) {
					_ = closeStream()
					markClosed()
				},
			})
			t.Cleanup(func() { unblock(); _ = out.Close() })
			s, conn := openGatedReviewSession(t, out)
			s.removeSpeech()
			physical := make(chan audio.SpeechEvent, 16)
			remove := out.OnSpeech(func(event audio.SpeechEvent) { physical <- event })
			t.Cleanup(remove)
			next := func(started bool) audio.SpeechEvent {
				t.Helper()
				select {
				case event := <-physical:
					if event.Started != started || event.Cancelled {
						t.Fatalf("Output callback = %+v, want Started=%t, not cancelled", event, started)
					}
					return event
				case <-time.After(5 * time.Second):
					t.Fatal("Output did not deliver its callback")
					return audio.SpeechEvent{}
				}
			}
			conn.DelegationCreated("first", "first-response")
			conn.ResponseCreated("first", "first-response")
			conn.ResponseCompleted("first")
			conn.OutputAudio([]int16{1000, 1000})
			conn.InputTranscript("first audio barrier")
			lifecycleEvent(t, s, voice.Heard)
			s.mu.Lock()
			active := s.current
			s.mu.Unlock()
			if active == nil {
				t.Fatal("control: first audio has no writer")
			}
			// Keep the normal player behind its startup gate so no concurrent
			// WriteAll/Drain can retire the writer before the stale callback.
			frame, ok := active.next(s.ctx)
			if !ok {
				t.Fatal("control: first audio was not queued")
			}
			if err := active.playback.WriteAll(s.ctx, frame, audio.AudioFormat{SampleRate: SampleRate, Channels: 1, Encoding: audio.EncodingPCM16}); err != nil {
				t.Fatal(err)
			}
			s.onSpeech(next(true))
			lifecycleEvent(t, s, voice.SpeechStarted)
			firstEnd := next(false)
			if err := active.playback.Drain(s.ctx); err != nil {
				t.Fatal(err)
			}
			stream.hold.Store(true)
			select {
			case <-stream.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("Output did not enter the gated stream write")
			}
			conn.DelegationCreated("second", "second-response")
			conn.ResponseCreated("second", "second-response")
			conn.ResponseCompleted("second")
			conn.InputTranscript("continuation response barrier")
			lifecycleEvent(t, s, voice.Heard)
			// This delta is accepted synchronously, but the stream gate keeps
			// every sample out of a second Output speech.
			s.outputAudio(encodePCM([]int16{2000, 2000}))
			if active == nil || s.Pending() != 2 {
				t.Fatalf("control: queued writer=%t Pending=%d, want a writer and two responses", active != nil, s.Pending())
			}
			switch how {
			case "cancel":
				out.Cancel(audio.InputVoice)
			case "stream failure":
				unblock()
				select {
				case <-closed:
				case <-time.After(5 * time.Second):
					t.Fatal("failed stream did not close")
				}
				if err := active.playback.Drain(s.ctx); !errors.Is(err, deviceErr) {
					t.Fatalf("failed playback Drain = %v, want device failure", err)
				}
			}
			s.onSpeech(firstEnd)
			lifecycleEvent(t, s, voice.SpeechEnded)
			s.mu.Lock()
			current := s.current
			s.mu.Unlock()
			if how == "control: live continuation" {
				if current != active || s.Pending() != 2 {
					t.Fatalf("natural end retired live continuation: current=%t Pending=%d", current == active, s.Pending())
				}
				unblock()
				s.HoldAudio(false)
			} else {
				if current != nil || s.Pending() != 0 {
					t.Fatalf("natural end retained ended continuation: current=%t Pending=%d", current != nil, s.Pending())
				}
				select {
				case <-active.done:
				default:
					t.Fatal("ended writer was not stopped")
				}
				unblock()
				s.HoldAudio(false)
				// A later answer must use a fresh playback, not discover the
				// old failure only after losing this answer's first frame.
				conn.DelegationCreated("later", "later-response")
				conn.ResponseCreated("later", "later-response")
				conn.ResponseCompleted("later")
				conn.OutputAudio([]int16{3000, 3000})
			}
			start := next(true)
			if how != "control: live continuation" && start.Owner == active.id {
				t.Fatal("later answer reused the ended writer")
			}
			s.onSpeech(start)
			lifecycleEvent(t, s, voice.SpeechStarted)
			s.onSpeech(next(false))
			lifecycleEvent(t, s, voice.SpeechEnded)
			s.mu.Lock()
			current = s.current
			s.mu.Unlock()
			if current != nil || s.Pending() != 0 {
				t.Fatalf("last natural end left current=%t Pending=%d", current != nil, s.Pending())
			}
		})
	}
}

// Once a delayed end has retained a renewed writer, cancellation or failure
// before its first physical frame must still settle every queued response.
func TestRenewedPlaybackEndsAfterDelayedCallback(t *testing.T) {
	for _, how := range []string{"control: live continuation", "cancel", "stream failure"} {
		t.Run(how, func(t *testing.T) {
			stream := &ownerGatedStream{
				startupStream: startupStream{frames: make(chan struct{}, 32)},
				entered:       make(chan struct{}),
				release:       make(chan struct{}),
			}
			if how == "stream failure" {
				stream.err = errors.New("test speaker disconnected after stale callback")
			}
			unblock := sync.OnceFunc(func() { close(stream.release) })
			out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
				return stream, SampleRate, nil
			}})
			t.Cleanup(func() { unblock(); _ = out.Close() })
			s, conn := openLifecycleSession(t, out, nil)
			s.removeSpeech()
			physical := make(chan audio.SpeechEvent, 16)
			remove := out.OnSpeech(func(event audio.SpeechEvent) { physical <- event })
			t.Cleanup(remove)
			next := func(started bool) audio.SpeechEvent {
				t.Helper()
				select {
				case event := <-physical:
					if event.Started != started || event.Cancelled {
						t.Fatalf("Output callback = %+v, want Started=%t, not cancelled", event, started)
					}
					return event
				case <-time.After(5 * time.Second):
					t.Fatal("Output did not deliver its callback")
					return audio.SpeechEvent{}
				}
			}
			outputErrors := 0
			nextEvent := func(kind voice.TalkEventKind) voice.TalkEvent {
				t.Helper()
				deadline := time.After(time.Second)
				for {
					select {
					case event, ok := <-s.Events():
						if !ok {
							t.Fatal("session events closed")
						}
						if event.Kind == voice.Err {
							outputErrors++
						}
						if event.Kind == kind {
							return event
						}
					case <-deadline:
						t.Fatalf("session did not deliver event %d", kind)
					}
				}
			}
			conn.DelegationCreated("first", "first-response")
			conn.ResponseCreated("first", "first-response")
			conn.ResponseCompleted("first")
			conn.OutputAudio([]int16{1000, 1000})
			s.onSpeech(next(true))
			nextEvent(voice.SpeechStarted)
			firstEnd := next(false)
			s.mu.Lock()
			active := s.current
			s.mu.Unlock()
			if active == nil {
				t.Fatal("control: first audio has no writer")
			}
			if err := active.playback.Drain(s.ctx); err != nil {
				t.Fatal(err)
			}
			waitOwnerPlayback(t, active, func() bool { return active.writes == 1 && !active.watching })
			stream.hold.Store(true)
			select {
			case <-stream.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("Output did not enter the gated stream write")
			}
			conn.DelegationCreated("second", "second-response")
			conn.ResponseCreated("second", "second-response")
			conn.ResponseCompleted("second")
			conn.InputTranscript("continuation response barrier")
			nextEvent(voice.Heard)
			s.outputAudio(encodePCM([]int16{2000, 2000}))
			waitOwnerPlayback(t, active, func() bool { return active.writes == 2 && active.watching })
			// The stale callback must run while the queued continuation is
			// still valid, not after the Cancel or device failure.
			s.onSpeech(firstEnd)
			nextEvent(voice.SpeechEnded)
			s.mu.Lock()
			current := s.current
			s.mu.Unlock()
			if current != active || s.Pending() != 2 {
				t.Fatalf("control: callback retained writer=%t Pending=%d, want true/2", current == active, s.Pending())
			}
			if how == "control: live continuation" {
				unblock()
			} else {
				if how == "cancel" {
					out.Cancel(audio.InputVoice)
				}
				unblock()
				select {
				case <-active.done:
				case <-time.After(time.Second):
					t.Fatal("ended queued continuation was not retired after stale callback")
				}
				s.mu.Lock()
				current = s.current
				s.mu.Unlock()
				if current != nil || s.Pending() != 0 {
					t.Fatalf("ended continuation left writer=%t Pending=%d", current != nil, s.Pending())
				}
				if how == "stream failure" {
					event := nextEvent(voice.Err)
					if event.Err == nil || event.Err.Error() != "gptlive: backend audio_output_failed" {
						t.Fatalf("device failure event = %+v", event)
					}
				}
				// A fresh answer must keep its first frame and must not
				// attach its response to the old, ended writer.
				conn.DelegationCreated("later", "later-response")
				conn.ResponseCreated("later", "later-response")
				conn.ResponseCompleted("later")
				conn.OutputAudio([]int16{3000, 3000})
			}
			start := next(true)
			if how != "control: live continuation" && start.Owner == active.id {
				t.Fatal("later answer reused the ended writer")
			}
			s.onSpeech(start)
			nextEvent(voice.SpeechStarted)
			s.onSpeech(next(false))
			nextEvent(voice.SpeechEnded)
			if got := s.Pending(); got != 0 {
				t.Fatalf("Pending after later natural end = %d, want 0", got)
			}
			s.emit(&voice.TalkEvent{Kind: voice.Heard, Text: "error delivery barrier"})
			nextEvent(voice.Heard)
			wantErrors := 0
			if how == "stream failure" {
				wantErrors = 1
			}
			if outputErrors != wantErrors {
				t.Fatalf("output errors = %d, want %d", outputErrors, wantErrors)
			}
		})
	}
}

func waitOwnerPlayback(t *testing.T, active *speech, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		active.mu.Lock()
		ok := ready()
		active.mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("playback player did not reach the required state")
		}
		time.Sleep(time.Millisecond)
	}
}

type ownerGatedStream struct {
	startupStream
	hold    atomic.Bool
	entered chan struct{}
	release chan struct{}
	err     error
}

func (s *ownerGatedStream) Write(pcm []int16) error {
	if s.hold.Swap(false) {
		close(s.entered)
		<-s.release
		if s.err != nil {
			return s.err
		}
	}
	return s.startupStream.Write(pcm)
}
