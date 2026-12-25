package voice

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

var errDeliveryWrite = errors.New("injected delivery write failure")

// failingDeliveryRecorder fails the first failures delivery decisions after
// arm, and holds every decision while block is set. Every other recorder
// call, and each later decision, reaches the fake recorder unchanged.
type failingDeliveryRecorder struct {
	*fakeLoopRecorder

	mu       sync.Mutex
	armed    bool
	fail     int
	failed   int
	calls    []string
	release  chan struct{}
	entered  chan struct{}
	blocking bool
}

func (r *failingDeliveryRecorder) arm(failures int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.armed, r.fail = true, failures
}

// block holds each decision until the returned release runs; entered closes
// once the first one waits.
func (r *failingDeliveryRecorder) block() (entered <-chan struct{}, release func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.blocking, r.release, r.entered = true, make(chan struct{}), make(chan struct{})
	return r.entered, sync.OnceFunc(func() { close(r.release) })
}

func (r *failingDeliveryRecorder) SetVoiceDelivery(id int64, text, status string, held bool, exchange int, speech uint64, from, to time.Time) (bool, error) {
	r.mu.Lock()
	r.calls = append(r.calls, status)
	fail := r.armed && r.failed < r.fail
	if fail {
		r.failed++
	}
	var release chan struct{}
	if r.blocking {
		release = r.release
		select {
		case <-r.entered:
		default:
			close(r.entered)
		}
	}
	r.mu.Unlock()
	if release != nil {
		<-release
	}
	if fail {
		return false, errDeliveryWrite
	}
	return r.fakeLoopRecorder.SetVoiceDelivery(id, text, status, held, exchange, speech, from, to)
}

func (r *failingDeliveryRecorder) decisions() (statuses []string, failed int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls), r.failed
}

func onlySaidRow(t *testing.T, rec *fakeLoopRecorder) storage.VoiceItem {
	t.Helper()
	rows := rec.rows("said")
	if len(rows) != 1 {
		t.Fatalf("said rows = %+v, want exactly one", rows)
	}
	return rows[0]
}

func waitClosed(t *testing.T, what string, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(testWait):
		t.Fatalf("%s did not close", what)
	}
}

