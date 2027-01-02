package gptlive

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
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
// a MidAnswerGap when the resumed audio has gone quiet (the owner's answer to the
// D18 residuals, case 1): H2 confirms both words during the quiet, the
// second before it plays. The event names the quiet, the answer's last text
// fragment and the speech that resumed.
func TestAMidAnswerGapAfterAllTextIsReported(t *testing.T) {
	runParallel(t)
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
// during the quiet (the review of #274 at 998b944b). One gap of 2.5 s to
// 2.6 s is reported. Control: the same with all text before the loud frames,
// TestAMidAnswerGapAfterAllTextIsReported.
func TestAMidAnswerGapAfterTextInTheSilentTailIsReported(t *testing.T) {
	runParallel(t)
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
// while a gap is watched is weighed by its transcript run and that run's own
// anchor, never by when it arrived (the reviews of #274 at 998b944b and
// 22aeebca). "two" is confirmed during a 2.5 s quiet and its audio resumes
// at 3100 ms, loud to 3340 ms. A later answer's fragment in a new transcript
// run arrives 100, 300 or 400 ms after the resumption, with loud audio in
// the 300 ms before it: D18 gives that run no anchor, so it cannot be placed
// and the gap is reported at once (the permitted over-count), with no 2 s
// quiet after it, and once. Its transcript start, 3700 ms or, under the
// earlier answer's anchor, before the resumption (2800 ms), changes nothing.
// A fragment of the earlier answer's run is that answer's own late text and
// cancels the watch: that answer's text had not all come before the quiet.
func TestALaterAnswersTextReportsAWatchedGap(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name           string
		arrivalMS      int64 // after the resumption
		startMS, endMS int64
		want           int
	}{
		{name: "a new run, 100 ms in", arrivalMS: 100, startMS: 3700, endMS: 3940, want: 1},
		{name: "a new run, 300 ms in", arrivalMS: 300, startMS: 3700, endMS: 3940, want: 1},
		{name: "a new run, 400 ms in", arrivalMS: 400, startMS: 3700, endMS: 3940, want: 1},
		{name: "a new run whose start is before the resumption", arrivalMS: 400, startMS: 2800, endMS: 3000, want: 1},
		{name: "the same run", arrivalMS: 400, startMS: 700, endMS: 900, want: 0},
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

// TestAWatchedGapIgnoresTheEarlierAnswersAnchor fails unless a new run that
// D18 leaves with no anchor is reported, whatever its start_ms maps to under
// the earlier answer's anchor, which holds GPT-Live's transcript drift (D18
// measured about 2 s in 16 minutes): the rig gives the transcript 2.2 s
// behind the stream ("one"'s start_ms of 100 plays at 2300 ms), or 1.8 s
// ahead of it (its start_ms of 2100 plays at 300 ms). Behind, a new answer's
// text arrives 100 ms into the resumed audio and maps onto its own audio
// after it; ahead, an answer after a search has text that arrives 100 ms
// into its own audio and maps onto it. Loud audio precedes each text, so
// neither run has an anchor: both are reported, once (the permitted
// over-count).
func TestAWatchedGapIgnoresTheEarlierAnswersAnchor(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name     string
		beforeMS int64 // the stream before "one"'s text and audio
		oneMS    int64 // "one"'s start_ms
		laterMS  int64 // where the later answer's text maps, after the resumption
		want     int
	}{
		{name: "transcript 2.2 s behind, a new answer after the resumed audio", beforeMS: 2300, oneMS: 100, laterMS: 800, want: 1},
		{name: "transcript 1.8 s ahead, an answer after a search", beforeMS: 300, oneMS: 2100, laterMS: 0, want: 1},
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

// TestAWatchedGapPlacesANewRunByItsOwnAnchor fails unless a new run whose
// text comes while a gap is watched is placed by its own anchor, which D18
// decides from its own first loud frame, never by the earlier answer's
// (the coordinator's decision on #274 at 2215eb9b). "two" is confirmed during a 2.5 s
// quiet; its audio resumes at 3100 ms, loud to 3340 ms. The later answer's
// text arrives at 3700 ms, after 360 ms of quiet, and its own audio plays
// from 3900 ms, after the resumed audio: the gap is reported once that run's
// anchor is decided, at its first loud frame, and once. Its start_ms maps
// onto its own audio under the earlier answer's anchor (3700 ms), or 720 ms
// before it, inside the resumed audio, after a jump of the transcript's
// times between the two answers like the one between run 2's answers 19 and
// 20 (2980 ms): either way it is counted. A session that ends after that
// text and before any audio, while the run's anchor is undecided, reports
// the gap too.
func TestAWatchedGapPlacesANewRunByItsOwnAnchor(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name    string
		startMS int64
		ends    bool // the session ends right after the text
	}{
		{name: "its own audio after the resumed audio", startMS: 3700},
		{name: "a 720 ms jump between the answers", startMS: 3700 - 720},
		{name: "the session ends before the run's anchor", startMS: 3700, ends: true},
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
			r.audio(600, resumed, resumed+240)
			r.text(" later", tc.startMS, tc.startMS+240, "later")
			r.s.mu.Lock()
			waiting := r.s.gapWatch != nil && r.s.gapWatch.run == len(r.s.frags)-1
			newRun := slices.ContainsFunc(r.s.runs, func(run Run) bool { return run.First == len(r.s.frags)-1 })
			r.s.mu.Unlock()
			if !newRun || !waiting {
				t.Fatalf("control: new run %v, watch waiting on it %v; want both", newRun, waiting)
			}
			if !tc.ends {
				r.audio(200, 0, 0)
				at = r.ms()
				r.audio(300, at, at+240)
				r.log.wait(t, "the gap reported at the run's first loud frame", 2*time.Second, func(events []timedEvent) bool {
					return len(ofKind(events, voice.MidAnswerGap)) == 1
				})
				r.s.mu.Lock()
				held := r.s.anchors[len(r.s.frags)-1]
				r.s.mu.Unlock()
				if held != (Anchored{A: (at - tc.startMS) * perMS}) {
					t.Fatalf("control: the later answer's anchor is %+v, want %d ms", held, at-tc.startMS)
				}
				r.audio(2500, 0, 0)
			}
			if gaps := closeAndGaps(t, r); len(gaps) != 1 {
				t.Fatalf("%d MidAnswerGap events after the close, want 1", len(gaps))
			}
		})
	}
}

// TestGapsBetweenAnswersAndSearchWaitsAreNotReported fails if a quiet of 2.5
// s or more is reported as a MidAnswerGap when the next audio's text comes
// before it, between answers or after a search: that text leaves no 2 s
// quiet, so no gap is watched. It also fails unless an answer after a
// search whose text comes 100 ms after its audio is reported: loud audio
// precedes its text, so D18 gives its run no anchor and it cannot be told
// from the earlier answer's continuation (the permitted over-count). Each
// answer's transcript times map onto its audio through the first answer's
// anchor. Each quiet confirms the words before it, as a mid-answer gap does.
func TestGapsBetweenAnswersAndSearchWaitsAreNotReported(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name   string
		leadMS int64 // the resumed audio's text comes this long before it (negative: after)
		quiet  int64
		want   int
	}{
		{name: "between answers", leadMS: 200, quiet: 2500},
		{name: "search wait, text before the answer", leadMS: 200, quiet: 4000},
		{name: "search wait, text 100 ms into the answer", leadMS: -100, quiet: 4000, want: 1},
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
			if gaps := closeAndGaps(t, r); len(gaps) != tc.want {
				t.Fatalf("%d MidAnswerGap events %+v, want %d", len(gaps), gaps, tc.want)
			}
		})
	}
}

