package voice

import (
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// TestAWakeAfterAHoldGoesWhereItWouldWithoutIt fails if a wake outside the recording of
// a held call (HoldCalls) joins its exchange where it would open its own if no delete had
// held the call, or the other way round. The same events run with the hold and without
// it, with the wake at each second. The delete fails, so that only the time differs, and
// the loop is not told that the recording ended. Where the wake goes counts once it no
// longer waits (waitingWake). A word that the voice hears before its late answer makes that
// unknown: the wake can then also open its own exchange in the recording that runs.
func TestAWakeAfterAHoldGoesWhereItWouldWithoutIt(t *testing.T) {
	runParallel(t)
	type timing struct {
		early                   int  // when the voice says something before its call, 0 for never
		call                    int  // when it calls its function
		function, pause, answer int  // how long the function takes, the voice thinks and then speaks
		silent                  bool // it says nothing after its function
		more                    int  // how long after that it calls a function that takes 12 s, 0 for never
		again                   int  // when it says one more thing, 0 for never; not within heldPause after an answer that the hold delayed
		word                    int  // when the room says a word with no wake, 0 for never
	}
	// opens reports whether a wake opens its own exchange, as a delete held the call for
	// so many seconds.
	opens := func(t *testing.T, keeps bool, held, wake int, d timing) (own bool) {
		synctest.Test(t, func(t *testing.T) {
			r := bubbleRig(t, keeps, func(_ *LoopConfig, r *loopRig) { r.tools.hold = true })
			c := r.wake("what is happening?")
			c.barrier(t)
			first := r.exchangeWith("what is happening?")
			release := func() {}
			result := func(id string) func() {
				return sync.OnceFunc(func() {
					r.tools.release(id, tools.Result{Output: `{"ok":true}`, Status: tools.StatusOK})
				})
			}
			r1, r2 := result("c1"), result("c2")
			r.setSession("sess-2")
			say := func(text string) {
				speech := c.nextSpeech()
				c.send(TalkEvent{Kind: SpeechStarted, Speech: speech})
				c.send(TalkEvent{Kind: Said, Text: text, Speech: speech})
				c.send(TalkEvent{Kind: SpeechEnded, Speech: speech})
			}
			answer := uint64(0)
			released := d.call + held
			ran := released + d.function
			for second := 0; ; second++ {
				if second > 0 {
					passSeconds(r, 1)
				}
				if second == d.early && second > 0 {
					say("One moment.")
				}
				if second == d.call {
					release = sync.OnceFunc(r.l.HoldCalls([]string{"sess-1"}))
					c.call(t, "c1", time.Time{})
				}
				if second == released {
					release()
				}
				if second == ran {
					c.setPending(1) // the voice thinks about what to say
					r1()
				}
				synctest.Wait()
				if second == ran+d.pause {
					c.setPending(0)
				}
				if second == ran+d.pause && !d.silent {
					answer = c.nextSpeech()
					c.send(TalkEvent{Kind: SpeechStarted, Speech: answer})
					c.send(TalkEvent{Kind: Said, Text: "All is well.", Speech: answer})
				}
				if second == ran+d.pause+d.answer && !d.silent {
					c.send(TalkEvent{Kind: SpeechEnded, Speech: answer})
				}
				if calls := ran + d.pause + d.answer + d.more; d.more > 0 && second == calls {
					c.call(t, "c2", time.Time{})
				} else if d.more > 0 && second == calls+12 {
					r2()
				}
				if second == d.word && second > 0 {
					r.hear("and so on", true)
				}
				synctest.Wait()
				if second == d.again && second > 0 && !c.isClosed() {
					say("As I said.")
				}
				synctest.Wait()
				if second == wake {
					r.hear("Wispr, what is next?", true)
					synctest.Wait()
				}
				if second < wake {
					continue
				}
				if ex := r.exchangeWith("what is next?"); ex != nil {
					own = ex != first
					break
				}
				if second > max(wake, ran)+45 {
					t.Errorf("held for %d s, the wake at %d s still waits at %d s", held, wake, second)
					break
				}
			}
			release()
			r1()
			r2()
		})
		return own
	}
	for _, lc := range lifecycles {
		for _, d := range []timing{
			{answer: 1}, {word: 3, answer: 1}, {word: 12, answer: 1}, {word: 14, answer: 1},
			{function: 6, answer: 1}, {word: 3, function: 6, answer: 1}, {word: 12, function: 6, answer: 1},
			{pause: 1, answer: 12}, {word: 3, pause: 1, answer: 12}, {word: 12, pause: 1, answer: 12},
			{function: 12, pause: 3, answer: 1}, {word: 12, pause: 14, answer: 1},
			{answer: 1, more: 1}, {word: 10, answer: 1, again: 16},
			{silent: true}, {function: 6, silent: true}, {word: 3, function: 6, silent: true},
			{function: 12, silent: true}, {word: 12, function: 14, silent: true}, {function: 4, pause: 3, silent: true},
			{early: 5, call: 6, function: 6, silent: true}, {early: 5, call: 6, function: 1, answer: 5, word: 11},
			{call: 9, silent: true}, {call: 9, answer: 1}, {call: 5, word: 8, function: 3, silent: true},
		} {
			t.Run(fmt.Sprintf("%s/%+v", lc.name, d), func(t *testing.T) {
				const wakes = 35
				joined := 0
				for wake := 1; wake <= wakes; wake++ {
					want := opens(t, lc.keeps, 0, wake, d)
					if !want {
						joined++
					}
					for _, held := range []int{1, 4, 8, 12, 20} {
						got := opens(t, lc.keeps, held, wake, d)
						if got && d.word > 0 && d.word <= wake && d.word < held+d.call+d.function+d.pause+d.answer {
							continue // the voice heard the word before its late answer: it is not known what it answered, and sess-2 runs
						}
						if got != want {
							t.Errorf("held for %d s, the wake at %d s opened its own exchange: %v, and without the hold: %v", held, wake, got, want)
						}
					}
				}
				if joined == 0 || joined == wakes {
					t.Errorf("control: without the hold %d of %d wakes joined, want some and not all", joined, wakes)
				}
			})
		}
	}
}

// exchangeWith is the open exchange if it has words, else nil: a wake can wait to know
// which one is its own (waitingWake).
func (r *loopRig) exchangeWith(words string) *loopExchange {
	r.l.mu.Lock()
	defer r.l.mu.Unlock()
	if r.l.ex != nil {
		if heard, _, _ := r.l.ex.heardText(); strings.Contains(heard, words) {
			return r.l.ex
		}
	}
	return nil
}

// TestAWakeAfterAHoldIsAnswered fails if a wake outside the recording of a held call
// loses its question once that call's exchange is open only because of the hold: the
// quiet ran out during it, or its answer came late, or, at once, as the recording is
// deleted. The question gets its own exchange, in a new conversation, and runs its
// function for the next recording, which runs by then or starts after the wake. During
// the hold, it waits for the end of the delete: if that fails, the held calls run first.
func TestAWakeAfterAHoldIsAnswered(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		for _, during := range []bool{true, false} {
			for _, runs := range []bool{true, false} {
				for _, deleted := range []bool{true, false} {
					t.Run(fmt.Sprintf("%s/during the hold %v/the next recording runs %v/the delete succeeds %v", lc.name, during, runs, deleted), func(t *testing.T) {
						synctest.Test(t, func(t *testing.T) {
							r := bubbleRig(t, lc.keeps, nil)
							c := r.wake("what is happening?")
							c.barrier(t)
							release := r.l.HoldCalls([]string{"sess-1"})
							c.call(t, "c1", time.Time{})
							r.setSession("")
							if runs {
								r.setSession("sess-2")
							}
							end := func() {
								if deleted {
									r.l.SessionsDeleted([]string{"sess-1"})
								}
								release()
								synctest.Wait()
							}
							passSeconds(r, 1)
							c.call(t, "c1b", time.Time{})
							passSeconds(r, 7)
							if !during {
								end()
								speech := c.nextSpeech() // the answer, or the refusal
								c.send(TalkEvent{Kind: SpeechStarted, Speech: speech})
								c.send(TalkEvent{Kind: Said, Text: "All is well.", Speech: speech})
								c.send(TalkEvent{Kind: SpeechEnded, Speech: speech})
							}
							if during || !deleted {
								passSeconds(r, 5) // else the deletion alone keeps the wake out
							}
							if closed := !during && deleted && !lc.keeps; r.exchangeOpen() == closed { // the delete closes that voice
								t.Fatalf("control: before the wake the exchange of the held call is open: %v", !closed)
							}
							r.hear("Wispr, what is next?", true)
							time.Sleep(2 * time.Second) // the speaker's time
							synctest.Wait()
							if !runs {
								r.setSession("sess-2")
							}
							r.l.SessionStarted("sess-2", 2) // the timing line names it, and waits for it
							synctest.Wait()
							if n := r.count("wake_chime_queued"); n != 2 {
								t.Errorf("the wake sound played %d times by the second wake, want twice", n)
							}
							if during {
								passSeconds(r, 4)
								if len(r.voice.opened) > 0 || len(r.tools.runsNow()) > 0 {
									t.Error("the question had its exchange, or a function ran, before the delete ended")
								}
								end()
								if !deleted {
									passSeconds(r, 3) // heldPause, and the loop looks once a second
								}
							}
							next := r.waitOpen()
							next.call(t, "c2", time.Time{})
							r.l.SessionEnded("sess-1")
							synctest.Wait()
							first, second := 0, 0
							for _, run := range r.tools.runsNow() {
								switch {
								case (run.ID == "c1" || run.ID == "c1b") && run.SessionID == "sess-1":
									first++
								case run.ID == "c2" && run.SessionID == "sess-2" && run.Heard == "Wispr, what is next?":
									second++
								default:
									t.Errorf("the function %+v ran", run)
								}
							}
							want := 2
							if deleted {
								want = 0
							}
							if first != want || second != 1 {
								t.Errorf("%d of the held calls ran and the next recording's ran %d times, want %d and once", first, second, want)
							}
							passSeconds(r, 30)
							drainRecord(t, r)
							heard := map[string][]string{}
							for _, row := range r.rec.rows("heard") {
								heard[row.SessionID] = append(heard[row.SessionID], row.Text)
							}
							wanted := map[string][]string{"sess-1": {"Wispr, what is happening?"}, "sess-2": {"Wispr, what is next?"}}
							if deleted {
								delete(wanted, "sess-1")
							}
							if !maps.EqualFunc(heard, wanted, slices.Equal) {
								t.Errorf("the record heard %q, want %q", heard, wanted)
							}
							time.Sleep(2 * time.Second)
							synctest.Wait()
							if n := r.count("wake_chime_queued"); n != 2 || len(r.voice.opened) > 0 {
								t.Errorf("the wake sound played %d times, and %d more conversations opened, want twice and none", n, len(r.voice.opened))
							}
						})
					})
				}
			}
		}
	}
}

