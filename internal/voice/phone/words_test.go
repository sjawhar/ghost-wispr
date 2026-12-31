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

// TestASentClaimIsOnlyAClaimOfSending fails if ClaimsSent misses a reply
// that says a write went out or a decision was made, or takes a reply that
// says it is queued or will go for one: the voice may say the second of a
// queued write, never the first (the finding on 61d2dcd: "I sent your
// answer" passed while the answer waited its undo time; the finding on
// dabfbb7: "Approved.", "I've answered" and "it went through" passed as no
// claim at all), nor a fact about a document.
func TestASentClaimIsOnlyAClaimOfSending(t *testing.T) {
	for _, s := range []string{
		"I've sent your answer.",
		"It's been sent.",
		"Your answer was posted.",
		"Done, sent.",
		"I sent it.",
		"That has been submitted.",
		"I've answered option two; it leaves in a few seconds unless you say undo.",
		"Approved.",
		"It went through.",
		"It's done.",
		"I've declined it.",
		"Your approval went through.",
	} {
		if !ClaimsSent(s) {
			t.Errorf("ClaimsSent(%q) = false, want true", s)
		}
	}
	for _, s := range []string{
		"I've queued option two; it leaves in a few seconds unless you say undo.",
		"The spec was approved last week.",
		"It will be sent in eight seconds.",
		"Your answer is queued and not sent yet.",
		"Nothing was sent.",
		"I queued the approval.",
	} {
		if ClaimsSent(s) {
			t.Errorf("ClaimsSent(%q) = true, want false", s)
		}
	}
}

// TestANegationIsNotTheVoicesEcho fails if a heard text that negates what
// the voice said scores as its echo, or if a true echo does not. The first
// is the finding on 61d2dcd: "don't approve option two" scored 0.75 of
// "approve option two" counting words as a set, past the 0.6 it took.
func TestANegationIsNotTheVoicesEcho(t *testing.T) {
	said := "You can approve option two, or keep it one more quarter."
	if share, words := echoShare("don't approve option two", said); words < 2 || share >= echoAt {
		t.Errorf("echoShare(negation) = %.2f of %d words, want under %.2f", share, words, echoAt)
	}
	if share, _ := echoShare("approve option two or keep it", said); share < echoAt {
		t.Errorf("control: echoShare(echo) = %.2f, want %.2f or more", share, echoAt)
	}
	if share, _ := echoShare("two option approve", said); share >= echoAt {
		t.Errorf("echoShare(words out of order) = %.2f, want under %.2f", share, echoAt)
	}
}

// TestANegationIsNeverTheVoicesEcho fails if heard words that hold a
// negation the voice did not say count as its echo, however many of its
// words they repeat (the finding on dabfbb7: "Don't approve the rollout
// option now" is five sixths of "approve the rollout option now"). The
// control: the same words without the negation are its echo.
func TestANegationIsNeverTheVoicesEcho(t *testing.T) {
	said := "approve the rollout option now"
	for _, heard := range []string{"Don't approve the rollout option now", "Not the rollout option now", "Wait, approve the rollout option now"} {
		if echo, share := echoOf(heard, said); echo {
			t.Errorf("echoOf(%q) = echo at %.2f, want Sami's words", heard, share)
		}
	}
	if echo, share := echoOf("approve the rollout option now", said); !echo {
		t.Errorf("control: echoOf(the voice's own words) = not echo at %.2f", share)
	}
	if echo, _ := echoOf("don't approve it", "Don't approve it yet."); !echo {
		t.Error("control: a negation the voice said itself is its echo")
	}
}
