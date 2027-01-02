package voice

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/meeting"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The tests here are c-exchange's rows on the two session lifecycles, the
// late answers, and the deletes.

// TestAPerExchangeSessionClosesWhenNothingIsPending fails if a session an
// exchange stays open once its exchange ended with nothing pending, or closes
// while something is.
func TestAPerExchangeSessionClosesWhenNothingIsPending(t *testing.T) {
	runParallel(t)
	t.Run("nothing pending", func(t *testing.T) {
		r := newLoopRig(t, false, nil)
		c := r.wake("what is happening?")
		c.say(t, "It is in review.")
		r.quiet()
		eventually(t, "the session to close as its exchange ended", c.isClosed)
	})
	t.Run("a call pending", func(t *testing.T) {
		r := newLoopRig(t, false, nil)
		c := r.wake("what is happening?")
		c.setPending(1)
		c.say(t, "Let me check.")
		r.quietPastWork()
		never(t, "the session closed with a call pending", 50*time.Millisecond, c.isClosed)
		c.setPending(0)
		c.barrier(t)
		r.clock.Advance(loopCheckEvery)
		eventually(t, "the session to close once nothing is pending", c.isClosed)
	})
}

// TestAnAnswerAfterACallPastTheExchangeIsHeld fails if an answer the voice
// gives after a call that was answered past its exchange's end plays.
func TestAnAnswerAfterACallPastTheExchangeIsHeld(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, false, nil)
	r.tools.hold = true
	c := r.wake("what is happening with INFRA-1027?")
	c.call(t, "c1", time.Time{})
	r.tools.waitRun(t)
	c.setPending(1)
	c.say(t, "Let me check.")
	r.quietPastWork()
	eventually(t, "the voice's audio held once the exchange ended", c.isHeld)
	r.tools.release("c1", okResult)
	eventually(t, "the call answered past the exchange", func() bool { return len(c.answersNow()) == 1 })
	r.clock.Advance(3 * time.Second)
	c.say(t, "It is in review.")
	r.clock.Advance(2 * time.Second)
	c.say(t, "It ships on Friday.")
	played, dropped := c.spoken()
	if !slices.Equal(played, []string{"Let me check."}) || !slices.Equal(dropped, []string{"It is in review.", "It ships on Friday."}) {
		t.Errorf("played %q and dropped %q, want both sentences of the late answer dropped", played, dropped)
	}
	eventually(t, "the voice told the room has not heard its answer", func() bool {
		return slices.Contains(c.contextsNow(), heldAnswerContext)
	})
}

// TestAWakeInsideAnExchangeOpensNoSecondSession fails if a wake heard while an
// exchange is open opens another session rather than continuing it.
func TestAWakeInsideAnExchangeOpensNoSecondSession(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.hear("Wispr,", false)
			c := r.waitOpen()
			r.hear("Wispr, what is happening?", true)
			c.say(t, "It is in review.")
			r.hear("Wispr, and when does it ship?", true)
			r.noOpen("a wake inside the exchange opened a second session", 200*time.Millisecond)
			c.call(t, "c1", r.clock.Now())
			if call := r.tools.waitRun(t); !strings.Contains(call.Heard, "when does it ship") || call.Exchange != 1 {
				t.Errorf("the call is of exchange %d and heard %q, want exchange 1 with the second call in it", call.Exchange, call.Heard)
			}
		})
	}
}

// TestAnEndedExchangesLateAnswerNeverPlaysOverANewerOne fails if a session an
// exchange whose exchange ended plays its late answer while a newer exchange,
// on a session of its own, is open.
func TestAnEndedExchangesLateAnswerNeverPlaysOverANewerOne(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, false, nil)
	first := r.wake("what is happening?")
	first.setPending(1)
	first.say(t, "Let me check.")
	r.quietPastWork()
	eventually(t, "the first session's audio held", first.isHeld)
	second := r.wake("and what is the budget?")
	if first.isClosed() {
		t.Fatal("control: the first session closed; both must be open")
	}
	second.say(t, "The budget is fine.")
	first.say(t, "It is in review.")
	if !first.isHeld() || second.isHeld() {
		t.Errorf("the first session is held %v and the second %v, want only the ended exchange's held", first.isHeld(), second.isHeld())
	}
	if played, dropped := first.spoken(); !slices.Equal(played, []string{"Let me check."}) || !slices.Equal(dropped, []string{"It is in review."}) {
		t.Errorf("the first session played %q and dropped %q, want its late answer dropped", played, dropped)
	}
	if played, _ := second.spoken(); !slices.Equal(played, []string{"The budget is fine."}) {
		t.Errorf("the newer exchange played %q, want its answer", played)
	}
}

