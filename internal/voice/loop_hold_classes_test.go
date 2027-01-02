package voice

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// Tests of the calls that a delete holds (HoldCalls). No function runs for a recording
// whose delete succeeds. When the delete fails, the held function runs late, and a
// withdrawal while it runs means no answer is said, as with any call.

// voiceSays has the voice of c say text at once, all of it.
func voiceSays(c *fakeTalk, text string) {
	speech := c.nextSpeech()
	c.send(TalkEvent{Kind: SpeechStarted, Speech: speech})
	c.send(TalkEvent{Kind: Said, Text: text, Speech: speech})
	c.send(TalkEvent{Kind: SpeechEnded, Speech: speech})
}

// answersOf is each answer to call id that the loop began to give c's voice, and
// whether the voice took each.
func answersOf(c *fakeTalk, id string) (asked, delivered []tools.Result) {
	for _, a := range c.answersNow() {
		if a.callID == id {
			asked = append(asked, a.result)
		}
	}
	for _, a := range c.deliveredAnswersNow() {
		if a.callID == id {
			delivered = append(delivered, a.result)
		}
	}
	return asked, delivered
}

// TestNoFunctionRunsForAQuestionOfADeletedRecording fails if a function runs for a
// question in the exchange, and so in the record, of a recording whose delete succeeds,
// or if the voice is not answered once that its call is refused. The question is a
// follow-up with no wake word, a wake that joined the exchange, or a wake that waited for
// an earlier delete of the recording, which failed, and then joined it. The recording
// ends before the delete, as one that runs cannot be deleted, and the question came
// before that end or after it. Its call comes while the delete is under way, or, where
// the voice keeps its session and so can still call, after the delete. Control: the
// delete fails, and the function runs once, for the recording, with the question's
// words, and the voice gets its result.
func TestNoFunctionRunsForAQuestionOfADeletedRecording(t *testing.T) {
	runParallel(t)
	ok := tools.Result{Output: `{"ok":true}`, Status: tools.StatusOK}
	for _, lc := range lifecycles {
		for _, form := range []struct {
			name, said string
			waits      bool // the wake waits for an earlier delete, which fails
		}{
			{"a follow-up with no wake word", "And for tomorrow?", false},
			{"a wake that joined", "Wispr, and for tomorrow?", false},
			{"a wake that waited for a delete that failed", "Wispr, and for tomorrow?", true},
		} {
			for _, ended := range []bool{false, true} {
				if form.waits && !ended {
					continue // a wake in the recording of the held call does not wait
				}
				for _, during := range []bool{true, false} {
					if !during && !lc.keeps {
						continue // the delete closes a session an exchange at once
					}
					for _, deleted := range []bool{true, false} {
						name := fmt.Sprintf("%s/%s/the recording ended before it %v/called during the delete %v/the delete succeeds %v", lc.name, form.name, ended, during, deleted)
						t.Run(name, func(t *testing.T) {
							synctest.Test(t, func(t *testing.T) {
								r := bubbleRig(t, lc.keeps, nil)
								c := r.wake("what is happening?")
								c.barrier(t)
								if form.waits {
									failed := r.l.HoldCalls([]string{"sess-1"})
									c.call(t, "c1", time.Time{})
									r.setSession("")
									passSeconds(r, 1)
									r.hear(form.said, true)
									passSeconds(r, 1)
									if r.exchangeWith("for tomorrow?") != nil {
										t.Fatal("control: the wake did not wait for the delete")
									}
									failed()
									synctest.Wait()
									voiceSays(c, "All is well.")
									passSeconds(r, 4)
								} else {
									c.call(t, "c1", time.Time{})
									synctest.Wait()
									voiceSays(c, "All is well.")
									if ended {
										r.setSession("")
									}
									passSeconds(r, 2)
									r.hear(form.said, true)
									passSeconds(r, 1)
									r.setSession("")
								}
								if ex := r.exchangeWith("what is happening?"); ex == nil || r.exchangeWith("for tomorrow?") != ex {
									t.Fatal("control: the question is not in the exchange of the first one")
								}
								if runs := r.tools.runsNow(); len(runs) != 1 || runs[0].ID != "c1" {
									t.Fatalf("control: before the delete the functions %+v ran, want c1's", runs)
								}
								release := r.l.HoldCalls([]string{"sess-1"})
								passSeconds(r, 1)
								if during {
									c.call(t, "c2", time.Time{})
									passSeconds(r, 1)
									if runs := r.tools.runsNow(); len(runs) != 1 {
										t.Fatalf("the functions %+v ran while the delete went on, want c1's alone", runs)
									}
								}
								if deleted {
									r.l.SessionsDeleted([]string{"sess-1"})
								}
								release()
								synctest.Wait()
								if !during {
									c.call(t, "c2", time.Time{})
								}
								passSeconds(r, 30)
								drainRecord(t, r)
								runs := r.tools.runsNow()
								i := slices.IndexFunc(runs, func(call tools.Call) bool { return call.ID == "c2" })
								asked, delivered := answersOf(c, "c2")
								if deleted {
									if len(runs) != 1 || i >= 0 {
										t.Errorf("the functions %+v ran, want c1's alone", runs)
									}
									if refused := Refusal(refusedDeleted); len(asked) != 1 || asked[0] != refused {
										t.Errorf("the voice was answered %+v for c2, want the refusal %+v once", asked, refused)
									}
									return
								}
								if len(runs) != 2 || i < 0 || runs[i].SessionID != "sess-1" || !strings.Contains(runs[i].Heard, form.said) {
									t.Errorf("the functions %+v ran, want c1's, and c2's for sess-1 with %q", runs, form.said)
								}
								if len(asked) != 1 || len(delivered) != 1 || delivered[0] != ok {
									t.Errorf("the voice was answered %+v for c2 and took %+v, want its result once", asked, delivered)
								}
							})
						})
					}
				}
			}
		}
	}
}