// msPtr is a transcript time as the wire sends it.
func msPtr(ms int64) *int64 { return &ms }

// TestAFragmentWithNoTimesLeavesAWatchedGapAsItIs fails unless a lettered
// fragment with no start_ms, or with no end_ms, leaves a watched gap exactly
// as it was (the review of #274 at 45645ae6): Runs keeps such a fragment in
// the run before it, the gap's own, whichever answer it is of, so it cannot
// be placed. "two" is confirmed during a 2.5 s quiet and its audio resumes at
// 3100 ms, loud to 3340 ms. A later answer's "later" arrives at 3200 ms and
// its own audio plays from 3900 ms: with no start_ms or no end_ms, the watch
// is the same after it, and the 2 s quiet after the later answer's audio
// reports the gap, once. Controls: with both times, "later" starts a new run
// that has no anchor, and the gap is reported, once; a timed fragment of the
// gap's own run cancels the watch, and none is.
func TestAFragmentWithNoTimesLeavesAWatchedGapAsItIs(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name       string
		start, end *int64
		same       bool // the watch is the same after the fragment
		want       int
	}{
		{name: "a later answer with both times", start: msPtr(4100), end: msPtr(4340), want: 1},
		{name: "the gap's own run", start: msPtr(700), end: msPtr(900)},
		{name: "a later answer with no start_ms", end: msPtr(4340), same: true, want: 1},
		{name: "a later answer with no end_ms", start: msPtr(4100), same: true, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRuleRig(t)
			r.audio(300, 0, 0)
			r.text(" one", 100, 340, "one")
			r.text(" two", 400, 640, "two")
			r.audio(300, 300, 540)
			r.audio(2500, 0, 0)
			r.waitOutcome("two", voice.OutcomeConfirmed)
			resumed := r.ms()
			r.audio(100, resumed, resumed+240)
			r.s.mu.Lock()
			before := r.s.gapWatch
			var was midAnswerGap
			if before != nil {
				was = *before
			}
			r.s.mu.Unlock()
			if before == nil || was.run >= 0 {
				t.Fatalf("control: the watch before the fragment is %+v, want one waiting on no run", before)
			}
			r.s.said(&serverEvent{Delta: " later", StartMS: tc.start, EndMS: tc.end, EventID: "later"})
			r.s.mu.Lock()
			after := r.s.gapWatch
			same := after == before && *before == was
			r.s.mu.Unlock()
			if same != tc.same {
				t.Fatalf("the watch is the same after the fragment: %v, want %v (before %+v, after %+v)", same, tc.same, was, after)
			}
			r.audio(3900-r.ms(), resumed, resumed+240)
			r.audio(300, 3900, 4140)
			r.audio(2500, 0, 0)
			if gaps := closeAndGaps(t, r); len(gaps) != tc.want {
				t.Fatalf("%d MidAnswerGap events after the close, want %d", len(gaps), tc.want)
			}
		})
	}
}

