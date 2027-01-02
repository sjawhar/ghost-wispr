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
	rows := r.rec.rows("heard")
	for i := range rows {
		heard = append(heard, rows[i].SessionID+": "+rows[i].Text)
	}
	if !slices.Equal(heard, want) {
		t.Errorf("the record heard %q, want %q", heard, want)
	}
}

// inRecords are the sessions whose records have words in a row of kind.
func inRecords(t *testing.T, r *loopRig, kind, words string) []string {
	t.Helper()
	drainRecord(t, r)
	var in []string
	rows := r.rec.rows(kind)
	for i := range rows {
		if strings.Contains(rows[i].Text, words) {
			in = append(in, rows[i].SessionID)
		}
	}
	return in
}

// TestAQuestionThatEndsInTheSaveWaitsForItsSession fails if the exchange of a question that
// waits for the next session ends while the save runs on, and the question, its answer and a
// call that its voice makes after that do not all go to the next session once that starts.
// If none starts, they go to the one that ended, as if its recording had not closed, or if
// that is deleted, nowhere. If a pause closes the conversation as a call waits, the function
// does not run, and the record has the question and the call, refused.
func TestAQuestionThatEndsInTheSaveWaitsForItsSession(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		for _, tc := range []struct {
			name           string
			pause, starts  bool
			deleted, later bool   // the session that ends is deleted in the save, or once the next has started
			in             string // the session that gets it all, "" for none
		}{
			{name: "the next one starts", starts: true, in: "sess-2"},
			{name: "the next one starts, and the old one is deleted in the save", starts: true, deleted: true, in: "sess-2"},
			{name: "the next one starts, and then the old one is deleted", starts: true, later: true, in: "sess-2"},
			{name: "none starts", in: "sess-1"},
			{name: "none starts, and the old one is deleted in the save", deleted: true},
			{name: "a pause closes it", pause: true, in: "sess-1"},
		} {
			t.Run(lc.name+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r, s, c := askAfterTheClose(t, lc.keeps)
					if !tc.pause {
						c.say(t, "All is well.")
						c.setPending(0)
						passSeconds(r, 20)
						if r.exchangeWith("what is next?") != nil {
							t.Fatal("control: the question's exchange did not end in the save")
						}
					}
					c.call(t, "c2", time.Time{})
					passSeconds(r, 2)
					if runs := r.tools.runsNow(); len(runs) > 0 {
						t.Fatalf("the functions %+v ran in the save", runs)
					}
					if tc.pause {
						r.l.Stop("capture paused")
					}
					if tc.deleted {
						r.l.SessionsDeleted([]string{"sess-1"})
					}
					s.done()
					r.endSession()
					if tc.starts {
						r.startSession("sess-2")
					}
					if tc.later {
						r.l.SessionsDeleted([]string{"sess-1"})
					}
					passSeconds(r, 5)
					switch {
					case tc.pause:
						if calls := r.rec.rows("call"); len(calls) != 1 || calls[0].SessionID != "sess-1" || calls[0].Status != string(tools.StatusRefused) {
							t.Errorf("the record has the calls %+v, want c2's for sess-1, refused", calls)
						}
						fallthrough
					case tc.in == "":
						if runs := r.tools.runsNow(); len(runs) > 0 {
							t.Errorf("the functions %+v ran, want none", runs)
						}
					default:
						wantRun(t, r, c, "c2", tc.in)
						if in := inRecords(t, r, "said", "All is well."); !slices.Equal(in, []string{tc.in}) {
							t.Errorf("the answer is in the records of %q, want %s only", in, tc.in)
						}
					}
					if in := strings.Join(inRecords(t, r, "heard", "what is next?"), " "); in != tc.in {
						t.Errorf("the question is in the records of %q, want %q", in, tc.in)
					}
				})
			})
		}
	}
}

