package main

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
)

// virtualClock is a timelineClock whose time moves only when drive moves it: from one timer's
// deadline to the next, and only once every goroutine the last deadline woke is done with it.
// A timer it fired must be re-armed or stopped (the feeder's, after it has written its buffer); a
// wake it fired (After: -burst's) must be followed by the session the wake opens; a function
// (AfterFunc: the tap's pacer) runs on drive's goroutine, so it is done when it returns; and a
// session opening must have started (gptlive's Open returns at session.started from GPT-Live's
// test server). So all that the feeder, the wake, the tap and a session's start make at an
// instant is made before the clock moves on, whatever the machine's load. Each session opened
// through voice gets its room audio from the clock, drained from the instrument's channel at each
// instant and stamped with it (virtualInput).
type virtualClock struct {
	mu       sync.Mutex
	start    time.Time
	now      time.Time
	seq      int
	timers   []*virtualTimer // armed
	fired    int             // timers fired and not re-armed or stopped since
	held     int             // wakes fired whose session has not begun to open
	starting int             // sessions opening and not yet started
	inputs   []*virtualInput // by session, in the order they opened
	drops    int             // frames a session's channel had no room for
}

// virtualTimer is a timer of a virtualClock: armed at at, or fired and not yet re-armed or
// stopped; wake marks an After, and fn an AfterFunc's function.
type virtualTimer struct {
	c                  *virtualClock
	ch                 chan time.Time
	fn                 func()
	at                 time.Time
	seq                int
	armed, fired, wake bool
}

// virtualInput is one session's room audio: in, the channel the instrument gives the session;
// out, the one the session reads; and each frame the clock drained from in into out, with the
// instant it did.
type virtualInput struct {
	in     <-chan audio.Frame
	out    chan audio.Frame
	frames []virtualFrame
	closed bool
}

// virtualFrame is one frame a session was given: when, on the virtual clock since it began, how
// many samples it holds, and whether one of them is not zero.
type virtualFrame struct {
	at      time.Duration
	samples int
	sound   bool
}

func newVirtualClock() *virtualClock {
	start := time.Unix(1_000_000_000, 0)
	return &virtualClock{start: start, now: start}
}

func (c *virtualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *virtualClock) NewTimer(d time.Duration) timelineTimer {
	t := &virtualTimer{c: c, ch: make(chan time.Time, 1)}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.armLocked(t, d)
	return t
}

func (c *virtualClock) After(d time.Duration) <-chan time.Time {
	t := &virtualTimer{c: c, ch: make(chan time.Time, 1), wake: true}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.armLocked(t, d)
	return t.ch
}

func (c *virtualClock) AfterFunc(d time.Duration, f func()) interface{ Stop() bool } {
	t := &virtualTimer{c: c, fn: f}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.armLocked(t, d)
	return t
}

func (c *virtualClock) armLocked(t *virtualTimer, d time.Duration) {
	t.at, t.seq, t.armed = c.now.Add(max(d, 0)), c.seq, true
	c.seq++
	if !slices.Contains(c.timers, t) {
		c.timers = append(c.timers, t)
	}
}

func (t *virtualTimer) Chan() <-chan time.Time { return t.ch }

func (t *virtualTimer) Reset(d time.Duration) bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := t.armed
	t.clearLocked()
	t.c.armLocked(t, d)
	return was
}

func (t *virtualTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := t.armed
	t.armed = false
	t.c.timers = slices.DeleteFunc(t.c.timers, func(o *virtualTimer) bool { return o == t })
	t.clearLocked()
	return was
}

// clearLocked takes back a firing the timer's owner has not read, as a time.Timer's Reset and Stop
// do, and counts its owner done with the last one.
func (t *virtualTimer) clearLocked() {
	if t.ch != nil {
		select {
		case <-t.ch:
		default:
		}
	}
	if t.fired {
		t.fired = false
		t.c.fired--
	}
}

// fireNext moves the clock to the earliest armed deadline and fires the one timer at it: a
// feeder's or the tap's before a wake at the same instant, as the microphone's buffer due then is
// in the ring when the wake replays it; else the one armed first. An AfterFunc's function runs
// here, with the clock's lock released, as the tap's pacer takes the tap's lock and the tap's
// writes take the clock's. It returns false when no timer is armed.
func (c *virtualClock) fireNext() bool {
	c.mu.Lock()
	if len(c.timers) == 0 {
		c.mu.Unlock()
		return false
	}
	t := slices.MinFunc(c.timers, func(a, b *virtualTimer) int {
		switch {
		case !a.at.Equal(b.at):
			return a.at.Compare(b.at)
		case a.wake && !b.wake:
			return 1
		case b.wake && !a.wake:
			return -1
		}
		return a.seq - b.seq
	})
	c.timers = slices.DeleteFunc(c.timers, func(o *virtualTimer) bool { return o == t })
	c.now = maxTime(c.now, t.at)
	t.armed = false
	switch {
	case t.fn != nil:
		c.mu.Unlock()
		t.fn()
		return true
	case t.wake:
		c.held++
	default:
		t.fired = true
		c.fired++
	}
	select {
	case t.ch <- c.now: // empty: Reset and Stop drain it, and only Reset arms a fired timer again
	default:
	}
	c.mu.Unlock()
	return true
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// next is how far the earliest armed deadline is from now, and whether a timer is armed.
func (c *virtualClock) next() (time.Duration, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.timers) == 0 {
		return 0, false
	}
	at := c.timers[0].at
	for _, t := range c.timers[1:] {
		if t.at.Before(at) {
			at = t.at
		}
	}
	return max(at.Sub(c.now), 0), true
}

