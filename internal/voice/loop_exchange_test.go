package voice

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The tests here carry the names of c-exchange's checks in verification.md,
// run against a fake voice of each lifecycle: one that keeps its session for
// the meeting (GPT-Live's) and one that opens a session an exchange
// (Deepgram's).

// lifecycles are the two session lifecycles every exchange rule holds for.
var lifecycles = []struct {
	name  string
	keeps bool
}{{"kept session", true}, {"a session an exchange", false}}

// quiet runs the clock past the quiet that ends an exchange after the voice's
// last word.
func (r *loopRig) quiet() {
	r.clock.Advance(ExchangeQuietWait + 100*time.Millisecond)
}

// quietPastWork runs the clock past the wait that ends an exchange whose
// voice still works after the last speech in it.
func (r *loopRig) quietPastWork() {
	r.clock.Advance(loopWorkWait + 100*time.Millisecond)
}

// TestAWakeOpensOrUnmutesTheSession fails if a wake does not open the voice's
// session with the meeting's context, the functions and the speaker, or, on a
// voice that keeps its session, if a later wake opens another instead of
// unmuting the one it has.
func TestAWakeOpensOrUnmutesTheSession(t *testing.T) {
	runParallel(t)
	t.Run("kept session", func(t *testing.T) {
		r := newLoopRig(t, true, nil)
		r.hear("We ship the voice on Friday.", true)
		r.clock.Advance(30 * time.Second)
		c := r.wake("what is happening?")
		if c.start.SessionID != "sess-1" {
			t.Errorf("Start.SessionID is %q, want sess-1", c.start.SessionID)
		}
		if !seedHas(c.start.Seed, "ship the voice on Friday") {
			t.Errorf("Start.Seed %+v holds none of the room's last two minutes", c.start.Seed)
		}
		if len(c.start.Functions) != 1 || c.start.Functions[0].Name != "dispatch_read" {
			t.Errorf("Start.Functions is %+v, want the function set's", c.start.Functions)
		}
		if c.start.Out != r.out || c.start.Audio == nil {
			t.Errorf("Start gives Out %p and Audio %v, want the speaker %p and a room audio channel", c.start.Out, c.start.Audio, r.out)
		}
		r.waitTiming("wake_heard", "wake_chime_queued")
		c.say(t, "It is in review.")
		r.quiet()
		eventually(t, "the input muted after the exchange", c.muted)
		eventually(t, "the voice's audio held between exchanges", c.isHeld)
		c.toldAtOpen(t)
		told := len(c.contextsNow())
		r.hear("Wispr, and when does it ship?", true)
		r.noOpen("a second wake opened a second session of a voice that keeps its session", 200*time.Millisecond)
		eventually(t, "the input unmuted at the second wake", func() bool { return !c.muted() })
		eventually(t, "the voice's audio released at the second wake", func() bool { return !c.isHeld() })
		if n := r.count("wake_heard"); n != 2 {
			t.Errorf("%d wake_heard lines, want one a wake", n)
		}
		eventually(t, "the held-results context at the second wake", func() bool {
			return slices.Contains(c.contextsNow()[told:], HeldResultsContext(nil))
		})
	})
	t.Run("a session an exchange", func(t *testing.T) {
		r := newLoopRig(t, false, nil)
		first := r.wake("what is happening?")
		first.say(t, "It is in review.")
		r.quiet()
		eventually(t, "the first exchange's session to close", first.isClosed)
		second := r.wake("and when does it ship?")
		if second == first {
			t.Fatal("the second wake reused the first exchange's session")
		}
		if second.start.SessionID != "sess-1" {
			t.Errorf("Start.SessionID is %q, want sess-1", second.start.SessionID)
		}
	})
}

