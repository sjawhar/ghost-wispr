package voice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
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

// toldByWake says "Wispr, go ahead" to c, which keeps its session, in a
// testing/synctest bubble, and returns what the wake told it.
func toldByWake(t *testing.T, r *loopRig, c *fakeTalk) *wakeTold {
	t.Helper()
	from := len(c.contextsNow())
	r.hear("Wispr, go ahead", true)
	synctest.Wait()
	told := &wakeTold{by: c}
	if i := slices.IndexFunc(c.contextsNow()[from:], func(s string) bool { return s != heldAnswerContext }); i >= 0 {
		told.text = c.contextsNow()[from+i]
	}
	told.read(t)
	return told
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
	if items, err := r.l.recordOfCall(&loopCall{talk: tk}, "sess-1")(ended); err == nil {
		t.Fatalf("a call's read that the held queue did not reach gave %d rows and no error", len(items))
	}
	release()
	items, err := r.l.recordOfCall(&loopCall{talk: tk}, "sess-1")(context.Background())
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
				toTheGapOfAMove(t, r, c, moves)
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

// toTheGapOfAMove has c say a late answer in two pieces, "Posted" and " XYZ",
// which a wake tells it, undecided, and then decide them: when moves, the first
// as heard in the voice's reply to the wake, which moves it to the reply's
// exchange, and the second unknown 100 ms later. It returns when the reply's
// exchange has written "Posted" and " XYZ" waits 100 ms more for its settle: a
// record between the two writes of a split row, which holds no held result.
func toTheGapOfAMove(t *testing.T, r *loopRig, c *fakeTalk, moves bool) {
	t.Helper()
	keys := sayUndecided(t, c, 735, "Posted", " XYZ")
	c.barrier(t)
	toldByWake(t, r, c).is(t, []string{"Posted XYZ"}, true) // control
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
	r.clock.Advance(loopSaidSettle - 100*time.Millisecond)
	synctest.Wait()
}

// unitDecisions is what the unit decided of the voice's words and did with
// them: the said rows of the record (exchange, speech, text, held, status), its
// held results, each answer ready with its answer sound (signalHeldLocked's
// answer_ready), LED 2's calls, and what the next "go ahead" told the voice,
// with whether it may have been in the middle of its last answer.
type unitDecisions struct {
	said, held, light, told []string
	ready                   int
	middle                  bool
}

// decisionsOf reads r's unitDecisions, the wake included, once the record has
// settled.
func decisionsOf(t *testing.T, r *loopRig, c *fakeTalk, light *fakeWaitingLight) unitDecisions {
	t.Helper()
	r.clock.Advance(loopSaidSettle)
	synctest.Wait()
	var d unitDecisions
	items := r.rec.all()
	SortVoiceItems(items)
	// Words that come after a call has read the record get a row of their own, so
	// the rows of one speech that were decided alike are one here.
	words := make(map[string]string)
	for i := range items {
		if it := &items[i]; it.Kind == "said" {
			words[fmt.Sprintf("exchange %d speech %d held %v %s", it.Exchange, it.Speech, it.Held, it.Status)] += it.Text
		}
	}
	for decided, text := range words {
		d.said = append(d.said, fmt.Sprintf("%s: %q", decided, text))
	}
	slices.Sort(d.said)
	d.held = storage.HeldResultTexts(items)
	d.ready = r.count("answer_ready")
	d.light = light.callsCopy()
	told := toldByWake(t, r, c)
	d.told, d.middle = told.results, told.unfinished
	return d
}

// TestAWisprStateCallChangesNothingTheUnitDecides fails if a wispr_state call,
// which first writes what the exchanges hold and have not written, changes what
// the unit decides of the voice's words or does with them (unitDecisions), from
// the same words with no call: a call while a late answer's pieces still come,
// before each way that answer is decided (it waits, the room heard it, unknown,
// or not at all, so that the next wake finds it undecided), a call while an
// answer already waits with its answer sound and LED 2, and a call between the
// two writes of a row that a decision split. In each case the call lists a held
// result, which its write put in the record or found there, and the run with no
// call ends with a result held, an answer sound and LED 2, or neither, as the
// case says (its controls). Each case logs the voice_record_updated notices of
// both runs. It fails when the call's read is changed to settle the voice's
// words as a close does, to announce a held result, or to put out LED 2.
func TestAWisprStateCallChangesNothingTheUnitDecides(t *testing.T) {
	runParallel(t)
	type scene func(t *testing.T, r *loopRig, c *fakeTalk, call func())
	piecesThen := func(outcome Outcome) scene {
		return func(t *testing.T, r *loopRig, c *fakeTalk, call func()) {
			keys := sayUndecided(t, c, 734, "Posted:", " XYZ-three")
			synctest.Wait()
			call()
			r.clock.Advance(100 * time.Millisecond)
			key := "undecided-734-last"
			if !c.send(TalkEvent{Kind: Said, Speech: 734, Fragment: key, Text: " seven."}) {
				t.Fatal("the loop did not take the last piece")
			}
			if outcome == 0 {
				return
			}
			for _, key := range append(keys, key) {
				if !c.send(TalkEvent{Kind: Delivered, Fragments: []string{key}, Outcome: outcome}) {
					t.Fatalf("the loop did not take the decision on %q", key)
				}
			}
		}
	}
	alreadyWaits := func(t *testing.T, r *loopRig, c *fakeTalk, call func()) {
		keys := sayUndecided(t, c, 734, "Posted:", " XYZ-three", " seven.")
		for _, key := range keys {
			if !c.send(TalkEvent{Kind: Delivered, Fragments: []string{key}, Outcome: OutcomeHeld}) {
				t.Fatalf("the loop did not take the decision on %q", key)
			}
		}
		r.clock.Advance(loopSaidSettle)
		synctest.Wait()
		if light, _ := r.l.cfg.Waiting.(*fakeWaitingLight); light == nil || !light.lit() || r.count("answer_ready") != 1 {
			t.Fatal("control: the answer does not wait with its answer sound and LED 2 before the call")
		}
		call()
	}
	inTheGapOfAMove := func(moves bool) scene {
		return func(t *testing.T, r *loopRig, c *fakeTalk, call func()) {
			toTheGapOfAMove(t, r, c, moves)
			call()
		}
	}
	const answer = "Posted: XYZ-three seven."
	for _, tc := range []struct {
		name string
		do   scene
		// The run with no call ends with these held results, answer sounds,
		// LED 2 lit or not, and a wake that says the voice may have been in the
		// middle of its last answer or not.
		held   []string
		ready  int
		lit    bool
		middle bool
	}{
		{"the pieces still come; then the answer waits", piecesThen(OutcomeHeld), []string{answer}, 1, true, false},
		{"the pieces still come; then the room heard them", piecesThen(OutcomeConfirmed), nil, 0, false, false},
		{"the pieces still come; then unknown", piecesThen(OutcomeUnknown), nil, 0, false, false},
		{"the pieces still come; undecided at the next wake", piecesThen(0), []string{answer}, 0, false, true},
		{"the answer already waits with its sound and LED 2", alreadyWaits, []string{answer}, 1, true, false},
		{"between the two writes of a split row", inTheGapOfAMove(true), []string{"XYZ"}, 1, true, false},
		{"a decision that moves no word", inTheGapOfAMove(false), []string{"XYZ"}, 1, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var decided [2]unitDecisions
			var notices [2]int
			for i, call := range []bool{false, true} {
				synctest.Test(t, func(t *testing.T) {
					r, c, functions := stateRig(t)
					light, ok := r.l.cfg.Waiting.(*fakeWaitingLight)
					if !ok {
						t.Fatalf("control: LED 2 is %T, want the fake", r.l.cfg.Waiting)
					}
					tc.do(t, r, c, func() {
						if !call {
							return
						}
						askState(t, c, "state")
						synctest.Wait()
						select {
						case id := <-functions.returned:
							if id != "state" {
								t.Fatalf("control: call %s returned, want the wispr_state call", id)
							}
						default:
							t.Fatal("control: the wispr_state call has not returned")
						}
						if _, listed := stateAnswer(t, c, "state"); len(listed) == 0 {
							t.Fatal("control: the wispr_state call lists no held result, so its write had nothing at stake")
						}
					})
					decided[i] = decisionsOf(t, r, c, light)
					for _, note := range r.notesNow() {
						if strings.HasPrefix(note, EventRecordUpdated+":") {
							notices[i]++
						}
					}
				})
			}
			d := decided[0]
			if lit := len(d.light) > 0 && d.light[len(d.light)-1] == "on"; !slices.Equal(d.held, tc.held) || d.ready != tc.ready || lit != tc.lit || d.middle != tc.middle {
				t.Fatalf("control: with no call the unit ends with %+v, want the held results %q, %d answer sounds, LED 2 lit %v, in the middle %v", d, tc.held, tc.ready, tc.lit, tc.middle)
			}
			if !reflect.DeepEqual(decided[0], decided[1]) {
				t.Fatalf("a wispr_state call changed what the unit decided:\nwith no call %+v\nwith a call  %+v", decided[0], decided[1])
			}
			t.Logf("voice_record_updated notices, the next wake's included: %d with no call, %d with a call (its own row and status are two)", notices[0], notices[1])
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
