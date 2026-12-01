package concierge

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// These tests hold issue_agents to the voice research of 2026-11-25 ("Why
// Envoy's registry answers 400") and Sol's reviews of #193: Dispatch judges a
// claim's session itself, and a Legion daemon is never a session to ask.
// Which listed agent to ask is the model's choice (R7).

func live(id string) envoy.SessionInfo {
	return envoy.SessionInfo{SessionID: id, State: envoy.StateLive}
}

// TestTheClaimsLivenessIsDispatchs fails if issue_agents asks Envoy about a
// claim's session that Dispatch judged, or gives it in any state but
// Dispatch's holder_state, with when Dispatch last saw it. Live on
// 2026-11-25, Dispatch read BET-1366's architect live while Envoy's registry
// answered 404 gone for it, as a Legion session does while it restarts. Only
// when Dispatch could not judge (unknown, or a Dispatch that names no
// holder_state) is Envoy asked.
func TestTheClaimsLivenessIsDispatchs(t *testing.T) {
	seen := testNow.Add(-20 * time.Minute)
	for _, c := range []struct {
		name, state string
		lastSeen    *time.Time
		envoy       *envoy.SessionInfo
		claim       string
		lookups     int
	}{
		{"live while Envoy says gone, a restarting Legion worker", "live", nil, nil,
			`{"session":"agent-7","title":"Legion architect","holder_state":"live"}`, 0},
		{"unresponsive while Envoy says live", "unresponsive", &seen, &envoy.SessionInfo{SessionID: "agent-7", State: envoy.StateLive},
			`{"session":"agent-7","title":"Legion architect","holder_state":"unresponsive","last_seen":"20 minutes ago"}`, 0},
		{"gone while Envoy says live", "gone", nil, &envoy.SessionInfo{SessionID: "agent-7", State: envoy.StateLive},
			`{"session":"agent-7","title":"Legion architect","holder_state":"gone"}`, 0},
		{"unknown: Envoy is asked", "unknown", nil, &envoy.SessionInfo{SessionID: "agent-7", State: envoy.StateLive},
			`{"session":"agent-7","title":"Legion architect","holder_state":"live"}`, 1},
		{"no holder_state: Envoy is asked", "", nil, &envoy.SessionInfo{SessionID: "agent-7", State: envoy.StateUnresponsive, LastSeen: seen},
			`{"session":"agent-7","title":"Legion architect","holder_state":"unresponsive","last_seen":"20 minutes ago"}`, 1},
	} {
		r := newRig(t)
		issue := claimed("ABC-12", "session", "agent-7", "Legion architect")
		issue.HolderState, issue.LastSeen = c.state, c.lastSeen
		r.records.issues["ABC-12"] = issue
		if c.envoy != nil {
			r.agents.states["agent-7"] = *c.envoy
		}
		want := wantJSON(t, `{"key":"ABC-12","claim":`+c.claim+`}`)
		if got := r.run(t, "issue_agents", map[string]string{"key": "ABC-12"}); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: issue_agents = %v, want %v", c.name, got, want)
		}
		if n := r.agents.lookupCount(); n != c.lookups {
			t.Errorf("%s: Envoy was asked %d times, want %d", c.name, n, c.lookups)
		}
	}
}

// TestNobodyOnAnIssueIsSaidSo (live on 2026-11-25): an issue nobody claims
// and no session holds a role of had a Legion daemon's events, and the room
// heard that the issue's agent was not answering. With no agent on the
// issue, the model is told so, with the person the issue is assigned to, and
// of no agent that is not answering.
func TestNobodyOnAnIssueIsSaidSo(t *testing.T) {
	r := newRig(t)
	r.records.issues["ABC-15"] = &dispatch.Issue{Key: "ABC-15", Status: "testing", Assignee: "lead@example.com"}
	r.records.roleHolders["ABC-15"] = []dispatch.RoleHolder{{Role: "controller", Session: "legion-daemon:ABC"}}
	want := wantJSON(t, `{"key":"ABC-15","assigned_to":"lead@example.com","note":"No agent works on this issue now."}`)
	if got := r.run(t, "issue_agents", map[string]string{"key": "ABC-15"}); !reflect.DeepEqual(got, want) {
		t.Errorf("issue_agents = %v, want %v", got, want)
	}
	r.model.turns = [][]*genai.GenerateContentResponse{
		{chunk(call("c1", "issue_agents", map[string]any{"key": "ABC-15"}, ""))},
		{chunk(text("No agent is on ABC-15 right now."))},
	}
	var spoken []said
	if err := r.concierge.Answer(context.Background(), &r.exchange, "what is happening with ABC-15", recorder(&spoken)); err != nil {
		t.Fatalf("Answer = %v, want no error and no error sound", err)
	}
	if told := contentsOf(r.model.requests[len(r.model.requests)-1]); !strings.Contains(told, noAgentWorksIt) || strings.Contains(told, "unresponsive") {
		t.Errorf("the model was told %q, want that no agent works on ABC-15, and of no agent that is not answering", told)
	}
}

