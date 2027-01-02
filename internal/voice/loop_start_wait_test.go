package voice

import (
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// endingSessions stands for the session manager as its session ends
// (session.Manager.SessionMark, Starting): once the recording closed, a word captured
// then or later, or untimed, is the next session's, and a start may follow until the
// end is done.
type endingSessions struct {
	r      *loopRig
	mu     sync.Mutex
	closed time.Time // when the recording closed; zero while none did
	ending bool
}

func (s *endingSessions) wire(cfg *LoopConfig, r *loopRig) {
	s.r = r
	cfg.SessionMark, cfg.Starting = s.mark, s.starting
}

func (s *endingSessions) mark(spoken time.Time) (string, uint64) {
	s.mu.Lock()
	after := s.ending && !s.closed.IsZero() && (spoken.IsZero() || !spoken.Before(s.closed))
	s.mu.Unlock()
	s.r.mu.Lock()
	defer s.r.mu.Unlock()
	if after {
		return "", s.r.seq
	}
	return s.r.session, s.r.seq
}

func (s *endingSessions) starting() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ending
}

// close closes the recording of the session that ends, now; its end runs on.
func (s *endingSessions) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ending, s.closed = true, s.r.clock.Now()
}

// done ends the end: no start follows it any more.
func (s *endingSessions) done() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ending = false
}

// askAfterTheClose is a rig whose first question's exchange ended, and whose session
// then began to end: its recording closed a second before the second question, "Wispr,
// what is next?", which this returns the conversation of.
func askAfterTheClose(t *testing.T, keeps bool) (*loopRig, *endingSessions, *fakeTalk) {
	t.Helper()
	s := &endingSessions{}
	r := bubbleRig(t, keeps, s.wire)
	r.wake("what is happening?")
	passSeconds(r, 15)
	if r.exchangeWith("what is happening?") != nil {
		t.Fatal("control: the first exchange did not end")
	}
	s.close()
	passSeconds(r, 1)
	c := r.wake("what is next?")
	c.setPending(1) // its voice works on the answer
	return r, s, c
}

// wantRun fails unless the one function that ran is the call id, for the recording
// sessionID, and its result reached c.
func wantRun(t *testing.T, r *loopRig, c *fakeTalk, id, sessionID string) {
	t.Helper()
	synctest.Wait()
	runs := r.tools.runsNow()
	if len(runs) != 1 || runs[0].ID != id || runs[0].SessionID != sessionID {
		t.Fatalf("the functions %+v ran, want %s for %s", runs, id, sessionID)
	}
	for _, a := range c.answersNow() {
		if a.callID == id {
			return
		}
	}
	t.Fatalf("the voice got no answer to %s: %+v", id, c.answersNow())
}

// TestAQuestionAfterTheCloseWaitsForItsOwnStart fails if a question said after its
// recording session's recording closed, while that session's save runs on, does not
// wait for the next session, which its words start, or loses its call meanwhile: its
// exchange ends as its voice worked a minute with no speech, the end of the old
// session ends it, or a limit of its own runs out. The save takes 70 s or 130 s. Its
// call runs for the next session as soon as that session starts, and no sooner. A
// call that its voice makes after the start runs too, in an exchange still open, as
// the voice's work limit counts from the start.
func TestAQuestionAfterTheCloseWaitsForItsOwnStart(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		for _, save := range []int{70, 130} {
			for _, row := range []struct {
				name             string
				callsEarly, told bool
			}{
				{"the voice calls in the wait", true, false},
				{"the voice calls in the wait, and the end of the old session is told in it", true, true},
				{"the voice calls after the start", false, true},
			} {
				t.Run(fmt.Sprintf("%s/a save of %d s/%s", lc.name, save, row.name), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						r, s, c := askAfterTheClose(t, lc.keeps)
						if row.callsEarly {
							c.call(t, "c2", time.Time{})
						}
						for second := range save {
							if row.told && second == save/2 {
								r.endSession()
							}
							passSeconds(r, 1)
							if r.exchangeWith("what is next?") == nil {
								t.Fatalf("%d s into the save the question's exchange ended", second+1)
							}
							if runs := r.tools.runsNow(); len(runs) > 0 {
								t.Fatalf("%d s into the save the functions %+v ran before the question's recording started", second+1, runs)
							}
						}
						s.done()
						if !row.told {
							r.endSession()
						}
						r.startSession("sess-2")
						if !row.callsEarly {
							passSeconds(r, 5)
							if r.exchangeWith("what is next?") == nil {
								t.Fatal("the question's exchange ended as its recording started, a minute after its last speech")
							}
							c.call(t, "c2", time.Time{})
						}
						wantRun(t, r, c, "c2", "sess-2")
					})
				})
			}
		}
	}
}