// TestAKeptSessionHoldsBackAnEndedExchangesAnswerWhileANewerOneIsOpen fails
// if a kept session's answer to a call of an ended exchange is sent while a
// newer exchange is open, or not sent once it ended, or plays then.
func TestAKeptSessionHoldsBackAnEndedExchangesAnswerWhileANewerOneIsOpen(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	r.tools.hold = true
	c := r.wake("what is happening with INFRA-1027?")
	c.call(t, "c1", r.clock.Now())
	r.tools.waitRun(t)
	c.say(t, "Let me check.")
	r.quietPastWork()
	eventually(t, "the first exchange to end", func() bool { return !r.exchangeOpen() && c.muted() })
	r.clock.Advance(5 * time.Second)
	r.hear("Wispr, what is the budget?", true)
	eventually(t, "the second exchange on the same session", func() bool { return r.exchangeOpen() && !c.muted() })
	r.tools.release("c1", okResult)
	c.call(t, "c2", r.clock.Now())
	r.tools.waitRun(t)
	r.tools.release("c2", okResult)
	eventually(t, "the second exchange's call answered", func() bool {
		return slices.ContainsFunc(c.answersNow(), func(a fakeAnswer) bool { return a.callID == "c2" })
	})
	never(t, "the first exchange's answer was sent while the second was open", 100*time.Millisecond, func() bool {
		return slices.ContainsFunc(c.answersNow(), func(a fakeAnswer) bool { return a.callID == "c1" })
	})
	c.say(t, "The budget is fine.")
	r.quiet()
	eventually(t, "the first exchange's answer sent once no exchange is open", func() bool {
		return slices.ContainsFunc(c.answersNow(), func(a fakeAnswer) bool { return a.callID == "c1" })
	})
	eventually(t, "the audio held", c.isHeld)
	c.say(t, "INFRA-1027 is in review.")
	if played, dropped := c.spoken(); !slices.Equal(played, []string{"Let me check.", "The budget is fine."}) || !slices.Equal(dropped, []string{"INFRA-1027 is in review."}) {
		t.Errorf("played %q and dropped %q, want the first exchange's answer dropped", played, dropped)
	}
}

// TestAPendingCallAtTheCapReadsDropped fails if a session an exchange stays
// open more than 2 minutes after its exchange ended, or its pending call's row
// reads anything but dropped there, or a cancelled row changes.
func TestAPendingCallAtTheCapReadsDropped(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, false, nil)
	r.tools.hold = true
	c := r.wake("what is happening?")
	c.call(t, "c1", time.Time{})
	r.tools.waitRun(t)
	c.call(t, "c2", time.Time{})
	r.tools.waitRun(t)
	c.send(TalkEvent{Kind: Cancelled, CallID: "c2"})
	c.setPending(1)
	c.say(t, "Let me check.")
	r.quietPastWork()
	r.clock.Advance(loopExchangeCap - time.Second)
	never(t, "the session closed before its cap", 50*time.Millisecond, c.isClosed)
	r.clock.Advance(2 * time.Second)
	eventually(t, "the session to close at its cap", c.isClosed)
	eventually(t, "the pending call's row to read dropped", func() bool {
		rows := r.rec.rows("call")
		return len(rows) == 2 && rows[0].Status == "dropped"
	})
	if rows := r.rec.rows("call"); rows[1].Status != "cancelled" {
		t.Errorf("the withdrawn call's row reads %q, want cancelled", rows[1].Status)
	}
	if err := r.tools.ctxOf("c1").Err(); err == nil {
		t.Error("the dropped call still runs")
	}
	if a := c.answersNow(); len(a) > 0 {
		t.Errorf("answered %+v, want nothing", a)
	}
}