// quiet is whether every timer fired has been re-armed or stopped, every wake fired has its
// session opening, and every session opening has started.
func (c *virtualClock) quiet() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fired == 0 && c.held == 0 && c.starting == 0
}

// drain moves every frame the instrument has given a session into the session's channel,
// stamped with the clock's instant, and closes the session's channel once the instrument's is.
func (c *virtualClock) drain() {
	c.mu.Lock()
	defer c.mu.Unlock()
	at := c.now.Sub(c.start)
	for _, in := range c.inputs {
		for !in.closed {
			select {
			case f, ok := <-in.in:
				if !ok {
					in.closed = true
					close(in.out)
					continue
				}
				in.frames = append(in.frames, virtualFrame{at: at, samples: len(f.PCM), sound: slices.ContainsFunc(f.PCM, func(s int16) bool { return s != 0 })})
				select {
				case in.out <- f:
				default:
					c.drops++
				}
				continue
			default:
			}
			break
		}
	}
}

// drive runs the clock until done: it lets the goroutines the last deadline woke finish
// (draining the sessions' room audio meanwhile), then waits as long on the wall clock as the next
// deadline is away, divided by speed, and fires it. A deadline's goroutines that are not done
// within 30 s fail the test.
func (c *virtualClock) drive(t *testing.T, done <-chan struct{}, speed int) {
	pause := time.NewTimer(0)
	defer pause.Stop()
	sleep := func(d time.Duration) bool {
		pause.Reset(d)
		select {
		case <-pause.C:
			return true
		case <-done:
			return false
		}
	}
	for {
		for settle := time.Now().Add(30 * time.Second); ; {
			c.drain()
			if c.quiet() {
				c.drain()
				break
			}
			if time.Now().After(settle) {
				t.Errorf("the virtual clock's goroutines were not done with its instant %v within 30 s", c.Now().Sub(c.start))
				return
			}
			if !sleep(100 * time.Microsecond) {
				return
			}
		}
		d, armed := c.next()
		if !armed {
			d = time.Millisecond * time.Duration(speed)
		}
		if !sleep(d / time.Duration(speed)) {
			return
		}
		if armed {
			c.fireNext()
		}
	}
}

// backends is b with every session's voice given its room audio through the clock (voice).
func (c *virtualClock) backends(b timelineBackends) timelineBackends {
	inner := b.voice
	b.voice = func(trace func(gptlive.TraceEvent)) (voice.Voice, error) {
		v, err := inner(trace)
		if err != nil {
			return nil, err
		}
		return c.voice(v), nil
	}
	return b
}

// voice is v with each session's room audio given through the clock (virtualVoice).
func (c *virtualClock) voice(v voice.Voice) voice.Voice { return &virtualVoice{Voice: v, c: c} }

// virtualVoice is a voice whose sessions read their room audio from the clock: its Open gives the
// session a channel of the clock's (virtualInput) in place of the instrument's, counts every wake
// fired done, as the session it opens is opening, and holds the clock until the session has
// started or failed to.
type virtualVoice struct {
	voice.Voice
	c *virtualClock
}

func (v *virtualVoice) Open(ctx context.Context, start *voice.Start) (voice.Conversation, error) {
	in := &virtualInput{in: start.Audio, out: make(chan audio.Frame, 1<<12)}
	v.c.mu.Lock()
	v.c.inputs = append(v.c.inputs, in)
	v.c.held = 0
	v.c.starting++
	v.c.mu.Unlock()
	defer func() {
		v.c.mu.Lock()
		v.c.starting--
		v.c.mu.Unlock()
	}()
	s := *start
	s.Audio = in.out
	return v.Voice.Open(ctx, &s)
}

// sessions is each session's frames, in the order the sessions opened, and how many frames no
// session had room for.
func (c *virtualClock) sessions() (frames [][]virtualFrame, drops int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, in := range c.inputs {
		frames = append(frames, slices.Clone(in.frames))
	}
	return frames, c.drops
}

// virtualInstant is the sound a session was given at one instant of the virtual clock: how many
// samples of frames with sound.
type virtualInstant struct {
	at    time.Duration
	sound int
}

func (in virtualInstant) String() string { return fmt.Sprintf("%v: %d", in.at, in.sound) }

// soundInstants is frames' instants with sound, in order, each with the samples of its frames
// with sound.
func soundInstants(frames []virtualFrame) []virtualInstant {
	var out []virtualInstant
	for _, f := range frames {
		if !f.sound {
			continue
		}
		if len(out) > 0 && out[len(out)-1].at == f.at {
			out[len(out)-1].sound += f.samples
			continue
		}
		out = append(out, virtualInstant{at: f.at, sound: f.samples})
	}
	return out
}