// TestAWithdrawalInTheTimeOfAHeldAnswer fails if the voice's withdrawal of a call that a
// delete held, and that runs late as the delete fails, counts as answered when it comes
// in the function's own time, or if the answer is lost when the withdrawal comes once the
// function ended and the voice said its answer. That function and that speech are the
// window, with no timer of the loop's own: with functions of 1, 5 and 20 s, a withdrawal
// half a second before the function ends loses the answer, and one half a second after
// the answer was said loses nothing. Control: with no hold, the function runs at the
// call, and a withdrawal at the time of the first one comes after the answer was said.
func TestAWithdrawalInTheTimeOfAHeldAnswer(t *testing.T) {
	runParallel(t)
	const held, speech = 3, 2 // seconds: how long the delete holds the call, and the answer lasts
	ok := tools.Result{Output: `{"ok":true}`, Status: tools.StatusOK}
	for _, lc := range lifecycles {
		for _, function := range []int{1, 5, 20} {
			for _, tc := range []struct {
				name     string
				held     bool
				withdraw int // half seconds after the call
				said     bool
			}{
				{"in the function's time", true, 2*(held+function) - 1, false},
				{"after the answer was said", true, 2*(held+function+speech) + 1, true},
				{"control: no hold, at the time of the first", false, 2*(held+function) - 1, true},
			} {
				t.Run(fmt.Sprintf("%s/a function of %d s/%s", lc.name, function, tc.name), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						r := bubbleRig(t, lc.keeps, func(_ *LoopConfig, r *loopRig) { r.tools.hold = true })
						c := r.wake("what is happening?")
						c.barrier(t)
						release, start := func() {}, 0
						if tc.held {
							release, start = r.l.HoldCalls([]string{"sess-1"}), 2*held
						}
						c.call(t, "c1", time.Time{})
						answer := start + 2*function
						ends := answer + 2*speech
						var spoke uint64
						for half := 0; half <= max(ends, tc.withdraw)+2; half++ {
							if half == start {
								if runs := r.tools.runsNow(); tc.held && len(runs) != 0 {
									t.Fatalf("the function ran while the delete held its call: %+v", runs)
								}
								release()
								synctest.Wait()
								if runs := r.tools.runsNow(); len(runs) != 1 {
									t.Fatalf("the functions %+v ran, want c1's only", runs)
								}
							}
							if half == answer {
								r.tools.release("c1", ok)
								synctest.Wait()
								if _, delivered := answersOf(c, "c1"); len(delivered) == 1 { // the voice has it, and says it
									spoke = c.nextSpeech()
									c.send(TalkEvent{Kind: SpeechStarted, Speech: spoke})
									c.send(TalkEvent{Kind: Said, Text: "All is well.", Speech: spoke})
								}
							}
							if half == ends && spoke != 0 {
								c.send(TalkEvent{Kind: SpeechEnded, Speech: spoke})
							}
							if half == tc.withdraw {
								c.send(TalkEvent{Kind: Cancelled, CallID: "c1"})
							}
							r.clock.Advance(500 * time.Millisecond)
							synctest.Wait()
						}
						passSeconds(r, 30)
						drainRecord(t, r)
						asked, delivered := answersOf(c, "c1")
						calls, said := r.rec.rows("call"), r.rec.rows("said")
						if !tc.said {
							if len(asked) != 0 || len(calls) != 1 || calls[0].Status != string(tools.StatusCancelled) || len(said) != 0 {
								t.Errorf("the voice was answered %+v, the record holds the calls %+v and the answers %+v, want no answer, the call cancelled and nothing said", asked, calls, said)
							}
							if ctx := r.tools.ctxOf("c1"); ctx == nil || ctx.Err() == nil {
								t.Error("the function went on after the withdrawal")
							}
							return
						}
						if len(delivered) != 1 || delivered[0] != ok || len(calls) != 1 || calls[0].Status != string(tools.StatusOK) || len(said) != 1 || said[0].Text != "All is well." {
							t.Errorf("the voice took %+v, the record holds the calls %+v and the answers %+v, want the result, the call ok and the answer said", delivered, calls, said)
						}
					})
				})
			}
		}
	}
}
