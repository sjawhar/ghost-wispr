package audio

import (
	"testing"
	"time"
)

// stampedBuffer is one buffer as the writer behind a Mic got it: the capture
// time Stream gave it (WriteCaptured), zero when it gave none (Write), and
// when it came.
type stampedBuffer struct {
	captured, came time.Time
}

// stampedBuffers is a writer behind a Mic that hands each buffer's stamps to
// a channel.
type stampedBuffers chan stampedBuffer

func (b stampedBuffers) Write(p []byte) (int, error) { return b.WriteCaptured(p, time.Time{}) }

func (b stampedBuffers) WriteCaptured(p []byte, captured time.Time) (int, error) {
	b <- stampedBuffer{captured: captured, came: time.Now()}
	return len(p), nil
}

// next is the next buffer the mic wrote, within testMicWait.
func (b stampedBuffers) next(t *testing.T, i int) stampedBuffer {
	t.Helper()
	select {
	case s := <-b:
		if s.captured.IsZero() {
			t.Fatalf("buffer %d came with no capture time", i)
		}
		if s.captured.After(s.came) {
			t.Fatalf("buffer %d stamped as captured at %v, %v after it came", i, s.captured.Format(time.StampMicro), s.captured.Sub(s.came))
		}
		return s
	case <-time.After(testMicWait):
		t.Fatalf("buffer %d was not written within %v", i, testMicWait)
		return stampedBuffer{}
	}
}

// testMicWait bounds each wait for a Mic's buffer.
const testMicWait = 10 * time.Second

// TestMicStreamStampsEachBufferWithItsCaptureTime fails if Stream does not
// give each buffer the time its last frame was captured, which the live
// transcription times its words by and the voice's tap starts the replay
// by. After a hold, the capture stream holds several buffers, which Stream
// reads back to back: each must be stamped a buffer's length after the one
// before, the last as read, not all at about the same read time. A buffer
// read as soon as its last frame came keeps a stamp within a few ms of its
// read.
func TestMicStreamStampsEachBufferWithItsCaptureTime(t *testing.T) {
	const (
		frames = 4000 // 250 ms at 16 kHz, as the unit's microphone reads
		length = 250 * time.Millisecond
		slack  = 10 * time.Millisecond
	)
	t.Run("buffers held up in the device", func(t *testing.T) {
		written := make(stampedBuffers, 8)
		stream, _, _ := openHeldMic(t, frames, written)
		// The loop was held up for three buffers: the stream holds them all.
		stream.deliver(make([]int16, 3*frames)...)
		var got [3]stampedBuffer
		for i := range got {
			got[i] = written.next(t, i)
		}
		for i := 1; i < len(got); i++ {
			if gap := got[i].captured.Sub(got[i-1].captured); gap < length-slack || gap > length+slack {
				t.Errorf("buffers %d and %d, read %v apart, stamped %v apart, want %v: their capture times", i-1, i, got[i].came.Sub(got[i-1].came), gap, length)
			}
		}
		if last := got[len(got)-1]; last.came.Sub(last.captured) > slack {
			t.Errorf("the last buffer held, with nothing captured after it, stamped %v before it came, want within %v", last.came.Sub(last.captured), slack)
		}
		if _, _, _, misuse := stream.snapshot(); len(misuse) > 0 {
			t.Fatalf("capture stream misused: %v", misuse)
		}
	})
	t.Run("buffers read on time", func(t *testing.T) {
		written := make(stampedBuffers, 8)
		stream, _, _ := openHeldMic(t, frames, written)
		for i := range 3 {
			// The device delivers each buffer in two parts; the read of the
			// second completes it, with nothing captured after it.
			stream.deliver(make([]int16, frames/2)...)
			waitUntil(t, "Stream to read the first part", func() bool { held, _, _, _ := stream.snapshot(); return held == 0 })
			stream.deliver(make([]int16, frames/2)...)
			if s := written.next(t, i); s.came.Sub(s.captured) > slack {
				t.Errorf("buffer %d, read as its last frame came, stamped %v before it came, want within %v", i, s.came.Sub(s.captured), slack)
			}
		}
		if _, _, _, misuse := stream.snapshot(); len(misuse) > 0 {
			t.Fatalf("capture stream misused: %v", misuse)
		}
	})
}
