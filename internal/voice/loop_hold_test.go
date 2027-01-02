package voice

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// heldWake is a rig whose first wake, "Wispr, what is happening?", had its call c1 held
// (HoldCalls) as its recording ended. The next recording, sess-2, runs if runs says so.
func heldWake(t *testing.T, keeps, runs bool, change func(*LoopConfig, *loopRig)) (r *loopRig, c *fakeTalk, release func()) {
	t.Helper()
	r = bubbleRig(t, keeps, change)
	c = r.wake("what is happening?")
	c.barrier(t)
	release = r.l.HoldCalls([]string{"sess-1"})
	c.call(t, "c1", time.Time{})
	r.setSession("")
	if runs {
		r.setSession("sess-2")
	}
	return r, c, release
}

// talkNow is the conversation of the open exchange.
func (r *loopRig) talkNow() *fakeTalk {
	r.l.mu.Lock()
	defer r.l.mu.Unlock()
	if r.l.ex == nil || r.l.ex.talk == nil {
		return nil
	}
	c, _ := r.l.ex.talk.conv.(*fakeTalk)
	return c
}

// roomWords is the room's words in the record, by recording.
func roomWords(t *testing.T, r *loopRig) map[string][]string {
	t.Helper()
	drainRecord(t, r)
	heard := map[string][]string{}
	rows := r.rec.rows("heard")
	for i := range rows {
		heard[rows[i].SessionID] = append(heard[rows[i].SessionID], rows[i].Text)
	}
	return heard
}

// play is a function that plays a tone of level into the tap for seconds, a quarter
// second at a time, on the tap's time and the loop's clock.
func (r *loopRig) play(t *testing.T) func(level int16, seconds int) {
	t.Helper()
	return func(level int16, seconds int) {
		for range 4 * seconds {
			if _, err := r.tap.Write(pcmBytes(TapRate/4, level)); err != nil {
				t.Fatal(err)
			}
			time.Sleep(250 * time.Millisecond) // the tap's time
			r.clock.Advance(250 * time.Millisecond)
			synctest.Wait()
		}
	}
}

// heardLevels counts the samples c heard of the tones 1000, 2000 and 3000 (play).
func heardLevels(c *fakeTalk) (n [3]int) {
	for _, s := range c.samples() {
		if i := int(s/1000) - 1; i >= 0 && i < len(n) {
			n[i]++
		}
	}
	return n
}

// TestTwoHoldsAlikeUpToTheWake fails if the loop decides at the wake where it goes. Both
// orders are the same up to the wake at 13 s, which comes once the quiet after the first
// question has passed, as far as the loop can know then: a delete holds the call of that
// question from the start. In the first, the held function takes 8 s, so the voice would
// still have been at work without the hold: the second question joins that exchange, and
// its function runs for that recording, as no other starts. In the second, the function
// ends at once, so the exchange would have been over: the second question opens its own,
// and its function runs for the recording that starts after it.
func TestTwoHoldsAlikeUpToTheWake(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		for _, order := range []struct {
			name           string
			function       int // how long the held function takes
			starts         bool
			session, heard string
		}{
			{"the voice would still be at work", 11, false, "sess-1", "Wispr, what is happening? Wispr, what is next?"},
			{"the exchange would be over", 0, true, "sess-2", "Wispr, what is next?"},
		} {
			t.Run(lc.name+"/"+order.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r, c, release := heldWake(t, lc.keeps, false, func(_ *LoopConfig, r *loopRig) { r.tools.hold = true })
					result := tools.Result{Output: `{"ok":true}`, Status: tools.StatusOK}
					asked := false
					for second := range 50 {
						switch second {
						case 13:
							r.hear("Wispr, what is next?", true)
						case 14:
							if order.starts {
								r.setSession("sess-2")
								r.l.SessionStarted("sess-2", 2)
							}
						case 15:
							release()
						}
						if second == 15+order.function {
							synctest.Wait()
							r.tools.release("c1", result)
							synctest.Wait()
							if c.isClosed() {
								t.Fatal("the conversation of the held call closed before its answer")
							}
							c.say(t, "All is well.")
						}
						passSeconds(r, 1)
						if !asked && r.exchangeWith("what is next?") != nil {
							asked = true
							r.tools.release("c2", result)
							r.talkNow().call(t, "c2", time.Time{})
						}
					}
					runs := r.tools.runsNow()
					slices.SortFunc(runs, func(a, b tools.Call) int { return strings.Compare(a.ID, b.ID) })
					if len(runs) != 2 || runs[0].ID != "c1" || runs[1].ID != "c2" || runs[1].SessionID != order.session || runs[1].Heard != order.heard {
						t.Errorf("the functions %+v ran, want c1, and c2 in %s with %q", runs, order.session, order.heard)
					}
				})
			})
		}
	}
}

// TestAWakeWaitsForTheDeleteAlone fails if a wake that waits for a delete to end
// (waitingWake) waits by a timer of its own, or longer than it must: it has its exchange
// as the delete ends, or, when the delete fails and the wake came late, once the voice
// has done nothing for ExchangeQuietWait after the held function, and a second for the
// check.
// Nothing else lets it go, however long the delete takes.
func TestAWakeWaitsForTheDeleteAlone(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		for _, held := range []int{2, 14, 40, 90} {
			for _, wake := range []int{1, 13} {
				for _, deleted := range []bool{true, false} {
					if held < wake {
						continue
					}
					t.Run(fmt.Sprintf("%s/held for %d s/a wake at %d s/the delete succeeds %v", lc.name, held, wake, deleted), func(t *testing.T) {
						synctest.Test(t, func(t *testing.T) {
							r, c, release := heldWake(t, lc.keeps, true, nil)
							first := r.exchangeWith("what is happening?")
							for second := range held {
								if second == wake {
									r.hear("Wispr, what is next?", true)
								}
								passSeconds(r, 1)
								if r.exchangeWith("what is happening?") != first || r.exchangeWith("what is next?") != nil || len(r.voice.opened) > 0 {
									t.Fatalf("at %d s the wake no longer waits, or the exchange of the held call ended", second+1)
								}
							}
							if deleted {
								r.l.SessionsDeleted([]string{"sess-1"})
							}
							release()
							synctest.Wait()
							own := deleted || wake > 10
							if own && !deleted {
								passSeconds(r, 9)
								if r.exchangeWith("what is next?") != nil || r.exchangeWith("what is happening?") != first {
									t.Error("the wake no longer waits, though the voice can still answer the first question")
								}
								passSeconds(r, 2)
							}
							if ex := r.exchangeWith("what is next?"); ex == nil || (ex != first) != own {
								t.Errorf("once the delete ended, the question is in an exchange: %v, its own: %v, want its own: %v", ex != nil, ex != first, own)
							}
							if runs := r.tools.runsNow(); (len(runs) == 1) == deleted {
								t.Errorf("the functions %+v ran", runs)
							}
							if !own && c.muted() {
								t.Error("the voice that has the question does not hear the room")
							}
						})
					})
				}
			}
		}
	}
}