// TestTheFinalOfAWakeStaysWithItsDeletedRecording fails if the final result of a wake
// opens a second exchange because its recording was deleted after its interim, while a
// delete held the call that the interim led to. The next recording, which runs by then,
// would get the words of the deleted one.
func TestTheFinalOfAWakeStaysWithItsDeletedRecording(t *testing.T) {
	runParallel(t)
	synctest.Test(t, func(t *testing.T) {
		r := bubbleRig(t, true, nil) // the deletion closes the voice that has a session an exchange
		r.hear("Wispr, what is happening?", false)
		c := r.waitOpen()
		c.barrier(t)
		release := r.l.HoldCalls([]string{"sess-1"})
		c.call(t, "c1", time.Time{})
		r.setSession("sess-2")
		r.l.SessionsDeleted([]string{"sess-1"})
		release()
		r.hear("Wispr, what is happening?", true)
		synctest.Wait()
		c.call(t, "c2", time.Time{})
		passSeconds(r, 30)
		drainRecord(t, r)
		if runs := r.tools.runsNow(); len(runs) != 0 {
			t.Errorf("the functions %+v ran, want none", runs)
		}
		if rows := r.rec.rows("heard"); len(rows) != 0 {
			t.Errorf("the record heard %+v, want nothing", rows)
		}
	})
}

