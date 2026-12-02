package concierge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// A send's task still has writes after its send: its rekey to the Envoy
// event, and the holder a role's publish reached. While they are pending, a
// reply to the task comes again (Deliver's error); once they land, the row is
// the only truth. No reply is acknowledged without its answer because one of
// those writes landed while the reply was read (Sol's third review of #226).

// gatedLedger is the ledger with holder writes and rekeys that fail while
// their gate is set, once only with once; afterRead, when set, runs once
// after a read of a task by the id afterReadOf names, or by any id when it
// names none; afterTasks, when set, runs once inside a read of a meeting's
// tasks.
type gatedLedger struct {
	Store
	mu                    sync.Mutex
	failHolder, failRekey bool
	once                  bool
	afterReadOf           string
	afterRead             func(storage.VoiceTask, error)
	afterTasks            func()
}

func (s *gatedLedger) SetVoiceTaskHolder(id, holder string) error {
	s.mu.Lock()
	fail := s.failHolder
	if s.once {
		s.failHolder = false
	}
	s.mu.Unlock()
	if fail {
		return errors.New("database is locked")
	}
	return s.Store.SetVoiceTaskHolder(id, holder)
}

func (s *gatedLedger) RekeyVoiceTask(id, event string) error {
	s.mu.Lock()
	fail := s.failRekey
	if s.once {
		s.failRekey = false
	}
	s.mu.Unlock()
	if fail {
		return errors.New("database is locked")
	}
	return s.Store.RekeyVoiceTask(id, event)
}

func (s *gatedLedger) VoiceTask(id string) (storage.VoiceTask, error) {
	task, err := s.Store.VoiceTask(id)
	s.mu.Lock()
	var hook func(storage.VoiceTask, error)
	if s.afterRead != nil && (s.afterReadOf == "" || id == s.afterReadOf) {
		hook, s.afterRead, s.afterReadOf = s.afterRead, nil, ""
	}
	s.mu.Unlock()
	if hook != nil {
		hook(task, err)
	}
	return task, err
}

func (s *gatedLedger) VoiceTasks(sessionID string) ([]storage.VoiceTask, error) {
	tasks, err := s.Store.VoiceTasks(sessionID)
	s.mu.Lock()
	hook := s.afterTasks
	s.afterTasks = nil
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	return tasks, err
}

// release makes every write succeed from now on.
func (s *gatedLedger) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failHolder, s.failRekey = false, false
}

// onRead runs hook once, after the next read of task id, or of any task
// for "".
func (s *gatedLedger) onRead(id string, hook func(storage.VoiceTask, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.afterReadOf, s.afterRead = id, hook
}

// onTasks runs hook once, inside the next read of a meeting's tasks.
func (s *gatedLedger) onTasks(hook func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.afterTasks = hook
}

// localIDOf is the id of the meeting's one task as its row holds it.
func localIDOf(t *testing.T, r *rig) string {
	t.Helper()
	tasks, err := r.store.VoiceTasks(r.exchange.SessionID)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("tasks = %+v, %v; want one", tasks, err)
	}
	return tasks[0].ID
}

