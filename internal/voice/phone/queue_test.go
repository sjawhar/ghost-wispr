package phone

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeTimers stands in for time.AfterFunc: each Add's timer fires when the
// test says.
type fakeTimers struct {
	mu     sync.Mutex
	fires  []func()
	waits  []time.Duration
	timers []*fakeTimer
}

type fakeTimer struct{ stopped atomic.Bool }

func (t *fakeTimer) Stop() bool { return !t.stopped.Swap(true) }

func (f *fakeTimers) after(d time.Duration, fn func()) stopper {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fires = append(f.fires, fn)
	f.waits = append(f.waits, d)
	t := &fakeTimer{}
	f.timers = append(f.timers, t)
	return t
}

func (f *fakeTimers) fire(i int) {
	f.mu.Lock()
	fn := f.fires[i]
	f.mu.Unlock()
	fn()
}

// add queues send for the queue's wait, under an act the queue names, and
// fails the test if the queue refuses it.
func add(t *testing.T, q *Queue, kind, askID, title, summary, call string, send func(context.Context) error) Pending {
	t.Helper()
	p, err := q.Add("", kind, askID, title, summary, call, q.Wait(), send)
	if err != nil {
		t.Fatalf("Add(%s) = %v", kind, err)
	}
	return p
}

func testQueue(t *testing.T) (*Queue, *fakeTimers, *[]Pending) {
	t.Helper()
	var mu sync.Mutex
	var done []Pending
	q := NewQueue(0, func(p *Pending) {
		mu.Lock()
		defer mu.Unlock()
		done = append(done, *p)
	})
	timers := &fakeTimers{}
	q.after = timers.after
	return q, timers, &done
}

// TestAQueuedWriteWaitsTheQueueWaitAndSendsOnce fails if a write queued
// for QueueWait (8 s, at-once mode's undo time) is not timed for it, is
// sent more than once when its timer fires twice, or is not reported sent.
func TestAQueuedWriteWaitsTheQueueWaitAndSendsOnce(t *testing.T) {
	q, timers, done := testQueue(t)
	at := time.Now()
	q.now = func() time.Time { return at }
	var sends atomic.Int32
	p := add(t, q, "answer_ask", "ask-1", "An ask", "option 2", "call-1", func(context.Context) error {
		sends.Add(1)
		return nil
	})
	if p.Act != "q1" || p.State != StateQueued || !p.Due.Equal(at.Add(8*time.Second)) {
		t.Fatalf("Add = %+v, want act q1 queued, due in 8 s", p)
	}
	if len(timers.waits) != 1 || timers.waits[0] != 8*time.Second {
		t.Fatalf("the write is timed for %v, want 8 s", timers.waits)
	}
	if sends.Load() != 0 {
		t.Fatal("the write was sent before its timer fired")
	}
	timers.fire(0)
	timers.fire(0)
	if n := sends.Load(); n != 1 {
		t.Fatalf("the write was sent %d times, want once", n)
	}
	if got := q.Items()[0].State; got != StateSent {
		t.Fatalf("state = %s, want sent", got)
	}
	if len(*done) != 1 || (*done)[0].State != StateSent {
		t.Fatalf("done = %+v, want one sent report", *done)
	}
}

// TestUndoBeforeTheTimerSendsNothing fails if a write undone before its
// timer fires is sent when the timer fires anyway, or if the undo of a sent
// write claims to take it back.
func TestUndoBeforeTheTimerSendsNothing(t *testing.T) {
	q, timers, done := testQueue(t)
	var sends atomic.Int32
	send := func(context.Context) error { sends.Add(1); return nil }
	add(t, q, "answer_ask", "ask-1", "First", "option 1", "call-1", send)
	add(t, q, "review", "ask-2", "Second", "approve", "call-2", send)
	p, err := q.Undo("") // the newest still queued: q2
	if err != nil || p.Act != "q2" || p.State != StateCancelled {
		t.Fatalf("Undo(\"\") = %+v, %v; want q2 cancelled", p, err)
	}
	timers.fire(1) // q2's timer fires after the undo: a timer that could not be stopped in time
	if sends.Load() != 0 {
		t.Fatal("an undone write was sent")
	}
	timers.fire(0)
	if sends.Load() != 1 {
		t.Fatalf("q1 was sent %d times, want once", sends.Load())
	}
	if _, err := q.Undo("q1"); err == nil {
		t.Fatal("undo of a sent write succeeded; Dispatch cannot take it back")
	}
	if _, err := q.Undo("q9"); !errors.Is(err, ErrNotQueued) {
		t.Fatalf("undo of an unknown act = %v, want ErrNotQueued", err)
	}
	if len(*done) != 1 {
		t.Fatalf("done got %d reports, want 1 (the cancelled write is no send)", len(*done))
	}
}

