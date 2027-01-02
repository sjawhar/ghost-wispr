package voice

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The tests here carry the names of c-tap's and c-wake's checks in
// verification.md, run on the loop against a fake voice of each lifecycle.
// c-tap's rows over the real GPT-Live and Deepgram sessions live in package
// voice_test (S1-6, S2-1).

// consentEvents are the events that close the voice at once (R3): a capture
// gate closing (a pause or a light hold), the Jabra press, and shutdown.
var consentEvents = []struct {
	name string
	do   func(r *loopRig)
}{
	{"gate closing", func(r *loopRig) { r.closeGate() }},
	{"Jabra press", func(r *loopRig) { r.l.Stop("Jabra button") }},
	{"shutdown", func(r *loopRig) { r.l.Close() }},
}

// TestExchangeClosesOnEveryConsentEvent fails if a consent event leaves the
// voice's session open for more than 500 ms, its speech playing, its room
// audio flowing, the tap's ring holding audio from before it, or a function
// call running. Each row runs in a testing/synctest bubble (bubbleRig), so
// the 500 ms count every wait on a timer and no time the host ran the loop
// late. A timer wait that the close path reaches under the loop's lock
// (l.mu) fails this test as `panic: test timed out`, not by name, since a
// goroutine waiting on a mutex holds the bubble's clock still: on such a
// timeout, look first for a wait added under the lock.
func TestExchangeClosesOnEveryConsentEvent(t *testing.T) {
	runParallel(t)
	for _, ev := range consentEvents {
		for _, lc := range lifecycles {
			t.Run(ev.name+", "+lc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r := bubbleRig(t, lc.keeps, nil)
					r.tools.hold = true
					r.writeTap(TapRate, 10000)
					c := r.wake("what is happening?")
					c.call(t, "c1", r.clock.Now())
					r.tools.waitRun(t)
					c.startSpeaking(t)
					eventually(t, "the voice speaking on the speaker", func() bool { return len(r.voiceSpeeches()) > 0 })
					at := time.Now()
					ev.do(r)
					eventually(t, "the session to close", c.isClosed)
					c.mu.Lock()
					closedAt := c.closedAt
					c.mu.Unlock()
					if d := closedAt.Sub(at); d > 500*time.Millisecond {
						t.Errorf("the session closed %v after the consent event, more than 500 ms", d)
					}
					eventually(t, "the speaker to cut the voice's speech", func() bool {
						return slices.ContainsFunc(r.voiceSpeeches(), func(e audio.SpeechEvent) bool { return !e.Started && e.Cancelled })
					})
					eventually(t, "the voice's room audio to end", c.audioClosed)
					eventually(t, "the running call's context to end", func() bool { return r.tools.ctxOf("c1").Err() != nil })
					replay := r.tap.Open(tapRing)
					select {
					case f := <-replay:
						if hasMarker(f.PCM, 10000) {
							t.Error("the tap's ring kept audio from before the consent event")
						}
					default:
					}
					r.tap.CloseOut()
					c.stopTone()
					never(t, "a call was answered after the consent event", 100*time.Millisecond, func() bool { return len(c.answersNow()) > 0 })
					if !slices.Contains(r.timingEvents(), "stop") {
						t.Errorf("timing lines %v, want a stop line", r.timingEvents())
					}
				})
			})
		}
	}
}

// TestAConsentEventClosesASessionAlreadyClosing fails if a session already
// closing, its close waiting behind a slow call to its voice, is not closed
// within 500 ms of a consent event, on a testing/synctest bubble's clock
// (bubbleRig).
func TestAConsentEventClosesASessionAlreadyClosing(t *testing.T) {
	runParallel(t)
	synctest.Test(t, func(t *testing.T) {
		r := bubbleRig(t, false, nil)
		c := r.wake("what is happening?")
		release := c.blockAnswers()
		t.Cleanup(release)
		c.call(t, "c1", time.Time{})
		r.tools.waitRun(t)
		c.waitAnswering(t)
		r.quiet() // nothing pending: the session closes once the answer is sent
		never(t, "control: the close did not wait behind the answer", 100*time.Millisecond, c.isClosed)
		at := time.Now()
		r.closeGate()
		eventually(t, "the closing session to close", c.isClosed)
		c.mu.Lock()
		closedAt := c.closedAt
		c.mu.Unlock()
		if d := closedAt.Sub(at); d > 500*time.Millisecond {
			t.Errorf("the session closed %v after the consent event, more than 500 ms", d)
		}
	})
}

