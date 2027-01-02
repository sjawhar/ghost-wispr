package voice

import (
	"fmt"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A timer of the loop that is due runs on its own goroutine. It can have the
// exchange or the conversation that it acts on in hand (weakly) and still wait for
// the loop's lock while something ends that one: a pause, a deletion, the shutdown.
// Stop does not stop it then. The tests here run each such timer after that end,
// and it must change nothing and set no timer.
//
// Two ways bring a timer there. heldTimers keeps back what a due timer runs, and
// the test holds the exchange, so that what runs later finds it, as a timer does
// that had it before the end. The quiet of an exchange and the check of an idle
// conversation ask the voice between two looks at the loop: the fake voice holds
// them there (pendingGate).

// timersSet counts the timers that r's loop sets from now on.
func timersSet(r *loopRig) *atomic.Int32 {
	var n atomic.Int32
	r.l.mu.Lock()
	defer r.l.mu.Unlock()
	after := r.l.after
	r.l.after = func(wait time.Duration, f func()) loopTimer {
		n.Add(1)
		return after(wait, f)
	}
	return &n
}

// heldAtPending advances r's clock by d, which makes a timer due that asks c for
// its pending work, and returns once it asks. finish lets it go on, and returns
// once it ran.
func heldAtPending(t *testing.T, r *loopRig, c *fakeTalk, d time.Duration) (finish func()) {
	t.Helper()
	asked := make(chan struct{})
	release := c.gate(func(g chan struct{}) { c.pendingGate, c.askedPending = g, asked })
	t.Cleanup(release)
	ran := make(chan struct{})
	go func() {
		defer close(ran)
		r.clock.Advance(d)
	}()
	waitFor(t, asked, "the timer to ask the voice for its pending work")
	return func() {
		t.Helper()
		release()
		waitFor(t, ran, "the timer to run")
	}
}

// The timer that writes an answer's late words holds none of them once they are
// dropped. It waits again when a word came after it was set (saidQuiet), and the
// loop then holds the exchange for that wait (settling). The dropped words reach no
// later session, and no wake. The control: nothing drops them, and it waits again.
func TestASettleTimerThatRunsLateKeepsNoDroppedWord(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name string
		drop func(*loopRig)
		rows bool // the record gets the words first, and only an open conversation drops them
	}{
		{"a closing gate", (*loopRig).closeGate, false},
		{"the mute button", func(r *loopRig) { r.l.Stop("Jabra button") }, false},
		{"its session is deleted", func(r *loopRig) {
			startSettles(r)
			r.setSession("")
			r.l.SessionsDeleted([]string{"sess-1"})
		}, false},
		{"a line of its session is deleted", func(r *loopRig) {
			startSettles(r)
			r.l.SegmentsDeleted("sess-1")
		}, true},
		{"the shutdown", func(r *loopRig) { r.l.Close() }, false},
		{"control: nothing drops it", nil, false},
	} {
		for _, open := range []bool{false, true} {
			if tc.rows && !open {
				continue
			}
			t.Run(fmt.Sprintf("%s/the conversation is open %v", tc.name, open), func(t *testing.T) {
				r, rec, c := lateAnswerRig(t, true, noSession)
				r.clock.KeepStopped()
				run := heldTimers(t, r, loopSaidSettle)
				sayUndecided(t, c, 3301, unboundAnswer)
				r.clock.Advance(loopSaidSettle / 2)
				sayUndecided(t, c, 3302, "One more word.") // the timer waits again for its quiet
				w, gone := weakTalk(r.talkOf(t, c))
				if !open {
					c.endEvents()
					eventually(t, "the conversation gone", r.noTalks)
				}
				r.clock.Advance(loopSaidSettle / 2)
				settling := func() (exs []*loopExchange) {
					r.l.mu.Lock()
					defer r.l.mu.Unlock()
					for ex := range r.l.settling {
						exs = append(exs, ex)
					}
					return exs
				}
				held := settling()
				if len(held) != 1 {
					t.Fatalf("control: %d exchanges wait for their late words, want 1", len(held))
				}
				if tc.drop == nil {
					run()
					if n := len(settling()); n != 1 {
						t.Errorf("%d exchanges wait for their late words, want the one whose timer waits again", n)
					}
					return
				}
				tc.drop(r)
				<-gone // a pause drops the words of an open conversation as it goes
				if n := len(settling()); n != 0 {
					t.Fatalf("control: %d exchanges wait for their late words after the drop, want none", n)
				}
				run()
				runtime.KeepAlive(held) // and no longer, so that the collector can have it below
				if n := len(settling()); n != 0 {
					t.Errorf("the late timer made the loop hold %d exchanges whose words were dropped", n)
				} else if reachable(r, func() int {
					if w.Value() != nil {
						return 1
					}
					return 0
				}) != 0 {
					t.Errorf("the conversation is still reachable %v after its words were dropped", testWait)
				}
				r.l.mu.Lock()
				closed := r.l.closed
				r.l.mu.Unlock()
				if closed || tc.rows {
					return
				}
				r.clock.Advance(loopSaidSettle) // what the late timer set, if anything, runs
				r.startSession("sess-2")
				openAnother(t, r, true).is(t, nil, false)
				drainRecord(t, r)
				if rows := rec.rows("said"); len(rows) != 0 {
					t.Errorf("the record holds the dropped words %+v", rows)
				}
				if n := r.count("answer_ready"); n != 0 {
					t.Errorf("%d answer sounds were queued, want none", n)
				}
			})
		}
	}
}

