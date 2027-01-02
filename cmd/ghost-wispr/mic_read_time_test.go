package main

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// readTimes is a writer behind the capture gate that records when the gate
// marked a buffer captured, which for a microphone that does not say is its
// read, and when it wrote it.
type readTimes struct {
	marked, wrote time.Time
}

func (r *readTimes) markCaptured(at time.Time) { r.marked = at }

func (r *readTimes) Write(p []byte) (int, error) {
	r.wrote = time.Now()
	return len(p), nil
}

// TestTheMicrophonesReadTimeIsMarkedBeforeTheLightCheck fails if the capture
// gate marks a buffer's read time only after it read the light back: a slow
// read of the light then made every word in the buffer look said later, and
// the voice took the end of the question it answers for talk-over.
func TestTheMicrophonesReadTimeIsMarkedBeforeTheLightCheck(t *testing.T) {
	runParallel(t)
	capture := newCaptureGate(nil, nil, nil)
	var lightAt time.Time
	capture.checkLight = func() { lightAt = time.Now(); time.Sleep(300 * time.Millisecond) } // a slow read of the light
	dst := &readTimes{}
	if _, err := capture.Writer(dst).Write(make([]byte, 320)); err != nil {
		t.Fatal(err)
	}
	if lightAt.IsZero() {
		t.Fatal("control: the gate did not read the light")
	}
	if dst.marked.IsZero() || dst.marked.After(lightAt) {
		t.Fatalf("the buffer was marked read at %v, after the light's read began at %v", dst.marked.Format(time.StampMicro), lightAt.Format(time.StampMicro))
	}
}

// TestTheGateTimesNoBufferLaterThanItsRead fails if the capture gate passes
// on a capture time later than now: a microphone that gave a buffer a time in
// the future would time its words, and its audio for the voice, after they
// were heard. The gate takes the time it read the buffer instead.
func TestTheGateTimesNoBufferLaterThanItsRead(t *testing.T) {
	runParallel(t)
	capture := newCaptureGate(nil, nil, nil)
	capture.checkLight = func() {}
	dst := &readTimes{}
	read := time.Now()
	if _, err := audio.WriteCaptured(capture.Writer(dst), make([]byte, 320), read.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if dst.wrote.IsZero() {
		t.Fatal("control: the gate did not pass the buffer on")
	}
	if dst.marked.Before(read) || dst.marked.After(dst.wrote) {
		t.Fatalf("a buffer timed an hour from now was marked captured at %v, want its read, between %v and %v", dst.marked.Format(time.StampMicro), read.Format(time.StampMicro), dst.wrote.Format(time.StampMicro))
	}
}

// TestTheMicLoopsWriterGivesTheLiveClientTheReadTime fails if the mic loop
// startMicMonitoring starts does not take the microphone's read time to the
// live client, which times each word by it
// (transcribe.ResilientClient.CapturedAt). The gate marks a buffer read as it
// comes, before it reads the light back, which takes 200 ms here: a word
// timed by the buffer's write comes out at least 200 ms late.
func TestTheMicLoopsWriterGivesTheLiveClientTheReadTime(t *testing.T) {
	runParallel(t)
	rc := transcribe.NewResilientClient(t.Context(), nil, transcribe.ResilientConfig{SampleRate: 16000}, nil, nil)
	capture := newCaptureGate(nil, nil, nil)
	var lightAt time.Time
	capture.checkLight = func() { lightAt = time.Now(); time.Sleep(200 * time.Millisecond) } // a slow read of the light
	mic, _ := startScriptedMicLoop(t, capture, rc, nil)
	sent := time.Now()
	if err := mic.write(t, make([]byte, 16000/4*2)); err != nil { // 250 ms of audio
		t.Fatal(err)
	}
	if lightAt.IsZero() {
		t.Fatal("control: the gate did not read the light")
	}
	// A word halfway through the buffer was said 125 ms before its read,
	// which the gate marked between the chunk's send and the light's read.
	at, _, ok := rc.CapturedAt(125 * time.Millisecond)
	earliest, latest := sent.Add(-125*time.Millisecond), lightAt.Add(-125*time.Millisecond)
	if !ok || at.Before(earliest) || at.After(latest) {
		t.Fatalf("a word halfway through the buffer captured at %v (%v), want between %v and %v", at.Format(time.StampMicro), ok, earliest.Format(time.StampMicro), latest.Format(time.StampMicro))
	}
}

// TestTheMicLoopsWriterGivesTheTapTheReadTime fails if the mic loop
// startMicMonitoring starts does not take the microphone's read time to the
// voice's tap, which starts at the wake word by it (voice.Tap.OpenFrom). The
// gate reads the light back between the read and the write, which takes 200 ms
// here: a tap that times its audio by the write would replay those 200 ms from
// before the time asked.
func TestTheMicLoopsWriterGivesTheTapTheReadTime(t *testing.T) {
	runParallel(t)
	rc := transcribe.NewResilientClient(t.Context(), nil, transcribe.ResilientConfig{SampleRate: 16000}, nil, nil)
	capture := newCaptureGate(nil, nil, nil)
	var lightAt time.Time
	capture.checkLight = func() { lightAt = time.Now(); time.Sleep(200 * time.Millisecond) } // a slow read of the light
	tap := voice.NewTap()
	mic, _ := startScriptedMicLoop(t, capture, rc, tap)
	if err := mic.write(t, make([]byte, 16000/4*2)); err != nil { // 250 ms of audio
		t.Fatal(err)
	}
	if lightAt.IsZero() {
		t.Fatal("control: the gate did not read the light")
	}
	// The microphone read the buffer before the light's read began: none of
	// its audio is from after it, and all of it is from the 250 ms before.
	if n := len(tap.OpenFrom(lightAt)); n != 0 {
		t.Errorf("the tap replayed %d frames from after the microphone's read of its only buffer", n)
	}
	if n := len(tap.OpenFrom(lightAt.Add(-time.Minute))); n != 1 {
		t.Errorf("control: the tap replayed %d buffers from the last minute, want its one", n)
	}
}

// countingTap counts the bytes written to the voice's tap.
type countingTap struct {
	mu sync.Mutex
	n  int
}

func (c *countingTap) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n += len(p)
	return len(p), nil
}

