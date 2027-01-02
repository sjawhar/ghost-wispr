package gptlive

import (
	"strings"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// TestTheEngineAsksForNoShortAnswers fails if the engine's part of the
// instructions asks for short answers: in the office test of 2026-12-22 a
// request to read issues and say what they are about got a high-level
// summary.
func TestTheEngineAsksForNoShortAnswers(t *testing.T) {
	runParallel(t)
	// The text about filing an issue says "a longer, shorter or plural form" of
	// a key, which asks nothing of the answers.
	if strings.Contains(strings.ReplaceAll(liveEngine, tools.IssueGuidance, ""), "short") {
		t.Errorf("the instructions ask for short answers:\n%s", liveEngine)
	}
}

// TestBothPromptsSayWhatFilingAnIssueNeeds fails if GPT-Live, which can ask the
// room for more, or the backend, which calls file_issue, is not told
// tools.IssueGuidance, or the backend is told it with no file_issue to call.
func TestBothPromptsSayWhatFilingAnIssueNeeds(t *testing.T) {
	runParallel(t)
	if !strings.Contains(liveEngine, tools.IssueGuidance) {
		t.Errorf("GPT-Live's instructions lack it:\n%s", liveEngine)
	}
	for _, c := range []struct {
		name string
		want bool
	}{{"file_issue", true}, {"comment", false}} {
		prompt := backendInstructions("own", []tools.Function{{Name: c.name}})
		if strings.Contains(prompt, tools.IssueGuidance) != c.want {
			t.Errorf("with %s, the backend is told it: %t, want %t:\n%s", c.name, !c.want, c.want, prompt)
		}
	}
}
