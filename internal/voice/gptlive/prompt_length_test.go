package gptlive

import (
	"strings"
	"testing"
)

// TestTheVoiceIsNotToldToKeepAnswersShort fails if GPT-Live's instructions
// tell it to keep answers short: in the office test of 2026-12-22 a request
// to read issues and say what they are about got a high-level summary. The
// instructions still keep answers fit for speech.
func TestTheVoiceIsNotToldToKeepAnswersShort(t *testing.T) {
	runParallel(t)
	if strings.Contains(liveInstructions, "short") {
		t.Errorf("the instructions ask for short answers:\n%s", liveInstructions)
	}
	if !strings.Contains(liveInstructions, "fit for speech") {
		t.Errorf("control: the instructions no longer keep answers fit for speech:\n%s", liveInstructions)
	}
}