// TestTheFirstWordsAfterTheWakeReachTheSession fails if the room audio of the
// wake and the words after it, said before their transcript came, does not
// reach the voice, or if audio from before the wake word does.
func TestTheFirstWordsAfterTheWakeReachTheSession(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.writeTap(TapRate, 10000)        // before the wake word: the room's, not the voice's
			r.writeTap(TapRate, 20000)        // the wake and the question, before their transcript
			c := r.wake("what is happening?") // its words were captured in the last 0.8 s
			r.writeTap(TapRate/4, -20000)     // said after the transcript came
			eventually(t, "the question's audio and what follows it at the voice", func() bool {
				s := c.samples()
				return hasMarker(s, 20000) && hasMarker(s, -20000)
			})
			if hasMarker(c.samples(), 10000) {
				t.Error("the voice got room audio from before the wake word")
			}
		})
	}
}

// TestTheVoiceHearsNothingFromBeforeTheWakeWord fails if the voice gets room
// audio from before the wake word, or not all of the room's audio since, when
// the tap's newest audio is older than the wake's transcript: by the part of a
// buffer the microphone still fills, or by more, when the microphone loop was
// held up between the live transcription's copy of a buffer and the tap's.
func TestTheVoiceHearsNothingFromBeforeTheWakeWord(t *testing.T) {
	runParallel(t)
	for _, age := range []time.Duration{0, 200 * time.Millisecond, 600 * time.Millisecond} {
		t.Run(age.String(), func(t *testing.T) {
			r := newLoopRig(t, false, func(cfg *LoopConfig, r *loopRig) {
				r.tap = NewTapOn(r.clock)
				cfg.Tap = r.tap
			})
			// "Wispr, what is happening?" was captured in the last 0.8 s, of
			// which the tap has all but the last age.
			said := int((800*time.Millisecond - age) * TapRate / time.Second)
			r.writeTap(TapRate, 10000) // before the wake word
			r.writeTap(said, 20000)
			r.clock.Advance(age)
			c := r.wake("what is happening?")
			eventually(t, "the audio since the wake word at the voice", func() bool { return markerSamples(c.samples(), 20000) == said })
			if n := markerSamples(c.samples(), 10000); n > 0 {
				t.Errorf("the voice got %v of room audio from before the wake word", samplesDuration(n))
			}
		})
	}
}

// TestTheVoiceHearsNothingFromBeforeAWakeWordTheTapGetsLate fails if the
// voice gets room audio from before the wake word, or not all of the room's
// audio since, when the buffer that holds the wake word reaches the tap only
// after the wake: the microphone loop gives each buffer to the live
// transcription first and to the tap last, so a slow write between them can
// hold the tap's copy back past the wake's transcript.
func TestTheVoiceHearsNothingFromBeforeAWakeWordTheTapGetsLate(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, false, func(cfg *LoopConfig, r *loopRig) {
		r.tap = NewTapOn(r.clock)
		cfg.Tap = r.tap
	})
	read := r.clock.Now()
	r.writeTap(TapRate, 10000) // before the wake word, the last buffer read at read
	// "Wispr, what is happening?" was captured in the last 0.8 s: from 150 ms
	// after the end of the tap's newest audio.
	r.clock.Advance(950 * time.Millisecond)
	c := r.wake("what is happening?")
	// The buffers the microphone read meanwhile reach the tap now: 150 ms
	// from before the wake word, then 600 ms from it on.
	late := func(after time.Duration, pcm ...[]byte) {
		r.tap.MarkCaptured(read.Add(after))
		if _, err := r.tap.Write(slices.Concat(pcm...)); err != nil {
			t.Fatal(err)
		}
	}
	late(250*time.Millisecond, pcmBytes(2400, 10000), pcmBytes(1600, 20000))
	late(500*time.Millisecond, pcmBytes(4000, 20000))
	late(750*time.Millisecond, pcmBytes(4000, 20000))
	r.writeTap(TapRate/4, -20000) // said after the transcript came
	r.clock.Advance(time.Second)  // the tap paces them out
	eventually(t, "what was said after the transcript at the voice", func() bool { return hasMarker(c.samples(), -20000) })
	if n := markerSamples(c.samples(), 10000); n > 0 {
		t.Errorf("the voice got %v of room audio from before the wake word", samplesDuration(n))
	}
	if n := markerSamples(c.samples(), 20000); n != 9600 {
		t.Errorf("the voice got %v of the room audio since the wake word, want 600ms", samplesDuration(n))
	}
}