// TestAClosingDeliveryMovesToItsFinalOwnersExchange fails unless a fragment
// said in exchange 1 and confirmed under a final owner that started in
// exchange 2 moves to exchange 2 and its heard span, when the loop reader took
// the owner's SpeechStarted before a stop closed the talk but handled it only
// after (Sol's fifth review of #274). Control: the same start handled before
// the stop.
func TestAClosingDeliveryMovesToItsFinalOwnersExchange(t *testing.T) {
	for _, tc := range []struct {
		name             string
		startBeforeClose bool
	}{
		{name: "control: start handled before the stop", startBeforeClose: true},
		{name: "start taken before the stop, handled while closing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			r.voice.lingers = true
			c := r.wake("first question")
			t.Cleanup(c.endEvents)
			c.setPending(1)
			r.l.mu.Lock()
			tk := r.l.ex.talk
			r.l.mu.Unlock()
			if !c.send(TalkEvent{Kind: Said, Speech: 11, Fragment: "answer", Text: "The answer."}) ||
				!c.send(TalkEvent{Kind: SpeechEnded, Speech: 11}) {
				t.Fatal("control: the loop did not take the provisional fragment and its speech end")
			}
			r.quietPastWork()
			drainRecord(t, r)
			original := onlySaidRow(t, r.rec)
			if original.Status != storage.VoiceDeliveryPending || original.Exchange != 1 || original.HeardFrom == nil || original.HeardTo == nil {
				t.Fatalf("control: original row = %+v, want pending in exchange 1 with a heard span", original)
			}
			r.hear("Wispr, another question", true)
			eventually(t, "second exchange", r.exchangeOpen)
			r.l.mu.Lock()
			ex2 := r.l.ex
			if ex2 == nil || ex2.talk != tk {
				r.l.mu.Unlock()
				t.Fatalf("control: second exchange = %+v, want one on the kept talk", ex2)
			}
			wantExchange, wantFrom, wantTo := ex2.n, ex2.heardFrom, ex2.heardTo
			startAt := r.clock.Now()
			r.l.mu.Unlock()
			if wantExchange != 2 || wantFrom.IsZero() || wantTo.IsZero() || wantFrom.Equal(*original.HeardFrom) && wantTo.Equal(*original.HeardTo) {
				t.Fatalf("control: second exchange %d from %v to %v; original span %v to %v", wantExchange, wantFrom, wantTo, *original.HeardFrom, *original.HeardTo)
			}
			releaseClose := c.gate(func(g chan struct{}) { c.closeGate = g })
			t.Cleanup(releaseClose)
			start := TalkEvent{Kind: SpeechStarted, Speech: 12, At: startAt}
			if tc.startBeforeClose {
				if !c.send(start) {
					t.Fatal("control: the loop did not take the final owner's start")
				}
				r.l.Stop("button")
			} else {
				// Stop's body, split at its lock: the reader has taken start and
				// waits for this lock while consent closes the talk. The reader
				// takes start only once it has handled the event before, which
				// takes this lock too: offer it while holding the lock, and let
				// go of the lock between offers until the reader takes it.
				r.l.cfg.Tap.Reset()
				taken := false
				for deadline := time.Now().Add(testWait); !taken; {
					r.l.mu.Lock()
					if taken = c.offer(start, 10*time.Millisecond); !taken {
						r.l.mu.Unlock()
						if time.Now().After(deadline) {
							t.Fatal("the loop reader did not take the final owner's start")
						}
						time.Sleep(time.Millisecond)
					}
				}
				r.l.consentLocked("button", true)
				r.l.unlock()
			}
			if !c.send(TalkEvent{Kind: Delivered, Speech: 12, Fragments: []string{"answer"}, Outcome: OutcomeConfirmed}) {
				t.Fatal("the loop did not take the final delivery")
			}
			r.l.mu.Lock()
			closing := tk.closing
			r.l.mu.Unlock()
			if !closing {
				t.Fatal("control: the delivery was not handled while the talk was closing")
			}
			c.endEvents()
			waitClosed(t, "the talk's event reader", tk.eventsDone)
			if c.isClosed() {
				t.Fatal("control: the close gate expired before the events ended")
			}
			releaseClose()
			waitClosed(t, "the talk", tk.gone)
			drainRecord(t, r)
			got := onlySaidRow(t, r.rec)
			if got.ID != original.ID || got.Status != "" || got.Exchange != wantExchange || got.HeardFrom == nil || got.HeardTo == nil ||
				!got.HeardFrom.Equal(wantFrom) || !got.HeardTo.Equal(wantTo) {
				t.Fatalf("final row = %+v; want row %d confirmed in exchange %d from %v to %v", got, original.ID, wantExchange, wantFrom, wantTo)
			}
		})
	}
}

