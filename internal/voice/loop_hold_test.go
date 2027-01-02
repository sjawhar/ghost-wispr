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
	for _, row := range r.rec.rows("heard") {
		heard[row.SessionID] = append(heard[row.SessionID], row.Text)
	}
	return heard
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
							speech := c.nextSpeech()
							c.send(TalkEvent{Kind: SpeechStarted, Speech: speech})
							c.send(TalkEvent{Kind: Said, Text: "All is well.", Speech: speech})
							c.send(TalkEvent{Kind: SpeechEnded, Speech: speech})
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
// has done nothing for heldPause after the held function, and a second for the check.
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
								passSeconds(r, 3)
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
					r.hear("And for tomorrow?", true)
					passSeconds(r, 1)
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
			ends int  // how long after the answer the exchange ends, in seconds
		}{{"its recording's end", true, 3}, {"a minute of work", false, 10}} {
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
						release()
						passSeconds(r, 1)
						if runs := r.tools.runsNow(); len(runs) != 1 || !r.exchangeOpen() {
							t.Fatalf("the functions %+v ran and the exchange is open: %v, want one and true", runs, r.exchangeOpen())
						}
						speech := c.nextSpeech()
						c.send(TalkEvent{Kind: SpeechStarted, Speech: speech})
						c.send(TalkEvent{Kind: Said, Text: "All is well.", Speech: speech})
						c.send(TalkEvent{Kind: SpeechEnded, Speech: speech})
						passSeconds(r, end.ends-2)
						if !r.exchangeOpen() {
							t.Error("the exchange ended within a second of the answer")
						}
						passSeconds(r, 2)
						if r.exchangeOpen() {
							t.Errorf("the exchange is open %d s after the answer", end.ends)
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
					passSeconds(r, 4)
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
// than the tap and the voice's queue hold (tapQueue).
func TestOneVoiceHearsAWaitingWake(t *testing.T) {
	runParallel(t)
	const before, question, after = 1000, 2000, 3000
	for _, lc := range lifecycles {
		for _, deleted := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/the delete succeeds %v", lc.name, deleted), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r, c, release := heldWake(t, lc.keeps, true, nil)
					play := func(level int16, seconds int) {
						for range 4 * seconds {
							if _, err := r.tap.Write(pcmBytes(TapRate/4, level)); err != nil {
								t.Fatal(err)
							}
							time.Sleep(250 * time.Millisecond) // the tap's time
							r.clock.Advance(250 * time.Millisecond)
							synctest.Wait()
						}
					}
					play(before, 3)
					r.hear("Wispr, what is next?", true)
					play(question, 25)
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
					samples := func(c *fakeTalk) (n [3]int) {
						for _, s := range c.samples() {
							if i := int(s/1000) - 1; i >= 0 && i < len(n) {
								n[i]++
							}
						}
						return n
					}
					if n := samples(next); n[1] != 25*TapRate || n[2] < TapRate {
						t.Errorf("the voice that has the question heard %d samples of it and %d of what follows, want %d and at least %d", n[1], n[2], 25*TapRate, TapRate)
					}
					if other != nil {
						if n := samples(other); n[0] == 0 || n[1]+n[2] > 0 {
							t.Errorf("the voice of the held call heard %v samples of before the wake, of the question and of what follows, want some and no others", n)
						}
					}
				})
			})
		}
	}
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
	const before, between, some = 2 * TapRate, 15 * TapRate, 1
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
				map[string][]string{"sess-1": {first + " " + next}, "sess-3": {last}},
				[]samples{{before, between - lastWords}, {0, lastWords, some}}},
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
					play := func(level int16, seconds int) {
						for range 4 * seconds {
							if _, err := r.tap.Write(pcmBytes(TapRate/4, level)); err != nil {
								t.Fatal(err)
							}
							time.Sleep(250 * time.Millisecond) // the tap's time
							r.clock.Advance(250 * time.Millisecond)
							synctest.Wait()
						}
					}
					play(1000, 2)
					r.setSession(tc.nextIn)
					r.hear(next, true)
					play(2000, 15)
					r.setSession("")
					if tc.told {
						r.l.SessionEnded("sess-1")
					}
					r.setSession(tc.lastIn)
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
						var n samples
						for _, s := range c.samples() {
							if s > 0 {
								n[s/1000-1]++
							}
						}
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
