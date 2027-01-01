package voice

import (
	"context"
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
// fake voice keeps each conversation, and the fake function set each call and
// each talk's act hooks: the test drops them, so that what remains is the loop's. A call's
// HeardNow, which an open question holds, does not keep its exchange either.
func TestEndedLoopExchangesAreNotKeptByTheirStoppedTimers(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, false, nil)
	r.clock.KeepStopped()
	const exchanges = 4
	var exs []weak.Pointer[loopExchange]
	var talks []weak.Pointer[talk]
	var heard []func() string
	for range exchanges {
		c := r.wake("what is happening?")
		c.call(t, "c1", r.clock.Now())
		heard = append(heard, r.tools.waitRun(t).HeardNow)
		r.l.mu.Lock()
		ex := r.l.ex
		tk := ex.talk
		r.l.mu.Unlock()
		exs, talks = append(exs, weak.Make(ex)), append(talks, weak.Make(tk))
		r.endExchange()
		eventually(t, "the exchange's session to close", c.isClosed)
		eventually(t, "the exchange's talk to be gone", func() bool {
			r.l.mu.Lock()
			defer r.l.mu.Unlock()
			return tk.isGone && r.l.ex == nil
		})
	}
	kept := r.clock.Kept()
	if kept < exchanges {
		t.Fatalf("control: the test clock kept %d stopped timers for %d exchanges", kept, exchanges)
	}
	r.voice.mu.Lock()
	r.voice.talks = nil
	r.voice.mu.Unlock()
	r.tools.mu.Lock()
	r.tools.runs, r.tools.ctxs = nil, map[string]context.Context{}
	r.tools.mu.Unlock()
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
	for deadline := time.Now().Add(testWait); n != 0 && time.Now().Before(deadline); n = alive() {
		time.Sleep(10 * time.Millisecond)
	}
	runtime.KeepAlive(r)
	for _, said := range heard {
		if said() != "Wispr, what is happening?" {
			t.Errorf("HeardNow of an ended exchange is %q", said())
		}
	}
	if n != 0 {
		t.Errorf("%d of %d ended exchanges and gone talks still reachable %v after, through %d stopped timers", n, 2*exchanges, testWait, kept)
	}
}