// TestTheVoiceClosesAsAWakeWaits fails if an event that closes the voice, or deletes the
// wake's own words, as a wake waits for a delete to end (waitingWake) loses words that
// the record keeps, keeps deleted ones, or leaves the wake waiting. A pause, the mute
// button, a voice turned off and a shutdown close everything: the words go to their own
// recording, or, as none runs, to that of the held call. The end of the old exchange
// alone gives the question its own. So does the end of the old recording, but only once
// the voice has said what it would have said before it.
func TestTheVoiceClosesAsAWakeWaits(t *testing.T) {
	runParallel(t)
	const first, next = "Wispr, what is happening?", "Wispr, what is next? And for tomorrow?"
	apart := map[string][]string{"sess-1": {first}, "sess-2": {next}}
	together := map[string][]string{"sess-1": {first + " " + next}}
	alone := map[string][]string{"sess-1": {first}}
	for _, lc := range lifecycles {
		for _, tc := range []struct {
			name   string
			runs   bool // a recording runs at the wake
			event  func(r *loopRig, c *fakeTalk)
			opens  bool // the question has its own exchange then
			stays  bool // the exchange of the held call goes on
			record map[string][]string
		}{
			{"a pause", true, func(r *loopRig, _ *fakeTalk) { r.l.GateClosed(1) }, false, false, apart},
			{"a pause, no recording", false, func(r *loopRig, _ *fakeTalk) { r.l.GateClosed(1) }, false, false, together},
			{"a pause, a recording since", false, func(r *loopRig, _ *fakeTalk) { r.setSession("sess-2"); r.l.GateClosed(1) }, false, false, apart},
			{"the mute button", true, func(r *loopRig, _ *fakeTalk) { r.l.Stop("button") }, false, false, apart},
			{"voice turned off", true, func(r *loopRig, _ *fakeTalk) {
				r.mu.Lock()
				r.enabled = false
				r.mu.Unlock()
				r.l.EnabledChanged()
			}, false, false, apart},
			{"the old recording's end is told", true, func(r *loopRig, _ *fakeTalk) { r.l.SessionEnded("sess-1") }, false, true, apart},
			{"the voice's session ends", true, func(_ *loopRig, c *fakeTalk) { c.endEvents() }, true, false, apart},
			{"the wake's recording ends", true, func(r *loopRig, _ *fakeTalk) { r.setSession(""); r.l.SessionEnded("sess-2") }, false, true, together},
			{"the wake's recording is deleted", true, func(r *loopRig, _ *fakeTalk) { r.l.SessionsDeleted([]string{"sess-2"}) }, false, true, alone},
			{"the words of the wake's recording are deleted", true, func(r *loopRig, _ *fakeTalk) { r.l.SegmentsDeleted("sess-2") }, false, true, alone},
		} {
			t.Run(lc.name+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r, c, release := heldWake(t, lc.keeps, tc.runs, nil)
					passSeconds(r, 3)
					r.hear("Wispr, what is next?", true)
					passSeconds(r, 1)
					r.hear("And for", false)
					r.hear("And for tomor", false)
					r.hear("And for tomorrow?", true)
					passSeconds(r, 1)
					r.l.mu.Lock()
					if kept := len(r.l.wake.heard); kept != 2 {
						t.Errorf("the wake keeps %d results, want itself and the final one, which replaces its interim ones", kept)
					}
					r.l.mu.Unlock()
					if len(r.voice.opened) > 0 || r.exchangeWith("what is next?") != nil {
						t.Fatal("control: the wake did not wait")
					}
					tc.event(r, c)
					synctest.Wait()
					if opened := len(r.voice.opened) > 0; opened != tc.opens || r.exchangeOpen() != (tc.opens || tc.stays) {
						t.Errorf("after it a new conversation is open: %v, and an exchange: %v, want %v and %v", opened, r.exchangeOpen(), tc.opens, tc.opens || tc.stays)
					}
					if tc.opens && r.exchangeWith("what is next? And for tomorrow?") == nil {
						t.Error("the question is in no exchange")
					}
					release()
					synctest.Wait()
					if ran := len(r.tools.runsNow()); (ran == 1) != tc.stays {
						t.Errorf("%d functions ran once the delete failed, want the held call's: %v", ran, tc.stays)
					}
					passSeconds(r, 30)
					if heard := roomWords(t, r); !maps.EqualFunc(heard, tc.record, slices.Equal) {
						t.Errorf("the record heard %q, want %q", heard, tc.record)
					}
					r.hear("Wispr, and now?", true) // the next wake is as any other
					synctest.Wait()
					if want := tc.name != "voice turned off" && !strings.Contains(tc.name, "pause"); (r.exchangeWith("and now?") != nil) != want {
						t.Errorf("the next wake opened an exchange: %v, want %v", !want, want)
					}
				})
			})
		}
	}
}

