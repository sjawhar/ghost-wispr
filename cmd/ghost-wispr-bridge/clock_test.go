package main

import (
	"context"
	"runtime"
	"sort"
	"sync"
	"testing"
	"time"
)

// fakeClock is a clock that moves only when a test moves it. After registers
// a waiter; Advance moves the time and fires each waiter whose time came, in
// time order. BlockUntil and WaitCalls let a test wait for the code under
// test to reach its next wait.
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

// clockWaitLimit bounds every wait of a test for something that must happen,
// in time that the test's process ran (clockRunning).
const clockWaitLimit = 10 * time.Second

func newFakeClock(now time.Time) *fakeClock { return &fakeClock{now: now} }

// clockTakes fails the test unless do, which nothing answers, ends exactly
// limit after it began. Call it in a testing/synctest bubble. On that clock a
// limit far too short still lets through every call that gets its answer, so
// no other test would see it.
func clockTakes(t *testing.T, limit time.Duration, do func(ctx context.Context)) {
	t.Helper()
	// The test's own end, for a call with no limit.
	ctx, cancel := context.WithTimeout(t.Context(), limit+time.Minute)
	defer cancel()
	began := time.Now()
	clockDo(t, limit+2*time.Minute, func() { do(ctx) }, "a call that gets no answer to end")
	if took := time.Since(began); took != limit {
		t.Fatalf("a call that gets no answer ended after %v; want %v", took, limit)
	}
}

// clockLimit is clockTakes for a call that ends with an error, which it must.
func clockLimit(t *testing.T, limit time.Duration, call func(ctx context.Context) error) {
	t.Helper()
	began := time.Now()
	clockTakes(t, limit, func(ctx context.Context) {
		if err := call(ctx); err == nil {
			t.Fatalf("a call that gets no answer ended with no error %v after it began; want an error after %v", time.Since(began), limit)
		}
	})
}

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
	began, ran := momentNow(), clockRunning{last: time.Now()}
	for !cond() {
		if ran.time() > clockWaitLimit {
			t.Fatalf("waited %v for "+format, append([]any{clockWaitLimit}, args...)...)
		}
		time.Sleep(time.Millisecond)
	}
	if took, over := tookOver(t, began, clockWaitLimit); over {
		t.Fatalf("waited %v, more than %v, for "+format, append([]any{took, clockWaitLimit}, args...)...)
	}
}

// clockRunning counts the time the test's process ran. The host can stop the
// whole process for seconds, the bridge and the test alike, so a wait of real
// time can end with nothing late. A wait that looks every few milliseconds
// and counts at most 50 ms for each look counts such a stop as one look, and
// a bridge that is late in full.
type clockRunning struct {
	last time.Time
	ran  time.Duration
}

// time gives the time the process ran until now; the caller looks often.
func (c *clockRunning) time() time.Duration {
	now := time.Now()
	c.ran += min(now.Sub(c.last), 50*time.Millisecond)
	c.last = now
	return c.ran
}

// clockRecv gives what comes on ch, and the zero value once ch is closed. It
// fails the test when nothing came while the process ran for limit
// (clockRunning), and in a bubble also when what came took the bridge longer than
// that (tookOver).
func clockRecv[T any](t testing.TB, ch <-chan T, limit time.Duration, format string, args ...any) T {
	t.Helper()
	began, ran := momentNow(), clockRunning{last: time.Now()}
	for {
		select {
		case v := <-ch:
			if took, over := tookOver(t, began, limit); over {
				t.Fatalf("waited %v, more than %v, for "+format, append([]any{took, limit}, args...)...)
			}
			return v
		case <-time.After(5 * time.Millisecond):
		}
		if ran.time() > limit {
			t.Fatalf("waited %v for "+format, append([]any{limit}, args...)...)
		}
	}
}

// clockDo runs do beside the test and waits for its end as clockRecv does.
// A do that never ends is left running, with the test failed.
func clockDo(t testing.TB, limit time.Duration, do func(), format string, args ...any) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		do()
	}()
	clockRecv(t, done, limit, format, args...)
}

// clockStops measures the longest time that the host stopped the process,
// from its call to the call of the func it gives, or to the end of a test that
// fails before that.
func clockStops(t testing.TB) (longest func() time.Duration) {
	quit, most := make(chan struct{}), make(chan time.Duration, 1)
	last, top := time.Now(), time.Duration(0) // here: a stop can come before the goroutine runs
	go func() {
		for running := true; running; {
			select {
			case <-quit:
				running = false
			case <-t.Context().Done():
				running = false
			case <-time.After(5 * time.Millisecond):
			}
			now := time.Now()
			last, top = now, max(top, now.Sub(last))
		}
		most <- top
	}()
	return func() time.Duration {
		close(quit)
		return <-most
	}
}

// A stop that comes before the goroutine of clockStops first runs counts too.
// On one thread that goroutine runs only once the test waits.
func TestClockStopsCountsFromItsCall(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	longest := clockStops(t)
	for began := time.Now(); time.Since(began) < 5*time.Millisecond; {
	}
	// A look halfway leaves half of the 5 ms on one side of it.
	if d := longest(); d < 2*time.Millisecond {
		t.Fatalf("clockStops counted %v of the 5 ms after its call, want 2 ms or more", d)
	}
}

// clockUnstopped runs do, and runs it again when the host stopped the process
// for a second or more under it (clockStops). It is for a do on real sockets
// with a limit on the wall clock, as probe_network's 2 s and 3 s: such a stop
// fails one that nothing else fails. What do found is judged after it,
// whatever it is: a do that ends the test itself does not run again.
func clockUnstopped(t testing.TB, do func()) {
	t.Helper()
	const runs = 5
	for range runs {
		longest := clockStops(t)
		do()
		if longest() < time.Second {
			return
		}
	}
	t.Fatalf("the host stopped the process for a second or more in each of %d runs", runs)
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
