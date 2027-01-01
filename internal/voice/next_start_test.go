package voice

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// nextAsk is a wake said after the first meeting's recording closed at 4 s,
// which the session manager places in the next start.
var nextAsk = []heardWord{{"Wispr,", 4.3, 4.6}, {"NEXT-ASK", 4.7, 5.0}, {"figure?", 5.1, 5.4}}

// TestAWakeReadAfterItsStartsMeetingWasDeletedReachesNoVoice fails if a wake
// the session manager placed in the next start, said after a meeting's
// recording closed, opens an exchange, or reaches a voice's seed or a
// function call, when the loop reads it only once the meeting that start
// settled on has started, stopped and been deleted: the wake is that
// meeting's, deleted, and no start still to settle takes it. The control is
// the same wake read at once, whose exchange takes that meeting.
func TestAWakeReadAfterItsStartsMeetingWasDeletedReachesNoVoice(t *testing.T) {
	for _, late := range []bool{true, false} {
		name := "read once its meeting was deleted"
		if !late {
			name = "control: read at once"
		}
		t.Run(name, func(t *testing.T) {
			runParallel(t)
			w := newWindowRig(t, whileSaved)
			a := w.startMeeting()
			done := w.endInWindow()
			wake := w.take(true, true, nextAsk...)
			if wake == nil {
				t.Fatal("control: the manager kept nothing of the wake")
			}
			if p := wake.Placement; p.Split != 0 || p.Gone != 0 {
				t.Fatalf("control: the wake is placed %+v; want every word in the start after %s", *p, a)
			}
			if !late {
				w.l.OnTranscript(wake)
				w.waitOpen()
				b := w.finishEnd(done, a)
				w.l.mu.Lock()
				ex, bound := w.l.ex, ""
				if ex != nil {
					bound = ex.sessionID
				}
				w.l.mu.Unlock()
				if bound != b {
					t.Errorf("control: the wake's exchange is open %t and bound to %q; want it open and bound to %s, which stores the wake", ex != nil, bound, b)
				}
				return
			}
			b := w.finishEnd(done, a)
			if !strings.Contains(w.storedText(b), "NEXT-ASK") {
				t.Fatalf("control: %s stores %q; want the wake", b, w.storedText(b))
			}
			if err := w.manager.StopSession(context.Background(), b); err != nil {
				t.Fatal(err)
			}
			w.waitHook(w.ended, b, "ended")
			w.drop("session delete", b)
			w.l.OnTranscript(wake)
			if w.exchangeOpen() {
				t.Errorf("the wake of %s, read once %s was deleted, opened an exchange", b, b)
				c := w.waitOpen()
				if seedHas(c.start.Seed, "NEXT-ASK") {
					t.Errorf("a conversation opened after %s's delete was seeded with its words: %+v", b, c.start.Seed.Recent)
				}
				c.call(t, "c1", w.clock.Now())
				never(t, "a call heard the words of "+b+", deleted", 200*time.Millisecond, func() bool {
					return slices.ContainsFunc(w.tools.runsNow(), func(run tools.Call) bool { return strings.Contains(run.Heard, "NEXT-ASK") })
				})
				return
			}
			w.say(2)
			w.hear(heardWord{"C-FIRST", 6.3, 6.7}, heardWord{"words.", 6.8, 7.2})
			next := w.nextStarted(b)
			w.say(2)
			w.hear(heardWord{"Wispr,", 8.3, 8.6}, heardWord{"C-QUESTION", 8.7, 9.0}, heardWord{"please.", 9.1, 9.4})
			c := w.waitOpen()
			if c.start.SessionID != next || !seedHas(c.start.Seed, "C-QUESTION") {
				t.Fatalf("control: the conversation opened in %q seeded with %+v; want one of %s with its wake", c.start.SessionID, c.start.Seed.Recent, next)
			}
			if seedHas(c.start.Seed, "NEXT-ASK") {
				t.Errorf("the conversation of %s was seeded with the words of %s, deleted: %+v", next, b, c.start.Seed.Recent)
			}
		})
	}
}

