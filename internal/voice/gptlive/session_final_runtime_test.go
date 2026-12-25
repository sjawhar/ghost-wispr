package gptlive

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
)

func TestStartupReleasePlaysAlreadyQueuedAudio(t *testing.T) {
	frames := make(chan struct{}, 32)
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return &startupStream{frames: frames}, SampleRate, nil
	}})
	t.Cleanup(func() { _ = out.Close() })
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
	conn.OutputAudio([]int16{1000, 1000})
	conn.Start(t)
	c := <-opened
	if c == nil {
		t.Fatal("Open returned no conversation")
	}
	t.Cleanup(func() { _ = c.Close() })
	conn.InputTranscript("queued startup barrier")
	lifecycleEvent(t, c.(*session), voice.Heard)
	select {
	case <-frames:
		t.Fatal("queued startup audio played before installation")
	case <-time.After(50 * time.Millisecond):
	}
	c.HoldAudio(false)
	lifecycleEvent(t, c.(*session), voice.SpeechStarted)
	select {
	case <-frames:
	case <-time.After(time.Second):
		t.Fatal("installation discarded startup audio from an open exchange")
	}
}

func TestStartupAudioWaitsForLoopInstallation(t *testing.T) {
	server := gptlivetest.NewServer(t)
	v, err := New(&Config{URL: server.URL(), BackendModel: "backend", OpenBound: gptlivetest.NoOpenBound, Token: func(context.Context) (string, error) { return "access-token", nil }})
	if err != nil {
		t.Fatal(err)
	}
	frames := make(chan struct{}, 32)
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return &startupStream{frames: frames}, SampleRate, nil
	}})
	t.Cleanup(func() { _ = out.Close() })
	opened := make(chan voice.Conversation, 1)
	go func() {
		c, openErr := v.Open(context.Background(), &voice.Start{Out: out})
		if openErr != nil {
			t.Error(openErr)
		}
		opened <- c
	}()
	conn := server.Connection(t)
	// Socket audio can arrive before session.started and before Open returns.
	conn.OutputAudio([]int16{1000, 1000})
	conn.Start(t)
	c := <-opened
	if c == nil {
		t.Fatal("Open returned no conversation")
	}
	t.Cleanup(func() { _ = c.Close() })
	conn.InputTranscript("startup barrier")
	lifecycleEvent(t, c.(*session), voice.Heard)
	select {
	case <-frames:
		t.Error("audio became audible before the loop installed its hold")
	case <-time.After(50 * time.Millisecond):
	}
	// An exchange that ended during Open installs a hold, not a release.
	c.HoldAudio(true)
	conn.OutputAudio([]int16{2000, 2000})
	conn.InputTranscript("held barrier")
	lifecycleEvent(t, c.(*session), voice.Heard)
	select {
	case <-frames:
		t.Error("startup audio played after installing the ended exchange's hold")
	case <-time.After(50 * time.Millisecond):
	}
	// Control: installing an open exchange permits new audio on this output.
	c.HoldAudio(false)
	conn.OutputAudio([]int16{3000, 3000})
	lifecycleEvent(t, c.(*session), voice.SpeechStarted)
	select {
	case <-frames:
	case <-time.After(time.Second):
		t.Fatal("released startup gate did not allow playback")
	}
}

// TestStartupHoldStopsItsSpeechesBeforePlaybackIsReady fails if the first
// HoldAudio, the loop installing an ended exchange's hold, makes playback
// ready before it has stopped the speeches the startup gate kept back: the
// play loop that readiness wakes then writes a startup speech to the Output,
// and the room hears it under the hold. The startup speech here is closed
// (D1), so the hold stops it as one of the speeches still to play; the test
// holds the speech's lock, which its stop takes, so the hold waits inside its
// locked section before the stop, and only then looks at readiness.
func TestStartupHoldStopsItsSpeechesBeforePlaybackIsReady(t *testing.T) {
	server := gptlivetest.NewServer(t)
	v, err := New(&Config{URL: server.URL(), BackendModel: "backend", OpenBound: gptlivetest.NoOpenBound, Token: func(context.Context) (string, error) { return "access-token", nil }})
	if err != nil {
		t.Fatal(err)
	}
	frames := make(chan struct{}, 32)
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return &startupStream{frames: frames}, SampleRate, nil
	}})
	t.Cleanup(func() { _ = out.Close() })
	opened := make(chan voice.Conversation, 1)
	go func() {
		c, openErr := v.Open(context.Background(), &voice.Start{Out: out})
		if openErr != nil {
			t.Error(openErr)
		}
		opened <- c
	}()
	conn := server.Connection(t)
	conn.OutputAudio([]int16{1000, 1000})
	conn.OutputTranscript("startup words")
	sendQuiet(conn, speechQuiet*time.Second/SampleRate)
	conn.Start(t)
	c := <-opened
	if c == nil {
		t.Fatal("Open returned no conversation")
	}
	t.Cleanup(func() { _ = c.Close() })
	s := c.(*session)
	conn.InputTranscript("startup barrier")
	lifecycleEvent(t, s, voice.Heard)
	s.mu.Lock()
	var startup *speech
	for _, sp := range s.speeches {
		startup = sp
	}
	speeches, current := len(s.speeches), s.current
	s.mu.Unlock()
	if speeches != 1 || current != nil {
		t.Fatalf("control: %d speeches, current %v; want only the closed startup speech", speeches, current)
	}
	startup.mu.Lock()
	stopping := sync.OnceFunc(startup.mu.Unlock)
	t.Cleanup(stopping)
	held := make(chan struct{})
	go holdStartup(s, held)
	waitHoldStopping(t)
	select {
	case <-s.ready:
		select {
		case <-frames:
			t.Fatal("startup audio played while the hold was being installed")
		case <-time.After(10 * time.Second):
			t.Fatal("playback was ready before the hold stopped the startup speech")
		}
	default:
	}
	stopping()
	for _, done := range []chan struct{}{held, startup.played} {
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the hold or the startup speech's play loop did not return")
		}
	}
	select {
	case <-frames:
		t.Fatal("startup audio played after the hold was installed")
	default:
	}
}