// TestAQuestionWhoseStartNeverComesEndsAfterAMinute fails if a question that waits for
// the next session after its recording closed waits on once no start can come: the
// end is done and no session started, as its words were dropped. Its exchange ends at
// the next check, a minute after its last speech having passed, and its call is
// refused, as when no start came before the wait. It fails too if the exchange ends
// while the end still runs.
func TestAQuestionWhoseStartNeverComesEndsAfterAMinute(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, s, c := askAfterTheClose(t, lc.keeps)
				c.call(t, "c2", time.Time{})
				passSeconds(r, 70)
				if r.exchangeWith("what is next?") == nil {
					t.Fatal("control: the question's exchange ended while the end ran")
				}
				s.done()
				r.endSession()
				passSeconds(r, 2)
				if r.exchangeWith("what is next?") != nil {
					t.Fatal("the question's exchange still waits, though no start can come")
				}
				if runs := r.tools.runsNow(); len(runs) > 0 {
					t.Fatalf("the functions %+v ran", runs)
				}
				refused := false
				for _, a := range c.answersNow() {
					refused = refused || a.callID == "c2" && a.result == Refusal(refusedUnbound)
				}
				if !refused {
					t.Fatalf("the voice's answers are %+v, want c2 refused: %s", c.answersNow(), refusedUnbound)
				}
			})
		})
	}
}

// TestAQuestionAfterAFailedEndRunsInItsSession fails if a question that waits for the
// next session after its recording closed does not take the ending session once that
// end fails: the session is current again, the words said since go to it, and no
// start comes. Its call runs for that session at the next check.
func TestAQuestionAfterAFailedEndRunsInItsSession(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, s, c := askAfterTheClose(t, lc.keeps)
				c.call(t, "c2", time.Time{})
				passSeconds(r, 70)
				if runs := r.tools.runsNow(); len(runs) > 0 {
					t.Fatalf("control: the functions %+v ran while the end ran", runs)
				}
				s.done()
				passSeconds(r, 1)
				wantRun(t, r, c, "c2", "sess-1")
			})
		})
	}
}

// TestAWakeSaidBeforeTheCloseStaysInTheEndingSession fails if a wake whose words were
// captured before the recording closed, and heard after it, does not stay in the
// ending session, whose recording holds them: its call runs for that session at once.
func TestAWakeSaidBeforeTheCloseStaysInTheEndingSession(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := &endingSessions{}
				r := bubbleRig(t, lc.keeps, s.wire)
				first := r.wake("what is happening?")
				passSeconds(r, 15)
				s.close()
				r.hear("Wispr, what is next?", true) // its words end 0.2 s before it is heard, now
				c := first                           // a kept session goes on in the same recording
				if !lc.keeps {
					c = r.waitOpen()
				}
				c.call(t, "c2", time.Time{})
				wantRun(t, r, c, "c2", "sess-1")
			})
		})
	}
}

// TestAWakeAfterTheCloseWaitsForTheDeleteOfTheOpenExchange fails if a wake said after
// the recording of the open exchange closed, as a delete of that recording holds its
// calls, joins that exchange instead of waiting for the delete (waitingWake): its words
// are in the next recording, not in that one. Once the delete succeeds, the wake opens
// its own exchange, and its call runs for the next session.
func TestAWakeAfterTheCloseWaitsForTheDeleteOfTheOpenExchange(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := &endingSessions{}
				r := bubbleRig(t, lc.keeps, s.wire)
				first := r.wake("what is happening?")
				first.barrier(t)
				release := r.l.HoldCalls([]string{"sess-1"})
				s.close()
				passSeconds(r, 1)
				r.hear("Wispr, what is next?", true)
				passSeconds(r, 1)
				if r.exchangeWith("what is next?") != nil {
					t.Fatal("the wake joined the exchange of the recording that closed before it")
				}
				r.l.SessionsDeleted([]string{"sess-1"})
				release()
				c := r.waitOpen()
				c.call(t, "c2", time.Time{})
				s.done()
				r.endSession()
				r.startSession("sess-2")
				wantRun(t, r, c, "c2", "sess-2")
			})
		})
	}
}