// deliverUntilTaken delivers message as Envoy does: again, a little later,
// while Deliver answers an error, for at most 10 s. It returns how many
// deliveries answered an error.
func deliverUntilTaken(t *testing.T, c *Concierge, message *envoy.Message) int {
	t.Helper()
	again := 0
	for deadline := time.Now().Add(10 * time.Second); ; again++ {
		err := c.Deliver(context.Background(), message)
		if err == nil {
			return again
		}
		if time.Now().After(deadline) {
			t.Fatalf("the reply %s was answered an error for 10 s: %v", message.EventID, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// answeredAs fails unless task id holds text as its answer, held by holder.
func answeredAs(t *testing.T, r *rig, id, holder, text string) {
	t.Helper()
	if task, err := r.store.VoiceTask(id); err != nil || task.AnswerWritten != text || task.Holder != holder {
		t.Fatalf("task %s = %+v, %v; want answered %q, held by %s: the reply was lost", id, task, err, text, holder)
	}
}

// TestAReplyDuringAHolderRepairIsNotLost fails if a reply of the holder a
// role's publish reached, read while the write of that holder lands, is
// acknowledged without its answer. Control: the write had failed, and the
// stop's last attempt failed too.
func TestAReplyDuringAHolderRepairIsNotLost(t *testing.T) {
	r := newRig(t)
	researchRole(r, "desk-2")
	ledger := &gatedLedger{Store: r.concierge.store, failHolder: true}
	r.concierge.store = ledger
	sent := r.run(t, "ask_agent", map[string]any{"role": "wispr-research", "question": "Is the image built?"})
	event, _ := sent["task_id"].(string)
	r.concierge.Stop()
	if task := meetingTask(t, r); task.Holder != "session:desk-1" {
		t.Fatalf("control: task = %+v; want its holder write failed", task)
	}
	ledger.onRead("", func(storage.VoiceTask, error) {
		ledger.release()
		persistNow(t, r.concierge, event, event)
	})
	deliverUntilTaken(t, r.concierge, &envoy.Message{EventID: "reply-1", SourceSession: "desk-2", InReplyTo: event, Text: "It is built."})
	answeredAs(t, r, event, "session:desk-2", "It is built.")
}

// TestAReplyDuringAnEventLookupRekeyIsNotLost fails if a reply whose task's
// rekey lands right after the reply's first read of the ledger, by the
// event or the local id, is acknowledged without its answer.
func TestAReplyDuringAnEventLookupRekeyIsNotLost(t *testing.T) {
	r := newRig(t)
	r.name(t, "agent-7")
	ledger := &gatedLedger{Store: r.concierge.store, failRekey: true}
	r.concierge.store = ledger
	r.run(t, "ask_agent", map[string]any{"session": "agent-7", "question": "Is the tap merged?"})
	r.concierge.Stop()
	local := localIDOf(t, r)
	ledger.onRead("", func(storage.VoiceTask, error) {
		ledger.release()
		persistNow(t, r.concierge, local, "evt-1")
	})
	deliverUntilTaken(t, r.concierge, &envoy.Message{EventID: "reply-1", SourceSession: "agent-7", InReplyTo: "evt-1", Text: "It merged."})
	answeredAs(t, r, "evt-1", "session:agent-7", "It merged.")
}

// TestARecoveryReplyAfterALaterRekeyIsNotLost fails if the reply to the
// first request to reply again that the agent got, for a task whose rekey
// was pending when the agent's unthreaded message first came, is not the
// task's answer once the rekey landed, for a question and a notice.
func TestARecoveryReplyAfterALaterRekeyIsNotLost(t *testing.T) {
	for _, tc := range []struct{ tool, field string }{{"ask_agent", "question"}, {"tell_agent", "message"}} {
		t.Run(tc.tool, func(t *testing.T) {
			r := newRig(t)
			r.name(t, "agent-7")
			ledger := &gatedLedger{Store: r.concierge.store, failRekey: true}
			r.concierge.store = ledger
			r.run(t, tc.tool, map[string]any{"session": "agent-7", tc.field: "Is the tap merged?"})
			r.concierge.Stop()
			local := localIDOf(t, r)
			unthreaded := &envoy.Message{EventID: "unthreaded", SourceSession: "agent-7", Text: "It merged."}
			// While the rekey is pending: a request to reply again, or the
			// message comes again.
			_ = r.concierge.Deliver(context.Background(), unthreaded)
			ledger.release()
			persistNow(t, r.concierge, local, "evt-1")
			deliverUntilTaken(t, r.concierge, unthreaded)
			request := ""
			for i, m := range r.agents.sent {
				if m.InReplyTo == "unthreaded" {
					request = fmt.Sprintf("evt-%d", i+1)
					break
				}
			}
			if request == "" {
				t.Fatal("control: the unthreaded message got no request to reply again")
			}
			deliverUntilTaken(t, r.concierge, &envoy.Message{EventID: "reply-1", SourceSession: "agent-7", InReplyTo: request, Text: "It merged."})
			answeredAs(t, r, "evt-1", "session:agent-7", "It merged.")
		})
	}
}

// TestAReplyWhileTheRekeyIsPendingStoresNothing fails if a reply that names
// a task's event while the task's rekey is still pending is taken under the
// local id, where its announcement would name an id the row loses; or if,
// once the rekey landed, its answer and announcement do not name the event.
func TestAReplyWhileTheRekeyIsPendingStoresNothing(t *testing.T) {
	r := newRig(t)
	r.name(t, "agent-7")
	ledger := &gatedLedger{Store: r.concierge.store, failRekey: true}
	r.concierge.store = ledger
	r.run(t, "tell_agent", map[string]any{"session": "agent-7", "message": "The build passed."})
	local := localIDOf(t, r)
	reply := &envoy.Message{EventID: "reply-1", SourceSession: "agent-7", InReplyTo: "evt-1", Text: "Noted."}
	if err := r.concierge.Deliver(context.Background(), reply); err == nil {
		t.Error("a reply while the rekey is pending answered done, want an error so that it comes again")
	}
	if task, err := r.store.VoiceTask(local); err != nil || task.AnswerWritten != "" {
		t.Fatalf("task %s = %+v, %v; want nothing stored while the rekey is pending", local, task, err)
	}
	ledger.release()
	persistNow(t, r.concierge, local, "evt-1")
	deliverUntilTaken(t, r.concierge, reply)
	answeredAs(t, r, "evt-1", "session:agent-7", "Noted.")
	select {
	case answer := <-r.concierge.Answers():
		if answer.TaskID != "evt-1" {
			t.Fatalf("the announcement names task %s, want evt-1", answer.TaskID)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the answer was not announced")
	}
}

// TestAStopDuringASendStillPersists fails if a send that Stop came during,
// whose first holder write or rekey after the publish fails once, leaves the
// task's row without its event or its reached holder once Stop returns.
func TestAStopDuringASendStillPersists(t *testing.T) {
	for _, fault := range []string{"none", "holder", "rekey"} {
		t.Run(fault, func(t *testing.T) {
			r := newRig(t)
			researchRole(r, "desk-2")
			ledger := &gatedLedger{Store: r.concierge.store, failHolder: fault == "holder", failRekey: fault == "rekey", once: true}
			r.concierge.store = ledger
			started, release := make(chan struct{}), make(chan struct{})
			r.agents.onPublish = func(context.Context, string) error { close(started); <-release; return nil }
			result := make(chan error, 1)
			go func() {
				_, err := r.concierge.tools(&r.exchange).Run(context.Background(), voice.ToolCall{Name: "ask_agent", Args: json.RawMessage(`{"role":"wispr-research","question":"Is the image built?"}`)})
				result <- err
			}()
			<-started
			stopped := make(chan struct{})
			go func() { r.concierge.Stop(); close(stopped) }()
			<-r.concierge.life.Done()
			close(release)
			if err := <-result; err != nil && !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			<-stopped
			if task, err := r.store.VoiceTask("pub-1"); err != nil || task.Holder != "session:desk-2" {
				t.Fatalf("after Stop, task pub-1 = %+v, %v; want the event as its id and desk-2 as its holder", task, err)
			}
		})
	}
}

// TestATaskIsFoundWhileItsRekeyLands fails if a read of a task by its event,
// whose rekey lands right after the read's first look at the ledger, finds
// no task: a question then goes unreplaced, and a reply unanswered.
func TestATaskIsFoundWhileItsRekeyLands(t *testing.T) {
	r := newRig(t)
	r.name(t, "agent-7")
	ledger := &gatedLedger{Store: r.concierge.store, failRekey: true}
	r.concierge.store = ledger
	r.run(t, "ask_agent", map[string]any{"session": "agent-7", "question": "Is the tap merged?"})
	r.concierge.Stop()
	local := localIDOf(t, r)
	ledger.onRead("", func(storage.VoiceTask, error) {
		ledger.release()
		persistNow(t, r.concierge, local, "evt-1")
	})
	if task, err := r.concierge.task("evt-1"); err != nil || task.State != storage.VoiceTaskWorking {
		t.Fatalf("task(evt-1) = %+v, %v; want the question, working", task, err)
	}
}

// TestAReplaceEndsATaskWhoseRekeyLandedDuringTheSend fails if a newer
// question does not replace the older one to the same agent, and tell its
// agent so in reply to the older one's event, when the older one's rekey
// lands while the newer one is on its way.
func TestAReplaceEndsATaskWhoseRekeyLandedDuringTheSend(t *testing.T) {
	r := newRig(t)
	r.name(t, "agent-7")
	ledger := &gatedLedger{Store: r.concierge.store, failRekey: true}
	r.concierge.store = ledger
	r.run(t, "ask_agent", map[string]any{"session": "agent-7", "question": "Is the tap merged?"})
	local := localIDOf(t, r)
	r.agents.onSend = func(_ context.Context, eventID string) error {
		if eventID == "evt-2" {
			ledger.release()
			persistNow(t, r.concierge, local, "evt-1")
		}
		return nil
	}
	r.run(t, "ask_agent", map[string]any{"session": "agent-7", "question": "Is the release out?"})
	if task, err := r.store.VoiceTask("evt-1"); err != nil || task.State != storage.VoiceTaskReplaced {
		t.Fatalf("task evt-1 = %+v, %v; want it replaced", task, err)
	}
	told := false
	for _, m := range r.agents.sent {
		told = told || (m.Target == "agent-7" && m.InReplyTo == "evt-1" && m.Reply == envoy.ReplyNone)
	}
	if !told {
		t.Fatalf("sent %+v; want agent-7 told, in reply to evt-1, not to answer it", r.agents.sent)
	}
}

// TestANeverMindCancelsATaskWhoseRekeyLands fails if "Wispr, never mind"
// does not cancel the newest question, and tell its agent in reply to its
// event, when the question's rekey would land between the never mind's read
// of the meeting's questions and its cancel. The rekey is let land at that
// read, and waits at most 200 ms for it.
func TestANeverMindCancelsATaskWhoseRekeyLands(t *testing.T) {
	r := newRig(t)
	r.name(t, "agent-7")
	ledger := &gatedLedger{Store: r.concierge.store, failRekey: true}
	r.concierge.store = ledger
	r.run(t, "ask_agent", map[string]any{"session": "agent-7", "question": "Is the tap merged?"})
	local := localIDOf(t, r)
	landed := make(chan bool, 1)
	ledger.onTasks(func() {
		ledger.release()
		go func() { landed <- landWrites(r.concierge, local, "evt-1") }()
		select {
		case ok := <-landed:
			landed <- ok
		case <-time.After(200 * time.Millisecond):
		}
	})
	if cancelled, err := r.concierge.NeverMind(context.Background(), r.exchange.SessionID, r.concierge.QuestionsAsked()); err != nil || !cancelled {
		t.Fatalf("NeverMind = %v, %v; want the question cancelled", cancelled, err)
	}
	if !<-landed {
		t.Fatal("control: the rekey did not land")
	}
	if task, err := r.store.VoiceTask("evt-1"); err != nil || task.State != storage.VoiceTaskCancelled {
		t.Fatalf("task evt-1 = %+v, %v; want it cancelled", task, err)
	}
	told := false
	for _, m := range r.agents.sent {
		told = told || (m.Target == "agent-7" && m.InReplyTo == "evt-1" && m.Reply == envoy.ReplyNone)
	}
	if !told {
		t.Fatalf("sent %+v; want agent-7 told, in reply to evt-1, not to answer it", r.agents.sent)
	}
}

// TestAPendingTaskIsNamedByItsEvent fails if task_status or the model's
// state names a task whose rekey is pending by its local id, which the row
// loses once the rekey lands.
func TestAPendingTaskIsNamedByItsEvent(t *testing.T) {
	r := newRig(t)
	r.name(t, "agent-7")
	r.concierge.store = &gatedLedger{Store: r.concierge.store, failRekey: true}
	r.run(t, "ask_agent", map[string]any{"session": "agent-7", "question": "Is the tap merged?"})
	if localIDOf(t, r) == "evt-1" {
		t.Fatal("control: the rekey did not fail")
	}
	if status := r.run(t, "task_status", map[string]string{"id": "evt-1"}); status["task_id"] != "evt-1" {
		t.Errorf("task_status = %v, want it named evt-1", status)
	}
	if _, _, asked := r.concierge.meetingTasks(r.exchange.SessionID, nil, testNow); len(asked) != 1 || asked[0]["id"] != "evt-1" {
		t.Errorf("the state's questions = %v, want the one named evt-1", asked)
	}
}

// TestASendThatOutlivesItsTurnAndAStopStillKeysItsTask fails if an ask_agent
// send that outlives its turn (runCalls returns by the turn's deadline), and
// that Stop came during, leaves its task without its event as its id once
// Stop returns: the writes after the send run in the send's own admitted
// work, whichever goroutine runs the call.
func TestASendThatOutlivesItsTurnAndAStopStillKeysItsTask(t *testing.T) {
	r := newRig(t)
	r.concierge.answerBound, r.concierge.ackAfter = 500*time.Millisecond, time.Hour
	r.agents.states["agent-7"] = envoy.SessionInfo{SessionID: "agent-7", State: envoy.StateLive}
	started, release := make(chan struct{}), make(chan struct{})
	r.agents.onSend = func(context.Context, string) error { close(started); <-release; return nil }
	r.model.turns = [][]*genai.GenerateContentResponse{
		{chunk(call("ask", "ask_agent", map[string]any{"session": "agent-7", "question": "Is the work ready?"}, ""))},
		{chunk(text("I asked."))},
	}
	var spoken spokenTexts
	_ = r.concierge.Answer(context.Background(), &r.exchange, "Please ask the agent.", spoken.say)
	select {
	case <-started:
	default:
		t.Fatal("control: the turn ended before its send began")
	}
	stopped := make(chan struct{})
	go func() { r.concierge.Stop(); close(stopped) }()
	<-r.concierge.life.Done()
	close(release)
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Stop did not return within 10 s")
	}
	if task, err := r.store.VoiceTask("evt-1"); err != nil || task.State != storage.VoiceTaskWorking {
		t.Fatalf("after Stop, task evt-1 = %+v, %v; want the question under its event, working", task, err)
	}
}
