package gptlive

import (
	"strings"
	"testing"
)

// TestTheEngineAsksForNoShortAnswers fails if the engine's part of the
// instructions asks for short answers: in the office test of 2026-12-22 a
// request to read issues and say what they are about got a high-level
// summary.
func TestTheEngineAsksForNoShortAnswers(t *testing.T) {
	runParallel(t)
	if strings.Contains(liveEngine, "short") {
		t.Errorf("the instructions ask for short answers:\n%s", liveEngine)
	}
}