// TestAWatchedGapKeepsNoAnchorForItsRunsWords fails unless placing a watched
// gap's new run leaves the anchors the run's words read as their own
// decisions left them (the review of #274 at 45645ae6): a word reads its
// run's kept anchor after the loud frames it was decided from are gone, and
// with none kept it is unknown, so a gap that kept one would change a word.
// "two" is confirmed during a 2.5 s quiet; its audio resumes at 3100 ms, loud
// to 3340 ms. The later answer's text arrives at 3700 ms, its audio from
// 3900 ms, and it goes on for 42 s, past the 30 s of loud frames the session
// keeps, before its last word, "final", which is valid. When the run's
// earlier fragments have no event id, or hold no word (" Ω "), no word asks
// for the run's anchor before its loud frames go, and "final" is unknown, as
// it was before the count, with the anchor kept by no one; the gap is counted
// once either way. Control: with valid words throughout, the run's words
// keep its anchor, and "final" is confirmed.
func TestAWatchedGapKeepsNoAnchorForItsRunsWords(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name          string
		noID, noWords bool
		want          voice.Outcome
	}{
		{name: "valid words throughout", want: voice.OutcomeConfirmed},
		{name: "no event ids before the last word", noID: true, want: voice.OutcomeUnknown},
		{name: "no words before the last word", noWords: true, want: voice.OutcomeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRuleRig(t)
			r.audio(300, 0, 0)
			r.text(" one", 100, 340, "one")
			r.text(" two", 400, 640, "two")
			r.audio(300, 300, 540)
			r.audio(2500, 0, 0)
			r.waitOutcome("two", voice.OutcomeConfirmed)
			resumed := r.ms()
			r.audio(600, resumed, resumed+240)
			say := func(startMS, endMS int64, key string) {
				text := " later"
				if tc.noID {
					key = ""
				}
				if tc.noWords {
					text = " Ω "
				}
				r.text(text, startMS, endMS, key)
			}
			say(3700, 3940, "first")
			r.s.mu.Lock()
			first := len(r.s.frags) - 1
			waiting := r.s.gapWatch != nil && r.s.gapWatch.run == first
			r.s.mu.Unlock()
			if !waiting {
				t.Fatal("control: the watch does not wait on the later answer's run")
			}
			r.audio(200, 0, 0)
			for i := range 42 {
				at := r.ms()
				say(at-200, at+40, fmt.Sprintf("bridge%d", i))
				r.audio(1000, at, at+980)
			}
			at := r.ms()
			r.text(" final", at-200, at+40, "final")
			r.audio(300, at, at+240)
			r.audio(3500, 0, 0)
			for deadline := time.Now().Add(5 * time.Second); r.outcome("final") == 0; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("\"final\" was never decided")
				}
			}
			r.s.mu.Lock()
			_, kept := r.s.anchors[first]
			trimmed := r.s.keptFrom > r.s.frags[first].N
			sameRun := r.s.runs[len(r.s.runs)-1].First == first
			r.s.mu.Unlock()
			if !trimmed || !sameRun {
				t.Fatalf("control: the run's first loud frames dropped %v, \"final\" in its run %v; want both", trimmed, sameRun)
			}
			if got := r.outcome("final"); got != tc.want || kept != (tc.want == voice.OutcomeConfirmed) {
				t.Fatalf("\"final\" is %d with the run's anchor kept %v; want %d, kept %v", got, kept, tc.want, tc.want == voice.OutcomeConfirmed)
			}
			if gaps := closeAndGaps(t, r); len(gaps) != 1 {
				t.Fatalf("%d MidAnswerGap events after the close, want 1", len(gaps))
			}
		})
	}
}