// TestTheVoiceHearsNothingFromBeforeTheWakeWordAcrossAGapInCapture fails if
// the voice gets room audio from before the wake word, or not all of the
// room's audio since, when the tap's buffers since the wake word are not back
// to back in time: the microphone loop was held up so long that the
// microphone lost audio and was opened again, or its next read came late.
func TestTheVoiceHearsNothingFromBeforeTheWakeWordAcrossAGapInCapture(t *testing.T) {
	runParallel(t)
	for _, late := range []time.Duration{100 * time.Millisecond, 700 * time.Millisecond} {
		t.Run(late.String(), func(t *testing.T) {
			r := newLoopRig(t, false, func(cfg *LoopConfig, r *loopRig) {
				r.tap = NewTapOn(r.clock)
				cfg.Tap = r.tap
			})
			said := r.clock.Now()
			r.writeTap(TapRate, 10000) // before the wake word, which starts at said
			write := func(read time.Duration) {
				r.tap.MarkCaptured(said.Add(read))
				if _, err := r.tap.Write(pcmBytes(TapRate/4, 20000)); err != nil {
					t.Fatal(err)
				}
			}
			write(250 * time.Millisecond)      // the wake word's buffer
			write(500*time.Millisecond + late) // the next, read late or after a loss
			// Nine words, 0.2 s apart, the last ending captured just before
			// their result came: the wake word starts at said.
			r.clock.Advance(1800 * time.Millisecond)
			c := r.wake("what is the state of the release today?")
			eventually(t, "the audio since the wake word at the voice", func() bool { return markerSamples(c.samples(), 20000) == TapRate/2 })
			if n := markerSamples(c.samples(), 10000); n > 0 {
				t.Errorf("the voice got %v of room audio from before the wake word", samplesDuration(n))
			}
		})
	}
}

// TestTheVoiceHearsNothingFromBeforeAnUntimedWakeWord fails if the voice gets
// room audio from before the wake word when the wake's result carries no
// capture times for its words: the replay then starts the words' length
// before the result came (hearsFrom), and the result comes after its words.
func TestTheVoiceHearsNothingFromBeforeAnUntimedWakeWord(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, false, func(cfg *LoopConfig, r *loopRig) {
		r.tap = NewTapOn(r.clock)
		cfg.Tap = r.tap
	})
	r.writeTap(TapRate, 10000)     // before the wake word
	r.writeTap(TapRate*4/5, 20000) // the last 0.8 s: "Wispr, what is happening?"
	tr := r.result("Wispr, what is happening?", true)
	for i := range tr.Words {
		tr.Words[i].At = time.Time{}
	}
	tr.From, tr.FromExact = time.Time{}, false
	r.l.OnTranscript(tr)
	c := r.waitOpen()
	eventually(t, "the audio since the wake word at the voice", func() bool { return hasMarker(c.samples(), 20000) })
	if n := markerSamples(c.samples(), 10000); n > 0 {
		t.Errorf("the voice got %v of room audio from before the wake word", samplesDuration(n))
	}
}