// TestExchangeDropsQueuedTapFrames fails if room audio still queued for the
// voice when a consent event comes can be read after it.
func TestExchangeDropsQueuedTapFrames(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			gate := make(chan struct{})
			r.voice.readGate = gate
			c := r.wake("what is happening?")
			r.writeTap(3*TapRate/4, 20000)
			eventually(t, "control: frames queued for the voice", func() bool {
				r.l.mu.Lock()
				defer r.l.mu.Unlock()
				return len(r.l.talks) == 1 && len(r.l.talks[0].audio) > 0
			})
			r.closeGate()
			close(gate)
			eventually(t, "the voice's room audio to end", c.audioClosed)
			if hasMarker(c.samples(), 20000) {
				t.Error("a frame queued before the closing was read after it")
			}
		})
	}
}

// TestNoFunctionRunsAfterAPause fails if a function call the voice sends after
// a pause runs, is answered, or is recorded as anything but refused.
func TestNoFunctionRunsAfterAPause(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.voice.lingers = true
			c := r.wake("what is happening?")
			r.closeGate()
			eventually(t, "the session to close", c.isClosed)
			c.call(t, "late", r.clock.Now())
			c.barrier(t)
			never(t, "a function ran after the pause", 100*time.Millisecond, func() bool { return len(r.tools.runsNow()) > 0 })
			if a := c.answersNow(); len(a) > 0 {
				t.Errorf("answered %+v after the pause", a)
			}
			eventually(t, "the late call's row", func() bool { return len(r.rec.rows("call")) == 1 })
			if row := r.rec.rows("call")[0]; row.Status != "refused" || row.Text != refusedPaused {
				t.Errorf("the late call's row reads %q (%q), want refused (%q)", row.Status, row.Text, refusedPaused)
			}
			c.endEvents()
		})
	}
}

// TestAPauseRefusesACallThatWaitsForItsExchangesMeeting fails if a consent
// event that closes an exchange whose meeting no fact decided leaves a call
// of it that waits for that meeting neither refused nor logged: the event
// decides no meeting for the exchange, so the call is refused with the
// journal line, and never answered, as its conversation closed, and a later
// start does not run it.
func TestAPauseRefusesACallThatWaitsForItsExchangesMeeting(t *testing.T) {
	runParallel(t)
	for _, ev := range consentEvents {
		if ev.name == "shutdown" {
			continue // a closed loop starts nothing later
		}
		for _, lc := range lifecycles {
			t.Run(ev.name+", "+lc.name, func(t *testing.T) {
				r := newLoopRig(t, lc.keeps, nil)
				r.ended("sess-1")
				r.mu.Lock()
				epoch := r.epoch
				r.mu.Unlock()
				// A wake taken after the end's clear, while its closing is
				// live: a pause would give its words to sess-1, a start to
				// the next meeting.
				r.heard(r.result("Wispr, what is happening?", true), placed(undecided("sess-1", epoch)))
				c := r.waitOpen()
				c.call(t, "c1", r.clock.Now())
				c.barrier(t)
				ev.do(r)
				eventually(t, "the session to close", c.isClosed)
				if !r.logged("voice: refused 1 calls of an exchange that ended unbound: " + refusedUnbound) {
					t.Errorf("the log holds %q, want the waiting call refused", r.logsNow())
				}
				r.started("sess-2")
				never(t, "the waiting call ran or was answered", 100*time.Millisecond, func() bool {
					return len(r.tools.runsNow()) > 0 || len(c.answersNow()) > 0
				})
			})
		}
	}
}

// TestAPauseRecordsNoCallOfAConversationGoneBeforeIt fails if a call that comes
// after a pause gets a row, though its conversation was gone before the pause.
func TestAPauseRecordsNoCallOfAConversationGoneBeforeIt(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		for _, pause := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/a pause %v", lc.name, pause), func(t *testing.T) {
				r, rec, c := lateAnswerRig(t, lc.keeps, func(r *loopRig) { r.voice.lingers = true })
				workDone(r, c)
				eventually(t, "the conversation gone", r.noTalks)
				if pause {
					r.closeGate()
				}
				c.call(t, "late", r.clock.Now())
				c.barrier(t)
				drainRecord(t, r)
				if rows := rec.rows("call"); len(rows) > 0 {
					t.Errorf("the late call has the rows %+v, want none", rows)
				}
				c.endEvents()
			})
		}
	}
}

