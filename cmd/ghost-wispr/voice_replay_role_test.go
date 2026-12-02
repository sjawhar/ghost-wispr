package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// TestAReportKeepsTheRoleOfASend fails if the report of a dry publish to a
// role, in its JSON, its text or the judge's evidence, names the session
// that held the role but not the role. Control: the code check matches the
// send to the role.
func TestAReportKeepsTheRoleOfASend(t *testing.T) {
	at := time.Now()
	run := &requestRun{from: at.Add(-time.Second), to: at.Add(time.Second), sends: []envoySend{
		{At: at, Target: "desk-1", Role: "wispr-research", Text: "A notice.", Reply: envoy.ReplyOptional, EventID: "dry-1", State: envoy.StateLive},
	}}
	req := &corpusRequest{Session: "recording", Said: "Tell the research desk the build passed.", Outcomes: []corpusOutcome{{Act: "tell_agent", Target: &corpusTarget{Role: "wispr-research"}}}}
	if ok, why := run.actHolds(&req.Outcomes[0]); !ok {
		t.Fatalf("control: the code check did not match the send to the role: %s", why)
	}
	report := &requestReport{}
	log := &replayLog{}
	report.describe(run, at, log, &ledgerOutcome{}, "recording")
	encoded, err := json.Marshal(report.Envoy)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"role":"wispr-research"`) || !strings.Contains(string(encoded), `"session":"desk-1"`) {
		t.Errorf("the report's Envoy calls are %s; want the send to role wispr-research, held by desk-1", encoded)
	}
	if len(report.Envoy) != 1 {
		t.Fatalf("Envoy calls %s, want the one send", encoded)
	}
	if line := report.Envoy[0].line(); !strings.Contains(line, "role wispr-research") || !strings.Contains(line, "desk-1") {
		t.Errorf("the text report's line is %q; want the role and its holder", line)
	}
	if did := strings.Join(report.judgeInput(req, log, run.from).Did, "\n"); !strings.Contains(did, "role wispr-research") {
		t.Errorf("the judge reads %q; want the role", did)
	}
}
