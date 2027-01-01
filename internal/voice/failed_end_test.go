package voice

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// TestWordsAFailedEndLeftInItsMeetingReachNoSeedOfTheNext fails if words said
// after a meeting's recording closed, while its end ran, are in the seed of
// the next meeting's first conversation once that end failed and the meeting,
// which went on, stored them: the session manager placed them in the start
// after the meeting, so that start must settle on the meeting that stores
// them, or the next meeting takes them, also after a delete of the meeting or
// of its words. The end fails in its save or in its write. The control is the
// same end succeeding: the next meeting stores the words, and its seed holds
// them.
func TestWordsAFailedEndLeftInItsMeetingReachNoSeedOfTheNext(t *testing.T) {
	for _, window := range []endWindow{whileSaved, whileWritten} {
		for _, fails := range []bool{true, false} {
			for _, del := range []string{"no delete", "segment delete", "session delete"} {
				name := string(window) + "/the end fails/" + del
				if !fails {
					name = string(window) + "/control: the end succeeds/" + del
				}
				t.Run(name, func(t *testing.T) {
					runParallel(t)
					w := newEndingWindowRig(t, window, fails)
					a := w.startMeeting()
					done := w.endInWindow()
					w.hear(heardWord{"TAIL-WORDS", 4.3, 4.7}, heardWord{"salary.", 4.8, 5.2})
					b := ""
					if fails {
						if err := w.endReturns(done, a); err == nil {
							t.Fatal("control: the end that was to fail succeeded")
						}
						if now, _, _ := w.manager.SessionMarkAndStarts(); now != a {
							t.Fatalf("control: after the failed end the meeting is %q, want %s", now, a)
						}
					} else {
						b = w.finishEnd(done, a)
					}
					w.say(2)
					if fails {
						w.hear(heardWord{"A-MORE", 6.3, 6.7}, heardWord{"words.", 6.8, 7.2})
						if stored := w.storedText(a); !strings.Contains(stored, "TAIL-WORDS") {
							t.Fatalf("control: %s stores %q; want the words said while its end ran", a, stored)
						}
						if err := w.manager.StopSession(context.Background(), a); err != nil {
							t.Fatal(err)
						}
						w.waitHook(w.ended, a, "ended")
					}
					w.drop(del, a)
					w.say(2)
					w.hear(heardWord{"B-FIRST", 8.3, 8.7}, heardWord{"words.", 8.8, 9.2})
					if b == "" {
						b = w.nextStarted(a)
					}
					w.say(2)
					w.hear(heardWord{"Wispr,", 10.3, 10.6}, heardWord{"B-QUESTION", 10.7, 11.0}, heardWord{"please.", 11.1, 11.4})
					c := w.waitOpen()
					if c.start.SessionID != b || !seedHas(c.start.Seed, "B-FIRST") || !seedHas(c.start.Seed, "B-QUESTION") {
						t.Fatalf("control: the conversation opened in %q seeded with %+v; want one of %s with its own words", c.start.SessionID, c.start.Seed.Recent, b)
					}
					held := seedHas(c.start.Seed, "TAIL-WORDS")
					if fails && held {
						t.Errorf("the words %s stored after its end failed are in %s's seed (%s): %+v", a, b, del, c.start.Seed.Recent)
					}
					if !fails && (!held || !strings.Contains(w.storedText(b), "TAIL-WORDS")) {
						t.Errorf("control: %s stores %q and its seed is %+v; want the words said after %s's recording closed in both", b, w.storedText(b), c.start.Seed.Recent, a)
					}
				})
			}
		}
	}
}

// TestAWakeInAFailedEndsWindowGoesWithTheMeetingThatStoresIt fails if the
// exchange of a wake said after a meeting's recording closed, while its end
// ran, does not take that meeting once the end failed and the meeting, which
// went on, stored the wake: its call must run in that meeting while it
// records, with what the room said there since, and no call may carry the
// wake's words once that meeting is deleted and the next one starts. The end
// fails in its save or in its write.
func TestAWakeInAFailedEndsWindowGoesWithTheMeetingThatStoresIt(t *testing.T) {
	const (
		callRuns    = "the call"
		afterDelete = "the meeting deleted, then the next starts"
	)
	for _, window := range []endWindow{whileSaved, whileWritten} {
		for _, then := range []string{callRuns, afterDelete} {
			t.Run(string(window)+"/"+then, func(t *testing.T) {
				runParallel(t)
				w := newEndingWindowRig(t, window, true)
				a := w.startMeeting()
				done := w.endInWindow()
				w.hear(heardWord{"Wispr,", 4.3, 4.6}, heardWord{"TAIL-ASK", 4.7, 5.0}, heardWord{"salary.", 5.1, 5.4})
				c := w.waitOpen()
				c.toldAtOpen(t)
				if err := w.endReturns(done, a); err == nil {
					t.Fatal("control: the end that was to fail succeeded")
				}
				w.say(2)
				w.hear(heardWord{"A-MORE", 6.3, 6.7}, heardWord{"detail.", 6.8, 7.2})
				if stored := w.storedText(a); !strings.Contains(stored, "TAIL-ASK") || !strings.Contains(stored, "A-MORE") {
					t.Fatalf("control: %s stores %q; want the wake and the words after it", a, stored)
				}
				c.call(t, "c1", w.clock.Now())
				if then == callRuns {
					run := w.tools.waitRun(t)
					if run.SessionID != a || !strings.Contains(run.Heard, "TAIL-ASK") || !strings.Contains(run.Heard, "A-MORE") {
						t.Errorf("the call of the wake %s stores ran in %q hearing %q; want it in %s, hearing the wake and the words after it", a, run.SessionID, run.Heard, a)
					}
					return
				}
				c.barrier(t)
				if err := w.manager.StopSession(context.Background(), a); err != nil {
					t.Fatal(err)
				}
				w.waitHook(w.ended, a, "ended")
				w.drop("session delete", a)
				w.say(2)
				w.hear(heardWord{"B-FIRST", 8.3, 8.7}, heardWord{"words.", 8.8, 9.2})
				b := w.nextStarted(a)
				never(t, "a call in "+b+" heard the words of "+a+", deleted", 200*time.Millisecond, func() bool {
					return slices.ContainsFunc(w.tools.runsNow(), func(run tools.Call) bool {
						return run.SessionID == b && strings.Contains(run.Heard, "TAIL-ASK")
					})
				})
			})
		}
	}
}
