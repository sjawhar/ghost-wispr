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

// TestAWakeInTheNextRecordingGetsItsOwnExchangeWhileADeleteHoldsACall fails if a wake
// in the next recording joins an exchange that only a call held by a delete keeps
// open (HoldCalls): its question is then refused with that call. The loop is not told
// yet that the recording of the held call ended. A voice can count the held call as
// its pending work. Other words of the next recording join the old exchange, as those
// of any open one do, and do not let the wake in.
func TestAWakeInTheNextRecordingGetsItsOwnExchangeWhileADeleteHoldsACall(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		for _, pending := range []int{0, 1} {
			for _, words := range []bool{false, true} {
				for _, deleted := range []bool{true, false} {
					t.Run(fmt.Sprintf("%s/%d pending/words before the wake %v/the delete succeeds %v", lc.name, pending, words, deleted), func(t *testing.T) {
						synctest.Test(t, func(t *testing.T) {
							r := bubbleRig(t, lc.keeps, nil)
							c := r.wake("what is happening?")
							c.barrier(t)
							release := r.l.HoldCalls([]string{"sess-1"})
							c.call(t, "c1", time.Time{})
							c.setPending(pending)
							r.setSession("sess-2")
							passSeconds(r, 11)
							if words {
								r.hear("and so on", true)
								passSeconds(r, 5)
							}
							next := r.wake("what is next?")
							next.call(t, "c2", time.Time{})
							synctest.Wait()
							if runs := r.tools.runsNow(); len(runs) != 1 || runs[0].SessionID != "sess-2" || runs[0].Heard != "Wispr, what is next?" {
								t.Errorf("during the delete the functions %+v ran, want the next recording's", runs)
							}
							c.setPending(0)
							if deleted {
								r.l.SessionsDeleted([]string{"sess-1"})
							}
							release()
							synctest.Wait()
							want := 1
							if !deleted && !lc.keeps { // the wake closes a kept conversation, and its held call with it
								want = 2
							}
							if runs := r.tools.runsNow(); len(runs) != want {
								t.Errorf("after the delete the functions %+v had run, want %d", runs, want)
							}
							drainRecord(t, r)
							want1 := "Wispr, what is happening?"
							if words {
								want1 += " and so on"
							}
							var heard []string // what the exchange of the held call heard: it ended at the wake
							for _, row := range r.rec.rows("heard") {
								if row.SessionID == "sess-1" {
									heard = append(heard, row.Text)
								}
							}
							if !slices.Equal(heard, []string{want1}) {
								t.Errorf("the record of the held call's exchange heard %q, want %q", heard, want1)
							}
						})
					})
				}
			}
		}
	}
}

// TestAFollowUpJoinsTheExchangeOfAHeldCall fails if a follow-up with no wake word, in
// the same recording, is lost because a delete held the call before it past the quiet
// of their exchange: the function that runs for it then gets its words, and the record
// has them. The follow-up comes after the held call was answered, or during the hold.
func TestAFollowUpJoinsTheExchangeOfAHeldCall(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		for _, during := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/during the hold %v", lc.name, during), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r := bubbleRig(t, lc.keeps, nil)
					c := r.wake("what is happening?")
					c.barrier(t)
					passSeconds(r, 9)
					release := r.l.HoldCalls([]string{"sess-1"})
					c.call(t, "c1", time.Time{})
					passSeconds(r, 2) // the quiet runs out
					if !during {
						release()
						synctest.Wait()
						speech := c.nextSpeech()
						c.send(TalkEvent{Kind: SpeechStarted, Speech: speech})
						c.send(TalkEvent{Kind: Said, Text: "All is well.", Speech: speech})
						c.send(TalkEvent{Kind: SpeechEnded, Speech: speech})
					}
					passSeconds(r, 3)
					r.hear("and tomorrow?", true)
					c.call(t, "c2", time.Time{})
					if during {
						release()
					}
					synctest.Wait()
					want := "Wispr, what is happening? and tomorrow?"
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

// TestAWakeBetweenRecordingsAfterAHold checks a wake after the recording of a held
// call ended, which the loop is not told yet, and before the next one starts. While the
// delete holds the call, or once the recording is deleted, the wake opens an exchange
// for the next recording. After a failed delete the exchange goes on with the call's
// answer, and the wake joins it.
func TestAWakeBetweenRecordingsAfterAHold(t *testing.T) {
	runParallel(t)
	const (
		held    = "during the hold"
		deleted = "after the delete"
		failed  = "after a delete that failed"
	)
	for _, lc := range lifecycles {
		for _, when := range []string{held, deleted, failed} {
			t.Run(lc.name+"/"+when, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r := bubbleRig(t, lc.keeps, nil)
					c := r.wake("what is happening?")
					c.barrier(t)
					release := r.l.HoldCalls([]string{"sess-1"})
					c.call(t, "c1", time.Time{})
					passSeconds(r, 11)
					r.setSession("")
					if when == deleted {
						r.l.SessionsDeleted([]string{"sess-1"})
					}
					if when != held {
						release()
						passSeconds(r, 2)
					}
					before := len(r.tools.runsNow())
					next, want := c, "sess-1"
					if when == failed {
						r.hear("Wispr, what is next?", true)
					} else {
						next, want = r.wake("what is next?"), "sess-2"
						r.setSession("sess-2")
					}
					next.call(t, "c2", time.Time{})
					synctest.Wait()
					if runs := r.tools.runsNow()[before:]; len(runs) != 1 || runs[0].SessionID != want {
						t.Errorf("the functions %+v ran for the wake, want one of %s", runs, want)
					}
					if when == held {
						release()
					}
				})
			})
		}
	}
}

// TestTheQuietCountsFromTheEndOfAHold fails if an exchange that a held call kept open
// ends before the voice had the quiet to speak the call's answer, once the delete
// failed and the function ran, or if it stays open much longer than that: also when
// the voice spoke during the hold.
func TestTheQuietCountsFromTheEndOfAHold(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		for _, speaks := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/the voice speaks during the hold %v", lc.name, speaks), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r := bubbleRig(t, lc.keeps, nil)
					c := r.wake("what is happening?")
					c.barrier(t)
					release := r.l.HoldCalls([]string{"sess-1"})
					c.call(t, "c1", time.Time{})
					passSeconds(r, 11)
					if speaks {
						speech := c.nextSpeech()
						c.send(TalkEvent{Kind: SpeechStarted, Speech: speech})
						c.send(TalkEvent{Kind: Said, Text: "One moment.", Speech: speech})
						c.send(TalkEvent{Kind: SpeechEnded, Speech: speech})
					}
					passSeconds(r, 1)
					if runs := r.tools.runsNow(); len(runs) != 0 || !r.exchangeOpen() {
						t.Fatalf("control: during the hold the functions %+v ran, and the exchange is open: %v", runs, r.exchangeOpen())
					}
					release()
					passSeconds(r, 8)
					if runs := r.tools.runsNow(); len(runs) != 1 || !r.exchangeOpen() {
						t.Errorf("8 s after the hold the functions %+v had run, and the exchange is open: %v; want the held call's, and true", runs, r.exchangeOpen())
					}
					passSeconds(r, 4)
					if r.exchangeOpen() {
						t.Error("12 s after the hold the exchange is still open")
					}
				})
			})
		}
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
		next, heard string // the next recording, and what the record says that its exchange heard
		runs        int    // its functions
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
				if len(heard) != 1 || heard[0] != order.heard || ran != order.runs {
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
