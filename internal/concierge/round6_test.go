package concierge

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// heldIssue is ABC-12, in progress, held by agent session agent-7, whose
// newest event is fresh unless stale is set.
func heldIssue(r *rig, holderKind string, stale bool) {
	r.records.issues["ABC-12"] = &dispatch.Issue{Key: "ABC-12", Title: "Realtime voice", Status: "in_progress", UpdatedAt: testNow.Add(-2 * time.Hour)}
	switch holderKind {
	case "session":
		r.records.issues["ABC-12"].Claim = &dispatch.Claim{Actor: actor("session", "agent-7", "Worker")}
		r.agents.states["agent-7"] = envoy.SessionInfo{SessionID: "agent-7", State: envoy.StateLive}
	case "person":
		r.records.issues["ABC-12"].Claim = &dispatch.Claim{Actor: actor("user", "lead@example.com", "")}
	}
	newest := testNow.Add(-5 * time.Minute)
	if stale {
		newest = testNow.Add(-2 * time.Hour)
	}
	r.records.events["ABC-12"] = []dispatch.Event{{Type: "comment.created", CreatedAt: newest, Actor: actor("user", "lead@example.com", ""), Payload: json.RawMessage(`{"body":"PR 80 is in review."}`)}}
}

func answerTurn(t *testing.T, r *rig, turn string) []said {
	t.Helper()
	var spoken []said
	if err := r.concierge.Answer(context.Background(), &r.exchange, turn, recorder(&spoken)); err != nil {
		t.Fatalf("Answer(%q): %v", turn, err)
	}
	return spoken
}

// TestFastAnswerFactsHaveSourcesAndAges (c-fast-answer, R6): the record of
// the key the turn names comes with 10 events, each with its age, and a fact
// the record does not hold is never spoken: the model writes once more, then
// the voice says R8's fixed sentence, after the question's key.
func TestFastAnswerFactsHaveSourcesAndAges(t *testing.T) {
	r := newRig(t)
	heldIssue(r, "none", false)
	r.model.turns = [][]*genai.GenerateContentResponse{
		{chunk(text("PR 81 merged an hour ago."))},
		{chunk(text("PR 81 is merged."))},
	}
	spoken := answerTurn(t, r, "what is happening with ABC-12")
	for _, s := range spoken {
		if strings.Contains(s.text, "81") {
			t.Fatalf("a pull request the record does not hold was spoken: %+v", spoken)
		}
	}
	if len(spoken) == 0 || spoken[0].text != "ABC-12: "+fixedSentence {
		t.Fatalf("spoken = %+v, want the fixed sentence first", spoken)
	}
	if limits := r.records.eventLimits(); !slices.Equal(limits, []int{recentEvents}) {
		t.Errorf("event reads asked for %v, want read_issue's %d alone", limits, recentEvents)
	}
	prompt := promptOf(t, r.model)
	if !strings.Contains(prompt, `"updated_ago":"2 hours ago"`) || !strings.Contains(prompt, `"when":"5 minutes ago"`) {
		t.Errorf("the record lacks the ages:\n%s", prompt)
	}

	r = newRig(t)
	heldIssue(r, "none", false)
	r.model.turns = [][]*genai.GenerateContentResponse{{chunk(text("ABC-12: PR 80 is in review, as of five minutes ago."))}}
	spoken = answerTurn(t, r, "what is happening with ABC-12")
	if len(spoken) == 0 || spoken[0].text != "ABC-12: PR 80 is in review, as of five minutes ago." {
		t.Fatalf("a fact that names the question's key was not spoken first: %+v", spoken)
	}
}

