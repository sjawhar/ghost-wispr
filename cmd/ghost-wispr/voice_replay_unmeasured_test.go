package main

import (
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// TestTheReportCallsNoMeasuredActUnmeasured fails if the report's header says
// that an act the code check measures cannot match: a notice (tell_agent),
// or a send to a role, or that the Concierge sends neither. Control: the
// code check matches ask_agent to a session and tell_agent to a role.
func TestTheReportCallsNoMeasuredActUnmeasured(t *testing.T) {
	at := time.Now()
	for _, c := range []struct {
		act    string
		send   envoySend
		target corpusTarget
	}{
		{"ask_agent", envoySend{At: at, Target: "agent-7", Reply: envoy.ReplyRequired}, corpusTarget{Session: "agent-7"}},
		{"tell_agent", envoySend{At: at, Role: "ABC.research", Target: "desk-1", Reply: envoy.ReplyOptional}, corpusTarget{Role: "ABC.research"}},
	} {
		run := &requestRun{from: at.Add(-time.Second), to: at.Add(time.Second), sends: []envoySend{c.send}}
		target := c.target
		if got := codeCheck(&corpusRequest{Outcomes: []corpusOutcome{{Act: c.act, Target: &target}}}, run); !got.Useful {
			t.Fatalf("control: %s to %s did not match: %+v", c.act, target.String(), got)
		}
	}
	unmeasured := newReplayDocument(&replayOptions{}, &config.Config{}, nil, true, time.Second).Header.Unmeasured
	for _, claim := range []string{"tell_agent and role targets cannot match", "no tell_agent", "publishes to no role"} {
		if strings.Contains(unmeasured, claim) {
			t.Errorf("the header says %q, which the matches above contradict: %q", claim, unmeasured)
		}
	}
}
