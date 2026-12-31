package voice

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// The conversation of these tests' late answer is gone before the start of its
// recorder session. The answer waits for that start as long as an idle voice's
// session stays open.

// goes are the ways that a conversation goes by itself.
var goes = []struct {
	name string
	do   func(r *loopRig, c *fakeTalk)
}{
	{"the voice's session ends", func(_ *loopRig, c *fakeTalk) { c.endEvents() }},
	{"its work is done", func(r *loopRig, c *fakeTalk) {
		c.setPending(0)
		r.clock.Advance(loopIdleClose)
	}},
}

// goneRig is lateAnswerRig with no recorder session, whose conversation says
// unboundAnswer after its exchange, decided to wait or not decided, and is gone.
func goneRig(t *testing.T, keeps, decided bool, how func(*loopRig, *fakeTalk)) (*loopRig, *heldRecorder, *fakeTalk) {
	t.Helper()
	r, rec, c := lateAnswerRig(t, keeps, noSession)
	keys := sayUndecided(t, c, 3301, unboundAnswer)
	if decided {
		decide(t, r, c, OutcomeHeld, keys...)
	}
	how(r, c)
	eventually(t, "the conversation gone", r.noTalks)
	if rows := rec.all(); len(rows) != 0 && r.l.sessionNow() == "" {
		t.Fatalf("control: the record holds %+v before any session", rows)
	}
	return r, rec, c
}

// lostAnswers are the loop's log lines that say an answer was dropped.
func lostAnswers(r *loopRig) []string {
	return slices.DeleteFunc(r.logsNow(), func(line string) bool { return !strings.Contains(line, "answer that waited for a recording session") })
}

// A late answer whose conversation is gone before its recorder session starts is
// told at the first wake of that session, as one that the start found open is.
// The control: the start came first.
func TestALateAnswerOutlivesAConversationGoneBeforeTheStart(t *testing.T) {
	runParallel(t)
	for _, start := range []struct {
		name  string
		first func(*loopRig) // before the conversation goes
		then  func(*loopRig)
	}{
		{"control: it comes first", func(r *loopRig) { r.setSession("sess-1") }, func(r *loopRig) { r.l.SessionStarted("sess-1", 1) }},
		{"the hook", nil, func(r *loopRig) { r.startSession("sess-1") }},
		{"a wake before the hook", nil, func(r *loopRig) { r.setSession("sess-1") }},
		{"a deletion before the hook", nil, func(r *loopRig) {
			r.setSession("sess-1")
			r.l.SegmentsDeleted("sess-1")
			r.l.SessionStarted("sess-1", 1)
		}},
		{"a deletion after the hook", nil, func(r *loopRig) {
			r.startSession("sess-1")
			r.l.SegmentsDeleted("sess-1")
		}},
	} {
		for _, how := range goes {
			for _, lc := range lifecycles {
				for _, decided := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/%s/decided %v", start.name, how.name, lc.name, decided), func(t *testing.T) {
						r, rec, _ := goneRig(t, lc.keeps, decided, func(r *loopRig, c *fakeTalk) {
							if start.first != nil {
								start.first(r)
							}
							how.do(r, c)
						})
						start.then(r)
						openAnother(t, r, lc.keeps).is(t, []string{unboundAnswer}, !decided)
						drainRecord(t, r)
						if held := heldTexts(rec); !slices.Equal(held, []string{unboundAnswer}) {
							t.Errorf("the record holds %q, want the answer once", held)
						}
						if lost := lostAnswers(r); len(lost) != 0 {
							t.Errorf("the loop logged %q", lost)
						}
					})
				}
			}
		}
	}
}

// The answer waits as well when the voice's events outlast its close, and the
// loop forgets the conversation before they end.
func TestALateAnswerOutlivesACloseThatTheEventsOutlast(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r, rec, c := goneRig(t, lc.keeps, false, func(r *loopRig, c *fakeTalk) {
				c.mu.Lock()
				c.lingers = true
				c.mu.Unlock()
				goes[1].do(r, c)
			})
			select {
			case <-c.stop:
				t.Fatal("control: the voice's events ended with its close")
			default:
			}
			r.startSession("sess-1")
			openAnother(t, r, lc.keeps).is(t, []string{unboundAnswer}, true)
			c.endEvents()
			drainRecord(t, r)
			if held := heldTexts(rec); !slices.Equal(held, []string{unboundAnswer}) {
				t.Errorf("the record holds %q, want the answer once", held)
			}
			if lost := lostAnswers(r); len(lost) != 0 {
				t.Errorf("the loop logged %q", lost)
			}
		})
	}
}

