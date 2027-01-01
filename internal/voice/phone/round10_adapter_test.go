package phone

import (
	"sync"
	"time"
)

// The watch's clock in round 10's tests (round10_test.go). The code before
// round 10 has no clock of the watch's own; this file's copy for that code
// moves the test's clock with time.

// r10Clock gives call c's watch a clock of the test's (Call.clock), which
// moves only when the test moves it, and returns its reading and the
// function that moves it on by d, firing each timer due by then in order.
func r10Clock(c *Call) (now func() time.Time, advance func(time.Duration)) {
	k := &r10FakeClock{at: time.Now()}
	c.mu.Lock()
	c.clock = k
	c.mu.Unlock()
	return k.now, k.advance
}

// r10FakeClock is a watchClock that moves only when advance moves it.
type r10FakeClock struct {
	mu     sync.Mutex
	at     time.Time
	timers []*r10Timer
}

// r10Timer is a timer of an r10FakeClock: f runs once due has come,
// unless it was stopped first.
type r10Timer struct {
	k             *r10FakeClock
	due           time.Time
	f             func()
	stopped, done bool
}

func (t *r10Timer) Stop() bool {
	t.k.mu.Lock()
	defer t.k.mu.Unlock()
	live := !t.stopped && !t.done
	t.stopped = true
	return live
}

func (k *r10FakeClock) now() time.Time {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.at
}

func (k *r10FakeClock) afterFunc(d time.Duration, f func()) watchTimer {
	k.mu.Lock()
	defer k.mu.Unlock()
	t := &r10Timer{k: k, due: k.at.Add(d), f: f}
	k.timers = append(k.timers, t)
	return t
}

// advance moves the clock on by d, and runs each timer due by then, the
// earliest first, with the clock at its due time; a timer one of them
// starts runs too when it is due by then.
func (k *r10FakeClock) advance(d time.Duration) {
	k.mu.Lock()
	end := k.at.Add(d)
	k.mu.Unlock()
	for {
		k.mu.Lock()
		var next *r10Timer
		for _, t := range k.timers {
			if !t.stopped && !t.done && !t.due.After(end) && (next == nil || t.due.Before(next.due)) {
				next = t
			}
		}
		if next == nil {
			k.at = end
			k.mu.Unlock()
			return
		}
		next.done = true
		if next.due.After(k.at) {
			k.at = next.due
		}
		k.mu.Unlock()
		// Without the clock's lock: the watch takes the call's.
		next.f()
	}
}
