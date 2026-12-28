package voice

import (
	"context"
	"errors"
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
	outbox := NewOutbox(OutboxConfig{Queue: queue, Logf: t.Logf,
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
	outbox := NewOutbox(OutboxConfig{Queue: queue, Logf: t.Logf,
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
	outbox := NewOutbox(OutboxConfig{Queue: queue, Logf: t.Logf,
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

// TestAMessageQueuedDuringARoundGoesWithThatRound fails if a caller that
// finds a round in flight loses its message to the next meeting's end: the
// round in flight read the queue before that message existed, so it must
// read it once more before it ends.
func TestAMessageQueuedDuringARoundGoesWithThatRound(t *testing.T) {
	runParallel(t)
	queue := oneMessage()
	var sent []string
	outbox := NewOutbox(OutboxConfig{Queue: queue, Logf: t.Logf})
	outbox.send = func(_ context.Context, to, _, _, _ string) error {
		sent = append(sent, to)
		if to == "agent-1" {
			// A meeting ends while this send is in flight: its round finds
			// this one running and leaves the new message to it.
			queue.mu.Lock()
			queue.rows = append(queue.rows, QueuedMessage{Key: "key-2", Target: "agent-2", InReplyTo: "evt-2", Text: "Nobody heard it."})
			queue.mu.Unlock()
			outbox.Send(context.Background())
		}
		return nil
	}
	outbox.EnvoyOpened(context.Background(), 1)
	if len(sent) != 2 || sent[1] != "agent-2" {
		t.Fatalf("the round sent %v, want the message queued while it ran to follow", sent)
	}
	if queue.left() != 0 {
		t.Fatalf("the queue holds %d, want nothing owed", queue.left())
	}
}

// TestALateCallerIsHeardWhenTheRoundEndsBesideIt fails if a caller can go
// unheard when the round in flight ends just as it calls: the round gives up
// its turn and finds nobody asked, in the instant before the caller asks.
// The caller is held after it asked and before it bids until the round has
// ended, so wherever a later change puts the ask after the bid, this caller
// has not asked when the round looks; its message must still go with that
// round, and the caller, once let go, must run no round of its own.
func TestALateCallerIsHeardWhenTheRoundEndsBesideIt(t *testing.T) {
	runParallel(t)
	queue := oneMessage()
	var mu sync.Mutex
	var sent []string
	var reads atomic.Int64
	late, release, lateDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var lateCalls atomic.Bool
	outbox := NewOutbox(OutboxConfig{Queue: readCounter{MessageQueue: queue, reads: &reads}, Logf: t.Logf})
	outbox.competing = func() {
		if lateCalls.Load() {
			close(late)
			<-release
		}
	}
	outbox.send = func(_ context.Context, to, _, _, _ string) error {
		mu.Lock()
		sent = append(sent, to)
		mu.Unlock()
		if to == "agent-1" {
			queue.mu.Lock()
			queue.rows = append(queue.rows, QueuedMessage{Key: "key-2", Target: "agent-2", InReplyTo: "evt-2", Text: "Nobody heard it."})
			queue.mu.Unlock()
			lateCalls.Store(true)
			go func() { outbox.Send(context.Background()); close(lateDone) }()
			select {
			case <-late:
			case <-time.After(testWait):
				t.Error("the late caller did not reach its bid")
			}
		}
		return nil
	}
	outbox.EnvoyOpened(context.Background(), 1)
	mu.Lock()
	ended := slices.Clone(sent)
	mu.Unlock()
	close(release)
	select {
	case <-lateDone:
	case <-time.After(testWait):
		t.Fatal("the late caller did not return")
	}
	if !slices.Equal(ended, []string{"agent-1", "agent-2"}) {
		t.Fatalf("the round ended having sent %v, want the late caller's message to follow in that round", ended)
	}
	if reads.Load() != 2 {
		t.Fatalf("the queue was read %d times, want two: the round's and its read for the late caller, and none by the caller it served", reads.Load())
	}
}

// TestTheStopsCutOffRoundStillSendsALiveCallersMessage fails if a message
// waits for a later trigger because the round it was left to is the one the
// stop cut off: a meeting that ends as the unit stops asks under a context
// the stop does not cancel, so its notice must go while the Envoy session is
// still open.
func TestTheStopsCutOffRoundStillSendsALiveCallersMessage(t *testing.T) {
	runParallel(t)
	queue := oneMessage()
	stopping, stop := context.WithCancel(context.Background())
	var sent []string
	cutOff := false
	outbox := NewOutbox(OutboxConfig{Queue: queue, Logf: t.Logf})
	outbox.send = func(ctx context.Context, to, _, _, _ string) error {
		if !cutOff {
			cutOff = true
			stop()
			queue.mu.Lock()
			queue.rows = append(queue.rows, QueuedMessage{Key: "key-2", Target: "agent-2", InReplyTo: "evt-2", Text: "Nobody heard it."})
			queue.mu.Unlock()
			outbox.Send(context.WithoutCancel(stopping))
			return ctx.Err()
		}
		sent = append(sent, to)
		return nil
	}
	outbox.EnvoyOpened(stopping, 1)
	if !slices.Equal(sent, []string{"agent-1", "agent-2"}) || queue.left() != 0 {
		t.Fatalf("after the stop cut off its round the unit sent %v and owes %d, want both messages sent for the caller the stop did not cut off", sent, queue.left())
	}
}

// TestACutOffCallerTakesNoRoundFromALiveOne fails if a caller whose context
// is already done, such as a retry timer that fires after the stop, takes
// over the round a live caller asked for: that round would break before it
// sent the live caller's message.
func TestACutOffCallerTakesNoRoundFromALiveOne(t *testing.T) {
	runParallel(t)
	queue := oneMessage()
	stopped, stop := context.WithCancel(context.Background())
	stop()
	var sent []string
	outbox := NewOutbox(OutboxConfig{Queue: queue, Logf: t.Logf})
	outbox.send = func(_ context.Context, to, _, _, _ string) error {
		sent = append(sent, to)
		if to == "agent-1" {
			queue.mu.Lock()
			queue.rows = append(queue.rows, QueuedMessage{Key: "key-2", Target: "agent-2", InReplyTo: "evt-2", Text: "Nobody heard it."})
			queue.mu.Unlock()
			outbox.Send(context.Background())
			outbox.Send(stopped)
		}
		return nil
	}
	outbox.EnvoyOpened(context.Background(), 1)
	if !slices.Equal(sent, []string{"agent-1", "agent-2"}) || queue.left() != 0 {
		t.Fatalf("the round sent %v and the queue owes %d, want the live caller's message sent", sent, queue.left())
	}
}

// TestARoundTheStopCutOffArmsNoRetry fails if a round whose context the
// stop has cancelled arms a retry: under that context every later round
// breaks before it sends and arms another, so the timer would read the
// queue every retry period until the process exits.
func TestARoundTheStopCutOffArmsNoRetry(t *testing.T) {
	runParallel(t)
	queue := &countingMessages{heldMessages: *oneMessage()}
	clock := fakeclock.New(t, loopBase)
	var sends int
	const retry = 5 * time.Minute
	outbox := NewOutbox(OutboxConfig{Queue: queue, Clock: clock, Retry: retry, Logf: t.Logf,
		Send: func(context.Context, string, string, string, string) error { sends++; return nil }})
	t.Cleanup(func() { outbox.EnvoyClosed(^uint64(0)) })
	stopping, stop := context.WithCancel(context.Background())
	stop()
	outbox.EnvoyOpened(stopping, 1)
	if queue.reads != 1 || sends != 0 || queue.left() != 1 {
		t.Fatalf("control: the cut-off round read %d times, sent %d and left %d, want one read, no send and the message kept", queue.reads, sends, queue.left())
	}
	clock.Advance(10 * retry)
	if queue.reads != 1 {
		t.Fatalf("after the stop the unit read the queue %d more times, want none", queue.reads-1)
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
			outbox := NewOutbox(OutboxConfig{Queue: queue, Clock: clock, Logf: t.Logf,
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
	queue := &countingMessages{heldMessages: *oneMessage()}
	clock := fakeclock.New(t, loopBase)
	var tries []time.Duration
	outbox := NewOutbox(OutboxConfig{Queue: queue, Clock: clock, Retry: 5 * time.Minute, Logf: t.Logf,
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
	reads, sends := queue.reads, len(tries)
	clock.Advance(10 * 5 * time.Minute)
	if queue.reads != reads || len(tries) != sends {
		t.Fatalf("after the stop the unit read the queue %d more times and sent %d more, want none", queue.reads-reads, len(tries)-sends)
	}
}

// countingMessages is a queue that counts its reads.
type countingMessages struct {
	heldMessages
	reads int
}

func (q *countingMessages) PendingMessages() ([]QueuedMessage, error) {
	q.reads++
	return q.heldMessages.PendingMessages()
}

// readCounter counts a queue's reads, which may come from any goroutine.
type readCounter struct {
	MessageQueue
	reads *atomic.Int64
}

func (q readCounter) PendingMessages() ([]QueuedMessage, error) {
	q.reads.Add(1)
	return q.MessageQueue.PendingMessages()
}

// TestASenderPanicKeepsItsMessageAndTheRound fails if a sender that panics
// takes the round with it: the rest of the queue would wait for the next
// round, and the message that panicked would be lost to the panic.
func TestASenderPanicKeepsItsMessageAndTheRound(t *testing.T) {
	runParallel(t)
	queue := oneMessage()
	queue.rows = append(queue.rows, QueuedMessage{Key: "key-2", Target: "agent-2", InReplyTo: "evt-2", Text: "Nobody heard it."})
	var sent []string
	outbox := NewOutbox(OutboxConfig{Queue: queue, Logf: t.Logf,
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
	outbox := NewOutbox(OutboxConfig{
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