// TestAHeldCallKeepsTheWordsOfItsRecording fails if words in the recording of a held
// call, or words with no wake, leave its exchange because the hold outlasted the quiet
// (outlive): the function that runs for them gets them with the words before, and one
// row of the record has them all. They come during the hold, or after the answer.
func TestAHeldCallKeepsTheWordsOfItsRecording(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		for _, during := range []bool{false, true} {
			for _, words := range []struct{ now, said string }{{"sess-1", "and tomorrow?"}, {"sess-1", "Wispr, and tomorrow?"}, {"sess-2", "and tomorrow?"}} {
				t.Run(fmt.Sprintf("%s/during the hold %v/%q in %s", lc.name, during, words.said, words.now), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						r := bubbleRig(t, lc.keeps, nil)
						c := r.wake("what is happening?")
						c.barrier(t)
						release := r.l.HoldCalls([]string{"sess-1"})
						c.call(t, "c1", time.Time{})
						passSeconds(r, 11) // longer than the quiet
						if !during {
							release()
							synctest.Wait()
							speech := c.nextSpeech()
							c.send(TalkEvent{Kind: SpeechStarted, Speech: speech})
							c.send(TalkEvent{Kind: Said, Text: "All is well.", Speech: speech})
							c.send(TalkEvent{Kind: SpeechEnded, Speech: speech})
						}
						passSeconds(r, 3)
						if words.now != "sess-1" {
							r.setSession(words.now)
						}
						r.hear(words.said, true)
						c.call(t, "c2", time.Time{})
						if during {
							release()
						}
						synctest.Wait()
						want := "Wispr, what is happening? " + words.said
						runs := r.tools.runsNow() // two held calls start at once, in any order
						second := slices.IndexFunc(runs, func(c tools.Call) bool { return c.ID == "c2" })
						if len(runs) != 2 || second < 0 || runs[second].Heard != want {
							t.Errorf("the functions %+v ran, want both, c2 with the words %q", runs, want)
						}
						passSeconds(r, 30)
						drainRecord(t, r)
						if rows := r.rec.rows("heard"); len(rows) != 1 || rows[0].Text != want {
							t.Errorf("the record heard %+v, want %q", rows, want)
						}
					})
				})
			}
		}
	}
}

