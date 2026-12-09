package voice

import (
	"runtime"
	"testing"
	"time"
	"weak"
)

// TestEndedLoopExchangesAreNotKeptByTheirStoppedTimers fails if a timer the
// loop stopped, the quiet of an exchange or the check or cap of a talk, keeps
// an exchange that ended, or its talk once gone, reachable. The runtime keeps
// a stopped timer in its P's heap, its function with it, until the timer
// reaches the heap's head, a quarter of the heap's timers are stopped ones,
// or a timer's change makes it scan the heap (INFRA-1027, weakly). The test
// clock keeps every timer stopped before it ran, as Go's runtime may; the
// talk's cap, due two minutes after its exchange ended, is one of them. The
// fake voice keeps each conversation, and the fake function set each talk's
// act hooks: the test drops them, so that what remains is the loop's.
func TestEndedLoopExchangesAreNotKeptByTheirStoppedTimers(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, false, nil)
	r.clock.mu.Lock()
	r.clock.keeps = true
	r.clock.mu.Unlock()
	const exchanges = 4
	var exs []weak.Pointer[loopExchange]
	var talks []weak.Pointer[talk]
	for range exchanges {
		c := r.wake("what is happening?")
		r.l.mu.Lock()
		ex := r.l.ex
		tk := ex.talk
		r.l.mu.Unlock()
		exs, talks = append(exs, weak.Make(ex)), append(talks, weak.Make(tk))
		r.quiet()
		eventually(t, "the exchange's session to close", c.isClosed)
		eventually(t, "the exchange's talk to be gone", func() bool {
			r.l.mu.Lock()
			defer r.l.mu.Unlock()
			return tk.isGone && r.l.ex == nil
		})
	}
	r.clock.mu.Lock()
	stopped := len(r.clock.stopped)
	r.clock.mu.Unlock()
	if stopped < exchanges {
		t.Fatalf("control: the test clock kept %d stopped timers for %d exchanges", stopped, exchanges)
	}
	r.voice.mu.Lock()
	r.voice.talks = nil
	r.voice.mu.Unlock()
	alive := func() (n int) {
		runtime.GC()
		for i := range exs {
			if exs[i].Value() != nil {
				n++
			}
			if talks[i].Value() != nil {
				n++
			}
		}
		return n
	}
	n := alive()
	for deadline := time.Now().Add(2 * time.Second); n != 0 && time.Now().Before(deadline); n = alive() {
		time.Sleep(10 * time.Millisecond)
	}
	runtime.KeepAlive(r)
	if n != 0 {
		t.Errorf("%d of %d ended exchanges and gone talks still reachable two seconds after, through %d stopped timers", n, 2*exchanges, stopped)
	}
}
