package audio

import (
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
	if generation, played := pb.SpeechProgress(); generation != 0 || played != 0 {
		t.Fatalf("unwritten playback speech = %d played=%v", generation, played)
	}
	write := func() {
		t.Helper()
		if err := pb.Write(testContext(t), pcm16Bytes([]int16{1000, 1000}), AudioFormat{SampleRate: 24000, Channels: 1}); err != nil {
			t.Fatal(err)
		}
	}
	write()
	first := next(true)
	if generation, _ := pb.SpeechProgress(); generation != first.Speech || generation == 0 {
		t.Fatalf("first playback speech = %d, want %d", generation, first.Speech)
	}
	next(false)
	// The same valid Playback can carry a later physical speech. Reading its
	// generation must not depend on the consumer processing either callback.
	write()
	second := next(true)
	if generation, _ := pb.SpeechProgress(); generation != second.Speech || generation == first.Speech {
		t.Fatalf("renewed playback speech = %d, want %d after %d", generation, second.Speech, first.Speech)
	}
	next(false)
	if generation, played := pb.SpeechProgress(); generation != second.Speech || played != 4*time.Second/24000 {
		t.Fatalf("finished playback speech = %d played=%v, want %d with four samples", generation, played, second.Speech)
	}
	other := out.Begin(InputVoice, uint64(2))
	if err := other.Write(testContext(t), pcm16Bytes([]int16{2000, 2000}), AudioFormat{SampleRate: 24000, Channels: 1}); err != nil {
		t.Fatal(err)
	}
	next(true)
	if generation, played := pb.SpeechProgress(); generation != second.Speech || played != 4*time.Second/24000 {
		t.Fatalf("another owner changed old playback speech to %d played=%v", generation, played)
	}
}
