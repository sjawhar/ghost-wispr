package gptlive

import (
	"strings"
	"testing"
)

// TestTheEngineAsksForNoShortAnswers fails if the engine's part of the
// instructions asks for short answers: in the office test of 2026-12-22 a
// request to read issues and say what they are about got a high-level
// summary. What filing an issue needs is not in this text, which is for a
// session without file_issue: it says "a longer, shorter or plural form" of a
// key, and that asks nothing of the answers.
func TestTheEngineAsksForNoShortAnswers(t *testing.T) {
	runParallel(t)
	if text := liveEngine(nil); strings.Contains(text, "short") {
		t.Errorf("the instructions ask for short answers:\n%s", text)
	}
}
