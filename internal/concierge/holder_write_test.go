package concierge

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// The holder a role's publish reached is the one whose reply counts (R7),
// also when the unit could not write that holder to the task's row: a local
// write that fails never loses the reply, in this run or after a restart.

// failingHolderWrites is the ledger with a write of a task's holder that
// fails while failing is set, as a busy database does; failed counts the
// writes that failed.
type failingHolderWrites struct {
	Store
	mu      sync.Mutex
	failing bool
	failed  int
}

func (s *failingHolderWrites) SetVoiceTaskHolder(id, holder string) error {
	s.mu.Lock()
	failing := s.failing
	if failing {
		s.failed++
	}
	s.mu.Unlock()
	if failing {
		return errors.New("database is locked")
	}
	return s.Store.SetVoiceTaskHolder(id, holder)
}

// release makes the holder writes succeed from now on.
func (s *failingHolderWrites) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failing = false
}

func (s *failingHolderWrites) failures() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failed
}

// askResearchDesk asks wispr-research, which desk-1 holds when it is read and
// desk-2 when the publish lands, with tool and a ledger whose holder writes
// fail until released; it returns the task's id. Control: the holder write
// failed, and the row still names desk-1.
func askResearchDesk(t *testing.T, r *rig, tool string) (string, *failingHolderWrites) {
	t.Helper()
	researchRole(r, "desk-2")
	ledger := &failingHolderWrites{Store: r.concierge.store, failing: true}
	r.concierge.store = ledger
	field := map[string]string{"ask_agent": "question", "tell_agent": "message"}[tool]
	sent := r.run(t, tool, map[string]any{"role": "wispr-research", field: "Is the image built?"})
	id, _ := sent["task_id"].(string)
	if id == "" {
		t.Fatalf("%s = %v", tool, sent)
	}
	if task := meetingTask(t, r); task.Holder != "session:desk-1" || ledger.failures() == 0 {
		t.Fatalf("control: the holder write did not fail: %+v, %d failures", task, ledger.failures())
	}
	return id, ledger
}

// meetingTask is the meeting's one task, by whatever id its row has.
func meetingTask(t *testing.T, r *rig) storage.VoiceTask {
	t.Helper()
	task, err := r.store.VoiceTask(localIDOf(t, r))
	if err != nil {
		t.Fatal(err)
	}
	return task
}

// TestTheReachedHoldersReplyOutlivesAFailedHolderWrite fails if, after a
// takeover the task's row could not record, the reply of the holder the
// publish reached, live or a stopped Legion agent the listener handed the
// message to, is not the task's answer, with that holder written to its row;
// or if the reply of the holder the role's read named, which never got the
// message, is: while the write is pending it comes again, and once the
// write landed it answers nothing.
func TestTheReachedHoldersReplyOutlivesAFailedHolderWrite(t *testing.T) {
	for _, tool := range []string{"ask_agent", "tell_agent"} {
		for _, state := range []envoy.SessionState{envoy.StateLive, envoy.StateGone} {
			t.Run(tool+"/"+string(state), func(t *testing.T) {
				r := newRig(t)
				r.agents.reachState = state
				id, ledger := askResearchDesk(t, r, tool)
				wrong := &envoy.Message{EventID: "reply-0", SourceSession: "desk-1", InReplyTo: id, Text: "Nothing."}
				if err := r.concierge.Deliver(context.Background(), wrong); err == nil {
					t.Fatal("the read's holder's reply, while the holder write is pending, answered done, want it to come again")
				}
				ledger.release()
				deliverUntilTaken(t, r.concierge, wrong)
				if task := meetingTask(t, r); task.State != storage.VoiceTaskWorking {
					t.Fatalf("the read's holder, which got no message, answered the task: %+v", task)
				}
				deliverUntilTaken(t, r.concierge, &envoy.Message{EventID: "reply-1", SourceSession: "desk-2", InReplyTo: id, Text: "Yes, it is built."})
				answeredAs(t, r, id, "session:desk-2", "Yes, it is built.")
			})
		}
	}
}

