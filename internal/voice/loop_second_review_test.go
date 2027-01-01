package voice

import (
	"testing"
	"time"
)

func TestQueuedOldAnswerWaitsForNewerExchange(t *testing.T) {
	runParallel(t)
	for _, newer := range []bool{false, true} {
		t.Run(answerPhase(newer), func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			c, tk, release := queueCloseAnswers(t, r, false)
			r.quietPastWork()
			if newer {
				r.clock.Advance(time.Second)
				r.hear("Wispr, what about the budget?", true)
				if !r.exchangeOpen() {
					t.Fatal("control: newer exchange did not open")
				}
			}
			drain := func() {
				t.Helper()
				barrier := make(chan struct{})
				tk.ops.push(func() { close(barrier) })
				select {
				case <-barrier:
				case <-time.After(testWait):
					t.Fatal("queue did not drain")
				}
			}
			release()
			drain()
			if newer {
				if got := c.deliveredAnswersNow(); len(got) != 0 {
					t.Fatalf("old answer delivered during newer exchange: %+v", got)
				}
				r.l.mu.Lock()
				held := len(tk.keptBack)
				r.l.mu.Unlock()
				if held != 1 {
					t.Fatalf("held answers = %d, want 1", held)
				}
				r.quiet()
			}
			eventually(t, "old answer delivered after exchange", func() bool { return len(c.deliveredAnswersNow()) == 1 })
			drain()
			// The voice turns down a second answer to a call (fakeTalk.Answer),
			// so count every answer it was asked for.
			if asked := c.answersNow(); len(asked) != 1 {
				t.Errorf("the voice was asked to answer %+v, want the old answer once", asked)
			}
		})
	}
}

func TestPerExchangeCapClosesBlockedAnswerQueue(t *testing.T) {
	runParallel(t)
	for _, inFlight := range []bool{false, true} {
		t.Run(answerPhase(inFlight), func(t *testing.T) {
			r := newLoopRig(t, false, nil)
			c, _, release := queueCloseAnswers(t, r, inFlight)
			r.quietPastWork()
			if c.isClosed() {
				t.Fatal("control: ordinary quiet closed pending work")
			}
			r.clock.Advance(loopExchangeCap)
			deadline := time.Now().Add(testWait)
			for !c.isClosed() && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if !c.isClosed() {
				t.Error("cap waited for blocked delivery")
			}
			if r.tools.ctxOf("pending").Err() == nil {
				t.Error("pending function still running at cap")
			}
			release()
			eventually(t, "closed conversation", c.isClosed)
			drainRecord(t, r)
			for _, row := range r.rec.rows("call") {
				if row.Status != "dropped" {
					t.Errorf("call status = %s, want dropped", row.Status)
				}
			}
			if got := c.deliveredAnswersNow(); len(got) != 0 {
				t.Errorf("delivered answers after cap: %+v", got)
			}
		})
	}
}

func TestPerExchangeCapInterruptsGracefulClose(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, false, nil)
	c, tk, release := queueCloseAnswers(t, r, false)
	r.quietPastWork()
	c.send(TalkEvent{Kind: Cancelled, CallID: "accepted"})
	c.send(TalkEvent{Kind: Cancelled, CallID: "pending"})
	r.clock.Advance(loopCheckEvery)
	waitTalkClosing(t, tk)
	if c.isClosed() {
		t.Fatal("control: graceful close bypassed queue before cap")
	}
	r.clock.Advance(loopExchangeCap)
	deadline := time.Now().Add(testWait)
	for !c.isClosed() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !c.isClosed() {
		t.Error("cap did not interrupt graceful close")
	}
	release()
	eventually(t, "closed conversation", c.isClosed)
	if got := c.deliveredAnswersNow(); len(got) != 0 {
		t.Errorf("delivered answers after cap: %+v", got)
	}
}