// deleteRows runs the rows every delete must pass, del deleting sess-1: the
// lines said so far (linesSaidSoFar), or the session once it ended. Each row
// then says the next wake (nextWake).
func deleteRows(t *testing.T, del func(r *loopRig), sessionGone bool) {
	// nextWake says the next wake, after the deleted lines. After a line
	// delete it opens a voice whose seed holds none of marks. After the
	// session's delete, the next wake of that session opens no voice, so no
	// seed: the error sound plays, and the log says why, with no word.
	nextWake := func(t *testing.T, r *loopRig, marks ...string) {
		t.Helper()
		r.clock.Advance(2 * time.Second) // its words come after the deleted lines
		if !sessionGone {
			next := r.wake("and when does it ship?")
			for _, mark := range marks {
				if seedHas(next.start.Seed, mark) {
					t.Errorf("the next seed %+v holds deleted words", next.start.Seed)
				}
			}
			return
		}
		// The seed the loop would give a voice of sess-1 holds none of
		// marks, as the next seed did not before the wake was refused.
		var seed Seed
		r.locked(func() { seed, _ = r.l.seedLocked(decided("sess-1")) })
		for _, mark := range marks {
			if seedHas(seed, mark) {
				t.Errorf("the seed the loop holds for sess-1 %+v holds deleted words", seed)
			}
		}
		sounds := r.count("error_sound")
		r.hear("Wispr, and when does it ship?", true)
		r.noOpen("the next wake of the deleted session opened a voice", 200*time.Millisecond)
		eventually(t, "the error sound of the next wake", func() bool { return r.count("error_sound") == sounds+1 })
		if !r.logged("voice: refused a wake of deleted meeting sess-1") || r.logged("ship") {
			t.Errorf("the log holds %q, want the refused wake of sess-1, with no word of it", r.logsNow())
		}
	}
	t.Run("a kept session with no exchange open", func(t *testing.T) {
		r := newLoopRig(t, true, nil)
		r.hear("RECENT-MARK the budget is due.", true)
		c := r.wake("what is happening?")
		c.setSaved(turn("user", "SAVED-MARK what is happening?"))
		c.say(t, "It is in review.")
		r.quiet()
		eventually(t, "the input muted", c.muted)
		del(r)
		eventually(t, "the kept session to close at once", c.isClosed)
		nextWake(t, r, "SAVED-MARK", "RECENT-MARK")
	})
	t.Run("a kept session in an exchange", func(t *testing.T) {
		r := newLoopRig(t, true, nil)
		c := r.wake("what is happening?")
		c.setSaved(turn("user", "SAVED-MARK what is happening?"))
		c.say(t, "It is in review.")
		r.quiet()
		drainRecord(t, r)
		r.hear("Wispr, anything more?", true)
		eventually(t, "the kept session unmuted for the delete", func() bool { return !c.muted() })
		c.say(t, "PENDING-ERASE-MARK")
		del(r)
		c.barrier(t)
		if c.isClosed() {
			t.Fatal("the kept session closed during its exchange")
		}
		c.say(t, "Anything else?")
		r.quiet()
		eventually(t, "the kept session to close at the end of its exchange", c.isClosed)
		saidRow := func(text string) func() bool {
			return func() bool {
				return slices.ContainsFunc(r.rec.rows("said"), func(it storage.VoiceItem) bool { return it.Text == text })
			}
		}
		eventually(t, "control: the row of what it said before the delete", saidRow("It is in review."))
		never(t, "a Said of a session holding deleted words was recorded", 100*time.Millisecond, saidRow("Anything else?"))
		never(t, "pending words survived the delete", 100*time.Millisecond, saidRow("PENDING-ERASE-MARK"))
		nextWake(t, r, "SAVED-MARK")
	})
	t.Run("a session an exchange still pending", func(t *testing.T) {
		r := newLoopRig(t, false, nil)
		r.tools.hold = true
		c := r.wake("what is happening?")
		c.setSaved(turn("user", "SAVED-MARK what is happening?"))
		c.call(t, "c1", time.Time{})
		r.tools.waitRun(t)
		c.setPending(1)
		c.say(t, "Let me check.")
		r.quiet()
		del(r)
		eventually(t, "the pending session to close at once", c.isClosed)
		if a := c.answersNow(); len(a) != 1 || a[0].callID != "c1" || a[0].result.Status != tools.StatusRefused {
			t.Errorf("answers %+v, want the pending call answered refused", a)
		}
		nextWake(t, r, "SAVED-MARK")
	})
	t.Run("a recorder session ends with a call pending, then is deleted", func(t *testing.T) {
		r := newLoopRig(t, false, nil)
		r.tools.hold = true
		r.voice.lingers = true
		r.hear("RECENT-MARK the budget is due.", true)
		c := r.wake("what is happening?")
		c.setSaved(turn("user", "SAVED-MARK what is happening?"))
		c.call(t, "c1", time.Time{})
		r.tools.waitRun(t)
		c.setPending(1)
		c.say(t, "Let me check.")
		r.quiet()
		r.endSession()
		del(r)
		eventually(t, "the pending session to close at once", c.isClosed)
		c.call(t, "c2", time.Time{})
		c.barrier(t)
		never(t, "a call of the deleted session ran", 100*time.Millisecond, func() bool { return len(r.tools.runsNow()) > 1 })
		c.endEvents()
		r.startSession("sess-2")
		next := r.wake("and when does it ship?")
		if seedHas(next.start.Seed, "SAVED-MARK") || seedHas(next.start.Seed, "RECENT-MARK") {
			t.Errorf("the next seed %+v holds deleted words", next.start.Seed)
		}
	})
	t.Run("control: no delete", func(t *testing.T) {
		r := newLoopRig(t, false, nil)
		r.hear("RECENT-MARK the budget is due.", true)
		c := r.wake("what is happening?")
		c.setSaved(turn("user", "SAVED-MARK what is happening?"))
		c.say(t, "It is in review.")
		r.quiet()
		eventually(t, "the session to close", c.isClosed)
		r.clock.Advance(2 * time.Second) // as nextWake says it
		next := r.wake("and when does it ship?")
		if !seedHas(next.start.Seed, "SAVED-MARK") || !seedHas(next.start.Seed, "RECENT-MARK") {
			t.Errorf("control: the next seed %+v lacks the markers, so the rows above prove nothing", next.start.Seed)
		}
	})
}