// TestConciergeBounds (R5, R6): one turn makes at most maxToolCalls tool
// calls of the model's and takes at most answerBound.
func TestConciergeBounds(t *testing.T) {
	if maxToolCalls != 24 || answerBound != 12*time.Second {
		t.Fatalf("bounds = %d calls, %v; want 24 and 12 s", maxToolCalls, answerBound)
	}
	r := newRig(t)
	heldIssue(r, "none", false)
	for range 20 {
		r.model.turns = append(r.model.turns, []*genai.GenerateContentResponse{chunk(
			call("a", "read_issue", map[string]any{"key": "ABC-12"}, ""),
			call("b", "read_issue", map[string]any{"key": "ABC-12"}, ""),
		)})
	}
	var spoken []said
	_ = r.concierge.Answer(context.Background(), &r.exchange, "what is it", recorder(&spoken))
	responses := 0
	for _, request := range r.model.requests {
		for _, part := range request[len(request)-1].Parts {
			if part.FunctionResponse != nil && part.FunctionResponse.Response["error"] == nil {
				responses++
			}
		}
	}
	if responses != maxToolCalls {
		t.Fatalf("the model's tools ran %d times, want %d", responses, maxToolCalls)
	}

	r = newRig(t)
	r.concierge.answerBound = 300 * time.Millisecond
	r.model.block = make(chan struct{})
	defer close(r.model.block)
	start := time.Now()
	_ = r.concierge.Answer(context.Background(), &r.exchange, "what is it", recorder(&spoken))
	if took := time.Since(start); took > time.Second {
		t.Fatalf("an answer whose model never answers took %v, want the bound", took)
	}
}

