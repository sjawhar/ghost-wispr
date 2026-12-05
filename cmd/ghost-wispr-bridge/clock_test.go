package main

import (
	"sort"
	"sync"
	"testing"
	"time"
)

// fakeClock is a clock that moves only when a test moves it. After registers
// a waiter; Advance moves the time and fires each waiter whose time came, in
// time order. BlockUntil and WaitCalls let a test wait, in real time, for the
// code under test to reach its next wait.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []clockWaiter
	calls   int
}

type clockWaiter struct {
	at time.Time
	ch chan time.Time
}

// clockWaitLimit bounds every real-time wait of a test on the fake clock.
const clockWaitLimit = 10 * time.Second

func newFakeClock(now time.Time) *fakeClock { return &fakeClock{now: now} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.until(c.now.Add(d))
}

// Until waits for t itself, however far the clock moves between the
// caller's reading of it and this call.
func (c *fakeClock) Until(t time.Time) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.until(t)
}

// until registers a waiter for t, or fires at once when t has come; the
// caller holds mu.
func (c *fakeClock) until(t time.Time) <-chan time.Time {
	c.calls++
	ch := make(chan time.Time, 1)
	if !t.After(c.now) {
		ch <- c.now
		return ch
	}
	c.waiters = append(c.waiters, clockWaiter{at: t, ch: ch})
	return ch
}

// Advance moves the time forward by d and fires each waiter whose time is
// at or before the new time.
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	sort.SliceStable(c.waiters, func(i, j int) bool { return c.waiters[i].at.Before(c.waiters[j].at) })
	kept := c.waiters[:0]
	for _, w := range c.waiters {
		if w.at.After(c.now) {
			kept = append(kept, w)
			continue
		}
		w.ch <- c.now
	}
	c.waiters = kept
}

// Next gives the earliest time a waiter waits for.
func (c *fakeClock) Next() (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.waiters) == 0 {
		return time.Time{}, false
	}
	next := c.waiters[0].at
	for _, w := range c.waiters[1:] {
		if w.at.Before(next) {
			next = w.at
		}
	}
	return next, true
}

// WaitsBetween says whether a waiter waits for a time from lo to hi.
func (c *fakeClock) WaitsBetween(lo, hi time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, w := range c.waiters {
		if !w.at.Before(lo) && !w.at.After(hi) {
			return true
		}
	}
	return false
}

// Calls counts every call of After so far.
func (c *fakeClock) Calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

// BlockUntil waits until at least n waiters wait on the clock.
func (c *fakeClock) BlockUntil(t testing.TB, n int) {
	t.Helper()
	clockWaitFor(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return len(c.waiters) >= n
	}, "%d waiters on the fake clock", n)
}

// WaitCalls waits until After has been called at least n times in all.
func (c *fakeClock) WaitCalls(t testing.TB, n int) {
	t.Helper()
	clockWaitFor(t, func() bool { return c.Calls() >= n }, "%d calls of After", n)
}

func clockWaitFor(t testing.TB, cond func() bool, format string, args ...any) {
	t.Helper()
	deadline := time.Now().Add(clockWaitLimit)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("waited %v for "+format, append([]any{clockWaitLimit}, args...)...)
		}
		time.Sleep(time.Millisecond)
	}
}

// steppingClock is a fake clock that moves step forward right after each
// reading of it, as a loaded machine can between a caller's reading of the
// clock and the caller's wait. A wait for a time (Until) still ends at that
// time; a wait made as a span from a reading ends step late. It steps after
// every reading, not one chosen reading, so the step falls between the wait
// and whichever reading precedes it, however many readings the code makes
// before.
type steppingClock struct {
	*fakeClock
	step time.Duration
}

func (c *steppingClock) Now() time.Time {
	now := c.fakeClock.Now()
	c.Advance(c.step)
	return now
}

// The watcher's and the bridge's tests read each time bound off this clock,
// so a waiter must fire at its time and not before.
func TestFakeClockFiresEachWaiterAtItsTimeAndNotBefore(t *testing.T) {
	start := time.Date(2026, 12, 1, 17, 0, 0, 0, time.UTC)
	c := newFakeClock(start)
	late := c.After(30 * time.Second)
	early := c.After(10 * time.Second)
	if next, ok := c.Next(); !ok || !next.Equal(start.Add(10*time.Second)) {
		t.Fatalf("Next = %v %v, want the 10 s waiter", next, ok)
	}
	c.Advance(9 * time.Second)
	select {
	case <-early:
		t.Fatal("the 10 s waiter fired at 9 s")
	default:
	}
	c.Advance(time.Second)
	if got := <-early; !got.Equal(start.Add(10 * time.Second)) {
		t.Fatalf("the 10 s waiter fired with %v", got)
	}
	select {
	case <-late:
		t.Fatal("the 30 s waiter fired at 10 s")
	default:
	}
	c.Advance(20 * time.Second)
	<-late
	if c.Calls() != 2 {
		t.Fatalf("Calls = %d, want 2", c.Calls())
	}
	if !c.Now().Equal(start.Add(30 * time.Second)) {
		t.Fatalf("Now = %v", c.Now())
	}
}