// linesSaidSoFar is a line delete of every line of the meeting said until
// now: a word said later is in none of them.
func linesSaidSoFar(r *loopRig) []meeting.Span {
	return []meeting.Span{{To: r.clock.Now()}}
}

// TestASegmentDeleteDropsTheSavedConversation fails if a segment delete leaves
// any of the deleted meeting's words in the saved conversation, the recent
// text or a session that holds them. It also fails if a delete of lines
// elsewhere in the meeting leaves the saved conversation or the recent text:
// the notice drops both, whatever words they hold.
func TestASegmentDeleteDropsTheSavedConversation(t *testing.T) {
	runParallel(t)
	deleteRows(t, func(r *loopRig) { r.l.SegmentsDeleted("sess-1", linesSaidSoFar(r)) }, false)
	t.Run("a delete of lines elsewhere in the meeting", func(t *testing.T) {
		r := newLoopRig(t, false, nil)
		r.hear("RECENT-MARK the budget is due.", true)
		c := r.wake("what is happening?")
		c.setSaved(turn("user", "SAVED-MARK what is happening?"))
		c.say(t, "It is in review.")
		r.quiet()
		eventually(t, "the session to close", c.isClosed)
		r.l.SegmentsDeleted("sess-1", elsewhereSpans)
		r.clock.Advance(2 * time.Second) // as deleteRows' control says the next wake
		next := r.wake("and when does it ship?")
		if seedHas(next.start.Seed, "SAVED-MARK") || seedHas(next.start.Seed, "RECENT-MARK") {
			t.Errorf("the next seed %+v holds the saved conversation or the recent text of before the delete", next.start.Seed)
		}
	})
	// A call still pending when a delete closes its session is refused,
	// and its row says so.
	for _, lc := range lifecycles {
		t.Run(lc.name+", a pending call's row reads refused", func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.tools.hold = true
			c := r.wake("what is happening?")
			c.call(t, "c1", r.clock.Now())
			r.tools.waitRun(t)
			c.setPending(1)
			c.say(t, "Let me check.")
			r.l.SegmentsDeleted("sess-1", allSpans)
			r.quietPastWork() // a kept session closes at its exchange's end
			eventually(t, "the session to close", c.isClosed)
			eventually(t, "the pending call's row to read refused", func() bool {
				rows := r.rec.rows("call")
				return len(rows) == 1 && rows[0].Status == string(tools.StatusRefused)
			})
		})
	}
}

