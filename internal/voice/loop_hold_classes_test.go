package voice

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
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

// TestASecondDeleteInTheTimeOfALateAnswer fails if a delete that succeeds while the late
// answer to a call, which a first, failed delete held, is still being made, does to that
// answer other than what one delete does to an answer in time. The first row is that
// comparison: a voice that keeps its session takes the function's result
// and says it, as its exchange goes on to its end; a voice with a session for each
// exchange is answered the refusal of any call of a deleted recording, once, and its
// conversation closes at once, so that it says nothing more. The late function and the
// speech of its answer are the window, with no timer of the loop's own: with functions of
// 1, 5 and 20 s, the second delete comes half a second before the function ends, or
// before the speech ends. Control: it comes half a second after the answer was said, and
// nothing is lost: the function ran once, and the voice had its result and said it.
func TestASecondDeleteInTheTimeOfALateAnswer(t *testing.T) {
	runParallel(t)
	const held, speech = 3, 2 // seconds: how long the first delete holds the call, and the answer lasts
	ok := tools.Result{Output: `{"ok":true}`, Status: tools.StatusOK}
	for _, lc := range lifecycles {
		for _, function := range []int{1, 5, 20} {
			for _, tc := range []struct {
				name     string
				held     bool // a first delete held the call, and failed
				deleteAt int  // half seconds after the call
				running  bool // the function still runs then
			}{
				{"comparison: one delete, in the function's time of an answer in time", false, 2*function - 1, true},
				{"in the late function's time", true, 2*(held+function) - 1, true},
				{"in the late speech's time", true, 2*(held+function+speech) - 1, false},
				{"control: after the late answer was said", true, 2*(held+function+speech) + 1, false},
			} {
				t.Run(fmt.Sprintf("%s/a function of %d s/%s", lc.name, function, tc.name), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						r := bubbleRig(t, lc.keeps, func(_ *LoopConfig, r *loopRig) { r.tools.hold = true })
						c := r.wake("what is happening?")
						c.barrier(t)
						failed, start := func() {}, 0
						if tc.held {
							failed, start = r.l.HoldCalls([]string{"sess-1"}), 2*held
						}
						c.call(t, "c1", time.Time{})
						r.setSession("") // the recording ends: only one that ended can be deleted
						answer, ends := start+2*function, start+2*(function+speech)
						var spoke uint64
						closed := false
						for half := 0; half <= max(ends, tc.deleteAt)+2; half++ {
							if half == start {
								if runs := r.tools.runsNow(); tc.held && len(runs) != 0 {
									t.Fatalf("control: the function ran while the first delete held its call: %+v", runs)
								}
								failed()
								synctest.Wait()
								if runs := r.tools.runsNow(); len(runs) != 1 {
									t.Fatalf("control: the functions %+v ran, want c1's only", runs)
								}
							}
							if half == answer {
								r.tools.release("c1", ok)
								synctest.Wait()
								if _, delivered := answersOf(c, "c1"); slices.Contains(delivered, ok) && !c.isClosed() { // the voice has it, and says it
									spoke = c.nextSpeech()
									c.send(TalkEvent{Kind: SpeechStarted, Speech: spoke})
									c.send(TalkEvent{Kind: Said, Text: "All is well.", Speech: spoke})
								}
							}
							if half == ends && spoke != 0 {
								c.send(TalkEvent{Kind: SpeechEnded, Speech: spoke})
							}
							if half == tc.deleteAt {
								release := r.l.HoldCalls([]string{"sess-1"})
								r.l.SessionsDeleted([]string{"sess-1"})
								release()
								synctest.Wait()
								closed = c.isClosed()
							}
							r.clock.Advance(500 * time.Millisecond)
							synctest.Wait()
						}
						passSeconds(r, 30)
						drainRecord(t, r)
						if runs := r.tools.runsNow(); len(runs) != 1 || runs[0].ID != "c1" {
							t.Errorf("the functions %+v ran, want c1's once", runs)
						}
						asked, delivered := answersOf(c, "c1")
						if tc.running && !lc.keeps {
							if refused := Refusal(refusedDeleted); len(asked) != 1 || asked[0] != refused || spoke != 0 || !closed {
								t.Errorf("the voice was answered %+v, said something: %v, and its conversation closed at the delete: %v; want the refusal %+v once, nothing said, and the close", asked, spoke != 0, closed, refused)
							}
							return
						}
						if len(delivered) != 1 || delivered[0] != ok || spoke == 0 {
							t.Errorf("the voice took %+v, and said it: %v; want the result once, and said", delivered, spoke != 0)
						}
						if wantClosed := !lc.keeps; closed != wantClosed {
							t.Errorf("the conversation closed at the delete: %v, want %v", closed, wantClosed)
						}
					})
				})
			}
		}
	}
}