// TestAWakeAsTheQuietEndsJoinsAnExchangeThatNothingHeld fails if the rule for a held call
// takes a wake from an exchange in which no delete held a call. The wake comes in the next
// recording, as the quiet has run out and its timer has not run yet: it joins, as ever.
func TestAWakeAsTheQuietEndsJoinsAnExchangeThatNothingHeld(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := bubbleRig(t, lc.keeps, nil)
				c := r.wake("what is happening?")
				c.barrier(t)
				passSeconds(r, 1)
				wakes := 0
				r.clock.AfterFunc(ExchangeQuietWait, func() { // set before the timer of the quiet, so it runs first
					r.hear("Wispr, and tomorrow?", true)
					wakes++
				})
				r.hear("And so on.", true)
				r.setSession("sess-2")
				passSeconds(r, 10)
				if wakes != 1 || !r.exchangeOpen() {
					t.Fatalf("control: %d wakes came and an exchange is open: %v, want one and true", wakes, r.exchangeOpen())
				}
				passSeconds(r, 30)
				drainRecord(t, r)
				want := "Wispr, what is happening? And so on. Wispr, and tomorrow?"
				if rows := r.rec.rows("heard"); len(rows) != 1 || rows[0].Text != want {
					t.Errorf("the record heard %+v, want %q", rows, want)
				}
			})
		})
	}
}

// passSeconds lets n seconds pass, one at a time.
func passSeconds(r *loopRig, n int) {
	synctest.Wait()
	for range n {
		r.clock.Advance(time.Second)
		synctest.Wait()
	}
}