// TestASessionDeleteDropsWhatTheLoopHoldsOfIt fails if a session delete leaves
// any of its words in the loop, or a later call of it runs or is recorded.
func TestASessionDeleteDropsWhatTheLoopHoldsOfIt(t *testing.T) {
	runParallel(t)
	deleteRows(t, func(r *loopRig) { r.l.SessionsDeleted([]string{"sess-1"}) }, true)
	t.Run("a later call of a deleted session's exchange", func(t *testing.T) {
		r := newLoopRig(t, false, nil)
		r.voice.lingers = true
		c := r.wake("what is happening?")
		c.setPending(1)
		c.say(t, "Let me check.")
		r.quiet()
		r.endSession()
		r.l.SessionsDeleted([]string{"sess-1"})
		eventually(t, "the deleted session's conversation to close", c.isClosed)
		rowsBefore := len(r.rec.rows("call"))
		c.call(t, "late", time.Time{})
		c.barrier(t)
		never(t, "a call of a deleted session ran", 100*time.Millisecond, func() bool { return len(r.tools.runsNow()) > 0 })
		if n := len(r.rec.rows("call")); n != rowsBefore {
			t.Errorf("%d call rows, want none written for the deleted session", n-rowsBefore)
		}
		c.endEvents()
	})
}

// TestASaidRowCarriesItsExchangesHeardSpan fails if a said row does not carry
// its exchange's heard span, by which a segment delete of the request also
// erases the answer, or if a said row is written with no such span: the
// record refuses it, as no segment delete could find it. The voice's speech
// plays either way.
func TestASaidRowCarriesItsExchangesHeardSpan(t *testing.T) {
	runParallel(t)
	t.Run("the exchange's span", func(t *testing.T) {
		r := newLoopRig(t, true, nil)
		tr := r.result("Wispr, what is happening?", true)
		r.l.Heard(r.place(tr))
		c := r.waitOpen()
		c.say(t, "It is in review.")
		r.quiet()
		eventually(t, "the said row", func() bool { return len(r.rec.rows("said")) == 1 })
		row := r.rec.rows("said")[0]
		from, to := tr.Words[0].At, tr.Words[len(tr.Words)-1].At.Add(150*time.Millisecond)
		if row.HeardFrom == nil || row.HeardTo == nil || !row.HeardFrom.Equal(from) || !row.HeardTo.Equal(to) {
			t.Errorf("the said row's span is %v to %v, want its exchange's %v to %v", row.HeardFrom, row.HeardTo, from, to)
		}
	})
	t.Run("an exchange with no heard span", func(t *testing.T) {
		r := newLoopRig(t, true, nil)
		c := r.wake("what is happening?")
		r.l.mu.Lock()
		r.l.ex.dropHeard()
		r.l.mu.Unlock()
		c.say(t, "It is in review.")
		if played, _ := c.spoken(); !slices.Equal(played, []string{"It is in review."}) {
			t.Errorf("played %q, want the voice's speech to play", played)
		}
		r.quiet()
		drainRecord(t, r)
		if rows := r.rec.rows("said"); len(rows) != 0 {
			t.Fatalf("a said row was written with no heard span: %+v", rows)
		}
	})
}

// TestTurningTheVoiceOffClosesTheSessionAndHearsNoWake fails if voice.enabled
// turned off leaves the session open or the voice playing, or a wake opens
// one, or the voice turned on again does not open one at the next wake.
func TestTurningTheVoiceOffClosesTheSessionAndHearsNoWake(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		for _, hook := range []bool{true, false} {
			name := lc.name + ", the settings hook"
			if !hook {
				name = lc.name + ", read at the next result"
			}
			t.Run(name, func(t *testing.T) {
				r := newLoopRig(t, lc.keeps, nil)
				c := r.wake("what is happening?")
				c.startSpeaking(t)
				eventually(t, "the voice speaking on the speaker", func() bool { return len(r.voiceSpeeches()) > 0 })
				if hook {
					r.setEnabled(false)
				} else {
					r.mu.Lock()
					r.enabled = false
					r.mu.Unlock()
					r.hear("So, the budget.", true)
				}
				eventually(t, "the session to close", c.isClosed)
				eventually(t, "the speaker to cut the voice", func() bool {
					return slices.ContainsFunc(r.voiceSpeeches(), func(e audio.SpeechEvent) bool { return !e.Started && e.Cancelled })
				})
				c.stopTone()
				r.hear("Wispr, are you there?", true)
				r.noOpen("a wake opened a session with the voice off", 100*time.Millisecond)
				if n := r.count("wake_heard"); n != 1 {
					t.Errorf("%d wake_heard lines, want none with the voice off", n-1)
				}
				r.setEnabled(true)
				r.wake("are you there?")
			})
		}
	}
}

