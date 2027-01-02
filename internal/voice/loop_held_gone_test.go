package voice

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// The conversation of these tests' late answer is gone before the start of its
// recorder session. The answer waits for that start as long as an idle voice's
// session stays open.

// eventsEnd has the voice's session end by itself.
func eventsEnd(_ *loopRig, c *fakeTalk) { c.endEvents() }

// workDone has the conversation close because its work is done.
func workDone(r *loopRig, c *fakeTalk) {
	c.setPending(0)
	r.clock.Advance(loopIdleClose)
}

// goes are the ways that a conversation goes by itself.
var goes = []struct {
	name string
	do   func(r *loopRig, c *fakeTalk)
}{
	{"the voice's session ends", eventsEnd},
	{"its work is done", workDone},
}

// waitingRig is lateAnswerRig with no recorder session, whose conversation says
// unboundAnswer after its exchange, decided to wait or not decided.
func waitingRig(t *testing.T, keeps, decided bool) (*loopRig, *heldRecorder, *fakeTalk) {
	t.Helper()
	r, rec, c := lateAnswerRig(t, keeps, noSession)
	keys := sayUndecided(t, c, 3301, unboundAnswer)
	if decided {
		decide(t, r, c, OutcomeHeld, keys...)
	}
	return r, rec, c
}

