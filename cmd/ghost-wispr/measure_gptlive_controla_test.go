package main

import (
	"fmt"
	"strings"
	"testing"
)

// TestControlARunsAndABrokenOneNeverPasses fails if control (a) does not run, in the live
// analysis and in -score, with both its moves FAILing the coverage check, as its report lines
// show; or if a broken control (a), whose moves stay on the windows' bounds (controlAPastMS 0, a
// test seam), lets the run read anything but UNKNOWN, "the coverage check cannot fail", live or
// in -score. It is the control that makes the check able to fail: the owner's condition 3 on the
// residual ask (dispatch://INFRA-7459/ask/4b03cb5c-8786-425e-ae1c-ae95def6b396) is to keep it, as
// a later change could break it and leave every run PASS.
func TestControlARunsAndABrokenOneNeverPasses(t *testing.T) {
	runParallel(t)
	r := recordSynth(t, synthAnswers())
	deepgram := newFakeListen(t)
	zero := int64(0)
	for _, tc := range []struct {
		name           string
		past           *int64
		shown          int
		verdict, moved string
	}{
		{"control (a) as a run has it", nil, timelineShiftPast, "PASS", "FAIL: 1 of the measured words lie outside their windows (list 1)"},
		{"control (a) broken", &zero, 0, "UNKNOWN: the coverage check cannot fail (a word's audio start before its window's start, a word's audio end past its window's end)", "PASS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live := analyseRun(t.Context(), []*timelineTrace{&r.timelineTrace}, deepgram.client(), &timelineOptions{controlAPastMS: tc.past})
			var stdout, stderr strings.Builder
			scoreTimeline(t.Context(), &timelineOptions{score: r.dir, controlAPastMS: tc.past}, deepgram.client(), &stdout, &stderr)
			for _, run := range []struct{ name, report, verdict string }{
				{"live", strings.Join(live.lines, "\n"), live.verdict},
				{"-score", stdout.String(), lastLine(stdout.String())},
			} {
				if !strings.HasPrefix(run.verdict, tc.verdict) {
					t.Errorf("%s: the verdict is %q, want %q", run.name, run.verdict, tc.verdict)
				}
				for _, move := range []string{"start before its window's start", "end past its window's end"} {
					if want := fmt.Sprintf("with its audio %s by %d ms: %s", move, tc.shown, tc.moved); !strings.Contains(run.report, "control (a): ") || !strings.Contains(run.report, want) {
						t.Errorf("%s: the report has no control (a) line %q:\n%s", run.name, want, run.report)
					}
				}
			}
		})
	}
}
