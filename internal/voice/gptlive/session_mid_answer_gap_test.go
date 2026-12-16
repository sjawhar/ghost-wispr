package gptlive

import (
	"slices"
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

// TestALaterAnswersTextReportsAWatchedGap fails unless a fragment that comes
// while a gap is watched is placed by its own transcript times, mapped onto
// the stream with the earlier answer's anchor (OnStream), never by when it
// arrived (Sol's reviews of #274 at 998b944b and 22aeebca). "two" is
// confirmed during a 2.5 s quiet and its audio resumes at 3100 ms, loud to
// 3340 ms; the answer's anchor is 200 ms, its text's 100 ms playing at 300
// ms. A later answer's fragment, in a new transcript run with transcript
// times 3700 to 3940 ms, which that anchor maps onto the later answer's own
// audio from 3900 ms, after the resumed audio, arrives 100, 300 or 400 ms
// after the resumption: the resumed audio was the earlier answer's, and the
// gap is reported at once, with no 2 s quiet after it, and once. A fragment
// of the earlier answer's run, or of a new run whose transcript start maps
// before the resumption, is the earlier answer's own late text and cancels
// the watch: that answer's text had not all come before the quiet.
func TestALaterAnswersTextReportsAWatchedGap(t *testing.T) {
	for _, tc := range []struct {
		name           string
		arrivalMS      int64 // after the resumption
		startMS, endMS int64
		want           int
	}{
		{name: "a new run after the resumed audio, 100 ms in", arrivalMS: 100, startMS: 3700, endMS: 3940, want: 1},
		{name: "a new run after the resumed audio, 300 ms in", arrivalMS: 300, startMS: 3700, endMS: 3940, want: 1},
		{name: "a new run after the resumed audio, 400 ms in", arrivalMS: 400, startMS: 3700, endMS: 3940, want: 1},
		{name: "the same run", arrivalMS: 400, startMS: 700, endMS: 900, want: 0},
		{name: "a new run before the resumption", arrivalMS: 400, startMS: 2800, endMS: 3000, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRuleRig(t)
			r.audio(300, 0, 0)
			r.text(" one", 100, 340, "one")
			r.text(" two", 400, 640, "two")
			at := r.ms()
			r.audio(300, at, at+240)
			r.audio(2500, 0, 0)
			r.waitOutcome("two", voice.OutcomeConfirmed)
			resumed := r.ms()
			r.audio(tc.arrivalMS, resumed, resumed+240)
			r.s.mu.Lock()
			watched := r.s.gapWatch != nil
			r.s.mu.Unlock()
			if !watched {
				t.Fatal("control: no gap is watched after the resumed audio")
			}
			r.text(" later", tc.startMS, tc.endMS, "later")
			r.s.mu.Lock()
			watched = r.s.gapWatch != nil
			newRun := slices.ContainsFunc(r.s.runs, func(run Run) bool { return run.First == len(r.s.frags)-1 })
			r.s.mu.Unlock()
			if want := tc.name != "the same run"; newRun != want {
				t.Fatalf("control: the fragment starts a new run: %v, want %v", newRun, want)
			}
			if watched {
				t.Fatal("the gap is still watched after the fragment came")
			}
			// No audio has come since the fragment, so the stream has not moved:
			// only the fragment can have reported the gap.
			if tc.want > 0 {
				r.log.wait(t, "the gap reported as the fragment came", 2*time.Second, func(events []timedEvent) bool {
					return len(ofKind(events, voice.MidAnswerGap)) == tc.want
				})
			}
			// The rest of the resumed audio, then the later answer's own from
			// 3900 ms, then quiet.
			r.audio(3900-r.ms(), resumed, resumed+240)
			at = r.ms()
			r.audio(300, at, at+240)
			r.audio(2500, 0, 0)
			if gaps := closeAndGaps(t, r); len(gaps) != tc.want {
				t.Fatalf("%d MidAnswerGap events after the close, want %d", len(gaps), tc.want)
			}
		})
	}
}