// TestAnExchangeThatBorrowedADeletedRecordingKeepsItsWords fails if an exchange whose
// question came with no recording of its own, and so borrowed the recording before it,
// in which its functions ran, loses an answer or a word when that recording is deleted
// later, as the next recording runs; or if the next recording holds any of the deleted
// one's data. Only the rows of the two calls that ran in the borrowed recording go with
// it. Control: the last delete fails, and those two
// rows stay, in the borrowed recording.
func TestAnExchangeThatBorrowedADeletedRecordingKeepsItsWords(t *testing.T) {
	runParallel(t)
	sess1 := []string{"sess-1"}
	for _, lc := range lifecycles {
		for _, deleted := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/the last delete succeeds %v", lc.name, deleted), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r := bubbleRig(t, lc.keeps, nil)
					base := r.clock.Now()
					at := func(s float64) time.Time { return base.Add(time.Duration(math.Round(s*1000)) * time.Millisecond) }
					to := func(s float64) { // the clock runs on to s seconds
						for until := at(s); r.clock.Now().Before(until); synctest.Wait() {
							r.clock.Advance(min(100*time.Millisecond, until.Sub(r.clock.Now())))
						}
						synctest.Wait()
					}
					conv := r.wake("tell me q1")
					talk := func() *fakeTalk { // the conversation the voice opened last
						for len(r.voice.opened) > 0 {
							conv = <-r.voice.opened
						}
						return conv
					}
					calledAt := map[string]float64{}
					call := func(id string, s float64) {
						to(s)
						calledAt[id] = s
						talk().call(t, id, time.Time{})
					}
					say := func(id string, s float64) { // the voice says its answer, once it has it
						to(s)
						c := talk()
						if _, delivered := answersOf(c, id); len(delivered) != 1 || delivered[0].Status != tools.StatusOK {
							t.Errorf("at %v s the voice took %+v for %s, want its result", s, delivered, id)
							return
						}
						speech := c.nextSpeech()
						c.send(TalkEvent{Kind: SpeechStarted, Speech: speech})
						c.send(TalkEvent{Kind: Said, Text: "The answer to " + id + ".", Speech: speech})
						c.send(TalkEvent{Kind: SpeechEnded, Speech: speech})
					}
					to(0.5)
					hold := r.l.HoldCalls(sess1)
					call("q1", 1)
					to(5.52)
					hold() // the first delete fails
					say("q1", 6.52)
					to(10.22)
					r.setSession("")
					to(11.09)
					hold = r.l.HoldCalls(sess1)
					to(13.4)
					r.hear("Wispr, tell me q2", true)
					to(16.36)
					hold() // the second delete fails
					to(17.19)
					r.hear("talk x1", true)
					call("q2", 17.36)
					to(17.42)
					r.hear("and f1", true)
					say("q2", 18.36)
					call("f1", 18.42)
					say("f1", 19.42)
					to(21.79)
					r.hear("and q3", true)
					to(22.03)
					hold = r.l.HoldCalls(sess1)
					call("q3", 22.79)
					to(30.53)
					r.hear("Wispr, tell me q4", true)
					to(40.76)
					r.setSession("sess-2")
					to(41.76)
					r.l.SessionStarted("sess-2", 2)
					to(42.02)
					if deleted {
						r.l.SessionsDeleted(sess1)
					}
					mark := len(r.rec.all())
					to(42.03)
					hold()
					say("q3", 42.76)
					call("q4", 42.76)
					say("q4", 43.76)
					to(90)
					drainRecord(t, r)

					runs := map[string]string{}
					for _, run := range r.tools.runsNow() {
						runs[run.ID] = run.SessionID
						if run.SessionID == "sess-2" && strings.Contains(run.Heard, "q1") {
							t.Errorf("the function of %s ran for sess-2 with the words of the deleted recording: %q", run.ID, run.Heard)
						}
					}
					if want := map[string]string{"q1": "sess-1", "q2": "sess-1", "f1": "sess-1", "q3": "sess-2", "q4": "sess-2"}; !maps.Equal(runs, want) {
						t.Errorf("the functions ran for %v, want %v", runs, want)
					}
					rowOf := map[string]string{} // the recording each call's row names
					for _, row := range r.rec.rows("call") {
						for id, s := range calledAt {
							if row.At.Equal(at(s)) {
								rowOf[id] = row.SessionID
							}
						}
					}
					if want := map[string]string{"q1": "sess-1", "q2": "sess-1", "f1": "sess-1", "q3": "sess-2", "q4": "sess-2"}; !maps.Equal(rowOf, want) {
						t.Errorf("the call rows name %v, want %v", rowOf, want)
					}
					var next []storage.VoiceItem // what the record holds of sess-2
					for _, row := range r.rec.all() {
						if row.SessionID == "sess-2" {
							next = append(next, row)
							if strings.Contains(row.Text, "q1") {
								t.Errorf("the next recording holds the %s row %q of the deleted recording", row.Kind, row.Text)
							}
						}
					}
					for _, row := range r.rec.all()[mark:] {
						if deleted && row.SessionID == "sess-1" {
							t.Errorf("a %s row %q was written for sess-1 after its delete", row.Kind, row.Text)
						}
					}
					var heard, said []string
					calls := 0
					for _, row := range next {
						switch row.Kind {
						case "heard":
							heard = append(heard, row.Text)
						case "said":
							said = append(said, row.Text)
						case "call":
							calls++
						}
					}
					for _, words := range []string{"tell me q2", "talk x1", "and f1", "and q3", "tell me q4"} {
						if !strings.Contains(strings.Join(heard, " "), words) {
							t.Errorf("the record of sess-2 heard %q, want %q in it", heard, words)
						}
					}
					for _, id := range []string{"q2", "f1", "q3", "q4"} {
						if !slices.Contains(said, "The answer to "+id+".") {
							t.Errorf("the record of sess-2 said %q, want the answer to %s", said, id)
						}
					}
					if calls != 2 {
						t.Errorf("the record of sess-2 has %d call rows, want the 2 of q3 and q4", calls)
					}
				})
			})
		}
	}
}

