package voice

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/fakeclock"
)

// heldMessages is a queue in memory, for a test that drives the outbox
// without a store.
type heldMessages struct {
	mu   sync.Mutex
	rows []QueuedMessage
}

func (q *heldMessages) PendingMessages() ([]QueuedMessage, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]QueuedMessage(nil), q.rows...), nil
}

func (q *heldMessages) ForgetMessage(key string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i := range q.rows {
		if q.rows[i].Key == key {
			q.rows = append(q.rows[:i], q.rows[i+1:]...)
			break
		}
	}
	return nil
}

func (q *heldMessages) left() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.rows)
}

// oneMessage is a queue holding one message to agent-1.
func oneMessage() *heldMessages {
	return &heldMessages{rows: []QueuedMessage{{Key: "key-1", Target: "agent-1", InReplyTo: "evt-1", Text: "Nobody heard it.", QueuedAt: loopBase}}}
}

// TestACloseOfAnOlderRunLeavesTheNewRunsGateOpen fails if the close of a run
// the unit has left behind shuts the session that replaced it: a turn-off
// and a turn-on of the voice would then leave an open session whose notices
// never go.
func TestACloseOfAnOlderRunLeavesTheNewRunsGateOpen(t *testing.T) {
	runParallel(t)
	queue := oneMessage()
	var sent atomic.Int64
	outbox := NewOutbox(&OutboxConfig{Queue: queue, Logf: t.Logf,
		Send: func(context.Context, string, string, string, string) error { sent.Add(1); return nil }})
	outbox.EnvoyOpened(context.Background(), 1)
	if sent.Load() != 1 || queue.left() != 0 {
		t.Fatalf("control: the first run sent %d and left %d, want one send and nothing owed", sent.Load(), queue.left())
	}
	// The voice is turned off and on again: the new run opens before the old
	// run's close reaches the outbox.
	outbox.EnvoyOpened(context.Background(), 2)
	outbox.EnvoyClosed(1)
	queue.rows = append(queue.rows, QueuedMessage{Key: "key-2", Target: "agent-2", InReplyTo: "evt-2", Text: "Nobody heard it."})
	outbox.Send(context.Background())
	if sent.Load() != 2 || queue.left() != 0 {
		t.Fatalf("after the old run's close the open session sent %d and owes %d, want the second notice sent", sent.Load(), queue.left())
	}
}

// TestAnOpenOfAClosedRunChangesNothing fails if an open that reaches the
// outbox after its own run closed reopens the gate: the session it names is
// gone, so every send under it fails.
func TestAnOpenOfAClosedRunChangesNothing(t *testing.T) {
	runParallel(t)
	queue := oneMessage()
	var sent atomic.Int64
	outbox := NewOutbox(&OutboxConfig{Queue: queue, Logf: t.Logf,
		Send: func(context.Context, string, string, string, string) error { sent.Add(1); return nil }})
	outbox.EnvoyClosed(1)
	outbox.EnvoyOpened(context.Background(), 1)
	if sent.Load() != 0 || queue.left() != 1 {
		t.Fatalf("the late open of run 1 sent %d and left %d owed, want nothing sent", sent.Load(), queue.left())
	}
	// Control: the run that follows opens the gate, and the message goes.
	outbox.EnvoyOpened(context.Background(), 2)
	if sent.Load() != 1 || queue.left() != 0 {
		t.Fatalf("the next run sent %d and owes %d, want the one message sent", sent.Load(), queue.left())
	}
}

// TestASendHoldsNoLockTheCloseNeeds fails if a send in flight holds up
// EnvoyClosed: the stop of the unit's Envoy session calls it inline, so it
// would miss its deadline while a send waits on the network.
func TestASendHoldsNoLockTheCloseNeeds(t *testing.T) {
	runParallel(t)
	queue := oneMessage()
	sending, release := make(chan struct{}), make(chan struct{})
	outbox := NewOutbox(&OutboxConfig{Queue: queue, Logf: t.Logf,
		Send: func(context.Context, string, string, string, string) error {
			close(sending)
			<-release
			return nil
		}})
	round := make(chan struct{})
	go func() { outbox.EnvoyOpened(context.Background(), 1); close(round) }()
	<-sending
	closed := make(chan struct{})
	go func() { outbox.EnvoyClosed(1); close(closed) }()
	select {
	case <-closed:
	case <-time.After(testWait):
		t.Fatal("the close waited for the send in flight")
	}
	close(release)
	<-round
}