func TestLateWriteCallsKeepArgumentsWithoutRunning(t *testing.T) {
	runParallel(t)
	cases := []struct {
		name, arguments string
		write           bool
	}{
		{"file_issue", ` {"project":"Smoke","title":"bridge","extra":1} `, true},
		{"comment", `{"body":"unfinished"`, true},
		{"ask_person", "", true},
		{"put_notes", `{"issue":"ABC-1"}`, true},
		{"undo", `{"act":"a1"}`, true},
		{"ask_agent", `{"target":"worker","text":"status"}`, true},
		{"tell_agent", `{"target":"worker","text":"done"}`, true},
		{"dispatch_read", `{"ref":"dispatch://ABC-1"}`, false},
	}
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.tools.mu.Lock()
			for _, tc := range cases {
				r.tools.function = append(r.tools.function, tools.Function{Name: tc.name, Writes: tc.write})
			}
			r.tools.mu.Unlock()
			r.voice.lingers = true
			c := r.wake("what is happening?")
			r.closeGate()
			eventually(t, "the session to close", c.isClosed)
			for _, tc := range cases {
				if !c.send(TalkEvent{Kind: Call, Call: tools.Call{ID: tc.name, Name: tc.name, Args: json.RawMessage(tc.arguments)}, HandedAt: r.clock.Now()}) {
					t.Fatalf("the loop did not take late call %s", tc.name)
				}
			}
			c.barrier(t)
			eventually(t, "the late call rows", func() bool { return len(r.rec.rows("call")) == len(cases) })
			byName := map[string]storage.VoiceItem{}
			for _, row := range r.rec.rows("call") {
				byName[row.Name] = row
			}
			for _, tc := range cases {
				row, ok := byName[tc.name]
				switch {
				case !ok || row.Status != string(tools.StatusRefused):
					t.Errorf("%s: refused call missing: %+v", tc.name, row)
				case tc.write && (row.Arguments == nil || *row.Arguments != tc.arguments):
					t.Errorf("%s: arguments = %v, want %q", tc.name, row.Arguments, tc.arguments)
				case !tc.write && row.Arguments != nil:
					t.Errorf("%s: nonwrite arguments should not be recorded", tc.name)
				}
			}
			never(t, "a function ran after the pause", 100*time.Millisecond, func() bool { return len(r.tools.runsNow()) > 0 })
			if a := c.answersNow(); len(a) != 0 {
				t.Errorf("answered %+v after the pause", a)
			}
			c.endEvents()
		})
	}
}

// TestExchangeEndsWithNoWordAfterWake fails if an exchange opened on "Wispr."
// alone stays open 4 s with nobody saying anything, or ends while the asker
// speaks.
func TestExchangeEndsWithNoWordAfterWake(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.hear("Wispr.", true)
			c := r.waitOpen()
			r.clock.Advance(loopNoWordWait - 100*time.Millisecond)
			c.barrier(t)
			if c.muted() || !r.exchangeOpen() {
				t.Fatal("the exchange ended before 4 s with no word")
			}
			r.clock.Advance(200 * time.Millisecond)
			eventually(t, "the exchange to end 4 s after the wake with no word", func() bool { return !r.exchangeOpen() })
			eventually(t, "Mute(true)", c.muted)
		})
		t.Run(lc.name+", a word within 4 s", func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.hear("Wispr.", true)
			c := r.waitOpen()
			r.clock.Advance(3 * time.Second)
			r.hear("What is happening?", true)
			r.clock.Advance(1100 * time.Millisecond)
			c.barrier(t)
			if c.muted() || !r.exchangeOpen() {
				t.Fatal("the exchange ended 4 s after the wake though the asker spoke")
			}
		})
		t.Run(lc.name+", the wake's interim, then its bare final", func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			interim := r.result("Wispr,", false)
			r.l.Heard(r.place(interim))
			c := r.waitOpen()
			r.clock.Advance(time.Second)
			// The same call, final: its words keep the interim's capture times,
			// as Deepgram's do. Still no word after the wake.
			final := r.result("Wispr.", true)
			for i := range final.Words {
				final.Words[i].At = interim.Words[i].At
			}
			final.From = interim.From
			r.l.Heard(r.place(final))
			r.clock.Advance(loopNoWordWait - time.Second + 100*time.Millisecond)
			eventually(t, "the exchange to end 4 s after the wake with no word", func() bool { return !r.exchangeOpen() })
			eventually(t, "Mute(true)", c.muted)
		})
		t.Run(lc.name+", words before a later bare wake", func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.hear("Wispr,", false)
			c := r.waitOpen()
			r.clock.Advance(time.Second)
			r.hear("So we should check the budget. Wispr.", true) // said after the wake: words
			r.clock.Advance(loopNoWordWait - time.Second + 100*time.Millisecond)
			c.barrier(t)
			if c.muted() || !r.exchangeOpen() {
				t.Fatal("the exchange ended 4 s after the wake though the room spoke after it")
			}
			r.clock.Advance(7 * time.Second) // 10.1 s after those words
			eventually(t, "the exchange to end 10 s after the room's last words", func() bool { return !r.exchangeOpen() })
			eventually(t, "the exchange's heard text to hold the words", func() bool {
				rows := r.rec.rows("heard")
				return len(rows) == 1 && strings.Contains(rows[0].Text, "check the budget")
			})
		})
	}
}

