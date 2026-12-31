package voice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// recordStore is the function set's store over the loop's record, as the unit
// gives both the one store. The transcript and the past meetings it reads are
// empty.
type recordStore struct{ Recorder }

func (recordStore) SegmentsBetween(string, time.Time, time.Time) ([]transcribe.Segment, error) {
	return nil, nil
}

func (recordStore) PastMeetings(string, int) ([]storage.PastMeeting, error) { return nil, nil }

type recordingState struct{}

func (recordingState) State() tools.WisprState {
	return tools.WisprState{Capture: "recording", Light: "red", Engine: "gptlive"}
}

// watchedTools is the unit's function set over store, and gives the ID of each
// call whose Run returned.
type watchedTools struct {
	*tools.Set
	returned chan string
}

func newWatchedTools(store Recorder) *watchedTools {
	return &watchedTools{Set: tools.New(&tools.Config{Store: recordStore{store}, State: recordingState{}}), returned: make(chan string, 8)}
}

//nolint:gocritic // hugeParam: Tools.Run's contract passes the call by value.
func (w *watchedTools) Run(ctx context.Context, c tools.Call) tools.Result {
	r := w.Set.Run(ctx, c)
	w.returned <- c.ID
	return r
}

// stateRig is lateAnswerRig on a voice that keeps its session, whose loop runs
// the unit's function set over the record, in a testing/synctest bubble.
func stateRig(t *testing.T) (*loopRig, *fakeTalk, *watchedTools) {
	t.Helper()
	var functions *watchedTools
	r, _, c := lateAnswerRigWith(t, true, func(cfg *LoopConfig, r *loopRig, rec *heldRecorder) {
		r.syncJournal = true // the bubble has to end
		functions = newWatchedTools(rec)
		cfg.Tools = functions
	})
	return r, c, functions
}

// askState has c call wispr_state, in the exchange open now.
func askState(t *testing.T, c *fakeTalk, id string) {
	t.Helper()
	if !c.send(TalkEvent{Kind: Call, Call: tools.Call{ID: id, Name: "wispr_state", Args: json.RawMessage(`{}`)}}) {
		t.Fatalf("the loop did not take call %s", id)
	}
}

// answerTo is what c was answered to call id, and whether it was answered.
func answerTo(c *fakeTalk, id string) (tools.Result, bool) {
	for _, a := range c.answersNow() {
		if a.callID == id {
			return a.result, true
		}
	}
	return tools.Result{}, false
}

// stateAnswer is what c was answered to wispr_state call id: whether it was
// answered, and the held results it lists. It fails the test on an answer that
// is not ok.
func stateAnswer(t *testing.T, c *fakeTalk, id string) (answered bool, held []string) {
	t.Helper()
	a, answered := answerTo(c, id)
	if !answered {
		return false, nil
	}
	if a.Status != tools.StatusOK {
		t.Fatalf("wispr_state answered %q: %s", a.Status, a.Output)
	}
	var out struct {
		HeldResults []string `json:"held_results"`
	}
	if err := json.Unmarshal([]byte(a.Output), &out); err != nil {
		t.Fatalf("wispr_state's answer %q: %v", a.Output, err)
	}
	return true, out.HeldResults
}

// failingReads is heldRecorder whose reads of the record fail while fail is set.
type failingReads struct {
	*heldRecorder
	fail atomic.Bool
}

func (f *failingReads) VoiceItems(sessionID string) ([]storage.VoiceItem, error) {
	if f.fail.Load() {
		return nil, errors.New("store unavailable")
	}
	return f.heldRecorder.VoiceItems(sessionID)
}

