package concierge

import (
	"testing"

	"google.golang.org/genai"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// joinAgent has agent session id join the meeting on key, live.
func joinAgent(r *rig, id, key string) {
	r.agents.states[id] = envoy.SessionInfo{SessionID: id, State: envoy.StateLive}
	r.concierge.joined = func() []JoinedAgent { return []JoinedAgent{{SessionID: id, Title: "Joined work", IssueKey: key}} }
}

// TestAJoinedAgentIsAskedFirst (R17) fails if issue_holder names the issue's
// claim when an agent joined the meeting on that issue: "Wispr, ask the
// ABC-12 agent …" goes to the joined agent first.
func TestAJoinedAgentIsAskedFirst(t *testing.T) {
	r := newRig(t)
	heldIssue(r, "session", false) // agent-7 claims ABC-12
	joinAgent(r, "joined-1", "ABC-12")
	if holder := r.run(t, "issue_holder", map[string]string{"key": "abc-12"}); holder["session"] != "joined-1" || holder["holder"] != "session" {
		t.Fatalf("issue_holder = %v, want the joined agent, live", holder)
	}
	if holder := r.run(t, "issue_holder", map[string]string{"key": "XYZ-1"}); holder["session"] == "joined-1" {
		t.Fatalf("issue_holder named the joined agent for an issue it did not join on: %v", holder)
	}

	r.model.turns = [][]*genai.GenerateContentResponse{
		{chunk(call("c1", "issue_holder", map[string]any{"key": "ABC-12"}, ""))},
		{chunk(call("c2", "ask_agent", map[string]any{"session": "joined-1", "question": "is the tap merged", "issue_key": "ABC-12"}, ""))},
		{chunk(text("ABC-12: PR 80 is in review."))},
	}
	answerTurn(t, r, "ask the ABC-12 agent whether the tap is merged")
	if len(r.agents.sent) != 1 || r.agents.sent[0].Target != "joined-1" {
		t.Fatalf("sent %+v, want one question to the joined agent", r.agents.sent)
	}
}