func TestSaidFragmentsMakeOneRowPerSpeech(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			c := r.wake("what is happening?")
			c.send(TalkEvent{Kind: SpeechStarted, Speech: 11})
			var fragments []string
			for i, text := range []string{"  It is in re", "view", ".", " ", "It ships Fri", "day.  "} {
				key := fmt.Sprintf("fragment-%d", i)
				fragments = append(fragments, key)
				c.send(TalkEvent{Kind: Said, Speech: 11, Fragment: key, Text: text})
			}
			c.send(TalkEvent{Kind: Delivered, Speech: 11, Fragments: fragments, Outcome: OutcomeConfirmed})
			c.send(TalkEvent{Kind: SpeechEnded, Speech: 11})
			c.say(t, "Anything else?")
			r.quiet()
			drainRecord(t, r)
			rows := r.rec.rows("said")
			if len(rows) != 2 {
				t.Fatalf("two speeches made %d said rows, want 2", len(rows))
			}
			if rows[0].Text != "  It is in review. It ships Friday.  " || rows[0].Exchange != 1 || rows[0].SessionID != "sess-1" {
				t.Fatalf("joined row = %+v", rows[0])
			}
			if rows[1].Text != "Anything else?" {
				t.Fatalf("a separate speech did not get its own row: %+v", rows)
			}
		})
	}
}

func TestPendingSaidFlushesAtCloseBoundaries(t *testing.T) {
	runParallel(t)
	for _, boundary := range []struct {
		name string
		end  func(*loopRig, *fakeTalk)
	}{
		{"exchange ended", func(r *loopRig, _ *fakeTalk) { r.quietPastWork() }},
		{"session closed", func(_ *loopRig, c *fakeTalk) { c.send(TalkEvent{Kind: Closed}) }},
		{"events closed", func(_ *loopRig, c *fakeTalk) { c.endEvents() }},
		{"consent stop", func(r *loopRig, _ *fakeTalk) { r.l.Stop("button") }},
	} {
		t.Run(boundary.name, func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			c := r.wake("what is happening?")
			c.setPending(1)
			c.send(TalkEvent{Kind: Said, Speech: 11, Fragment: "one", Text: "It is"})
			c.send(TalkEvent{Kind: Said, Speech: 11, Fragment: "two", Text: " in review."})
			drainRecord(t, r)
			if rows := r.rec.rows("said"); len(rows) != 0 {
				t.Fatalf("unfinished speech wrote %d rows before its boundary", len(rows))
			}
			boundary.end(r, c)
			want := storage.VoiceDeliveryUnknown
			if boundary.name == "exchange ended" {
				want = storage.VoiceDeliveryPending
			}
			eventually(t, "the joined said row at the boundary", func() bool {
				rows := r.rec.rows("said")
				return len(rows) == 1 && rows[0].Status == want
			})
			drainRecord(t, r)
			if rows := r.rec.rows("said"); len(rows) != 1 || rows[0].Text != "It is in review." || rows[0].Status != want {
				t.Fatalf("boundary rows = %+v, want one joined %s row", rows, want)
			}
		})
	}
}

func TestDeletesClearPendingSaid(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		for _, del := range []struct {
			name string
			run  func(*Loop)
		}{
			{"segments", func(l *Loop) { l.SegmentsDeleted("sess-1", allSpans) }},
			{"session", func(l *Loop) { l.SessionsDeleted([]string{"sess-1"}) }},
		} {
			t.Run(lc.name+"/"+del.name, func(t *testing.T) {
				r := newLoopRig(t, lc.keeps, nil)
				c := r.wake("what is happening?")
				c.send(TalkEvent{Kind: Said, Speech: 11, Text: "ERASE-MARK"})
				del.run(r.l)
				if lc.keeps {
					c.send(TalkEvent{Kind: SpeechEnded, Speech: 11})
					r.quiet()
				}
				eventually(t, "the deleted conversation to close", c.isClosed)
				drainRecord(t, r)
				if rows := r.rec.rows("said"); len(rows) != 0 {
					t.Fatalf("pending deleted words reached the record: %+v", rows)
				}
			})
		}
	}
}