// TestAHoldPutsOffTheEndOfItsExchange fails if the exchange of a held call (HoldCalls)
// ends, by what would end it, before its voice had the time for an answer that it would
// have had without the hold: its recording's end, which the loop is told as the delete
// goes on, or the limit of a minute's work. The call then runs, as the delete fails, and
// its answer is heard. The exchange does not stay open longer than it must. Control: as
// no delete holds the call and its function goes on, both end the exchange.
func TestAHoldPutsOffTheEndOfItsExchange(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		for _, end := range []struct {
			name string
			told bool // the loop is told of the recording's end
		}{{"its recording's end", true}, {"a minute of work", false}} {
			for _, held := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%s/held %v", lc.name, end.name, held), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						r := bubbleRig(t, lc.keeps, func(_ *LoopConfig, r *loopRig) { r.tools.hold = !held })
						c := r.wake("what is happening?")
						c.barrier(t)
						release := func() {}
						if held {
							release = r.l.HoldCalls([]string{"sess-1"})
						}
						c.call(t, "c1", time.Time{})
						passSeconds(r, 9)
						if end.told {
							r.setSession("")
							r.l.SessionEnded("sess-1")
							passSeconds(r, 1)
						} else {
							passSeconds(r, 90)
						}
						if open := r.exchangeOpen(); open != held {
							t.Fatalf("after it the exchange is open: %v, want %v", open, held)
						}
						if !held {
							return
						}
						if c.muted() != end.told {
							t.Errorf("the voice is muted %v, want %v: after its recording's end it hears the room no more", c.muted(), end.told)
						}
						release()
						passSeconds(r, 1)
						if runs := r.tools.runsNow(); len(runs) != 1 || !r.exchangeOpen() {
							t.Fatalf("the functions %+v ran and the exchange is open: %v, want one and true", runs, r.exchangeOpen())
						}
						c.say(t, "All is well.")
						passSeconds(r, 9)
						if !r.exchangeOpen() {
							t.Error("the exchange ended within 10 s of the answer")
						}
						passSeconds(r, 2)
						if r.exchangeOpen() {
							t.Error("the exchange is open 11 s after the answer")
						}
						drainRecord(t, r)
						calls, said := r.rec.rows("call"), r.rec.rows("said")
						if len(calls) != 1 || calls[0].Status != string(tools.StatusOK) || len(said) != 1 || said[0].Text != "All is well." {
							t.Errorf("the record holds the calls %+v and the answers %+v, want both", calls, said)
						}
					})
				})
			}
		}
	}
}

// answerNow is the voice c saying text, all of it at once.
func answerNow(c *fakeTalk, text string) {
	speech := c.nextSpeech()
	c.send(TalkEvent{Kind: SpeechStarted, Speech: speech})
	c.send(TalkEvent{Kind: Said, Text: text, Speech: speech})
	c.send(TalkEvent{Kind: SpeechEnded, Speech: speech})
}

// TestABorrowedRecordingIsGivenBack fails if a question that was said as no recording ran,
// and so has that of the exchange before it (borrowLocked), goes with that recording as a
// second delete deletes it, or stays with it once the next recording starts. Its words
// and its next call then belong to the next recording. With none, the call is refused.
func TestABorrowedRecordingIsGivenBack(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		for _, tc := range []struct {
			name            string
			deleted, starts bool
		}{
			{"it is deleted, and the next one starts", true, true},
			{"the next one starts", false, true},
			{"it is deleted, and none starts", true, false},
		} {
			t.Run(lc.name+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r, _, release := heldWake(t, lc.keeps, false, nil)
					passSeconds(r, 11)
					r.hear("Wispr, what is next?", true)
					passSeconds(r, 1)
					release() // the first delete failed
					passSeconds(r, 11)
					c := r.talkNow()
					if r.exchangeWith("what is happening?") != nil || r.exchangeWith("what is next?") == nil {
						t.Fatal("control: the question has no exchange of its own")
					}
					c.call(t, "c2", time.Time{})
					synctest.Wait()
					if runs := r.tools.runsNow(); len(runs) != 2 || runs[1].SessionID != "sess-1" {
						t.Fatalf("control: the functions %+v ran, want the second one for sess-1", runs)
					}
					end := func() {}
					if tc.deleted {
						end = r.l.HoldCalls([]string{"sess-1"})
					}
					r.hear("And for tomorrow?", true)
					if !tc.deleted {
						r.setSession("sess-2")
						r.l.SessionStarted("sess-2", 2)
					}
					c.call(t, "c3", time.Time{})
					passSeconds(r, 1)
					if tc.deleted {
						r.l.SessionsDeleted([]string{"sess-1"})
						end()
						passSeconds(r, 1)
						if runs := r.tools.runsNow(); len(runs) != 2 || len(c.answersNow()) != 1 {
							t.Errorf("the functions %+v ran and the voice has the answers %+v, want the last call to wait for the next recording", runs, c.answersNow())
						}
						if tc.starts {
							r.setSession("sess-2")
							r.l.SessionStarted("sess-2", 2)
						}
					}
					synctest.Wait()
					runs, heard := r.tools.runsNow(), "Wispr, what is next? And for tomorrow?"
					if (len(runs) == 3) != tc.starts || tc.starts && (runs[2].SessionID != "sess-2" || runs[2].Heard != heard) {
						t.Errorf("the functions %+v ran, want one for sess-2 with %q: %v", runs, heard, tc.starts)
					}
					passSeconds(r, 70)
					if words := roomWords(t, r)["sess-2"]; tc.starts != slices.Equal(words, []string{heard}) {
						t.Errorf("the record of sess-2 has %q, want %q: %v", words, heard, tc.starts)
					}
				})
			})
		}
	}
}

// TestTheWordsOfABorrowingExchangeStayAsThatRecordingIsDeleted fails if what the room said to
// an exchange that had the recording before it (borrowLocked) is lost as that recording is
// deleted after the next one started: the next one's transcript has the words. Its question
// was answered before that, and the exchange heard more since.
func TestTheWordsOfABorrowingExchangeStayAsThatRecordingIsDeleted(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, _, release := heldWake(t, lc.keeps, false, nil)
				passSeconds(r, 11)
				r.hear("Wispr, what is next?", true)
				passSeconds(r, 1)
				release() // that delete failed
				passSeconds(r, 11)
				if r.exchangeWith("what is happening?") != nil || r.exchangeWith("what is next?") == nil {
					t.Fatal("control: the question has no exchange of its own")
				}
				r.talkNow().call(t, "c2", time.Time{})
				synctest.Wait()
				if runs := r.tools.runsNow(); len(runs) != 2 || runs[1].SessionID != "sess-1" {
					t.Fatalf("control: the functions %+v ran, want the second one for sess-1", runs)
				}
				r.hear("The delivery code is cobalt.", true)
				passSeconds(r, 3)
				r.startSession("sess-2")
				synctest.Wait()
				r.l.SessionsDeleted([]string{"sess-1"})
				passSeconds(r, 2)
				r.hear("Wispr, and for tomorrow?", true)
				passSeconds(r, 1)
				r.talkNow().call(t, "c3", time.Time{})
				synctest.Wait()
				if runs := r.tools.runsNow(); len(runs) != 3 || runs[2].SessionID != "sess-2" {
					t.Errorf("the functions %+v ran, want the last one for sess-2", runs)
				}
				passSeconds(r, 30)
				if words := strings.Join(roomWords(t, r)["sess-2"], " "); words != "Wispr, what is next? The delivery code is cobalt. Wispr, and for tomorrow?" {
					t.Errorf("the record of sess-2 has %q, want all that was said since its exchange opened", words)
				}
			})
		})
	}
}