// edgeOrder is an order of TestTheSettlePeriodsOfAHeldAnswer, in tenths of a second after
// the first wake, "Wispr, what is happening?"; the hold begins with it. The room's events
// come at the same times with the hold and without it. What the voice does for the first
// call comes that long after its function starts: as the delete fails with the hold, at
// the call without it.
type edgeOrder struct {
	call    int        // when the voice calls c1
	hold    int        // when the delete fails
	ends    int        // when the first recording ends, with session in its place
	session string     // the recording after it, "" for none
	start   int        // when sess-2 starts, if none ran, 0 for never
	told    int        // how much later the loop is told of that start
	room    []edgeStep // "wake W": the room says "Wispr, W"; "hear W": it says W
	asks    []edgeAsk  // the questions after the first, which the voice answers
	voice   []edgeStep
}

// edgeStep is an event at a time. For the voice: "result cN", the function ends; "call
// cN"; "speak", it speaks; "ends", it stops.
type edgeStep struct {
	at   int
	what string
}

// edgeAsk is a question after the first. The voice calls for it at call, or for 0 1 s
// after the loop put it in an exchange. Its function ends at once, and the voice says its
// answer 1 s after the call.
type edgeAsk struct {
	words string
	call  int
}

// askID is the call of the voice for the question i of edgeOrder.asks.
func askID(i int) string { return fmt.Sprintf("a%d", i+1) }

// edgeResult is what became of an order.
type edgeResult struct {
	exchange map[string]int      // the exchange each question went to: 1 for the first, in order
	found    map[string]int      // when the loop put each question in an exchange
	called   map[string]int      // when the voice called for each question
	heard    map[string][]string // the record's words, by recording
	runs     map[string]string   // the recording each function ran for
	took     map[string]int      // how many results of each call the voice took
	said     map[string][]string // what the record has the voice say, by recording
	lost     []string            // what the voice did that the loop did not take
}