// TestACallerBehindARoundReturnsOnceItsMessageIsSent fails if a caller that
// finds a round in flight returns before its message is sent: that round
// read the queue before the message existed, so the caller must wait for it
// and then send the message in a round of its own.
func TestACallerBehindARoundReturnsOnceItsMessageIsSent(t *testing.T) {
	runParallel(t)
	queue := oneCountedMessage()
	var mu sync.Mutex
	var sent []string
	sending, release := make(chan struct{}), make(chan struct{})
	outbox := NewOutbox(&OutboxConfig{Queue: queue, Logf: t.Logf,
		Send: func(_ context.Context, _, _, _, key string) error {
			if key == "key-1" {
				close(sending)
				select {
				case <-release:
				case <-t.Context().Done(): // the test's end lets go a send it never released
					return t.Context().Err()
				}
			}
			mu.Lock()
			sent = append(sent, key)
			mu.Unlock()
			return nil
		}})
	found := make(chan struct{})
	outbox.roundInFlight = func() { close(found) }
	opened := make(chan struct{})
	go func() { outbox.EnvoyOpened(context.Background(), 1); close(opened) }()
	waitFor(t, sending, "the open's round to send key-1")
	// A meeting ends while that send is in flight.
	returned := make(chan []string, 1)
	go func() {
		queue.mu.Lock()
		queue.rows = append(queue.rows, QueuedMessage{Key: "key-2", Target: "agent-2", InReplyTo: "evt-2", Text: "Nobody heard it."})
		queue.mu.Unlock()
		outbox.Send(context.Background())
		mu.Lock()
		returned <- slices.Clone(sent)
		mu.Unlock()
	}()
	waitFor(t, found, "the caller to find the round in flight")
	close(release)
	var atReturn []string
	select {
	case atReturn = <-returned:
	case <-time.After(testWait):
		t.Fatal("the caller behind the round did not return")
	}
	waitFor(t, opened, "the open's round to end")
	if !slices.Contains(atReturn, "key-2") {
		t.Fatalf("when the caller's Send returned the unit had sent %v, want key-2, the message it queued", atReturn)
	}
	if queue.left() != 0 || queue.reads.Load() != 2 {
		t.Fatalf("the unit owes %d after %d reads of the queue, want nothing owed after two: the open's round and the caller's own", queue.left(), queue.reads.Load())
	}
}