// goneRig is waitingRig whose conversation is gone, by how.
func goneRig(t *testing.T, keeps, decided bool, how func(*loopRig, *fakeTalk)) (*loopRig, *heldRecorder, *fakeTalk) {
	t.Helper()
	r, rec, c := waitingRig(t, keeps, decided)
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

// wantLost fails t unless the loop logged n times that an answer was dropped,
// and never its words.
func wantLost(t *testing.T, r *loopRig, n int) {
	t.Helper()
	if lost := lostAnswers(r); len(lost) != n || strings.Contains(strings.Join(lost, " "), "before the start") { // as unboundAnswer has
		t.Errorf("the loop logged %q; want %d line(s) that an answer was dropped, without its words", lost, n)
	}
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
						wantLost(t, r, 0)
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
				workDone(r, c)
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
			wantLost(t, r, 0)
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

// twoWaiting has c, the kept voice of a waitingRig, say one more answer that
// waits, in one more exchange.
func twoWaiting(t *testing.T, r *loopRig, c *fakeTalk, second string) {
	t.Helper()
	goAhead(t, r, c, true).is(t, nil, false)
	c.setPending(1)
	r.quietPastWork()
	decide(t, r, c, OutcomeHeld, sayUndecided(t, c, 3302, second)...)
}

// The answers of two exchanges wait for one start. It settles while the loop asks
// for it: no answer is lost, and the next wake tells both in their order. The
// control: it settled before.
func TestAStartThatSettlesAsTheLoopLooksLosesNoAnswer(t *testing.T) {
	runParallel(t)
	const second = "Friday suits everybody."
	for _, during := range []bool{false, true} {
		t.Run(fmt.Sprintf("while the loop asks %v", during), func(t *testing.T) {
			// Under the loop's lock: its looks since the conversation is gone.
			gone, looks := false, 0
			r, rec, c := lateAnswerRigWith(t, true, func(cfg *LoopConfig, r *loopRig, _ *heldRecorder) {
				noSession(r)
				look := cfg.SessionOfStart
				cfg.SessionOfStart = func(seq uint64) string {
					id := look(seq)
					if gone {
						if looks++; looks == 1 && during {
							startSettles(r)
						}
					}
					return id
				}
			})
			decide(t, r, c, OutcomeHeld, sayUndecided(t, c, 3301, unboundAnswer)...)
			twoWaiting(t, r, c, second)
			c.endEvents()
			eventually(t, "the conversation gone", r.noTalks)
			r.l.mu.Lock()
			gone = true
			r.l.mu.Unlock()
			if !during {
				startSettles(r)
			}
			r.l.SegmentsDeleted("sess-0") // a line of an earlier meeting: the loop asks
			r.l.mu.Lock()
			asked := looks
			r.l.mu.Unlock()
			if asked == 0 {
				t.Fatal("control: the loop did not ask for the start")
			}
			r.l.SessionStarted("sess-1", 1)
			openAnother(t, r, true).is(t, []string{unboundAnswer, second}, false)
			drainRecord(t, r)
			if held := heldTexts(rec); !slices.Equal(held, []string{unboundAnswer, second}) {
				t.Errorf("the record holds %q, want both answers once", held)
			}
			wantLost(t, r, 0)
		})
	}
}

// The answers of one conversation's two exchanges wait for different starts. The
// later start takes its own answer only, and the other waits on until its limit:
// the log then says that it was dropped. No wake makes such a conversation today,
// so the test sets what the second exchange waits for.
func TestALaterStartLeavesTheAnswerOfAnotherWaiting(t *testing.T) {
	runParallel(t)
	const second = "Friday suits everybody."
	r, rec, c := waitingRig(t, true, true)
	twoWaiting(t, r, c, second)
	tk := r.talkOf(t, c)
	r.l.mu.Lock()
	tk.exchanges[1].openSeq = 1
	r.l.mu.Unlock()
	c.endEvents()
	eventually(t, "the conversation gone", r.noTalks)
	r.mu.Lock()
	r.seq = 1 // the first start, whose session the loop cannot name
	r.mu.Unlock()
	r.startSession("sess-2")
	drainRecord(t, r)
	if held := heldTexts(rec); !slices.Equal(held, []string{second}) {
		t.Errorf("the record holds %q, want the answer of the second start", held)
	}
	wantLost(t, r, 0)
	r.clock.Advance(loopIdleClose)
	wantLost(t, r, 1)
	drainRecord(t, r)
	if held := heldTexts(rec); !slices.Equal(held, []string{second}) {
		t.Errorf("after the limit the record holds %q, want the answer of the second start", held)
	}
}

// heldTimers keeps back the timers of d that r's loop sets from now on, once they
// are due, until run: a timer can run late. run fails the test when none was due.
func heldTimers(t *testing.T, r *loopRig, d time.Duration) (run func()) {
	due := make(chan func(), 8)
	r.l.mu.Lock()
	defer r.l.mu.Unlock()
	after := r.l.after
	r.l.after = func(wait time.Duration, f func()) loopTimer {
		if wait == d {
			return after(wait, func() { due <- f })
		}
		return after(wait, f)
	}
	return func() {
		t.Helper()
		for n := 0; ; n++ {
			select {
			case f := <-due:
				f()
			default:
				if n == 0 {
					t.Errorf("control: no timer of %v was due", d)
				}
				return
			}
		}
	}
}

// An answer whose conversation is gone waits for a start as long as an idle
// voice's session stays open. A start that settled before then takes it, also when
// the loop is told of it later. After that the answer is dropped, and the log
// says so without its words. When the limit's timer runs changes none of this.
func TestAnAnswerWaitsForAStartAsLongAsAnIdleVoice(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name string
		at   time.Duration // when the start settles, from the limit
		hook time.Duration // how much later the loop is told of it
		late bool          // the limit's timer runs after the next wake
		del  bool          // the session that started is deleted, before that timer runs
		told bool
	}{
		{name: "1 ms before the limit", at: -time.Millisecond, told: true},
		{name: "1 ms before it, and the hook 1 ms after", at: -time.Millisecond, hook: 2 * time.Millisecond, told: true},
		{name: "1 ms before it, and the hook 1 ms after, before the timer", at: -time.Millisecond, hook: 2 * time.Millisecond, late: true, told: true},
		{name: "at it, before the timer", late: true},
		{name: "1 ms after it", at: time.Millisecond},
		{name: "1 ms after it, before the timer", at: time.Millisecond, late: true},
		{name: "1 ms after it, and deleted before the timer", at: time.Millisecond, late: true, del: true},
	} {
		for _, lc := range lifecycles {
			for _, decided := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/decided %v", tc.name, lc.name, decided), func(t *testing.T) {
					timers := func() {}
					r, rec, _ := goneRig(t, lc.keeps, decided, func(r *loopRig, c *fakeTalk) {
						if tc.late {
							timers = heldTimers(t, r, loopIdleClose)
						}
						eventsEnd(r, c)
					})
					r.clock.Advance(loopIdleClose + tc.at)
					r.setSession("sess-1")
					r.clock.Advance(tc.hook)
					r.l.SessionStarted("sess-1", 1)
					if tc.del {
						r.l.SessionsDeleted([]string{"sess-1"})
					}
					var want []string
					lost := 1
					if tc.told {
						want, lost = []string{unboundAnswer}, 0
					}
					openAnother(t, r, lc.keeps).is(t, want, tc.told && !decided)
					timers()
					r.clock.Advance(loopIdleClose) // past the limit
					drainRecord(t, r)
					if held := heldTexts(rec); !slices.Equal(held, want) {
						t.Errorf("the record holds %q, want %q", held, want)
					}
					wantLost(t, r, lost)
				})
			}
		}
	}
}