// holdStartup is the loop installing an ended exchange's hold. Its named frame
// identifies this test's HoldAudio among the goroutines.
func holdStartup(s *session, done chan<- struct{}) {
	defer close(done)
	s.HoldAudio(true)
}

// waitHoldStopping waits until holdStartup's HoldAudio waits to stop the
// startup speech: inside its locked section, before the stop.
func waitHoldStopping(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	stacks := make([]byte, 64*1024)
	for {
		n := runtime.Stack(stacks, true)
		if n == len(stacks) {
			stacks = make([]byte, 2*len(stacks))
			continue
		}
		for _, stack := range bytes.Split(stacks[:n], []byte("\n\n")) {
			if bytes.Contains(stack, []byte("gptlive.holdStartup(")) && bytes.Contains(stack, []byte("gptlive.(*speech).stop(")) {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the hold never waited to stop the startup speech\n%s", stacks[:n])
		}
		runtime.Gosched()
	}
}

type startupStream struct{ frames chan struct{} }

func (s *startupStream) Write(pcm []int16) error {
	for _, sample := range pcm {
		if sample != 0 {
			select {
			case s.frames <- struct{}{}:
			default:
			}
			break
		}
	}
	time.Sleep(10 * time.Millisecond)
	return nil
}
func (*startupStream) Close() error       { return nil }
func (*startupStream) Drop() (int, error) { return 0, nil }

// TestPreStartSpeakerFailureRetiresPlayback fails if a speaker that fails
// before the first frame leaves the speech current or its delegation pending,
// or if the next answer does not play on a new stream and end, by D1, 2 s of
// quiet stream after it.
func TestPreStartSpeakerFailureRetiresPlayback(t *testing.T) {
	for _, samples := range []int{2, 24000 * 3} {
		t.Run(time.Duration(samples).String(), func(t *testing.T) {
			var opens atomic.Int32
			failed, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
				if opens.Add(1) == 1 {
					close(failed)
					<-release
					return nil, 0, errors.New("test speaker unavailable")
				}
				return &startupStream{frames: make(chan struct{}, 32)}, SampleRate, nil
			}})
			t.Cleanup(func() { _ = out.Close() })
			s, conn := openLifecycleSession(t, out, nil)
			conn.DelegationCreated("first", "first-response")
			conn.ResponseCreated("first", "first-response")
			conn.ResponseCompleted("first")
			conn.OutputTranscriptAt("The dropped answer.", 0, 100, "dropped")
			pcm := make([]int16, samples)
			pcm[0] = 1000
			conn.OutputAudio(pcm)
			<-failed
			unblock()
			event := lifecycleEvent(t, s, voice.Err)
			if event.Err == nil || event.Err.Error() != "gptlive: backend audio_output_failed" {
				t.Fatalf("speaker failure = %v", event.Err)
			}
			s.mu.Lock()
			current := s.current
			s.mu.Unlock()
			if current != nil || s.Pending() != 0 {
				t.Fatalf("failed playback remains current=%v Pending=%d", current != nil, s.Pending())
			}
			conn.DelegationCreated("second", "second-response")
			conn.ResponseCreated("second", "second-response")
			conn.ResponseCompleted("second")
			conn.OutputAudio([]int16{2000, 2000})
			sendQuiet(conn, speechQuiet*time.Second/SampleRate)
			lifecycleEvent(t, s, voice.SpeechStarted)
			lifecycleEvent(t, s, voice.SpeechEnded)
			if s.Pending() != 0 || opens.Load() != 2 {
				t.Fatalf("recovered playback: Pending=%d opens=%d", s.Pending(), opens.Load())
			}
		})
	}
}

// A started speech a failure cuts ends once: at the failure when nothing of it
// is under way on the Output (cutLocked), as here, where its Playback took no
// audio, else at the Output's end; repeated delayed callbacks end nothing.
func TestPlaybackFailurePreservesTheStartedSpeechEnd(t *testing.T) {
	out := discardOutput(t)
	s, _ := openLifecycleSession(t, out, nil)
	id := speechOwners.Add(1)
	active := &speech{id: id, playback: out.Begin(audio.InputVoice, id), done: make(chan struct{})}
	s.mu.Lock()
	s.current = active
	s.speeches[id] = active
	s.mu.Unlock()
	s.onSpeech(audio.SpeechEvent{Owner: id, Started: true, At: time.Now()})
	lifecycleEvent(t, s, voice.SpeechStarted)
	s.playbackFailed(active, errors.New("device write failed"))
	s.onSpeech(audio.SpeechEvent{Owner: id, Cancelled: true, At: time.Now()})
	s.onSpeech(audio.SpeechEvent{Owner: id, Cancelled: true, At: time.Now()})
	s.emit(&voice.TalkEvent{Kind: voice.Heard, Text: "end barrier"})
	ends, errs := 0, 0
	for event := range s.Events() {
		switch {
		case event.Kind == voice.SpeechEnded && event.Speech == id:
			ends++
		case event.Kind == voice.Err:
			errs++
		}
		if event.Kind == voice.Heard {
			break
		}
	}
	if ends != 1 || errs != 1 {
		t.Fatalf("failed started speech ended %d times with %d errors, want 1 and 1", ends, errs)
	}
}
