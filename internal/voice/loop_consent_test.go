package voice

import (
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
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
// call running.
func TestExchangeClosesOnEveryConsentEvent(t *testing.T) {
	for _, ev := range consentEvents {
		for _, lc := range lifecycles {
			t.Run(ev.name+", "+lc.name, func(t *testing.T) {
				r := newLoopRig(t, lc.keeps, nil)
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
		}
	}
}

// TestAConsentEventClosesASessionAlreadyClosing fails if a session already
// closing, its close waiting behind a slow call to its voice, is not closed
// within 500 ms of a consent event.
func TestAConsentEventClosesASessionAlreadyClosing(t *testing.T) {
	r := newLoopRig(t, false, nil)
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
}

// TestExchangeDropsQueuedTapFrames fails if room audio still queued for the
// voice when a consent event comes can be read after it.
func TestExchangeDropsQueuedTapFrames(t *testing.T) {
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

// TestExchangeEndsWithNoWordAfterWake fails if an exchange opened on "Wispr."
// alone stays open 4 s with nobody saying anything, or ends while the asker
// speaks.
func TestExchangeEndsWithNoWordAfterWake(t *testing.T) {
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
			r.l.OnTranscript(tr)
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
	assertNoWake(t, func(_ *loopRig, tr *Transcript) { tr.FromFinalize = true })
}

// TestWakeDroppedAfterAClosing fails if a result that arrived while the gate
// was closed, or carries the gate's closings count from before the latest
// closing, opens an exchange.
func TestWakeDroppedAfterAClosing(t *testing.T) {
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

// TestOwnSpeechWakesNothing fails if Wispr's own words, heard back, count as
// the room's: as a wake, in the exchange's heard text, or as room speech that
// keeps the input open. They still reach the function set (no filter there).
func TestOwnSpeechWakesNothing(t *testing.T) {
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
			if !slices.ContainsFunc(r.tools.heardNow(), func(h fakeHeard) bool { return h.text == "here:" }) {
				t.Error("the function set did not hear Wispr's own words; it hears every word")
			}
			r.clock.Advance(loopQuietWait - time.Second + 100*time.Millisecond)
			eventually(t, "the input to close 10 s after the voice's last word, the echo not counted", c.muted)
		})
	}
}

// TestTapPassesNothingWhileGateClosed fails if room audio from before a
// closing reaches an exchange after it.
func TestTapPassesNothingWhileGateClosed(t *testing.T) {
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
