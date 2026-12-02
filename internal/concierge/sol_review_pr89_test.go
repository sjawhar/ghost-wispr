package concierge

import (
	"slices"
	"strings"
	"testing"

	"google.golang.org/genai"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

func TestSolFastAnswerKeepsNamedKey(t *testing.T) {
	for _, c := range []struct {
		name, reply, want string
		turns             int
	}{
		{"named-key control", "ABC-12 is in progress, updated 2 hours ago.", "ABC-12 is in progress, updated 2 hours ago.", 1},
		{"two keyless replies", "It is in progress, updated 2 hours ago.", "ABC-12: " + fixedSentence, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			defer r.concierge.Stop()
			heldIssue(r, "session", false)
			for range c.turns {
				r.model.turns = append(r.model.turns, []*genai.GenerateContentResponse{chunk(text(c.reply))})
			}
			got := answerTurn(t, r, "what is happening with ABC-12?")
			var all []string
			for _, s := range got {
				all = append(all, s.text)
			}
			spoken := strings.Join(all, " ")
			if spoken != c.want {
				t.Fatalf("voice text = %q, want %q", spoken, c.want)
			}
			if len(r.model.requests) != c.turns {
				t.Fatalf("model calls = %d, want %d", len(r.model.requests), c.turns)
			}
		})
	}
}

func TestSolNamedKeyAllowsLaterSentencesWithoutTheKey(t *testing.T) {
	r := newRig(t)
	heldIssue(r, "session", false)
	r.model.turns = [][]*genai.GenerateContentResponse{{chunk(text("ABC-12 is in review. PR 80 is in review."))}}
	got := answerTurn(t, r, "what is happening with ABC-12")
	if len(got) != 2 || got[0].text != "ABC-12 is in review." || got[1].text != "PR 80 is in review." {
		t.Fatalf("spoken = %+v, want both sentences", got)
	}
	if len(r.model.requests) != 1 {
		t.Fatalf("model calls = %d, want 1", len(r.model.requests))
	}
}

// TestSolExplicitAskReachesUnresponsiveHolder: ask_agent sends the question
// to the holder issue_holder found, live or unresponsive, and keeps a
// working task for the meeting, the issue and the holder.
func TestSolExplicitAskReachesUnresponsiveHolder(t *testing.T) {
	for _, state := range []envoy.SessionState{envoy.StateLive, envoy.StateUnresponsive} {
		t.Run(string(state), func(t *testing.T) {
			r := newRig(t)
			defer r.concierge.Stop()
			heldIssue(r, "session", false)
			r.agents.states["agent-7"] = envoy.SessionInfo{SessionID: "agent-7", State: state}
			r.model.turns = askHolder("ABC-12 is in progress, updated 2 hours ago.")
			got := answerTurn(t, r, "ask the agent on ABC-12 when it will be ready?")
			r.agents.mu.Lock()
			sent := slices.Clone(r.agents.sent)
			r.agents.mu.Unlock()
			if len(sent) != 1 || sent[0].Target != "agent-7" {
				t.Fatalf("sent = %+v, spoken %+v; want one question to the known holder", sent, got)
			}
			task, err := r.store.VoiceTask("evt-1")
			if err != nil || task.SessionID != "meeting-1" || task.IssueKey != "ABC-12" || task.Holder != "session:agent-7" || task.State != storage.VoiceTaskWorking {
				t.Fatalf("task = %+v, %v; want the working task for the meeting and holder", task, err)
			}
		})
	}
}