// TestALongHeldCallKeepsItsAnswer fails if the end of a recording, told as a delete made
// the voice late, waits only for the answer of the call that was held last: the first one
// was held longer, and its function is slow.
func TestALongHeldCallKeepsItsAnswer(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				result := tools.Result{Output: `{"ok":true}`, Status: tools.StatusOK}
				r := bubbleRig(t, lc.keeps, func(_ *LoopConfig, r *loopRig) { r.tools.hold = true })
				c := r.wake("what is happening?")
				c.barrier(t)
				release := r.l.HoldCalls([]string{"sess-1"})
				c.call(t, "c1", time.Time{})
				passSeconds(r, 9)
				r.hear("And for tomorrow?", true)
				c.call(t, "c2", time.Time{})
				passSeconds(r, 3)
				release()
				synctest.Wait()
				r.tools.release("c2", result)
				synctest.Wait()
				answerNow(c, "Tomorrow is free.")
				passSeconds(r, 1)
				r.setSession("")
				r.l.SessionEnded("sess-1") // at 13 s: without the hold, c1 had its answer before it
				passSeconds(r, 7)
				r.tools.release("c1", result)
				synctest.Wait()
				answerNow(c, "All is well.")
				passSeconds(r, 30)
				if r.exchangeOpen() {
					t.Error("the exchange is still open long after the answer")
				}
				drainRecord(t, r)
				var said []string
				for _, row := range r.rec.rows("said") {
					said = append(said, row.Text)
				}
				if !slices.Equal(said, []string{"Tomorrow is free.", "All is well."}) {
					t.Errorf("the record has the answers %q, want both", said)
				}
			})
		})
	}
}

// TestALateAnswerPutsNoQuestionInTheRecordingBefore fails if what the late voice says makes
// a question of the next recording look in time for the one before, where it would be too
// late without the hold: words that the voice says unasked soon after its answer, or an
// answer that one hold made late and that it says in the time of the next hold.
func TestALateAnswerPutsNoQuestionInTheRecordingBefore(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		for name, tc := range map[string]struct {
			events func(r *loopRig, c *fakeTalk, hold func() func())
			first  string // what the room said in the recording before
		}{
			"it speaks unasked": {func(r *loopRig, c *fakeTalk, hold func() func()) {
				release := hold()
				passSeconds(r, 13)
				release()
				passSeconds(r, 1)
				answerNow(c, "All is well.")
				passSeconds(r, 2)
				speech := c.nextSpeech()
				c.send(TalkEvent{Kind: SpeechStarted, Speech: speech})
				c.send(TalkEvent{Kind: Said, Text: "One more thing.", Speech: speech})
				synctest.Wait()
				r.hear("Wispr, what is next?", true)
				passSeconds(r, 2)
				c.send(TalkEvent{Kind: SpeechEnded, Speech: speech})
			}, "Wispr, what is happening?"},
			"it answers in the next hold": {func(r *loopRig, c *fakeTalk, hold func() func()) {
				release := hold()
				passSeconds(r, 10)
				r.hear("And for tomorrow?", true)
				passSeconds(r, 7)
				release()
				release = hold()
				c.call(t, "c2", time.Time{})
				passSeconds(r, 2)
				answerNow(c, "All is well.")
				passSeconds(r, 1)
				release()
				passSeconds(r, 1)
				answerNow(c, "Tomorrow is free.")
				passSeconds(r, 3)
				r.hear("We talk on.", true)
				passSeconds(r, 2)
				r.hear("Wispr, what is next?", true)
			}, "Wispr, what is happening? And for tomorrow? We talk on."},
		} {
			t.Run(lc.name+"/"+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r := bubbleRig(t, lc.keeps, nil)
					c := r.wake("what is happening?")
					c.barrier(t)
					called := false
					tc.events(r, c, func() func() {
						release := r.l.HoldCalls([]string{"sess-1"})
						if !called {
							called = true
							passSeconds(r, 3)
							c.call(t, "c1", time.Time{})
							r.setSession("")
							r.setSession("sess-2")
						}
						return release
					})
					passSeconds(r, 40)
					want := map[string][]string{"sess-1": {tc.first}, "sess-2": {"Wispr, what is next?"}}
					if got := roomWords(t, r); !maps.EqualFunc(got, want, slices.Equal) {
						t.Errorf("the record heard %q, want %q", got, want)
					}
				})
			})
		}
	}
}

// TestTheTimeLimitsOfTheVoiceDoNotCountTheHold fails if a limit of the voice counts the time
// of a hold or of a wait, or does not hold any more after it. A function that never returns
// keeps a wake that came after its minute waiting for that minute, which counts from the
// failed delete, and no longer. A question that
// waited has a minute from when the voice got it. A call that a delete held for longer than
// loopExchangeCap still runs once that delete failed.
func TestTheTimeLimitsOfTheVoiceDoNotCountTheHold(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name+"/a function that never returns", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, _, release := heldWake(t, lc.keeps, true, func(_ *LoopConfig, r *loopRig) { r.tools.hold = true })
				passSeconds(r, 75)
				r.hear("Wispr, what is next?", true)
				passSeconds(r, 5)
				release()
				passSeconds(r, 55)
				if r.exchangeWith("what is next?") != nil {
					t.Error("the question did not wait for the function that was held")
				}
				passSeconds(r, 8)
				if r.exchangeWith("what is next?") == nil || r.exchangeWith("what is happening?") != nil {
					t.Error("after a minute of the function the question has no exchange of its own")
				}
			})
		})
		t.Run(lc.name+"/a question that waited", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, _, release := heldWake(t, lc.keeps, false, nil)
				passSeconds(r, 3)
				r.hear("Wispr, what is next?", true)
				passSeconds(r, 90)
				r.l.SessionsDeleted([]string{"sess-1"})
				release()
				r.waitOpen().call(t, "c2", time.Time{}) // it waits for a recording, and none starts
				passSeconds(r, 57)
				if r.exchangeWith("what is next?") == nil {
					t.Error("the exchange of the question ended within a minute")
				}
				passSeconds(r, 5)
				if r.exchangeOpen() {
					t.Error("the exchange of the question is open for longer than a minute of work")
				}
			})
		})
		t.Run(lc.name+"/a call that is held for long", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, c, release := heldWake(t, lc.keeps, false, nil)
				passSeconds(r, 1)
				r.l.SessionEnded("sess-1")
				passSeconds(r, 2)
				r.hear("Wispr, what is next?", true)
				passSeconds(r, 130)
				release()
				synctest.Wait()
				if runs := r.tools.runsNow(); len(runs) != 1 || runs[0].ID != "c1" || c.isClosed() {
					t.Errorf("the functions %+v ran, and the voice is closed: %v, want the held one and false", runs, c.isClosed())
				}
			})
		})
	}
}