// TestQuietMutesInput fails if the input stays open 10 s after the voice's
// last word with no room speech, or closes sooner, or closes while the room
// still talks after the voice.
func TestQuietMutesInput(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			c := r.wake("what is happening?")
			c.say(t, "It is in review.")
			r.clock.Advance(ExchangeQuietWait - 100*time.Millisecond)
			c.barrier(t)
			if c.muted() || !r.exchangeOpen() {
				t.Fatal("the input closed before 10 s of quiet after the voice's last word")
			}
			r.clock.Advance(200 * time.Millisecond)
			eventually(t, "Mute(true) 10 s after the voice's last word", c.muted)
			if r.exchangeOpen() {
				t.Error("the exchange is still open after its input closed")
			}
		})
		t.Run(lc.name+", the room talks after the voice", func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			c := r.wake("what is happening?")
			c.say(t, "It is in review.")
			r.clock.Advance(6 * time.Second)
			r.hear("So we should check the budget.", true)
			r.clock.Advance(6 * time.Second) // 12 s after the voice, 6 s after the room
			c.barrier(t)
			if c.muted() || !r.exchangeOpen() {
				t.Fatal("the input closed 6 s after room speech")
			}
			r.clock.Advance(4100 * time.Millisecond)
			eventually(t, "Mute(true) 10 s after the room's last speech", c.muted)
		})
	}
}

// TestAnIdleSessionClosesAndItsConversationIsSaved fails if a kept session
// muted for 2 minutes with nothing pending or playing stays open, closes
// sooner, or loses its conversation.
func TestAnIdleSessionClosesAndItsConversationIsSaved(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	c := r.wake("what is happening?")
	c.say(t, "It is in review.")
	c.setSaved(turn("user", "SAVED-1 what is happening?"), turn("assistant", "It is in review."))
	r.quiet()
	eventually(t, "the input muted", c.muted)
	r.clock.Advance(loopIdleClose - 2*time.Second)
	never(t, "the muted session closed before 2 minutes", 50*time.Millisecond, c.isClosed)
	r.clock.Advance(3 * time.Second)
	eventually(t, "the idle session to close", c.isClosed)
	next := r.wake("and when does it ship?")
	if !seedHas(next.start.Seed, "SAVED-1") {
		t.Errorf("the next session's seed %+v holds none of the saved conversation", next.start.Seed)
	}
}

// TestTheNextSessionStartsFromTheSavedConversation fails if a closed
// conversation's turns are not in the next seed of the same recorder session,
// or if any turn or recent word of an ended recorder session reaches a later
// session's seed.
func TestTheNextSessionStartsFromTheSavedConversation(t *testing.T) {
	runParallel(t)
	// closeTalk closes c as its lifecycle does once its exchange is quiet: a
	// session an exchange at once, a kept one when its vendor ends it.
	closeTalk := func(t *testing.T, r *loopRig, c *fakeTalk, keeps bool) {
		t.Helper()
		r.quiet()
		if keeps {
			c.send(TalkEvent{Kind: Closed, Err: errors.New("session expired")})
			c.endEvents()
		}
		eventually(t, "the conversation to close", c.isClosed)
	}
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.hear("RECENT-MARK the budget is due.", true)
			c := r.wake("what is happening?")
			c.setSaved(turn("user", "SAVED-MARK what is happening?"))
			c.say(t, "It is in review.")
			closeTalk(t, r, c, lc.keeps)
			next := r.wake("and when does it ship?")
			if !seedHas(next.start.Seed, "SAVED-MARK") || !seedHas(next.start.Seed, "RECENT-MARK") {
				t.Errorf("the next seed of the same recorder session %+v lacks the saved turn or the recent text", next.start.Seed)
			}
		})
		t.Run(lc.name+", across a recorder session's end", func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.hear("RECENT-MARK the budget is due.", true)
			c := r.wake("what is happening?")
			c.setSaved(turn("user", "SAVED-MARK what is happening?"))
			c.say(t, "It is in review.")
			r.quiet()
			r.endSession()
			eventually(t, "the conversation of the ended session to close", c.isClosed)
			r.startSession("sess-2")
			next := r.wake("what is on the agenda?")
			if seedHas(next.start.Seed, "SAVED-MARK") || seedHas(next.start.Seed, "RECENT-MARK") {
				t.Errorf("the first seed of the next recorder session %+v holds words of the one that ended", next.start.Seed)
			}
		})
	}
	t.Run("a session an exchange that closes after the next recorder session started", func(t *testing.T) {
		r := newLoopRig(t, false, nil)
		c := r.wake("what is happening?")
		c.setSaved(turn("user", "SAVED-MARK what is happening?"))
		c.setPending(1)
		c.say(t, "Let me check.")
		r.quiet()
		r.endSession()
		r.startSession("sess-2")
		never(t, "the pending conversation closed", 50*time.Millisecond, c.isClosed)
		c.setPending(0)
		r.clock.Advance(loopCheckEvery)
		eventually(t, "the conversation to close once nothing is pending", c.isClosed)
		next := r.wake("what is on the agenda?")
		if seedHas(next.start.Seed, "SAVED-MARK") {
			t.Errorf("the next recorder session's seed %+v holds a turn of the ended one", next.start.Seed)
		}
	})
}

