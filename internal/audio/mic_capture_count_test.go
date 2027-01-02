package audio_test

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/audio/audiotest"
)

// early is how far before its capture a Mic on an audiotest.Capture may time
// a buffer: the Mic takes the stream's start time before it starts the
// stream, as a card can start before the start call returns, so the time the
// call takes makes the times early by as much.
const early = audio.CaptureStepTolerance

// heldBuffer is one buffer as the writer behind a Mic got it: the capture
// time Stream gave it, zero for none, and when it came.
type heldBuffer struct {
	captured, came time.Time
}

// holdingWriter is a writer behind a Mic that holds its first write up for
// hold, as the mic loop's write can be held up, and hands each buffer's times
// to got.
type holdingWriter struct {
	hold time.Duration
	once sync.Once
	got  chan heldBuffer
}

func (w *holdingWriter) Write(p []byte) (int, error) { return w.WriteCaptured(p, time.Time{}) }

func (w *holdingWriter) WriteCaptured(p []byte, captured time.Time) (int, error) {
	w.got <- heldBuffer{captured: captured, came: time.Now()}
	w.once.Do(func() { time.Sleep(w.hold) })
	return len(p), nil
}

// TestMicStreamTimesTheBuffersAfterAHoldByTheirCapture fails if, after a
// hold of the writer, Stream times a buffer earlier than its last frame was
// captured, or more than a few ms later, whether the capture stream counts
// each frame as it comes or only whole 250 ms periods, as ALSA's rate
// converter does. The live transcription times its words by those times, and
// the voice's tap starts the replay at the wake word by them. Timed by the
// count alone, the buffer read after the hold on a stream that counts whole
// periods seemed captured as late as its read, up to a period late, since the
// stream did not yet count the frames it had captured after the last whole
// period.
func TestMicStreamTimesTheBuffersAfterAHoldByTheirCapture(t *testing.T) {
	const (
		frames  = 4000 // 250 ms at 16 kHz, as the unit's microphone reads
		buffers = 5
		near    = 5 * time.Millisecond
	)
	for _, hold := range []time.Duration{450 * time.Millisecond, 700 * time.Millisecond} {
		for _, count := range []struct {
			name string
			step int
		}{{"each frame", 1}, {"whole periods", frames}} {
			t.Run(fmt.Sprintf("held %v, a stream that counts %s", hold, count.name), func(t *testing.T) {
				// One buffer more than the test checks: a stream that counts
				// each frame shows, by the frames after a buffer, when its last
				// was captured.
				capture := audiotest.NewCapture(16000, count.step, (buffers+1)*frames)
				capture.Use(t)
				w := &holdingWriter{hold: hold, got: make(chan heldBuffer, buffers+1)}
				mic, err := audio.NewMic("", 16000, frames)
				if err != nil {
					t.Fatalf("NewMic: %v", err)
				}
				if err := mic.Start(); err != nil {
					t.Fatalf("Start: %v", err)
				}
				done := make(chan struct{})
				go func() {
					defer close(done)
					_ = mic.Stream(w)
				}()
				t.Cleanup(func() {
					_ = mic.Close()
					<-done
				})
				var got [buffers]heldBuffer
				for i := range got {
					select {
					case got[i] = <-w.got:
					case <-time.After(10 * time.Second):
						t.Fatalf("buffer %d was not written", i)
					}
				}
				if late := got[1].came.Sub(capture.Captured(2 * frames)); late < hold-250*time.Millisecond {
					t.Fatalf("control: the buffer after the held one came %v after its capture, want the hold's %v less a buffer's length", late, hold)
				}
				var offs []time.Duration
				for i, b := range got {
					captured := capture.Captured((i + 1) * frames)
					off := b.captured.Sub(captured)
					offs = append(offs, off.Round(10*time.Microsecond))
					switch {
					case b.captured.IsZero():
						t.Errorf("buffer %d came with no capture time", i)
					case off < -early || off > near:
						t.Errorf("buffer %d, read %v after its last frame was captured, timed %v after it, want %v to %v", i, b.came.Sub(captured), off, -early, near)
					case b.captured.After(b.came):
						t.Errorf("buffer %d timed %v after it came", i, b.captured.Sub(b.came))
					}
				}
				t.Logf("each buffer timed after its last frame was captured by %v", offs)
			})
		}
	}
}

// errEnough is what a stampingWriter returns to end a Stream.
var errEnough = errors.New("enough buffers")

// stampingWriter is a writer behind a Mic that keeps the capture time Stream
// gives each buffer and ends the Stream with errEnough at its nth buffer.
type stampingWriter struct {
	n   int
	got []time.Time
}

func (w *stampingWriter) Write(p []byte) (int, error) { return w.WriteCaptured(p, time.Time{}) }

func (w *stampingWriter) WriteCaptured(p []byte, captured time.Time) (int, error) {
	w.got = append(w.got, captured)
	if len(w.got) == w.n {
		return 0, errEnough
	}
	return len(p), nil
}

