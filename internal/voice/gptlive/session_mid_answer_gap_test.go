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

// waitOutcome waits until fragment key's outcome is want.
func (r *ruleRig) waitOutcome(key string, want voice.Outcome) {
	r.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		got := r.outcome(key)
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("control: %q is %d, want %d", key, got, want)
		}
	}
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

// TestAMidAnswerGapAfterTextInTheSilentTailIsReported fails unless a quiet is
// measured from the later of the last loud frame and the latest text: "two"
// arrives at 600 ms, in the silent tail of the delta whose loud frames end at
// 540 ms, and its audio resumes at 3100 ms, 2.5 s later, with "two" confirmed
// during the quiet (Sol's review of #274 at 998b944b). One gap of 2.5 s to
// 2.6 s is reported. Control: the same with all text before the loud frames,
// TestAMidAnswerGapAfterAllTextIsReported.
func TestAMidAnswerGapAfterTextInTheSilentTailIsReported(t *testing.T) {
	r := newRuleRig(t)
	r.audio(300, 0, 0)
	r.text(" one", 100, 340, "one")
	at := r.ms()
	r.audio(300, at, at+240) // "one" plays, loud to 540 ms
	r.text(" two", 400, 640, "two")
	r.audio(2500, 0, 0) // the stall: from 600 ms, no text, no loud frame
	// H2 decides "two" once the speech that closes in the stall's sixth delta
	// has settled; the rig moves the stream faster than the Output plays, so
	// wait for it as the 2.5 s stall would in real time.
	r.waitOutcome("two", voice.OutcomeConfirmed)
	resumed := r.ms()
	r.audio(300, resumed, resumed+240) // "two" plays
	r.audio(2500, 0, 0)
	gaps := closeAndGaps(t, r)
	if len(gaps) != 1 {
		t.Fatalf("%d MidAnswerGap events, want 1: %+v", len(gaps), gaps)
	}
	if g := gaps[0]; g.Gap < 2500*time.Millisecond || g.Gap > 2600*time.Millisecond || g.Fragment != "two" {
		t.Fatalf("MidAnswerGap = gap %v, fragment %q; want 2.5 to 2.6 s from the last text, \"two\"", g.Gap, g.Fragment)
	}
}

// TestALaterAnswersTextReportsAWatchedGap fails unless a later answer's text,
// a fragment that starts a separate transcript run, keeps a gap whose resumed
// audio was the earlier answer's (Sol's review of #274 at 998b944b): "two" is
// confirmed during a 2.5 s quiet and its audio resumes at 3100 ms; 400 ms
// later, more than QuietBeforeMS after the resumption, so the resumed audio
// is not the new answer's, a fragment with transcript times 4100 to 4340 ms
// arrives. The gap is reported at once, with no 2 s quiet after it, and once.
// The earlier answer's own late text, in its run, cancels the watch: that
// answer's text had not all come before the quiet.
func TestALaterAnswersTextReportsAWatchedGap(t *testing.T) {
	for _, tc := range []struct {
		name           string
		startMS, endMS int64
		want           int
	}{
		{name: "a separate run", startMS: 4100, endMS: 4340, want: 1},
		{name: "the same run", startMS: 700, endMS: 900, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRuleRig(t)
			r.audio(300, 0, 0)
			r.text(" one", 100, 340, "one")
			r.text(" two", 400, 640, "two")
			at := r.ms()
			r.audio(300, at, at+240)
			r.audio(2500, 0, 0)
			resumed := r.ms()
			r.audio(400, resumed, resumed+240)
			r.s.mu.Lock()
			watched := r.s.gapWatch != nil
			r.s.mu.Unlock()
			if !watched {
				t.Fatal("control: no gap is watched after the resumed audio")
			}
			r.text(" later", tc.startMS, tc.endMS, "later")
			r.s.mu.Lock()
			watched = r.s.gapWatch != nil
			r.s.mu.Unlock()
			if watched {
				t.Fatal("the gap is still watched after the fragment came")
			}
			// No audio comes after the fragment, so the stream does not move:
			// only the fragment can have reported the gap.
			if tc.want > 0 {
				r.log.wait(t, "the gap reported as the fragment came", 2*time.Second, func(events []timedEvent) bool {
					return len(ofKind(events, voice.MidAnswerGap)) == tc.want
				})
			}
			if gaps := closeAndGaps(t, r); len(gaps) != tc.want {
				t.Fatalf("%d MidAnswerGap events after the close, want %d", len(gaps), tc.want)
			}
		})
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
