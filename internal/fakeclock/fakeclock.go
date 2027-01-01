// Package fakeclock is a clock for tests whose time moves only when the test
// moves it (Advance). Advance runs each timer due by then, in order, on the
// test's goroutine, so the test, not how a loaded host schedules the code
// under test, decides when a timer fires. A Clock is a voice.LoopTime.
//
// Use it where a testing/synctest bubble cannot run the code: a bubble's
// clock stands still while a goroutine waits on a sync.Mutex or a socket, as
// a test that holds a lock of the code on purpose makes it wait.
//
// Once the test that made a clock has ended, nothing moves it: the clock then
// runs every timer still pending, and each timer set later at once, so that a
// wait on one, as a Close that a cleanup begins waits on its budget, ends
// with the test and not at the test binary's timeout.
package fakeclock

import (
	"slices"
	"sync"
	"testing"
	"time"
)

// Clock is a fake clock. Make one with New.
type Clock struct {
	mu       sync.Mutex
	now      time.Time
	timers   []*timer
	started  map[time.Duration]int
	keeps    bool
	kept     []*timer
	released bool // the test has ended: a timer runs as it is set
}

type timer struct {
	c    *Clock
	at   time.Time
	f    func()
	done bool
}

// New is a clock that reads start until t moves it, and that runs its timers
// once t has ended.
func New(t testing.TB, start time.Time) *Clock {
	c := &Clock{now: start, started: make(map[time.Duration]int)}
	t.Cleanup(c.release)
	return c
}

// Now is the clock's time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// AfterFunc runs f once the clock has moved d past now, on the goroutine that
// moves it, unless the timer is stopped first. A timer due at once runs at the
// next Advance. Once the clock's test has ended, f runs at once, on a goroutine
// of its own.
func (c *Clock) AfterFunc(d time.Duration, f func()) interface{ Stop() bool } {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &timer{c: c, at: c.now.Add(d), f: f}
	c.started[d]++
	if c.released {
		t.done = true
		go f()
		return t
	}
	c.timers = append(c.timers, t)
	return t
}

// Stop keeps the timer from running, and reports whether it did: false once
// the timer has run or been stopped.
func (t *timer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	active := !t.done
	t.done = true
	if active {
		t.c.timers = slices.DeleteFunc(t.c.timers, func(other *timer) bool { return other == t })
		if t.c.keeps {
			t.c.kept = append(t.c.kept, t)
		}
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
	c.runDueLocked(target)
	c.now = target
	c.mu.Unlock()
}

// release runs every timer still pending, as Advance would, and makes each
// timer set from then on run at once (AfterFunc).
func (c *Clock) release() {
	c.mu.Lock()
	c.released = true
	last := c.now
	for _, t := range c.timers {
		if t.at.After(last) {
			last = t.at
		}
	}
	c.runDueLocked(last)
	c.mu.Unlock()
}

// runDueLocked runs each timer due by target as Advance says. c.mu is held,
// and let go while a timer runs.
func (c *Clock) runDueLocked(target time.Time) {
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
	c.timers = slices.DeleteFunc(c.timers, func(t *timer) bool { return t.done })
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