// streamBuffers runs one Stream of mic until it has written n buffers, and
// returns the capture time it gave each.
func streamBuffers(t *testing.T, mic *audio.Mic, n int) []time.Time {
	t.Helper()
	w := &stampingWriter{n: n}
	done := make(chan error, 1)
	go func() { done <- mic.Stream(w) }()
	select {
	case err := <-done:
		if !errors.Is(err, errEnough) {
			t.Fatalf("Stream: %v, want the writer's %v", err, errEnough)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("Stream did not write %d buffers in 10s", n)
	}
	return w.got
}

// TestMicStreamTimesTheBuffersAfterAReopenByTheirCapture fails if a Stream
// holds the times of its buffers to those of an earlier Stream. Stream times
// a buffer no later than a buffer's length after the buffer before, since
// the frames of one Stream run on without a gap. Between two Streams they do
// not: an overflow ends a Stream, and the frames captured until the mic
// loop opens the microphone again are lost. Held to the last buffer of the
// Stream before, the buffers after a reopen would be timed early by that
// gap, and the live transcription's word times with them.
func TestMicStreamTimesTheBuffersAfterAReopenByTheirCapture(t *testing.T) {
	const (
		frames = 4000 // 250 ms at 16 kHz, as the unit's microphone reads
		gap    = 300 * time.Millisecond
		near   = 5 * time.Millisecond
	)
	for _, count := range []struct {
		name string
		step int
	}{{"each frame", 1}, {"whole periods", frames}} {
		t.Run("a stream that counts "+count.name, func(t *testing.T) {
			// One buffer more than each Stream reads: a stream that counts
			// each frame shows, by the frames after a buffer, when its last
			// was captured.
			capture := audiotest.NewCapture(16000, count.step, 3*frames)
			capture.Use(t)
			mic, err := audio.NewMic("", 16000, frames)
			if err != nil {
				t.Fatalf("NewMic: %v", err)
			}
			t.Cleanup(func() { _ = mic.Close() })
			if err := mic.Start(); err != nil {
				t.Fatalf("Start: %v", err)
			}
			first := streamBuffers(t, mic, 2)
			time.Sleep(gap)
			// Open starts the capture stream again: its frames start again
			// from the open, and those of the gap are lost.
			if err := mic.Open(); err != nil {
				t.Fatalf("Open: %v", err)
			}
			second := streamBuffers(t, mic, 2)
			last := first[len(first)-1]
			// The control: held to the last buffer before the reopen, the
			// first after it would be timed more than near early.
			if after := capture.Captured(frames).Sub(last); after < 250*time.Millisecond+gap/2 {
				t.Fatalf("control: the first buffer after the reopen was captured %v after the time of the last before it, want more than a buffer's length and half the gap of %v", after, gap)
			}
			var offs []time.Duration
			for i, at := range second {
				captured := capture.Captured((i + 1) * frames)
				off := at.Sub(captured)
				offs = append(offs, off.Round(10*time.Microsecond))
				if at.IsZero() || off < -early || off > near {
					t.Errorf("buffer %d after the reopen timed %v after its last frame was captured, want %v to %v (the last buffer before the reopen was timed %v before that capture)", i, off, -early, near, captured.Sub(last))
				}
			}
			t.Logf("each buffer after the reopen timed after its last frame was captured by %v", offs)
		})
	}
}

// TestMicStreamTimesTheBuffersOfASlowCaptureClockByTheirCapture fails if
// Stream times a buffer earlier than its capture when the capture clock runs
// 0.05% slower than the system's, on a stream that counts each frame and is
// read on the system's time. At the nominal rate, each buffer of such a
// clock comes 0.125 ms later, against its capture, than the buffer before;
// a time held only to the buffer before plus a buffer's length drifts
// earlier than the capture for as long as the Stream runs. The looks' lower
// bound holds the times to the capture here, and the rate the Mic learns
// follows the clock.
func TestMicStreamTimesTheBuffersOfASlowCaptureClockByTheirCapture(t *testing.T) {
	const (
		frames  = 4000 // 250 ms at 16 kHz, as the unit's microphone reads
		buffers = 16   // 4 s: 1.9 ms of drift without the 0.1%
		near    = 5 * time.Millisecond
	)
	// One buffer more than the Stream reads: a stream that counts each frame
	// shows, by the frames after a buffer, when its last was captured.
	capture := audiotest.NewCapture(16000, 1, (buffers+1)*frames)
	capture.RunSlow(500) // 0.05%
	capture.Use(t)
	mic, err := audio.NewMic("", 16000, frames)
	if err != nil {
		t.Fatalf("NewMic: %v", err)
	}
	t.Cleanup(func() { _ = mic.Close() })
	if err := mic.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	times := streamBuffers(t, mic, buffers)
	if took, want := capture.Captured(buffers*frames).Sub(capture.Captured(frames)), time.Duration(buffers-1)*(250*time.Millisecond+100*time.Microsecond); took < want {
		t.Fatalf("control: the capture clock took %v for %d buffers, want at least %v (0.04%% slow)", took, buffers-1, want)
	}
	var offs []time.Duration
	for i, at := range times {
		captured := capture.Captured((i + 1) * frames)
		off := at.Sub(captured)
		offs = append(offs, off.Round(10*time.Microsecond))
		if at.IsZero() || off < -early || off > near {
			t.Errorf("buffer %d timed %v after its last frame was captured, want %v to %v", i, off, -early, near)
		}
	}
	t.Logf("each buffer timed after its last frame was captured by %v", offs)
}