func drainRecord(t *testing.T, r *loopRig) {
	t.Helper()
	done := make(chan struct{})
	r.l.effects.push(func() { close(done) })
	select {
	case <-done:
	case <-time.After(testWait):
		t.Fatal("the record effects queue did not drain")
	}
}

func TestPendingSaidKeepsSpeechOwnersAndExchangesSeparate(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	c := r.wake("what is happening?")
	c.send(TalkEvent{Kind: Said, Speech: 11, Fragment: "a", Text: "First "})
	c.send(TalkEvent{Kind: Said, Speech: 12, Fragment: "b", Text: "Second "})
	c.send(TalkEvent{Kind: Said, Speech: 11, Fragment: "c", Text: "owner."})
	c.send(TalkEvent{Kind: Said, Speech: 12, Fragment: "d", Text: "owner."})
	c.send(TalkEvent{Kind: SpeechEnded, Speech: 11})
	c.send(TalkEvent{Kind: SpeechEnded, Speech: 12})
	drainRecord(t, r)
	if rows := r.rec.rows("said"); len(rows) != 0 {
		t.Fatalf("audio end finalized transcript owners too soon: %+v", rows)
	}
	r.quiet()
	drainRecord(t, r)
	if rows := r.rec.rows("said"); len(rows) != 2 || rows[0].Text != "First owner." || rows[1].Text != "Second owner." {
		t.Fatalf("interleaved owners lost their words: %+v", rows)
	}
	eventually(t, "the kept session muted", c.muted)
	r.hear("Wispr, when does it ship?", true)
	eventually(t, "the kept session unmuted", func() bool { return !c.muted() })
	c.send(TalkEvent{Kind: Said, Speech: 13, Fragment: "next", Text: "Next exchange."})
	c.send(TalkEvent{Kind: SpeechEnded, Speech: 13})
	r.quiet()
	drainRecord(t, r)
	if rows := r.rec.rows("said"); len(rows) != 3 || rows[2].Exchange != 2 || rows[2].Text != "Next exchange." {
		t.Fatalf("the next exchange reused an earlier aggregate: %+v", rows)
	}
}

// An audio end is not a transcript end: a speech's audio can end before the
// vendor finishes Said, and the same owner can receive text even after the
// exchange.
func TestHeldAndLateSaidKeepsOneRowPerOwner(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			c := r.wake("what is happening?")
			if lc.keeps {
				c.toldAtOpen(t) // its read of the record ends the run of words that wait then
			}
			c.setPending(1)
			c.send(TalkEvent{Kind: SpeechStarted, Speech: 11})
			c.send(TalkEvent{Kind: Said, Speech: 11, Fragment: "a", Text: "  It ships Fri"})
			c.send(TalkEvent{Kind: SpeechEnded, Speech: 11})
			c.send(TalkEvent{Kind: Said, Speech: 11, Fragment: "b", Text: "day"})
			drainRecord(t, r)
			if rows := r.rec.rows("said"); len(rows) != 0 {
				t.Fatalf("the speech's SpeechEnded finalized its transcript: %+v", rows)
			}
			r.quietPastWork()
			drainRecord(t, r)
			rows := r.rec.rows("said")
			if len(rows) != 1 || rows[0].Text != "  It ships Friday" {
				t.Fatalf("cut transcript at exchange end = %+v", rows)
			}
			id := rows[0].ID
			c.send(TalkEvent{Kind: Said, Speech: 11, Fragment: "c", Text: ".  "})
			// A held-from-first-frame owner has no SpeechEnded callback.
			c.send(TalkEvent{Kind: Said, Speech: 12, Fragment: "d", Text: "Late "})
			c.send(TalkEvent{Kind: Said, Speech: 12, Fragment: "e", Text: "answer."})
			// Late words are written once they settle, with no other wake or close.
			r.clock.Advance(loopSaidSettle)
			drainRecord(t, r)
			rows = r.rec.rows("said")
			if len(rows) != 2 || rows[0].ID != id || rows[0].Text != "  It ships Friday.  " || rows[1].Text != "Late answer." {
				t.Fatalf("late transcript duplicated an owner or stayed pending: %+v", rows)
			}
			c.send(TalkEvent{Kind: Delivered, Speech: 11, Fragments: []string{"a", "b", "c"}, Outcome: OutcomeConfirmed})
			c.send(TalkEvent{Kind: Delivered, Speech: 12, Fragments: []string{"d", "e"}, Outcome: OutcomeHeld})
			r.clock.Advance(loopSaidSettle)
			drainRecord(t, r)
			if lc.keeps {
				r.hear("Wispr, anything else?", true)
				eventually(t, "the kept session unmuted", func() bool { return !c.muted() })
				c.send(TalkEvent{Kind: Said, Speech: 11, Text: " Still on time."})
				c.send(TalkEvent{Kind: Said, Speech: 13, Text: "Next exchange."})
				r.quietPastWork()
				drainRecord(t, r)
				rows = r.rec.rows("said")
				if len(rows) != 4 || rows[0].ID != id || rows[0].Exchange != 1 || rows[0].Text != "  It ships Friday.  " || rows[2].Exchange != 1 || rows[3].Exchange != 2 {
					t.Fatalf("a new fragment changed a decided row: %+v", rows)
				}
			}
			r.l.Stop("button")
			drainRecord(t, r)
			wantRows := 2
			if lc.keeps {
				wantRows = 4
			}
			if rows = r.rec.rows("said"); len(rows) != wantRows {
				t.Fatalf("closing wrote an owner twice: %+v", rows)
			}
		})
	}
}