// TestTheAskRunsBesideTheFacts (c-fast-answer, R6): the model's text is
// spoken as it streams, before the round's calls run, so a slow Envoy holds
// no fact of the record back.
func TestTheAskRunsBesideTheFacts(t *testing.T) {
	const fact = "ABC-12: PR 80 is in review."
	r := newRig(t)
	heldIssue(r, "session", false)
	factSaid := make(chan struct{})
	var once sync.Once
	r.agents.onSend = func(context.Context, string) error {
		select {
		case <-factSaid:
			return nil
		case <-time.After(3 * time.Second):
			return errors.New("envoy: no answer in 3 s")
		}
	}
	r.model.turns = [][]*genai.GenerateContentResponse{
		{chunk(call("c1", "issue_holder", map[string]any{"key": "ABC-12"}, ""))},
		{chunk(text(fact+" "), call("c2", "ask_agent", map[string]any{"session": "agent-7", "question": "is the tap merged", "issue_key": "ABC-12"}, ""))},
		{chunk(text("I asked its agent."))},
	}
	var mu sync.Mutex
	var spoken []said
	say := func(_ context.Context, text string, mode voice.SayMode) error {
		mu.Lock()
		spoken = append(spoken, said{text, mode})
		mu.Unlock()
		if text == fact {
			once.Do(func() { close(factSaid) })
		}
		return nil
	}
	if err := r.concierge.Answer(context.Background(), &r.exchange, "is the tap on ABC-12 merged", say); err != nil {
		t.Fatalf("Answer: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(r.agents.sent) != 1 || len(spoken) == 0 || spoken[0].text != fact {
		t.Fatalf("spoken = %+v, sent %d; want the fact first, while the ask was sent", spoken, len(r.agents.sent))
	}
}

// TestTheAcknowledgementOnlyWhenNothingWasSaid (R6 (1)): a fact said before
// voice A's mark keeps its acknowledgement silent, however long the rest of
// the answer then takes. The mark is 500 ms here, and the rest of the answer
// takes a second past it.
func TestTheAcknowledgementOnlyWhenNothingWasSaid(t *testing.T) {
	r := newRig(t)
	heldIssue(r, "none", false)
	r.concierge.ackAfter = 500 * time.Millisecond
	r.model.turns = [][]*genai.GenerateContentResponse{
		{chunk(text("ABC-12: PR 80 is in review. "), call("c1", "read_issue", map[string]any{"key": "ABC-12"}, ""))},
		{chunk(text("It is in progress."))},
	}
	r.model.onCall = func(call int) {
		if call == 1 {
			time.Sleep(r.concierge.ackAfter + time.Second)
		}
	}
	spoken := answerTurn(t, r, "what is happening with ABC-12")
	if len(spoken) != 2 {
		t.Fatalf("spoken = %+v, want both facts", spoken)
	}
	for _, s := range spoken {
		if s.mode == voice.Ack {
			t.Fatalf("an acknowledgement after a fact was said: %q", s.text)
		}
	}
}

// TestSpeechDoesNotSpendTheAnswersBound (c-fast-answer, R6): a voice's Say
// returns once a sentence's audio is queued, at playback speed. The answer's
// bound is the Concierge's work, not the room's listening: a slow voice cuts
// no fact. Run 7 of the end-to-end test lost every fast answer this way.
func TestSpeechDoesNotSpendTheAnswersBound(t *testing.T) {
	r := newRig(t)
	r.concierge.answerBound = time.Second
	heldIssue(r, "none", false)
	r.model.turns = [][]*genai.GenerateContentResponse{{chunk(text("ABC-12 is in progress. PR 80 is in review. Its title is Realtime voice."))}}
	var mu sync.Mutex
	var spoken []string
	say := func(ctx context.Context, text string, _ voice.SayMode) error {
		select {
		case <-time.After(600 * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
		mu.Lock()
		defer mu.Unlock()
		spoken = append(spoken, text)
		return nil
	}
	if err := r.concierge.Answer(context.Background(), &r.exchange, "what is happening with ABC-12", say); err != nil {
		t.Fatalf("Answer with a voice that plays 600 ms a sentence and a 1 s bound: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(spoken) != 3 {
		t.Fatalf("spoken = %q, want all three facts", spoken)
	}
}

// TestAskAgentMessage (c-ask-holder, R7): the message holds the question's
// words, the pointer and the read-only line, and nothing else; a retry of the
// same question reuses its idempotency key.
func TestAskAgentMessage(t *testing.T) {
	r := newRig(t)
	r.name(t, "agent-7")
	r.agents.sendErr = errors.New("envoy: 503")
	args := map[string]string{"session": "agent-7", "question": "is the tap merged yet", "issue_key": "ABC-12"}
	if result := r.run(t, "ask_agent", args); result["error"] == nil {
		t.Fatalf("control: a failed send answered %v", result)
	}
	r.agents.sendErr = nil
	r.run(t, "ask_agent", args)
	if len(r.agents.attempts) != 2 || len(r.agents.sent) != 1 {
		t.Fatalf("attempts %d, sent %d; want 2 and 1", len(r.agents.attempts), len(r.agents.sent))
	}
	if first, retry := r.agents.attempts[0].IdempotencyKey, r.agents.attempts[1].IdempotencyKey; first == "" || first != retry {
		t.Fatalf("idempotency keys %q then %q, want one key reused", first, retry)
	}
	sent := r.agents.sent[0]
	if sent.Target != "agent-7" || sent.NoReply {
		t.Fatalf("send = %+v, want a reply asked of agent-7", sent)
	}
	want := "From the office meeting recorder (Ghost Wispr), on behalf of someone in the room it cannot identify.\n" +
		"This is a read-only question. Make no change because of it unless a person confirms the change in Dispatch.\n\n" +
		"Question about ABC-12: is the tap merged yet\n\n" +
		"Asked in Ghost Wispr session meeting-1, 09:59:52 to 10:00:00 UTC (19:52 to 20:00 into the session's recording). Its transcript, which honours deletions: https://unit.example/api/sessions/meeting-1\n\n" +
		"Reply to this message (envoy_send with in_reply_to) in three sentences or fewer. Your reply is read aloud in the room."
	if sent.Message != want {
		t.Fatalf("message =\n%s\nwant\n%s", sent.Message, want)
	}
}

// TestARepeatedQuestionKeepsItsAnswer (c-ask-holder, R7): Envoy stores
// nothing for a key it already holds, and answers with an event id that
// names no message.
//   - The same question again in one exchange, while the first waits, sends
//     nothing and replaces nothing.
//   - A retry after a send that Envoy stored but did not confirm reuses its
//     key. When Envoy answers that it holds it already, the holder may have
//     answered the event the unit never learned, and that reply was dropped:
//     the unit at once asks the holder to send its answer again, and that
//     reply lands on the task.
//   - A new question after a replace gets a key of its own, so it reaches
//     the holder.
func TestARepeatedQuestionKeepsItsAnswer(t *testing.T) {
	ask := map[string]string{"session": "agent-7", "question": "is the tap merged"}
	r := newRig(t)
	r.name(t, "agent-7")
	first := r.run(t, "ask_agent", ask)
	again := r.run(t, "ask_agent", ask)
	if len(r.agents.attempts) != 1 || again["task_id"] != first["task_id"] {
		t.Fatalf("the same question twice: attempts %d, tasks %v then %v; want one send and one task", len(r.agents.attempts), first["task_id"], again["task_id"])
	}
	if task, err := r.store.VoiceTask("evt-1"); err != nil || task.State != storage.VoiceTaskWorking {
		t.Fatalf("the first task = %+v, %v; want working", task, err)
	}
	r.run(t, "ask_agent", map[string]string{"session": "agent-7", "question": "who reviews it"})
	r.run(t, "ask_agent", ask)
	asked := 0
	for _, m := range r.agents.sent {
		if !m.NoReply && strings.Contains(m.Message, ": is the tap merged\n") {
			asked++
		}
	}
	if asked != 2 {
		t.Fatalf("the question reached the holder %d times; want twice, the second after its replace", asked)
	}

	r = newRig(t)
	r.name(t, "agent-7")
	r.agents.landedErr = errors.New("envoy: context deadline exceeded")
	if result := r.run(t, "ask_agent", ask); result["error"] != questionNotSent {
		t.Fatalf("control: a send that failed answered %v", result)
	}
	// The holder answers the question Envoy stored; the unit never learned
	// its event and holds no task for it, so the reply finds nothing.
	if err := r.concierge.Deliver(context.Background(), &envoy.Message{EventID: "reply-0", SourceSession: "agent-7", InReplyTo: "evt-1", Text: "Yes."}); err != nil {
		t.Fatal(err)
	}
	r.agents.landedErr = nil
	result := r.run(t, "ask_agent", ask)
	if keys := r.agents.attempts; len(keys) < 2 || keys[0].IdempotencyKey != keys[1].IdempotencyKey {
		t.Fatalf("attempts %+v, want one key reused", keys)
	}
	taskID, _ := result["task_id"].(string)
	if task, err := r.store.VoiceTask(taskID); err != nil || task.State != storage.VoiceTaskWorking {
		t.Fatalf("the retry's task %q = %+v, %v; want working", taskID, task, err)
	}
	if len(r.agents.sent) != 2 || r.agents.sent[1].NoReply || !strings.Contains(r.agents.sent[1].Message, "send that answer again") {
		t.Fatalf("sent %+v; want, at once, the request to send the answer again", r.agents.sent)
	}
	r.model.turns = [][]*genai.GenerateContentResponse{{chunk(text("Yes."))}}
	if err := r.concierge.Deliver(context.Background(), &envoy.Message{EventID: "reply-1", SourceSession: "agent-7", InReplyTo: "evt-2", Text: "Yes."}); err != nil {
		t.Fatal(err)
	}
	if task, _ := r.store.VoiceTask(taskID); task.State != storage.VoiceTaskDone || task.AnswerWritten != "Yes." {
		t.Fatalf("the task after the reply = %+v, want done with the answer", task)
	}
}

// TestNothingSentToAPersonOrNone (c-ask-holder, R7): with {person} or
// {none}, issue_holder names no session, so ask_agent sends nothing, even on
// "ask", and the model answers from the record.
func TestNothingSentToAPersonOrNone(t *testing.T) {
	for _, holder := range []string{"person", "none"} {
		r := newRig(t)
		heldIssue(r, holder, false)
		r.model.turns = [][]*genai.GenerateContentResponse{
			{chunk(call("c1", "issue_holder", map[string]any{"key": "ABC-12"}, ""))},
			{chunk(call("c2", "ask_agent", map[string]any{"session": "agent-7", "question": "is the tap merged", "issue_key": "ABC-12"}, ""))},
			{chunk(text("ABC-12: PR 80 is in review."))},
		}
		spoken := answerTurn(t, r, "ask the agent on ABC-12 whether the tap is merged")
		if len(r.agents.attempts) != 0 {
			t.Errorf("%s: sent %+v", holder, r.agents.attempts)
		}
		if len(spoken) == 0 || spoken[0].text != "ABC-12: PR 80 is in review." {
			t.Errorf("%s: spoken = %+v, want the record's fact", holder, spoken)
		}
	}
}

// TestLedgerStates (c-ask-holder, R7): a task goes working to done on its
// answer, to cancelled on "Wispr, never mind", and to replaced on a new
// question to the same holder in the same exchange; a cancel and a replace
// each send the holder a notice. A question in another exchange replaces
// nothing.
func TestLedgerStates(t *testing.T) {
	r := newRig(t)
	r.ask(t, "agent-7", "first", "")
	r.model.turns = [][]*genai.GenerateContentResponse{{chunk(text("Done."))}}
	if err := r.concierge.Deliver(context.Background(), &envoy.Message{EventID: "r1", SourceSession: "agent-7", InReplyTo: "evt-1", Text: "Done."}); err != nil {
		t.Fatal(err)
	}
	if task, _ := r.store.VoiceTask("evt-1"); task.State != storage.VoiceTaskDone {
		t.Fatalf("answered task = %s, want done", task.State)
	}

	r.ask(t, "agent-7", "second", "")
	r.ask(t, "agent-7", "third", "")
	if task, _ := r.store.VoiceTask("evt-2"); task.State != storage.VoiceTaskReplaced {
		t.Fatalf("the earlier question of the exchange = %s, want replaced", task.State)
	}
	notices := 0
	for _, sent := range r.agents.sent {
		if sent.NoReply {
			notices++
			if sent.InReplyTo != "evt-2" || !strings.Contains(sent.Message, "replaces it") {
				t.Errorf("replace notice = %+v", sent)
			}
		}
	}
	if notices != 1 {
		t.Fatalf("%d notices after a replace, want 1", notices)
	}

	other := r.exchange
	other.WakeAt = other.WakeAt.Add(time.Minute)
	r.records.issues["OTHER-1"] = claimed("OTHER-1", "session", "agent-7", "Worker")
	tools := r.concierge.tools(&other)
	raw, _ := json.Marshal(map[string]string{"key": "OTHER-1"})
	if _, err := tools.Run(context.Background(), voice.ToolCall{Name: "issue_holder", Args: raw}); err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(map[string]string{"session": "agent-7", "question": "fourth"})
	if _, err := tools.Run(context.Background(), voice.ToolCall{Name: "ask_agent", Args: raw}); err != nil {
		t.Fatal(err)
	}
	if task, _ := r.store.VoiceTask("evt-5"); task.State != storage.VoiceTaskWorking {
		t.Fatalf("the question of another exchange replaced: evt-5 %s", task.State)
	}
	if task, _ := r.store.VoiceTask("evt-3"); task.State != storage.VoiceTaskWorking {
		t.Fatalf("a question of another exchange replaced the earlier exchange's: evt-3 %s", task.State)
	}

	if cancelled, err := r.concierge.NeverMind(context.Background(), "meeting-1", r.concierge.QuestionsAsked()); err != nil || !cancelled {
		t.Fatalf("NeverMind = %v, %v; want the newest task cancelled", cancelled, err)
	}
	if task, _ := r.store.VoiceTask("evt-5"); task.State != storage.VoiceTaskCancelled {
		t.Fatalf("never mind left the newest task %s", task.State)
	}
}

// TestLedgerStoresNoRoomWords (c-ask-holder, R7): after a question and its
// answer, no column of voice_tasks holds the question's words, and only
// answer_written holds text.
func TestLedgerStoresNoRoomWords(t *testing.T) {
	r := newRig(t)
	r.ask(t, "agent-7", "zebra quartz pineapple", "ABC-12")
	r.model.turns = [][]*genai.GenerateContentResponse{{chunk(text("Mango."))}}
	if err := r.concierge.Deliver(context.Background(), &envoy.Message{EventID: "r", SourceSession: "agent-7", InReplyTo: "evt-1", Text: "Mango."}); err != nil {
		t.Fatal(err)
	}
	row := r.store.DB().QueryRow(`SELECT id, session_id, asked_at, issue_key, holder, state, answer_written, COALESCE(spoken_at, '') FROM voice_tasks`)
	var columns [8]string
	pointers := make([]any, len(columns))
	for i := range columns {
		pointers[i] = &columns[i]
	}
	if err := row.Scan(pointers...); err != nil {
		t.Fatal(err)
	}
	names := []string{"id", "session_id", "asked_at", "issue_key", "holder", "state", "answer_written", "spoken_at"}
	for i, value := range columns {
		if strings.Contains(value, "zebra") || strings.Contains(value, "quartz") {
			t.Errorf("%s holds the question's words: %q", names[i], value)
		}
		if names[i] != "answer_written" && strings.Contains(value, "Mango") {
			t.Errorf("%s holds the answer's text", names[i])
		}
	}
	if columns[6] != "Mango." {
		t.Errorf("answer_written = %q", columns[6])
	}
}

// TestIssueHolderIsTheToolsAnswer: IssueHolder, for the acceptance driver,
// answers exactly what the issue_holder tool answers.
func TestIssueHolderIsTheToolsAnswer(t *testing.T) {
	r := newRig(t)
	heldIssue(r, "session", false)
	got, err := r.concierge.IssueHolder(context.Background(), "ABC-12")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]string{"key": "ABC-12"})
	want, err := r.concierge.tools(&r.exchange).Run(context.Background(), voice.ToolCall{Name: "issue_holder", Args: raw})
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("IssueHolder = %s, want the tool's %s", got, want)
	}
}