// gapFragment is one fragment of a generated gap trace: its text, its times
// (nil for none on the wire), its event id, and the delta before which it
// arrives.
type gapFragment struct {
	text           string
	startMS, endMS *int64
	key            string
	at             int
}

// gapTrace is a generated primary stream, loud or quiet ms by ms, and its
// transcript's fragments.
type gapTrace struct {
	loud  []bool
	frags []gapFragment
}

// How generateGapTrace sends a word's fragment.
const (
	gapValid   = iota // as the wire sends most
	gapFaults         // at random with a fault: no start_ms, no end_ms or no event id, an earlier fragment's event id, or a fragment that holds no word after it
	gapNoStart        // with no start_ms
	gapNoID           // with no event id
	gapNoWord         // as " Ω ", lettered and holding no word
)

// generateGapTrace builds answers whose audio follows their transcript times,
// shaped to reach every branch of the gap count: an answer whose audio stalls
// for 2.1 to 3.5 s after all its text came, its text arriving in its last
// word's audio or silent tail; after it, more text of the gap's own run, a
// new run whose text comes during the resumed audio or after it, a new run
// whose first fragment has no start_ms, a quiet of 2.5 s or more, or a new
// run whose fragments have no event id or hold no word for longer than the
// session keeps loud frames, before valid words (the review of #274 at
// 45645ae6). Between them come answers whose text precedes their audio, and
// throughout, fragments with no start_ms, no end_ms or no event id.
func generateGapTrace(rng *rand.Rand) *gapTrace {
	g := &gapTrace{}
	now := func() int { return len(g.loud) }
	quiet := func(ms int) { g.loud = append(g.loud, make([]bool, ms)...) }
	sound := func(ms int) {
		for range ms {
			g.loud = append(g.loud, true)
		}
	}
	lastAt := 0
	tsMS := int64(100 + rng.IntN(400)) // the transcript's time of the next word
	// say sends a word's fragment, timed [startMS, endMS], to arrive at ms
	// arrive of the stream, and never before the fragment before it.
	say := func(startMS, endMS int64, arrive, how int) {
		lastAt = max(lastAt, arrive/100)
		f := gapFragment{text: fmt.Sprintf(" w%d", len(g.frags)), startMS: msPtr(startMS), endMS: msPtr(endMS), key: fmt.Sprintf("g%d", len(g.frags)), at: lastAt}
		switch r := rng.IntN(100); {
		case how == gapNoStart:
			f.startMS = nil
		case how == gapNoID:
			f.key = ""
		case how == gapNoWord:
			f.text = " Ω "
		case how != gapFaults:
		case r < 6:
			f.startMS = nil
		case r < 10:
			f.endMS = nil
		case r < 18:
			f.key = ""
		case r < 21 && len(g.frags) != 0:
			f.key = g.frags[rng.IntN(len(g.frags))].key
		case r < 27:
			g.frags = append(g.frags, f)
			f = gapFragment{text: " Ω ", startMS: msPtr(endMS), endMS: msPtr(endMS), key: fmt.Sprintf("g%d", len(g.frags)), at: lastAt}
		}
		g.frags = append(g.frags, f)
	}
	// word plays a word now, its text arriving lead ms before its audio.
	word := func(lead, how int) {
		dur, gap := 200+rng.IntN(200), 60+rng.IntN(80)
		say(tsMS, tsMS+int64(dur)-40, now()-lead, how)
		sound(dur)
		quiet(gap)
		tsMS += int64(dur + gap)
	}
	words := func(count, how int) {
		for range count {
			word(rng.IntN(300), how)
		}
	}
	// newRun moves the transcript's times 2 s or more past the last word's
	// end, which starts a new run (Runs).
	newRun := func() { tsMS += int64(2000 + rng.IntN(3000)) }
	quiet(300)
	words(2+rng.IntN(4), gapValid)
	for range 3 + rng.IntN(3) {
		if rng.IntN(3) == 0 {
			// The next answer's text comes 200 ms before its audio: no gap.
			quiet(2500 + rng.IntN(1500))
			newRun()
			word(200, gapFaults)
			words(rng.IntN(4), gapFaults)
			continue
		}
		// An answer whose audio stalls after all its text came.
		words(1+rng.IntN(3), gapFaults)
		arrive := now() - rng.IntN(150)
		rest := make([][2]int, 1+rng.IntN(3))
		for i := range rest {
			rest[i] = [2]int{200 + rng.IntN(200), 60 + rng.IntN(80)}
			say(tsMS, tsMS+int64(rest[i][0])-40, arrive, gapFaults)
			tsMS += int64(rest[i][0] + rest[i][1])
		}
		quiet(2100 + rng.IntN(1400))
		from := now()
		for _, w := range rest {
			sound(w[0])
			quiet(w[1])
		}
		to := now()
		switch rng.IntN(6) {
		case 0: // More text of the gap's own run.
			quiet(rng.IntN(600))
			words(1+rng.IntN(3), gapFaults)
		case 1: // A new run whose text comes during the resumed audio.
			newRun()
			arrive := from + rng.IntN(to-from)
			quiet(200 + rng.IntN(400))
			dur, gap := 200+rng.IntN(200), 60+rng.IntN(80)
			say(tsMS, tsMS+int64(dur)-40, arrive, gapValid)
			sound(dur)
			quiet(gap)
			tsMS += int64(dur + gap)
			words(rng.IntN(3), gapFaults)
		case 2: // A new run whose text comes after the resumed audio.
			lead := 100 + rng.IntN(600)
			quiet(300 + lead + rng.IntN(400))
			newRun()
			word(lead, gapValid)
			words(rng.IntN(3), gapFaults)
		case 3: // A new run whose first fragment has no start_ms.
			newRun()
			say(tsMS, tsMS+200, from+rng.IntN(to-from+300), gapNoStart)
			quiet(600 + rng.IntN(400))
			word(rng.IntN(300), gapValid)
			words(rng.IntN(3), gapFaults)
		case 4: // A quiet of 2.5 s or more.
			quiet(2500 + rng.IntN(1000))
			newRun()
			word(200, gapFaults)
			words(rng.IntN(3), gapFaults)
		case 5: // A new run with no event ids, or no words, for 33 to 40 s.
			how := gapNoID + rng.IntN(2)
			lead := 100 + rng.IntN(600)
			quiet(300 + lead + rng.IntN(400))
			newRun()
			start, long := now(), 33000+rng.IntN(7000)
			word(lead, how)
			for now()-start < long {
				word(rng.IntN(300), how)
			}
			words(1+rng.IntN(2), gapValid)
		}
	}
	quiet(6000)
	g.loud = g.loud[:len(g.loud)/100*100]
	return g
}

