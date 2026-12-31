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

// stopped reports whether timer i was stopped; fire runs it all the same,
// as a timer that fired before its stop.
func (f *fakeTimers) stopped(i int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.timers[i].stopped.Load()
}

func (f *fakeTimers) fire(i int) {
	f.mu.Lock()
	fn := f.fires[i]
	f.mu.Unlock()
	fn()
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

// TestAQueuedWriteWaitsTheQueueWaitAndSendsOnce fails if a queued write is
// not timed for QueueWait (8 s) once the voice has told Sami of it, is sent
// more than once when its timer fires twice, or is not reported sent.
func TestAQueuedWriteWaitsTheQueueWaitAndSendsOnce(t *testing.T) {
	q, timers, done := testQueue(t)
	at := time.Now()
	q.now = func() time.Time { return at }
	var sends atomic.Int32
	p := q.Add("answer_ask", "ask-1", "An ask", "option 2", "call-1", func(context.Context) error {
		sends.Add(1)
		return nil
	})
	if p.Act != "q1" || p.State != StateQueued {
		t.Fatalf("Add = %+v, want act q1 queued", p)
	}
	q.Arm(at.Add(time.Second))
	if len(timers.waits) != 2 || timers.waits[1] != 8*time.Second {
		t.Fatalf("the write is timed for %v, want 8 s after the voice told of it", timers.waits)
	}
	if sends.Load() != 0 {
		t.Fatal("the write was sent before its timer fired")
	}
	timers.fire(1)
	timers.fire(1)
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
	q.Add("answer_ask", "ask-1", "First", "option 1", "call-1", send)
	q.Add("review", "ask-2", "Second", "approve", "call-2", send)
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
		q.Add("decline_ask", "ask-1", "An ask", "decline", fmt.Sprint("call-", i), func(context.Context) error {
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
			q.Add("answer_ask", "ask-1", "An ask", "option 1", "call-1", func(ctx context.Context) error {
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

// TestTheUndoTimeStartsWhenTheVoiceStopsSpeaking fails if a queued write's
// 8 s start before the voice has finished the words that tell Sami of it
// (the first full run: an approval sent 1.2 s before "undo that" ended, the
// voice still speaking for most of the 8 s), if words from before the write
// start them, if a later speech (the receipt after a "let me check") does
// not start them again, if that pushes the send past 20 s after it was
// queued, or if a write the voice never tells of is never sent. The control
// for the last: the fallback timer, 20 s, sends it.
func TestTheUndoTimeStartsWhenTheVoiceStopsSpeaking(t *testing.T) {
	q, timers, done := testQueue(t)
	clock := time.Now()
	q.now = func() time.Time { return clock }
	var sends atomic.Int32
	send := func(context.Context) error { sends.Add(1); return nil }
	queuedAt := clock
	p := q.Add("review", "ask-2", "A checklist", "approve version 3", "call-1", send)
	if len(timers.waits) != 1 || timers.waits[0] != 20*time.Second || !p.Due.Equal(queuedAt.Add(20*time.Second)) {
		t.Fatalf("Add timed the write for %v, due %v; want the 20 s fallback only", timers.waits, p.Due.Sub(queuedAt))
	}
	q.Arm(queuedAt.Add(-time.Second)) // "let me check", said before the write
	if len(timers.waits) != 1 || timers.stopped(0) {
		t.Fatalf("words from before the write started its wait: timers %v", timers.waits)
	}
	clock = queuedAt.Add(6 * time.Second) // the confirmation took 6 s to say
	q.Arm(queuedAt.Add(time.Second))
	if len(timers.waits) != 2 || timers.waits[1] != 8*time.Second || !timers.stopped(0) {
		t.Fatalf("after the voice told of it: timers %v, fallback stopped %t; want a new 8 s and the fallback stopped", timers.waits, timers.stopped(0))
	}
	if due := q.Items()[0].Due; !due.Equal(clock.Add(8 * time.Second)) {
		t.Fatalf("due %v after the speech ended, want 8 s", due.Sub(clock))
	}
	clock = queuedAt.Add(9 * time.Second)
	q.Arm(queuedAt.Add(8 * time.Second)) // the receipt, a second speech, ends
	if len(timers.waits) != 3 || timers.waits[2] != 8*time.Second || !timers.stopped(1) {
		t.Fatalf("the receipt did not start the 8 s again: timers %v", timers.waits)
	}
	clock = queuedAt.Add(15 * time.Second)
	q.Arm(queuedAt.Add(14 * time.Second)) // a third speech ends
	if len(timers.waits) != 4 || timers.waits[3] != 5*time.Second {
		t.Fatalf("a speech 15 s in timed the write for %v; want 5 s, the rest of the 20 s", timers.waits)
	}
	if due := q.Items()[0].Due; !due.Equal(queuedAt.Add(20 * time.Second)) {
		t.Fatalf("due %v after the write was queued, want 20 s at most", due.Sub(queuedAt))
	}
	// "Undo that", soon after the speech ended: the first run refused it.
	if u, err := q.Undo(""); err != nil || u.Act != "q1" || u.State != StateCancelled {
		t.Fatalf("undo after the voice stopped = %+v, %v; want q1 cancelled", u, err)
	}
	timers.fire(3)
	if sends.Load() != 0 {
		t.Fatal("an undone write was sent")
	}

	// A write the voice never tells of: the fallback sends it, once.
	q.Add("answer_ask", "ask-1", "An ask", "option 2", "call-2", send)
	timers.fire(4)
	if sends.Load() != 1 || len(*done) != 1 || (*done)[0].State != StateSent {
		t.Fatalf("the fallback sent %d, done %+v; want one sent", sends.Load(), *done)
	}
	clock = clock.Add(time.Minute)
	q.Arm(clock) // a speech ends after the fallback sent it
	if len(timers.waits) != 5 {
		t.Fatalf("a sent write was armed again: timers %v", timers.waits)
	}
}

// TestFlushWaitsForASendInFlight fails if Flush, at shutdown, returns while
// a send whose timer already fired has not ended: the process would exit
// before the write reached Dispatch. The control: Flush returns once the
// send ends.
func TestFlushWaitsForASendInFlight(t *testing.T) {
	q, timers, _ := testQueue(t)
	release := make(chan struct{})
	q.Add("review", "ask-2", "A checklist", "approve version 3", "call-1", func(context.Context) error {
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