// Two answers that wait for one start are told in the order of their exchanges,
// also when the conversation of the first is still open and that of the second
// is gone. Each is told until the room hears it.
func TestAnswersThatWaitForAStartAreToldInTheirOrder(t *testing.T) {
	runParallel(t)
	r, rec, c := lateAnswerRig(t, false, noSession)
	decide(t, r, c, OutcomeHeld, sayUndecided(t, c, 3401, "The first answer is ready.")...)
	next := goAhead(t, r, c, false)
	next.is(t, nil, false)
	next.by.setPending(1)
	r.quietPastWork()
	decide(t, r, next.by, OutcomeHeld, sayUndecided(t, next.by, 3402, "Friday suits everybody.")...)
	next.by.endEvents()
	eventually(t, "the second conversation gone", func() bool { return r.countTalks() == 1 })
	r.startSession("sess-1")
	if exchanges := tellsOnce(t, r, rec, "The first answer is ready.", "Friday suits everybody."); !slices.Equal(exchanges, []int{1, 2}) {
		t.Errorf("the answers are of the exchanges %v, want 1 and 2", exchanges)
	}
}

// An answer whose conversation is gone waits for a start as long as an idle
// voice's session stays open. A start that settled by then takes it, also when
// the loop is told of it later. After that the answer is dropped, and the log
// says so without its words.
func TestAnAnswerWaitsForAStartAsLongAsAnIdleVoice(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name string
		at   time.Duration // when the start settles, from the limit
		hook time.Duration // how much later the loop is told of it
		told bool
	}{
		{"1 ms before the limit", -time.Millisecond, 0, true},
		{"1 ms before it, and the hook 1 ms after", -time.Millisecond, 2 * time.Millisecond, true},
		{"1 ms after it", time.Millisecond, 0, false},
	} {
		for _, lc := range lifecycles {
			for _, decided := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/decided %v", tc.name, lc.name, decided), func(t *testing.T) {
					r, rec, _ := goneRig(t, lc.keeps, decided, goes[0].do)
					r.clock.Advance(loopIdleClose + tc.at)
					r.setSession("sess-1")
					r.clock.Advance(tc.hook)
					r.l.SessionStarted("sess-1", 1)
					var want []string
					if tc.told {
						want = []string{unboundAnswer}
					}
					openAnother(t, r, lc.keeps).is(t, want, tc.told && !decided)
					r.clock.Advance(loopIdleClose) // past the limit
					drainRecord(t, r)
					if held := heldTexts(rec); !slices.Equal(held, want) {
						t.Errorf("the record holds %q, want %q", held, want)
					}
					lost := lostAnswers(r)
					if dropped := len(lost) == 1; dropped == tc.told || len(lost) > 1 || strings.Contains(strings.Join(lost, " "), "answer before the start") {
						t.Errorf("the loop logged %q; want one line with none of the words when the answer is dropped, else none", lost)
					}
				})
			}
		}
	}
}

// A closing gate or the mute button ends an answer that waits for a start, as it
// ends the held results of a session: what was said before a pause reaches no
// later session. It does so whether the answer's conversation is gone, goes with
// it, or still closes when the next session starts, also when a line of that
// session is deleted then. The control: the voice turned off and on, which ends no
// held result.
func TestAnAnswerFromBeforeAPauseReachesNoLaterSession(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name string
		do   func(*loopRig)
		told bool
	}{
		{"a closing gate", (*loopRig).closeGate, false},
		{"the mute button", func(r *loopRig) { r.l.Stop("Jabra button") }, false},
		{"control: the voice off and on", func(r *loopRig) { r.setEnabled(false); r.setEnabled(true) }, true},
	} {
		for _, conversation := range []string{"is gone", "goes", "still closes at the start", "still closes at a deletion after it"} {
			for _, lc := range lifecycles {
				t.Run(fmt.Sprintf("%s/the conversation %s/%s", tc.name, conversation, lc.name), func(t *testing.T) {
					r, rec, c := lateAnswerRig(t, lc.keeps, noSession)
					decide(t, r, c, OutcomeHeld, sayUndecided(t, c, 3301, unboundAnswer)...)
					if conversation == "is gone" {
						c.endEvents()
						eventually(t, "the conversation gone", r.noTalks)
					}
					if strings.HasPrefix(conversation, "still closes") {
						closes := make(chan struct{})
						c.mu.Lock()
						c.closeGate = closes
						c.mu.Unlock()
						tc.do(r)
						r.startSession("sess-1")
						if conversation == "still closes at a deletion after it" {
							r.l.SegmentsDeleted("sess-1")
						}
						close(closes)
						eventually(t, "the conversation gone", r.noTalks)
					} else {
						tc.do(r)
						eventually(t, "the conversation gone", r.noTalks)
						r.startSession("sess-1")
					}
					drainRecord(t, r)
					var want []string
					if tc.told {
						want = []string{unboundAnswer}
					}
					if held := heldTexts(rec); !slices.Equal(held, want) {
						t.Errorf("the record holds %q, want %q", held, want)
					}
					openAnother(t, r, lc.keeps).is(t, want, false)
					lost := lostAnswers(r)
					if dropped := len(lost) == 1; dropped == tc.told {
						t.Errorf("the loop logged %q; want one line when the answer is dropped, else none", lost)
					}
				})
			}
		}
	}
}