// runEdge runs o with the hold or without it.
func runEdge(t *testing.T, keeps, held bool, o *edgeOrder) (got edgeResult) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ok := tools.Result{Output: `{"ok":true}`, Status: tools.StatusOK}
		r := bubbleRig(t, keeps, func(_ *LoopConfig, r *loopRig) { r.tools.hold = true })
		c := r.wake("what is happening?")
		c.barrier(t)
		got = edgeResult{exchange: map[string]int{}, found: map[string]int{}, called: map[string]int{},
			runs: map[string]string{}, took: map[string]int{}, said: map[string][]string{}}
		var exchanges []*loopExchange
		number := func(ex *loopExchange) int {
			if i := slices.Index(exchanges, ex); i >= 0 {
				return i + 1
			}
			exchanges = append(exchanges, ex)
			return len(exchanges)
		}
		got.exchange["what is happening?"] = number(r.exchangeWith("what is happening?"))
		release, shift := func() {}, o.call
		if held {
			release, shift = r.l.HoldCalls([]string{"sess-1"}), o.hold
		}
		room := func(tenth int) {
			if tenth == o.call {
				c.call(t, "c1", time.Time{})
			}
			if tenth == o.ends {
				r.setSession(o.session)
			}
			for _, s := range o.room {
				if s.at == tenth {
					what, words, _ := strings.Cut(s.what, " ")
					r.hear(map[string]string{"wake": "Wispr, "}[what]+words, true)
				}
			}
			if o.start > 0 && tenth == o.start {
				r.setSession("sess-2")
			}
			if o.start > 0 && tenth == o.start+o.told {
				r.mu.Lock()
				seq := r.seq
				r.mu.Unlock()
				r.l.SessionStarted("sess-2", seq)
			}
		}
		room(0)
		for i := range o.asks {
			r.tools.release(askID(i), ok)
		}
		var speech uint64
		end := max(o.call, o.hold, o.ends, o.start+o.told)
		for _, s := range o.voice {
			end = max(end, s.at+shift)
		}
		for _, s := range o.room {
			end = max(end, s.at)
		}
		for tenth := 1; tenth <= end+600; tenth++ {
			r.clock.Advance(100 * time.Millisecond)
			synctest.Wait()
			if held && tenth == o.hold {
				release() // the delete fails
				synctest.Wait()
			}
			for _, s := range o.voice {
				if s.at+shift != tenth {
					continue
				}
				what, arg, _ := strings.Cut(s.what, " ")
				switch what {
				case "result":
					r.tools.release(arg, ok)
				case "call":
					if !c.send(TalkEvent{Kind: Call, Call: tools.Call{ID: arg, Name: "dispatch_read", Args: []byte(`{}`)}}) {
						got.lost = append(got.lost, "call "+arg)
					}
				case "speak":
					speech = c.nextSpeech()
					if !c.send(TalkEvent{Kind: SpeechStarted, Speech: speech}) || !c.send(TalkEvent{Kind: Said, Text: "All is well.", Speech: speech}) {
						got.lost = append(got.lost, fmt.Sprintf("speech at %d tenths", tenth))
					}
				case "ends":
					c.send(TalkEvent{Kind: SpeechEnded, Speech: speech})
				}
				synctest.Wait()
			}
			room(tenth)
			synctest.Wait()
			for i, a := range o.asks {
				if _, seen := got.found[a.words]; !seen {
					if ex := r.exchangeWith(a.words); ex != nil {
						got.found[a.words], got.exchange[a.words] = tenth, number(ex)
					}
				}
				found, seen := got.found[a.words]
				_, done := got.called[a.words]
				at := a.call
				if at == 0 {
					at = found + 10
				}
				if seen && !done && tenth >= max(found, at) {
					got.called[a.words] = tenth
					if now := r.talkNow(); now == nil || !now.send(TalkEvent{Kind: Call, Call: tools.Call{ID: askID(i), Name: "dispatch_read", Args: []byte(`{}`)}}) {
						got.lost = append(got.lost, "call "+askID(i))
					}
					synctest.Wait()
				}
				if called, done := got.called[a.words]; done && tenth == called+10 {
					if now := r.talkNow(); now != nil {
						voiceSays(now, "The answer to "+a.words)
					}
					synctest.Wait()
				}
			}
		}
		release()
		got.heard = roomWords(t, r)
		runs := r.tools.runsNow()
		for i := range runs {
			got.runs[runs[i].ID] = runs[i].SessionID
		}
		r.voice.mu.Lock()
		talks := slices.Clone(r.voice.talks)
		r.voice.mu.Unlock()
		for _, tk := range talks {
			for _, a := range tk.deliveredAnswersNow() {
				if a.result == ok {
					got.took[a.callID]++
				}
			}
		}
		said := r.rec.rows("said")
		for i := range said {
			id := said[i].SessionID
			got.said[id] = append(got.said[id], said[i].Text)
		}
	})
	return got
}

