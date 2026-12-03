package concierge

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// TestAReadBeforeTheSessionExistsIsUsed fails if the record read while the
// asker speaks, before the recording session exists (the wake's exchange has
// no session id yet), is not the one Answer uses once the turn has the
// session's id: Answer then reads it all again (end-to-end run 8's step D).
func TestAReadBeforeTheSessionExistsIsUsed(t *testing.T) {
	r := newRig(t)
	voiceIssue(r)
	early := r.exchange
	early.SessionID = "" // Deepgram's first final had not come yet
	r.concierge.Heard(context.Background(), &early, "what about ABC-12")
	eventually(t, "the read of ABC-12", func() bool { return slices.Contains(r.records.calls(), "ABC-12") })
	r.model.turns = [][]*genai.GenerateContentResponse{{chunk(text("ABC-12 is in progress."))}}
	var spoken []said
	if err := r.concierge.Answer(context.Background(), &r.exchange, "what about ABC-12 today", recorder(&spoken)); err != nil {
		t.Fatal(err)
	}
	if reads := len(slices.DeleteFunc(r.records.calls(), func(key string) bool { return key != "ABC-12" })); reads != 1 {
		t.Errorf("ABC-12 was read %d times; the Answer read again what the asker's words had read", reads)
	}
}

// TestASlowNamedRecordHoldsNoAskBack: the record of the key a turn names is
// waited for at most namedWait, so a slow read of it (its spec read never
// answers, and its bound is longer than the answer's) holds the model back no
// longer: the model starts without it, finds the holder and asks it, live or
// unresponsive. Each row has a rig of its own, so the rows run in parallel.
func TestASlowNamedRecordHoldsNoAskBack(t *testing.T) {
	t.Parallel()
	for _, state := range []envoy.SessionState{envoy.StateLive, envoy.StateUnresponsive} {
		t.Run(string(state), func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			heldIssue(r, "session", false)
			r.agents.states["agent-7"] = envoy.SessionInfo{SessionID: "agent-7", State: state}
			issue := r.records.issues["ABC-12"]
			issue.PrimaryArtifactID = "spec-1"
			issue.Artifacts = append(issue.Artifacts, struct {
				ID   string `json:"id"`
				Slug string `json:"slug"`
			}{ID: "spec-1", Slug: "spec"})
			r.records.docs["ABC-12/spec"] = "## Summary\n\nBuild a voice for meetings."
			r.records.docBlock = make(chan struct{})
			t.Cleanup(func() { close(r.records.docBlock) })
			r.concierge.callBound = 20 * time.Second
			r.concierge.namedWait = 300 * time.Millisecond
			r.model.turns = [][]*genai.GenerateContentResponse{
				{chunk(call("c1", "issue_holder", map[string]any{"key": "ABC-12"}, ""))},
				{chunk(call("c2", "ask_agent", map[string]any{"session": "agent-7", "question": "is the tap merged", "issue_key": "ABC-12"}, ""))},
				{chunk(text("I asked the agent on ABC-12."))},
			}
			var spoken []said
			start := time.Now()
			_ = r.concierge.Answer(context.Background(), &r.exchange, "ask the agent on ABC-12 whether the tap is merged", recorder(&spoken))
			took := time.Since(start)
			r.agents.mu.Lock()
			sent := len(r.agents.sent)
			r.agents.mu.Unlock()
			if sent != 1 || took > 3*time.Second {
				t.Fatalf("%d questions went to the holder in %v, want 1 though the record read was slow; spoken %+v", sent, took.Round(time.Millisecond), spoken)
			}
			if strings.Contains(promptOf(t, r.model), "Build a voice") {
				t.Errorf("the model waited for the slow record")
			}
		})
	}
}
