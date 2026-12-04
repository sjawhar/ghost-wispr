package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

func TestAgentProbeRepliesToFirstMessageAndPrintsOnlyWhenAsked(t *testing.T) {
	for _, print := range []bool{false, true} {
		var output bytes.Buffer
		s := &adapterSession{id: "probe"}
		p := &agentProbe{session: s, out: &output, print: print, reply: "Ready", messages: make(chan *envoy.Message, 1), wait: time.Second}
		p.messages <- &envoy.Message{EventID: "request-1", SourceSession: "pi", Text: "private question"}
		if err := p.answer(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(s.sent) != 1 || s.sent[0].InReplyTo != "request-1" || s.sent[0].Target != "pi" || s.sent[0].Reply != envoy.ReplyNone || s.sent[0].Message != "Ready" {
			t.Fatalf("reply = %+v", s.sent)
		}
		if strings.Contains(output.String(), "private question") != print {
			t.Fatalf("print=%v output=%q", print, output.String())
		}
		var line map[string]any
		if err := json.Unmarshal(bytes.Split(output.Bytes(), []byte("\n"))[0], &line); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAgentProbeTellIsUnsolicited(t *testing.T) {
	var output bytes.Buffer
	s := &adapterSession{id: "probe"}
	p := &agentProbe{session: s, out: &output}
	if err := p.tell(context.Background(), "pi", "News"); err != nil {
		t.Fatal(err)
	}
	if len(s.sent) != 1 || s.sent[0].InReplyTo != "" || s.sent[0].Target != "pi" || s.sent[0].Reply != envoy.ReplyNone || s.sent[0].Message != "News" {
		t.Fatalf("tell = %+v", s.sent)
	}
}
