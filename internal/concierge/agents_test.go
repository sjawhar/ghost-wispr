package concierge

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"google.golang.org/genai"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// The Concierge reaches any agent session Envoy lists and any Envoy role
// (R7 of dispatch://INFRA-4592): find_agents, ask_agent and tell_agent to a
// session or a role, each message one Envoy message and one ledger row.

// TestFindAgentsMakesEveryListedSessionReachable fails if find_agents does
// not list Envoy's sessions, live first, without the unit's own; or if a
// session it listed cannot then be asked. Negative control: a session id
// Envoy does not know is refused and nothing is sent.
func TestFindAgentsMakesEveryListedSessionReachable(t *testing.T) {
	r := newRig(t)
	r.agents.listed = []envoy.ListedSession{
		{SessionID: "agent-8", State: envoy.StateUnresponsive, Title: "Worker · ABC-13", Dir: "/work/abc"},
		{SessionID: r.agents.id, State: envoy.StateLive, Title: "Office recorder"},
		{SessionID: "agent-7", State: envoy.StateLive, Title: "Legion architect · ABC-12", Dir: "/work/abc", Roles: []string{"legion-abc-architect"}},
	}
	r.agents.recipients = map[string]envoy.SessionState{"agent-8": envoy.StateUnresponsive}
	found := r.run(t, "find_agents", map[string]any{"dir": "abc"})
	sessions := listOf(t, found, "sessions")
	if len(sessions) != 2 || sessions[0]["session"] != "agent-7" || sessions[1]["session"] != "agent-8" || sessions[1]["state"] != "unresponsive" {
		t.Fatalf("find_agents = %v, want agent-7 then agent-8, and not the unit itself", sessions)
	}
	if got := r.agents.sessionQueries(); len(got) != 1 || got[0] != [2]string{"", "abc"} {
		t.Errorf("Envoy was asked %v, want the one directory filter", got)
	}
	asked := r.run(t, "ask_agent", map[string]any{"session": "agent-8", "question": "Is the tap merged?"})
	if asked["task_id"] == nil || !strings.Contains(asked["note"].(string), "not running now") {
		t.Fatalf("ask_agent to the unresponsive session = %v, want it sent and said so", asked)
	}
	if invented := r.run(t, "ask_agent", map[string]any{"session": "agent-99", "question": "Is the tap merged?"}); invented["error"] == nil {
		t.Fatalf("ask_agent to a session Envoy does not know = %v, want a refusal", invented)
	}
	if len(r.agents.sent) != 1 || r.agents.sent[0].Target != "agent-8" {
		t.Fatalf("sent = %+v, want the one question to agent-8", r.agents.sent)
	}
}

// TestARoleGetsAMessageOnlyWhileALiveSessionHoldsIt fails if a message to a
// role is published with no read of its holder, kept for a later holder, or
// sent when no live session holds it; or if its task does not name the role
// as its target and the holder as the session its reply comes from.
func TestARoleGetsAMessageOnlyWhileALiveSessionHoldsIt(t *testing.T) {
	r := newRig(t)
	r.agents.roles = map[string]envoy.RoleHolder{
		"abc-controller": {Role: "abc-controller", Holder: "ctl-1", HolderState: envoy.StateLive, Title: "Legion controller · ABC"},
		"wispr-research": {Role: "wispr-research", Holder: "desk-1", HolderState: envoy.StateUnresponsive, Reason: "holder_lapsed", LastSeen: testNow.Add(-7 * time.Minute)},
	}
	told := r.run(t, "tell_agent", map[string]any{"role": "abc-controller", "message": "The room wants an issue for the budget review.", "issue_key": "ABC-12"})
	id, _ := told["task_id"].(string)
	if id == "" {
		t.Fatalf("tell_agent to a held role = %v", told)
	}
	if len(r.agents.published) != 1 {
		t.Fatalf("published = %+v, want one message", r.agents.published)
	}
	published := r.agents.published[0]
	if published.Role != "abc-controller" || published.Reply != envoy.ReplyOptional || !strings.HasSuffix(published.Message, informationLine) {
		t.Errorf("the publish = %+v, want a notice to the role that takes a reply and ends with the information line", published)
	}
	task, err := r.store.VoiceTask(id)
	if err != nil || task.Kind != storage.VoiceTaskNotice || task.Target != "role:abc-controller" || task.Holder != "session:ctl-1" || task.IssueKey != "ABC-12" {
		t.Fatalf("task = %+v, %v; want a notice to the role, held by ctl-1", task, err)
	}
	lapsed := r.run(t, "ask_agent", map[string]any{"role": "wispr-research", "question": "What changed in the image?"})
	if lapsed["error"] == nil || !strings.Contains(lapsed["error"].(string), "7 minutes ago") {
		t.Fatalf("ask_agent to a role with no live holder = %v, want a refusal that says when it was last seen", lapsed)
	}
	if len(r.agents.published) != 1 {
		t.Fatalf("a role with no live holder got a message: %+v", r.agents.published)
	}
	// A holder that left between the read and the publish: Envoy refuses
	// the publish 404, and nothing is kept.
	r.agents.publishErr = &envoy.ListenerError{Path: "/v1/messages/publish", Status: http.StatusNotFound, Reason: "holder_lapsed"}
	gone := r.run(t, "ask_agent", map[string]any{"role": "abc-controller", "question": "Who works the budget?"})
	if gone["error"] == nil || !strings.Contains(gone["error"].(string), "No live session holds the role abc-controller now") {
		t.Fatalf("a publish Envoy refused 404 = %v", gone)
	}
	if tasks, err := r.store.VoiceTasks("meeting-1"); err != nil || len(tasks) != 1 {
		t.Fatalf("tasks = %+v, %v; want only the notice, the refused publish's task removed", tasks, err)
	}
}