// A start that settles exactly at the limit is too late, whichever comes first: the
// start, the limit's timer, or the timer's look for a start, which the start follows.
func TestAStartAtTheLimitIsLateInEveryOrder(t *testing.T) {
	runParallel(t)
	for _, order := range []string{"the start first", "the timer first", "the start after the timer's look"} {
		t.Run(order, func(t *testing.T) {
			looked := func() {} // under the loop's lock, after each look for a start
			r, rec, c := lateAnswerRigWith(t, true, func(cfg *LoopConfig, r *loopRig, _ *heldRecorder) {
				noSession(r)
				look := cfg.SessionOfStart
				cfg.SessionOfStart = func(seq uint64) string {
					defer func() { looked() }()
					return look(seq)
				}
			})
			decide(t, r, c, OutcomeHeld, sayUndecided(t, c, 3301, unboundAnswer)...)
			timer := heldTimers(t, r, loopIdleClose)
			c.endEvents()
			eventually(t, "the conversation gone", r.noTalks)
			r.clock.Advance(loopIdleClose)
			switch order {
			case "the start first":
				r.startSession("sess-1")
				timer()
			case "the timer first":
				timer()
				r.startSession("sess-1")
			default:
				r.l.mu.Lock()
				looked = sync.OnceFunc(func() { startSettles(r) })
				r.l.mu.Unlock()
				timer()
				r.l.mu.Lock()
				looked = func() {}
				r.l.mu.Unlock()
				if r.l.sessionNow() == "" {
					t.Fatal("control: the timer did not look for a start")
				}
				r.l.SessionStarted("sess-1", 1)
			}
			openAnother(t, r, true).is(t, nil, false)
			drainRecord(t, r)
			if held := heldTexts(rec); len(held) != 0 {
				t.Errorf("the record holds %q, want nothing", held)
			}
			wantLost(t, r, 1)
		})
	}
}

