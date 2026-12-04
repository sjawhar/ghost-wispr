package audio

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestPlaybackSpeechTracksRenewalBeforeCallbackDelivery(t *testing.T) {
	stream := newFakeStream(24000)
	out := newTestOutput(t, OutputConfig{}, &fakeOpener{streams: []*fakeStream{stream}})
	events := make(chan SpeechEvent, 16)
	out.OnSpeech(func(event SpeechEvent) { events <- event })
	next := func(started bool) SpeechEvent {
		t.Helper()
		select {
		case event := <-events:
			if event.Started != started {
				t.Fatalf("speech event = %+v, want Started=%t", event, started)
			}
			return event
		case <-time.After(5 * time.Second):
			t.Fatal("no Output speech callback")
			return SpeechEvent{}
		}
	}
	pb := out.Begin(InputVoice, uint64(1))
	if generation, played, ended := pb.SpeechProgress(); generation != 0 || played != 0 || ended {
		t.Fatalf("unwritten playback speech = %d played=%v ended=%t", generation, played, ended)
	}
	write := func() {
		t.Helper()
		if err := pb.Write(testContext(t), pcm16Bytes([]int16{1000, 1000}), AudioFormat{SampleRate: 24000, Channels: 1}); err != nil {
			t.Fatal(err)
		}
	}
	write()
	first := next(true)
	if generation, _, ended := pb.SpeechProgress(); generation != first.Speech || generation == 0 || ended {
		t.Fatalf("first playback speech = %d ended=%t, want %d still valid", generation, ended, first.Speech)
	}
	next(false)
	// The same valid Playback can carry a later physical speech. Reading its
	// generation must not depend on the consumer processing either callback.
	write()
	second := next(true)
	if generation, _, ended := pb.SpeechProgress(); generation != second.Speech || generation == first.Speech || ended {
		t.Fatalf("renewed playback speech = %d ended=%t, want %d after %d still valid", generation, ended, second.Speech, first.Speech)
	}
	next(false)
	if generation, played, ended := pb.SpeechProgress(); generation != second.Speech || played != 4*time.Second/24000 || ended {
		t.Fatalf("finished playback speech = %d played=%v ended=%t, want %d with four samples still valid", generation, played, ended, second.Speech)
	}
	out.Cancel(InputVoice)
	if generation, played, ended := pb.SpeechProgress(); generation != second.Speech || played != 4*time.Second/24000 || !ended {
		t.Fatalf("cancelled renewed playback speech = %d played=%v ended=%t, want %d with four samples ended", generation, played, ended, second.Speech)
	}
	other := out.Begin(InputVoice, uint64(2))
	if err := other.Write(testContext(t), pcm16Bytes([]int16{2000, 2000}), AudioFormat{SampleRate: 24000, Channels: 1}); err != nil {
		t.Fatal(err)
	}
	next(true)
	if generation, played, ended := pb.SpeechProgress(); generation != second.Speech || played != 4*time.Second/24000 || !ended {
		t.Fatalf("another owner changed old playback speech to %d played=%v ended=%t", generation, played, ended)
	}
}

// A queued reuse has no second speech callback if Cancel or a stream failure
// drops it before mixing. Its snapshot must still distinguish it from live audio.
func TestPlaybackSpeechProgressWhenQueuedRenewalEnds(t *testing.T) {
	for _, how := range []string{"control: live continuation", "cancel", "stream failure"} {
		t.Run(how, func(t *testing.T) {
			stream := &probeStream{fakeStream: newFakeStream(24000)}
			barrier := newProbeBarrier()
			var hold atomic.Bool
			stream.before = func(_ int, _ []int16) {
				if hold.Swap(false) {
					barrier.hold()
				}
			}
			out, start, events := probeOutputAt(t, stream, 24000)
			t.Cleanup(barrier.unblock)
			pb := out.Begin(InputVoice, uint64(1))
			format := AudioFormat{SampleRate: 24000, Channels: 1}
			frame := pcm16Bytes([]int16{1000, 1000})
			if err := pb.Write(testContext(t), frame, format); err != nil {
				t.Fatal(err)
			}
			start()
			first := probeVoiceEvent(t, events, true)
			probeVoiceEvent(t, events, false)
			hold.Store(true)
			probeWait(t, barrier.entered, "the silent write after the first speech")
			if err := pb.Write(testContext(t), frame, format); err != nil {
				t.Fatal(err)
			}
			if generation, played, ended := pb.SpeechProgress(); generation != first.Speech || played != 2*time.Second/24000 || ended {
				t.Fatalf("queued reuse: speech=%d played=%v ended=%t, want first speech with two samples still valid", generation, played, ended)
			}
			wantErr := ErrCancelled
			switch how {
			case "control: live continuation":
				barrier.unblock()
				second := probeVoiceEvent(t, events, true)
				probeVoiceEvent(t, events, false)
				if generation, played, ended := pb.SpeechProgress(); generation != second.Speech || generation == first.Speech || played != 4*time.Second/24000 || ended {
					t.Fatalf("live reuse: speech=%d played=%v ended=%t, want new speech with four samples still valid", generation, played, ended)
				}
				return
			case "cancel":
				out.Cancel(InputVoice)
			case "stream failure":
				wantErr = errors.New("test speaker disconnected")
				stream.mu.Lock()
				stream.writeErr = wantErr
				stream.mu.Unlock()
				barrier.unblock()
			}
			if err := pb.Drain(testContext(t)); !errors.Is(err, wantErr) {
				t.Fatalf("ended reuse Drain = %v, want %v", err, wantErr)
			}
			if generation, played, ended := pb.SpeechProgress(); generation != first.Speech || played != 2*time.Second/24000 || !ended {
				t.Fatalf("ended reuse: speech=%d played=%v ended=%t, want first speech with two samples ended", generation, played, ended)
			}
		})
	}
}