// TestEveryMessageCarriesItsRequestPointerAndInformationLine fails if a
// message to an agent leaves out who sends it and that its reply is read
// aloud, the request, the pointer to the meeting, or the information line
// (R7, R22); holds more than 1,500 characters; or holds other meeting text.
func TestEveryMessageCarriesItsRequestPointerAndInformationLine(t *testing.T) {
	r := newRig(t)
	r.concierge.publicURL = "https://recorder.example"
	r.exchange.Recent = []voice.TurnText{{Speaker: 1, Text: "the secret budget is forty thousand", At: testNow.Add(-time.Minute)}}
	r.agents.listed = []envoy.ListedSession{{SessionID: "agent-7", State: envoy.StateLive, Title: "Worker · ABC-12"}}
	r.run(t, "find_agents", map[string]any{"title": "ABC-12"})
	for _, tool := range []struct{ name, field, kind string }{{"ask_agent", "question", "Question"}, {"tell_agent", "message", "Notice"}} {
		r.run(t, tool.name, map[string]any{"session": "agent-7", tool.field: "Is the tap merged?", "issue_key": "ABC-12"})
		message := r.agents.sent[len(r.agents.sent)-1].Message
		for _, want := range []string{
			"From the office meeting recorder (Ghost Wispr)", "Your reply is read aloud in the room.",
			tool.kind + " about ABC-12: Is the tap merged?", "Ghost Wispr session meeting-1",
			"https://recorder.example/api/sessions/meeting-1", informationLine,
		} {
			if !strings.Contains(message, want) {
				t.Errorf("%s's message lacks %q:\n%s", tool.name, want, message)
			}
		}
		if strings.Contains(message, "budget") || utf8.RuneCountInString(message) > maxMessageChars {
			t.Errorf("%s's message holds other meeting text or is too long:\n%s", tool.name, message)
		}
	}
	long := r.run(t, "tell_agent", map[string]any{"session": "agent-7", "message": strings.Repeat("word ", maxRequestChars/5+1)})
	if long["error"] == nil {
		t.Fatalf("a request of more than %d characters = %v, want a refusal", maxRequestChars, long)
	}
}

// TestTellAgentIsANoticeTheTurnLogs fails if a turn whose model tells an
// agent something sends a question, or logs anything but told_agent.
func TestTellAgentIsANoticeTheTurnLogs(t *testing.T) {
	r := newRig(t)
	r.agents.listed = []envoy.ListedSession{{SessionID: "agent-7", State: envoy.StateLive, Title: "Legion architect · ABC-12"}}
	r.model.turns = [][]*genai.GenerateContentResponse{
		{chunk(call("c1", "find_agents", map[string]any{"title": "ABC-12"}, ""))},
		{chunk(call("c2", "tell_agent", map[string]any{"session": "agent-7", "message": "The notes for ABC-12 are in its spec now.", "issue_key": "ABC-12"}, ""))},
		{chunk(text("I told the architect of ABC-12."))},
	}
	var spoken spokenTexts
	if err := r.concierge.Answer(context.Background(), &r.exchange, "tell the architect of ABC-12 the notes are in its spec", spoken.say); err != nil {
		t.Fatalf("Answer: %v", err)
	}
	if len(r.agents.sent) != 1 || r.agents.sent[0].Reply != envoy.ReplyOptional {
		t.Fatalf("sent = %+v, want one notice that takes a reply", r.agents.sent)
	}
	if r.exchange.Outcome != voice.OutcomeToldAgent || r.exchange.IssueKey != "ABC-12" {
		t.Fatalf("outcome %q, issue %q; want told_agent on ABC-12", r.exchange.Outcome, r.exchange.IssueKey)
	}
}

// TestAReplyFromARolesHolderIsAHeldAnswer fails if the reply of the session
// that held a role, to the message published to it, is not taken as the
// task's answer and announced.
func TestAReplyFromARolesHolderIsAHeldAnswer(t *testing.T) {
	r := newRig(t)
	r.agents.roles = map[string]envoy.RoleHolder{"wispr-research": {Role: "wispr-research", Holder: "desk-1", HolderState: envoy.StateLive}}
	asked := r.run(t, "ask_agent", map[string]any{"role": "wispr-research", "question": "Do the unit tests run in the image?"})
	id := asked["task_id"].(string)
	if err := r.concierge.Deliver(context.Background(), &envoy.Message{EventID: "reply-1", SourceSession: "desk-1", InReplyTo: id, Text: "Yes: the image runs them under QEMU."}); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	select {
	case answer := <-r.concierge.Answers():
		if answer.TaskID != id {
			t.Fatalf("announced %+v, want task %s", answer, id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the reply was not announced")
	}
	task, err := r.store.VoiceTask(id)
	if err != nil || task.State != storage.VoiceTaskDone || task.AnswerWritten != "Yes: the image runs them under QEMU." {
		t.Fatalf("task = %+v, %v; want done with the reply", task, err)
	}
}
