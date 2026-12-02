package concierge

import (
	"strings"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// TestAnySessionTheModelGivesIsReached fails if ask_agent or tell_agent
// refuses a session Envoy knows as live or unresponsive because no tool
// named it in the exchange (decision 12: no code gate on where a target came
// from); or sends to a session Envoy calls gone or does not know, or to the
// unit's own session.
func TestAnySessionTheModelGivesIsReached(t *testing.T) {
	for _, tool := range []struct{ name, field string }{{"ask_agent", "question"}, {"tell_agent", "message"}} {
		t.Run(tool.name, func(t *testing.T) {
			r := newRig(t)
			r.agents.states["agent-7"] = envoy.SessionInfo{SessionID: "agent-7", State: envoy.StateLive}
			r.agents.states["agent-8"] = envoy.SessionInfo{SessionID: "agent-8", State: envoy.StateUnresponsive}
			r.agents.recipients = map[string]envoy.SessionState{"agent-8": envoy.StateUnresponsive}
			r.agents.refused = map[string]bool{"agent-bad": true}
			send := func(session string) map[string]any {
				return r.run(t, tool.name, map[string]any{"session": session, tool.field: "The build passed."})
			}
			if live := send("agent-7"); live["task_id"] == nil {
				t.Fatalf("%s to a live session no tool named = %v, want it sent", tool.name, live)
			}
			if unresponsive := send("agent-8"); unresponsive["task_id"] == nil || !strings.Contains(unresponsive["note"].(string), "not running now") {
				t.Fatalf("%s to an unresponsive session no tool named = %v, want it sent and said so", tool.name, unresponsive)
			}
			for _, session := range []string{"agent-gone", "agent-bad", r.agents.id} {
				if refused := send(session); refused["error"] == nil {
					t.Errorf("%s to %s = %v, want a refusal", tool.name, session, refused)
				}
			}
			if len(r.agents.sent) != 2 || r.agents.sent[0].Target != "agent-7" || r.agents.sent[1].Target != "agent-8" {
				t.Fatalf("sent %+v, want the messages to agent-7 and agent-8 alone", r.agents.sent)
			}
		})
	}
}
