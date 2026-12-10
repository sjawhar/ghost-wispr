package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// TestAgentProbeStepsCarryTheMonotonicClock fails if a step line has no
// at_mono_ns on CLOCK_MONOTONIC, or loses its step or its wall time (at): the
// acceptance driver compares when the test agent received and replied with
// its own reads of that clock, which a step of the wall clock does not move.
func TestAgentProbeStepsCarryTheMonotonicClock(t *testing.T) {
	var ts unix.Timespec
	monotonic := func() int64 {
		if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
			t.Fatal(err)
		}
		return ts.Nano()
	}
	var out bytes.Buffer
	p := &agentProbe{out: &out}
	before := monotonic()
	p.emit("received", map[string]any{"event": "e1"})
	after := monotonic()
	var line map[string]any
	if err := json.Unmarshal(out.Bytes(), &line); err != nil {
		t.Fatalf("%v: %s", err, out.Bytes())
	}
	mono, ok := line["at_mono_ns"].(float64)
	if !ok || int64(mono) < before-1_000_000 || int64(mono) > after+1_000_000 {
		t.Fatalf("at_mono_ns %v, want CLOCK_MONOTONIC between %d and %d: %s", line["at_mono_ns"], before, after, out.Bytes())
	}
	if _, err := time.Parse(time.RFC3339Nano, fmt.Sprint(line["at"])); err != nil || line["step"] != "received" {
		t.Fatalf("the step line lost its step or its wall time: %s", out.Bytes())
	}
}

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