// TestNoFunctionRunsForASessionDeletedInItsSave fails if a function runs for a session that
// was deleted while its save ran on, on a wake that the loop hears only after that: one said
// after the recording closed, which gets that session if no other starts, or one said before.
func TestNoFunctionRunsForASessionDeletedInItsSave(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		for _, after := range []bool{true, false} {
			for _, deleted := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/said after the close %v/deleted %v", lc.name, after, deleted), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						s := &endingSessions{}
						r := bubbleRig(t, lc.keeps, s.wire)
						c := r.wake("what is happening?")
						passSeconds(r, 15)
						s.close()
						if deleted {
							r.l.SessionsDeleted([]string{"sess-1"})
						}
						if after {
							passSeconds(r, 1)
						}
						r.hear("Wispr, what is next?", true) // its words end 0.2 s before
						if after || deleted || !lc.keeps {
							c = r.waitOpen()
						}
						c.setPending(1)
						c.call(t, "c2", time.Time{})
						passSeconds(r, 1)
						s.done()
						r.endSession()
						passSeconds(r, 5)
						if !deleted {
							wantRun(t, r, c, "c2", "sess-1")
							return
						}
						if runs := r.tools.runsNow(); len(runs) > 0 {
							t.Errorf("the functions %+v ran for a deleted session", runs)
						}
						if in := inRecords(t, r, "heard", "what is next?"); len(in) > 0 {
							t.Errorf("the question is in the records of %q, want none", in)
						}
					})
				})
			}
		}
	}
}

// TestACallAfterTheQuestionsOwnSessionEnded fails if a call that the voice makes only after
// the session of its question has started and ended does not run, for that session: the
// question was said in a save, and its voice still works on it.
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
				c.call(t, "c2", time.Time{})
				wantRun(t, r, c, "c2", "sess-2")
			})
		})
	}
}

// TestTheNextQuestionIsAnsweredThoughTheExchangeBeforeItEnds fails if a question is lost that
// comes just after the end of a short recording, before the loop is told of that end. The
// question before it was said in a save and got that recording, and its voice called no
// function: the exchange is open, takes the next question, and the told end closed it.
func TestTheNextQuestionIsAnsweredThoughTheExchangeBeforeItEnds(t *testing.T) {
	runParallel(t)
	const answer = "Nothing after that."
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, s, _ := askAfterTheClose(t, lc.keeps)
				passSeconds(r, 2)
				s.done()
				r.endSession()
				r.startSession("sess-2")
				r.setSession("")
				r.setSession("sess-3")
				r.hear("Wispr, and after that?", true)
				r.l.SessionEnded("sess-2")
				r.l.SessionStarted("sess-3", 3)
				synctest.Wait()
				c := r.talkNow()
				c.call(t, "c3", time.Time{})
				synctest.Wait()
				if runs := r.tools.runsNow(); len(runs) != 1 || runs[0].ID != "c3" {
					t.Fatalf("the functions %+v ran, want c3 once", runs)
				}
				c.send(TalkEvent{Kind: Said, Text: answer})
				c.setPending(0)
				passSeconds(r, 30)
				if in := inRecords(t, r, "said", answer); len(in) != 1 {
					t.Errorf("the answer is in the records of %q, want one", in)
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
				synctest.Wait() // the recorder's end is done and its session gone in one step; here they are two
				s.done()
				r.endSession()
				r.startSession("sess-2")
				wantRun(t, r, c, "c2", "sess-2")
			})
		})
	}
}

// afterAWait is a rig whose exchange waited for the delete of sess-1, which succeeded. It is
// in sess-2, and its call c2 ran. sess-2 has ended, and sess-3 runs, but the loop is not told
// of that end yet.
func afterAWait(t *testing.T, keeps bool) *loopRig {
	t.Helper()
	r := bubbleRig(t, keeps, nil)
	r.wake("what is happening?").barrier(t)
	release := r.l.HoldCalls([]string{"sess-1"})
	r.setSession("")
	r.startSession("sess-2")
	r.hear("Wispr, what is next?", true)
	passSeconds(r, 2)
	r.l.SessionsDeleted([]string{"sess-1"})
	release()
	c := r.waitOpen()
	c.call(t, "c2", time.Time{})
	wantRun(t, r, c, "c2", "sess-2")
	r.setSession("")
	r.startSession("sess-3")
	return r
}