// gapDecision is one word's or fragment's decision in a run of a gap trace:
// its outcome, whether its speech is ambiguous, and its speech, numbered in
// the order the run's decisions first name each (0 for none).
type gapDecision struct {
	outcome   voice.Outcome
	ambiguous bool
	speech    int
}

// gapRun is what a run of a gap trace decided, and what its gap count did:
// the gaps it watched, held on a new run, and reported; the fragments with
// no start_ms or end_ms that a watch outlived unchanged; and the first
// fragment of each new run a held watch was decided on (placed). dropped
// holds the first fragment of each run whose anchor no word kept, whose
// loud frames the session dropped, and that has a valid word: a run placed
// with the count and so dropped without it is the shape in which a gap that
// kept the anchor changed a word (the review of #274 at 45645ae6).
type gapRun struct {
	words, fragments                     []gapDecision
	watched, held, reported, untimedKept int
	placed                               []int
	dropped                              map[int]bool
}

// runGapTrace drives g through a session, with the gap count or without it
// (off), and returns what it decided. Each delta waits until the Output has
// settled all but the last 200 ms of the open speech's audio, as a speaker
// that keeps up with GPT-Live's real-time stream has. A session fed faster
// than its Output plays leaves its decisions waiting on audio queued far
// back: on a stream that plays in real time, trace 4's 40 s run left three
// waits behind 148,800 bytes the speech had not yet given the Output, past
// the 10 s settle allows (the review of #274 at ab91167f saw that timeout
// under the race detector). After each fragment and each delta it waits
// until no decision waits on the Output: the session then has made every
// decision it would make with all its audio settled, at the count it would
// make it at, so two runs of one trace decide alike.
func runGapTrace(t *testing.T, g *gapTrace, off bool) gapRun {
	t.Helper()
	s, _ := openLifecycleSession(t, fastOutput(t, &propertyStream{}), nil)
	log := logEvents(s)
	s.mu.Lock()
	s.noGapCount = off
	s.mu.Unlock()
	settle := func() {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
			s.mu.Lock()
			waits := len(s.settleWatches)
			s.mu.Unlock()
			if waits == 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("control: %d settlement waits never ended:%s", waits, settleWaitsOf(s))
			}
		}
	}
	run := gapRun{dropped: map[int]bool{}}
	var watch *midAnswerGap // as last seen, and its fields then
	var last midAnswerGap
	// observe records what the count did since it last looked. The caller
	// holds mu.
	observe := func() {
		w := s.gapWatch
		if watch != nil && w != watch && last.run >= 0 {
			run.placed = append(run.placed, last.run)
		}
		if w != nil && w != watch {
			run.watched++
		}
		if w != nil && w.run >= 0 && (w != watch || last.run < 0) {
			run.held++
		}
		watch = w
		if w != nil {
			last = *w
		}
	}
	next := 0
	for k := range len(g.loud) / 100 {
		for ; next < len(g.frags) && g.frags[next].at <= k; next++ {
			f := g.frags[next]
			event := &serverEvent{Delta: f.text, EventID: f.key}
			if f.startMS != nil {
				event.StartMS = msPtr(*f.startMS)
			}
			if f.endMS != nil {
				event.EndMS = msPtr(*f.endMS)
			}
			s.mu.Lock()
			before, was := s.gapWatch, midAnswerGap{}
			if before != nil {
				was = *before
			}
			s.mu.Unlock()
			s.said(event)
			settle()
			s.mu.Lock()
			if before != nil && was.run < 0 && (f.startMS == nil || f.endMS == nil) {
				if s.gapWatch != before || *before != was {
					t.Errorf("fragment %d (%q, start_ms %v, end_ms %v) changed the watch from %+v to %+v", next, f.text, f.startMS, f.endMS, was, s.gapWatch)
				}
				run.untimedKept++
			}
			observe()
			s.mu.Unlock()
		}
		pcm := make([]int16, genDelta)
		for i := range pcm {
			if g.loud[k*100+i/perMS] {
				pcm[i] = 3000
			}
		}
		s.outputAudio(encodePCM(pcm))
		settleSpeech(t, s, 2*genDelta)
		settle()
		s.mu.Lock()
		observe()
		s.mu.Unlock()
	}
	s.mu.Lock()
	pending := len(s.pendingDelivery)
	s.mu.Unlock()
	if pending != 0 || next != len(g.frags) {
		t.Fatalf("control: %d of %d fragments sent, %d undecided after the trace's last 6 s of quiet", next, len(g.frags), pending)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	events := log.wait(t, "the session's close", 10*time.Second, func(events []timedEvent) bool {
		return len(ofKind(events, voice.Closed)) != 0
	})
	run.reported = len(ofKind(events, voice.MidAnswerGap))
	s.mu.Lock()
	defer s.mu.Unlock()
	speeches := map[uint64]int{}
	speech := func(id uint64) int {
		if _, ok := speeches[id]; !ok && id != 0 {
			speeches[id] = len(speeches) + 1
		}
		return speeches[id]
	}
	for _, st := range s.wordStates {
		run.words = append(run.words, gapDecision{outcome: st.outcome, ambiguous: st.ambiguous, speech: speech(st.owner)})
	}
	for _, f := range s.delivery {
		run.fragments = append(run.fragments, gapDecision{outcome: f.outcome, ambiguous: f.ambiguous, speech: speech(f.finalSpeech)})
	}
	for _, r := range s.runs {
		if _, kept := s.anchors[r.First]; kept || s.keptFrom <= s.frags[r.First].N-DeliveryRule.QuietBeforeMS*perMS {
			continue
		}
		run.dropped[r.First] = slices.ContainsFunc(r.Words, func(w int) bool {
			return Invalid(s.frags, &s.words[w], s.reset) == "" && s.words[w].Timed && s.words[w].First >= 0
		})
	}
	return run
}

