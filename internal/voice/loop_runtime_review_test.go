package voice

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

func TestCloseTriggersDrainAcceptedFunctionAnswers(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name  string
		keeps bool
		close func(*loopRig)
	}{
		// A kept conversation still in its exchange runs on past its meeting's
		// end to answer its calls; one out of its exchange closes at the end.
		{"recording ended", true, func(r *loopRig) { r.quietPastWork(); r.endSession() }},
		{"another voice", true, func(r *loopRig) {
			r.quietPastWork()
			r.voice = newFakeTalkVoice(true)
			r.hear("Wispr, and what is the budget?", true)
		}},
	} {
		for _, started := range []bool{false, true} {
			t.Run(tc.name+"/"+answerPhase(started), func(t *testing.T) {
				r := newLoopRig(t, tc.keeps, nil)
				c, tk, release := queueCloseAnswers(t, r, started)
				tc.close(r)
				waitTalkClosing(t, tk)
				if c.isClosed() {
					t.Error("graceful close overtook its operation queue")
				}
				release()
				eventually(t, "conversation closed after delivery", c.isClosed)
				drainRecord(t, r)
				answers := c.deliveredAnswersNow()
				if len(answers) != 1 || answers[0].callID != "accepted" || answers[0].result.Status != tools.StatusOK {
					t.Errorf("completed deliveries = %+v, want accepted success only", answers)
				}
				c.wantAsked(t, 1)
				rows := r.rec.rows("call")
				if len(rows) != 2 || rows[0].Status != "ok" || rows[1].Status != rowDropped {
					t.Errorf("close statuses = %+v, want accepted=ok pending=dropped", rows)
				}
				if tc.name == "another voice" {
					next := r.waitOpen()
					next.barrier(t)
				}
			})
		}
	}
}

func TestClosingQueueStillSuppressesWithdrawnFunctionAnswers(t *testing.T) {
	runParallel(t)
	for _, action := range []struct {
		name   string
		status string
		run    func(*loopRig, *fakeTalk)
	}{
		{"cancelled", "cancelled", func(_ *loopRig, c *fakeTalk) {
			c.send(TalkEvent{Kind: Cancelled, CallID: "accepted"})
		}},
		{"deleted", "refused", func(r *loopRig, _ *fakeTalk) { r.l.SegmentsDeleted("sess-1", allSpans) }},
		{"consent", "refused", func(r *loopRig, _ *fakeTalk) { r.closeGate() }},
		{"off", "dropped", func(r *loopRig, _ *fakeTalk) { r.setEnabled(false) }},
	} {
		for _, started := range []bool{false, true} {
			t.Run(action.name+"/"+answerPhase(started), func(t *testing.T) {
				r := newLoopRig(t, true, nil)
				c, tk, release := queueCloseAnswers(t, r, started)
				r.quietPastWork() // out of its exchange: the end closes it
				r.endSession()
				waitTalkClosing(t, tk)
				action.run(r, c)
				eventually(t, "withdrawal recorded before releasing delivery", func() bool {
					rows := r.rec.rows("call")
					return len(rows) == 2 && rows[0].Status == action.status
				})
				if started {
					c.waitAnswerDone(t)
				}
				release()
				eventually(t, "withdrawn conversation closed", c.isClosed)
				drainRecord(t, r)
				if answers := c.deliveredAnswersNow(); len(answers) != 0 {
					t.Errorf("%s answer delivered: %+v", action.name, answers)
				}
				if started {
					c.wantAsked(t, 1)
				} else {
					c.wantAsked(t, 0)
				}
				if rows := r.rec.rows("call"); len(rows) != 2 || rows[0].Status != action.status || rows[1].Status != rowDropped {
					t.Errorf("withdrawn statuses = %+v, want accepted=%s pending=dropped", rows, action.status)
				}
			})
		}
	}
}