// TestUndoAndTheTimerRaceToExactlyOneOutcome fails if, with the undo and the
// timer at the same moment, the write is both undone and sent, or neither.
func TestUndoAndTheTimerRaceToExactlyOneOutcome(t *testing.T) {
	for i := range 300 {
		q, timers, _ := testQueue(t)
		var sends atomic.Int32
		add(t, q, "decline_ask", "ask-1", "An ask", "decline", fmt.Sprint("call-", i), func(context.Context) error {
			sends.Add(1)
			return nil
		})
		var undone atomic.Bool
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); timers.fire(0) }()
		go func() {
			defer wg.Done()
			if _, err := q.Undo("q1"); err == nil {
				undone.Store(true)
			}
		}()
		wg.Wait()
		if undone.Load() == (sends.Load() == 1) || sends.Load() > 1 {
			t.Fatalf("run %d: undone %t, sends %d; want exactly one outcome", i, undone.Load(), sends.Load())
		}
	}
}

// TestASendStatesItsOutcome fails if a send whose answer never came is not
// unknown (Dispatch may have made it), or a send refused before it left is
// not failed, or the same act does not keep one idempotency key.
func TestASendStatesItsOutcome(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"sent", nil, StateSent},
		{"lost answer", context.DeadlineExceeded, StateUnknown},
		{"refused before sending", fmt.Errorf("%w: the ask changed", errNotSent), StateFailed},
		{"refused by Dispatch", &HTTPError{Method: "POST", Route: "answer", Status: 409}, StateFailed},
		{"a redirect, not followed", &HTTPError{Method: "POST", Route: "answer", Status: 302}, StateFailed},
		{"a server error, maybe after the write", &HTTPError{Method: "POST", Route: "answer", Status: 502}, StateUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, timers, done := testQueue(t)
			var key string
			add(t, q, "answer_ask", "ask-1", "An ask", "option 1", "call-1", func(ctx context.Context) error {
				key, _ = ctx.Value(idempotencyKey{}).(string)
				return tc.err
			})
			timers.fire(0)
			if got := q.Items()[0].State; got != tc.want {
				t.Fatalf("state = %s, want %s", got, tc.want)
			}
			if key == "" || key != q.items[0].key {
				t.Fatalf("the send carried idempotency key %q, want the act's %q", key, q.items[0].key)
			}
			if len(*done) != 1 || (*done)[0].State != tc.want {
				t.Fatalf("done = %+v, want one %s report", *done, tc.want)
			}
		})
	}
}

// TestAddRefusesAfterFlush fails if a write is queued once Flush has
// begun, if a write Sami said yes to (wait 0) is not timed to leave at
// once, or if the act it is given is not its name. The control: before the
// flush, both are queued.
func TestAddRefusesAfterFlush(t *testing.T) {
	q, timers, _ := testQueue(t)
	send := func(context.Context) error { return nil }
	p, err := q.Add("w7", "answer_ask", "ask-1", "An ask", "option 1", "call-1", 0, send)
	if err != nil || p.Act != "w7" || len(timers.waits) != 1 || timers.waits[0] != 0 {
		t.Fatalf("control: Add with wait 0 = %+v, %v, timers %v; want w7 timed to leave at once", p, err, timers.waits)
	}
	if p := add(t, q, "review", "ask-2", "Another", "approve", "call-2", send); p.Act != "q2" {
		t.Fatalf("control: the second write is %s, want q2", p.Act)
	}
	q.Flush()
	if _, err := q.Add("", "answer_ask", "ask-1", "An ask", "option 1", "call-3", q.Wait(), send); !errors.Is(err, ErrQueueClosed) {
		t.Fatalf("Add after Flush = %v, want ErrQueueClosed", err)
	}
	if n := len(q.Items()); n != 2 {
		t.Fatalf("the queue holds %d writes, want the two added before the flush", n)
	}
}

// TestFlushWaitsForASendInFlight fails if Flush, at shutdown, returns while
// a send whose timer already fired has not ended: the process would exit
// before the write reached Dispatch. The control: Flush returns once the
// send ends.
func TestFlushWaitsForASendInFlight(t *testing.T) {
	q, timers, _ := testQueue(t)
	release := make(chan struct{})
	add(t, q, "review", "ask-2", "A checklist", "approve version 3", "call-1", func(context.Context) error {
		<-release
		return nil
	})
	go timers.fire(0)
	deadline := time.Now().Add(5 * time.Second)
	for q.Items()[0].State != StateSending {
		if time.Now().After(deadline) {
			t.Fatal("the send did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}
	flushed := make(chan struct{})
	go func() {
		q.Flush()
		close(flushed)
	}()
	select {
	case <-flushed:
		t.Fatal("Flush returned while the send was still in flight")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	select {
	case <-flushed:
	case <-time.After(5 * time.Second):
		t.Fatal("control: Flush did not return after the send ended")
	}
	if got := q.Items()[0].State; got != StateSent {
		t.Fatalf("state after Flush = %s, want sent", got)
	}
}