// Late words wait loopSaidSettle for their next fragment. Fails if a stop or a
// shutdown inside that wait loses them, or if a session deleted inside it
// still has them written. The end of a sentence whose words came before its
// exchange ended was held back from the room and those were not, so once the
// close decides them it has its own row.
func TestLateSaidStillSettlingIsWrittenOrDropped(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name string
		end  func(*testing.T, *loopRig)
		want []string
	}{
		{"stopped", func(t *testing.T, r *loopRig) {
			r.l.Stop("button")
			eventually(t, "the conversation gone", r.noTalks)
			drainRecord(t, r)
		}, []string{"It ships Friday", "Late answer.", "."}},
		{"shut down", func(_ *testing.T, r *loopRig) { r.l.Close() }, []string{"It ships Friday", "Late answer.", "."}},
		{"session deleted", func(t *testing.T, r *loopRig) {
			r.l.SessionsDeleted([]string{"sess-1"})
			r.clock.Advance(loopSaidSettle)
			drainRecord(t, r)
		}, []string{"It ships Friday"}},
	} {
		for _, lc := range lifecycles {
			t.Run(tc.name+", "+lc.name, func(t *testing.T) {
				r := newLoopRig(t, lc.keeps, nil)
				c := r.wake("when does it ship?")
				if lc.keeps {
					c.toldAtOpen(t) // its read of the record writes the words that wait then
				}
				c.setPending(1)
				c.send(TalkEvent{Kind: Said, Speech: 11, Fragment: "a", Text: "It ships Friday"})
				c.send(TalkEvent{Kind: SpeechEnded, Speech: 11})
				r.quietPastWork()
				drainRecord(t, r)
				c.send(TalkEvent{Kind: Said, Speech: 11, Fragment: "b", Text: "."})
				c.send(TalkEvent{Kind: Said, Speech: 12, Fragment: "c", Text: "Late answer."})
				tc.end(t, r)
				var got []string
				for _, row := range r.rec.rows("said") {
					got = append(got, row.Text)
				}
				if !slices.Equal(got, tc.want) {
					t.Fatalf("said rows %q, want %q", got, tc.want)
				}
			})
		}
	}
}

func TestWhitespaceOnlySaidWritesNoRow(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	c := r.wake("what is happening?")
	c.send(TalkEvent{Kind: Said, Speech: 11, Text: " \t"})
	c.send(TalkEvent{Kind: Said, Speech: 11, Text: "\n "})
	r.quiet()
	drainRecord(t, r)
	if rows := r.rec.rows("said"); len(rows) != 0 {
		t.Fatalf("whitespace-only transcript wrote a row: %+v", rows)
	}
}