// TestWisprStateSaysWhenTheQueuedReadFails fails if wispr_state answers when its
// read of the record in the loop's queue fails as if it had read: it says that
// it could not read, not that nothing is held. Its control is the same read that
// does not fail.
func TestWisprStateSaysWhenTheQueuedReadFails(t *testing.T) {
	runParallel(t)
	const answer = "Posted: XYZ-three seven."
	for _, fail := range []bool{true, false} {
		t.Run(fmt.Sprintf("the read fails: %v", fail), func(t *testing.T) {
			var rec *failingReads
			r, _, c := lateAnswerRigWith(t, true, func(cfg *LoopConfig, _ *loopRig, held *heldRecorder) {
				rec = &failingReads{heldRecorder: held}
				cfg.Recorder = rec
				cfg.Tools = newWatchedTools(rec)
			})
			sayUndecided(t, c, 733, answer)
			goAhead(t, r, c, true).is(t, []string{answer}, true) // control: the record holds it
			rec.fail.Store(fail)
			askState(t, c, "state")
			var result tools.Result
			eventually(t, "the answer to wispr_state", func() bool {
				var answered bool
				result, answered = answerTo(c, "state")
				return answered
			})
			want := tools.StatusOK
			if fail {
				want = tools.StatusError
			}
			if result.Status != want {
				t.Fatalf("wispr_state answered %q: %s; want %q", result.Status, result.Output, want)
			}
			if !fail {
				if _, held := stateAnswer(t, c, "state"); !slices.Equal(held, []string{answer}) {
					t.Fatalf("control: wispr_state lists the held results %q, want %q", held, answer)
				}
			}
		})
	}
}

// TestWisprStateReadsTheRecordAfterTheWakesWrites fails if wispr_state reads the
// record outside the loop's queue of writes: a call that comes while a slow store
// holds the queue still, with the writes of a wake in it, lists no held result,
// though the wake then tells the voice of the late answer that waits, before the
// voice gets that answer. Its control is the same call once the queue has run.
func TestWisprStateReadsTheRecordAfterTheWakesWrites(t *testing.T) {
	runParallel(t)
	const answer = "Posted: XYZ-three seven."
	for _, tc := range []struct {
		name    string
		stalled bool
	}{
		{"the wake's writes wait in the queue", true},
		{"control: the queue has run", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, c, _ := stateRig(t)
				sayUndecided(t, c, 731, "Posted:", " XYZ-three", " seven.") // each waits loopSaidSettle, which the clock never passes
				c.barrier(t)
				from := len(c.contextsNow())
				release := holdQueue(r) // a slow store: what is queued from now on waits
				defer release()
				r.hear("Wispr, go ahead", true) // it queues the pieces' writes, and its read of the record behind them
				synctest.Wait()
				if !tc.stalled {
					release()
					synctest.Wait()
				}
				askState(t, c, "state")
				synctest.Wait() // as far as the call runs before the queue does
				release()
				synctest.Wait()
				told := &wakeTold{by: c}
				if i := slices.IndexFunc(c.contextsNow()[from:], func(s string) bool { return s != heldAnswerContext }); i >= 0 {
					told.text = c.contextsNow()[from+i]
				}
				told.read(t)
				told.is(t, []string{answer}, true) // control: what the wake tells the voice
				answered, held := stateAnswer(t, c, "state")
				if !answered {
					t.Fatal("wispr_state was not answered once the queue ran")
				}
				if !slices.Equal(held, []string{answer}) {
					t.Fatalf("wispr_state lists the held results %q, want %q, which the wake told the voice", held, answer)
				}
			})
		})
	}
}

