package main

import (
	"context"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// TestTheVoiceGetsTheMessagesMainWires fails if the voice's messages, as main
// wires them (wireVoiceMessages) and gives them to the voice (into), leave
// the voice without the Dispatch answer, the agents' notice or the outbox
// main starts: a unit with nothing recording would then take a person's
// Dispatch message and answer nobody, or tell no agent that nobody heard it.
// That the outbox sends with the same answer is
// TestAHeldDispatchMessageNobodyHeardIsAnsweredInDispatch's, whose rig wires
// the unit the same way.
func TestTheVoiceGetsTheMessagesMainWires(t *testing.T) {
	runParallel(t)
	d := newReplyingDispatch(t)
	store := voiceStore(t)
	n := wireUnitNotices(t, store, d.client(t), discardLogger, newWorkManager(t, store, 0), nil)
	n.open(t)
	deps := n.messages.into(&voiceDeps{})
	if deps.notices == nil || deps.notices != n.messages.notices {
		t.Errorf("the voice's outbox is %p, want the one main starts, %p", deps.notices, n.messages.notices)
	}
	if deps.answer == nil {
		t.Fatal("the voice has no Dispatch answer")
	}
	to := &envoy.DispatchDelivery{ID: "730d61a9-1b8d-401b-b6c0-9c10dc12edde", Attempt: 1, Target: "session:unit-session"}
	if err := deps.answer(context.Background(), to, "Nobody in the room heard this message."); err != nil {
		t.Fatalf("the voice's Dispatch answer: %v", err)
	}
	if requests, _ := d.calls(); len(requests) != 1 || requests[0].route != "POST /api/v2/comments/"+to.ID+"/replies" {
		t.Errorf("Dispatch got %+v, want one reply to the message", requests)
	}
	if deps.notice == nil {
		t.Fatal("the voice has no notice to agents")
	}
	if err := deps.notice(context.Background(), "agent-7", "evt-7", "Nobody in the room heard this message."); err != nil {
		t.Fatalf("the voice's notice to an agent: %v", err)
	}
	if sent := n.envoy.sends(); len(sent) != 1 || sent[0].Target != "agent-7" {
		t.Errorf("Envoy sends %+v, want the agent's notice", sent)
	}
}
