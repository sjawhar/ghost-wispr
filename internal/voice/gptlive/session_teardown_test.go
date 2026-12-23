package gptlive

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// teardownStream is a 24 kHz speaker whose fourth write waits for release;
// once closed is set, it counts the loud samples of each later write.
type teardownStream struct {
	n             int // only the mixer writes
	blocked       chan struct{}
	release       chan struct{}
	closed        atomic.Bool
	postCloseLoud atomic.Int64
}

func (r *teardownStream) Write(pcm []int16) error {
	r.n++
	if r.closed.Load() {
		for _, v := range pcm {
			if v >= loudPeak || v <= -loudPeak {
				r.postCloseLoud.Add(1)
			}
		}
	}
	if r.n == 4 {
		close(r.blocked)
		<-r.release
	}
	return nil
}

func (*teardownStream) Drop() (int, error) { return 0, nil }
func (*teardownStream) Close() error       { return nil }

// TestCloseCancelsTheAudioOfASpeechD1Closed fails if Close leaves the
// session's queued audio playing because D1 had already closed its speech:
// a speech's close by 2 s with no loud frame is not the end of its playback,
// whose audio can still wait on the speaker. Ten loud deltas go out while the
// speaker holds its fourth write; twenty zero deltas then close the speech
// while its audio waits; Close must end its Playback, and the speaker must
// play none of its loud samples after Close. The control: the speech still
// open at Close (no zero deltas), which main already cut. Sol's review of
// #271 (finding 1).
func TestCloseCancelsTheAudioOfASpeechD1Closed(t *testing.T) {
	runParallel(t)
	for _, segmented := range []bool{false, true} {
		name := "control: the speech open at Close"
		if segmented {
			name = "D1 closed the speech, its audio queued"
		}
		t.Run(name, func(t *testing.T) {
			r := &teardownStream{blocked: make(chan struct{}), release: make(chan struct{})}
			var release sync.Once
			out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return r, SampleRate, nil }})
			t.Cleanup(func() { release.Do(func() { close(r.release) }); _ = out.Close() })
			s, _ := openLifecycleSession(t, out, nil)
			events := logEvents(s)
			for range 10 {
				s.outputAudio(delta64(toneDelta(2400, 3000)))
			}
			s.mu.Lock()
			sp := s.current
			s.mu.Unlock()
			if sp == nil {
				t.Fatal("control: the loud deltas opened no speech")
			}
			events.wait(t, "SpeechStarted", 5*time.Second, func(e []timedEvent) bool { return len(ofKind(e, voice.SpeechStarted)) == 1 })
			select {
			case <-r.blocked:
			case <-time.After(5 * time.Second):
				t.Fatal("control: the speaker did not hold its write")
			}
			if segmented {
				for range 20 {
					s.outputAudio(delta64(make([]int16, 2400)))
				}
				s.mu.Lock()
				closed, current := sp.closed, s.current
				s.mu.Unlock()
				if !closed || current != nil {
					t.Fatal("control: D1 did not close the speech")
				}
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			r.closed.Store(true)
			// Close returns within its bound, and its teardown may finish just
			// after: the Playback must end within it.
			deadline := time.Now().Add(closeWait + 100*time.Millisecond)
			for {
				if _, _, ended := sp.playback.SpeechProgress(); ended {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("Close left the Playback live with the answer's audio queued")
				}
				time.Sleep(time.Millisecond)
			}
			release.Do(func() { close(r.release) })
			time.Sleep(300 * time.Millisecond)
			if n := r.postCloseLoud.Load(); n != 0 {
				t.Errorf("the speaker played %d loud samples after Close returned", n)
			}
		})
	}
}

// TestCloseLeavesTheVoiceInputOnceItsAudioPlayed fails if Close cancels the
// speaker's voice input when none of the session's audio is left to play: a
// playback begun since, of another owner on the same Output, as a replacement
// conversation's, must play on. It guards the cut of
// TestCloseCancelsTheAudioOfASpeechD1Closed from becoming a cut of whatever
// the voice input plays.
func TestCloseLeavesTheVoiceInputOnceItsAudioPlayed(t *testing.T) {
	runParallel(t)
	out, _ := newWireOutput(t)
	s, conn := openLifecycleSession(t, out, nil)
	events := logEvents(s)
	conn.OutputAudio(toneDelta(2400, 3000))
	sendQuiet(conn, speechQuiet*time.Second/SampleRate)
	events.wait(t, "the speech to end", 5*time.Second, func(e []timedEvent) bool { return len(ofKind(e, voice.SpeechEnded)) == 1 })
	s.mu.Lock()
	sp := s.lastSpeech
	s.mu.Unlock()
	if sp == nil {
		t.Fatal("control: no speech closed")
	}
	// Every sample of the speech, its quiet included, taken by the stream.
	deadline := time.Now().Add(5 * time.Second)
	for {
		sp.mu.Lock()
		n := sp.samples
		sp.mu.Unlock()
		if _, _, ok := sp.playback.SampleTaken(n - 1); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("control: the speech's audio was not all played")
		}
		time.Sleep(time.Millisecond)
	}
	other := out.Begin(audio.InputVoice, "another conversation")
	written := make(chan error, 1)
	go func() {
		written <- other.WriteAll(context.Background(), pcmBytes(toneDelta(SampleRate, 3000)), audio.AudioFormat{SampleRate: SampleRate, Channels: 1, Encoding: audio.EncodingPCM16})
	}()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(closeWait + 100*time.Millisecond)
	if _, _, ended := other.SpeechProgress(); ended {
		t.Fatal("Close cut another owner's playback on the voice input, with none of its own audio left")
	}
	if err := <-written; err != nil {
		t.Fatalf("the other playback's write = %v", err)
	}
}