// keepsWhatNoHoldKeeps fails t if the run with the hold lost a word of the room, a function,
// a result or an answer that the same events without the hold keep. With
// limit, the hold refuses the one speech of the late voice that is taken without it, and no more.
func keepsWhatNoHoldKeeps(t *testing.T, o *edgeOrder, plain, got *edgeResult, limit bool) {
	t.Helper()
	all := func(m map[string][]string) []string { return slices.Concat(slices.Collect(maps.Values(m))...) }
	if plain.took["c1"] != 1 {
		t.Errorf("control: without the hold the voice took %d results of c1, want 1", plain.took["c1"])
	}
	words := []string{"what is happening?"}
	for _, s := range o.room {
		_, w, _ := strings.Cut(s.what, " ")
		words = append(words, w)
	}
	for _, w := range words {
		if strings.Contains(strings.Join(all(plain.heard), " "), w) && !strings.Contains(strings.Join(all(got.heard), " "), w) {
			t.Errorf("with the hold the record lost %q, which is kept without it: %v, without it %v", w, got.heard, plain.heard)
		}
	}
	for id := range plain.runs {
		if _, ran := got.runs[id]; plain.took[id] == 1 && (!ran || got.took[id] != 1) {
			t.Errorf("with the hold the function of %s ran: %v, and the voice took %d of its results; without it, it ran and was given once", id, ran, got.took[id])
		}
	}
	if limit && (len(got.lost) != 1 || !strings.HasPrefix(got.lost[0], "speech") || len(plain.lost) != 0) {
		t.Errorf("with the hold the loop did not take %v, want the late speech alone; without it %v, want nothing", got.lost, plain.lost)
	}
	if n, want := len(all(got.said)), len(all(plain.said)); limit && n != want-1 || !limit && n < want {
		t.Errorf("with the hold the record has the answers %v, and the loop did not take %v; without it %v, and not %v", got.said, got.lost, plain.said, plain.lost)
	}
}