// TestAQuestionInTheNextRecordingIsNotInTheOneBefore fails if a question goes to the
// recording before its own, as that one's end is told later: it is said in the quiet of the
// exchange before it or during a delete of that one's recording, which fails. Its function
// runs for its own recording, and the record has it there, also if a pause comes first.
func TestAQuestionInTheNextRecordingIsNotInTheOneBefore(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		for _, c := range []struct {
			name, says     string
			delete, paused bool // paused: a second after the question
		}{
			{"a wake", "Wispr, who is there?", false, false},
			{"a wake during a delete that fails", "Wispr, who is there?", true, false},
			{"a wake, then a pause during a delete", "Wispr, who is there?", true, true},
		} {
			t.Run(lc.name+"/"+c.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r := afterAWait(t, lc.keeps)
					release := func() {}
					if c.delete {
						release = r.l.HoldCalls([]string{"sess-2"})
					}
					r.hear(c.says, true)
					passSeconds(r, 1)
					if c.paused {
						r.closeGate()
					}
					release()
					if !c.paused {
						passSeconds(r, 10)
						r.waitOpen().call(t, "c3", time.Time{})
						synctest.Wait()
						if runs := r.tools.runsNow(); len(runs) != 2 || runs[1].ID != "c3" || runs[1].SessionID != "sess-3" {
							t.Fatalf("the functions %+v ran, want c3 for sess-3 as the second", runs)
						}
						passSeconds(r, 30)
					}
					if in := inRecords(t, r, "heard", "who is there?"); !slices.Equal(in, []string{"sess-3"}) {
						t.Errorf("the question is in the records of %q, want sess-3 only", in)
					}
				})
			})
		}
	}
}

// TestAQuestionThatWaitedIsAnsweredBeforeTheNextRecording fails if two questions wait for a
// delete, each in a recording of its own, and the exchange of the first ends for the second
// before its voice could answer, also if all of it comes at one moment.
func TestAQuestionThatWaitedIsAnsweredBeforeTheNextRecording(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		for _, apart := range []int{0, 2} { // the seconds from each to the next
			t.Run(fmt.Sprintf("%s/%d s apart", lc.name, apart), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r := bubbleRig(t, lc.keeps, nil)
					r.wake("what is happening?").barrier(t)
					release := r.l.HoldCalls([]string{"sess-1"})
					for i, asks := range []string{"what is next?", "who is there?"} {
						r.setSession("")
						r.startSession(fmt.Sprintf("sess-%d", i+2))
						r.hear("Wispr, "+asks, true)
						passSeconds(r, apart)
					}
					r.l.SessionsDeleted([]string{"sess-1"})
					release()
					c := r.waitOpen()
					c.call(t, "c2", time.Time{})
					wantRun(t, r, c, "c2", "sess-2")
					passSeconds(r, 15)
					r.waitOpen().call(t, "c3", time.Time{})
					synctest.Wait()
					if runs := r.tools.runsNow(); len(runs) != 2 || runs[1].ID != "c3" || runs[1].SessionID != "sess-3" {
						t.Errorf("the functions %+v ran, want c3 for sess-3 as the second", runs)
					}
				})
			})
		}
	}
}

// TestTheEndOfARecordingEndsAnExchangeThatIsNotBoundYet fails if the loop is told of the end
// of a recording before its start, in a voice that keeps its session, and the exchange that
// waited for that start, or its conversation, stays open as a call waits in it. The next
// question would join it, in the record of the recording before.
func TestTheEndOfARecordingEndsAnExchangeThatIsNotBoundYet(t *testing.T) {
	runParallel(t)
	synctest.Test(t, func(t *testing.T) {
		r := bubbleRig(t, true, nil)
		r.endSession()
		c := r.wake("what is happening?")
		c.call(t, "c1", time.Time{})
		r.setSession("sess-2")
		r.endSession()
		synctest.Wait()
		if !c.isClosed() {
			t.Error("the conversation is still open")
		}
		r.startSession("sess-3")
		r.wake("what is next?")
		passSeconds(r, 30)
		wantHeard(t, r, []string{"sess-2: Wispr, what is happening?", "sess-3: Wispr, what is next?"})
	})
}

