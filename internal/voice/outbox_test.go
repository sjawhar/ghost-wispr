package voice

import (
	"context"
	"errors"
	"net/http"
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