// TestTheNextRecordingKeepsItsQuestionInTheseOrders replays random orders of
// events in which a wake joined the exchange of a held call, and the next recording
// lost its question: it must have its words in the record, and its functions run.
func TestTheNextRecordingKeepsItsQuestionInTheseOrders(t *testing.T) {
	runParallel(t)
	for _, order := range []struct {
		seed        int
		keeps       bool
		next, heard string // the next recording, and what its record must have of the questions
		runs        int    // how many of the functions called for them must run
		events      string
	}{
		{2262, true, "s4", "Wispr, tell me word5 Wispr, tell me word6 Wispr, tell me word7", 6, "start s1; wake; call c1; call c2; hear; wake; end s1; start s2; hooks; hold s1; failed s1; hold s1; call c3; end s2; call c4; wake; hold s2; call c5; commit s1; told s1; release s1; commit s2; told s2; hold s2; start s3; end s3; hold s3; wake; hold s3; hold s2; clock 1s; call c6; hold s3; withdraw c5; call c7; call c8; hold s2; wake; hold s2; call c9; clock 5s; call c10; call c11; hold s2; clock 10.1s; hold s2; start s4; wake; release s2; failed s2; commit s3; told s3; release s3; failed s3; failed s2; failed s3; failed s2; failed s2; failed s2; failed s2; hook; hook; hook; hook"},
		{2532, true, "s2", "Wispr, tell me word5 and word8 Wispr, tell me word9 Wispr, tell me word10 and word11 Wispr, tell me word12", 6, "wake; wake; wake; gone; clock 5s; call c1; start s1; call c2; wake; hook; end s1; call c3; withdraw c2; hold s1; wake; start s2; call c4; call c5; say; hold s1; commit s1; call c6; failed s1; withdraw c6; say; hook 1; call c7; hear; clock 10.1s; wake; wake; hear; wake; call c8; told s1; call c9; hold s1; clock 1m1s; hold s1; release s1; hold s1; failed s1; failed s1; failed s1; hook"},
		{379, false, "s2", "Wispr, tell me word8 Wispr, tell me word9", 5, "clock 3m10s; clock 2s; hear; start s1; hear; wake; wake; call c1; hear; hook; wake; end s1; call c2; say; hold s1; commit s1; wake; withdraw c1; call c3; withdraw c3; call c4; hold s1; withdraw c4; start s2; clock 5s; call c5; call c6; clock 5s; call c7; withdraw c7; hold s1; wake; told s1; release s1; failed s1; failed s1; hook; hook"},
		{2478, true, "s3", "Wispr, tell me word11 Wispr, tell me word12 Wispr, tell me word14 Wispr, tell me word15 and word16", 2, "hear; wake; wake; say; start s1; hooks; call c1; call c2; clock 5s; withdraw c1; wake; call c3; hear; call c4; end s1; hear; wake; start s2; hold s1; commit s1; call c5; wake; end s2; hooks; told s1; say; wake; wake; hold s2; say; commit s2; wake; start s3; hold s2; hold s2; told s2; failed s2; call c6; wake; call c7; hear; release s1; release s2; failed s2"},
		{1631, false, "s3", "Wispr, tell me word6 and word7 Wispr, tell me word9 and word10", 5, "clock 3m10s; wake; call c1; call c2; call c3; call c4; start s1; call c5; withdraw c5; end s1; hold s1; wake; clock 1m1s; failed s1; say; hold s1; wake; clock 1m1s; start s2; hear; clock 5s; failed s1; end s2; wake; hear; start s3; hooks; call c6; hold s2; call c7; say; call c8; wake; hear; call c9; call c10; commit s2; told s2; release s2"},
	} {
		t.Run(fmt.Sprintf("order %d", order.seed), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := bubbleRig(t, order.keeps, func(_ *LoopConfig, r *loopRig) { noSession(r) })
				var conv *fakeTalk
				var told []func()
				releases := map[string][]func(){}
				word, started := 0, 0
				asked, calls := "", []string{} // the voice calls once it has the last question
				for event := range strings.SplitSeq(order.events, "; ") {
					what, arg, _ := strings.Cut(event, " ")
					switch what {
					case "wake", "hear":
						word++
						r.hear(fmt.Sprintf(map[string]string{"wake": "Wispr, tell me word%d", "hear": "and word%d"}[what], word), true)
						if what == "wake" {
							asked = fmt.Sprintf("word%d", word)
						}
					case "say":
						word++
						speech := conv.nextSpeech()
						conv.send(TalkEvent{Kind: SpeechStarted, Speech: speech})
						conv.send(TalkEvent{Kind: Said, Text: fmt.Sprintf("answer%d.", word), Speech: speech})
						conv.send(TalkEvent{Kind: SpeechEnded, Speech: speech})
					case "call":
						calls = append(calls, arg)
					case "withdraw":
						conv.deliver(TalkEvent{Kind: Cancelled, CallID: arg})
					case "gone":
						conv.endEvents()
					case "start":
						started++
						seq := uint64(started)
						r.setSession(arg)
						told = append(told, func() { r.l.SessionStarted(arg, seq) })
					case "end":
						r.setSession("")
						told = append(told, func() { r.l.SessionEnded(arg) })
					case "hook":
						i := 0 // the oldest word that waits for the loop, or a later one
						if arg != "" {
							i = int(arg[0] - '0')
						}
						told[i]()
						told = slices.Delete(told, i, i+1)
					case "hooks":
						for _, tell := range told {
							tell()
						}
						told = nil
					case "hold":
						releases[arg] = append(releases[arg], r.l.HoldCalls([]string{arg}))
					case "commit": // the loop hears of it as it is told
					case "told":
						r.l.SessionsDeleted([]string{arg})
					case "release", "failed":
						releases[arg][0]()
						releases[arg] = releases[arg][1:]
					case "clock":
						d, err := time.ParseDuration(arg)
						if err != nil {
							t.Fatal(err)
						}
						for ; d > 0; d -= time.Second {
							r.clock.Advance(min(d, time.Second))
							synctest.Wait()
						}
					default:
						t.Fatalf("the order has the unknown event %q", event)
					}
					synctest.Wait()
					for len(r.voice.opened) > 0 {
						conv = <-r.voice.opened
					}
					for len(calls) > 0 && (asked == "" || !r.exchangeOpen() || r.exchangeWith(asked) != nil) {
						conv.deliver(TalkEvent{Kind: Call, Call: tools.Call{ID: calls[0], Name: "dispatch_read", Args: json.RawMessage(`{}`)}})
						calls = calls[1:]
						synctest.Wait()
					}
				}
				for range 4 {
					r.clock.Advance(loopWorkWait + 100*time.Millisecond)
					synctest.Wait()
				}
				drainRecord(t, r)
				var heard []string
				for _, row := range r.rec.rows("heard") {
					if row.SessionID == order.next {
						heard = append(heard, row.Text)
					}
				}
				ran := 0
				for _, run := range r.tools.runsNow() {
					if run.SessionID == order.next {
						ran++
					}
				}
				if !slices.Equal(heard, []string{order.heard}) || ran != order.runs {
					t.Errorf("the record of %s heard %q, and %d of its functions ran; want %q and %d", order.next, heard, ran, order.heard, order.runs)
				}
			})
		})
	}
}