// TestAQuestionAfterOneThatWaitedOpensAtOnce fails if a question in the next recording waits
// for the exchange of one that had waited, though the voice of that one is not late: that
// waited for no time at all.
func TestAQuestionAfterOneThatWaitedOpensAtOnce(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := bubbleRig(t, lc.keeps, nil)
				r.wake("what is happening?").barrier(t)
				release := r.l.HoldCalls([]string{"sess-1"})
				r.setSession("")
				r.startSession("sess-2")
				r.hear("Wispr, what is next?", true)
				r.l.SessionsDeleted([]string{"sess-1"})
				release()
				r.waitOpen().barrier(t)
				r.setSession("")
				r.startSession("sess-3")
				r.wake("who is there?").call(t, "c3", time.Time{})
				synctest.Wait()
				if runs := r.tools.runsNow(); len(runs) != 1 || runs[0].SessionID != "sess-3" {
					t.Errorf("the functions %+v ran, want c3 for sess-3", runs)
				}
			})
		})
	}
}

// TestACallHeldAsItsRecordingEndsRunsOnceTheDeleteFails fails if the end of a recording drops
// a call that a delete of it holds, in a voice that keeps its session: in an open exchange,
// in one that is over, or in one that ends at the moment of the call, also if lines of the
// recording were deleted before. So must the next question not, if it comes before the word
// of that end. The delete fails, so the function runs and its voice gets the result. The next question opens a conversation of
// its own, at once if the voice before it is not late, and its function runs too. The old
// conversation closes once its work is done.
func TestACallHeldAsItsRecordingEndsRunsOnceTheDeleteFails(t *testing.T) {
	runParallel(t)
	for _, c := range []struct {
		name            string
		called, ended   int // the seconds from the question to the call, and from that to the end
		open, nextAfter bool
		next            int // the seconds from the run of the call to the next question, if it comes after
		lines, untold   bool
	}{
		{"in an open exchange", 8, 1, true, true, 15, false, false},
		{"as its recording ends", 8, 0, true, true, 0, false, false},
		{"as its recording ends, with lines deleted", 8, 0, true, true, 0, true, false},
		{"once its exchange is over", 12, 1, false, false, 0, false, false},
		{"once its exchange is over, and the end is not told", 12, 1, false, false, 0, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := bubbleRig(t, true, nil)
				first := r.wake("what is happening?")
				first.barrier(t)
				passSeconds(r, c.called)
				if r.exchangeOpen() != c.open {
					t.Fatalf("control: the exchange is open %v, want %v", !c.open, c.open)
				}
				if c.lines {
					r.l.SegmentsDeleted("sess-1")
				}
				release := r.l.HoldCalls([]string{"sess-1"})
				first.call(t, "c1", time.Time{})
				passSeconds(r, c.ended)
				if c.untold {
					r.setSession("")
				} else {
					r.endSession()
				}
				var next *fakeTalk
				if !c.nextAfter {
					next = r.wake("what is next?")
				}
				passSeconds(r, 1)
				release()
				wantRun(t, r, first, "c1", "sess-1")
				if c.nextAfter {
					passSeconds(r, c.next)
					next = r.wake("what is next?")
				}
				next.call(t, "c2", time.Time{})
				r.startSession("sess-2")
				synctest.Wait()
				if runs := r.tools.runsNow(); len(runs) != 2 || runs[1].ID != "c2" || runs[1].SessionID != "sess-2" {
					t.Errorf("the functions %+v ran, want c2 for sess-2 as the second", runs)
				}
				passSeconds(r, 15)
				if !first.isClosed() {
					t.Error("the conversation of the recording that ended is still open")
				}
				if next.isClosed() {
					t.Error("the conversation of the next recording closed with it")
				}
			})
		})
	}
}

