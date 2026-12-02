package concierge

import (
	"reflect"
	"testing"

	"google.golang.org/genai"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// joinAgent has agent session id join the meeting on key, live.
func joinAgent(r *rig, id, key string) {
	r.agents.states[id] = envoy.SessionInfo{SessionID: id, State: envoy.StateLive}
	r.concierge.joined = func() []JoinedAgent { return []JoinedAgent{{SessionID: id, Title: "Joined work", IssueKey: key}} }
}

// TestAJoinedAgentIsGivenBesideTheClaim (R17) fails if issue_agents leaves
// out an agent that joined the meeting on the issue, beside the issue's
// claim, or gives it for an issue it did not join on: "Wispr, ask the ABC-12
// agent …" may go to the joined agent.
func TestAJoinedAgentIsGivenBesideTheClaim(t *testing.T) {
	r := newRig(t)
	heldIssue(r, "session", false) // agent-7 claims ABC-12
	joinAgent(r, "joined-1", "ABC-12")
	got := r.run(t, "issue_agents", map[string]string{"key": "abc-12"})
	want := wantJSON(t, `{"joined":[{"session":"joined-1","title":"Joined work","state":"live"}]}`)["joined"]
	if claim, _ := got["claim"].(map[string]any); claim["session"] != "agent-7" || !reflect.DeepEqual(got["joined"], want) {
		t.Fatalf("issue_agents = %v, want agent-7's claim and the joined agent, live", got)
	}
	if other := r.run(t, "issue_agents", map[string]string{"key": "XYZ-1"}); other["joined"] != nil {
		t.Fatalf("issue_agents gave the joined agent for an issue it did not join on: %v", other)
	}

	r.model.turns = [][]*genai.GenerateContentResponse{
		{chunk(call("c1", "issue_agents", map[string]any{"key": "ABC-12"}, ""))},
		{chunk(call("c2", "ask_agent", map[string]any{"session": "joined-1", "question": "is the tap merged", "issue_key": "ABC-12"}, ""))},
		{chunk(text("ABC-12: PR 80 is in review."))},
	}
	answerTurn(t, r, "ask the ABC-12 agent whether the tap is merged")
	if len(r.agents.sent) != 1 || r.agents.sent[0].Target != "joined-1" {
		t.Fatalf("sent %+v, want one question to the joined agent", r.agents.sent)
	}
}
