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

// add queues send with no admission check, and fails the test if the
// queue refuses it.
func add(t *testing.T, q *Queue, kind, askID, title, summary, call string, send func(context.Context) error) Pending {
	t.Helper()
	p, err := q.Add(kind, askID, title, summary, call, nil, send)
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

// TestAQueuedWriteWaitsTheQueueWaitAndSendsOnce fails if a queued write is
// not timed for QueueWait (8 s) once the voice has told Sami of it, is sent
// more than once when its timer fires twice, or is not reported sent.
func TestAQueuedWriteWaitsTheQueueWaitAndSendsOnce(t *testing.T) {
	q, timers, done := testQueue(t)
	at := time.Now()
	q.now = func() time.Time { return at }
	var sends atomic.Int32
	p := add(t, q, "answer_ask", "ask-1", "An ask", "option 2", "call-1", func(context.Context) error {
		sends.Add(1)
		return nil
	})
	if p.Act != "q1" || p.State != StateQueued {
		t.Fatalf("Add = %+v, want act q1 queued", p)
	}
	q.Arm("q1")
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

// TestTheUndoTimeStartsOnceWhenSamiHasHeardTheReceipt fails if a queued
// write's 8 s do not start when Sami has heard the speech that tells him of
// it (Arm), if they are cut short by the 20 s fallback (a receipt heard 18
// s in must still give him 8 s), if a later speech starts them again, if
// the fallback sends a write while its receipt still plays (Hold) instead
// of when the speech is cut (Release), or if a write the voice never tells
// of is never sent. The control for the last: the fallback, 20 s, sends it,
// and an Arm after that does nothing.
func TestTheUndoTimeStartsOnceWhenSamiHasHeardTheReceipt(t *testing.T) {
	q, timers, done := testQueue(t)
	clock := time.Now()
	q.now = func() time.Time { return clock }
	var sends atomic.Int32
	send := func(context.Context) error { sends.Add(1); return nil }
	queuedAt := clock
	p := add(t, q, "review", "ask-2", "A checklist", "approve version 3", "call-1", send)
	if len(timers.waits) != 1 || timers.waits[0] != 20*time.Second || !p.Due.Equal(queuedAt.Add(20*time.Second)) {
		t.Fatalf("Add timed the write for %v, due %v; want the 20 s fallback only", timers.waits, p.Due.Sub(queuedAt))
	}
	clock = queuedAt.Add(18 * time.Second) // the receipt ends 18 s in
	q.Arm("q1")
	if len(timers.waits) != 2 || timers.waits[1] != 8*time.Second || !timers.stopped(0) {
		t.Fatalf("after Sami heard the receipt: timers %v, fallback stopped %t; want a new 8 s and the fallback stopped", timers.waits, timers.stopped(0))
	}
	if due := q.Items()[0].Due; !due.Equal(queuedAt.Add(26 * time.Second)) {
		t.Fatalf("due %v after the write was queued, want 26 s: the whole 8 s after the receipt", due.Sub(queuedAt))
	}
	clock = queuedAt.Add(22 * time.Second)
	q.Arm("q1") // a later speech names it again
	if len(timers.waits) != 2 {
		t.Fatalf("a second speech started the 8 s again: timers %v", timers.waits)
	}
	if u, err := q.Undo(""); err != nil || u.Act != "q1" || u.State != StateCancelled {
		t.Fatalf("undo within the 8 s = %+v, %v; want q1 cancelled", u, err)
	}
	timers.fire(1)
	if sends.Load() != 0 {
		t.Fatal("an undone write was sent")
	}

	// The fallback comes while the receipt plays: it waits for the speech.
	add(t, q, "answer_ask", "ask-1", "An ask", "option 2", "call-2", send)
	q.Hold("q2")
	timers.fire(2)
	if sends.Load() != 0 || q.Items()[1].State != StateQueued {
		t.Fatalf("the fallback sent a write while its receipt played: sends %d, state %s", sends.Load(), q.Items()[1].State)
	}
	if len(timers.waits) != 4 || timers.waits[3] != 8*time.Second {
		t.Fatalf("the held write is timed for %v, want one more 8 s after the fallback", timers.waits)
	}
	q.Release("q2") // the speech was cut
	deadline := time.Now().Add(5 * time.Second)
	for sends.Load() != 1 {
		if time.Now().After(deadline) {
			t.Fatal("the write held by a cut speech was not sent on its release")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// A write the voice never tells of: the fallback sends it, once.
	add(t, q, "answer_ask", "ask-3", "Another ask", "option 1", "call-3", send)
	timers.fire(4)
	if sends.Load() != 2 || len(*done) != 2 || (*done)[1].State != StateSent {
		t.Fatalf("the fallback sent %d, done %+v; want two sent", sends.Load(), *done)
	}
	q.Arm("q3") // a speech ends after the fallback sent it
	if len(timers.waits) != 5 {
		t.Fatalf("a sent write was armed again: timers %v", timers.waits)
	}
}

// TestAddRefusesACancelledCallAndAfterFlush fails if a write is queued for
// a call its admit check refuses (the engine cancelled it), if that refusal
// uses up an act name, or if a write is queued once Flush has begun. The
// control: an admitted write is queued under the act admit was given.
func TestAddRefusesACancelledCallAndAfterFlush(t *testing.T) {
	q, _, _ := testQueue(t)
	send := func(context.Context) error { return nil }
	if _, err := q.Add("answer_ask", "ask-1", "An ask", "option 1", "call-1", func(string) bool { return false }, send); !errors.Is(err, ErrCallCancelled) {
		t.Fatalf("Add for a cancelled call = %v, want ErrCallCancelled", err)
	}
	var given string
	p, err := q.Add("answer_ask", "ask-1", "An ask", "option 1", "call-2", func(act string) bool { given = act; return true }, send)
	if err != nil || p.Act != "q1" || given != "q1" {
		t.Fatalf("control: Add = %+v, %v, admit given %q; want q1 queued", p, err, given)
	}
	q.Flush()
	if _, err := q.Add("answer_ask", "ask-1", "An ask", "option 1", "call-3", nil, send); !errors.Is(err, ErrQueueClosed) {
		t.Fatalf("Add after Flush = %v, want ErrQueueClosed", err)
	}
	if n := len(q.Items()); n != 1 {
		t.Fatalf("the queue holds %d writes, want the one admitted", n)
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