// TestARoundRunsUnderTheOpenRunNotItsCaller fails if a round runs under its
// caller's context instead of the open run's: the stop cancels the work the
// open runs as (session.Manager.StopBackground) before it closes the Envoy
// session, so that cancel must not cut off the open's send, and a meeting
// that ends then must still have its message sent.
func TestARoundRunsUnderTheOpenRunNotItsCaller(t *testing.T) {
	runParallel(t)
	queue := oneMessage()
	var mu sync.Mutex
	var sent []string
	sending, release := make(chan struct{}), make(chan struct{})
	var held, cutOff atomic.Bool
	outbox := NewOutbox(&OutboxConfig{Queue: queue, Logf: t.Logf,
		Send: func(ctx context.Context, _, _, _, key string) error {
			if key == "key-1" && !held.Swap(true) {
				close(sending)
				select {
				case <-release:
				case <-ctx.Done():
				case <-t.Context().Done(): // the test's end lets go a send it never released
					return t.Context().Err()
				}
				if ctx.Err() != nil {
					cutOff.Store(true)
					return ctx.Err()
				}
			}
			mu.Lock()
			sent = append(sent, key)
			mu.Unlock()
			return nil
		}})
	found := make(chan struct{})
	outbox.roundInFlight = func() { close(found) }
	working, stopWork := context.WithCancel(context.Background())
	defer stopWork()
	opened := make(chan struct{})
	go func() { outbox.EnvoyOpened(working, 1); close(opened) }()
	waitFor(t, sending, "the open's round to send key-1")
	// A meeting ends, under a context the stop does not cancel.
	returned := make(chan []string, 1)
	go func() {
		queue.mu.Lock()
		queue.rows = append(queue.rows, QueuedMessage{Key: "key-2", Target: "agent-2", InReplyTo: "evt-2", Text: "Nobody heard it."})
		queue.mu.Unlock()
		outbox.Send(context.WithoutCancel(working))
		mu.Lock()
		returned <- slices.Clone(sent)
		mu.Unlock()
	}()
	waitFor(t, found, "the meeting's end to find the open's round in flight")
	// The stop cancels the open's work; only then does the send go on.
	stopWork()
	close(release)
	var atReturn []string
	select {
	case atReturn = <-returned:
	case <-time.After(testWait):
		t.Fatal("the meeting's end did not return")
	}
	waitFor(t, opened, "the open's round to end")
	if cutOff.Load() {
		t.Fatal("the cancel of the open's own context cut off its send, want the round to run under the open run")
	}
	if !slices.Contains(atReturn, "key-1") || !slices.Contains(atReturn, "key-2") {
		t.Fatalf("when the end's Send returned the unit had sent %v, want key-1 and key-2", atReturn)
	}
}