// The quiet of an exchange that a pause ended, while its timer asked the voice for
// its work, ends no later exchange and sets no timer. Someone spoke after the timer
// was due, so that it would wait again.
func TestAQuietTimerThatRunsLateLeavesAnEndedExchange(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := bubbleRig(t, lc.keeps, nil)
				c := r.wake("what is happening?")
				synctest.Wait()
				finish := heldAtPending(t, r, c, ExchangeQuietWait)
				r.hear("and what else?", true)
				r.closeGate()
				openAnother(t, r, lc.keeps)
				synctest.Wait() // the next exchange's own timers are set
				r.l.mu.Lock()
				open := r.l.ex
				r.l.mu.Unlock()
				set := timersSet(r)
				finish()
				if n := set.Load(); n != 0 {
					t.Errorf("the late timer set %d timers, want none", n)
				}
				r.l.mu.Lock()
				defer r.l.mu.Unlock()
				if open == nil || r.l.ex != open || open.ended {
					t.Error("the next exchange is no longer open")
				}
			})
		})
	}
}

// The check of an idle conversation, which asked the voice for its work, closes no
// conversation in which an exchange opened meanwhile, and sets no timer for it or
// for one that a pause closed.
func TestAnIdleCheckThatRunsLateLeavesAConversationInUse(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name    string
		pending int // the voice's answer, which would close it (0) or check again
		end     func(t *testing.T, r *loopRig)
		closed  bool
	}{
		{"a wake opens an exchange, its work done", 0, func(_ *testing.T, r *loopRig) { r.hear("Wispr, one more thing", true) }, false},
		{"a wake opens an exchange, work pending", 1, func(_ *testing.T, r *loopRig) { r.hear("Wispr, one more thing", true) }, false},
		{"a pause closes it, work pending", 1, func(_ *testing.T, r *loopRig) { r.closeGate() }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := bubbleRig(t, true, nil)
				c := r.wake("what is happening?")
				synctest.Wait()
				tk := r.talkOf(t, c)
				r.quiet()
				synctest.Wait()
				r.clock.Advance(loopIdleClose - time.Second)
				finish := heldAtPending(t, r, c, time.Second)
				c.setPending(tc.pending)
				tc.end(t, r)
				synctest.Wait() // the next exchange's own timers are set
				r.l.mu.Lock()
				inExchange := tk.inExchange
				r.l.mu.Unlock()
				if inExchange == tc.closed {
					t.Fatalf("control: the conversation is in an exchange %v", inExchange)
				}
				set := timersSet(r)
				finish()
				if n := set.Load(); n != 0 {
					t.Errorf("the late check set %d timers, want none", n)
				}
				r.l.mu.Lock()
				defer r.l.mu.Unlock()
				if tk.closing != tc.closed {
					t.Errorf("the conversation closes %v, want %v", tk.closing, tc.closed)
				}
			})
		})
	}
}