// TestAQuestionWhosePlaceIsNotKnownGoesToItsOwnRecording fails if a question that was said
// while the next recording ran is filed in the one before, as the voice answered a word
// that would have been too late there without the hold: its answer makes the word look in
// time. A delete of the recording before would take the question with it.
func TestAQuestionWhosePlaceIsNotKnownGoesToItsOwnRecording(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := bubbleRig(t, lc.keeps, nil)
				c := r.wake("what is happening?")
				c.barrier(t)
				release := r.l.HoldCalls([]string{"sess-1"})
				passSeconds(r, 6)
				c.call(t, "c1", time.Time{})
				r.setSession("")
				passSeconds(r, 1)
				r.hear("Wispr, what is next?", true)
				passSeconds(r, 2)
				r.setSession("sess-2")
				passSeconds(r, 12)
				release() // at 21 s
				synctest.Wait()
				answerNow(c, "All is well.")
				passSeconds(r, 1)
				r.hear("And for tomorrow?", true) // the quiet after the next answer is over at 21 s without the hold
				passSeconds(r, 4)
				answerNow(c, "Your review is next.")
				passSeconds(r, 2)
				answerNow(c, "Tomorrow is free.")
				passSeconds(r, 1)
				r.hear("Wispr, and last?", true)
				passSeconds(r, 40)
				want := map[string][]string{"sess-1": {"Wispr, what is happening? Wispr, what is next? And for tomorrow?"}, "sess-2": {"Wispr, and last?"}}
				if got := roomWords(t, r); !maps.EqualFunc(got, want, slices.Equal) {
					t.Errorf("the record heard %q, want %q", got, want)
				}
			})
		})
	}
}

// TestAQuestionWhosePlaceIsNotKnownLeavesTheLateAnswer fails if such a question opens its
// own exchange before the voice has said an answer that the hold delayed: without the hold
// the question can be one more in that exchange, which then goes on until the answer.
func TestAQuestionWhosePlaceIsNotKnownLeavesTheLateAnswer(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := bubbleRig(t, lc.keeps, func(_ *LoopConfig, r *loopRig) { r.tools.hold = true })
				c := r.wake("what is happening?")
				c.barrier(t)
				release := r.l.HoldCalls([]string{"sess-1"})
				passSeconds(r, 6)
				c.call(t, "c1", time.Time{})
				passSeconds(r, 6)
				r.setSession("sess-2")
				passSeconds(r, 5)
				r.hear("And so on.", true)
				passSeconds(r, 1)
				r.hear("Wispr, what is next?", true)
				passSeconds(r, 3)
				release() // at 21 s, and the function takes 15 s
				passSeconds(r, 15)
				r.tools.release("c1", tools.Result{Output: `{"ok":true}`, Status: tools.StatusOK})
				synctest.Wait()
				answerNow(c, "All is well.")
				passSeconds(r, 40)
				want := map[string][]string{"sess-1": {"Wispr, what is happening? And so on."}, "sess-2": {"Wispr, what is next?"}}
				if got := roomWords(t, r); !maps.EqualFunc(got, want, slices.Equal) {
					t.Errorf("the record heard %q, want %q", got, want)
				}
				if said := r.rec.rows("said"); len(said) != 1 || said[0].Text != "All is well." {
					t.Errorf("the record has the answers %+v, want the late one", said)
				}
			})
		})
	}
}

// TestTwoDeletesAtOnceMakeOneHold fails if the end of the first of two deletes of one
// recording ends the hold of its calls for the time that the quiet counts from. Without the
// deletes the voice calls its second function 8 s after the question and says the answer
// 1 s later, so the exchange is open for a wake at 17 s. Here the second delete holds both
// calls until 10 s: the answer is late by 2 s, not by the 7 s that the holds lasted.
func TestTwoDeletesAtOnceMakeOneHold(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, c, first := heldWake(t, lc.keeps, false, nil)
				second := r.l.HoldCalls([]string{"sess-1"})
				passSeconds(r, 5)
				first()
				passSeconds(r, 3)
				c.call(t, "c2", time.Time{})
				passSeconds(r, 2)
				if runs := r.tools.runsNow(); len(runs) > 0 {
					t.Errorf("the functions %+v ran during the second delete", runs)
				}
				second()
				passSeconds(r, 1)
				answerNow(c, "All is well.")
				passSeconds(r, 6)
				r.hear("Wispr, what is next?", true)
				passSeconds(r, 15)
				want := map[string][]string{"sess-1": {"Wispr, what is happening? Wispr, what is next?"}}
				if got := roomWords(t, r); !maps.EqualFunc(got, want, slices.Equal) {
					t.Errorf("the record heard %q, want %q", got, want)
				}
				if runs := r.tools.runsNow(); len(runs) != 2 {
					t.Errorf("the functions %+v ran, want both", runs)
				}
			})
		})
	}
}

// TestAWakeDoesNotWaitOnceTheRecordingIsDeleted fails if a wake waits for the end of a
// second delete of a recording that the first one deleted: no function of that one can run
// any more.
func TestAWakeDoesNotWaitOnceTheRecordingIsDeleted(t *testing.T) {
	runParallel(t)
	synctest.Test(t, func(t *testing.T) {
		r, _, release := heldWake(t, true, true, nil) // the other voice closes as the recording is deleted
		second := r.l.HoldCalls([]string{"sess-1"})
		passSeconds(r, 2)
		r.l.SessionsDeleted([]string{"sess-1"})
		release()
		synctest.Wait()
		if !r.exchangeOpen() {
			t.Fatal("control: the exchange of the deleted recording is not open")
		}
		r.hear("Wispr, what is next?", true)
		synctest.Wait()
		if r.exchangeWith("what is next?") == nil {
			t.Error("the question waits, want it in its own exchange at once")
		}
		r.talkNow().call(t, "c2", time.Time{})
		synctest.Wait()
		if runs := r.tools.runsNow(); len(runs) != 1 || runs[0].SessionID != "sess-2" {
			t.Errorf("the functions %+v ran, want one for sess-2", runs)
		}
		second()
	})
}

