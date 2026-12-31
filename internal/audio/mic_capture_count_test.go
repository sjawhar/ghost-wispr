package audio_test

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/audio/audiotest"
)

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
					case off < 0 || off > near:
						t.Errorf("buffer %d, read %v after its last frame was captured, timed %v after it, want 0 to %v", i, b.came.Sub(captured), off, near)
					case b.captured.After(b.came):
						t.Errorf("buffer %d timed %v after it came", i, b.captured.Sub(b.came))
					}
				}
				t.Logf("each buffer timed after its last frame was captured by %v", offs)
			})
		}
	}
}