// TestAWakeWhileTheOldMeetingIsSavedOpensAnExchangeOfTheNext fails if a wake
// said after a meeting's recording closed, while its end runs and that
// meeting's exchange is still open, opens no exchange, or the old exchange
// hears it or the words said after it: the session manager places them in the
// next start, so the wake opens an exchange of that start, which takes the
// next meeting once it starts, and the old exchange ends with its meeting's
// words only. The control is a word said before the close, which the old
// exchange hears.
func TestAWakeWhileTheOldMeetingIsSavedOpensAnExchangeOfTheNext(t *testing.T) {
	for _, window := range []endWindow{whileSaved, whileWritten} {
		t.Run(string(window), func(t *testing.T) {
			runParallel(t)
			w := newWindowRig(t, window)
			a := w.startMeeting()
			w.hear(heardWord{"Wispr,", 2.2, 2.5}, heardWord{"A-ASK", 2.6, 3.0})
			w.waitOpen().toldAtOpen(t)
			w.l.mu.Lock()
			old := w.l.ex
			w.l.mu.Unlock()
			done := w.endInWindow()
			w.hear(heardWord{"A-TAIL", 3.2, 3.6})
			w.hear(nextAsk...)
			w.waitOpen()
			w.hear(heardWord{"NEXT-MORE", 5.5, 5.9})
			w.l.mu.Lock()
			ex := w.l.ex
			oldEnded := old.ended
			var heard string
			if ex != nil {
				heard, _, _ = ex.heardText()
			}
			w.l.mu.Unlock()
			if ex == nil || ex == old || !strings.Contains(heard, "NEXT-ASK") || !strings.Contains(heard, "NEXT-MORE") {
				t.Fatalf("the open exchange is %p (the old one %p), hearing %q; want a new one that hears the wake and the words after it", ex, old, heard)
			}
			if !oldEnded {
				t.Error("the old exchange is still open; want it ended at the wake of the next start")
			}
			b := w.finishEnd(done, a)
			drainRecord(t, w.loopRig)
			w.l.mu.Lock()
			bound := ex.sessionID
			w.l.mu.Unlock()
			if bound != b || !strings.Contains(w.storedText(b), "NEXT-ASK") {
				t.Errorf("the wake's exchange is bound to %q, and %s stores %q; want the exchange bound to %s, which stores the wake", bound, b, w.storedText(b), b)
			}
			var oldHeard []string
			for _, item := range w.rec.rows("heard") {
				if item.SessionID == a {
					oldHeard = append(oldHeard, item.Text)
				}
			}
			if text := strings.Join(oldHeard, " | "); strings.Contains(text, "NEXT-") {
				t.Errorf("%s's voice record holds the next start's words: %q", a, text)
			} else if !strings.Contains(text, "A-ASK") || !strings.Contains(text, "A-TAIL") {
				t.Errorf("control: %s's heard rows are %q; want its wake and the word said before the close", a, text)
			}
		})
	}
}