// The limit of an answer that waited for a start does nothing once a pause dropped
// the answer: it logs no second line, and it does not look for the start of another
// exchange, which that one's own events do. Those are all handled before the start
// settles (synctest), or one of them could take it.
func TestAStartLimitThatRunsLateLeavesOtherExchanges(t *testing.T) {
	runParallel(t)
	synctest.Test(t, func(t *testing.T) {
		r, _, c := lateAnswerRig(t, true, noSession, func(r *loopRig) { r.syncJournal = true })
		decide(t, r, c, OutcomeHeld, sayUndecided(t, c, 3301, unboundAnswer)...)
		tk := r.talkOf(t, c)
		run := heldTimers(t, r, loopIdleClose)
		c.endEvents()
		eventually(t, "the conversation gone", r.noTalks)
		r.clock.Advance(loopIdleClose)
		r.closeGate()
		wantLost(t, r, 1)
		openAnother(t, r, true)
		synctest.Wait()
		startSettles(r)
		bound := func() bool {
			r.l.mu.Lock()
			defer r.l.mu.Unlock()
			return r.l.ex == nil || r.l.ex.bound
		}
		if bound() {
			t.Fatal("control: no exchange is open, or it has its session before the late limit runs")
		}
		run()
		runtime.KeepAlive(tk)
		wantLost(t, r, 1)
		if bound() {
			t.Error("the late limit gave the open exchange its session")
		}
	})
}

// The timer that turns the waiting light off leaves it on for an answer that came
// after it was due.
func TestAWaitingLightTimerThatRunsLateLeavesTheNextLight(t *testing.T) {
	runParallel(t)
	r, _, _ := lateAnswerRig(t, true)
	run := heldTimers(t, r, heldFlashTime)
	light := r.l.cfg.Waiting.(*fakeWaitingLight)
	announce := func() {
		r.l.mu.Lock()
		defer r.l.unlock()
		r.l.announceHeldLocked("sess-1")
	}
	announce()
	r.clock.Advance(heldFlashTime)
	announce()
	run()
	if !light.lit() {
		t.Error("the late timer of the first answer turned the second one's light off")
	}
}

// The cap of a closing conversation makes its close happen at once, and does nothing
// for one that is gone. The control: one whose close is still under way.
func TestACloseCapThatRunsLateLeavesAConversationThatIsGone(t *testing.T) {
	runParallel(t)
	for _, gone := range []bool{false, true} {
		t.Run(fmt.Sprintf("it is gone %v", gone), func(t *testing.T) {
			r, _, c := lateAnswerRig(t, false)
			tk := r.talkOf(t, c)
			endClose := c.gate(func(g chan struct{}) { c.closeGate = g })
			t.Cleanup(endClose)
			r.l.mu.Lock()
			wait := tk.current().endedAt.Add(loopExchangeCap).Sub(r.l.now())
			r.l.mu.Unlock()
			run := heldTimers(t, r, wait)
			c.endEvents()
			<-tk.stopped // it closes, and its cap is set once mu is free
			r.l.mu.Lock()
			atOnce, cancel := 0, tk.refuseCancel
			tk.refuseCancel = func() { atOnce++; cancel() } // only closeNowLocked calls this one
			r.l.mu.Unlock()
			r.clock.Advance(wait)
			want := 1
			if gone {
				want = 0
				endClose()
				<-tk.gone
			}
			run()
			r.l.mu.Lock()
			defer r.l.mu.Unlock()
			if atOnce != want {
				t.Errorf("the late cap made the close happen at once %d times, want %d", atOnce, want)
			}
		})
	}
}