// A pause that comes just after the start, before the loop is told of it, leaves
// the answer in the record of the session that started, whose end the pause is.
func TestAPauseJustAfterTheStartLeavesTheAnswerInItsRecord(t *testing.T) {
	runParallel(t)
	for _, gone := range []bool{false, true} {
		t.Run(fmt.Sprintf("its conversation is gone %v", gone), func(t *testing.T) {
			r, rec, c := lateAnswerRig(t, true, noSession)
			decide(t, r, c, OutcomeHeld, sayUndecided(t, c, 3301, unboundAnswer)...)
			if gone {
				c.endEvents()
				eventually(t, "the conversation gone", r.noTalks)
			}
			r.setSession("sess-1")
			r.closeGate()
			r.l.SessionStarted("sess-1", 1)
			r.endSession()
			eventually(t, "the conversation gone", r.noTalks)
			drainRecord(t, r)
			if rows := rec.rows("said"); len(rows) != 1 || rows[0].SessionID != "sess-1" || rows[0].Text != unboundAnswer || rows[0].Held {
				t.Errorf("the record holds %+v, want the answer in sess-1, waiting no more", rows)
			}
			if lost := lostAnswers(r); len(lost) != 0 {
				t.Errorf("the loop logged %q", lost)
			}
		})
	}
}

// An answer that waits for a start goes with the session that started, when that
// is deleted before the loop is told of the start. The loop logs nothing of it,
// as of a held result of a deleted session: the deletion has its own line.
func TestAnAnswerOfADeletedStartIsDropped(t *testing.T) {
	runParallel(t)
	for _, closes := range []bool{false, true} {
		t.Run(fmt.Sprintf("its conversation still closes %v", closes), func(t *testing.T) {
			r, rec, c := lateAnswerRig(t, true, noSession)
			decide(t, r, c, OutcomeHeld, sayUndecided(t, c, 3301, unboundAnswer)...)
			gate := make(chan struct{})
			if closes {
				c.mu.Lock()
				c.closeGate = gate
				c.mu.Unlock()
			}
			tk := r.talkOf(t, c)
			c.endEvents()
			eventually(t, "the conversation closing, or gone", func() bool {
				r.l.mu.Lock()
				defer r.l.mu.Unlock()
				return tk.closing && tk.isGone != closes
			})
			r.setSession("sess-1")
			r.setSession("")
			r.l.SessionsDeleted([]string{"sess-1"})
			close(gate)
			eventually(t, "the conversation gone", r.noTalks)
			r.l.SessionStarted("sess-1", 1)
			drainRecord(t, r)
			if rows := rec.all(); len(rows) != 0 {
				t.Errorf("the record holds %+v of the deleted session", rows)
			}
			r.startSession("sess-2")
			openAnother(t, r, true).is(t, nil, false)
			if lost := lostAnswers(r); len(lost) != 0 {
				t.Errorf("the loop logged %q", lost)
			}
		})
	}
}

// At a shutdown the log names an answer that waits for a start: no record holds
// it.
func TestAShutdownLogsAnAnswerThatWaitsForAStart(t *testing.T) {
	runParallel(t)
	for _, gone := range []bool{false, true} {
		t.Run(fmt.Sprintf("its conversation is gone %v", gone), func(t *testing.T) {
			r, _, c := lateAnswerRig(t, true, noSession)
			decide(t, r, c, OutcomeHeld, sayUndecided(t, c, 3301, unboundAnswer)...)
			if gone {
				c.endEvents()
				eventually(t, "the conversation gone", r.noTalks)
			}
			r.l.Close()
			if lost := lostAnswers(r); len(lost) != 1 {
				t.Errorf("the loop logged %q, want one line", lost)
			}
		})
	}
}