// TestAnIDEnvoyRefusesIsLeftOut fails if a role holder whose id cannot be a
// session in Envoy's registry (a "/" the Envoy client refuses to send, as
// Dispatch's "ci-minutes/…" writer; a ":" no registry key holds) is looked up
// at all, or if one Envoy's registry refuses as a key (400) is listed: the
// room heard that such an issue's agent was not answering.
func TestAnIDEnvoyRefusesIsLeftOut(t *testing.T) {
	r := newRig(t)
	r.records.issues["ABC-12"] = &dispatch.Issue{Key: "ABC-12", Status: "in_progress"}
	r.records.roleHolders["ABC-12"] = []dispatch.RoleHolder{
		{Role: "merger", Session: "ci-minutes/abc123"}, {Role: "relay", Session: "relay:ossv"},
		{Role: "reviewer", Session: "refused-1"}, {Role: "implementer", Session: "agent-9"},
	}
	r.agents.refused = map[string]bool{"refused-1": true}
	r.agents.states["agent-9"] = live("agent-9")
	want := wantJSON(t, `{"key":"ABC-12","roles":[{"role":"implementer","session":"agent-9","state":"live"}]}`)
	if got := r.run(t, "issue_agents", map[string]string{"key": "ABC-12"}); !reflect.DeepEqual(got, want) {
		t.Errorf("issue_agents = %v, want %v", got, want)
	}
	if n := r.agents.lookupCount(); n != 2 {
		t.Errorf("Envoy was asked %d times, want 2: refused-1, then agent-9", n)
	}
}

// TestAClaimByNoAgentSessionIsUnknownWhateverDispatchSays fails if a claim by
// an id that cannot be a session in Envoy's registry is read by Dispatch's
// holder_state, which calls every session claim its list lacks gone, or is
// sent to Envoy: the room would hear that the issue's agent is not answering.
func TestAClaimByNoAgentSessionIsUnknownWhateverDispatchSays(t *testing.T) {
	for _, id := range []string{"legion-daemon:INFRA", "relay:ossv", "ci-minutes/abc123"} {
		for _, state := range []string{"gone", "unknown", ""} {
			r := newRig(t)
			issue := claimed("ABC-12", "session", id, "")
			issue.HolderState = state
			r.records.issues["ABC-12"] = issue
			want := map[string]any{"key": "ABC-12", "claim": map[string]any{"claimant": id, "holder_state": "unknown"}}
			if got := r.run(t, "issue_agents", map[string]string{"key": "ABC-12"}); !reflect.DeepEqual(got, want) {
				t.Errorf("%s, holder_state %q: issue_agents = %v, want %v", id, state, got, want)
			}
			if n := r.agents.lookupCount(); n != 0 {
				t.Errorf("%s, holder_state %q: Envoy was asked %d times", id, state, n)
			}
		}
	}
}

// TestASessionDispatchReadsRunningIsAsked fails if ask_agent refuses a
// claim's session that Dispatch read running, live or unresponsive, because
// Envoy's registry calls it gone, as it does for under a second while a
// Legion session restarts: the room heard "I could not ask the agent on
// ABC-12." Envoy stores the question for an unresponsive session. A session
// Envoy alone judged gone is still not asked.
func TestASessionDispatchReadsRunningIsAsked(t *testing.T) {
	for _, state := range []string{"live", "unresponsive"} {
		r := newRig(t)
		heldIssue(r, "session", false)
		r.records.issues["ABC-12"].HolderState = state
		delete(r.agents.states, "agent-7")
		r.model.turns = askHolder("ABC-12: PR 80 is in review.")
		answerTurn(t, r, "ask the agent on ABC-12 whether the tap is merged")
		if len(r.agents.sent) != 1 || r.agents.sent[0].Target != "agent-7" {
			t.Errorf("Dispatch read it %s: sent %+v, want the question to agent-7", state, r.agents.sent)
		}
	}

	r := newRig(t)
	heldIssue(r, "session", false)
	delete(r.agents.states, "agent-7")
	if claim, _ := r.run(t, "issue_agents", map[string]string{"key": "ABC-12"})["claim"].(map[string]any); claim["holder_state"] != "gone" {
		t.Fatalf("issue_agents' claim = %v, want agent-7 gone, by Envoy", claim)
	}
	if asked := r.run(t, "ask_agent", map[string]string{"session": "agent-7", "question": "Is the tap merged?", "issue_key": "ABC-12"}); asked["error"] == nil || len(r.agents.sent) != 0 {
		t.Errorf("ask_agent = %v, sent %d; want a session Envoy alone calls gone not asked", asked, len(r.agents.sent))
	}
}

// TestTheAssigneeIsNotTheHolder (a live run of the real Concierge on
// 2026-11-25): asked "Who holds INFRA-3173?", the voice named the person
// the issue is assigned to as its holder: the model took read_issue's
// assignee for the holder, while issue_agents named the issue's Legion
// architect, gone. read_issue and issue_agents name the person an issue is
// assigned to as such, never as a holder, and the model is told that the
// holder comes only from issue_agents.
func TestTheAssigneeIsNotTheHolder(t *testing.T) {
	r := newRig(t)
	issue := claimed("ABC-12", "session", "agent-7", "Legion architect")
	issue.Assignee, issue.HolderState = "lead@example.com", "gone"
	r.records.issues["ABC-12"] = issue
	r.records.issues["ABC-13"] = &dispatch.Issue{Key: "ABC-13", Status: "todo", Assignee: "lead@example.com"}
	for _, c := range []struct{ tool, key string }{{"read_issue", "ABC-12"}, {"issue_agents", "ABC-13"}} {
		got := r.run(t, c.tool, map[string]string{"key": c.key})
		if _, named := got["assignee"]; named || got["assigned_to"] != "lead@example.com" {
			t.Errorf("%s(%s) = %v, want the person it is assigned to as assigned_to, and no assignee", c.tool, c.key, got)
		}
	}
	if !strings.Contains(systemPrompt, "Find who works on an issue with issue_agents") {
		t.Error("the system prompt does not say that the holder comes only from issue_agents")
	}
}