// TestAWakeKeepsItsWordsIfThoseBeforeItAreDeleted fails if a wake of the next recording,
// which waits for a delete, joins an exchange whose own words were deleted in the
// meantime. The record takes nothing more of that exchange, so the question would be in no
// record. The held function still runs, and its answer is said. A wake with no recording
// of its own has nothing to lose there: it joins, and is answered at once.
func TestAWakeKeepsItsWordsIfThoseBeforeItAreDeleted(t *testing.T) {
	runParallel(t)
	for _, first := range []bool{true, false} {
		for _, runs := range []bool{true, false} {
			t.Run(fmt.Sprintf("before the wake %v/the next recording runs %v", first, runs), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r, c, release := heldWake(t, true, runs, nil) // the other voice closes at once
					if first {
						r.l.SegmentsDeleted("sess-1")
					}
					r.hear("Wispr, what is next?", true)
					passSeconds(r, 1)
					if !first {
						r.l.SegmentsDeleted("sess-1")
					}
					release()
					synctest.Wait()
					if runs := r.tools.runsNow(); len(runs) != 1 || c.isClosed() {
						t.Fatalf("the functions %+v ran, and the voice is closed %v; want the held one, and its voice open for the answer", runs, c.isClosed())
					}
					answerNow(c, "All is well.")
					wantIn, wantHeard := "sess-1", []string(nil)
					next := c
					if runs {
						passSeconds(r, 15)
						wantIn, wantHeard = "sess-2", []string{"sess-2: Wispr, what is next?"}
						if next = r.talkNow(); next == nil || next == c {
							t.Fatal("15 s after the answer, the question has no voice of its own")
						}
					}
					if r.exchangeWith("what is next?") == nil {
						t.Fatal("the question is in no exchange")
					}
					next.call(t, "c2", time.Time{})
					synctest.Wait()
					if got := r.tools.runsNow(); len(got) != 2 || got[1].SessionID != wantIn || got[1].Heard != "Wispr, what is next?" {
						t.Errorf("the functions %+v ran, want the second for %s with its question only", got, wantIn)
					}
					passSeconds(r, 90)
					drainRecord(t, r)
					var heard []string
					for _, row := range r.rec.rows("heard") {
						heard = append(heard, row.SessionID+": "+row.Text)
					}
					if !slices.Equal(heard, wantHeard) {
						t.Errorf("the record heard %q, want %q", heard, wantHeard)
					}
				})
			})
		}
	}
}

// TestAWakeNeverJoinsADeletedExchange fails if a wake of the next recording goes to the
// exchange of a deleted one that is still open, where its call is refused, or if it waits for
// the rest of the delete: the store says that it succeeded at the commit, and erases after
// that. Its call runs once, with the words of its own recording only. A voice with a session
// for each exchange closes at the commit, so no exchange is open then.
func TestAWakeNeverJoinsADeletedExchange(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		for _, held := range []bool{true, false} {
			for _, erases := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/a call is held %v/the delete still erases %v", lc.name, held, erases), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						r := bubbleRig(t, lc.keeps, nil)
						c := r.wake("what is happening?")
						c.barrier(t)
						release := r.l.HoldCalls([]string{"sess-1"})
						if held {
							c.call(t, "c1", time.Time{})
						} else {
							c.send(TalkEvent{Kind: Said, Text: "All is well.", Speech: c.nextSpeech()})
						}
						r.setSession("")
						passSeconds(r, 1)
						r.l.SessionsDeleted([]string{"sess-1"})
						if !erases {
							release()
						}
						r.setSession("sess-2")
						passSeconds(r, 1)
						if r.exchangeOpen() != lc.keeps {
							t.Fatalf("control: the exchange of the deleted recording is open %v, want %v", !lc.keeps, lc.keeps)
						}
						r.hear("Wispr, what is next?", true)
						passSeconds(r, 1)
						if r.exchangeWith("what is next?") == nil {
							t.Fatal("the question has no exchange a second later, want its own")
						}
						r.talkNow().call(t, "c2", time.Time{})
						passSeconds(r, 1)
						if runs := r.tools.runsNow(); len(runs) != 1 || runs[0].SessionID != "sess-2" || runs[0].Heard != "Wispr, what is next?" {
							t.Errorf("the functions %+v ran, want one for sess-2 with its question only", runs)
						}
						release()
					})
				})
			}
		}
	}
}

// TestTwoWakesInTwoRecordingsAreTwo fails if a wake in the next recording counts as the
// final result of the one that waits, as its time says: that one was final already. It
// would go with the recording of the first.
func TestTwoWakesInTwoRecordingsAreTwo(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, _, release := heldWake(t, lc.keeps, true, nil)
				passSeconds(r, 11)
				r.hear("Wispr, what is next?", true)
				r.setSession("")
				r.setSession("sess-3")
				r.hear("Wispr, and now?", true)
				r.l.SessionsDeleted([]string{"sess-2"})
				release()
				passSeconds(r, 40)
				want := map[string][]string{"sess-1": {"Wispr, what is happening?"}, "sess-3": {"Wispr, and now?"}}
				if words := roomWords(t, r); !maps.EqualFunc(words, want, slices.Equal) {
					t.Errorf("the record has the words %q, want %q", words, want)
				}
			})
		})
	}
}