// Two conversations wait for one start, and the room heard the second say the
// first one's answer again. A start within the second's limit takes what the room
// heard too, and that ends the first one's answer. After that limit only the first
// takes the start, and its answer still waits, also when the limit's timer has not
// run yet.
func TestWhatTheRoomHeardEndsNoAnswerPastItsLimit(t *testing.T) {
	runParallel(t)
	const second = "Friday suits everybody."
	for _, tc := range []struct {
		name string
		at   time.Duration // when the start settles, from the second's limit
		late bool          // the limit's timer runs after the next wake
		told []string
		lost int
	}{
		{name: "1 ms before it", at: -time.Millisecond, told: []string{second}},
		{name: "at it, before the timer", late: true, told: []string{unboundAnswer}, lost: 1},
		{name: "1 ms after it", at: time.Millisecond, told: []string{unboundAnswer}, lost: 1},
		{name: "1 ms after it, before the timer", at: time.Millisecond, late: true, told: []string{unboundAnswer}, lost: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, rec, c := lateAnswerRig(t, false, noSession)
			decide(t, r, c, OutcomeHeld, sayUndecided(t, c, 3501, unboundAnswer)...)
			next := goAhead(t, r, c, false).by
			decide(t, r, next, OutcomeConfirmed, sayUndecided(t, next, 3502, unboundAnswer)...)
			next.setPending(1)
			r.quietPastWork()
			decide(t, r, next, OutcomeHeld, sayUndecided(t, next, 3503, second)...)
			timers := func() {}
			if tc.late {
				timers = heldTimers(t, r, loopIdleClose)
			}
			next.endEvents()
			eventually(t, "the second conversation gone", func() bool { return r.countTalks() == 1 })
			r.clock.Advance(loopIdleClose / 2)
			c.endEvents()
			eventually(t, "the first conversation gone", r.noTalks)
			r.clock.Advance(loopIdleClose/2 + tc.at)
			r.startSession("sess-1")
			openAnother(t, r, false).is(t, tc.told, false)
			r.clock.Advance(loopIdleClose)
			timers()
			drainRecord(t, r)
			if held := heldTexts(rec); !slices.Equal(held, tc.told) {
				t.Errorf("the record holds %q, want %q", held, tc.told)
			}
			wantLost(t, r, tc.lost)
		})
	}
}

// A closing gate or the mute button ends an answer that waits for a start, as it
// ends the held results of a session: what was said before a pause reaches no
// later session. It does so whether the answer's conversation is gone, goes with
// it, or still closes when the next session starts, also when a line of that
// session, or all of it, is deleted then. The control: the voice turned off and on,
// which ends no held result.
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
		for _, cv := range []struct {
			name    string
			gone    bool // before the pause
			closes  bool // still, at the start
			deletes bool // and a line of the session is deleted then
			erases  bool // and the session is deleted then, which ends the control's answer
		}{
			{name: "is gone", gone: true},
			{name: "goes"},
			{name: "still closes at the start", closes: true},
			{name: "still closes at a deletion after it", closes: true, deletes: true},
			{name: "still closes as that session is deleted", closes: true, erases: true},
		} {
			for _, lc := range lifecycles {
				t.Run(fmt.Sprintf("%s/the conversation %s/%s", tc.name, cv.name, lc.name), func(t *testing.T) {
					r, rec, c := waitingRig(t, lc.keeps, true)
					if cv.gone {
						c.endEvents()
						eventually(t, "the conversation gone", r.noTalks)
					}
					if cv.closes {
						closes := make(chan struct{})
						c.mu.Lock()
						c.closeGate = closes
						c.mu.Unlock()
						tc.do(r)
						r.startSession("sess-1")
						if cv.deletes {
							r.l.SegmentsDeleted("sess-1")
						}
						if cv.erases {
							drainRecord(t, r) // the control's answer is in the record
							r.setSession("")
							rec.eraseSession("sess-1")
							r.l.SessionsDeleted([]string{"sess-1"})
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
					lost := 1
					if tc.told {
						want, lost = []string{unboundAnswer}, 0
					}
					if tc.told && cv.erases {
						want = nil
					}
					if held := heldTexts(rec); !slices.Equal(held, want) {
						t.Errorf("the record holds %q, want %q", held, want)
					}
					openAnother(t, r, lc.keeps).is(t, want, false)
					wantLost(t, r, lost)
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
			r, rec, c := waitingRig(t, true, true)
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
			wantLost(t, r, 0)
		})
	}
}

// No answer sound follows a closing gate or the mute button, and the waiting
// light stays off: not that of an answer whose start the loop finds only then, or
// whose record it has still to write, whether the answer's conversation is open
// or gone. The control: nothing stops the voice.
func TestNoAnswerSoundFollowsAStop(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name   string
		do     func(*loopRig)
		sounds int
	}{
		{"a closing gate", (*loopRig).closeGate, 0},
		{"the mute button", func(r *loopRig) { r.l.Stop("Jabra button") }, 0},
		{"control: no stop", func(r *loopRig) { r.l.SessionStarted("sess-1", 1) }, 1},
	} {
		for _, gone := range []bool{false, true} {
			for _, told := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/its conversation is gone %v/the loop knows of the start %v", tc.name, gone, told), func(t *testing.T) {
					r, rec, c := waitingRig(t, true, true)
					if gone {
						c.endEvents()
						eventually(t, "the conversation gone", r.noTalks)
					}
					release := holdQueue(r)
					r.setSession("sess-1")
					if told {
						r.l.SessionStarted("sess-1", 1)
					}
					tc.do(r)
					release()
					drainRecord(t, r)
					waitSounds(t, r.l)
					if rows := rec.rows("said"); len(rows) != 1 || rows[0].SessionID != "sess-1" {
						t.Errorf("control: the record holds %+v, want the answer in sess-1", rows)
					}
					if ready, chimes := r.count("answer_ready"), r.count("answer_chime"); ready != tc.sounds || chimes != tc.sounds {
						t.Errorf("%d answer_ready and %d answer_chime lines, want %d of each", ready, chimes, tc.sounds)
					}
					if lit := r.l.cfg.Waiting.(*fakeWaitingLight).lit(); lit != (tc.sounds > 0) {
						t.Errorf("the waiting light is on: %v", lit)
					}
				})
			}
		}
	}
}

