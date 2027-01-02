package voice

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

func TestQueuedFunctionAnswerRemainsCancellable(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			c := r.wake("what is happening?")
			entered, release := make(chan struct{}), make(chan struct{})
			defer close(release)
			r.l.mu.Lock()
			tk := r.l.ex.talk
			tk.ops.push(func() { close(entered); <-release })
			r.l.mu.Unlock()
			<-entered
			c.call(t, "withdrawn", time.Time{})
			r.tools.waitRun(t)
			eventually(t, "completed result queued", func() bool {
				rows := r.rec.rows("call")
				return len(rows) == 1 && rows[0].Status == "ok"
			})
			c.send(TalkEvent{Kind: Cancelled, CallID: "withdrawn"})
			c.barrier(t)
			// A later result proves that the queue actually resumed and delivered.
			c.call(t, "control", time.Time{})
			r.tools.waitRun(t)
			drained := make(chan struct{})
			eventually(t, "control result queued", func() bool {
				rows := r.rec.rows("call")
				return len(rows) == 2 && rows[1].Status == "ok"
			})
			r.l.mu.Lock()
			tk.ops.push(func() { close(drained) })
			r.l.mu.Unlock()
			// Release without closing twice on a failed assertion.
			release <- struct{}{}
			<-drained
			drainRecord(t, r)
			answers := c.answersNow()
			if len(answers) != 1 || answers[0].callID != "control" {
				t.Errorf("delivered answers = %+v, want only control", answers)
			}
			if rows := r.rec.rows("call"); rows[0].Status != "cancelled" {
				t.Errorf("withdrawn queued call status = %q, want cancelled", rows[0].Status)
			}
		})
	}
}

// TestConsentInterruptsDeletionRefusalDrain fails if a consent event that
// comes while a deleted meeting's refusals drain to the voice leaves its
// session open more than 500 ms, on a testing/synctest bubble's clock
// (bubbleRig), or delivers another refusal.
func TestConsentInterruptsDeletionRefusalDrain(t *testing.T) {
	for _, immediate := range []bool{false, true} {
		t.Run(fmt.Sprintf("immediate=%v", immediate), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := bubbleRig(t, !immediate, nil)
				r.tools.hold = true
				c := r.wake("what is happening?")
				release := c.blockAnswers()
				t.Cleanup(release)
				for i := range 4 {
					c.call(t, fmt.Sprintf("call-%d", i), time.Time{})
					r.tools.waitRun(t)
				}
				r.l.SegmentsDeleted("sess-1", allSpans)
				if !immediate {
					r.quietPastWork()
				}
				c.waitAnswering(t)
				if got := len(c.answersNow()); got != 1 || c.isClosed() {
					t.Fatalf("control: refusal drain did not start: answers=%d closed=%v", got, c.isClosed())
				}
				at := time.Now()
				r.closeGate()
				eventually(t, "consent to close the draining conversation", c.isClosed)
				c.mu.Lock()
				closedAt := c.closedAt
				c.mu.Unlock()
				if elapsed := closedAt.Sub(at); elapsed > 500*time.Millisecond {
					t.Errorf("consent closed after %v, want at most 500ms", elapsed)
				}
				if got := len(c.answersNow()); got != 1 {
					t.Errorf("refusals delivered across consent = %d, want only the one already started", got)
				}
			})
		})
	}
}

type uninterruptibleRefusalVoice struct{ *fakeTalkVoice }

func (v uninterruptibleRefusalVoice) Open(ctx context.Context, start *Start) (Conversation, error) {
	c, err := v.fakeTalkVoice.Open(ctx, start)
	if err != nil {
		return nil, err
	}
	return uninterruptibleRefusal{c}, nil
}

type uninterruptibleRefusal struct{ Conversation }

func (c uninterruptibleRefusal) Answer(_ context.Context, id string, result tools.Result) error {
	return c.Conversation.Answer(context.Background(), id, result)
}

// TestConsentClosesWhileRefusalIgnoresCancellation fails if a consent event
// waits more than 500 ms, on a testing/synctest bubble's clock (bubbleRig),
// on a refusal the voice does not let cancel, or a later refusal is delivered.
func TestConsentClosesWhileRefusalIgnoresCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := bubbleRig(t, false, func(cfg *LoopConfig, r *loopRig) {
			cfg.Voice = func() (Voice, error) { return uninterruptibleRefusalVoice{r.voice}, nil }
		})
		r.tools.hold = true
		c := r.wake("what is happening?")
		release := c.blockAnswers()
		defer release()
		for i := range 4 {
			c.call(t, fmt.Sprintf("call-%d", i), time.Time{})
			r.tools.waitRun(t)
		}
		r.l.SegmentsDeleted("sess-1", allSpans)
		c.waitAnswering(t)
		at := time.Now()
		r.closeGate()
		select {
		case <-c.stop:
			if elapsed := time.Since(at); elapsed > 500*time.Millisecond {
				t.Errorf("consent close took %v", elapsed)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("consent waited on an uninterruptible refusal")
		}
		release()
		never(t, "a later refusal was delivered after consent", 100*time.Millisecond, func() bool {
			return len(c.answersNow()) != 1
		})
	})
}