// TestWisprStateWaitsForTheQueueOnlyWhileItsCallRuns fails if wispr_state, which
// waits for its read behind a queue that a slow store holds still, does not
// return once its call ends: the voice withdraws the call, its session ends, or
// the unit stops. It also fails if the loop answers such a call. Its control is
// the queue moving on: the call is answered. (That a read that did not run
// gives an error is TestACallsReadThatDidNotRunIsAnError.)
func TestWisprStateWaitsForTheQueueOnlyWhileItsCallRuns(t *testing.T) {
	runParallel(t)
	for _, end := range []string{"the voice withdraws the call", "the voice's session ends", "the unit stops", "control: the queue moves on"} {
		t.Run(end, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, c, functions := stateRig(t)
				sayUndecided(t, c, 732, "Posted:", " XYZ-three", " seven.")
				c.barrier(t)
				release := holdQueue(r)
				defer release()
				r.hear("Wispr, go ahead", true)
				askState(t, c, "state")
				synctest.Wait()
				select {
				case id := <-functions.returned:
					t.Fatalf("wispr_state call %s returned while the writes before it wait in the queue", id)
				default:
				}
				switch end {
				case "the voice withdraws the call":
					c.send(TalkEvent{Kind: Cancelled, CallID: "state"})
				case "the voice's session ends":
					c.send(TalkEvent{Kind: Closed})
				case "the unit stops":
					r.l.Close() // it waits loopCloseWait of the bubble's clock for the held queue
				default:
					release()
				}
				synctest.Wait()
				select {
				case <-functions.returned:
				default:
					t.Fatalf("%s, and wispr_state still waits for the queue", end)
				}
				release()
				synctest.Wait()
				answered, held := stateAnswer(t, c, "state")
				if want := end == "control: the queue moves on"; answered != want {
					t.Fatalf("%s: wispr_state was answered: %v (held results %q), want %v", end, answered, held, want)
				}
			})
		})
	}
}

// TestACallsReadThatDidNotRunIsAnError fails if a function call's read of the
// record (recordOfCall) gives no error when its context ends before the write
// queue reaches it: wispr_state would list no held result for a read that did
// not happen. Its control is the same read once the queue runs: the record's
// rows, and no error.
func TestACallsReadThatDidNotRunIsAnError(t *testing.T) {
	runParallel(t)
	const answer = "Posted: XYZ-three seven."
	r, _, c := lateAnswerRig(t, true)
	sayUndecided(t, c, 736, answer)
	c.barrier(t)
	tk := r.talkOf(t, c)
	release := holdQueue(r)
	defer release()
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if items, err := r.l.recordOfCall(tk, "sess-1")(ended); err == nil {
		t.Fatalf("a call's read that the held queue did not reach gave %d rows and no error", len(items))
	}
	release()
	items, err := r.l.recordOfCall(tk, "sess-1")(context.Background())
	if held := storage.HeldResultTexts(items); err != nil || !slices.Equal(held, []string{answer}) {
		t.Fatalf("control: the read once the queue runs gave the results %q and the error %v, want %q and none", held, err, answer)
	}
}