// TestAWakeOfTheNextStartSaidJustAfterTheOldWakeOpensItsOwnExchange fails if
// a second wake, said 0.2 s after the wake that opened the old meeting's
// exchange but after the old meeting's recording closed, is dropped: the
// session manager places it in the next start, so it ends the old exchange
// and opens an exchange that takes the next meeting, though its capture time,
// or its start on the socket, is within the tolerance that finds the final of
// the old exchange's own wake. The control is the same wake said 0.5 s after
// the old one, past that tolerance.
func TestAWakeOfTheNextStartSaidJustAfterTheOldWakeOpensItsOwnExchange(t *testing.T) {
	for _, gap := range []float64{0.2, 0.5} {
		for _, timed := range []bool{false, true} {
			name := fmt.Sprintf("said %.1f s after the old wake/capture times set=%t", gap, timed)
			if gap > finalMovesDuration.Seconds() {
				name = "control: " + name
			}
			t.Run(name, func(t *testing.T) {
				runParallel(t)
				w := newWindowRig(t, whileSaved)
				a := w.startMeeting()
				// With capture times, each word was captured when the stream
				// reached it, the clock being at the stream's 6 s.
				stamp := func(tr *Transcript) *Transcript {
					if timed {
						for i := range tr.Words {
							tr.Words[i].At = w.clock.Now().Add(time.Duration((tr.Words[i].Start - 6) * float64(time.Second)))
						}
					}
					return tr
				}
				w.l.OnTranscript(stamp(w.take(true, true, heardWord{"Wispr,", 3.8, 4.0})))
				w.waitOpen().toldAtOpen(t)
				w.l.mu.Lock()
				old := w.l.ex
				w.l.mu.Unlock()
				done := w.endInWindow()
				at := 3.8 + gap
				wake := stamp(w.take(true, true, heardWord{"Wispr,", at, at + 0.2}, heardWord{"NEXT-DISTINCT-ASK", at + 0.21, at + 0.45}))
				if p := wake.Placement; p.Split != 0 || p.Gone != 0 {
					t.Fatalf("control: the second wake is placed %+v; want every word in the start after %s", *p, a)
				}
				w.l.OnTranscript(wake)
				w.l.mu.Lock()
				ex, oldEnded := w.l.ex, old.ended
				heard := ""
				if ex != nil {
					heard, _, _ = ex.heardText()
				}
				w.l.mu.Unlock()
				if ex == nil || ex == old || !oldEnded || !strings.Contains(heard, "NEXT-DISTINCT-ASK") {
					t.Fatalf("the wake of the next start was dropped: the old exchange is still the open one %t, ended %t; the open exchange hears %q", ex == old, oldEnded, heard)
				}
				b := w.finishEnd(done, a)
				drainRecord(t, w.loopRig)
				w.l.mu.Lock()
				bound := ex.sessionID
				w.l.mu.Unlock()
				if bound != b {
					t.Errorf("the wake's exchange is bound to %q; want %s, which stores the wake", bound, b)
				}
				for _, item := range w.rec.rows("heard") {
					if item.SessionID == a && strings.Contains(item.Text, "NEXT-") {
						t.Errorf("%s's voice record holds the next start's words: %q", a, item.Text)
					}
				}
			})
		}
	}
}

// TestAWakeWhileTheOldMeetingIsSavedCallsOnceTheNextStarts fails if a call of
// a wake said after a meeting's recording closed, while its end runs, runs
// before the next meeting's start settles or in another meeting, does not run
// once that start settles, or, when the wake's exchange ends before that
// start, is left waiting instead of refused with its notice. The old
// meeting's exchange is open at the wake, or none is. It logs how long the
// call waited: the rest of the old meeting's end, which on the unit is the
// encode of its recording.
func TestAWakeWhileTheOldMeetingIsSavedCallsOnceTheNextStarts(t *testing.T) {
	for _, oldOpen := range []bool{false, true} {
		for _, startFirst := range []bool{true, false} {
			name := fmt.Sprintf("the old exchange open=%t/", oldOpen)
			if startFirst {
				name += "the next start settles first"
			} else {
				name += "the exchange ends first"
			}
			t.Run(name, func(t *testing.T) {
				runParallel(t)
				w := newWindowRig(t, whileSaved)
				a := w.startMeeting()
				if oldOpen {
					w.hear(heardWord{"Wispr,", 2.2, 2.5}, heardWord{"A-ASK", 2.6, 3.0})
					w.waitOpen().toldAtOpen(t)
				}
				done := w.endInWindow()
				wake := time.Now()
				w.hear(nextAsk...)
				c := w.waitOpen()
				c.toldAtOpen(t)
				c.call(t, "c1", w.clock.Now())
				c.barrier(t)
				never(t, "the call ran before the next meeting's start settled", 200*time.Millisecond, func() bool { return len(w.tools.runsNow()) > 0 })
				if startFirst {
					released := time.Now()
					b := w.finishEnd(done, a)
					run := w.tools.waitRun(t)
					ran := time.Now()
					if run.SessionID != b || !strings.Contains(run.Heard, "NEXT-ASK") {
						t.Errorf("the call ran in %q hearing %q; want it in %s, which stores its wake", run.SessionID, run.Heard, b)
					}
					t.Logf("the call waited %v from the wake, of which %v from the end of %s going on", ran.Sub(wake), ran.Sub(released), a)
					return
				}
				w.quietPastWork()
				eventually(t, "the waiting call refused with its notice", func() bool {
					answers := c.answersNow()
					return len(answers) == 1 && answers[0].callID == "c1" && answers[0].result.Status == tools.StatusRefused && strings.Contains(answers[0].result.Output, refusedUnbound)
				})
				b := w.finishEnd(done, a)
				never(t, "the refused call ran in "+b, 200*time.Millisecond, func() bool { return len(w.tools.runsNow()) > 0 })
			})
		}
	}
}
