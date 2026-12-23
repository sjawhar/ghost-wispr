package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// ratioTrace is a session of four questions, at 100, 210, 260 and 320 s, the first three
// answered, whose GPT-Live context window reported ratios at the stream's seconds given.
func ratioTrace(ratios map[float64]float64) (*timelineTrace, []timelineSpan) {
	tr := &timelineTrace{events: timelineEvents{kept: true}}
	var loud []timelineSpan
	for i, at := range []int64{100, 210, 260, 320} {
		tr.questions = append(tr.questions, timelineQuestion{name: fmt.Sprintf("q%d.wav", i+1), kind: kindList, start: at * timelineRate, interrupt: -1, searchTimeout: -1})
		if i < 3 {
			loud = append(loud, timelineSpan{(at + 5) * timelineRate, (at+5)*timelineRate + timelineFrame})
		}
	}
	for _, at := range []float64{50, 200, 250, 300, 330} {
		if r, ok := ratios[at]; ok {
			tr.events.add(int64(at*timelineRate), fmt.Appendf(nil, `{"type":"session.usage.updated","usage":{"seconds":%g},"context_window":{"usage_ratio":%g}}`, at, r))
		}
	}
	return tr, loud
}

// TestTheReportSaysTheContextWindowFellWhileTheSessionAnswered fails if the report, when
// GPT-Live's usage_ratio falls after its highest, does not say so, that GPT-Live replaces its
// voice engine within the session past 0.90 of the window, and how many of the questions asked
// after the highest the session answered; or says it when the ratio never fell (the control).
// The D23b rerun of 2026-12-15 rose to 0.91 at 2,940 s and fell to 0.24 while session 1 went on
// answering, which its report gave only as "last 0.24, highest 0.91".
func TestTheReportSaysTheContextWindowFellWhileTheSessionAnswered(t *testing.T) {
	tr, loud := ratioTrace(map[float64]float64{50: 0.5, 200: 0.91, 250: 0.2, 300: 0.24})
	rep := &timelineReport{}
	reportTimelineEvents(rep, tr, loud)
	want := "GPT-Live context window: usage_ratio last 0.24 at 300.0 s, highest 0.91 at 200.0 s; audio usage 300.0 s; " +
		"after its highest it fell to 0.20 at 250.0 s (GPT-Live starts a replacement voice engine within the session past 0.90 of the window), " +
		"and the session answered 2 of the 3 questions asked after its highest"
	if got := strings.Join(rep.lines, "\n"); !strings.Contains(got, want) {
		t.Fatalf("the report lacks %q:\n%s", want, got)
	}
	tr, loud = ratioTrace(map[float64]float64{50: 0.5, 200: 0.6, 300: 0.7})
	rep = &timelineReport{}
	reportTimelineEvents(rep, tr, loud)
	if got := strings.Join(rep.lines, "\n"); !strings.Contains(got, "GPT-Live context window: usage_ratio last 0.70 at 300.0 s, highest 0.70 at 300.0 s; audio usage 300.0 s\n") || strings.Contains(got, "fell") {
		t.Fatalf("control, a ratio that never fell:\n%s", got)
	}
}

// TestTheReportSaysWhereEachSessionEndedShort fails if the report of a run that went on in a new
// session does not say where on its stream each session it went on from ended. The D23b rerun's
// said session 1 ended for a search that never ended, but not that it was 3,645 s in.
func TestTheReportSaysWhereEachSessionEndedShort(t *testing.T) {
	runParallel(t)
	dir := twoSessions(t, 1)
	info, err := os.Stat(filepath.Join(dir, "primary.pcm"))
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr strings.Builder
	scoreTimeline(t.Context(), &timelineOptions{score: dir}, newFakeListen(t).client(), &stdout, &stderr)
	want := fmt.Sprintf("session 1 ended short at %.1f s of its stream: 3 questions in a row were not answered after 9.0 s of answer audio; the run went on in session 2 (session-2)", float64(info.Size()/2)/timelineRate)
	if !strings.Contains(stdout.String(), want) {
		t.Fatalf("the report lacks %q:\n%s", want, stdout.String())
	}
	if regexp.MustCompile(`session 2 ended short`).MatchString(stdout.String()) {
		t.Fatalf("the report says the last session ended short:\n%s", stdout.String())
	}
}
