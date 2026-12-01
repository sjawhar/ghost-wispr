package concierge

import (
	"context"
	"errors"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// A message to a role goes to the holder the publish reached, which a
// takeover between the role's read and the publish makes another session
// than the read named (R7). That holder's reply is the task's answer.

// researchRole makes desk-1 the live holder of wispr-research as the role's
// read gives it, and reached the holder its publish reaches.
func researchRole(r *rig, reached string) {
	r.agents.roles = map[string]envoy.RoleHolder{"wispr-research": {Role: "wispr-research", Holder: "desk-1", HolderState: envoy.StateLive}}
	if reached != "desk-1" {
		r.agents.reaches = map[string]string{"wispr-research": reached}
	}
}

// TestARoleMessageGoesToTheHolderThePublishReached fails if the task of a
// message to a role names any holder but the one the publish reached, or if
// that holder's reply is not the task's answer; or, after a takeover, if the
// reply of the holder the read named, which never got the message, is.
func TestARoleMessageGoesToTheHolderThePublishReached(t *testing.T) {
	for _, reached := range []string{"desk-1", "desk-2"} {
		t.Run(reached, func(t *testing.T) {
			r := newRig(t)
			researchRole(r, reached)
			asked := r.run(t, "ask_agent", map[string]any{"role": "wispr-research", "question": "What changed in the image?"})
			id, _ := asked["task_id"].(string)
			if id == "" {
				t.Fatalf("ask_agent = %v", asked)
			}
			if task, err := r.store.VoiceTask(id); err != nil || task.Holder != "session:"+reached {
				t.Fatalf("task = %+v, %v; want it held by %s, whom the publish reached", task, err, reached)
			}
			if reached != "desk-1" {
				if err := r.concierge.Deliver(context.Background(), &envoy.Message{EventID: "reply-0", SourceSession: "desk-1", InReplyTo: id, Text: "Nothing."}); err != nil {
					t.Fatal(err)
				}
				if task, _ := r.store.VoiceTask(id); task.State != storage.VoiceTaskWorking {
					t.Fatalf("the read's holder, which got no message, answered the task: %+v", task)
				}
			}
			if err := r.concierge.Deliver(context.Background(), &envoy.Message{EventID: "reply-1", SourceSession: reached, InReplyTo: id, Text: "The image runs the tests now."}); err != nil {
				t.Fatal(err)
			}
			if task, err := r.store.VoiceTask(id); err != nil || task.State != storage.VoiceTaskDone || task.AnswerWritten != "The image runs the tests now." {
				t.Fatalf("task = %+v, %v; want done with %s's reply", task, err, reached)
			}
		})
	}
}

// TestAReplyDuringARolesPublishComesAgain fails if a reply that names the
// publish's event, sent by the holder a takeover gave the role while the
// publish is on its way, is not answered errAskStillSending, so that Envoy
// delivers it again once the task holds that event.
func TestAReplyDuringARolesPublishComesAgain(t *testing.T) {
	r := newRig(t)
	researchRole(r, "desk-2")
	var during error
	r.agents.onPublish = func(_ context.Context, eventID string) error {
		during = r.concierge.Deliver(context.Background(), &envoy.Message{EventID: "reply-1", SourceSession: "desk-2", InReplyTo: eventID, Text: "Yes."})
		return nil
	}
	if asked := r.run(t, "ask_agent", map[string]any{"role": "wispr-research", "question": "Is the image built?"}); asked["task_id"] == nil {
		t.Fatalf("ask_agent = %v", asked)
	}
	if !errors.Is(during, errAskStillSending) {
		t.Fatalf("the reply during the publish = %v, want errAskStillSending", during)
	}
}

// TestARolesRetryGoesToTheHolderThePublishReached fails if, after a publish
// Envoy stored without the unit learning so, the retry's task or its request
// to send the answer again goes to the holder the role's read named, not the
// one the publish reached; or if that holder's reply to the request is not
// the task's answer.
func TestARolesRetryGoesToTheHolderThePublishReached(t *testing.T) {
	r := newRig(t)
	researchRole(r, "desk-2")
	ask := map[string]any{"role": "wispr-research", "question": "Is the image built?"}
	r.agents.publishLandedErr = errors.New("envoy: context deadline exceeded")
	if failed := r.run(t, "ask_agent", ask); failed["error"] != questionNotSent {
		t.Fatalf("control: a publish whose answer was lost = %v", failed)
	}
	r.agents.publishLandedErr = nil
	retried := r.run(t, "ask_agent", ask)
	id, _ := retried["task_id"].(string)
	if task, err := r.store.VoiceTask(id); err != nil || task.Holder != "session:desk-2" {
		t.Fatalf("the retry's task = %+v, %v; want it held by desk-2", task, err)
	}
	if len(r.agents.sent) != 1 || r.agents.sent[0].Target != "desk-2" {
		t.Fatalf("sent %+v; want the request to send the answer again, to desk-2", r.agents.sent)
	}
	if err := r.concierge.Deliver(context.Background(), &envoy.Message{EventID: "reply-1", SourceSession: "desk-2", InReplyTo: "evt-1", Text: "Yes."}); err != nil {
		t.Fatal(err)
	}
	if task, _ := r.store.VoiceTask(id); task.State != storage.VoiceTaskDone || task.AnswerWritten != "Yes." {
		t.Fatalf("task = %+v; want done with desk-2's reply", task)
	}
}
