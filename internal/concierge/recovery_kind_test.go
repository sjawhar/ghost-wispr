package concierge

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// The requests that recover a message to an agent keep the message's kind
// (R7) and, as every message to an agent does, end with R22's information
// line: a notice's recovery asks no reply and says notice.

// TestARecoveryKeepsItsMessagesKind fails if the request that recovers a
// message Envoy stored while its answer was lost asks a notice's agent for a
// reply or calls the notice a question, or if a notice's or a question's
// recovery lacks the information line. Control: the first send is a framed
// message of its kind.
func TestARecoveryKeepsItsMessagesKind(t *testing.T) {
	for _, tc := range []struct {
		tool, field, says string
		reply             envoy.Reply
	}{
		{"tell_agent", "message", "my notice about ABC-12", envoy.ReplyOptional},
		{"ask_agent", "question", "my question about ABC-12", envoy.ReplyRequired},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			r := newRig(t)
			r.name(t, "agent-7")
			args := map[string]any{"session": "agent-7", tc.field: "The build passed.", "issue_key": "ABC-12"}
			r.agents.landedErr = errors.New("envoy: the answer's connection closed")
			if first := r.run(t, tc.tool, args); first["error"] == nil {
				t.Fatalf("control: a send whose answer was lost = %v", first)
			}
			if len(r.agents.sent) != 1 || r.agents.sent[0].Reply != tc.reply || !strings.HasSuffix(r.agents.sent[0].Message, informationLine) {
				t.Fatalf("control: the first message = %+v, want one of its kind with the information line", r.agents.sent)
			}
			r.agents.landedErr = nil
			if retried := r.run(t, tc.tool, args); retried["task_id"] == nil {
				t.Fatalf("the retry = %v", retried)
			}
			if len(r.agents.sent) != 2 {
				t.Fatalf("sent %+v; want the first message and its recovery", r.agents.sent)
			}
			recovery := r.agents.sent[1]
			if recovery.Reply != tc.reply || !strings.Contains(recovery.Message, tc.says) || !strings.HasSuffix(recovery.Message, informationLine) {
				t.Errorf("the recovery = reply %v, %q; want reply %v, naming %q, ending with the information line", recovery.Reply, recovery.Message, tc.reply, tc.says)
			}
		})
	}
}

// TestARequestToNameANoticeAsksNoReply fails if the request an agent gets
// when its message names nothing it answers, for a notice that waits on it,
// asks a reply, calls the notice a question, or lacks the information line.
func TestARequestToNameANoticeAsksNoReply(t *testing.T) {
	r := newRig(t)
	r.name(t, "agent-7")
	if told := r.run(t, "tell_agent", map[string]any{"session": "agent-7", "message": "The build passed.", "issue_key": "ABC-12"}); told["task_id"] == nil {
		t.Fatalf("tell_agent = %v", told)
	}
	if err := r.concierge.Deliver(context.Background(), &envoy.Message{EventID: "reply-1", SourceSession: "agent-7", Text: "Thanks, noted."}); err != nil {
		t.Fatal(err)
	}
	if len(r.agents.sent) != 2 {
		t.Fatalf("sent %+v; want the notice and the request to name it", r.agents.sent)
	}
	request := r.agents.sent[1]
	if request.Reply != envoy.ReplyOptional || !strings.Contains(request.Message, "my notice about ABC-12") || strings.Contains(request.Message, "question") || !strings.HasSuffix(request.Message, informationLine) {
		t.Errorf("the request = reply %v, %q; want an optional reply, naming the notice, ending with the information line", request.Reply, request.Message)
	}
}
