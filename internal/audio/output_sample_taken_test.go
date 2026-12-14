package audio

import (
	"sync"
	"testing"
	"time"
)

// takenStream is a fakeStream that records when each write returned. The
// Output reads its stamp right after a write returns, so a time of write w
// lies from w's return to the start of write w+1.
type takenStream struct {
	*fakeStream
	mu      sync.Mutex
	returns []time.Time
}

func (s *takenStream) Write(frame []int16) error {
	err := s.fakeStream.Write(frame)
	s.mu.Lock()
	s.returns = append(s.returns, time.Now())
	s.mu.Unlock()
	return err
}

func (s *takenStream) returned() []time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Time(nil), s.returns...)
}

// TestSampleTakenIsWhenTheStreamTookItsFrame fails if SampleTaken gives a
// sample of 24 kHz audio, played on a 48 kHz stream, another time than the
// return of the write that carried the stream position the sample reaches
// (after the resampler's delay), on the clock of the Output's speech events,
// or if the time of the playback's last sample is not its speech end's At.
// Each marked sample is an impulse: the write that carries its response's
// peak is the write that took it. A sample not yet written, or past what the
// playback was given, has no time.
func TestSampleTakenIsWhenTheStreamTookItsFrame(t *testing.T) {
	stream := &takenStream{fakeStream: newFakeStream(48000)}
	out := NewOutput(OutputConfig{Open: func(string) (PlaybackStream, int, error) { return stream, 48000, nil }})
	t.Cleanup(func() { _ = out.Close() })
	ends := make(chan SpeechEvent, 4)
	out.OnSpeech(func(e SpeechEvent) {
		if !e.Started {
			ends <- e
		}
	})

	// 200 ms at 24 kHz. Each impulse's response peaks 30 or more stream
	// positions from a frame's edge, so its write is unambiguous.
	const n = 4800
	impulses := []int{0, 120, 239, 400, 1000, 2399, 3000, n - 1}
	samples := make([]int16, n)
	for _, k := range impulses {
		samples[k] = 16000
	}
	pb := out.Begin(InputVoice, "answer")
	if _, _, ok := pb.SampleTaken(0); ok {
		t.Fatal("a sample had a time before it was written")
	}
	ctx := testContext(t)
	if err := pb.WriteAll(ctx, pcm16Bytes(samples), AudioFormat{SampleRate: 24000, Channels: 1}); err != nil {
		t.Fatal(err)
	}
	if err := pb.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	var end SpeechEvent
	select {
	case end = <-ends:
	case <-time.After(5 * time.Second):
		t.Fatal("the speech did not end")
	}

	frames, returns := stream.played(), stream.returned()
	var played []int16
	for _, f := range frames {
		if len(f.samples) != 480 {
			t.Fatalf("a write of %d samples, want 480 (10 ms at 48 kHz)", len(f.samples))
		}
		played = append(played, f.samples...)
	}
	for _, k := range impulses {
		peakAt, peak := -1, 0
		for p := 2 * k; p < min(2*k+64, len(played)); p++ {
			if v := abs16(played[p]); v > peak {
				peakAt, peak = p, v
			}
		}
		if peak < 8000 {
			t.Fatalf("control: sample %d's impulse peaks at %d, want it heard on the stream", k, peak)
		}
		w := peakAt / 480 // the write that carried it, from 0
		at, mono, ok := pb.SampleTaken(int64(k))
		late := w+1 < len(frames) && !at.Before(frames[w+1].at)
		if !ok || w >= len(returns) || at.Before(returns[w]) || late || mono <= 0 {
			t.Errorf("SampleTaken(%d) = %v (mono %d, %t); its impulse peaks at stream position %d, in write %d, which returned at %v",
				k, at, mono, ok, peakAt, w, returns[min(w, len(returns)-1)])
		}
	}
	last, _, ok := pb.SampleTaken(n - 1)
	if !ok || !last.Equal(end.At) || end.Owner != "answer" {
		t.Errorf("the last sample was taken at %v (%t), its speech ended at %v (owner %v): want the same time", last, ok, end.At, end.Owner)
	}
	for _, k := range []int64{-1, n} {
		if at, _, ok := pb.SampleTaken(k); ok {
			t.Errorf("SampleTaken(%d) = %v, want none: the playback was given %d samples", k, at, n)
		}
	}
}

// TestASampleCutBeforeTheStreamTookItIsNotTaken fails if a Cancel that comes
// while the stream's first write waits leaves a time for a sample the stream
// never took: one the resampler held for the next frame, one still queued,
// or one past what was given. The samples in the waiting frame are taken once
// its write returns, and not before.
func TestASampleCutBeforeTheStreamTookItIsNotTaken(t *testing.T) {
	stream := newFakeStream(48000)
	stream.block = make(chan struct{})
	out := newTestOutput(t, OutputConfig{}, &fakeOpener{streams: []*fakeStream{stream}})
	pb := out.Begin(InputVoice, nil)
	written := make(chan error, 1)
	go func() {
		written <- pb.WriteAll(testContext(t), constant(24000, 100*time.Millisecond, 1000), AudioFormat{SampleRate: 24000, Channels: 1})
	}()
	stream.waitWriting(t)
	if _, _, ok := pb.SampleTaken(0); ok {
		t.Fatal("a sample in a frame whose write has not returned had a time")
	}
	out.Cancel(InputVoice)
	close(stream.block)
	waitFor(t, "the first frame's write to return", func() bool {
		_, _, ok := pb.SampleTaken(0)
		return ok
	})
	if err := <-written; err != nil && err != ErrCancelled {
		t.Fatal(err)
	}
	// The stream writes on, silence: the frame the dropped samples would have
	// landed in, and more, have been written, so a time they kept would show.
	waitFor(t, "four more frames to be written", func() bool { return len(stream.played()) >= 5 })
	// The first 10 ms frame takes samples 0 to 239; with the resampler's
	// delay of 32 stream positions, 0 to 223 land in it and 224 to 239 in the
	// next frame, which the Cancel dropped.
	for k, want := range map[int64]bool{0: true, 200: true, 223: true, 224: false, 235: false, 1000: false, 2399: false, 2400: false} {
		if _, _, ok := pb.SampleTaken(k); ok != want {
			t.Errorf("SampleTaken(%d) ok = %t, want %t", k, ok, want)
		}
	}
}

func abs16(v int16) int {
	if v < 0 {
		return -int(v)
	}
	return int(v)
}
