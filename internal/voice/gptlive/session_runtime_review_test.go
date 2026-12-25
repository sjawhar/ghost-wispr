package gptlive

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
)

func openGatedReviewSession(t *testing.T, out *audio.Output) (*session, *gptlivetest.Conn) {
	t.Helper()
	server := gptlivetest.NewServer(t)
	v, err := New(&Config{URL: server.URL(), BackendModel: "backend", OpenBound: gptlivetest.NoOpenBound, Token: func(context.Context) (string, error) { return "access-token", nil }})
	if err != nil {
		t.Fatal(err)
	}
	opened := make(chan voice.Conversation, 1)
	go func() {
		c, openErr := v.Open(context.Background(), &voice.Start{Out: out})
		if openErr != nil {
			t.Error(openErr)
		}
		opened <- c
	}()
	conn := server.Connection(t)
	conn.Start(t)
	select {
	case c := <-opened:
		if c == nil {
			t.Fatal("Open returned no conversation")
		}
		s := c.(*session)
		t.Cleanup(func() { _ = s.Close() })
		return s, conn
	case <-time.After(time.Second):
		t.Fatal("Open did not return")
		return nil, nil
	}
}

func TestCancelledStartupPlaybackRetiresWithoutError(t *testing.T) {
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return &startupStream{frames: make(chan struct{}, 32)}, SampleRate, nil
	}})
	t.Cleanup(func() { _ = out.Close() })
	s, conn := openGatedReviewSession(t, out)
	conn.DelegationCreated("cancelled", "cancelled-response")
	conn.ResponseCreated("cancelled", "cancelled-response")
	conn.ResponseCompleted("cancelled")
	conn.OutputTranscriptAt("The unheard answer.", 0, 100, "unheard")
	conn.OutputAudio([]int16{1000, 1000})
	events := untilHeard(t, s, conn, "startup queue barrier")
	s.mu.Lock()
	active := s.current
	s.mu.Unlock()
	if active == nil || s.Pending() != 1 {
		t.Fatal("control: startup speech and delegation were not queued")
	}
	out.Cancel(audio.InputVoice)
	s.HoldAudio(false)
	select {
	case <-active.done:
	case <-time.After(time.Second):
		t.Fatal("cancelled startup playback was not retired")
	}
	var said voice.TalkEvent
	for _, event := range events {
		if event.Kind == voice.Said {
			said = event
		}
	}
	if said.Text != "The unheard answer." || said.Speech != active.id {
		t.Fatalf("provisional transcript = %+v", said)
	}
	s.mu.Lock()
	current := s.current
	s.mu.Unlock()
	if current != nil || s.Pending() != 0 {
		t.Fatalf("cancelled startup remains current=%v Pending=%d", current != nil, s.Pending())
	}
	conn.DelegationCreated("later", "later-response")
	conn.ResponseCreated("later", "later-response")
	conn.ResponseCompleted("later")
	conn.OutputAudio([]int16{2000, 2000})
	// The later answer's speech ends by D1, 2 s of quiet stream after it.
	sendQuiet(conn, speechQuiet*time.Second/SampleRate)
	started, ended := false, false
	deadline := time.After(5 * time.Second)
	for !ended {
		select {
		case event := <-s.Events():
			switch event.Kind {
			case voice.Err:
				t.Fatalf("cancellation emitted an error: %v", event.Err)
			case voice.SpeechStarted:
				started = true
			case voice.SpeechEnded:
				ended = true
			}
		case <-deadline:
			t.Fatal("later speech did not finish")
		}
	}
	if !started || s.Pending() != 0 {
		t.Fatalf("later speech: started=%v Pending=%d", started, s.Pending())
	}
}

func TestStartedPlaybackFailureReportsOnceInEitherCallbackOrder(t *testing.T) {
	for _, endFirst := range []bool{true, false} {
		name := "failure first"
		if endFirst {
			name = "end callback first"
		}
		t.Run(name, func(t *testing.T) {
			deviceErr := errors.New("test speaker write failed")
			fail := make(chan struct{})
			release := sync.OnceFunc(func() { close(fail) })
			defer release()
			out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
				return &reviewFailedStream{fail: fail, err: deviceErr}, SampleRate, nil
			}})
			t.Cleanup(func() { _ = out.Close() })
			s, conn := openGatedReviewSession(t, out)
			endedOutput := make(chan audio.SpeechEvent, 1)
			// Keep the actual Output callback, but choose when the session
			// receives its end relative to WriteAll/Drain observing the fault.
			s.removeSpeech()
			s.removeSpeech = out.OnSpeech(func(event audio.SpeechEvent) {
				if event.Started {
					s.onSpeech(event)
				} else {
					endedOutput <- event
				}
			})
			conn.OutputAudio([]int16{1000, 1000})
			conn.InputTranscript("queued speech barrier")
			lifecycleEvent(t, s, voice.Heard)
			s.mu.Lock()
			active := s.current
			s.mu.Unlock()
			if active == nil {
				t.Fatal("control: no queued speech")
			}
			// Drive the real playback while the startup gate keeps its usual
			// player dormant. A long write blocks on Output's bounded queue.
			written := make(chan error, 1)
			go func() {
				written <- active.playback.WriteAll(s.ctx, make([]byte, SampleRate*2*3), audio.AudioFormat{SampleRate: SampleRate, Channels: 1, Encoding: audio.EncodingPCM16})
			}()
			start := lifecycleEvent(t, s, voice.SpeechStarted)
			if start.Speech != active.id {
				t.Fatal("Output started a different speech")
			}
			release()
			var end audio.SpeechEvent
			select {
			case end = <-endedOutput:
			case <-time.After(time.Second):
				t.Fatal("failed Output did not end its speech")
			}
			if !end.Cancelled || end.Owner != active.id {
				t.Fatalf("failed Output end = %+v", end)
			}
			writeErr := <-written
			drainErr := active.playback.Drain(s.ctx)
			if !errors.Is(writeErr, deviceErr) || !errors.Is(drainErr, deviceErr) {
				t.Fatalf("Output failure: WriteAll=%v Drain=%v", writeErr, drainErr)
			}
			if endFirst {
				s.onSpeech(end)
			}
			s.playbackFailed(active, writeErr)
			s.playbackFailed(active, drainErr)
			if !endFirst {
				s.onSpeech(end)
			}
			s.emit(&voice.TalkEvent{Kind: voice.Heard, Text: "failure barrier"})
			errs, ends := 0, 0
			for event := range s.Events() {
				if event.Kind == voice.Err {
					if event.Err == nil || event.Err.Error() != "gptlive: backend audio_output_failed" {
						t.Fatalf("speaker error = %v", event.Err)
					}
					errs++
				}
				if event.Kind == voice.SpeechEnded && event.Speech == active.id {
					ends++
				}
				if event.Kind == voice.Heard {
					break
				}
			}
			if errs != 1 || ends != 1 {
				t.Fatalf("device failure emitted errors=%d ends=%d, want one each", errs, ends)
			}
		})
	}
}

type reviewFailedStream struct {
	fail   <-chan struct{}
	err    error
	writes int
}

func (s *reviewFailedStream) Write([]int16) error {
	s.writes++
	if s.writes == 1 {
		return nil
	}
	<-s.fail
	return s.err
}
func (*reviewFailedStream) Close() error       { return nil }
func (*reviewFailedStream) Drop() (int, error) { return 0, nil }