// TestAFailedDeliveryWriteIsRetriedBeforeTheConversationEnds fails if a
// decision write that fails leaves its row pending once the conversation is
// gone (Sol's fifth review of #274): one failure is retried and the row is
// held; two failures mark it unknown at its own exchange. Control: with no
// failure the row is held after one write.
func TestAFailedDeliveryWriteIsRetriedBeforeTheConversationEnds(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failures int
		want     string
		writes   []string
	}{
		{name: "control: no failure", want: storage.VoiceDeliveryHeld, writes: []string{storage.VoiceDeliveryHeld}},
		{name: "one failure", failures: 1, want: storage.VoiceDeliveryHeld, writes: []string{storage.VoiceDeliveryHeld, storage.VoiceDeliveryHeld}},
		{name: "two failures", failures: 2, want: storage.VoiceDeliveryUnknown,
			writes: []string{storage.VoiceDeliveryHeld, storage.VoiceDeliveryHeld, storage.VoiceDeliveryUnknown}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rec *failingDeliveryRecorder
			r := newLoopRig(t, true, func(cfg *LoopConfig, rig *loopRig) {
				rec = &failingDeliveryRecorder{fakeLoopRecorder: rig.rec}
				cfg.Recorder = rec
			})
			c := r.wake("what happened?")
			c.setPending(1)
			r.l.mu.Lock()
			tk := r.l.ex.talk
			r.l.mu.Unlock()
			if !c.send(TalkEvent{Kind: Said, Speech: 11, Fragment: "answer", Text: "A held answer."}) ||
				!c.send(TalkEvent{Kind: SpeechEnded, Speech: 11}) {
				t.Fatal("control: the loop did not take the provisional fragment and its speech end")
			}
			r.quietPastWork()
			drainRecord(t, r)
			original := onlySaidRow(t, r.rec)
			if original.Status != storage.VoiceDeliveryPending || original.Exchange != 1 {
				t.Fatalf("control: persisted row = %+v, want the pending answer in exchange 1", original)
			}
			rec.arm(tc.failures)
			if !c.send(TalkEvent{Kind: Delivered, Speech: 11, Fragments: []string{"answer"}, Outcome: OutcomeHeld}) {
				t.Fatal("the loop did not take the held delivery")
			}
			r.clock.Advance(loopSaidSettle)
			c.endEvents()
			waitClosed(t, "the talk's event reader", tk.eventsDone)
			waitClosed(t, "the talk", tk.gone)
			drainRecord(t, r)
			writes, failed := rec.decisions()
			if failed != tc.failures || !slices.Equal(writes, tc.writes) {
				t.Fatalf("decision writes %q with %d failures; want %q with %d", writes, failed, tc.writes, tc.failures)
			}
			if tc.failures > 0 && !slices.ContainsFunc(r.logsNow(), func(line string) bool { return strings.Contains(line, errDeliveryWrite.Error()) }) {
				t.Fatalf("the failed write was not logged: %q", r.logsNow())
			}
			got := onlySaidRow(t, r.rec)
			if got.ID != original.ID || got.Status != tc.want || got.Exchange != 1 || got.Held != (tc.want == storage.VoiceDeliveryHeld) {
				t.Fatalf("after the conversation ended, row = %+v; want row %d %q in exchange 1", got, original.ID, tc.want)
			}
		})
	}
}

// TestAFinishedConversationLogsDeliverySettledAfterItsRows fails unless the
// timing line delivery_settled, which the acceptance driver waits for before
// it judges a closed conversation's delivery rows, comes only once every row
// decision of that conversation is written: a decision held in the recorder
// holds the line back.
func TestAFinishedConversationLogsDeliverySettledAfterItsRows(t *testing.T) {
	var rec *failingDeliveryRecorder
	r := newLoopRig(t, true, func(cfg *LoopConfig, rig *loopRig) {
		rec = &failingDeliveryRecorder{fakeLoopRecorder: rig.rec}
		cfg.Recorder = rec
	})
	c := r.wake("what happened?")
	c.setPending(1)
	r.l.mu.Lock()
	tk := r.l.ex.talk
	sessionID := r.l.ex.sessionID
	r.l.mu.Unlock()
	if !c.send(TalkEvent{Kind: Said, Speech: 11, Fragment: "answer", Text: "A held answer."}) ||
		!c.send(TalkEvent{Kind: SpeechEnded, Speech: 11}) {
		t.Fatal("control: the loop did not take the provisional fragment and its speech end")
	}
	r.quietPastWork()
	drainRecord(t, r)
	entered, release := rec.block()
	t.Cleanup(release)
	settled := func() bool {
		return slices.ContainsFunc(r.timingLines(), func(line timingLine) bool {
			return line.event == "delivery_settled" && line.sessionID == sessionID
		})
	}
	if settled() {
		t.Fatal("control: delivery_settled came while the conversation was open")
	}
	if !c.send(TalkEvent{Kind: Delivered, Speech: 11, Fragments: []string{"answer"}, Outcome: OutcomeHeld}) {
		t.Fatal("the loop did not take the held delivery")
	}
	r.clock.Advance(loopSaidSettle)
	c.endEvents()
	waitClosed(t, "the talk's event reader", tk.eventsDone)
	waitClosed(t, "the held decision write", entered)
	time.Sleep(50 * time.Millisecond)
	if settled() {
		t.Fatal("delivery_settled came while the conversation's decision was still being written")
	}
	release()
	eventually(t, "delivery_settled after the decision", settled)
	if got := onlySaidRow(t, r.rec); got.Status != storage.VoiceDeliveryHeld {
		t.Fatalf("row = %+v when delivery_settled came, want held", got)
	}
}
