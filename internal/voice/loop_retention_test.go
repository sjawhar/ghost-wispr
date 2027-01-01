package voice

import (
	"fmt"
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
// pause or the shutdown closes is not kept at all. Nor is it kept by the loop's
// notes for the next wake (cutNotes), when the answer was not decided yet: those
// of an answer that is recorded go at that wake.
func TestAConversationKeptForAStartIsLetGoWithItsAnswer(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name string
		open bool // the conversation is still open then
		do   func(*loopRig)
	}{
		{"it is recorded", false, func(r *loopRig) {
			r.startSession("sess-1")
			r.clock.Advance(loopSaidSettle) // the timer that writes its late words
			r.startSession("sess-2")
			r.wake("is anyone there?")
		}},
		{"its limit passes", false, func(r *loopRig) { r.clock.Advance(loopIdleClose) }},
		{"a pause drops it", false, (*loopRig).closeGate},
		{"a pause drops it as it closes the conversation", true, (*loopRig).closeGate},
		{"the mute button drops it", false, func(r *loopRig) { r.l.Stop("Jabra button") }},
		{"its session is deleted", false, func(r *loopRig) {
			r.setSession("sess-1")
			r.setSession("")
			r.l.SessionsDeleted([]string{"sess-1"})
		}},
		{"the shutdown drops it", false, func(r *loopRig) { r.l.Close() }},
		{"the shutdown drops it as it closes the conversation", true, func(r *loopRig) { r.l.Close() }},
	} {
		for _, decided := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/decided %v", tc.name, decided), func(t *testing.T) {
				r, _, c := waitingRig(t, true, decided)
				w, gone := weakTalk(r.talkOf(t, c))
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
				<-gone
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
}

// weakTalk is tk, not kept, and its channel that closes as it is gone.
func weakTalk(tk *talk) (w weak.Pointer[talk], gone <-chan struct{}) { return weak.Make(tk), tk.gone }

// A pause leaves no word of a conversation that had no session: not in its
// exchanges, which wait to write them, and not in the notes for the next wake. So
// it is for an answer that waited, also when another conversation takes the next
// start before this one is gone, and for words that the room heard. The control:
// the voice turned off and on, which keeps the answer.
func TestAPauseLeavesNoWordSaidWithNoSession(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name string
		do   func(t *testing.T, r *loopRig, c *fakeTalk, keys []string)
		kept bool
	}{
		{"its close outlasts the next start", func(t *testing.T, r *loopRig, c *fakeTalk, _ []string) {
			closed := c.gate(func(g chan struct{}) { c.closeGate = g })
			r.closeGate()
			openAnother(t, r, true)
			r.startSession("sess-1")
			closed()
		}, false},
		{"the room heard it after a wake", func(t *testing.T, r *loopRig, c *fakeTalk, keys []string) {
			goAhead(t, r, c, true)
			decide(t, r, c, OutcomeConfirmed, keys...)
			r.closeGate()
		}, false},
		{"the room just heard it", func(t *testing.T, r *loopRig, c *fakeTalk, keys []string) {
			c.send(TalkEvent{Kind: Delivered, Fragments: keys, Outcome: OutcomeConfirmed})
			c.barrier(t)
			r.closeGate()
		}, false},
		{"control: the voice off and on", func(_ *testing.T, r *loopRig, _ *fakeTalk, _ []string) {
			r.setEnabled(false)
			r.setEnabled(true)
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _, c := lateAnswerRig(t, true, noSession)
			keys := sayUndecided(t, c, 3301, unboundAnswer)
			tk := r.talkOf(t, c)
			tc.do(t, r, c, keys)
			<-tk.gone
			r.l.mu.Lock()
			defer r.l.mu.Unlock()
			var left []string
			for _, ex := range tk.exchanges {
				for _, said := range ex.said {
					left = append(left, "said: "+said.joined())
				}
				if ex.saidTimer != nil {
					left = append(left, "a timer that writes it")
				}
			}
			for session, cut := range r.l.cutNotes {
				for f := range cut {
					if tk.fragments[f.key] == f {
						left = append(left, fmt.Sprintf("a note of %+v: %s", session, f.text))
					}
				}
			}
			if kept := len(left) > 0; kept != tc.kept {
				t.Errorf("the loop holds %q of the conversation, want some: %v", left, tc.kept)
			}
		})
	}
}

// The loop's notes for the next wake hold no word of a deleted session, whether
// the conversation that left the word undecided is gone at the deletion or still
// closes, and whether the loop knows by then that the session started. The
// controls: nothing is deleted.
func TestADeletedSessionLeavesNoNoteOfItsWords(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name            string
		closes, deleted bool
		early           bool // the deletion comes before the loop is told of the session's start
		notes           int
	}{
		{"its conversation is gone", false, true, false, 0},
		{"its conversation still closes", true, true, false, 0},
		{"control: no deletion", false, false, false, 1},
		{"its conversation is gone, its start not known yet", false, true, true, 0},
		{"its conversation still closes, its start not known yet", true, true, true, 0},
		{"control: no deletion, its start not known yet", true, false, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var changes []func(*loopRig)
			if tc.early {
				changes = append(changes, noSession)
			}
			r, _, c := lateAnswerRig(t, true, changes...)
			sayUndecided(t, c, 3301, "A late answer.")
			closed := c.gate(func(g chan struct{}) { c.closeGate = g })
			if tc.early {
				tk := r.talkOf(t, c)
				c.endEvents()
				<-tk.eventsDone
			}
			if !tc.closes {
				closed()
				c.endEvents()
				eventually(t, "the conversation gone", r.noTalks)
			}
			if tc.early {
				startSettles(r)
			}
			if tc.deleted {
				r.l.SessionsDeleted([]string{"sess-1"})
			}
			closed()
			eventually(t, "the conversation gone", r.noTalks)
			r.l.mu.Lock()
			notes, waiting := 0, len(r.l.unstarted)
			for _, cut := range r.l.cutNotes {
				notes += len(cut)
			}
			r.l.mu.Unlock()
			if notes != tc.notes {
				t.Errorf("the loop has %d notes, want %d", notes, tc.notes)
			}
			if tc.deleted && waiting != 0 {
				t.Errorf("%d conversations still wait for the deleted session's start", waiting)
			}
		})
	}
}