// TestAnEventDuringOpenOpensNoSession fails if a consent event, or a delete
// of the meeting a session opens for (kept or not: one still opening has no
// exchange to finish), that comes while the voice's session is opening leaves
// the open running for more than 500 ms, on a testing/synctest bubble's clock
// (bubbleRig), or a session opens after it.
func TestAnEventDuringOpenOpensNoSession(t *testing.T) {
	runParallel(t)
	type row struct {
		name  string
		keeps bool
		do    func(r *loopRig)
	}
	var rows []row
	for _, ev := range consentEvents {
		for _, lc := range lifecycles {
			rows = append(rows, row{ev.name + ", " + lc.name, lc.keeps, ev.do})
		}
	}
	for _, lc := range lifecycles {
		rows = append(rows, row{"segment delete, " + lc.name, lc.keeps, func(r *loopRig) { r.l.SegmentsDeleted("sess-1", allSpans) }})
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := bubbleRig(t, tc.keeps, nil)
				gate := make(chan struct{})
				r.voice.openGate = gate
				t.Cleanup(sync.OnceFunc(func() { close(gate) }))
				r.hear("Wispr, what is happening?", true)
				eventually(t, "the voice's Open", func() bool { return r.voice.calls() == 1 })
				at := time.Now()
				tc.do(r)
				select {
				case e := <-r.voice.openEnded:
					if e.err == nil {
						t.Fatal("the open ran to its end after the event")
					}
					if d := e.at.Sub(at); d > 500*time.Millisecond {
						t.Errorf("the open ended %v after the event, more than 500 ms", d)
					}
				case <-time.After(testWait):
					t.Fatal("the open still runs after the event")
				}
				r.noOpen("a session opened after the event", 100*time.Millisecond)
			})
		})
	}
}

// TestAMeetingsEndLetsItsWakesVoiceStillOpeningAnswer fails if the end of a
// meeting cancels the Open of a voice that a wake of the meeting is still
// opening, in its exchange or after that exchange ended by quiet: the room
// asked it, and it opens and answers. Only a kept voice already out of its
// exchange closes at the meeting's end, which ends its Open. The control:
// while the meeting records on, the open runs on.
func TestAMeetingsEndLetsItsWakesVoiceStillOpeningAnswer(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		for _, exchangeEnded := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/its exchange ended first %v", lc.name, exchangeEnded), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r := bubbleRig(t, lc.keeps, nil)
					gate := make(chan struct{})
					r.voice.openGate = gate
					release := sync.OnceFunc(func() { close(gate) })
					t.Cleanup(release)
					r.hear("Wispr, what is happening?", true)
					eventually(t, "the voice's Open", func() bool { return r.voice.calls() == 1 })
					if exchangeEnded {
						r.quietPastWork()
						synctest.Wait()
						if r.exchangeOpen() {
							t.Fatal("control: the exchange is still open")
						}
					}
					select {
					case <-r.voice.openEnded:
						t.Fatal("control: the open ended while its meeting records on")
					case <-time.After(200 * time.Millisecond):
					}
					r.ended("sess-1")
					closes := lc.keeps && exchangeEnded
					select {
					case e := <-r.voice.openEnded:
						if !closes || e.err == nil {
							t.Fatalf("the open ended at the meeting's end with %v; want it cancelled: %v", e.err, closes)
						}
						return
					case <-time.After(testWait):
						if closes {
							t.Fatal("a kept voice out of its exchange outlived its meeting's end")
						}
					}
					release()
					select {
					case e := <-r.voice.openEnded:
						if e.err != nil {
							t.Fatalf("the open failed after the meeting's end: %v", e.err)
						}
					case <-time.After(testWait):
						t.Fatal("the open did not return once released")
					}
				})
			})
		}
	}
}

