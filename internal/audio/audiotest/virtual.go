package audiotest

import (
	"math"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
)

// VirtualCapture is a capture stream and a clock for the Mics a test opens
// (Use): the Mic takes its times from the capture's virtual clock and waits
// on it, so hours of capture run in seconds. The clock moves only when the
// Mic waits for frames (Wait) or the test moves it (Advance), as a writer that
// holds the Mic up would. From Delay after its Start the capture captures
// frames at Rate frames per second of the clock, without end, but for the
// audio it drops (Drop), and counts the frames it holds (AvailableToRead) only
// in whole steps of Step frames: Step 1 is a stream that counts each frame as
// it comes, a period's frames one that counts only whole periods, as ALSA's
// rate converter does. Frame k holds Value(k).
type VirtualCapture struct {
	// Rate is how many frames the capture captures in each second of the
	// clock: the Mic's sample rate for a capture clock as fast as the
	// system's, less for a slower one.
	Rate float64
	// Step is how many frames the capture counts at a time.
	Step int
	// Delay is how long after its Start the capture captures its first
	// frame, and StartTakes how long the Start call itself takes: the clock
	// moves on by it before Start returns, and Delay counts from then.
	Delay, StartTakes time.Duration
	// Waits is how long the nth Wait (from 0) waits, in place of the time
	// asked: a scheduler that runs the Mic late. Nil waits the time asked.
	Waits func(n int) time.Duration
	// Value is the sample frame k holds; int16(k+1) when nil.
	Value func(k int) int16
	// Packet, when set, is how often the capture adds what it captured to
	// its count, from its first frame on, as a USB card's driver adds whole
	// packets of about a millisecond: the count, and what a status read
	// shows, hold the frames captured by the last packet's end.
	Packet time.Duration

	mu    sync.Mutex
	now   time.Time
	runs  []run // since Start, oldest first
	taken int   // frames read since Start
	// started is when the last Start came, and looked when the first look
	// at the frames it holds came after it (AvailableToRead); zero for none.
	started, looked time.Time
	waits           int // Wait calls so far
	// late holds the count back below lateFrom until lateUntil (CountLate),
	// then below each of the lateSteps steps after it until lateBy after
	// that step's end (CountLateRun).
	lateFrom  int
	lateUntil time.Time
	lateSteps int
	lateBy    time.Duration
	// shown is a count a status read showed (ShowCount): the count is no
	// less until a later step's end passes it.
	shown int
	// window is the slice the Mics' reads fill (audio.UseInputStreams).
	window *[]int16
}

// run is audio the capture captured without a drop: the frames from first
// on, the first of them captured from at on.
type run struct {
	at    time.Time
	first int
}

// NewVirtualCapture is a VirtualCapture whose clock reads at, that captures
// rate frames a second and counts them step at a time. It captures from at,
// as if started then, until a Start starts it again.
func NewVirtualCapture(at time.Time, rate float64, step int) *VirtualCapture {
	return &VirtualCapture{Rate: rate, Step: step, now: at, runs: []run{{at: at}}}
}

// Use makes each Mic that t opens from now on, until t ends, read from c and
// take its times from c's clock (audio.UseInputStreams, audio.UseClock). t
// must not run in parallel with a test that opens a Mic.
func (c *VirtualCapture) Use(t testing.TB) { c.UseThrough(t, c) }

// UseThrough is Use with the Mics reading from s, a capture stream that
// reads its frames from c.
func (c *VirtualCapture) UseThrough(t testing.TB, s audio.InputStream) {
	t.Cleanup(audio.UseInputStreams(func(window *[]int16) audio.InputStream {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.window = window
		return s
	}))
	t.Cleanup(audio.UseClock(c))
}

// Now is the clock's time.
func (c *VirtualCapture) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Wait moves the clock on by d, unless stop is closed.
func (c *VirtualCapture) Wait(d time.Duration, stop <-chan struct{}) bool {
	select {
	case <-stop:
		return false
	default:
	}
	c.mu.Lock()
	if c.Waits != nil {
		d = c.Waits(c.waits)
	}
	c.waits++
	c.now = c.now.Add(d)
	c.mu.Unlock()
	return true
}

// Advance moves the clock on by d.
func (c *VirtualCapture) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// Drop makes the capture drop the next d of audio from now on, and report
// nothing: as a card that loses audio without an error, the frames it
// captures after the drop are numbered on from the last before it.
func (c *VirtualCapture) Drop(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.runs = append(c.runs, run{at: c.now.Add(d), first: c.capturedLocked()})
}

// Overrun drops the frames the capture holds and has not given, as a PCM
// that recovers from an overrun drops what the card held: the frames read
// next are numbered on from the last one read, and captured from now on.
func (c *VirtualCapture) Overrun() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(c.runs) > 1 && c.runs[len(c.runs)-1].first >= c.taken {
		c.runs = c.runs[:len(c.runs)-1]
	}
	c.runs = append(c.runs, run{at: c.now, first: c.taken})
	c.shown = min(c.shown, c.taken)
}

// CountLate makes the capture count the step that completes frame n-1, or
// the first it has not counted yet if it counted that one, d late, once: as a
// stream whose count is updated late, the count stays below that step until
// d after the step's last frame was captured. It gives the frames counted
// with that step.
func (c *VirtualCapture) CountLate(n int, d time.Duration) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lateFrom = max((n+c.Step-1)/c.Step*c.Step, c.countedLocked()+c.Step)
	c.lateUntil = c.capturedAtLocked(c.lateFrom).Add(d)
	c.lateSteps = 0
	return c.lateFrom
}