// TestAHeldCallWaitsWhileTheStoreIsBusy pins a limit: the hold begins before the
// delete has the store's one connection, so a held call also waits for another user of
// the store. It then runs once, as the delete fails.
func TestAHeldCallWaitsWhileTheStoreIsBusy(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "voice.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			if err := store.CreateSession("sess-1", loopBase.Add(-time.Minute)); err != nil {
				t.Fatal(err)
			}
			if err := store.EndSession("sess-1", loopBase, "", ""); err != nil {
				t.Fatal(err)
			}
			if _, err := store.DB().Exec(`CREATE TRIGGER no_delete BEFORE DELETE ON sessions BEGIN SELECT RAISE(ABORT, 'no delete'); END`); err != nil {
				t.Fatal(err)
			}
			r := newLoopRig(t, lc.keeps, nil)
			c := r.wake("what is happening?")
			c.barrier(t)
			busy := make(chan func() error, 1)
			store.SetSessionDeleteHooks(func(ids []string) func() {
				release := r.l.HoldCalls(ids)
				tx, err := store.DB().Begin() // another user takes the connection first
				if err != nil {
					t.Error(err)
					busy <- func() error { return nil }
					return release
				}
				busy <- tx.Rollback
				return release
			}, r.l.SessionsDeleted)
			deleted := make(chan error, 1)
			go func() {
				_, err := store.DeleteSession("sess-1", "")
				deleted <- err
			}()
			free := <-busy
			c.call(t, "c1", time.Time{})
			c.barrier(t)
			select {
			case err := <-deleted:
				t.Errorf("the delete ended (%v) while another user had the store's connection", err)
			case <-time.After(100 * time.Millisecond):
			}
			if runs := r.tools.runsNow(); len(runs) != 0 {
				t.Errorf("the functions %+v ran while the delete waited for the store", runs)
			}
			if err := free(); err != nil {
				t.Fatal(err)
			}
			if err := <-deleted; err == nil {
				t.Error("control: the delete did not fail")
			}
			r.tools.waitRun(t)
			c.barrier(t)
			if runs := r.tools.runsNow(); len(runs) != 1 {
				t.Errorf("the functions %+v ran, want the held call's once", runs)
			}
		})
	}
}