// TestTheQuietCountsFromTheCheckThatFindsTheWorkDone fails if the end of a function that ran
// past the quiet makes the loop look at once at an exchange that no delete touched. The 10 s
// count from the next check, up to a second later, so a follow-up 10.3 s after the answer is
// in time.
func TestTheQuietCountsFromTheCheckThatFindsTheWorkDone(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := bubbleRig(t, lc.keeps, func(_ *LoopConfig, r *loopRig) { r.tools.hold = true })
				done := make(chan tools.Result, 1)
				r.tools.mu.Lock()
				r.tools.results["c1"] = done
				r.tools.mu.Unlock()
				c := r.wake("what is happening?")
				c.call(t, "c1", time.Time{})
				passSeconds(r, 12)
				r.clock.Advance(300 * time.Millisecond)
				done <- tools.Result{Output: `{"ok":true}`, Status: tools.StatusOK}
				synctest.Wait()
				if len(c.answersNow()) != 1 {
					t.Fatalf("control: the voice got the answers %+v, want one", c.answersNow())
				}
				passSeconds(r, 10)
				r.clock.Advance(300 * time.Millisecond)
				synctest.Wait()
				r.hear("And tomorrow?", true)
				if r.exchangeWith("And tomorrow?") == nil {
					t.Error("the exchange was over 10.3 s after the answer, want it open until 10.7 s")
				}
			})
		})
	}
}

// TestTheLimitOfAVoiceDoesNotCountItsWaitForTheSave fails if a voice whose exchange is over,
// and whose call waited 150 s for the save, is closed by the limit of two minutes as its
// function runs, before it can answer.
func TestTheLimitOfAVoiceDoesNotCountItsWaitForTheSave(t *testing.T) {
	runParallel(t)
	const answer = "Her flight lands at nine."
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, s, c := askAfterTheClose(t, lc.keeps)
				c.say(t, "One moment.")
				c.setPending(0)
				passSeconds(r, 20)
				if r.exchangeWith("what is next?") != nil {
					t.Fatal("control: the question's exchange did not end in the save")
				}
				c.call(t, "c2", time.Time{})
				passSeconds(r, 150)
				c.setPending(1)
				s.done()
				r.endSession()
				r.startSession("sess-2")
				passSeconds(r, 5)
				wantRun(t, r, c, "c2", "sess-2")
				if c.isClosed() {
					t.Fatal("the limit counted the wait")
				}
				c.send(TalkEvent{Kind: Said, Text: answer})
				c.setPending(0)
				passSeconds(r, 5)
				if in := inRecords(t, r, "said", answer); !slices.Equal(in, []string{"sess-2"}) {
					t.Errorf("the answer is in the records of %q, want sess-2", in)
				}
			})
		})
	}
}

// TestAPauseKeepsTheRecordOfAQuestionWhoseExchangeIsOver fails if a pause drops the question
// of an exchange that ended in the save, its answer or the row of its call that waits, if the
// function of that call runs, or if the call has two rows. They go to the recording that
// started, also if the loop is not told of that yet, and if none did, to the one that is saved.
func TestAPauseKeepsTheRecordOfAQuestionWhoseExchangeIsOver(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		for _, started := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/started %v", lc.name, started), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r, s, c := askAfterTheClose(t, lc.keeps)
					c.say(t, "All is well.")
					c.setPending(0)
					passSeconds(r, 20)
					if r.exchangeWith("what is next?") != nil {
						t.Fatal("control: the question's exchange did not end in the save")
					}
					c.call(t, "c2", time.Time{})
					synctest.Wait()
					in := []string{"sess-1"}
					if started {
						s.done()
						r.setSession("sess-2")
						in = []string{"sess-2"}
					}
					r.l.Stop("capture paused")
					passSeconds(r, 5)
					if runs := r.tools.runsNow(); len(runs) > 0 {
						t.Errorf("the functions %+v ran after the pause", runs)
					}
					if got := inRecords(t, r, "heard", "what is next?"); !slices.Equal(got, in) {
						t.Errorf("the question is in the records of %q, want %q", got, in)
					}
					if got := inRecords(t, r, "said", "All is well."); !slices.Equal(got, in) {
						t.Errorf("the answer is in the records of %q, want %q", got, in)
					}
					if calls := r.rec.rows("call"); len(calls) != 1 || calls[0].SessionID != in[0] {
						t.Errorf("the record has the calls %+v, want c2's for %s", calls, in[0])
					}
				})
			})
		}
	}
}

