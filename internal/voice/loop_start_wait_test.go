package voice

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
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

// TestAQuestionWhoseStartNeverComesRunsInTheSessionThatEnded fails if a question that waits
// for the next session after its recording closed is refused once that end is done and no
// session starts: the final of the wake had no words, or words that no end of a sentence
// follows, or the start fails after a second.
// Its call, which came in the save or comes after it, then runs for the session that ended,
// whose record gets the question, within 5 s. If that session is deleted in the save, the
// call is refused. If its own session starts after all, the next call runs for that one.
func TestAQuestionWhoseStartNeverComesRunsInTheSessionThatEnded(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		for _, row := range []struct {
			name                       string
			comes                      int // how many seconds after the end a start can still come
			early, deleted, startsLate bool
		}{
			{"no start can come/the voice calls in the save", 0, true, false, false},
			{"no start can come/the voice calls after the save", 0, false, false, false},
			{"no start can come/a save that ends after a second", 0, true, false, false},
			{"the start fails/the voice calls in the save", 1, true, false, false},
			{"the session that ends is deleted", 0, true, true, false},
			{"the question's own session starts after all", 0, true, false, true},
		} {
			t.Run(lc.name+"/"+row.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r, s, c := askAfterTheClose(t, lc.keeps)
					if row.early {
						c.call(t, "c2", time.Time{})
					}
					save := 70
					if strings.HasSuffix(row.name, "after a second") {
						save = 1
					}
					passSeconds(r, save)
					if runs := r.tools.runsNow(); len(runs) > 0 || r.exchangeWith("what is next?") == nil {
						t.Fatalf("control: in the save the functions %+v ran, or the question's exchange ended", runs)
					}
					r.endSession()
					if row.deleted {
						r.l.SessionsDeleted([]string{"sess-1"})
					}
					passSeconds(r, row.comes)
					s.done()
					if !row.early {
						c.call(t, "c2", time.Time{})
					}
					passSeconds(r, 5)
					if row.deleted {
						passSeconds(r, 90)
						refused := slices.ContainsFunc(c.answersNow(), func(a fakeAnswer) bool {
							return a.callID == "c2" && a.result == Refusal(refusedUnbound)
						})
						if runs := r.tools.runsNow(); len(runs) > 0 || !refused {
							t.Fatalf("the functions %+v ran, and the voice's answers are %+v; want none, and c2 refused: %s", runs, c.answersNow(), refusedUnbound)
						}
						return
					}
					wantRun(t, r, c, "c2", "sess-1")
					want := []string{"sess-1: Wispr, what is happening?", "sess-1: Wispr, what is next?"}
					if row.startsLate {
						r.startSession("sess-2")
						c.call(t, "c3", time.Time{})
						synctest.Wait()
						if runs := r.tools.runsNow(); len(runs) != 2 || runs[1].SessionID != "sess-2" {
							t.Fatalf("the functions %+v ran, want c3 for sess-2, which started for the question", runs)
						}
						want[1] = "sess-2: Wispr, what is next?"
					}
					c.setPending(0)
					passSeconds(r, 30)
					wantHeard(t, r, want)
				})
			})
		}
	}
}

// wantHeard fails unless the record has the questions want, each with its session.
func wantHeard(t *testing.T, r *loopRig, want []string) {
	t.Helper()
	drainRecord(t, r)
	var heard []string
	for _, row := range r.rec.rows("heard") {
		heard = append(heard, row.SessionID+": "+row.Text)
	}
	if !slices.Equal(heard, want) {
		t.Errorf("the record heard %q, want %q", heard, want)
	}
}

// TestAQuestionThatEndsInTheSaveIsInTheSessionThatEnds fails if the exchange of a question
// that waits for the next session ends while the save runs on, and the question is in no
// record, or a call that its voice makes after that is refused: the session that ends gets
// both, as if its recording had not closed. If a pause closes the conversation as a call
// waits, the function does not run, and the record has the question and the call, refused.
func TestAQuestionThatEndsInTheSaveIsInTheSessionThatEnds(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		for _, pause := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/a pause closes it %v", lc.name, pause), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r, _, c := askAfterTheClose(t, lc.keeps)
					if pause {
						c.call(t, "c2", time.Time{})
						passSeconds(r, 2)
						r.l.Stop("capture paused")
					} else {
						c.setPending(0)
						passSeconds(r, 15)
						if r.exchangeWith("what is next?") != nil {
							t.Fatal("control: the question's exchange did not end in the save")
						}
						if !lc.keeps { // its conversation closed with the exchange
							wantHeard(t, r, []string{"sess-1: Wispr, what is happening?", "sess-1: Wispr, what is next?"})
							return
						}
						c.call(t, "c2", time.Time{})
						wantRun(t, r, c, "c2", "sess-1")
					}
					passSeconds(r, 5)
					if runs := r.tools.runsNow(); pause && len(runs) > 0 {
						t.Fatalf("the functions %+v ran after the pause", runs)
					}
					wantHeard(t, r, []string{"sess-1: Wispr, what is happening?", "sess-1: Wispr, what is next?"})
					calls := r.rec.rows("call")
					if len(calls) != 1 || calls[0].SessionID != "sess-1" || pause && calls[0].Status != string(tools.StatusRefused) {
						t.Errorf("the record has the calls %+v, want c2's for sess-1, refused if a pause closed it", calls)
					}
				})
			})
		}
	}
}

// TestACallAfterTheQuestionsOwnSessionEnded fails if a call that the voice makes only after
// the session of its question has started and ended goes another way than before sessions
// took the words said in a save: a voice with a session for each exchange still runs it,
// for the question's session, and one that keeps its session has closed by then.
func TestACallAfterTheQuestionsOwnSessionEnded(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, s, c := askAfterTheClose(t, lc.keeps)
				passSeconds(r, 5)
				s.done()
				r.endSession()
				r.startSession("sess-2")
				passSeconds(r, 30)
				r.endSession()
				synctest.Wait()
				if lc.keeps {
					if runs := r.tools.runsNow(); !c.isClosed() || len(runs) > 0 {
						t.Fatalf("the voice's session is closed %v and the functions %+v ran, want it closed and none", c.isClosed(), runs)
					}
					return
				}
				c.call(t, "c2", time.Time{})
				wantRun(t, r, c, "c2", "sess-2")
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
