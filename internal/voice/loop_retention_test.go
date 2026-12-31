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
	r.clock.KeepStopped()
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
	kept := r.clock.Kept()
	if kept < exchanges {
		t.Fatalf("control: the test clock kept %d stopped timers for %d exchanges", kept, exchanges)
	}
	n := reachable(r, func() (n int) {
		for i := range exs {
			if exs[i].Value() != nil {
				n++
			}
			if talks[i].Value() != nil {
				n++
			}
		}
		return n
	})
	if n != 0 {
		t.Errorf("%d of %d ended exchanges and gone talks still reachable %v after, through %d stopped timers", n, 2*exchanges, testWait, kept)
	}
}

// reachable drops the fake voice's own list of conversations and counts what
// alive still finds of r's loop, which the collector has testWait to free.
func reachable(r *loopRig, alive func() int) int {
	r.voice.mu.Lock()
	r.voice.talks = nil
	r.voice.mu.Unlock()
	runtime.GC()
	n := alive()
	for deadline := time.Now().Add(testWait); n != 0 && time.Now().Before(deadline); n = alive() {
		time.Sleep(10 * time.Millisecond)
		runtime.GC()
	}
	runtime.KeepAlive(r)
	return n
}

// A gone conversation that the loop keeps for an answer that waits for a start is
// let go with that answer, and not only when its limit's timer runs. One that a
// pause closes is not kept at all.
func TestAConversationKeptForAStartIsLetGoWithItsAnswer(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name string
		open bool // the conversation is still open then
		do   func(*loopRig)
	}{
		{"it is recorded", false, func(r *loopRig) { r.startSession("sess-1") }},
		{"a pause drops it", false, (*loopRig).closeGate},
		{"a pause drops it as it closes the conversation", true, (*loopRig).closeGate},
		{"its session is deleted", false, func(r *loopRig) {
			r.setSession("sess-1")
			r.setSession("")
			r.l.SessionsDeleted([]string{"sess-1"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _, c := lateAnswerRig(t, true, noSession)
			decide(t, r, c, OutcomeHeld, sayUndecided(t, c, 3301, unboundAnswer)...)
			w := weak.Make(r.talkOf(t, c))
			if !tc.open {
				c.endEvents()
				eventually(t, "the conversation gone", r.noTalks)
				r.l.mu.Lock()
				kept := len(r.l.unstarted)
				r.l.mu.Unlock()
				if kept != 1 {
					t.Fatalf("control: the loop keeps %d gone conversations, want 1", kept)
				}
			}
			tc.do(r)
			eventually(t, "the conversation gone", r.noTalks)
			drainRecord(t, r)
			if reachable(r, func() int {
				if w.Value() != nil {
					return 1
				}
				return 0
			}) != 0 {
				t.Errorf("the conversation is still reachable %v after its answer went", testWait)
			}
		})
	}
}
