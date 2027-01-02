package voice

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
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
// the loop is not told that the recording ended. No hold is as long as the quiet: in one
// that is, the answer that is still to come could have kept the exchange open. The loop
// looks once a second whether the voice still works, so the second in which the exchange
// ends without the hold is not compared.
func TestAWakeAfterAHoldGoesWhereItWouldWithoutIt(t *testing.T) {
	runParallel(t)
	type timing struct {
		early                   int  // when the voice says something before its call, 0 for never
		call                    int  // when it calls its function
		function, pause, answer int  // how long the function takes, the voice thinks and then speaks
		silent                  bool // it says nothing after its function
		more                    int  // how long after that it calls a function that takes 12 s, 0 for never
		again                   int  // when it says one more thing, 0 for never
		word                    int  // when the room says a word with no wake, 0 for never
	}
	// opens reports whether a wake opens its own exchange, as a delete held the call for
	// so many seconds.
	opens := func(t *testing.T, keeps bool, now string, held, wake int, d timing) (own bool) {
		synctest.Test(t, func(t *testing.T) {
			r := bubbleRig(t, keeps, func(_ *LoopConfig, r *loopRig) { r.tools.hold = true })
			open := func() *loopExchange {
				r.l.mu.Lock()
				defer r.l.mu.Unlock()
				return r.l.ex
			}
			c := r.wake("what is happening?")
			c.barrier(t)
			first := open()
			release := func() {}
			r.setSession(now)
			say := func(text string) {
				speech := c.nextSpeech()
				c.send(TalkEvent{Kind: SpeechStarted, Speech: speech})
				c.send(TalkEvent{Kind: Said, Text: text, Speech: speech})
				c.send(TalkEvent{Kind: SpeechEnded, Speech: speech})
			}
			answer := uint64(0)
			released := d.call + held
			ran := released + d.function
			for second := 0; second <= wake; second++ {
				if second > 0 {
					passSeconds(r, 1)
				}
				if second == d.early && second > 0 {
					say("One moment.")
				}
				if second == d.call {
					release = r.l.HoldCalls([]string{"sess-1"})
					c.call(t, "c1", time.Time{})
				}
				if second == released {
					release()
				}
				if second == ran {
					c.setPending(1) // the voice thinks about what to say
					r.tools.release("c1", tools.Result{Output: `{"ok":true}`, Status: tools.StatusOK})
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
					r.tools.release("c2", tools.Result{Output: `{"ok":true}`, Status: tools.StatusOK})
				}
				if second == d.word && second > 0 {
					r.hear("and so on", true)
				}
				synctest.Wait()
				if second == d.again && second > 0 && !c.isClosed() {
					say("As I said.")
				}
				synctest.Wait()
			}
			r.hear("Wispr, what is next?", true)
			synctest.Wait()
			own = open() != first
			if wake < released {
				release()
			}
			if wake < ran {
				r.tools.release("c1", tools.Result{Output: `{"ok":true}`, Status: tools.StatusOK})
			}
			if wake < ran+d.pause+d.answer+d.more+12 {
				r.tools.release("c2", tools.Result{Output: `{"ok":true}`, Status: tools.StatusOK})
			}
		})
		return own
	}
	for _, lc := range lifecycles {
		for _, now := range []string{"sess-2", ""} {
			for _, held := range []int{1, 4, 8} {
				for _, d := range []timing{
					{answer: 1}, {word: 3, answer: 1}, {word: 12, answer: 1}, {word: 14, answer: 1},
					{function: 6, answer: 1}, {word: 3, function: 6, answer: 1}, {word: 12, function: 6, answer: 1},
					{pause: 1, answer: 12}, {word: 3, pause: 1, answer: 12}, {word: 12, pause: 1, answer: 12},
					{function: 12, pause: 3, answer: 1}, {word: 12, pause: 14, answer: 1},
					{answer: 1, more: 1}, {word: 10, answer: 1, again: 14},
					{silent: true}, {function: 6, silent: true}, {word: 3, function: 6, silent: true},
					{function: 12, silent: true}, {word: 12, function: 14, silent: true}, {function: 4, pause: 3, silent: true},
					{early: 5, call: 6, function: 6, silent: true}, {early: 5, call: 6, function: 1, answer: 5, word: 11},
					{call: 9, silent: true}, {call: 9, answer: 1}, {call: 5, word: 8, function: 3, silent: true},
				} {
					t.Run(fmt.Sprintf("%s/recording %q/held for %d s/%+v", lc.name, now, held, d), func(t *testing.T) {
						joined, owned := 0, 0
						for wake := 1; wake <= 35; wake++ {
							want := opens(t, lc.keeps, now, 0, wake, d)
							ends := want && owned == 0
							known := !d.silent || wake > d.call+held+d.function+d.pause // until then the voice could still speak
							if got := opens(t, lc.keeps, now, held, wake, d); got != want && !ends && known {
								t.Errorf("the wake at %d s opened its own exchange: %v, and without the hold: %v", wake, got, want)
							}
							if want {
								owned++
							} else {
								joined++
							}
						}
						if joined == 0 || owned == 0 {
							t.Errorf("control: without the hold %d wakes joined and %d opened their own exchange, want some of each", joined, owned)
						}
					})
				}
			}
		}
	}
}