// TestSpeechOutsideAnExchangeIsDroppedAndHeld checks the audio gate,
// context and held record on both voice lifecycles.
func TestSpeechOutsideAnExchangeIsDroppedAndHeld(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			c := r.wake("what is happening?")
			c.setPending(1)
			c.say(t, "Let me check.")
			r.quietPastWork()
			eventually(t, "the voice's audio held once the exchange ended", c.isHeld)
			starts := func() int {
				n := 0
				for _, e := range r.voiceSpeeches() {
					if e.Started {
						n++
					}
				}
				return n
			}
			started := starts()
			c.say(t, "It ships on Friday.")
			c.barrier(t)
			r.clock.Advance(loopSaidSettle)
			drainRecord(t, r)
			if !slices.ContainsFunc(r.rec.all(), func(row storage.VoiceItem) bool {
				return row.Held && row.Text == "It ships on Friday."
			}) {
				t.Fatal("late answer is absent from the held record")
			}
			played, dropped := c.spoken()
			if !slices.Equal(played, []string{"Let me check."}) || !slices.Equal(dropped, []string{"It ships on Friday."}) {
				t.Errorf("played %q and dropped %q, want the answer after the exchange dropped", played, dropped)
			}
			eventually(t, "the voice told the room has not heard its answer", func() bool {
				return slices.Contains(c.contextsNow(), heldAnswerContext)
			})
			never(t, "the speaker played audio after the exchange ended", 100*time.Millisecond, func() bool {
				return starts() > started
			})
		})
	}
}

// TestNoSessionClosesWhileWorkIsPending fails if a session closes while its
// voice has work pending or speech playing.
func TestNoSessionClosesWhileWorkIsPending(t *testing.T) {
	runParallel(t)
	t.Run("kept session", func(t *testing.T) {
		r := newLoopRig(t, true, nil)
		c := r.wake("what is happening?")
		c.say(t, "Let me check.")
		c.setPending(1)
		r.quietPastWork()
		eventually(t, "the input muted", c.muted)
		r.clock.Advance(loopIdleClose + 30*time.Second)
		never(t, "the muted session closed with a delegation pending", 50*time.Millisecond, c.isClosed)
		c.setPending(0)
		id := c.startSpeaking(t) // the delegation's answer, held, still speaking
		r.clock.Advance(loopCheckEvery)
		never(t, "the muted session closed while its voice spoke", 50*time.Millisecond, c.isClosed)
		c.endSpeaking(t, id)
		r.clock.Advance(loopCheckEvery)
		eventually(t, "the session to close once nothing is pending or playing", c.isClosed)
	})
	t.Run("a session an exchange", func(t *testing.T) {
		r := newLoopRig(t, false, nil)
		c := r.wake("what is happening?")
		c.setPending(1)
		c.say(t, "Let me check.")
		r.quietPastWork()
		r.clock.Advance(time.Minute)
		never(t, "the session closed with a call pending", 50*time.Millisecond, c.isClosed)
		c.setPending(0)
		r.clock.Advance(loopCheckEvery)
		eventually(t, "the session to close once nothing is pending", c.isClosed)
	})
}