// TestANewerOpenCutsTheOlderRunsSend fails if a send of a run the unit has
// left behind runs on after a newer run opened without a close of the older
// one: it would hold the turn the newer run's round waits for, on a session
// that is gone.
func TestANewerOpenCutsTheOlderRunsSend(t *testing.T) {
	runParallel(t)
	queue := oneMessage()
	var mu sync.Mutex
	var sent []string
	sending, giveUp := make(chan struct{}), make(chan struct{})
	var held, cutOff atomic.Bool
	outbox := NewOutbox(&OutboxConfig{Queue: queue, Logf: t.Logf,
		Send: func(ctx context.Context, _, _, _, key string) error {
			if !held.Swap(true) {
				close(sending)
				select {
				case <-ctx.Done():
					cutOff.Store(true)
					return ctx.Err()
				case <-giveUp:
					return errors.New("the test gave up on the first run's send")
				}
			}
			mu.Lock()
			sent = append(sent, key)
			mu.Unlock()
			return nil
		}})
	first := make(chan struct{})
	go func() { outbox.EnvoyOpened(context.Background(), 1); close(first) }()
	waitFor(t, sending, "the first run's round to send key-1")
	second := make(chan struct{})
	go func() { outbox.EnvoyOpened(context.Background(), 2); close(second) }()
	select {
	case <-second:
	case <-time.After(testWait):
		close(giveUp)
		<-second
		<-first
		t.Fatal("the newer open did not cut off the older run's send")
	}
	waitFor(t, first, "the first run's round to end")
	if !cutOff.Load() {
		t.Fatal("control: the first run's send was not cut off")
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(sent, []string{"key-1"}) || queue.left() != 0 {
		t.Fatalf("the second run sent %v and the unit owes %d, want key-1 sent once and nothing owed", sent, queue.left())
	}
}

// TestAnOpenOfTheRunAlreadyOpenKeepsItsRound fails if a second open of the
// run already open cuts off that run's send in flight, or does not send what
// was queued since: the run is the same, and so is its session.
func TestAnOpenOfTheRunAlreadyOpenKeepsItsRound(t *testing.T) {
	runParallel(t)
	queue := oneMessage()
	var mu sync.Mutex
	var sent []string
	sending, release := make(chan struct{}), make(chan struct{})
	var held, cutOff atomic.Bool
	outbox := NewOutbox(&OutboxConfig{Queue: queue, Logf: t.Logf,
		Send: func(ctx context.Context, _, _, _, key string) error {
			if key == "key-1" && !held.Swap(true) {
				close(sending)
				select {
				case <-release:
				case <-ctx.Done():
				case <-t.Context().Done(): // the test's end lets go a send it never released
					return t.Context().Err()
				}
				if ctx.Err() != nil {
					cutOff.Store(true)
					return ctx.Err()
				}
			}
			mu.Lock()
			sent = append(sent, key)
			mu.Unlock()
			return nil
		}})
	found := make(chan struct{})
	outbox.roundInFlight = func() { close(found) }
	opened := make(chan struct{})
	go func() { outbox.EnvoyOpened(context.Background(), 1); close(opened) }()
	waitFor(t, sending, "the open's round to send key-1")
	queue.mu.Lock()
	queue.rows = append(queue.rows, QueuedMessage{Key: "key-2", Target: "agent-2", InReplyTo: "evt-2", Text: "Nobody heard it."})
	queue.mu.Unlock()
	returned := make(chan []string, 1)
	go func() {
		outbox.EnvoyOpened(context.Background(), 1)
		mu.Lock()
		returned <- slices.Clone(sent)
		mu.Unlock()
	}()
	// The second open has passed its own run's check once it finds the
	// round in flight.
	waitFor(t, found, "the second open to find the round in flight")
	close(release)
	var atReturn []string
	select {
	case atReturn = <-returned:
	case <-time.After(testWait):
		t.Fatal("the second open did not return")
	}
	waitFor(t, opened, "the first open's round to end")
	if cutOff.Load() {
		t.Fatal("the second open of run 1 cut off that run's send in flight, want the run kept")
	}
	if !slices.Equal(atReturn, []string{"key-1", "key-2"}) || queue.left() != 0 {
		t.Fatalf("when the second open returned the unit had sent %v and owed %d, want key-1 then key-2 and nothing owed", atReturn, queue.left())
	}
}

// TestADoneCallerSendsNothing fails if a caller whose context is already
// done when it calls runs a round: a retry timer that fires after the stop
// would read the queue, and send, though nothing waits for it.
func TestADoneCallerSendsNothing(t *testing.T) {
	runParallel(t)
	queue := &countingMessages{}
	var sends atomic.Int64
	outbox := NewOutbox(&OutboxConfig{Queue: queue, Logf: t.Logf,
		Send: func(context.Context, string, string, string, string) error { sends.Add(1); return nil }})
	outbox.EnvoyOpened(context.Background(), 1)
	if queue.reads.Load() != 1 || sends.Load() != 0 {
		t.Fatalf("control: the open read the empty queue %d times and sent %d, want one read and no send", queue.reads.Load(), sends.Load())
	}
	queue.mu.Lock()
	queue.rows = append(queue.rows, QueuedMessage{Key: "key-1", Target: "agent-1", InReplyTo: "evt-1", Text: "Nobody heard it."})
	queue.mu.Unlock()
	done, cancel := context.WithCancel(context.Background())
	cancel()
	outbox.Send(done)
	if queue.reads.Load() != 1 || sends.Load() != 0 || queue.left() != 1 {
		t.Fatalf("a caller whose context was done read the queue %d more times and sent %d, and the unit owes %d; want no read, no send and the message kept", queue.reads.Load()-1, sends.Load(), queue.left())
	}
	// Control: a live caller sends it.
	outbox.Send(context.Background())
	if sends.Load() != 1 || queue.left() != 0 {
		t.Fatalf("control: a live caller sent %d and left %d owed, want the message sent", sends.Load(), queue.left())
	}
}

// TestAWaiterWhoseContextEndsStopsWaiting fails if a caller whose context
// ends while it waits for the round in flight keeps waiting: the stop that
// ended it would wait out that round, and then the caller's own.
func TestAWaiterWhoseContextEndsStopsWaiting(t *testing.T) {
	runParallel(t)
	queue := oneCountedMessage()
	sending, release := make(chan struct{}), make(chan struct{})
	outbox := NewOutbox(&OutboxConfig{Queue: queue, Logf: t.Logf,
		Send: func(context.Context, string, string, string, string) error {
			close(sending)
			select {
			case <-release:
			case <-t.Context().Done(): // the test's end lets go a send it never released
				return t.Context().Err()
			}
			return nil
		}})
	found := make(chan struct{})
	outbox.roundInFlight = func() { close(found) }
	opened := make(chan struct{})
	go func() { outbox.EnvoyOpened(context.Background(), 1); close(opened) }()
	waitFor(t, sending, "the open's round to send key-1")
	waiting, stopWaiting := context.WithCancel(context.Background())
	waited := make(chan struct{})
	go func() { outbox.Send(waiting); close(waited) }()
	waitFor(t, found, "the waiter to find the round in flight")
	stopWaiting()
	select {
	case <-waited:
	case <-time.After(testWait):
		close(release)
		<-waited
		<-opened
		t.Fatal("a waiter whose context ended kept waiting for the round in flight")
	}
	close(release)
	waitFor(t, opened, "the open's round to end")
	if queue.reads.Load() != 1 {
		t.Fatalf("the queue was read %d times, want once: the open's round, and no round for the waiter that stopped", queue.reads.Load())
	}
}

// TestAWaiterWhoseContextEndsAsTheTurnFreesRunsNoRound fails if a caller
// whose context ended before the round in flight gave up the turn can still
// run a round: at the stop, a retry's or an open's Send that was waiting
// would run one more round, which the stop waits for ahead of the meeting
// end's. Each try ends the waiter's context and the round in flight before
// the waiter waits, so both cases of its wait are ready together and Go's
// select may pick either; the tries make a pick of the turn certain to come.
func TestAWaiterWhoseContextEndsAsTheTurnFreesRunsNoRound(t *testing.T) {
	runParallel(t)
	const tries = 64
	ran := 0
	for range tries {
		queue := oneCountedMessage()
		sending, release := make(chan struct{}), make(chan struct{})
		outbox := NewOutbox(&OutboxConfig{Queue: queue, Logf: t.Logf,
			Send: func(context.Context, string, string, string, string) error {
				close(sending)
				<-release
				return nil
			}})
		opened := make(chan struct{})
		waiting, stopWaiting := context.WithCancel(context.Background())
		outbox.roundInFlight = func() {
			stopWaiting()
			close(release)
			<-opened // the open's round has given up the turn
		}
		go func() { outbox.EnvoyOpened(context.Background(), 1); close(opened) }()
		waitFor(t, sending, "the open's round to send key-1")
		outbox.Send(waiting)
		if queue.reads.Load() != 1 {
			ran++
		}
		outbox.EnvoyClosed(^uint64(0))
	}
	if ran != 0 {
		t.Fatalf("in %d of %d tries a caller whose context ended before the turn came free ran a round, want none", ran, tries)
	}
}

// TestARetryRunsAsTheGivenWork fails if a retry round runs outside the work
// the outbox was given (OutboxConfig.Go): the unit gives work its stop waits
// for and refuses once it has run, so a retry outside it could write the
// store while it closes.
func TestARetryRunsAsTheGivenWork(t *testing.T) {
	runParallel(t)
	clock := fakeclock.New(t, loopBase)
	const retry = 5 * time.Minute
	var works, sends, outside atomic.Int64
	var inside, opened atomic.Bool
	outbox := NewOutbox(&OutboxConfig{Queue: oneMessage(), Clock: clock, Retry: retry, Logf: t.Logf,
		Send: func(context.Context, string, string, string, string) error {
			sends.Add(1)
			if opened.Load() && !inside.Load() {
				outside.Add(1)
			}
			return errors.New("the listener did not answer")
		},
		Go: func(f func(context.Context)) {
			works.Add(1)
			inside.Store(true)
			defer inside.Store(false)
			f(context.Background())
		}})
	t.Cleanup(func() { outbox.EnvoyClosed(^uint64(0)) })
	outbox.EnvoyOpened(context.Background(), 1)
	if sends.Load() != 1 || works.Load() != 0 {
		t.Fatalf("control: the open sent %d and ran %d pieces of work, want one failed send and no work", sends.Load(), works.Load())
	}
	opened.Store(true)
	clock.Advance(retry)
	if works.Load() != 1 || sends.Load() != 2 || outside.Load() != 0 {
		t.Fatalf("after the retry the outbox ran %d pieces of work and sent %d in all, %d of them outside the work; want the retry's send inside one piece of work", works.Load(), sends.Load(), outside.Load())
	}
}

// TestASendSoonWithNoOpenRunStartsNoWork fails if SendSoon starts work while
// no Envoy run is open: the open sends the queue, and a delivery while the
// unit's Envoy session is closed would start work that sends nothing. The
// control is the same call once a run is open, which starts one piece of
// work that sends the message.
func TestASendSoonWithNoOpenRunStartsNoWork(t *testing.T) {
	runParallel(t)
	var works, sends atomic.Int64
	outbox := NewOutbox(&OutboxConfig{Queue: oneMessage(), Logf: t.Logf,
		Send: func(context.Context, string, string, string, string) error {
			sends.Add(1)
			return errors.New("the listener did not answer")
		},
		Go: func(f func(context.Context)) {
			works.Add(1)
			f(context.Background())
		}})
	t.Cleanup(func() { outbox.EnvoyClosed(^uint64(0)) })
	outbox.SendSoon()
	if works.Load() != 0 || sends.Load() != 0 {
		t.Fatalf("SendSoon with no Envoy run open started %d pieces of work and sent %d, want none", works.Load(), sends.Load())
	}
	outbox.EnvoyOpened(context.Background(), 1)
	sent := sends.Load()
	outbox.SendSoon()
	if works.Load() != 1 || sends.Load() != sent+1 {
		t.Fatalf("control: SendSoon with a run open started %d pieces of work and sent %d more, want one piece of work and one send", works.Load(), sends.Load()-sent)
	}
}

// TestManyCallersLoseNoMessageAndSendNoneTwice fails if, among many callers
// at once whose contexts are live, already done or cancelled at random, a
// message a live caller queued is still owed once every caller has
// returned, or any message is sent twice.
func TestManyCallersLoseNoMessageAndSendNoneTwice(t *testing.T) {
	runParallel(t)
	const rounds, callers = 20, 64
	seed := uint64(time.Now().UnixNano())
	t.Logf("seed %d", seed)
	random := rand.New(rand.NewPCG(seed, seed))
	for round := range rounds {
		queue := &heldMessages{}
		var mu sync.Mutex
		sends := map[string]int{}
		outbox := NewOutbox(&OutboxConfig{Queue: queue, Logf: t.Logf,
			Send: func(_ context.Context, _, _, _, key string) error {
				// A send takes a while, so callers find rounds in flight.
				time.Sleep(100 * time.Microsecond)
				mu.Lock()
				sends[key]++
				mu.Unlock()
				return nil
			}})
		outbox.EnvoyOpened(context.Background(), 1)
		start := make(chan struct{})
		var returned sync.WaitGroup
		live := map[string]bool{}
		for i := range callers {
			key := fmt.Sprintf("key-%d-%d", round, i)
			ctx, cancel := context.WithCancel(context.Background())
			kind, delay := random.IntN(3), time.Duration(random.IntN(2000))*time.Microsecond
			switch kind {
			case 0:
				live[key] = true
			case 1:
				cancel()
			}
			returned.Add(1)
			go func() {
				defer returned.Done()
				defer cancel()
				<-start
				if kind == 2 {
					go func() { time.Sleep(delay); cancel() }()
				}
				queue.mu.Lock()
				queue.rows = append(queue.rows, QueuedMessage{Key: key, Target: "agent-1", InReplyTo: "evt-1", Text: "Nobody heard it."})
				queue.mu.Unlock()
				outbox.Send(ctx)
			}()
		}
		close(start)
		allReturned := make(chan struct{})
		go func() { returned.Wait(); close(allReturned) }()
		waitFor(t, allReturned, "every caller to return")
		mu.Lock()
		for key := range live {
			if sends[key] != 1 {
				t.Errorf("round %d: a live caller's %s was sent %d times by the time every caller returned, want once", round, key, sends[key])
			}
		}
		for key, n := range sends {
			if n > 1 {
				t.Errorf("round %d: %s was sent %d times, want once at most", round, key, n)
			}
		}
		mu.Unlock()
		if t.Failed() {
			return
		}
	}
}

// TestAMessageQueuedAgainStartsItsTryingAfresh fails if the outbox remembers
// the first attempt of a message it no longer owes, and a retention rule by
// time spent trying then retires the same key, queued again, at once. A
// message leaves the queue in two ways: the outbox retires it, or the
// queue's owner removes it, as a user of a shared outbox may (the roster's
// last pointers ride on it too).
func TestAMessageQueuedAgainStartsItsTryingAfresh(t *testing.T) {
	runParallel(t)
	for name, retiredByOutbox := range map[string]bool{"retired by the outbox": true, "removed by the queue's owner": false} {
		t.Run(name, func(t *testing.T) {
			queue := oneMessage()
			clock := fakeclock.New(t, loopBase)
			var tried []time.Duration
			outbox := NewOutbox(&OutboxConfig{Queue: queue, Clock: clock, Logf: t.Logf,
				Send: func(context.Context, string, string, string, string) error {
					return errors.New("the listener did not answer")
				},
				Keep: func(_ *QueuedMessage, attempt SendAttempt) bool {
					tried = append(tried, attempt.Trying)
					return !retiredByOutbox
				}})
			outbox.EnvoyOpened(context.Background(), 1)
			if len(tried) != 1 || tried[0] != 0 {
				t.Fatalf("control: the first round tried %v, want one attempt at no time spent", tried)
			}
			if !retiredByOutbox {
				// The owner removes the row the outbox still owes, then a
				// round reads the queue without it.
				if err := queue.ForgetMessage("key-1"); err != nil {
					t.Fatal(err)
				}
				outbox.Send(context.Background())
			}
			if queue.left() != 0 {
				t.Fatalf("control: the queue still holds %d, want the message gone", queue.left())
			}
			// Three days on, the same key is queued again.
			clock.Advance(3 * 24 * time.Hour)
			queue.mu.Lock()
			queue.rows = append(queue.rows, QueuedMessage{Key: "key-1", Target: "agent-1", InReplyTo: "evt-1", Text: "Nobody heard it."})
			queue.mu.Unlock()
			outbox.Send(context.Background())
			if len(tried) != 2 || tried[1] != 0 {
				t.Fatalf("the round after it was queued again tried %v, want its own attempt at no time spent", tried)
			}
		})
	}
}

// TestAReopenedSessionTriesOnItsOwnSchedule fails if a message is tried
// twice, or earlier than the new run's own schedule, after the Envoy session
// closed and opened again, or if anything is sent or read once the unit has
// stopped. A retry the closed run armed must not fire into the run that
// follows it.
func TestAReopenedSessionTriesOnItsOwnSchedule(t *testing.T) {
	runParallel(t)
	queue := oneCountedMessage()
	clock := fakeclock.New(t, loopBase)
	var tries []time.Duration
	outbox := NewOutbox(&OutboxConfig{Queue: queue, Clock: clock, Retry: 5 * time.Minute, Logf: t.Logf,
		Send: func(context.Context, string, string, string, string) error {
			tries = append(tries, clock.Now().Sub(loopBase))
			return errors.New("the listener did not answer")
		}})
	outbox.EnvoyOpened(context.Background(), 1)
	// The voice is turned off a minute later and on again at once: the first
	// run's retry, due at five minutes, belongs to a session that is gone.
	clock.Advance(time.Minute)
	outbox.EnvoyClosed(1)
	outbox.EnvoyOpened(context.Background(), 2)
	clock.Advance(6 * time.Minute)
	want := []time.Duration{0, time.Minute, 6 * time.Minute}
	if !slices.Equal(tries, want) {
		t.Fatalf("the unit tried at %v, want %v: once at each open and once on the new run's retry", tries, want)
	}
	// The unit stops: nothing is sent, and the queue is not read again.
	outbox.EnvoyClosed(2)
	reads, sends := queue.reads.Load(), len(tries)
	clock.Advance(10 * 5 * time.Minute)
	if queue.reads.Load() != reads || len(tries) != sends {
		t.Fatalf("after the stop the unit read the queue %d more times and sent %d more, want none", queue.reads.Load()-reads, len(tries)-sends)
	}
}

// countingMessages is a queue in memory that counts its reads, which may
// come from any goroutine.
type countingMessages struct {
	heldMessages
	reads atomic.Int64
}

func (q *countingMessages) PendingMessages() ([]QueuedMessage, error) {
	q.reads.Add(1)
	return q.heldMessages.PendingMessages()
}

// oneCountedMessage is oneMessage's queue, counting its reads.
func oneCountedMessage() *countingMessages {
	queue := &countingMessages{}
	queue.rows = oneMessage().rows
	return queue
}

// TestASenderPanicKeepsItsMessageAndTheRound fails if a sender that panics
// takes the round with it: the rest of the queue would wait for the next
// round, and the message that panicked would be lost to the panic.
func TestASenderPanicKeepsItsMessageAndTheRound(t *testing.T) {
	runParallel(t)
	queue := oneMessage()
	queue.rows = append(queue.rows, QueuedMessage{Key: "key-2", Target: "agent-2", InReplyTo: "evt-2", Text: "Nobody heard it."})
	var sent []string
	outbox := NewOutbox(&OutboxConfig{Queue: queue, Logf: t.Logf,
		Send: func(_ context.Context, to, _, _, _ string) error {
			if to == "agent-1" {
				panic("the sender fell over")
			}
			sent = append(sent, to)
			return nil
		}})
	outbox.EnvoyOpened(context.Background(), 1)
	if len(sent) != 1 || sent[0] != "agent-2" {
		t.Fatalf("the round sent %v, want agent-2's message after the panic", sent)
	}
	if queue.left() != 1 {
		t.Fatalf("the queue holds %d, want the message that panicked", queue.left())
	}
}

// TestAnotherUserRunsOnTheSameOutbox fails if the outbox serves only the
// notices: the roster's last pointers hold on it too (INFRA-9984 R3), with a
// queue of their own and a rule that retires a pointer once Envoy stored it
// or reports the agent gone, instead of by the time spent trying.
func TestAnotherUserRunsOnTheSameOutbox(t *testing.T) {
	runParallel(t)
	pointers := &heldMessages{rows: []QueuedMessage{
		{Key: "pointer-live", Target: "agent-live", InReplyTo: "", Text: `{"session":"sess-1","ended":true}`, QueuedAt: loopBase},
		{Key: "pointer-gone", Target: "agent-gone", InReplyTo: "", Text: `{"session":"sess-1","ended":true}`, QueuedAt: loopBase},
	}}
	gone := &envoy.ListenerError{Path: "/v1/messages/send", Status: http.StatusNotFound, State: string(envoy.StateGone)}
	outbox := NewOutbox(&OutboxConfig{
		Queue: pointers,
		Send: func(_ context.Context, to, _, _, _ string) error {
			if to == "agent-gone" {
				return gone
			}
			return errors.New("the listener did not answer")
		},
		// The pointer's rule: keep it until Envoy stores it or reports the
		// agent gone, whatever time has passed.
		Keep: func(_ *QueuedMessage, attempt SendAttempt) bool {
			var refusal *envoy.ListenerError
			if errors.As(attempt.Err, &refusal) && refusal.State == string(envoy.StateGone) {
				return false
			}
			return attempt.Err != nil
		},
		Clock: fakeclock.New(t, loopBase),
		Logf:  t.Logf,
	})
	outbox.EnvoyOpened(context.Background(), 1)
	left, err := pointers.PendingMessages()
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 || left[0].Key != "pointer-live" {
		t.Fatalf("the round left %v, want the live agent's pointer alone", left)
	}
}