// CountLateRun is CountLate for steps steps in a row: the capture counts each
// of them d after its own last frame was captured. It gives the frames
// counted with the first.
func (c *VirtualCapture) CountLateRun(n, steps int, d time.Duration) int {
	from := c.CountLate(n, d)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lateSteps, c.lateBy = steps-1, d
	return from
}

// ShowCount makes the capture count every frame it has captured, now, once:
// as Linux updates a stream's count, which it otherwise moves at the end of
// each period, when a program asks for the stream's status (snd_pcm_status,
// or a read of its /proc/asound status file). The count stays there until
// the end of the step that holds it. It gives that count.
func (c *VirtualCapture) ShowCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.showLocked(c.now)
}

// ShowCountAt is ShowCount for a status read at at, no later than now: it
// counts the frames captured by at, which the Mic sees at its next look.
func (c *VirtualCapture) ShowCountAt(at time.Time) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if at.After(c.now) {
		at = c.now
	}
	return c.showLocked(at)
}

func (c *VirtualCapture) showLocked(at time.Time) int {
	c.shown = max(c.shown, c.capturedByLocked(c.packetLocked(at)))
	return c.shown
}

// packetLocked is the end of the last packet by at (Packet), or at.
func (c *VirtualCapture) packetLocked(at time.Time) time.Time {
	if c.Packet <= 0 || len(c.runs) == 0 || at.Before(c.runs[0].at) {
		return at
	}
	return c.runs[0].at.Add(at.Sub(c.runs[0].at) / c.Packet * c.Packet)
}

// Shown is the count the last ShowCount showed, until the Mic reads past it
// or the capture starts again; 0 for none.
func (c *VirtualCapture) Shown() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.shown
}

// Captured is when the capture's first n frames since its Start were all
// captured: when frame n-1 was.
func (c *VirtualCapture) Captured(n int) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.capturedAtLocked(n)
}

func (c *VirtualCapture) capturedAtLocked(n int) time.Time {
	r := c.runs[0]
	for _, next := range c.runs[1:] {
		if n <= next.first {
			break
		}
		r = next
	}
	return r.at.Add(c.duration(n - r.first))
}

// Taken is how many frames the Mic read since the capture's Start.
func (c *VirtualCapture) Taken() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.taken
}

// Counted is how many frames the capture counted since its Start.
func (c *VirtualCapture) Counted() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.countedLocked()
}

// Started is when the capture's last Start came, and Looked when the first
// look at the frames it holds came after it; zero for none.
func (c *VirtualCapture) Started() (started, looked time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.started, c.looked
}

func (c *VirtualCapture) Start() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.started, c.looked = c.now, time.Time{}
	c.now = c.now.Add(c.StartTakes)
	c.runs, c.taken = []run{{at: c.now.Add(c.Delay)}}, 0
	c.lateFrom, c.lateUntil, c.lateSteps, c.shown = 0, time.Time{}, 0, 0
	return nil
}

func (c *VirtualCapture) Stop() error  { return nil }
func (c *VirtualCapture) Close() error { return nil }

func (c *VirtualCapture) AvailableToRead() (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.looked.IsZero() {
		c.looked = c.now
	}
	return c.countedLocked() - c.taken, nil
}

func (c *VirtualCapture) Read() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readLocked(*c.window)
	return nil
}

// ReadInto reads the next len(p) frames into p, as Read reads them into the
// Mic's window.
func (c *VirtualCapture) ReadInto(p []int16) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readLocked(p)
}

func (c *VirtualCapture) readLocked(p []int16) {
	for i := range p {
		k := c.taken + i
		if c.Value != nil {
			p[i] = c.Value(k)
		} else {
			p[i] = int16(k + 1)
		}
	}
	c.taken += len(p)
}

// countedLocked is how many frames the capture counted since its Start: the
// frames it captured, in whole steps.
func (c *VirtualCapture) countedLocked() int {
	n := c.capturedByLocked(c.packetLocked(c.now)) / c.Step * c.Step
	for c.lateSteps > 0 && !c.now.Before(c.lateUntil) {
		c.lateFrom += c.Step
		c.lateUntil = c.capturedAtLocked(c.lateFrom).Add(c.lateBy)
		c.lateSteps--
	}
	if n >= c.lateFrom && c.now.Before(c.lateUntil) {
		n = c.lateFrom - c.Step
	}
	return max(n, c.shown)
}

// capturedLocked is how many frames the capture captured since its Start.
func (c *VirtualCapture) capturedLocked() int { return c.capturedByLocked(c.now) }

// capturedByLocked is how many frames the capture captured since its Start
// by at.
func (c *VirtualCapture) capturedByLocked(at time.Time) int {
	n := 0
	for i, r := range c.runs {
		if at.Before(r.at) {
			break
		}
		n = r.first + c.frames(at.Sub(r.at))
		if i+1 < len(c.runs) {
			n = min(n, c.runs[i+1].first)
		}
	}
	return n
}

// whole reports whether Rate is a whole number of frames a second, which
// the capture counts exactly.
func (c *VirtualCapture) whole() bool { return c.Rate == math.Trunc(c.Rate) }

// frames is how many frames the capture captures in d.
func (c *VirtualCapture) frames(d time.Duration) int {
	if c.whole() {
		return int(int64(d) * int64(c.Rate) / int64(time.Second))
	}
	return int(float64(d) * c.Rate / float64(time.Second))
}

// duration is how long the capture takes to capture n frames.
func (c *VirtualCapture) duration(n int) time.Duration {
	if c.whole() {
		return time.Duration(int64(n) * int64(time.Second) / int64(c.Rate))
	}
	return time.Duration(math.Round(float64(n) * float64(time.Second) / c.Rate))
}
