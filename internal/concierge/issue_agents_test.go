package concierge

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// issue_agents gives the model an issue's claim, with holder_state and
// last_seen, and every Legion role holder Dispatch publishes for the issue,
// each with its state (R7); the model chooses whom to ask. No code chooses
// one holder.

// wantJSON decodes a hand-written answer, as Run's would be decoded.
func wantJSON(t *testing.T, literal string) map[string]any {
	t.Helper()
	var want map[string]any
	if err := json.Unmarshal([]byte(literal), &want); err != nil {
		t.Fatalf("the test's answer %s: %v", literal, err)
	}
	return want
}

// rolesOfABC12 makes architect-1, reviewer-1 and tester-1 ABC-12's role
// holders beside the Legion daemon's writer and the unit's own session,
// which are no agent to ask: reviewer-1 unresponsive, tester-1 gone.
func rolesOfABC12(r *rig) {
	r.records.roleHolders["ABC-12"] = []dispatch.RoleHolder{
		{Role: "architect", Session: "architect-1"}, {Role: "reviewer", Session: "reviewer-1"}, {Role: "tester", Session: "tester-1"},
		{Role: "implementer", Session: "legion-daemon:ABC"}, {Role: "planner", Session: r.agents.id},
	}
	r.agents.states["architect-1"] = envoy.SessionInfo{SessionID: "architect-1", State: envoy.StateLive, Title: "Architect"}
	r.agents.states["reviewer-1"] = envoy.SessionInfo{SessionID: "reviewer-1", State: envoy.StateUnresponsive, Title: "Reviewer", LastSeen: testNow.Add(-20 * time.Minute)}
}

// TestIssueAgentsGivesTheClaimAndEveryRoleHolder fails if issue_agents
// leaves out the claim, with Dispatch's holder_state, or any role holder
// Dispatch publishes for the issue, each with its state, whether or not a
// live session claims the issue; or if it names one holder of its own.
func TestIssueAgentsGivesTheClaimAndEveryRoleHolder(t *testing.T) {
	roles := `[{"role":"architect","session":"architect-1","state":"live","title":"Architect"},` +
		`{"role":"reviewer","session":"reviewer-1","state":"unresponsive","title":"Reviewer","last_seen":"20 minutes ago"},` +
		`{"role":"tester","session":"tester-1","state":"gone"}]`
	for _, tc := range []struct{ name, want string }{
		{"claimed", `{"key":"ABC-12","claim":{"session":"agent-7","title":"Worker","holder_state":"live"},"roles":` + roles + `}`},
		{"unclaimed", `{"key":"ABC-12","roles":` + roles + `}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.records.issues["ABC-12"] = &dispatch.Issue{Key: "ABC-12", Status: "in_progress"}
			if tc.name == "claimed" {
				r.records.issues["ABC-12"] = claimed("ABC-12", "session", "agent-7", "Worker")
				r.records.issues["ABC-12"].HolderState = "live"
			}
			rolesOfABC12(r)
			if got := r.run(t, "issue_agents", map[string]string{"key": "ABC-12"}); !reflect.DeepEqual(got, wantJSON(t, tc.want)) {
				t.Errorf("issue_agents = %v\nwant %s", got, tc.want)
			}
		})
	}
}

// TestIssueAgentsGivesEachClaim fails if a person's claim, a claim by an id
// that is no agent session, a claim Dispatch could not judge, or no claim
// and no role holder, is answered otherwise than as written below: the
// person as such; the claimant with its state unknown and no lookup; Envoy's
// state; nobody, with the person it is assigned to, who is no holder.
func TestIssueAgentsGivesEachClaim(t *testing.T) {
	seen := testNow.Add(-20 * time.Minute)
	for _, tc := range []struct {
		name    string
		issue   *dispatch.Issue
		lookups int
		want    string
	}{
		{"a person", claimed("ABC-12", "user", "lead@example.com", ""), 0, `{"key":"ABC-12","claim":{"person":"lead@example.com"}}`},
		{"no agent session", claimed("ABC-12", "session", "legion-daemon:ABC", ""), 0, `{"key":"ABC-12","claim":{"claimant":"legion-daemon:ABC","holder_state":"unknown"}}`},
		{"Dispatch judged it gone", func() *dispatch.Issue {
			issue := claimed("ABC-12", "session", "agent-7", "Worker")
			issue.HolderState, issue.LastSeen = "gone", &seen
			return issue
		}(), 0, `{"key":"ABC-12","claim":{"session":"agent-7","title":"Worker","holder_state":"gone","last_seen":"20 minutes ago"}}`},
		{"Dispatch could not judge: Envoy is asked", func() *dispatch.Issue {
			issue := claimed("ABC-12", "session", "agent-9", "")
			issue.HolderState = "unknown"
			return issue
		}(), 1, `{"key":"ABC-12","claim":{"session":"agent-9","title":"Planner","holder_state":"live"}}`},
		{"nobody", &dispatch.Issue{Key: "ABC-12", Status: "todo", Assignee: "lead@example.com"}, 0,
			`{"key":"ABC-12","assigned_to":"lead@example.com","note":"No agent works on this issue now."}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.records.issues["ABC-12"] = tc.issue
			r.agents.states["agent-9"] = envoy.SessionInfo{SessionID: "agent-9", State: envoy.StateLive, Title: "Planner"}
			if got := r.run(t, "issue_agents", map[string]string{"key": "ABC-12"}); !reflect.DeepEqual(got, wantJSON(t, tc.want)) {
				t.Errorf("issue_agents = %v\nwant %s", got, tc.want)
			}
			if n := r.agents.lookupCount(); n != tc.lookups {
				t.Errorf("Envoy was asked %d times, want %d", n, tc.lookups)
			}
		})
	}
}

// TestIssueAgentsSaysWhatItCouldNotRead fails if an Envoy that does not
// answer a role holder's lookup is not the out-of-reach note, for R10's
// error sound, or if role holders Dispatch did not give hide the claim.
func TestIssueAgentsSaysWhatItCouldNotRead(t *testing.T) {
	r := newRig(t)
	r.records.issues["ABC-12"] = claimed("ABC-12", "session", "agent-7", "Worker")
	r.records.issues["ABC-12"].HolderState = "live"
	rolesOfABC12(r)
	r.agents.lookupErr = errors.New("envoy: dial tcp: no route to host")
	got := r.run(t, "issue_agents", map[string]string{"key": "ABC-12"})
	if got["note"] != cannotReachEnvoy {
		t.Errorf("issue_agents with Envoy out of reach = %v, want the out-of-reach note", got)
	}
	r.agents.lookupErr = nil
	r.records.roleHoldersErr = &dispatch.APIError{Status: 500, Code: "INTERNAL", Route: "role_holders"}
	want := `{"key":"ABC-12","claim":{"session":"agent-7","title":"Worker","holder_state":"live"},"note":"I could not read the issue's Legion roles."}`
	if got := r.run(t, "issue_agents", map[string]string{"key": "ABC-12"}); !reflect.DeepEqual(got, wantJSON(t, want)) {
		t.Errorf("issue_agents with the role holders unread = %v\nwant %s", got, want)
	}
}
