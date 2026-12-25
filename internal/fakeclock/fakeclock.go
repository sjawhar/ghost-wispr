// Package fakeclock is a clock for tests whose time moves only when the test
// moves it (Advance). Advance runs each timer due by then, in order, on the
// test's goroutine, so the test, not how a loaded host schedules the code
// under test, decides when a timer fires. A Clock is a voice.LoopTime.
//
// Use it where a testing/synctest bubble cannot run the code: a bubble's
// clock stands still while a goroutine waits on a sync.Mutex or a socket, as
// a test that holds a lock of the code on purpose makes it wait.
package fakeclock

import (
	"slices"
	"sync"
	"time"
)

// Clock is a fake clock. Make one with New.
type Clock struct {
	mu      sync.Mutex
	now     time.Time
	timers  []*timer
	started map[time.Duration]int
	keeps   bool
	kept    []*timer
}

type timer struct {
	c    *Clock
	at   time.Time
	f    func()
	done bool
}

// New is a clock that reads start until a test moves it.
func New(start time.Time) *Clock {
	return &Clock{now: start, started: make(map[time.Duration]int)}
}

// Now is the clock's time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// AfterFunc runs f once the clock has moved d past now, on the goroutine that
// moves it, unless the timer is stopped first. A timer due at once runs at the
// next Advance.
func (c *Clock) AfterFunc(d time.Duration, f func()) interface{ Stop() bool } {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &timer{c: c, at: c.now.Add(d), f: f}
	c.timers = append(c.timers, t)
	c.started[d]++
	return t
}

// Stop keeps the timer from running, and reports whether it did: false once
// the timer has run or been stopped.
func (t *timer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	active := !t.done
	t.done = true
	if active && t.c.keeps {
		t.c.kept = append(t.c.kept, t)
	}
	return active
}

// Advance moves the clock by d. It runs each timer due by then at its time,
// the clock reading that time: in the order they fall due, those due at one
// instant in the order they were set. A timer that one of them sets runs too
// if it falls due by then. No lock of the clock's is held while a timer runs.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	target := c.now.Add(d)
	for {
		var next *timer
		for _, t := range c.timers {
			if !t.done && !t.at.After(target) && (next == nil || t.at.Before(next.at)) {
				next = t
			}
		}
		if next == nil {
			break
		}
		next.done = true
		if next.at.After(c.now) {
			c.now = next.at
		}
		c.mu.Unlock()
		next.f()
		c.mu.Lock()
	}
	c.now = target
	c.timers = slices.DeleteFunc(c.timers, func(t *timer) bool { return t.done })
	c.mu.Unlock()
}

// Started is how many timers of d AfterFunc has set, stopped or not.
func (c *Clock) Started(d time.Duration) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.started[d]
}

// KeepStopped makes the clock keep each timer stopped before it ran, its
// function with it, as Go's runtime may keep a stopped timer in its heap.
func (c *Clock) KeepStopped() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.keeps = true
}

// Kept is how many stopped timers the clock keeps (KeepStopped).
func (c *Clock) Kept() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.kept)
}
