package concierge

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// A sent message's task takes the Envoy event as its id (keySent, persist),
// which is how a reply finds it after a restart. A rekey that fails is
// written again until it lands.

// failingRekeys is the ledger with a rekey of a task that fails while
// failing is set, as a busy database does; failed counts the rekeys that
// failed.
type failingRekeys struct {
	Store
	mu      sync.Mutex
	failing bool
	failed  int
}

func (s *failingRekeys) RekeyVoiceTask(id, newID string) error {
	s.mu.Lock()
	failing := s.failing
	if failing {
		s.failed++
	}
	s.mu.Unlock()
	if failing {
		return errors.New("database is locked")
	}
	return s.Store.RekeyVoiceTask(id, newID)
}

// release makes the rekeys succeed from now on.
func (s *failingRekeys) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failing = false
}

// TestAQuestionWhoseRekeyFailedIsFoundAfterARestart fails if, after a send
// to a session whose task could not take its Envoy event as its id, and a
// restart of the Concierge over the same ledger before the reply came, the
// reply that names the event is not the task's answer. The rekeys fail from
// the send until just before the restart, as a database that was busy for a
// while. Control: the task kept its local id until then.
func TestAQuestionWhoseRekeyFailedIsFoundAfterARestart(t *testing.T) {
	r := newRig(t)
	r.name(t, "agent-7")
	ledger := &failingRekeys{Store: r.concierge.store, failing: true}
	r.concierge.store = ledger
	if result := r.run(t, "ask_agent", map[string]any{"session": "agent-7", "question": "Is the tap merged?"}); result["task_id"] != "evt-1" {
		t.Fatalf("ask_agent = %v, want the event id", result)
	}
	if _, err := r.store.VoiceTask("evt-1"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("control: the task took its event as its id (%v); the rekey did not fail", err)
	}
	ledger.release()
	r.concierge.Stop()
	next, err := New(&Config{Generator: r.model, Records: r.records, Store: r.store, Now: r.concierge.now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(next.Stop)
	next.SetAgents(r.agents)
	if err := next.Deliver(context.Background(), &envoy.Message{EventID: "reply-1", SourceSession: "agent-7", InReplyTo: "evt-1", Text: "It merged."}); err != nil {
		t.Fatalf("after the restart, the reply: %v", err)
	}
	if task, err := r.store.VoiceTask("evt-1"); err != nil || task.State != storage.VoiceTaskDone || task.AnswerWritten != "It merged." {
		t.Fatalf("after the restart, task evt-1 = %+v, %v; want done with the reply", task, err)
	}
}

// TestAReplyAfterAFailedRekeyIsTakenUnderTheEvent fails if a reply that
// names a task's event, delivered again until taken once the rekey that
// failed can land, does not leave the task answered under its event.
func TestAReplyAfterAFailedRekeyIsTakenUnderTheEvent(t *testing.T) {
	r := newRig(t)
	r.name(t, "agent-7")
	ledger := &failingRekeys{Store: r.concierge.store, failing: true}
	r.concierge.store = ledger
	r.run(t, "ask_agent", map[string]any{"session": "agent-7", "question": "Is the tap merged?"})
	if _, err := r.store.VoiceTask("evt-1"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("control: the task took its event as its id (%v); the rekey did not fail", err)
	}
	ledger.release()
	deliverUntilTaken(t, r.concierge, &envoy.Message{EventID: "reply-1", SourceSession: "agent-7", InReplyTo: "evt-1", Text: "It merged."})
	if task, err := r.store.VoiceTask("evt-1"); err != nil || task.State != storage.VoiceTaskDone || task.AnswerWritten != "It merged." {
		t.Fatalf("task evt-1 = %+v, %v; want done with the reply, under its event", task, err)
	}
}