// TestAWatchedGapPlacesTextThroughTheAnchorUnderDrift fails unless a later
// answer's fragment is placed through the earlier answer's anchor (OnStream,
// D18's mapping of words' windows), never by its raw start_ms, when
// GPT-Live's transcript clock has drifted from the stream: D18 measured
// about 2 s in 16 minutes. The rig gives the drift at once, as the anchor:
// the transcript runs 2.2 s behind the stream ("one"'s start_ms of 100 plays
// at 2300 ms), or 1.8 s ahead of it (its start_ms of 2100 plays at 300 ms).
// Behind, a new answer whose text maps onto its own audio 800 ms after the
// resumption, after the resumed audio, has a raw start_ms 1.4 s before the
// resumption: the gap is reported, once. Ahead, an answer after a search,
// whose text comes 100 ms into its audio and maps onto it, has a raw
// start_ms 1.8 s after the resumption: no gap.
func TestAWatchedGapPlacesTextThroughTheAnchorUnderDrift(t *testing.T) {
	for _, tc := range []struct {
		name     string
		beforeMS int64 // the stream before "one"'s text and audio
		oneMS    int64 // "one"'s start_ms
		laterMS  int64 // where the later answer's text maps, after the resumption
		want     int
	}{
		{name: "transcript 2.2 s behind, a new answer after the resumed audio", beforeMS: 2300, oneMS: 100, laterMS: 800, want: 1},
		{name: "transcript 1.8 s ahead, an answer after a search", beforeMS: 300, oneMS: 2100, laterMS: 0, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRuleRig(t)
			r.audio(tc.beforeMS, 0, 0)
			r.text(" one", tc.oneMS, tc.oneMS+240, "one")
			r.text(" two", tc.oneMS+300, tc.oneMS+540, "two")
			at := r.ms()
			anchor := at - tc.oneMS
			r.audio(300, at, at+240)
			r.audio(2500, 0, 0)
			r.waitOutcome("two", voice.OutcomeConfirmed)
			r.s.mu.Lock()
			held := r.s.anchors[r.s.runs[0].First]
			r.s.mu.Unlock()
			if held != (Anchored{A: anchor * perMS}) {
				t.Fatalf("control: the answer's anchor is %+v, want %d ms", held, anchor)
			}
			resumed := r.ms()
			r.audio(100, resumed, resumed+240)
			r.s.mu.Lock()
			watched := r.s.gapWatch != nil
			r.s.mu.Unlock()
			if !watched {
				t.Fatal("control: no gap is watched after the resumed audio")
			}
			startMS := resumed + tc.laterMS - anchor
			r.text(" later", startMS, startMS+240, "later")
			r.s.mu.Lock()
			watched = r.s.gapWatch != nil
			newRun := slices.ContainsFunc(r.s.runs, func(run Run) bool { return run.First == len(r.s.frags)-1 })
			r.s.mu.Unlock()
			if !newRun {
				t.Fatal("control: the later answer's fragment does not start a new run")
			}
			if watched {
				t.Fatal("the gap is still watched after the fragment came")
			}
			if tc.want > 0 {
				r.log.wait(t, "the gap reported as the fragment came", 2*time.Second, func(events []timedEvent) bool {
					return len(ofKind(events, voice.MidAnswerGap)) == tc.want
				})
			}
			// The rest of the resumed audio, then the later answer's own audio
			// where its text maps, then quiet.
			if tc.laterMS > 0 {
				r.audio(resumed+tc.laterMS-r.ms(), resumed, resumed+240)
				at = r.ms()
				r.audio(300, at, at+240)
			} else {
				r.audio(200, resumed, resumed+240)
			}
			r.audio(2500, 0, 0)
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
// it. Each answer's transcript times map onto its audio through the first
// answer's anchor (OnStream), as the session maps them. Each quiet confirms
// the words before it, as a mid-answer gap does.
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
			anchor := at - 100 // its start_ms of 100 plays at at
			r.audio(300, at, at+240)
			r.audio(tc.quiet, 0, 0)
			if got := r.outcome("first"); got != voice.OutcomeConfirmed {
				t.Fatalf("control: the first answer is %d during the quiet, want confirmed", got)
			}
			if tc.leadMS > 0 {
				startMS := r.ms() + tc.leadMS - anchor
				r.text(" answer", startMS, startMS+240, "second")
				r.audio(tc.leadMS, 0, 0)
				at = r.ms()
				r.audio(300, at, at+240)
			} else {
				at = r.ms()
				r.audio(-tc.leadMS, at, at+240)
				r.text(" answer", at-anchor, at-anchor+240, "second")
				r.audio(300+tc.leadMS, at, at+240)
			}
			r.audio(2500, 0, 0)
			if gaps := closeAndGaps(t, r); len(gaps) != 0 {
				t.Fatalf("MidAnswerGap events %+v for a resumed audio with its own text", gaps)
			}
		})
	}
}