// TestAWakesVoiceAnswersAfterItsExchangeWasCutShort fails if a conversation
// closes before its voice could answer when its exchange was ended right
// after the wake, by its meeting's end or by another meeting's start, with
// its voice open or still opening: the room asked it, and its call runs in
// the wake's meeting and is answered. Once that exchange's quiet has passed
// with nothing pending, it closes, as it would have at the exchange's own
// end, also when its voice never answered; a kept one whose meeting records
// on stays, as a kept one does. The control: a conversation whose exchange
// ended by its quiet closes at once with nothing pending.
func TestAWakesVoiceAnswersAfterItsExchangeWasCutShort(t *testing.T) {
	runParallel(t)
	cuts := []struct {
		name string
		do   func(r *loopRig)
		// staysKept: a kept conversation whose meeting did not end stays
		// after the quiet, as any kept conversation does.
		staysKept bool
	}{
		{"its meeting ended", func(r *loopRig) { r.ended("sess-1") }, false},
		{"another meeting started", func(r *loopRig) { r.started("sess-2") }, true},
	}
	for _, lc := range lifecycles {
		for _, cut := range cuts {
			for _, opening := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/its voice still opening %v", lc.name, cut.name, opening), func(t *testing.T) {
					r := newLoopRig(t, lc.keeps, nil)
					var c *fakeTalk
					if opening {
						gate := make(chan struct{})
						r.voice.openGate = gate
						r.hear("Wispr, what is happening?", true)
						eventually(t, "the voice's Open", func() bool { return r.voice.calls() == 1 })
						cut.do(r)
						close(gate)
						c = r.waitOpen()
					} else {
						c = r.wake("what is happening?")
						cut.do(r)
					}
					if r.exchangeOpen() {
						t.Fatal("control: the exchange is still open")
					}
					never(t, "the conversation closed before its voice could answer", 200*time.Millisecond, c.isClosed)
					c.call(t, "c1", r.clock.Now())
					eventually(t, "the call answered", func() bool {
						return slices.ContainsFunc(c.deliveredAnswersNow(), func(a fakeAnswer) bool {
							return a.callID == "c1" && a.result.Status == tools.StatusOK
						})
					})
					runs := r.tools.runsNow()
					if len(runs) != 1 || runs[0].SessionID != "sess-1" || !strings.Contains(runs[0].Heard, "what is happening") {
						t.Errorf("the call ran as %+v; want one run in sess-1 that heard the question", runs)
					}
					r.quiet()
					if lc.keeps && cut.staysKept {
						never(t, "a kept conversation whose meeting records on closed at the quiet", 100*time.Millisecond, c.isClosed)
						return
					}
					eventually(t, "the conversation closed once the quiet passed", c.isClosed)
				})
			}
		}
	}
	for _, lc := range lifecycles {
		t.Run(lc.name+"/its meeting ended/its voice never answers", func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			c := r.wake("what is happening?")
			r.ended("sess-1")
			never(t, "the conversation closed before its voice could answer", 200*time.Millisecond, c.isClosed)
			r.quiet()
			eventually(t, "the conversation closed once the quiet passed", c.isClosed)
		})
	}
	t.Run("control: its exchange ended by its quiet", func(t *testing.T) {
		r := newLoopRig(t, false, nil)
		c := r.wake("what is happening?")
		r.quiet()
		eventually(t, "the conversation closed with nothing pending", c.isClosed)
	})
}

// TestAConsentEventWhileTheSeedWaitsOpensNoSession fails if a consent event
// that comes while a new session waits for a closing one to save its turns
// takes more than 500 ms, on a testing/synctest bubble's clock (bubbleRig),
// or lets the new session open, with its seed, after it.
func TestAConsentEventWhileTheSeedWaitsOpensNoSession(t *testing.T) {
	runParallel(t)
	synctest.Test(t, func(t *testing.T) {
		r := bubbleRig(t, false, nil)
		first := r.wake("what is happening?")
		release := first.gate(func(g chan struct{}) { first.closeGate = g })
		t.Cleanup(release)
		first.say(t, "It is in review.")
		r.quiet() // its exchange ended with nothing pending: it closes, its Close held
		r.hear("Wispr, and when does it ship?", true)
		at := time.Now()
		r.closeGate()
		if d := time.Since(at); d > 500*time.Millisecond {
			t.Errorf("the closing took %v, more than 500 ms", d)
		}
		release() // the first session's close and save complete after the pause
		never(t, "a session opened after the pause", loopSaveWait+500*time.Millisecond, func() bool { return r.voice.calls() > 1 })
	})
}

// TestTheRoomReachesAKeptSessionOnlyOnceUnmuted fails if the room audio of a
// wake, its replay included, reaches a kept session before its unmute
// completed: a muted session drops what it is sent.
func TestTheRoomReachesAKeptSessionOnlyOnceUnmuted(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	c := r.wake("what is happening?")
	c.say(t, "It is in review.")
	r.quiet()
	eventually(t, "the input muted", c.muted)
	release := c.gate(func(g chan struct{}) { c.unmuteGate = g })
	t.Cleanup(release)
	r.writeTap(TapRate, 20000) // the second wake's words, said before their transcript
	r.hear("Wispr, and when does it ship?", true)
	r.writeTap(TapRate/4, -20000) // said after it came
	heard := func(base int16) func() bool { return func() bool { return hasMarker(c.samples(), base) } }
	never(t, "room audio reached the kept session before its unmute completed", 200*time.Millisecond, func() bool {
		return heard(20000)() || heard(-20000)()
	})
	release()
	eventually(t, "the replay at the session once unmuted", heard(20000))
	eventually(t, "the audio after the wake at the session once unmuted", heard(-20000))
}