// TestTheCloseOfAConversationStartsNoCallThatWaits fails if a pause, the switch or the end of
// the voice's session runs the function of a call that waits for the start of its recording,
// as that one has started and the loop has not looked since. The record says that the call did
// not run, for a question before a recording and for one that was said in a save.
func TestTheCloseOfAConversationStartsNoCallThatWaits(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		for _, saving := range []bool{false, true} {
			for _, cl := range []struct {
				name, status string
				close        func(r *loopRig, c *fakeTalk)
			}{
				{"a pause", string(tools.StatusRefused), func(r *loopRig, _ *fakeTalk) { r.l.Stop("capture paused") }},
				{"the voice turned off", rowDropped, func(r *loopRig, _ *fakeTalk) { r.setEnabled(false) }},
				{"its session ended", rowDropped, func(_ *loopRig, c *fakeTalk) { c.endEvents() }},
			} {
				t.Run(fmt.Sprintf("%s/in a save %v/%s", lc.name, saving, cl.name), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						var r *loopRig
						var c *fakeTalk
						if saving {
							var s *endingSessions
							r, s, c = askAfterTheClose(t, lc.keeps)
							c.call(t, "c2", time.Time{})
							synctest.Wait()
							s.done()
						} else {
							r = bubbleRig(t, lc.keeps, nil)
							r.setSession("")
							c = r.wake("what is next?")
							c.call(t, "c2", time.Time{})
							synctest.Wait()
						}
						r.setSession("sess-2")
						cl.close(r, c)
						passSeconds(r, 5)
						if runs := r.tools.runsNow(); len(runs) > 0 {
							t.Errorf("the functions %+v ran as the conversation closed", runs)
						}
						if calls := r.rec.rows("call"); len(calls) != 1 || calls[0].SessionID != "sess-2" || calls[0].Status != cl.status {
							t.Errorf("the record has the calls %+v, want c2's for sess-2, %s", calls, cl.status)
						}
					})
				})
			}
		}
	}
}

// TestAWaitingCallNeverStartsForADeletedRecording fails if a call that waits for a start runs
// for the recording that starts, if the loop was told before that this one is deleted.
func TestAWaitingCallNeverStartsForADeletedRecording(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		for _, deleted := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/deleted %v", lc.name, deleted), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r, s, c := askAfterTheClose(t, lc.keeps)
					c.call(t, "c2", time.Time{})
					synctest.Wait()
					if deleted {
						r.l.SessionsDeleted([]string{"sess-2"})
					}
					s.done()
					r.endSession()
					r.startSession("sess-2")
					passSeconds(r, 5)
					if runs := r.tools.runsNow(); (len(runs) == 0) != deleted {
						t.Errorf("the functions %+v ran for sess-2, which was deleted: %v", runs, deleted)
					}
				})
			})
		}
	}
}

