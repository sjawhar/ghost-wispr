package phone

import (
	"regexp"
	"strings"
	"testing"
)

var claimLabels = []string{"Cut the hosted query service", "Keep it one more quarter", "Yes", "No"}

// TestAReplyThatSaysAWriteWasMadeIsAClaim fails if ClaimsWrite misses a
// reply that says a decision, comment or message was made. The first is the
// reply heard on the devbox on 2026-12-30 when nothing was queued; the cases
// are the Bun prototype's (1aaeb40, intent.test.ts), plus comments and
// messages.
func TestAReplyThatSaysAWriteWasMadeIsAClaim(t *testing.T) {
	for _, s := range []string{
		"You've approved option 2: Cut the hosted query service.",
		"You have chosen to cut the hosted query service.",
		"I've sent your answer.",
		"I'll approve it now.",
		"I'm sending that.",
		"Your answer was posted.",
		"Option 2 has been selected.",
		"It's been sent.",
		"Approved.",
		"Done, sent.",
		"You approved option 1.",
		"You've approved.",
		"Got it, I've gone ahead and approved it.",
		"I've commented on the issue.",
		"I've messaged the agent.",
		"I told the agent to stop.",
	} {
		if !ClaimsWrite(s, claimLabels) {
			t.Errorf("ClaimsWrite(%q) = false, want true", s)
		}
	}
}

// TestFactsQuestionsAndRefusalsAreNotClaims fails if ClaimsWrite flags a
// fact from the record, a question or a refusal (the prototype's cases).
func TestFactsQuestionsAndRefusalsAreNotClaims(t *testing.T) {
	for _, s := range []string{
		"You approved version 17 last week; this asks for version 18.",
		"You've approved version 16 before.",
		"Kim approved the spec in the thread.",
		"Nothing has been posted for this ask.",
		"I can't post anything. Say an option to decide it.",
		"You haven't approved it yet.",
		"If you choose option 2, the hosted query service goes away.",
		"The agent recommends option 2, cutting the hosted query service.",
		"It asks whether to cut the hosted query service or keep it one more quarter.",
		"I'd pick option 2, but it is your call.",
		"Your answer is not sent until you say yes.",
	} {
		if ClaimsWrite(s, claimLabels) {
			t.Errorf("ClaimsWrite(%q) = true, want false", s)
		}
	}
}

// TestPlainLeavesNothingAVoiceShouldNotRead fails if Plain leaves a link, a
// URL, a hash, code or markdown marks in text a voice reads, or drops the
// words around them.
func TestPlainLeavesNothingAVoiceShouldNotRead(t *testing.T) {
	in := "## Plan\nSee [PR 12](https://github.com/o/r/pull/12) and https://example.com/x?y=1.\n" +
		"The commit **a3f9c2d1e4b5f6a7** is `fixed`, as dispatch://ISSUE-1/spec says.\n```go\nx := 1\n```\n- one item"
	out := Plain(in)
	for _, bad := range []*regexp.Regexp{
		regexp.MustCompile(`https?://|dispatch://`),
		regexp.MustCompile(`\]\(`),
		regexp.MustCompile(`\*\*|` + "`"),
		regexp.MustCompile(`(?m)^#`),
		regexp.MustCompile(`\b[0-9a-f]{12,}\b`),
		regexp.MustCompile(`x := 1`),
	} {
		if bad.MatchString(out) {
			t.Errorf("Plain left %s in %q", bad, out)
		}
	}
	for _, want := range []string{"Plan", "PR 12", "fixed", "one item"} {
		if !strings.Contains(out, want) {
			t.Errorf("Plain dropped %q: %q", want, out)
		}
	}
	if Plain("Approve option 2.") != "Approve option 2." {
		t.Error("control: Plain changed plain words")
	}
}