// TestTheTapsDropsAreLogged fails if room audio the tap dropped during an
// exchange, as it does while a kept session's unmute keeps the voice from
// reading it, goes unreported when the exchange ends. The control, an
// exchange whose voice read all its audio, logs no drop.
func TestTheTapsDropsAreLogged(t *testing.T) {
	dropLogged := func(r *loopRig) bool {
		return slices.ContainsFunc(r.logsNow(), func(l string) bool { return strings.Contains(l, "the tap dropped") })
	}
	r := newLoopRig(t, true, nil)
	c := r.wake("what is happening?")
	r.writeTap(TapRate, 1000)
	eventually(t, "control: the voice read the first exchange's audio", func() bool { return hasMarker(c.samples(), 1000) })
	r.quiet()
	eventually(t, "the input muted", c.muted)
	if dropLogged(r) {
		t.Fatalf("control: an exchange whose voice read its audio logged %q", r.logsNow())
	}
	release := c.gate(func(g chan struct{}) { c.unmuteGate = g })
	t.Cleanup(release)
	r.hear("Wispr, and when does it ship?", true)
	r.writeTap(2*tapQueue*TapRate/4, 2000) // twice what the tap holds for a stream nobody reads
	r.quiet()
	eventually(t, "a log line of the tap's drops", func() bool { return dropLogged(r) })
}

// TestAHeldSpeechLeavesNoEchoWindow fails if the end of a speech the room never
// heard, held outside an exchange, makes the room's next words count as
// Wispr's own echo: here they are a wake, and must open an exchange.
func TestAHeldSpeechLeavesNoEchoWindow(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	c := r.wake("what is happening?")
	c.say(t, "It is in review.")
	r.quiet()
	eventually(t, "the voice's audio held", c.isHeld)
	c.say(t, "Wispr, what is the budget?") // held: the room never hears it
	if _, dropped := c.spoken(); !slices.Equal(dropped, []string{"Wispr, what is the budget?"}) {
		t.Fatalf("control: dropped %q, want the held speech", dropped)
	}
	r.hear("Wispr, what is the budget?", true)
	eventually(t, "the room's wake to open an exchange", r.exchangeOpen)
	if n := r.count("wake_heard"); n != 2 {
		t.Errorf("%d wake_heard lines, want the room's second wake among them", n)
	}
}

// assertNoWake fails if the result change makes opens an exchange, plays the
// wake sound or logs a wake; a result without the change must (the control).
func assertNoWake(t *testing.T, change func(r *loopRig, tr *Transcript)) {
	t.Helper()
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			tr := r.result("Wispr, what is happening?", true)
			change(r, tr)
			r.l.Heard(r.place(tr))
			r.noOpen("the result opened an exchange", 100*time.Millisecond)
			if n := r.count("wake_heard") + r.count("wake_chime_queued"); n > 0 || r.exchangeOpen() {
				t.Errorf("the result woke the voice: timing lines %v", r.timingEvents())
			}
			r.hear("Wispr, what is happening?", true)
			r.waitOpen() // control: the same words now open one
		})
	}
}

// TestWakeDroppedFromFinalize fails if a Finalize reply, the words a pause
// flushed, opens an exchange.
func TestWakeDroppedFromFinalize(t *testing.T) {
	runParallel(t)
	assertNoWake(t, func(_ *loopRig, tr *Transcript) { tr.FromFinalize = true })
}

// TestWakeDroppedAfterAClosing fails if a result that arrived while the gate
// was closed, or carries the gate's closings count from before the latest
// closing, opens an exchange.
func TestWakeDroppedAfterAClosing(t *testing.T) {
	runParallel(t)
	t.Run("gate closed", func(t *testing.T) {
		assertNoWake(t, func(_ *loopRig, tr *Transcript) { tr.GateOpen = false })
	})
	t.Run("older closings", func(t *testing.T) {
		assertNoWake(t, func(r *loopRig, tr *Transcript) {
			r.closeGate()
			tr.Closings = 0
		})
	})
}