// TestAnAnswerThatWaitedForTheSaveIsSaidAfterTheNextEnd fails if the answer to a question
// that was said as a recording was being saved is cut off by the told end of its own
// recording: if its call waited 35 s for the start of the next one, if the call came after
// that start, and if the recording that was being saved goes on, as its end failed. Control:
// an answer to a question in a running recording is cut off, as at main.
func TestAnAnswerThatWaitedForTheSaveIsSaidAfterTheNextEnd(t *testing.T) {
	runParallel(t)
	const answer = "Her flight lands at nine."
	starts := func(r *loopRig, s *endingSessions) {
		s.done()
		r.endSession()
		r.startSession("sess-2")
	}
	for _, lc := range lifecycles {
		for _, tc := range []struct {
			name string
			run  func(t *testing.T, r *loopRig, s *endingSessions, c *fakeTalk)
			in   string
		}{
			{"its call waited for the start", func(t *testing.T, r *loopRig, s *endingSessions, c *fakeTalk) {
				c.call(t, "c2", time.Time{})
				passSeconds(r, 35)
				starts(r, s)
			}, "sess-2"},
			{"its call came after the start", func(t *testing.T, r *loopRig, s *endingSessions, c *fakeTalk) {
				passSeconds(r, 5)
				starts(r, s)
				c.call(t, "c2", time.Time{})
			}, "sess-2"},
			{"the saved recording goes on", func(t *testing.T, r *loopRig, s *endingSessions, c *fakeTalk) {
				c.call(t, "c2", time.Time{})
				passSeconds(r, 35)
				s.done()
				passSeconds(r, 3)
			}, "sess-1"},
		} {
			t.Run(lc.name+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r, s, c := askAfterTheClose(t, lc.keeps)
					tc.run(t, r, s, c)
					wantRun(t, r, c, "c2", tc.in)
					c.setPending(1) // the voice works on its answer
					passSeconds(r, 4)
					r.endSession()
					passSeconds(r, 20)
					if c.isClosed() || !r.exchangeOpen() {
						t.Fatal("the end of its recording cut off the late answer")
					}
					c.send(TalkEvent{Kind: Said, Text: answer})
					c.setPending(0)
					passSeconds(r, 20)
					if in := inRecords(t, r, "said", answer); !slices.Equal(in, []string{tc.in}) {
						t.Errorf("the answer is in the records of %q, want %s", in, tc.in)
					}
					if !c.isClosed() || r.exchangeOpen() {
						t.Error("the conversation goes on after the late answer, though its recording ended")
					}
				})
			})
		}
	}
	t.Run("it was said before the end", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r, s, c := askAfterTheClose(t, true)
			c.call(t, "c2", time.Time{})
			passSeconds(r, 35)
			s.done()
			r.endSession()
			r.startSession("sess-2")
			wantRun(t, r, c, "c2", "sess-2")
			c.send(TalkEvent{Kind: Said, Text: answer})
			c.setPending(0)
			passSeconds(r, 7)
			r.endSession()
			r.startSession("sess-3")
			r.hear("Wispr, and after that?", true)
			passSeconds(r, 6) // 13 s after the answer: its quiet is over
			if !c.isClosed() || r.exchangeWith("and after that?") == nil {
				t.Error("the next question waits on, though the voice before it did nothing since its answer")
			}
		})
	})
	t.Run("control: it did not wait", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := bubbleRig(t, true, nil)
			c := r.wake("what is happening?")
			c.call(t, "c1", time.Time{})
			wantRun(t, r, c, "c1", "sess-1")
			c.setPending(1)
			passSeconds(r, 4)
			r.endSession()
			synctest.Wait()
			if !c.isClosed() {
				t.Error("the end of its recording did not close the conversation")
			}
		})
	})
}