// TestTheMicLoopsWriterDropsTheTapCopyOfAWriteAPauseMadeOld fails if the mic
// loop startMicMonitoring starts does not pass the capture gate's closing
// count of each write on to the voice's tap: a write the gate let in before a
// pause and a resume, still under way when they came, reached the tap after
// its reset (Sol's review of #133 at 0dfeaad found that the wrapper that
// marks each buffer's time, captureTimedWriter, could drop the count and
// still pass the other tests). The control's write sees no closing, and
// reaches the tap.
func TestTheMicLoopsWriterDropsTheTapCopyOfAWriteAPauseMadeOld(t *testing.T) {
	for _, paused := range []bool{false, true} {
		t.Run(fmt.Sprintf("a pause and resume during the write %v", paused), func(t *testing.T) {
			rc := transcribe.NewResilientClient(t.Context(), nil, transcribe.ResilientConfig{SampleRate: 16000}, nil, nil)
			capture := newCaptureGate(nil, nil, nil)
			if paused {
				capture.checkLight = func() { // a pause and a resume, while the write is under way
					capture.mu.Lock()
					capture.closings++
					capture.mu.Unlock()
				}
			}
			tap := &countingTap{}
			mic, _ := startScriptedMicLoop(t, capture, rc, tap)
			if err := mic.write(t, make([]byte, 320)); err != nil {
				t.Fatal(err)
			}
			tap.mu.Lock()
			got := tap.n
			tap.mu.Unlock()
			if want := map[bool]int{false: 320, true: 0}[paused]; got != want {
				t.Fatalf("the tap took %d bytes of the write, want %d", got, want)
			}
		})
	}
}