// TestOneVoiceHearsAWaitingWake fails if the room audio of a wake that waits for a
// delete to end (waitingWake) does not reach the voice that gets its question, all of it
// from the wake on, or reaches the other voice too: both could answer. The wait is longer
// than the tap and the voice's queue hold (tapQueue). The last read of the microphone
// before the wake is the question's too: no voice has it yet, as the tap gives it over the
// next 250 ms.
func TestOneVoiceHearsAWaitingWake(t *testing.T) {
	runParallel(t)
	const before, question, after = 1000, 2000, 3000
	const all = 25*TapRate + TapRate/4 // the samples of the question
	for _, lc := range lifecycles {
		for _, deleted := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/the delete succeeds %v", lc.name, deleted), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r, c, release := heldWake(t, lc.keeps, true, nil)
					play := r.play(t)
					play(before, 3)
					if _, err := r.tap.Write(pcmBytes(TapRate/4, question)); err != nil {
						t.Fatal(err)
					}
					r.hear("Wispr, what is next?", true)
					play(question, 25)
					if !c.muted() || !slices.Contains(r.notesNow(), EventWakeHeard+":sess-2") {
						t.Errorf("as the wake waits, the voice of the held call is muted %v, and the page was told %v; want it muted, and the wake told", c.muted(), r.notesNow())
					}
					if deleted {
						r.l.SessionsDeleted([]string{"sess-1"})
					}
					release()
					synctest.Wait()
					if r.exchangeWith("what is next?") == nil || deleted == (r.exchangeWith("what is happening?") != nil) {
						t.Fatalf("control: the question is in no exchange, or in that of the held call: %v", deleted)
					}
					play(after, 2)
					next, other := c, (*fakeTalk)(nil)
					if deleted {
						next, other = r.waitOpen(), c
					}
					if n := heardLevels(next); n[1] != all || n[2] < TapRate {
						t.Errorf("the voice that has the question heard %d samples of it and %d of what follows, want %d and at least %d", n[1], n[2], all, TapRate)
					}
					if other != nil {
						if n := heardLevels(other); n[0] == 0 || n[1]+n[2] > 0 {
							t.Errorf("the voice of the held call heard %v samples of before the wake, of the question and of what follows, want some and no others", n)
						}
					}
				})
			})
		}
	}
}

// TestALongWaitKeepsTheSoundOfTheQuestion fails if the voice that gets a question does not
// hear all that the room said as it waited, for a wait just under waitingSound. In a longer
// one it fails if the sound that is kept grows further, or is not the start, where the
// question is, or if the journal does not say once that the rest is dropped.
func TestALongWaitKeepsTheSoundOfTheQuestion(t *testing.T) {
	runParallel(t)
	const question, later, after = 1000, 2000, 3000
	full := int(waitingSound.Seconds())
	for _, tc := range []struct {
		name            string
		question, later int // seconds of each in the wait
		dropped         int // how many journal lines
	}{
		{"just under the limit", full - 1, 0, 0},
		{"over the limit", full, 15, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, _, release := heldWake(t, false, true, nil)
				play := r.play(t)
				r.hear("Wispr, what is next?", true)
				play(question, tc.question)
				play(later, tc.later)
				r.l.SessionsDeleted([]string{"sess-1"})
				release()
				synctest.Wait()
				c := r.waitOpen()
				play(after, full+10) // the voice hears it after what was kept
				n := heardLevels(c)
				least, most := tc.question*TapRate, tc.question*TapRate
				if tc.dropped > 0 {
					least -= TapRate // what the tap gave again from before the wake counts too
				}
				if n[0] < least || n[0] > most || n[1] > 0 || n[2] < TapRate {
					t.Errorf("the voice heard %d samples of the question, %d of what came past the limit and %d of what came after the wait, want %d to %d, none and at least %d", n[0], n[1], n[2], least, most, TapRate)
				}
				if got := strings.Count(strings.Join(r.logsNow(), "\n"), "has waited"); got != tc.dropped {
					t.Errorf("%d journal lines say that sound is dropped, want %d", got, tc.dropped)
				}
			})
		})
	}
}

// TestAWakeWaitsAtMost13SecondsForALateVoice fails if a wake that waited for a delete that
// failed waits longer than that after the last word of the voice that the delete made late.
// It waits for the quiet that ends any exchange (ExchangeQuietWait), for what a check can
// have seen later without the hold, and for the next two checks (loopCheckEvery each). If
// it waited less than the quiet, the voice could still speak.
func TestAWakeWaitsAtMost13SecondsForALateVoice(t *testing.T) {
	runParallel(t)
	const most, step = ExchangeQuietWait + 3*loopCheckEvery, 100 * time.Millisecond
	for _, lc := range lifecycles {
		for _, after := range []time.Duration{0, step, 5 * step, 9 * step} {
			t.Run(fmt.Sprintf("%s/the answer comes %v after a check", lc.name, after), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r, c, release := heldWake(t, lc.keeps, true, nil)
					passSeconds(r, 15) // without the hold, the exchange can be over at the wake, or not
					r.hear("Wispr, what is next?", true)
					passSeconds(r, 3)
					release()
					synctest.Wait()
					r.clock.Advance(after)
					synctest.Wait()
					answerNow(c, "All is well.")
					synctest.Wait()
					waited := time.Duration(0)
					for r.exchangeWith("what is next?") == nil && waited <= 2*most {
						r.clock.Advance(step)
						synctest.Wait()
						waited += step
					}
					if waited < ExchangeQuietWait || waited > most {
						t.Errorf("the question had a voice %v after the answer, want %v to %v", waited, ExchangeQuietWait, most)
					}
				})
			})
		}
	}
}

// TestAQuestionAfterTheEndOfItsRecordingHearsNoMore fails if the voice of a question hears
// the room after the recording of the question ended, which was while it waited for a
// delete. The voice still gets the question, and can answer it. If a later wake waits too,
// the room's audio goes on: that is its question.
func TestAQuestionAfterTheEndOfItsRecordingHearsNoMore(t *testing.T) {
	runParallel(t)
	for _, later := range []bool{false, true} {
		t.Run(fmt.Sprintf("a later wake waits %v", later), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, c, release := heldWake(t, false, true, nil)
				defer release()
				r.hear("Wispr, what is next?", true)
				passSeconds(r, 1)
				r.setSession("")
				r.l.SessionEnded("sess-2")
				if later {
					r.hear("Wispr, and then?", true)
				}
				passSeconds(r, 1)
				c.endEvents() // no delete holds the question any more: it gets its own exchange
				synctest.Wait()
				if r.exchangeWith("what is next?") == nil || r.exchangeWith("and then?") != nil {
					t.Fatal("control: the question has no exchange of its own")
				}
				r.tap.mu.Lock()
				defer r.tap.mu.Unlock()
				if open := r.tap.out != nil; open != later {
					t.Errorf("the room's audio goes on %v, want %v", open, later)
				}
			})
		})
	}
}

