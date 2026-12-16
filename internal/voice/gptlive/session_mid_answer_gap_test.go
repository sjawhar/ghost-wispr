package gptlive

import (
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// closeAndGaps closes the session and returns its MidAnswerGap events, once
// its Closed event has come: the close reports a gap still watched too.
func closeAndGaps(t *testing.T, r *ruleRig) []timedEvent {
	t.Helper()
	if err := r.s.Close(); err != nil {
		t.Fatal(err)
	}
	events := r.log.wait(t, "the session's close", 10*time.Second, func(events []timedEvent) bool {
		return len(ofKind(events, voice.Closed)) != 0
	})
	return ofKind(events, voice.MidAnswerGap)
}

// TestAMidAnswerGapAfterAllTextIsReported fails unless a quiet of 2.5 s in
// the middle of an answer, after all of its text came, is reported once as
// a MidAnswerGap when the resumed audio has gone quiet (Sami's answer to the
// D18 residuals, case 1): H2 confirms both words during the quiet, the
// second before it plays. The event names the quiet, the answer's last text
// fragment and the speech that resumed.
func TestAMidAnswerGapAfterAllTextIsReported(t *testing.T) {
	r := newRuleRig(t)
	r.audio(300, 0, 0)
	r.text(" one", 100, 340, "one")
	r.text(" two", 400, 640, "two")
	at := r.ms()
	r.audio(300, at, at+240) // "one" plays; "two" was to follow it
	r.audio(2500, 0, 0)      // the stall: no text, no loud frame
	if got := r.outcome("two"); got != voice.OutcomeConfirmed {
		t.Fatalf("control: \"two\" is %d during the stall, want confirmed before it played", got)
	}
	resumed := r.ms()
	r.audio(300, resumed, resumed+240) // "two" plays
	r.audio(2500, 0, 0)
	events := r.log.wait(t, "the mid-answer gap", 10*time.Second, func(events []timedEvent) bool {
		return len(ofKind(events, voice.MidAnswerGap)) != 0
	})
	gaps := ofKind(events, voice.MidAnswerGap)
	if len(gaps) != 1 {
		t.Fatalf("%d MidAnswerGap events, want 1: %+v", len(gaps), gaps)
	}
	g := gaps[0]
	if g.Gap < 2500*time.Millisecond || g.Gap > 2800*time.Millisecond || g.Fragment != "two" || g.Speech == 0 {
		t.Fatalf("MidAnswerGap = gap %v, fragment %q, speech %d; want 2.5 to 2.8 s, \"two\", the resumed speech", g.Gap, g.Fragment, g.Speech)
	}
	if more := closeAndGaps(t, r); len(more) != 1 {
		t.Fatalf("%d MidAnswerGap events after the close, want the one", len(more))
	}
}

// TestGapsBetweenAnswersAndSearchWaitsAreNotReported fails if a quiet of 2.5
// s or more is reported as a MidAnswerGap when the audio that resumes has
// text of its own: the next answer, its text before its audio; or an answer
// after a search, whose text comes 200 ms before its audio or 100 ms after
// it. Each quiet confirms the words before it, as a mid-answer gap does.
func TestGapsBetweenAnswersAndSearchWaitsAreNotReported(t *testing.T) {
	for _, tc := range []struct {
		name   string
		leadMS int64 // the resumed audio's text comes this long before it (negative: after)
		quiet  int64
	}{
		{name: "between answers", leadMS: 200, quiet: 2500},
		{name: "search wait, text before the answer", leadMS: 200, quiet: 4000},
		{name: "search wait, text 100 ms into the answer", leadMS: -100, quiet: 4000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRuleRig(t)
			r.audio(300, 0, 0)
			r.text(" checking", 100, 340, "first")
			at := r.ms()
			r.audio(300, at, at+240)
			r.audio(tc.quiet, 0, 0)
			if got := r.outcome("first"); got != voice.OutcomeConfirmed {
				t.Fatalf("control: the first answer is %d during the quiet, want confirmed", got)
			}
			startMS := 400 + tc.quiet
			if tc.leadMS > 0 {
				r.text(" answer", startMS, startMS+240, "second")
				r.audio(tc.leadMS, 0, 0)
				at = r.ms()
				r.audio(300, at, at+240)
			} else {
				at = r.ms()
				r.audio(-tc.leadMS, at, at+240)
				r.text(" answer", startMS, startMS+240, "second")
				r.audio(300+tc.leadMS, at, at+240)
			}
			r.audio(2500, 0, 0)
			if gaps := closeAndGaps(t, r); len(gaps) != 0 {
				t.Fatalf("MidAnswerGap events %+v for a resumed audio with its own text", gaps)
			}
		})
	}
}