// settleWaitsOf describes each settlement wait s has, with what its playback
// has settled and the state of the speech that plays it, for a wait that
// never ends.
func settleWaitsOf(s *session) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	speeches := slices.Clone(s.playingNow())
	for _, sp := range s.speeches {
		if !slices.Contains(speeches, sp) {
			speeches = append(speeches, sp)
		}
	}
	var b strings.Builder
	for w := range s.settleWatches {
		settled, gone := w.playback.Settled()
		fmt.Fprintf(&b, "\n\twait for %d samples: settled %d, gone %v, held by the Output %v", w.count, settled, gone, w.playback.Holds())
		for _, sp := range speeches {
			if sp.playback != w.playback {
				continue
			}
			sp.mu.Lock()
			fmt.Fprintf(&b, "; speech %d: %d samples, %d writes, %d bytes queued, finished %v, stopped %v, closed %v, cut %v, current %v",
				sp.id, sp.samples, sp.writes, sp.queuedBytes, sp.finished, sp.stopped, sp.closed, sp.cut, sp == s.current)
			sp.mu.Unlock()
		}
	}
	return b.String()
}

// TestTheGapCountChangesNoDeliveryDecision fails if the gap count changes
// any word's or fragment's decision (the owner's condition on the count,
// dispatch://INFRA-7459/ask/4b03cb5c-8786-425e-ae1c-ae95def6b396): it drives
// generated traces through a session with the count and through one with it
// removed (noGapCount), and compares every word's and fragment's outcome,
// ambiguity and speech. Controls: the session without the count watches and
// reports nothing; with it, the traces watch gaps, hold watches on new runs,
// report and cancel gaps, and keep a watch through a fragment with no
// start_ms or end_ms; and a new run the count placed has no anchor its words
// kept without the count, a valid word, and loud frames the session dropped:
// the shape in which 45645ae6's gap kept the anchor and changed a word
// (the review of #274 at 45645ae6). The planted fault gap_keeps_anchor
// (testdata/faults/delivery_fault.go), which places the run through the
// words' anchorLocked, fails it.
func TestTheGapCountChangesNoDeliveryDecision(t *testing.T) {
	runParallel(t)
	rng := rand.New(rand.NewPCG(7459, 274))
	var mu sync.Mutex
	var watched, held, reported, untimedKept, shapes int
	t.Run("traces", func(t *testing.T) {
		for i := range 8 {
			g := generateGapTrace(rng)
			t.Run(fmt.Sprintf("trace_%d", i), func(t *testing.T) {
				t.Parallel()
				with := runGapTrace(t, g, false)
				without := runGapTrace(t, g, true)
				if without.watched != 0 || without.reported != 0 {
					t.Fatalf("control: with the count removed, %d gaps watched and %d reported", without.watched, without.reported)
				}
				if len(with.words) != len(without.words) || len(with.fragments) != len(without.fragments) {
					t.Fatalf("%d words and %d fragments with the count, %d and %d without", len(with.words), len(with.fragments), len(without.words), len(without.fragments))
				}
				for w := range with.words {
					if with.words[w] != without.words[w] {
						t.Errorf("word %d: %+v with the count, %+v without", w, with.words[w], without.words[w])
					}
				}
				for j := range with.fragments {
					if with.fragments[j] != without.fragments[j] {
						t.Errorf("fragment %d (%q): %+v with the count, %+v without", j, g.frags[j].text, with.fragments[j], without.fragments[j])
					}
				}
				shape := 0
				for _, first := range with.placed {
					if without.dropped[first] {
						shape++
					}
				}
				outcomes := map[voice.Outcome]int{}
				for _, d := range with.words {
					outcomes[d.outcome]++
				}
				t.Logf("%d s, %d words (%d confirmed, %d unknown), %d fragments: %d gaps watched, %d held on a new run, %d reported, %d untimed fragments kept, %d placed runs with no kept anchor and dropped loud frames",
					len(g.loud)/1000, len(with.words), outcomes[voice.OutcomeConfirmed], outcomes[voice.OutcomeUnknown], len(with.fragments), with.watched, with.held, with.reported, with.untimedKept, shape)
				mu.Lock()
				defer mu.Unlock()
				watched += with.watched
				held += with.held
				reported += with.reported
				untimedKept += with.untimedKept
				shapes += shape
			})
		}
	})
	if watched == 0 || held == 0 || reported == 0 || reported == watched || untimedKept == 0 || shapes == 0 {
		t.Fatalf("UNKNOWN: the traces did not reach every branch of the count: %d gaps watched, %d held on a new run, %d reported (%d cancelled), %d untimed fragments kept, %d placed runs with no kept anchor and dropped loud frames",
			watched, held, reported, watched-reported, untimedKept, shapes)
	}
}
