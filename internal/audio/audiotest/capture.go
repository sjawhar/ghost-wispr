package audiotest

import (
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
)

// Capture is a capture stream for the Mics a test opens (Use), in place of a
// microphone. From its Start it captures one frame each 1/rate s, in real
// time, up to a set number of frames; frame k is sample k+1, so a test can
// tell which audio a listener got. Samples are int16, so the values wrap
// after 32767 frames (about 2 s at 16 kHz): a test that tells frames apart
// by value reads fewer. It counts the frames it holds
// (AvailableToRead) only in whole steps of step frames: step 1 is a stream
// that counts each frame as it comes, a period's frames one that counts only
// whole periods, as ALSA's rate converter does. Its clock starts so that the
// first frames it counts were captured as the Mic first looks for them: the
// Mic times those right, whatever the phase between its looks and the steps,
// so a test sees what a hold of the Mic's writer does to the times of the
// buffers after it.
type Capture struct {
	rate, step, frames int
	slow               int // millionths its clock runs slower than the system's (RunSlow)

	mu      sync.Mutex
	window  *[]int16
	start   time.Time // when the capture of frame 0 began
	counted bool      // AvailableToRead counted a frame since Start
	taken   int       // frames Read took
}

// NewCapture is a Capture of frames frames at rate frames per second that
// counts them step at a time.
func NewCapture(rate, step, frames int) *Capture {
	return &Capture{rate: rate, step: step, frames: frames}
}

// RunSlow makes c's clock run ppm millionths slower than the system's, as a
// sound card's clock can: c then captures rate×(1−ppm/10⁶) frames each
// second of the system's clock. Call it before Use.
func (c *Capture) RunSlow(ppm int) {
	c.slow = ppm
}

// Use makes each Mic that t opens from now on, until t ends, read from c
// (audio.UseInputStreams). t must not run in parallel with a test that opens
// a Mic.
func (c *Capture) Use(t testing.TB) {
	t.Cleanup(audio.UseInputStreams(func(window *[]int16) audio.InputStream {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.window = window
		return c
	}))
}

// Captured is when c's first n frames were all captured: when frame n-1 was.
func (c *Capture) Captured(n int) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.start.Add(c.duration(n))
}

func (c *Capture) duration(n int) time.Duration {
	if c.slow == 0 {
		return time.Duration(n) * time.Second / time.Duration(c.rate)
	}
	return time.Duration(float64(n) * float64(time.Second) / c.slowRate())
}

// slowRate is how many frames c captures each second of the system's clock.
func (c *Capture) slowRate() float64 {
	return float64(c.rate) * (1 - float64(c.slow)/1e6)
}

// capturedLocked is how many frames c captured by now.
func (c *Capture) capturedLocked(now time.Time) int {
	if c.slow == 0 {
		return min(int(now.Sub(c.start)*time.Duration(c.rate)/time.Second), c.frames)
	}
	return min(int(float64(now.Sub(c.start))*c.slowRate()/float64(time.Second)), c.frames)
}

func (c *Capture) Start() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.start, c.counted, c.taken = time.Now(), false, 0
	return nil
}

func (c *Capture) Stop() error  { return nil }
func (c *Capture) Close() error { return nil }

func (c *Capture) AvailableToRead() (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if !c.counted {
		if c.capturedLocked(now) < c.step {
			return 0, nil
		}
		c.start, c.counted = now.Add(-c.duration(c.step)), true
	}
	return c.capturedLocked(now)/c.step*c.step - c.taken, nil
}

func (c *Capture) Read() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range *c.window {
		(*c.window)[i] = int16(c.taken + i + 1)
	}
	c.taken += len(*c.window)
	return nil
}
