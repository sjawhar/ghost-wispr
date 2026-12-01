package concierge

import (
	"context"
	"errors"
	"slices"
	"testing"

	"google.golang.org/genai"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// TestAKeyWithADecimalPointIsOneKey (R5; live at 30ce413): Deepgram wrote
// "INFRA forty-five ninety-two" as "INFRA 45.92", and the Concierge read
// INFRA-45 and answered about it, the wrong issue.
func TestAKeyWithADecimalPointIsOneKey(t *testing.T) {
	for words, want := range map[string][]string{
		"What is the latest on INFRA 45.92?": {"INFRA-4592"},
		"is INFRA 4.592 done":                {"INFRA-4592"},
		"version 2.5 of infra 12 shipped":    {"INFRA-12"},
	} {
		if got := (projectsView{}).issueKeys(words); !slices.Equal(got, want) {
			t.Errorf("issueKeys(%q) = %q, want %q", words, got, want)
		}
	}
}

// TestAHolderThatIsNoEnvoySessionIsNoOutage (R6, R10; live at 30ce413): a
// claim by an actor whose id is no Envoy session id, such as a Legion
// daemon's "legion-daemon:INFRA", cannot be looked up, and Envoy says so; the
// voice said "I cannot reach INFRA-45's agent yet." with the error sound.
// The claimant is no agent the Concierge can ask, which is no outage; and it
// is no agent that is not answering either (INFRA-1508 on 2026-11-25), but a
// claimant whose state nobody knows, of which the voice says nothing.
func TestAHolderThatIsNoEnvoySessionIsNoOutage(t *testing.T) {
	for _, c := range []struct {
		name, id  string
		lookupErr error
	}{
		{"an id Envoy cannot hold", "legion-daemon:INFRA", nil},
		{"a lookup Envoy refused", "agent-8", &envoy.ListenerError{Path: "/v1/registry/agent-8", Status: 400, Message: "invalid key"}},
	} {
		r := newRig(t)
		r.records.issues["ABC-12"] = claimed("ABC-12", "session", c.id, "")
		r.agents.lookupErr = c.lookupErr
		got := r.run(t, "issue_agents", map[string]string{"key": "ABC-12"})
		if claim, _ := got["claim"].(map[string]any); claim["claimant"] != c.id || claim["holder_state"] != "unknown" || got["note"] != nil {
			t.Errorf("%s: issue_agents = %v, want a claimant whose state is unknown, with no out-of-reach note", c.name, got)
		}
		r.model.turns = [][]*genai.GenerateContentResponse{
			{chunk(call("c1", "issue_agents", map[string]any{"key": "ABC-12"}, ""))},
			{chunk(text("ABC-12 is in progress."))},
		}
		var spoken []said
		err := r.concierge.Answer(context.Background(), &r.exchange, "what is happening with ABC-12", recorder(&spoken))
		if errors.Is(err, voice.ErrUnreachable) {
			t.Errorf("%s: Answer = %v, want no error sound", c.name, err)
		}
		if !slices.Equal(spoken, []said{{"ABC-12 is in progress.", voice.Fact}}) {
			t.Errorf("%s: spoken = %+v, want the model's fact alone", c.name, spoken)
		}
	}
}

// TestARefusalOfTheUnitIsAnOutage (PR #89's review, round 5): only the
// registry's refusal of the id (400) means the holder is no agent session;
// a 401, 403 or 429 refuses the unit, so the agents are out of reach.
func TestARefusalOfTheUnitIsAnOutage(t *testing.T) {
	for _, status := range []int{401, 403, 429} {
		r := newRig(t)
		r.records.issues["ABC-12"] = claimed("ABC-12", "session", "agent-8", "")
		r.agents.lookupErr = &envoy.ListenerError{Path: "/v1/registry/agent-8", Status: status, Message: "refused"}
		if holder := r.run(t, "issue_agents", map[string]string{"key": "ABC-12"}); holder["note"] != cannotReachEnvoy {
			t.Errorf("%d: issue_agents = %v, want the out-of-reach note", status, holder)
		}
	}
}