// TestADeleteEndsTheExchangeThatItHeldOpen fails if an exchange whose recording ended as a
// delete held its call stays open once that delete succeeded: no answer can come then, and
// a wake would meet an exchange that is over.
func TestADeleteEndsTheExchangeThatItHeldOpen(t *testing.T) {
	runParallel(t)
	synctest.Test(t, func(t *testing.T) {
		r, _, release := heldWake(t, true, false, nil)
		defer release()
		passSeconds(r, 3)
		r.l.SessionEnded("sess-1")
		passSeconds(r, 1)
		if !r.exchangeOpen() {
			t.Fatal("control: the exchange of the held call ended with its recording")
		}
		r.l.SessionsDeleted([]string{"sess-1"})
		synctest.Wait()
		if r.exchangeOpen() {
			t.Error("the exchange is still open after the delete succeeded")
		}
	})
}

// TestAWakeCutsTheAnswerSoundOnceItsExchangeOpens fails if the sound of a late answer plays
// on over the question of a wake that waited for a delete: each other wake cuts it as its
// exchange opens.
func TestAWakeCutsTheAnswerSoundOnceItsExchangeOpens(t *testing.T) {
	runParallel(t)
	synctest.Test(t, func(t *testing.T) {
		r, _, release := heldWake(t, false, true, nil)
		defer release()
		r.hear("Wispr, what is next?", true)
		synctest.Wait()
		cut := false
		r.l.mu.Lock()
		r.l.sounds[&loopSound{cancel: func() { cut = true }, sessionID: "sess-2", answer: true}] = struct{}{}
		r.l.mu.Unlock()
		r.l.SessionsDeleted([]string{"sess-1"})
		synctest.Wait()
		r.l.mu.Lock()
		defer r.l.mu.Unlock()
		if !cut {
			t.Error("the answer sound plays on as the question's exchange opens")
		}
	})
}

// TestTwoWakesWaitEachForItsOwnPlace fails if two wakes that wait for one delete to end
// (waitingWake) go to one exchange although only the first belongs in it, lose words, or
// share the room's audio wrongly: what was said before the second wake is the first's, the
// rest is the second's, and no voice hears a part twice. The first came while the exchange
// of the held call would have been open without the hold, the second once it would have
// been over.
func TestTwoWakesWaitEachForItsOwnPlace(t *testing.T) {
	runParallel(t)
	const first, next, last = "Wispr, what is happening?", "Wispr, what is next?", "Wispr, and last?"
	const nextWords, lastWords = 4 * TapRate / 5, 3 * TapRate / 5 // what the tap gives again of each
	const before, between, some = 2 * TapRate, 15*TapRate + TapRate/4, 1
	type samples [3]int // of before the two wakes, between them, and after: some or none
	fails := func(_ *loopRig, release func()) { release() }
	for _, lc := range lifecycles {
		for _, tc := range []struct {
			name           string
			nextIn, lastIn string // the recording that runs at each wake, "" for none
			told           bool   // the end of the held call's recording is told between them
			event          func(r *loopRig, release func())
			record         map[string][]string
			voices         []samples // what each voice heard, that of the held call first
		}{
			{"the delete fails", "", "sess-3", false, fails,
				map[string][]string{"sess-1": {first + " " + next}, "sess-3": {last}},
				[]samples{{before, between - lastWords}, {0, lastWords, some}}},
			{"the delete fails, the old recording's end is told", "", "", true, fails,
				map[string][]string{"sess-1": {first}, "sess-3": {next + " " + last}}, // it starts for both
				[]samples{{before}, {nextWords, between, some}}},
			{"the delete succeeds", "", "sess-3", false, func(r *loopRig, release func()) { r.l.SessionsDeleted([]string{"sess-1"}); release() },
				map[string][]string{"sess-3": {next + " " + last}},
				[]samples{{before}, {nextWords, between, some}}},
			{"a pause", "sess-2", "sess-3", false, func(r *loopRig, release func()) { r.l.GateClosed(1); release() },
				map[string][]string{"sess-1": {first}, "sess-2": {next}, "sess-3": {last}},
				[]samples{{before}}},
			{"a pause, and no recording ran at the last wake", "sess-2", "", false, func(r *loopRig, release func()) { r.l.GateClosed(1); release() },
				map[string][]string{"sess-1": {first}, "sess-2": {next + " " + last}},
				[]samples{{before}}},
			{"the first one's recording is deleted", "sess-2", "sess-3", false, func(r *loopRig, release func()) { r.l.SessionsDeleted([]string{"sess-2"}); release() },
				map[string][]string{"sess-1": {first}, "sess-3": {last}},
				[]samples{{before}, {0, lastWords, some}}},
		} {
			t.Run(lc.name+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r, c, release := heldWake(t, lc.keeps, false, nil)
					play := r.play(t)
					play(1000, 2)
					r.setSession(tc.nextIn)
					r.hear(next, true)
					play(2000, 15)
					r.setSession("")
					if tc.told {
						r.l.SessionEnded("sess-1")
					}
					r.setSession(tc.lastIn)
					if _, err := r.tap.Write(pcmBytes(TapRate/4, 2000)); err != nil { // the tap has not given it at the wake
						t.Fatal(err)
					}
					r.hear(last, true)
					play(3000, 3)
					if len(r.voice.opened) > 0 || r.exchangeWith("what is next?") != nil || r.exchangeWith("and last?") != nil {
						t.Fatal("control: the wakes did not wait")
					}
					tc.event(r, release)
					play(3000, 5)
					if tc.lastIn == "" {
						r.startSession("sess-3")
					}
					play(3000, 15)
					if n := r.count("wake_chime_queued"); n != 3 {
						t.Errorf("the wake sound played %d times, want three times", n)
					}
					voices := []*fakeTalk{c}
					for len(r.voice.opened) > 0 {
						voices = append(voices, <-r.voice.opened)
					}
					var heard []samples
					for _, c := range voices {
						n := samples(heardLevels(c))
						n[2] = min(n[2], some)
						heard = append(heard, n)
					}
					if !slices.Equal(heard, tc.voices) {
						t.Errorf("the voices heard %v samples of before, between and after the wakes, want %v", heard, tc.voices)
					}
					passSeconds(r, 40)
					if got := roomWords(t, r); !maps.EqualFunc(got, tc.record, slices.Equal) {
						t.Errorf("the record heard %q, want %q", got, tc.record)
					}
				})
			})
		}
	}
}