// An answer that waits for a start goes with the session that started, when that
// is deleted before the loop is told of the start. The loop logs nothing of it,
// as of a held result of a deleted session: the deletion has its own line.
func TestAnAnswerOfADeletedStartIsDropped(t *testing.T) {
	runParallel(t)
	for _, closes := range []bool{false, true} {
		t.Run(fmt.Sprintf("its conversation still closes %v", closes), func(t *testing.T) {
			r, rec, c := waitingRig(t, true, true)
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
			wantLost(t, r, 0)
		})
	}
}

// At a shutdown the log names an answer that waits for a start: no record holds
// it. The line is there once Close returns, also when the voice's session takes
// longer to close than Close waits.
func TestAShutdownLogsAnAnswerThatWaitsForAStart(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		conversation string
		decided      bool
	}{{"is gone", true}, {"goes", true}, {"still closes", false}} {
		t.Run("its conversation "+tc.conversation, func(t *testing.T) {
			r, _, c := waitingRig(t, true, tc.decided)
			closed := func() {}
			switch tc.conversation {
			case "is gone":
				c.endEvents()
				eventually(t, "the conversation gone", r.noTalks)
			case "still closes":
				closed = c.gate(func(g chan struct{}) { c.closeGate = g })
			}
			r.l.Close()
			if tc.conversation == "still closes" && r.noTalks() {
				t.Fatal("control: the voice's session closed before Close returned")
			}
			wantLost(t, r, 1)
			closed()
			eventually(t, "the conversation gone", r.noTalks)
			wantLost(t, r, 1)
		})
	}
}

// The log names what stopped the voice as the reason that an answer was dropped,
// whether the answer's conversation was gone by then or goes after it, also when
// something else stops the voice as it goes.
func TestTheLogSaysWhatStoppedAnAnswerThatWaits(t *testing.T) {
	runParallel(t)
	for _, gone := range []bool{false, true} {
		t.Run(fmt.Sprintf("its conversation is gone %v", gone), func(t *testing.T) {
			r, _, c := waitingRig(t, true, true)
			closed := c.gate(func(g chan struct{}) { c.closeGate = g })
			if gone {
				closed()
				c.endEvents()
				eventually(t, "the conversation gone", r.noTalks)
			}
			r.l.Stop("Jabra button")
			r.closeGate()
			closed()
			eventually(t, "the conversation gone", r.noTalks)
			if lost := lostAnswers(r); len(lost) != 1 || !strings.Contains(lost[0], "Jabra button") {
				t.Errorf("the loop logged %q, want one line that names the button", lost)
			}
		})
	}
}
