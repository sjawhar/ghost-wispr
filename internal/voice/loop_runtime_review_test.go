package voice

import (
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

func TestCloseHowDrainsAcceptedFunctionAnswers(t *testing.T) {
	for _, tc := range []struct {
		name string
		how  closeHow
	}{
		{"recording ended", closeHow{reason: "its recording session ended", pending: rowDropped}},
		{"another voice", closeHow{reason: "another voice or meeting", keep: true, pending: rowDropped}},
		{"cap reached", closeHow{reason: "it reached its cap", keep: true, pending: rowDropped}},
	} {
		for _, started := range []bool{false, true} {
			phase := "queued"
			if started {
				phase = "answering"
			}
			t.Run(tc.name+"/"+phase, func(t *testing.T) {
				r := newLoopRig(t, true, nil)
				r.tools.hold = true
				c := r.wake("what is happening?")
				c.barrier(t)
				r.l.mu.Lock()
				tk := r.l.ex.talk
				r.l.mu.Unlock()
				entered, gate := make(chan struct{}), make(chan struct{})
				release := sync.OnceFunc(func() { close(gate) })
				defer release()
				if started {
					c.mu.Lock()
					c.answerGate, c.answering = gate, make(chan struct{}, 8)
					c.mu.Unlock()
				} else {
					tk.ops.push(func() { close(entered); <-gate })
					<-entered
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
				r.l.mu.Lock()
				r.l.closeTalkLocked(tk, tc.how)
				accepted := tk.calls["accepted"]
				retained := accepted != nil && !accepted.settled
				r.l.unlock()
				if !retained {
					t.Error("graceful close settled an answer already accepted for delivery")
				}
				if c.isClosed() {
					t.Error("graceful close overtook its operation queue")
				}
				release()
				eventually(t, "conversation closed after delivery", c.isClosed)
				drainRecord(t, r)
				answers := c.answersNow()
				if len(answers) != 1 || answers[0].callID != "accepted" || answers[0].result.Status != tools.StatusOK {
					t.Errorf("delivered answers = %+v, want accepted success only", answers)
				}
				rows := r.rec.rows("call")
				if len(rows) != 2 || rows[0].Status != "ok" || rows[1].Status != rowDropped {
					t.Errorf("close statuses = %+v, want accepted=ok pending=dropped", rows)
				}
			})
		}
	}
}

func TestClosingQueueStillSuppressesWithdrawnFunctionAnswers(t *testing.T) {
	for _, action := range []string{"cancelled", "deleted", "consent"} {
		t.Run(action, func(t *testing.T) {
			r := newLoopRig(t, true, nil)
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
			c.call(t, "withdrawn", time.Time{})
			r.tools.waitRun(t)
			eventually(t, "successful result queued", func() bool {
				rows := r.rec.rows("call")
				return len(rows) == 1 && rows[0].Status == "ok"
			})
			r.l.mu.Lock()
			r.l.closeTalkLocked(tk, closeHow{reason: "another voice or meeting", pending: rowDropped})
			r.l.unlock()
			switch action {
			case "cancelled":
				c.send(TalkEvent{Kind: Cancelled, CallID: "withdrawn"})
				c.barrier(t)
			case "deleted":
				r.l.SegmentsDeleted("sess-1")
			case "consent":
				r.closeGate()
			}
			release()
			select {
			case <-tk.gone:
			case <-time.After(testWait):
				t.Fatal("conversation did not close")
			}
			drainRecord(t, r)
			if answers := c.answersNow(); len(answers) != 0 {
				t.Errorf("%s queued answer delivered: %+v", action, answers)
			}
			if action == "cancelled" {
				if rows := r.rec.rows("call"); rows[0].Status != "cancelled" {
					t.Errorf("withdrawn row status = %q, want cancelled", rows[0].Status)
				}
			}
		})
	}
}

func TestDeletionCloseRefusesQueuedFunctionAnswers(t *testing.T) {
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
			r.l.SegmentsDeleted("sess-1")
			if !immediate {
				r.quiet()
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