func TestDeletionCloseRefusesQueuedFunctionAnswers(t *testing.T) {
	runParallel(t)
	for _, immediate := range []bool{false, true} {
		name := "drained"
		if immediate {
			name = "immediate"
		}
		t.Run(name, func(t *testing.T) {
			r := newLoopRig(t, !immediate, nil)
			c := r.wake("what is happening?")
			c.barrier(t)
			entered, gate := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			defer release()
			r.l.mu.Lock()
			tk := r.l.ex.talk
			tk.ops.push(func() { close(entered); <-gate })
			r.l.mu.Unlock()
			<-entered
			c.call(t, "erased", time.Time{})
			r.tools.waitRun(t)
			eventually(t, "successful result queued", func() bool {
				rows := r.rec.rows("call")
				return len(rows) == 1 && rows[0].Status == "ok"
			})
			r.l.SegmentsDeleted("sess-1", allSpans)
			if !immediate {
				r.quietPastWork()
			}
			release()
			eventually(t, "deleted conversation closed", c.isClosed)
			answers := c.answersNow()
			if len(answers) != 1 || answers[0].callID != "erased" || answers[0].result.Status != tools.StatusRefused {
				t.Errorf("deletion delivered answers = %+v, want erased refusal only", answers)
			}
		})
	}
}

func TestDeferredDeletionBeforeSessionEndedRefusesFunctionAnswers(t *testing.T) {
	runParallel(t)
	for _, deletion := range []struct {
		name   string
		output string
		run    func(*Loop)
	}{
		{"segments", `{"error":"words of its meeting were deleted"}`, func(l *Loop) { l.SegmentsDeleted("sess-1", allSpans) }},
		{"session", `{"error":"its meeting was deleted"}`, func(l *Loop) { l.SessionsDeleted([]string{"sess-1"}) }},
	} {
		for _, started := range []bool{false, true} {
			t.Run(deletion.name+"/"+answerPhase(started), func(t *testing.T) {
				r := newLoopRig(t, true, nil)
				c, tk, release := queueCloseAnswers(t, r, started)
				deletion.run(r.l)
				if c.isClosed() || !r.exchangeOpen() {
					t.Fatal("control: deletion did not defer until the active exchange ends")
				}
				r.endSession()
				waitTalkClosing(t, tk)
				release()
				eventually(t, "deleted conversation closed", c.isClosed)
				answers := c.deliveredAnswersNow()
				if len(answers) != 2 {
					t.Fatalf("deletion delivered %+v, want accepted and pending refusals", answers)
				}
				seen := map[string]bool{}
				for _, answer := range answers {
					if answer.result.Status != tools.StatusRefused || answer.result.Output != deletion.output {
						t.Errorf("deleted-meeting delivery = %+v, want %s refusal", answer, deletion.name)
					}
					seen[answer.callID] = true
				}
				if !seen["accepted"] || !seen["pending"] {
					t.Errorf("refused calls = %v, want accepted and pending", seen)
				}
				// The voice turns down a second answer to a call (fakeTalk.Answer),
				// so count every answer it was asked for.
				asked := map[string][]tools.Status{}
				for _, answer := range c.answersNow() {
					asked[answer.callID] = append(asked[answer.callID], answer.result.Status)
				}
				wantAccepted := []tools.Status{tools.StatusRefused}
				if started {
					wantAccepted = []tools.Status{tools.StatusOK, tools.StatusRefused} // the close cancelled its result's Answer
				}
				if len(asked) != 2 || !slices.Equal(asked["accepted"], wantAccepted) || !slices.Equal(asked["pending"], []tools.Status{tools.StatusRefused}) {
					t.Errorf("the voice was asked to answer %v, want accepted %v and pending [refused]", asked, wantAccepted)
				}
			})
		}
	}
}