// TestInputStaysOpenWhileWisprSpeaks fails if the input closes while the
// voice speaks, however long.
func TestInputStaysOpenWhileWisprSpeaks(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			c := r.wake("what is happening?")
			id := c.startSpeaking(t)
			r.clock.Advance(30 * time.Second)
			c.barrier(t)
			if c.muted() || !r.exchangeOpen() {
				t.Fatal("the input closed while the voice spoke")
			}
			c.endSpeaking(t, id)
			r.quiet()
			eventually(t, "Mute(true) once the voice is quiet", c.muted)
		})
	}
}

// TestAFollowUp7sAfterWisprIsHeard fails if a follow-up with no wake phrase,
// 7.4 s after the voice's last word, does not reach the voice or the
// exchange's heard text.
func TestAFollowUp7sAfterWisprIsHeard(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			c := r.wake("what is happening?")
			c.say(t, "It is in review.")
			r.clock.Advance(7400 * time.Millisecond)
			r.hear("And when does it ship?", true)
			r.writeTap(TapRate/4, 30000)
			eventually(t, "the follow-up's audio at the voice", func() bool { return hasMarker(c.samples(), 30000) })
			c.call(t, "c1", r.clock.Now())
			if call := r.tools.waitRun(t); !strings.Contains(call.Heard, "when does it ship") {
				t.Errorf("the call heard %q, want the follow-up in it", call.Heard)
			}
			r.clock.Advance(9 * time.Second)
			c.barrier(t)
			if c.muted() {
				t.Error("the input closed 9 s after the follow-up")
			}
		})
	}
}

// TestOtherSpeechWaitsForTheExchange fails if other speech (POST
// /api/tts/speak) begins while an exchange is open, or does not begin once it
// ended.
func TestOtherSpeechWaitsForTheExchange(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	ran := false
	if err := r.l.WithFloor(context.Background(), func() { ran = true }); err != nil || !ran {
		t.Fatalf("with no exchange WithFloor returned %v and ran %v, want it to run at once", err, ran)
	}
	c := r.wake("what is happening?")
	started := make(chan struct{})
	go func() { _ = r.l.WithFloor(context.Background(), func() { close(started) }) }()
	select {
	case <-started:
		t.Fatal("other speech began while the exchange was open")
	case <-time.After(100 * time.Millisecond):
	}
	c.say(t, "It is in review.")
	r.quiet()
	select {
	case <-started:
	case <-time.After(testWait):
		t.Fatal("other speech did not begin once the exchange ended")
	}
}

// TestAnExpiredSessionIsReopenedFromTheSave fails if a kept session its
// vendor ended is not opened again at the next wake, seeded from its saved
// conversation.
func TestAnExpiredSessionIsReopenedFromTheSave(t *testing.T) {
	runParallel(t)
	for _, during := range []bool{false, true} {
		name := "between exchanges"
		if during {
			name = "during an exchange"
		}
		t.Run(name, func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			c := r.wake("what is happening?")
			c.say(t, "It is in review.")
			c.setSaved(turn("assistant", "SAVED-EXPIRED It is in review."))
			if !during {
				r.quiet()
				eventually(t, "the input muted", c.muted)
			}
			c.send(TalkEvent{Kind: Closed, Err: errors.New("session expired")})
			c.endEvents()
			eventually(t, "the exchange to end with its session", func() bool { return !r.exchangeOpen() })
			next := r.wake("and when does it ship?")
			if !seedHas(next.start.Seed, "SAVED-EXPIRED") {
				t.Errorf("the reopened session's seed %+v holds none of the expired one's conversation", next.start.Seed)
			}
		})
	}
}

// okResult is a function's ok result.
var okResult = tools.Result{Output: `{"status":"in review"}`, Status: tools.StatusOK}
