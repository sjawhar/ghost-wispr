package dgagent

import (
	"strings"
	"testing"
)

// TestTheAgentIsNotToldToKeepAnswersShort fails if the Deepgram agent's
// standing instructions tell it to keep answers short: in the office test of
// 2026-12-22 a request to read issues and say what they are about got a
// high-level summary. The instructions still keep answers fit for speech.
func TestTheAgentIsNotToldToKeepAnswersShort(t *testing.T) {
	if strings.Contains(standingInstructions, "short") {
		t.Errorf("the instructions ask for short answers:\n%s", standingInstructions)
	}
	if !strings.Contains(standingInstructions, "fit for speech") {
		t.Errorf("control: the instructions no longer keep answers fit for speech:\n%s", standingInstructions)
	}
}