// TestWisprStateListsWhatAWakeWouldTell fails if wispr_state reads the record
// without first writing what the exchanges hold and have not written, as a wake
// does before it reads: it lists no held result for a late answer that the voice
// is still saying, whose pieces each wait loopSaidSettle; and none after a wake
// told the voice an answer, when a decision moved the answer's first word, which
// the room heard, to the exchange of the voice's reply, and the call reads
// between that exchange's write and the answer's own. Its controls are the
// pieces written before the call, and the same decision with no move.
func TestWisprStateListsWhatAWakeWouldTell(t *testing.T) {
	runParallel(t)
	for _, settled := range []bool{false, true} {
		name := "the late answer is still being said"
		if settled {
			name = "control: its pieces settled before the call"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const answer = "Posted: XYZ-three seven."
				r, c, _ := stateRig(t)
				sayUndecided(t, c, 734, "Posted:", " XYZ-three", " seven.")
				c.barrier(t)
				if settled {
					r.clock.Advance(loopSaidSettle)
					drainRecord(t, r)
				}
				if held := storage.HeldResultTexts(r.rec.all()); (len(held) > 0) != settled {
					t.Fatalf("control: the record holds the results %q before the call", held)
				}
				askState(t, c, "state")
				synctest.Wait()
				if _, held := stateAnswer(t, c, "state"); !slices.Equal(held, []string{answer}) {
					t.Fatalf("wispr_state lists the held results %q, want %q, which a wake would tell", held, answer)
				}
			})
		})
	}
	for _, moves := range []bool{true, false} {
		name := "a decision after the wake moves the first word"
		if !moves {
			name = "control: the decision moves no word"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, c, _ := stateRig(t)
				keys := sayUndecided(t, c, 735, "Posted", " XYZ")
				c.barrier(t)
				from := len(c.contextsNow())
				r.hear("Wispr, go ahead", true)
				synctest.Wait() // the wake has written "Posted XYZ" and told the voice
				told := &wakeTold{by: c}
				if i := slices.IndexFunc(c.contextsNow()[from:], func(s string) bool { return s != heldAnswerContext }); i >= 0 {
					told.text = c.contextsNow()[from+i]
				}
				told.read(t)
				told.is(t, []string{"Posted XYZ"}, true) // control
				send := func(ev TalkEvent) {
					t.Helper()
					if !c.send(ev) {
						t.Fatalf("control: the loop did not take %+v", ev)
					}
				}
				const reply = 800 // the voice's reply to the wake, in exchange 2
				send(TalkEvent{Kind: SpeechStarted, Speech: reply, At: r.clock.Now()})
				owner := uint64(0)
				if moves {
					owner = reply
				}
				send(TalkEvent{Kind: Delivered, Speech: owner, Fragments: keys[:1], Outcome: OutcomeConfirmed})
				r.clock.Advance(100 * time.Millisecond)
				send(TalkEvent{Kind: Delivered, Fragments: keys[1:], Outcome: OutcomeUnknown})
				r.clock.Advance(loopSaidSettle - 100*time.Millisecond) // the reply's exchange writes "Posted"; " XYZ" waits 100 ms more
				synctest.Wait()
				if held := storage.HeldResultTexts(r.rec.all()); (len(held) == 0) != moves {
					t.Fatalf("control: the record holds the results %q before the call; between the two writes of a move it holds none", held)
				}
				askState(t, c, "state")
				synctest.Wait()
				_, held := stateAnswer(t, c, "state")
				if before, after := []string{"Posted XYZ"}, []string{"XYZ"}; !slices.Equal(held, before) && !slices.Equal(held, after) {
					t.Fatalf("wispr_state lists the held results %q, want the record before both writes %q or after both %q", held, before, after)
				}
			})
		})
	}
}

// TestWisprStateOfALoopWithNoRecorderReadsItsStore fails if wispr_state of a loop
// with no recorder lists no held result though its own store holds one, or waits
// for the loop's queue of writes, which writes no record: it reads its store at
// once, as before.
func TestWisprStateOfALoopWithNoRecorderReadsItsStore(t *testing.T) {
	runParallel(t)
	const result = "The bridge is ready."
	var functions *watchedTools
	r := newLoopRig(t, true, func(cfg *LoopConfig, r *loopRig) {
		cfg.Recorder = nil
		store := &heldRecorder{fakeLoopRecorder: r.rec}
		if _, _, err := store.AddVoiceItem(storage.VoiceItem{SessionID: "sess-1", Kind: "said", Text: result, Status: storage.VoiceDeliveryHeld, Held: true, At: loopBase}); err != nil {
			t.Fatal(err)
		}
		if held := storage.HeldResultTexts(r.rec.all()); !slices.Equal(held, []string{result}) {
			t.Fatalf("control: the store holds the results %q, want %q", held, result)
		}
		functions = newWatchedTools(store)
		cfg.Tools = functions
	})
	c := r.wake("what is held?")
	c.toldAtOpen(t)
	defer holdQueue(r)()
	askState(t, c, "state")
	var held []string
	eventually(t, "the answer to wispr_state while the loop's queue is held", func() bool {
		var answered bool
		answered, held = stateAnswer(t, c, "state")
		return answered
	})
	if !slices.Equal(held, []string{result}) {
		t.Fatalf("wispr_state lists the held results %q, want %q, which its store holds", held, result)
	}
}