// TestAWakeFromBeforeAStopIsRefusedOutLoud fails if a wake in a result about
// audio from before a stop (a Finalize reply, a result that arrived while the
// gate was closed, or one from before the latest closing) opens nothing in
// silence: the error sound plays, and the journal says the wake was refused,
// with no word of it. The final of a wake that opened an exchange before the
// stop repeats a wake that was heard: it is not refused.
func TestAWakeFromBeforeAStopIsRefusedOutLoud(t *testing.T) {
	runParallel(t)
	const words = "Wispr, what is happening?"
	refused := func(r *loopRig) []string {
		var got []string
		for _, line := range r.logsNow() {
			if strings.Contains(line, "refused a wake") {
				got = append(got, line)
			}
		}
		return got
	}
	for _, c := range []struct {
		name   string
		change func(r *loopRig, tr *Transcript)
	}{
		{"a Finalize reply", func(_ *loopRig, tr *Transcript) { tr.FromFinalize = true }},
		{"gate closed", func(_ *loopRig, tr *Transcript) { tr.GateOpen = false }},
		{"older closings", func(r *loopRig, tr *Transcript) {
			r.closeGate()
			tr.Closings = 0
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newLoopRig(t, false, nil)
			tr := r.result(words, true)
			c.change(r, tr)
			r.l.Heard(tr)
			eventually(t, "the error sound", func() bool { return r.count("error_sound") == 1 })
			eventually(t, "the refusal in the journal", func() bool { return len(refused(r)) == 1 })
			if line := refused(r)[0]; strings.Contains(line, "Wispr") || strings.Contains(line, "happening") {
				t.Errorf("the journal line %q holds the wake's words", line)
			}
			if r.exchangeOpen() || r.count("wake_heard") > 0 {
				t.Errorf("the wake opened an exchange: timing lines %v", r.timingEvents())
			}
		})
	}
	t.Run("the final of a wake heard before the stop", func(t *testing.T) {
		r := newLoopRig(t, false, nil)
		interim := r.result(words, false)
		r.l.Heard(interim)
		r.waitOpen()
		final := r.result(words, true)
		for i := range final.Words {
			final.Words[i].At = interim.Words[i].At
		}
		final.From = interim.From
		r.closeGate()
		r.l.Heard(final) // its closings are from before the stop
		r.clock.Advance(2 * time.Second)
		other := r.result("Wispr, and the budget?", true)
		other.Closings = 0
		r.l.Heard(other) // control: a wake from before the stop that opened nothing
		eventually(t, "the control's refusal", func() bool { return len(refused(r)) >= 1 && r.count("error_sound") >= 1 })
		drainRecord(t, r)
		if n, lines := r.count("error_sound"), refused(r); n != 1 || len(lines) != 1 {
			t.Errorf("%d error sounds and refusals %q, want the control's one", n, lines)
		}
	})
	// The echo of an answer said at once falls near the exchange's own wake;
	// that of an answer said two seconds after the wake does not, so only its
	// being Wispr's own words keeps it from being refused.
	for _, c := range []struct {
		name        string
		answerAfter time.Duration
	}{
		{"Wispr's own words, heard back from before the stop", 0},
		{"Wispr's own words of a later answer, heard back from before the stop", 2 * time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newLoopRig(t, false, nil)
			tk := r.wake("what is happening?")
			r.clock.Advance(c.answerAfter)
			const line = "Wispr here: the voice issue is in review."
			id := tk.startSpeaking(t)
			if !tk.send(TalkEvent{Kind: Said, Text: line, Speech: id}) {
				t.Fatal("the loop did not take the voice's words")
			}
			tk.endSpeaking(t, id)
			r.clock.Advance(time.Second)
			echo := r.result(line, true) // the Jabra's echo of it, captured before the stop
			r.closeGate()
			r.l.Heard(echo)
			other := r.result("Wispr, and the budget?", true)
			other.Closings = 0
			r.l.Heard(other) // control: a wake from before the stop that opened nothing
			eventually(t, "the control's refusal", func() bool { return len(refused(r)) >= 1 && r.count("error_sound") >= 1 })
			drainRecord(t, r)
			if n, lines := r.count("error_sound"), refused(r); n != 1 || len(lines) != 1 {
				t.Errorf("%d error sounds and refusals %q, want the control's one", n, lines)
			}
		})
	}
}