// TestWordsWithNoWakeWordOpenNoExchange fails if talk in the next recording opens an exchange
// there, or plays the wake sound, as an exchange that waited for a delete is still open for its
// answer, or still waits. Until the loop is told that the recording of that one ended, the talk
// is in that exchange; after that, in none. The control says it with the wake word.
func TestWordsWithNoWakeWordOpenNoExchange(t *testing.T) {
	runParallel(t)
	const talk = "and then we can start."
	for _, lc := range lifecycles {
		for _, c := range []struct {
			name                string
			waits, told, wakeIt bool
			in                  []string
		}{
			{name: "its answer is to come, the end is told", told: true},
			{name: "its answer is to come, the end is not told yet", in: []string{"sess-2"}},
			{name: "it waits, the end is told", waits: true, told: true},
			{name: "it waits, the end is not told yet", waits: true, in: []string{"sess-2"}},
			{name: "control: with the wake word", told: true, wakeIt: true, in: []string{"sess-3"}},
		} {
			t.Run(lc.name+"/"+c.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r := bubbleRig(t, lc.keeps, nil)
					r.wake("what is happening?").barrier(t)
					release := r.l.HoldCalls([]string{"sess-1"})
					r.setSession("")
					r.startSession("sess-2")
					r.hear("Wispr, what is next?", true)
					passSeconds(r, 2)
					deleted := func() *fakeTalk {
						r.l.SessionsDeleted([]string{"sess-1"})
						release()
						return r.waitOpen()
					}
					var next *fakeTalk
					if !c.waits {
						next = deleted()
					}
					if c.told {
						r.endSession()
					} else {
						r.setSession("")
					}
					r.startSession("sess-3")
					passSeconds(r, 1)
					if c.wakeIt {
						r.hear("Wispr, "+talk, true)
					} else {
						r.hear(talk, true)
					}
					passSeconds(r, 1)
					if c.waits {
						r.tap.mu.Lock()
						open := r.tap.out != nil
						r.tap.mu.Unlock()
						if open == c.told {
							t.Errorf("the voice of the question that waits hears the room: %v, want %v", open, !c.told)
						}
						next = deleted()
					}
					next.call(t, "c2", time.Time{})
					wantRun(t, r, next, "c2", "sess-2")
					passSeconds(r, 40)
					wakes := 2
					if c.wakeIt {
						wakes = 3
						r.waitOpen()
					}
					select {
					case <-r.voice.opened:
						t.Error("the talk opened a conversation of its own")
					default:
					}
					r.mu.Lock()
					heard := len(slices.DeleteFunc(slices.Clone(r.notes), func(n string) bool { return !strings.HasPrefix(n, EventWakeHeard+":") }))
					r.mu.Unlock()
					if heard != wakes {
						t.Errorf("the room heard the wake sound %d times, want %d", heard, wakes)
					}
					if in := inRecords(t, r, "heard", talk); !slices.Equal(in, c.in) {
						t.Errorf("the talk is in the records of %q, want %q", in, c.in)
					}
				})
			})
		}
	}
}

// TestAFunctionGetsNoWordsOfADeletedRecording fails if a function that begins after a
// recording is deleted gets words of it. They can be in the exchange of the recording
// before it, as the loop is told late of that one's end.
func TestAFunctionGetsNoWordsOfADeletedRecording(t *testing.T) {
	runParallel(t)
	const asked, secret = "what is happening?", "the code is four seven."
	for _, lc := range lifecycles {
		for _, tc := range []struct {
			name               string
			before, held, kept bool
		}{
			{name: "said in it"},
			{name: "said before it started", before: true},
			{name: "the call waited for another delete, which failed", held: true},
			{name: "control: it is not deleted", kept: true},
		} {
			t.Run(lc.name+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r := bubbleRig(t, lc.keeps, nil)
					c := r.wake(asked)
					if tc.before {
						r.setSession("")
						r.hear(secret, true)
					}
					r.setSession("sess-2")
					if !tc.before {
						r.hear(secret, true)
					}
					release := func() {}
					if tc.held {
						release = r.l.HoldCalls([]string{"sess-1"})
						c.call(t, "c1", time.Time{})
						synctest.Wait()
					}
					if !tc.kept {
						deleted := r.l.HoldCalls([]string{"sess-2"})
						r.l.SessionsDeleted([]string{"sess-2"})
						deleted()
					}
					release()
					if !tc.held {
						c.call(t, "c1", time.Time{})
					}
					wantRun(t, r, c, "c1", "sess-1")
					if heard := r.tools.runsNow()[0].Heard; !strings.Contains(heard, asked) || strings.Contains(heard, secret) != tc.kept {
						t.Errorf("the function got %q, want the question, and the words of sess-2 only if that is kept: %v", heard, tc.kept)
					}
					passSeconds(r, 30)
					if rows := r.rec.rows("heard"); len(rows) != 1 || strings.Contains(rows[0].Text, secret) != tc.kept {
						t.Errorf("the record of sess-1 has %+v, want one row, with the words of sess-2 only if that is kept: %v", rows, tc.kept)
					}
				})
			})
		}
	}
}