// TestTheSettlePeriodsOfAHeldAnswer fails if the hold loses a word of the room, a
// function, a result or an answer that the same events without the hold
// keep, on either side of the times after which the loop takes what a voice with a late
// answer does as not late. Each order runs just under and just over its edge.
//   - 10 s (ExchangeQuietWait): the voice of the late answer is done once it did nothing
//     that long. Its first word after the function, its next words, or its next call come
//     9.9, 10.1, 10.9 or 11.1 s after it fell silent, as a wake waits. At 9.9 s both keep
//     all. At 10.1 and 10.9 s, in a kept session, the first word and the next words are a
//     limit, not a loss: the hold refuses the speech, as the waiting wake ends the late
//     exchange at 10 s, and without the hold it is kept in sess-1, as the exchange ends at
//     the next 1 s check. At 11.1 s it is refused there too. With a session per exchange both refuse it.
//   - heldPause, 3 s: what the voice does after it did nothing that long is not late. The
//     work for a second question starts 2.9 or 3.1 s after the late answer, with no
//     recording; a follow-up and a third question come later. Every question is answered,
//     each function runs for sess-1, and all the words are in sess-1.
//   - wordsStart, 2 s: the words of a wake with no recording can still start one that
//     long. The wake comes 7.5 s after the late answer and its last words 9 s after it, so
//     the voice is done 1 s after them. Its recording starts 1.9 or 2.1 s after its last
//     words, and the loop is told 2 s later, after the voice called for it. On both sides,
//     either way, the function runs for sess-2.
func TestTheSettlePeriodsOfAHeldAnswer(t *testing.T) {
	runParallel(t)
	speak := func(at, tenths int) []edgeStep {
		return []edgeStep{{at, "speak"}, {at + tenths, "ends"}}
	}
	next := []edgeAsk{{"what is next?", 0}}
	for _, tc := range []struct {
		name  string
		edges []int
		limit []int // in a kept session, the edges of the limit above
		order func(p int) edgeOrder
		check func(t *testing.T, p int, path string, res edgeResult)
	}{
		{"10 s/the voice's first word after the function", []int{99, 101, 109, 111}, []int{101, 109}, func(p int) edgeOrder {
			return edgeOrder{hold: 140, session: "sess-2", room: []edgeStep{{120, "wake what is next?"}}, asks: next,
				voice: slices.Concat([]edgeStep{{10, "result c1"}}, speak(10+p, 10))}
		}, nil},
		{"10 s/a pause before the voice's next words", []int{99, 101, 109, 111}, []int{101, 109}, func(p int) edgeOrder {
			return edgeOrder{hold: 160, session: "sess-2", room: []edgeStep{{140, "wake what is next?"}}, asks: next,
				voice: slices.Concat([]edgeStep{{10, "result c1"}}, speak(20, 10), speak(30+p, 10))}
		}, nil},
		{"10 s/a pause before the voice's next call", []int{99, 101, 109, 111}, nil, func(p int) edgeOrder {
			return edgeOrder{hold: 160, session: "sess-2", room: []edgeStep{{140, "wake what is next?"}}, asks: next,
				voice: slices.Concat([]edgeStep{{10, "result c1"}}, speak(20, 10), []edgeStep{{30 + p, "call c3"}, {40 + p, "result c3"}}, speak(45+p, 10))}
		}, nil},
		{"10 s/a slow second function before the answer", []int{0}, nil, func(int) edgeOrder {
			return edgeOrder{hold: 140, session: "sess-2", room: []edgeStep{{120, "wake what is next?"}}, asks: next,
				voice: slices.Concat([]edgeStep{{10, "result c1"}, {15, "call c3"}, {135, "result c3"}}, speak(140, 10))}
		}, nil},
		{"heldPause/the work for a second question after the late answer", []int{29, 31}, nil, func(p int) edgeOrder {
			w := 137 + p // the late answer ends at 14.7 s, and the voice calls 1 s after the wake
			return edgeOrder{call: 60, hold: 127, ends: 26,
				room:  []edgeStep{{w, "wake tell me q2"}, {w + 102, "hear talk x1"}, {w + 122, "hear and f1"}, {w + 232, "wake tell me q3"}},
				asks:  []edgeAsk{{"tell me q2", w + 10}, {"and f1", 0}, {"tell me q3", 0}},
				voice: slices.Concat([]edgeStep{{0, "result c1"}}, speak(10, 10))}
		}, func(t *testing.T, p int, path string, res edgeResult) {
			for _, id := range []string{"c1", "a1", "a2", "a3"} {
				if res.took[id] != 1 || id != "c1" && res.runs[id] != "sess-1" {
					t.Errorf("%s the function of %s ran for %q, and the voice took %d of its results; want sess-1, and 1", path, id, res.runs[id], res.took[id])
				}
			}
			if len(res.heard) != 1 || len(res.heard["sess-1"]) == 0 {
				t.Errorf("%s the record heard %q, want it all in sess-1", path, res.heard)
			}
		}},
		{"wordsStart/a wake's recording starts after its last words", []int{19, 21}, nil, func(p int) edgeOrder {
			return edgeOrder{hold: 140, room: []edgeStep{{240, "wake what is next?"}, {255, "hear And for tomorrow?"}}, start: 255 + p, told: 20, asks: next,
				voice: slices.Concat([]edgeStep{{10, "result c1"}}, speak(15, 10))}
		}, func(t *testing.T, p int, path string, res edgeResult) {
			if res.runs["a1"] != "sess-2" || res.took["a1"] != 1 {
				t.Errorf("%s the function of the second question ran for %q, and the voice took %d of its results; want sess-2, and 1", path, res.runs["a1"], res.took["a1"])
			}
		}},
	} {
		for _, lc := range lifecycles {
			for _, p := range tc.edges {
				t.Run(fmt.Sprintf("%s/%s/%d tenths", tc.name, lc.name, p), func(t *testing.T) {
					o := tc.order(p)
					plain, got := runEdge(t, lc.keeps, false, &o), runEdge(t, lc.keeps, true, &o)
					for path, res := range map[string]edgeResult{"without the hold": plain, "with the hold": got} {
						t.Logf("%s: exchange %v, found %v, called %v, runs %v, took %v, heard %v, said %v, lost %v",
							path, res.exchange, res.found, res.called, res.runs, res.took, res.heard, res.said, res.lost)
						if tc.check != nil {
							tc.check(t, p, path, res)
						}
					}
					keepsWhatNoHoldKeeps(t, &o, &plain, &got, lc.keeps && slices.Contains(tc.limit, p))
				})
			}
		}
	}
}