// TestOwnSpeechWakesNothing fails if Wispr's own words, heard back, count as
// the room's: as a wake, in the exchange's heard text, or as room speech that
// keeps the input open.
func TestOwnSpeechWakesNothing(t *testing.T) {
	runParallel(t)
	const line = "Wispr here: the voice issue is in review."
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			c := r.wake("what is happening?")
			id := c.startSpeaking(t)
			if !c.send(TalkEvent{Kind: Said, Text: line, Speech: id}) {
				t.Fatal("the loop did not take the voice's words")
			}
			c.endSpeaking(t, id)
			r.clock.Advance(time.Second)
			r.hear(line, true) // the Jabra's echo of it, captured in the last second
			c.call(t, "c1", r.clock.Now())
			if call := r.tools.waitRun(t); call.Heard != "Wispr, what is happening?" {
				t.Errorf("the call heard %q, want the asker's words only", call.Heard)
			}
			if n := r.count("wake_heard"); n != 1 {
				t.Errorf("%d wake_heard lines, want the asker's one", n)
			}
			// The call's answer reaches the voice first: a call not settled
			// is work, which keeps the input open (quietWaited).
			eventually(t, "the call answered", func() bool {
				r.l.mu.Lock()
				defer r.l.mu.Unlock()
				return r.l.ex == nil || len(r.l.ex.talk.calls) == 0
			})
			r.clock.Advance(ExchangeQuietWait - time.Second + 100*time.Millisecond)
			eventually(t, "the input to close 10 s after the voice's last word, the echo not counted", c.muted)
		})
	}
}

// TestTheLoopKeepsItsOwnEchoOutOfRoomHistory fails if the loop's own words,
// heard back with no exchange open, reach the room's history that seeds the
// next conversation, including while a conversation is closing and just
// after a speech ended; heard after the echo window, they are the room's.
func TestTheLoopKeepsItsOwnEchoOutOfRoomHistory(t *testing.T) {
	runParallel(t)
	const answer = "The release budget is fifty dollars."
	for _, phase := range []string{"closing-speech", "just-ended", "after-echo-window"} {
		t.Run(phase, func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			c := r.wake("what is the release budget?")
			id := c.startSpeaking(t)
			if !c.send(TalkEvent{Kind: Said, Speech: id, Text: answer}) {
				t.Fatal("the loop did not take the answer")
			}
			release := c.gate(func(g chan struct{}) { c.closeGate = g })
			defer release()
			if phase != "closing-speech" {
				c.endSpeaking(t, id)
			}
			if phase == "after-echo-window" {
				r.clock.Advance(echoHold + time.Second)
			}
			r.l.Stop("Jabra button after engine change")
			if r.exchangeOpen() {
				t.Fatal("control: the loop still owns the floor")
			}
			r.hear(answer, true)
			const room = "The deadline is Friday."
			r.hear(room, true)
			release()
			eventually(t, "old conversation to close", c.isClosed)
			next := r.wake("what was the deadline?")
			counts := map[string]int{}
			for _, turn := range next.start.Seed.Recent {
				counts[turn.Text]++
			}
			wantAnswer := 0
			if phase == "after-echo-window" {
				wantAnswer = 1
			}
			if counts[answer] != wantAnswer {
				t.Errorf("loop answer in room seed = %d, want %d; seed = %+v", counts[answer], wantAnswer, next.start.Seed.Recent)
			}
			for _, text := range []string{"Wispr, what is the release budget?", room, "Wispr, what was the deadline?"} {
				if counts[text] != 1 {
					t.Errorf("room seed %q count = %d, want 1", text, counts[text])
				}
			}
		})
	}
}

// TestTapPassesNothingWhileGateClosed fails if room audio from before a
// closing reaches an exchange after it.
func TestTapPassesNothingWhileGateClosed(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.writeTap(TapRate, 10000) // 1 s before the closing
			r.closeGate()
			c := r.wake("what is happening?")
			never(t, "the exchange got audio from before the closing", 100*time.Millisecond, func() bool { return hasMarker(c.samples(), 10000) })
		})
		t.Run(lc.name+", control: no closing", func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.writeTap(TapRate, 10000)
			c := r.wake("what is happening?")
			eventually(t, "the wake's audio at the voice", func() bool { return hasMarker(c.samples(), 10000) })
		})
	}
}

// TestNoAudioFromBeforeAPauseReachesTheNextWake fails if room audio captured
// before a gate closing reaches the voice of a wake right after the resume.
func TestNoAudioFromBeforeAPauseReachesTheNextWake(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			c := r.wake("what is happening?")
			r.writeTap(TapRate/2, 10000)
			eventually(t, "control: the marked audio reached the voice before the pause", func() bool { return hasMarker(c.samples(), 10000) })
			r.closeGate()
			eventually(t, "the session to close", c.isClosed)
			next := r.wake("are you there?")
			never(t, "audio from before the pause reached the next wake's voice", 100*time.Millisecond, func() bool { return hasMarker(next.samples(), 10000) })
		})
	}
}
