package gptlive_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// TestACallOfAFailedResponseIsAnsweredOnce fails if a second answer to a call
// goes to the server after the first went, when the call's response had
// failed, or if that answer continues the failed response: the session turns
// the second answer down, as it does for a call of a live response. The
// server counts what reaches it up to a mute the client sends last. Control: a
// call of a live response.
func TestACallOfAFailedResponseIsAnsweredOnce(t *testing.T) {
	gptlive.RunParallel(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		// fail fails the response of call-1, delegation-1's, and leaves
		// delegation-1 on it.
		fail func(*testing.T, voice.Conversation, *gptlivetest.Conn)
	}{
		{"its continuation failed before it began", func(t *testing.T, conversation voice.Conversation, conn *gptlivetest.Conn) {
			conn.ResponseCompleted("delegation-1")
			if err := conversation.Answer(ctx, "call-1", tools.Result{Status: tools.StatusOK, Output: "first"}); err != nil {
				t.Fatalf("control: the answer to call-1: %v", err)
			}
			conn.Expect(t, gptlivetest.ResponseItemCreate)
			conn.Expect(t, gptlivetest.ResponseCreate)
			conn.ResponseFailed("delegation-1", "server_error")
		}},
		{"its delegation came again", func(_ *testing.T, _ voice.Conversation, conn *gptlivetest.Conn) {
			conn.ResponseFailed("delegation-1", "server_error")
			conn.DelegationCreated("delegation-1", "response-1")
		}},
		{"control: a live response", func(*testing.T, voice.Conversation, *gptlivetest.Conn) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conversation, conn, _, _ := open(t, function("dispatch_read"))
			defer closeConversation(t, conversation)
			conn.DelegationCreated("delegation-1", "response-1")
			conn.ResponseCreated("delegation-1", "response-1")
			conn.FunctionCall("delegation-1", "call-1", "dispatch_read", json.RawMessage(`{}`))
			waitEvent(t, conversation, voice.Call)
			tc.fail(t, conversation, conn)
			conn.FunctionCall("delegation-1", "call-2", "dispatch_read", json.RawMessage(`{}`))
			if call := waitEvent(t, conversation, voice.Call); call.Call.ID != "call-2" {
				t.Fatalf("control: the call is %s, want call-2", call.Call.ID)
			}
			if err := conversation.Answer(ctx, "call-2", tools.Result{Status: tools.StatusOK, Output: "result"}); err != nil {
				t.Fatalf("control: the first answer to call-2: %v", err)
			}
			second := conversation.Answer(ctx, "call-2", tools.Result{Status: tools.StatusRefused, Output: "refusal"})
			if err := conversation.Mute(true); err != nil {
				t.Fatalf("control: the mute: %v", err)
			}
			var got []string
			for deadline := time.After(testWait); ; {
				var event gptlivetest.ClientEvent
				select {
				case event = <-conn.Events():
				case <-deadline:
					t.Fatalf("the server got %q and no mute", got)
				}
				if event.Type == gptlivetest.SessionMute {
					break
				}
				got = append(got, event.Type+" "+event.Item.CallID+" "+event.Item.Output)
			}
			if want := gptlivetest.ResponseItemCreate + " call-2 result"; len(got) != 1 || got[0] != want || second == nil {
				t.Errorf("the server got %q, and the second Answer returned %v; want only %q, and an error", got, second, want)
			}
		})
	}
}