// TestAWakeAfterAHoldIsAnswered fails if a wake outside the recording of a held call
// loses its question once that call's exchange is open only because of the hold: the
// quiet ran out during it, or its answer came late, or, at once, as the recording is
// deleted. The question gets its own exchange and runs its function for the next
// recording, which runs by then or starts after the wake. The loop is not told yet that
// the recording of the held calls ended, and as it hears that, the old exchange closes.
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
							passSeconds(r, 3)
							c.call(t, "c1b", time.Time{}) // the hold began with the first
							if !during {
								end()
								speech := c.nextSpeech() // the answer, or the refusal
								c.send(TalkEvent{Kind: SpeechStarted, Speech: speech})
								c.send(TalkEvent{Kind: Said, Text: "All is well.", Speech: speech})
								c.send(TalkEvent{Kind: SpeechEnded, Speech: speech})
							}
							if during || !deleted {
								passSeconds(r, 8) // else the deletion alone keeps the wake out
							}
							if closed := !during && deleted && !lc.keeps; r.exchangeOpen() == closed { // the delete closes that voice
								t.Fatalf("control: before the wake the exchange of the held call is open: %v", !closed)
							}
							r.wake("what is next?").call(t, "c2", time.Time{})
							r.l.SessionEnded("sess-1")
							if !runs {
								r.setSession("sess-2")
							}
							r.l.SessionStarted("sess-2", 2)
							synctest.Wait()
							if during {
								end()
							}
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
							want := 0 // a kept conversation closes, and the calls that are still held with it
							if !deleted && (!during || !lc.keeps) {
								want = 2
							}
							if first != want || second != 1 {
								t.Errorf("%d of the held calls ran and the next recording's ran %d times, want %d and once", first, second, want)
							}
							drainRecord(t, r)
							var got []string // what the exchange of the held call heard: it ended at the wake
							for _, row := range r.rec.rows("heard") {
								if row.SessionID == "sess-1" {
									got = append(got, row.Text)
								}
							}
							kept := []string{"Wispr, what is happening?"}
							if deleted && !during { // the recording was deleted before the exchange ended
								kept = nil
							}
							if !slices.Equal(got, kept) {
								t.Errorf("the record of the held call's exchange heard %q, want %q", got, kept)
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

// TestTheNextRecordingKeepsItsQuestionInTheseOrders replays three random orders of
// events in which a wake joined the exchange of a held call, and the next recording
// lost its question: it must have its words in the record, and its functions run.
func TestTheNextRecordingKeepsItsQuestionInTheseOrders(t *testing.T) {
	runParallel(t)
	for _, order := range []struct {
		seed        int
		keeps       bool
		next, heard string // the next recording, and what its record had of the question without the hold
		runs        int    // its functions then
		events      string
	}{
		{2262, true, "s4", "Wispr, tell me word7", 0, "start s1; wake; call c1; call c2; hear; wake; end s1; start s2; hooks; hold s1; failed s1; hold s1; call c3; end s2; call c4; wake; hold s2; call c5; commit s1; told s1; release s1; commit s2; told s2; hold s2; start s3; end s3; hold s3; wake; hold s3; hold s2; clock 1s; call c6; hold s3; withdraw c5; call c7; call c8; hold s2; wake; hold s2; call c9; clock 5s; call c10; call c11; hold s2; clock 10.1s; hold s2; start s4; wake; release s2; failed s2; commit s3; told s3; release s3; failed s3; failed s2; failed s3; failed s2; failed s2; failed s2; failed s2; hook; hook; hook; hook"},
		{2532, true, "s2", "Wispr, tell me word9 Wispr, tell me word10 and word11 Wispr, tell me word12", 2, "wake; wake; wake; gone; clock 5s; call c1; start s1; call c2; wake; hook; end s1; call c3; withdraw c2; hold s1; wake; start s2; call c4; call c5; say; hold s1; commit s1; call c6; failed s1; withdraw c6; say; hook 1; call c7; hear; clock 10.1s; wake; wake; hear; wake; call c8; told s1; call c9; hold s1; clock 1m1s; hold s1; release s1; hold s1; failed s1; failed s1; failed s1; hook"},
		{379, false, "s2", "Wispr, tell me word9", 0, "clock 3m10s; clock 2s; hear; start s1; hear; wake; wake; call c1; hear; hook; wake; end s1; call c2; say; hold s1; commit s1; wake; withdraw c1; call c3; withdraw c3; call c4; hold s1; withdraw c4; start s2; clock 5s; call c5; call c6; clock 5s; call c7; withdraw c7; hold s1; wake; told s1; release s1; failed s1; failed s1; hook; hook"},
	} {
		t.Run(fmt.Sprintf("order %d", order.seed), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := bubbleRig(t, order.keeps, func(_ *LoopConfig, r *loopRig) { noSession(r) })
				var conv *fakeTalk
				var told []func()
				releases := map[string][]func(){}
				word, started := 0, 0
				for event := range strings.SplitSeq(order.events, "; ") {
					what, arg, _ := strings.Cut(event, " ")
					switch what {
					case "wake", "hear":
						word++
						r.hear(fmt.Sprintf(map[string]string{"wake": "Wispr, tell me word%d", "hear": "and word%d"}[what], word), true)
					case "say":
						word++
						speech := conv.nextSpeech()
						conv.send(TalkEvent{Kind: SpeechStarted, Speech: speech})
						conv.send(TalkEvent{Kind: Said, Text: fmt.Sprintf("answer%d.", word), Speech: speech})
						conv.send(TalkEvent{Kind: SpeechEnded, Speech: speech})
					case "call":
						conv.deliver(TalkEvent{Kind: Call, Call: tools.Call{ID: arg, Name: "dispatch_read", Args: json.RawMessage(`{}`)}})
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
