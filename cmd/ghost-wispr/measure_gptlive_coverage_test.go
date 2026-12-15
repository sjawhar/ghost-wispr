package main

import (
	"fmt"
	"strings"
	"testing"
)

// coverageSample reproduces Sol's position-correlated sample: eight answers,
// each with 40 words and pauses of 1.5 seconds before words 21 and 36. With
// faulty, the boundary words that follow no pause (positions 1-4 and 36-39)
// have their audio 1,800 ms late after their text and slot, outside their
// windows; with repeated, the boundary words (positions 0-4, 20 and 35-39)
// share their text with the same position of every other answer, so none of
// them is measured.
func coverageSample(faulty, repeated bool) (*synthRun, func(string) (string, bool)) {
	b := newSynthRun()
	b.quiet(4000)
	b.offset = 800
	rename := map[string]string{}
	for answer := range 8 {
		b.question(fmt.Sprintf("q%d.wav", answer+1))
		b.quiet(500)
		for pos := range 40 {
			id := b.nextID
			boundary := pos < 5 || pos >= 35 || pos == 20
			late := 0
			if faulty && (pos >= 1 && pos < 5 || pos >= 36) {
				late = 1800
			}
			pause := 100
			if pos == 19 || pos == 34 {
				pause = 1500
			}
			if pos == 39 {
				pause = 0
			}
			b.word(late, pause)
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
	runParallel(t)
	for _, tc := range []struct {
		name             string
		faulty, repeated bool
		words            int
		verdict          string
	}{
		{"unique inside", false, false, 312, "PASS"},
		{"unique outliers", true, false, 312, "FAIL: 64 of the measured words lie outside their windows (list 64)"},
		{"repeated boundary words", false, true, 232, "PASS (sample; uncovered: first 5, last 5, after pause"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, edit := coverageSample(tc.faulty, tc.repeated)
			f := newFakeListen(t)
			f.edit = edit
			r := recordSynth(t, b)
			if resets := r.fragmentResets(); len(resets) > 0 {
				t.Fatalf("unexpected resets: %v", resets)
			}
			report := analyseTimeline(t.Context(), &r.timelineTrace, f.client(), &timelineOptions{})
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
	runParallel(t)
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
	f := newFakeListen(t)
	f.edit = func(name string) (string, bool) {
		if renamed, ok := rename[name]; ok {
			return renamed, true
		}
		return name, true
	}
	report := analyseSynth(t, b, f)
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
	runParallel(t)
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
	f := newFakeListen(t)
	f.edit = func(name string) (string, bool) {
		if renamed, ok := rename[name]; ok {
			return renamed, true
		}
		return name, true
	}
	report := analyseSynth(t, b, f)
	if !strings.HasPrefix(report.verdict, "PASS (sample;") ||
		!strings.Contains(report.verdict, "answer 1:first 5") ||
		!strings.Contains(report.verdict, "answer 8:last 5") {
		t.Fatalf("verdict %q; want the uncovered positions in answers 1 and 8", report.verdict)
	}
	linesHold(t, report, "coverage answer 1 (q1.wav): 30/40 measured; first 5: 0/5; last 5: 0/5")
}

// TestObservedPauseWithoutReturnedWords ports Sol's round-five probe. The
// audio has a qualifying pause, but Deepgram omits every word after it in
// answer 1. Other answers have measured post-pause words. A 0/0 group must
// not be mistaken for an answer that never had a qualifying pause.
func TestObservedPauseWithoutReturnedWords(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name                  string
		pauseFirst, twoPauses bool
		dropFrom, dropTo      int
		wantWords             int
		wantSample            bool
		pauseLine             string
	}{
		{"observed pause and omitted tail", true, false, 35, 40, 307, true, "after pause: 0/0; middle: 25/25; observed pauses: 1"},
		{"no pause and omitted tail", false, false, 35, 40, 307, false, "after pause: 0/0; middle: 25/25; observed pauses: 0"},
		{"one uncovered of two observed pauses", true, true, 15, 35, 292, true, "after pause: 1/1; middle: 10/10; observed pauses: 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newSynthRun()
			b.quiet(4000)
			b.offset = 800
			for answer := range 8 {
				b.question(fmt.Sprintf("q%d.wav", answer+1))
				b.quiet(500)
				for pos := range 40 {
					pause := 100
					if pos == 34 && (answer > 0 || tc.pauseFirst) || answer == 0 && pos == 14 && tc.twoPauses {
						pause = 1500
					}
					if pos == 39 {
						pause = 0
					}
					b.word(0, pause)
				}
				b.quiet(5000)
			}
			f := newFakeListen(t)
			f.edit = func(name string) (string, bool) {
				var id int
				if _, err := fmt.Sscanf(name, "w%d", &id); err != nil {
					t.Fatal(err)
				}
				return name, id < tc.dropFrom || id >= tc.dropTo
			}
			report := analyseSynth(t, b, f)
			if report.words != tc.wantWords {
				t.Fatalf("measured %d words, want %d", report.words, tc.wantWords)
			}
			linesHold(t, report,
				fmt.Sprintf("coverage answer 1 (q1.wav): %d/%d measured; first 5: 4/5; last 5: 5/5; %s", tc.wantWords-273, tc.wantWords-272, tc.pauseLine),
				fmt.Sprintf("coverage speech 1: %d/%d measured; first 5: 4/5; last 5: 5/5; %s", tc.wantWords-273, tc.wantWords-272, tc.pauseLine),
			)
			if tc.wantSample {
				for _, want := range []string{"PASS (sample;", "answer 1:after pause", "speech 1:after pause"} {
					if !strings.Contains(report.verdict, want) {
						t.Errorf("verdict %q does not name %q", report.verdict, want)
					}
				}
			} else if !strings.HasPrefix(report.verdict, "PASS:") {
				t.Errorf("verdict %q, want plain PASS when answer 1 had no qualifying pause", report.verdict)
			}
			t.Logf("verdict: %s\n%s", report.verdict, strings.Join(report.lines, "\n"))
		})
	}
}