// TestAReplyWhoseHolderCannotBeWrittenComesAgain fails if the reached
// holder's reply, while its holder still cannot be written to the task's
// row, answers no error (the frame done) with the task unanswered, or is
// taken with the row naming another holder; or if, once the write succeeds,
// the reply that comes again is not the task's answer.
func TestAReplyWhoseHolderCannotBeWrittenComesAgain(t *testing.T) {
	r := newRig(t)
	id, ledger := askResearchDesk(t, r, "ask_agent")
	reply := &envoy.Message{EventID: "reply-1", SourceSession: "desk-2", InReplyTo: id, Text: "Yes."}
	if err := r.concierge.Deliver(context.Background(), reply); err == nil {
		t.Fatal("the reply answered done while its holder could not be written, want an error so that it comes again")
	}
	if task := meetingTask(t, r); task.State != storage.VoiceTaskWorking || task.AnswerWritten != "" || task.Holder != "session:desk-1" {
		t.Fatalf("task = %+v; want it working, unanswered, its row unchanged", task)
	}
	ledger.release()
	deliverUntilTaken(t, r.concierge, reply)
	answeredAs(t, r, id, "session:desk-2", "Yes.")
}

// TestANeverMindTellsTheReachedHolder fails if, after a takeover the task's
// row could not record, task_status names any holder but the one the
// publish reached, or "Wispr, never mind" tells the holder the role's read
// named, which never got the message, that its task was cancelled.
func TestANeverMindTellsTheReachedHolder(t *testing.T) {
	r := newRig(t)
	id, _ := askResearchDesk(t, r, "ask_agent")
	if status := r.run(t, "task_status", map[string]any{"id": id}); status["holder"] != "desk-2" {
		t.Errorf("task_status = %v, want desk-2 as its holder", status)
	}
	if cancelled, err := r.concierge.NeverMind(context.Background(), "meeting-1", r.concierge.QuestionsAsked()); err != nil || !cancelled {
		t.Fatalf("NeverMind = %v, %v; want the question cancelled", cancelled, err)
	}
	var told []string
	for _, m := range r.agents.sent {
		told = append(told, m.Target)
	}
	if len(told) != 1 || told[0] != "desk-2" {
		t.Fatalf("the cancel went to %q, want desk-2 alone", told)
	}
}

// TestTheReachedHolderSurvivesARestart fails if, after a takeover whose
// holder write failed and a restart of the Concierge over the same ledger
// before any reply came, the reply of the holder the publish reached is not
// the task's answer, or the reply of the holder the role's read named, which
// got no message, is. The writes fail from the publish until just before the
// restart, as a database that was busy for a while.
func TestTheReachedHolderSurvivesARestart(t *testing.T) {
	for _, tool := range []string{"ask_agent", "tell_agent"} {
		t.Run(tool, func(t *testing.T) {
			r := newRig(t)
			id, ledger := askResearchDesk(t, r, tool)
			ledger.release()
			r.concierge.Stop()
			next, err := New(&Config{Generator: r.model, Records: r.records, Store: r.store, Now: r.concierge.now})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(next.Stop)
			next.SetAgents(r.agents)
			if err := next.Deliver(context.Background(), &envoy.Message{EventID: "reply-0", SourceSession: "desk-1", InReplyTo: id, Text: "Nothing."}); err != nil {
				t.Fatal(err)
			}
			if task, _ := r.store.VoiceTask(id); task.State != storage.VoiceTaskWorking {
				t.Fatalf("after the restart, the read's holder, which got no message, answered the task: %+v", task)
			}
			if err := next.Deliver(context.Background(), &envoy.Message{EventID: "reply-1", SourceSession: "desk-2", InReplyTo: id, Text: "Yes, it is built."}); err != nil {
				t.Fatalf("after the restart, the reached holder's reply: %v", err)
			}
			if task, err := r.store.VoiceTask(id); err != nil || task.State != storage.VoiceTaskDone || task.AnswerWritten != "Yes, it is built." || task.Holder != "session:desk-2" {
				t.Fatalf("after the restart, task = %+v, %v; want done with desk-2's reply, held by desk-2", task, err)
			}
		})
	}
}
