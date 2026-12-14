package main

import (
	"fmt"
	"strings"
	"testing"
)

// coverageSample reproduces Sol's position-correlated sample: eight answers,
// each with 40 words and pauses of 1.5 seconds before words 21 and 36.
func coverageSample(faulty, repeated bool) (*synthRun, func(string) (string, bool)) {
	b := newSynthRun()
	b.quiet(4000)
	rename := map[string]string{}
	for answer := range 8 {
		b.question(fmt.Sprintf("q%d.wav", answer+1))
		b.quiet(500)
		for pos := range 40 {
			id := b.nextID
			boundary := pos < 5 || pos >= 35 || pos == 20
			start, end := int64(800), int64(1000)
			if faulty && boundary {
				start, end = 2500, 2300
			}
			pause := 100
			if pos == 19 || pos == 34 {
				pause = 1500
			}
			if pos == 39 {
				pause = 0
			}
			b.word(start, end, pause)
			if repeated && boundary {
				name := fmt.Sprintf("boundary%d", pos)
				rename[fmt.Sprintf("w%d", id)] = name
				b.steps[b.transcriptStepForCoverage(id)].trace.Text = " " + name
			}
		}
		b.quiet(5000)
	}
	return b, func(name string) (string, bool) {
		if renamed, ok := rename[name]; ok {
			return renamed, true
		}
		return name, true
	}
}

func (b *synthRun) transcriptStepForCoverage(id int) int {
	wanted := fmt.Sprintf("event_%d", id)
	for i, step := range b.steps {
		if step.trace != nil && step.trace.EventID == wanted {
			return i
		}
	}
	panic("missing synthetic word " + wanted)
}

func TestPositionalCoverageExposesSystematicSampling(t *testing.T) {
	for _, tc := range []struct {
		name             string
		faulty, repeated bool
		words            int
		verdict          string
	}{
		{"unique inside", false, false, 312, "PASS"},
		{"unique outliers", true, false, 312, "FAIL: the largest end offset is 2300 ms"},
		{"repeated outliers", true, true, 232, "PASS (sample; uncovered: first 5, last 5, after pause"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, edit := coverageSample(tc.faulty, tc.repeated)
			f := newFakeWhisper(t)
			f.edit = edit
			r := recordSynth(t, b)
			if resets := r.fragmentResets(); len(resets) > 0 {
				t.Fatalf("unexpected resets: %v", resets)
			}
			report := analyseTimeline(t.Context(), r, f.client(), defaultTimelineOptions())
			if report.words != tc.words || !strings.HasPrefix(report.verdict, tc.verdict) {
				t.Fatalf("words=%d verdict=%s want %d, %s", report.words, report.verdict, tc.words, tc.verdict)
			}
			t.Logf("verdict: %s\n%s", report.verdict, strings.Join(report.lines, "\n"))
			if tc.repeated {
				linesHold(t, report, "coverage answer 1 (q1.wav): 29/40 measured", "first 5: 0/5", "last 5: 0/5", "after pause: 0/2", "middle: 29/30")
				if strings.Contains(report.verdict, "answer 1:first 5") {
					t.Fatalf("verdict repeats per-answer details already covered by the aggregate: %s", report.verdict)
				}
			}
		})
	}
}

func TestPositionalCoverageExposesWholeAnswers(t *testing.T) {
	b, _ := coverageSample(false, false)
	rename := map[string]string{}
	for _, answer := range []int{0, 7} {
		for pos := range 40 {
			id := answer*40 + pos
			name := fmt.Sprintf("shared%d", pos)
			rename[fmt.Sprintf("w%d", id)] = name
			e := b.steps[b.transcriptStepForCoverage(id)].trace
			e.Text = " " + name
			e.StartMS = int64Ptr(b.words[id].audioStart/24 - 2500)
			e.EndMS = int64Ptr(b.words[id].audioEnd/24 - 2300)
		}
	}
	f := newFakeWhisper(t)
	f.edit = func(name string) (string, bool) {
		if renamed, ok := rename[name]; ok {
			return renamed, true
		}
		return name, true
	}
	report := analyseTimeline(t.Context(), recordSynth(t, b), f.client(), defaultTimelineOptions())
	if report.words != 234 || !strings.Contains(report.verdict, "uncovered answers: 1, 8") {
		t.Fatalf("words=%d verdict=%s; want 234 and uncovered answers 1, 8", report.words, report.verdict)
	}
	t.Logf("verdict: %s\n%s", report.verdict, strings.Join(report.lines, "\n"))
	linesHold(t, report, "coverage answer 1 (q1.wav): 0/40 measured", "coverage answer 8 (q8.wav): 0/40 measured", "coverage answer 2 (q2.wav): 39/40 measured")
}

// Coverage in other answers must not hide an empty position group in one
// answer. The first and last five words of answers 1 and 8 are repeated;
// the other answers still cover those positions.
func TestPositionalCoverageNamesAnEmptyGroupInOneAnswer(t *testing.T) {
	b, _ := coverageSample(false, false)
	rename := map[string]string{}
	for _, answer := range []int{0, 7} {
		for pos := range 40 {
			if pos >= 5 && pos < 35 {
				continue
			}
			id := answer*40 + pos
			name := fmt.Sprintf("shared%d", pos)
			rename[fmt.Sprintf("w%d", id)] = name
			b.steps[b.transcriptStepForCoverage(id)].trace.Text = " " + name
		}
	}
	f := newFakeWhisper(t)
	f.edit = func(name string) (string, bool) {
		if renamed, ok := rename[name]; ok {
			return renamed, true
		}
		return name, true
	}
	report := analyseTimeline(t.Context(), recordSynth(t, b), f.client(), defaultTimelineOptions())
	if !strings.HasPrefix(report.verdict, "PASS (sample;") ||
		!strings.Contains(report.verdict, "answer 1:first 5") ||
		!strings.Contains(report.verdict, "answer 8:last 5") {
		t.Fatalf("verdict %q; want the uncovered positions in answers 1 and 8", report.verdict)
	}
	linesHold(t, report, "coverage answer 1 (q1.wav): 30/40 measured; first 5: 0/5; last 5: 0/5")
}