// A deferred deletion must not turn a later immediate close into a refusal
// drain: no Answer starts after the event, even while delivery is blocked.
func TestDeferredDeletionBeforeImmediateCloseSendsNoAnswers(t *testing.T) {
	runParallel(t)
	for _, deletion := range []struct {
		name string
		run  func(*Loop)
	}{
		{"segments", func(l *Loop) { l.SegmentsDeleted("sess-1", allSpans) }},
		{"session", func(l *Loop) { l.SessionsDeleted([]string{"sess-1"}) }},
	} {
		for _, event := range []struct {
			name   string
			status string
			run    func(*loopRig)
		}{
			{"pause", "refused", func(r *loopRig) { r.closeGate() }},
			{"light hold", "refused", func(r *loopRig) { r.closeGate() }},
			{"Jabra press", "refused", func(r *loopRig) { r.l.Stop("Jabra button") }},
			{"voice off", "dropped", func(r *loopRig) { r.setEnabled(false) }},
		} {
			for _, started := range []bool{false, true} {
				t.Run(deletion.name+"/"+event.name+"/"+answerPhase(started), func(t *testing.T) {
					r := newLoopRig(t, true, nil)
					c, tk, release := queueCloseAnswers(t, r, started)
					if !started {
						releaseAnswers := c.blockAnswers()
						t.Cleanup(releaseAnswers)
					}
					deletion.run(r.l)
					if c.isClosed() || !r.exchangeOpen() {
						t.Fatal("control: deletion did not defer until the active exchange ends")
					}
					before := len(c.answersNow())
					at := time.Now()
					event.run(r)
					waitTalkClosing(t, tk)
					deadline := time.NewTimer(time.Until(at.Add(500 * time.Millisecond)))
					defer deadline.Stop()
					select {
					case <-tk.gone:
					case <-deadline.C:
						t.Error("conversation did not close within 500ms while answers were blocked")
					}
					if got := len(c.answersNow()); got != before {
						t.Errorf("Answer attempts after %s = %d, want none", event.name, got-before)
					}
					if started {
						c.waitAnswerDone(t)
					}
					release()
					eventually(t, "immediately closed conversation", c.isClosed)
					drainRecord(t, r)
					if answers := c.deliveredAnswersNow(); len(answers) != 0 {
						t.Errorf("answers delivered after %s: %+v", event.name, answers)
					}
					if got := len(c.answersNow()); got != before {
						t.Errorf("Answer attempts after releasing delivery = %d, want %d", got, before)
					}
					if r.tools.ctxOf("pending").Err() == nil {
						t.Error("pending function was not cancelled")
					}
					if deletion.name == "segments" {
						// The notice refuses at once each call that heard the
						// deleted words and whose answer had not begun; the
						// event settles the one in flight.
						accepted := event.status
						if !started {
							accepted = "refused"
						}
						if rows := r.rec.rows("call"); len(rows) != 2 || rows[0].Status != accepted || rows[1].Status != "refused" {
							t.Errorf("call rows = %+v, want accepted %s and pending refused", rows, accepted)
						}
					}
				})
			}
		}
	}
}

func answerPhase(started bool) string {
	if started {
		return "answering"
	}
	return "queued"
}

// queueCloseAnswers leaves one accepted answer queued or in flight, and one
// function still running. The release makes delivery possible, not successful:
// fakeTalk records a delivery only if the Answer context is still live.
func queueCloseAnswers(t *testing.T, r *loopRig, started bool) (*fakeTalk, *talk, func()) {
	t.Helper()
	r.tools.hold = true
	c := r.wake("what is happening?")
	c.barrier(t)
	r.l.mu.Lock()
	tk := r.l.ex.talk
	r.l.mu.Unlock()
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	if started {
		c.mu.Lock()
		c.answerGate, c.answering, c.answerDone = gate, make(chan struct{}, 8), make(chan struct{}, 8)
		c.mu.Unlock()
	} else {
		entered, returned := make(chan struct{}), make(chan struct{})
		tk.ops.push(func() { close(entered); <-gate; close(returned) })
		select {
		case <-entered:
		case <-time.After(testWait):
			t.Fatal("operation queue did not reach its gate")
		}
		openGate := release
		release = func() {
			openGate()
			select {
			case <-returned:
			case <-time.After(testWait):
				t.Fatal("operation queue did not leave its gate")
			}
		}
	}
	c.call(t, "accepted", time.Time{})
	r.tools.waitRun(t)
	r.tools.release("accepted", okResult)
	eventually(t, "accepted answer queued", func() bool {
		rows := r.rec.rows("call")
		return len(rows) == 1 && rows[0].Status == "ok"
	})
	if started {
		c.waitAnswering(t)
	}
	c.call(t, "pending", time.Time{})
	r.tools.waitRun(t)
	drainRecord(t, r)
	if answers := c.deliveredAnswersNow(); len(answers) != 0 {
		t.Fatalf("control: answer delivered before its gate opened: %+v", answers)
	}
	return c, tk, release
}

func waitTalkClosing(t *testing.T, tk *talk) {
	t.Helper()
	select {
	case <-tk.stopped:
	case <-time.After(testWait):
		t.Fatal("the lifecycle event did not close its conversation")
	}
}
