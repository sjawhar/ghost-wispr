package main

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
)

// alignmentOf is the alignment of said, normalised transcript words, with heard, Deepgram's words
// in one region from sample 0, each 0.5 s long one after another, as analyseSession builds it.
func alignmentOf(said, heard []string) *timelineAlignment {
	words := make([]gptlive.Word, len(said))
	for i, w := range said {
		words[i] = gptlive.Word{Norm: w}
	}
	rg := timelineRegion{Region: [2]int64{0, int64(len(heard)) * timelineRate}}
	norms := make([]string, len(heard))
	for i, w := range heard {
		rg.Words = append(rg.Words, deepgramWord{Word: w, Start: float64(i) * 0.5, End: float64(i)*0.5 + 0.5})
		norms[i] = gptlive.NormWord(w)
	}
	pairs, _ := timelineUniquePairs(said, norms)
	return newTimelineAlignment(words, pairs, []timelineRegion{rg})
}

// TestTheAlignmentNamesOnlyAWordDeepgramLeftOut fails if omittedBeside names a transcript word
// beside a matched word as left out when a retained pair holds it, or when Deepgram heard it
// anywhere (dropped from the matching as crossing another pair, or as repeated), or does not name
// one Deepgram heard nowhere, as "hum" before "together" in the D23d run. A reviewer's two probes on PR
// #294, round 3: raw two-away equality declared "hum" left out in both of its alignments.
func TestTheAlignmentNamesOnlyAWordDeepgramLeftOut(t *testing.T) {
	for _, tc := range []struct {
		name        string
		said, heard string
		target      int
		want        []string
	}{
		{"D23d: hum left out before", "like engine hum together with padding", "like engine together with padding", 3, []string{"hum"}},
		{"a word left out after", "lead engine together with padding", "lead engine together padding", 2, []string{"with"}},
		{"nothing left out", "lead engine hum together with padding", "lead engine hum together with padding", 3, nil},
		{"a reviewer's case: hum retained, an engine inserted", "lead engine hum together with padding", "lead engine hum engine together with padding", 3, nil},
		{"a reviewer's case: hum dropped as crossing", "lead engine hum together with padding", "lead hum engine together with padding", 3, nil},
		{"a repeated word heard elsewhere", "hum the hum together with padding", "hum the together with padding", 3, nil},
	} {
		a := alignmentOf(strings.Fields(tc.said), strings.Fields(tc.heard))
		if !a.kept[tc.target] {
			t.Fatalf("%s: control: the target %q is not retained", tc.name, a.said[tc.target].Norm)
		}
		if got := a.omittedBeside(tc.target); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestTheWideClipReachesToTheRetainedMatchesBeside fails if wideClip does not widen Deepgram's span
// for a word by 1.5 s on each side, short of the retained matches beside it, within the stream.
func TestTheWideClipReachesToTheRetainedMatchesBeside(t *testing.T) {
	// Each heard word is 0.5 s: "padding" (5) spans 2.5 to 3.0 s, "engine" (1) 0.5 to 1.0 s,
	// "together" (2) 1.0 to 1.5 s; "the" (3, 4) is repeated, so not retained.
	a := alignmentOf(strings.Fields("lead engine together the the padding"), strings.Fields("lead engine together the the padding"))
	if got, want := a.wideClip(2, 10*timelineRate), [2]int64{timelineRate, 5 * timelineRate / 2}; got != want {
		t.Errorf("together: %v, want %v, from engine's end to padding's start", got, want)
	}
	if got, want := a.wideClip(5, 10*timelineRate), [2]int64{3 * timelineRate / 2, 9 * timelineRate / 2}; got != want {
		t.Errorf("padding: %v, want %v, from together's end to 1.5 s past its own end", got, want)
	}
	if got, want := a.wideClip(0, 2*timelineRate/3), [2]int64{0, timelineRate / 2}; got != want {
		t.Errorf("lead in a stream of 2/3 s: %v, want %v, within the stream and short of engine", got, want)
	}
}

// TestARelistenTakesAWordOutOnlyWhenItHearsTheWordOnceInsideItsWindow fails if relistenOutside
// makes a word outside its window unknown other than when a word beside it was left out and the
// wide clip holds the word itself, by normalised text alone, exactly once, re-timed inside its
// window. A reviewer's rows on PR #294, round 3 (homophones, a clipped word in another spelling, an
// ordinal, a year) each hear the word in another form: they stay outside.
func TestARelistenTakesAWordOutOnlyWhenItHearsTheWordOnceInsideItsWindow(t *testing.T) {
	// The window is 0.2 to 0.4 s; the word's audio 0.1 to 0.3 s, outside; the wide clip 0 to 1 s,
	// of a 2 s stream with no zero sample.
	window := gptlive.Span{Start: timelineRate / 5, End: 2 * timelineRate / 5}
	inside := []deepgramWord{{Word: "hum", Start: 0.1, End: 0.15}, {Word: "together", Start: 0.22, End: 0.38}}
	pcm := bytes.Repeat([]byte{1}, 4*timelineRate)
	sound := timelineSoundFrames([]timelineDelta{timelineDeltaOf(0, pcm)})
	for _, tc := range []struct {
		name    string
		target  string
		heard   []deepgramWord
		omitted []string
		unknown bool
	}{
		{"heard once, inside its window", "together", inside, []string{"hum"}, true},
		{"heard once, with punctuation and case", "together", []deepgramWord{{Word: "Together!", Start: 0.22, End: 0.38}}, []string{"hum"}, true},
		{"no word beside it left out", "together", inside, nil, false},
		{"heard once, outside its window", "together", []deepgramWord{{Word: "together", Start: 0.1, End: 0.3}}, []string{"hum"}, false},
		{"heard twice", "together", append(slices.Clone(inside), deepgramWord{Word: "together", Start: 0.5, End: 0.6}), []string{"hum"}, false},
		{"not heard", "together", []deepgramWord{{Word: "cum", Start: 0.1, End: 0.3}}, []string{"hum"}, false},
		{"heard nothing", "together", []deepgramWord{}, []string{"hum"}, false},
		{"a reviewer's case: eye / I", "eye", []deepgramWord{{Word: "I", Start: 0.22, End: 0.38}}, []string{"hum"}, false},
		{"a reviewer's case: weigh / way", "weigh", []deepgramWord{{Word: "way", Start: 0.22, End: 0.38}}, []string{"hum"}, false},
		{"a reviewer's case: genes / jeans", "genes", []deepgramWord{{Word: "jeans", Start: 0.22, End: 0.38}}, []string{"hum"}, false},
		{"a reviewer's case: wood / would", "wood", []deepgramWord{{Word: "would", Start: 0.22, End: 0.38}}, []string{"hum"}, false},
		{"a reviewer's case: muscle / mussel", "muscle", []deepgramWord{{Word: "mussel", Start: 0.22, End: 0.38}}, []string{"hum"}, false},
		{"a reviewer's case: chord / cord", "chord", []deepgramWord{{Word: "cord", Start: 0.22, End: 0.38}}, []string{"hum"}, false},
		{"a reviewer's case: x-ray / ex", "xray", []deepgramWord{{Word: "ex", Start: 0.22, End: 0.38}}, []string{"hum"}, false},
		{"a reviewer's case: inside / inn", "inside", []deepgramWord{{Word: "inn", Start: 0.22, End: 0.38}}, []string{"hum"}, false},
		{"a reviewer's case: first / 1st", "first", []deepgramWord{{Word: "1st", Start: 0.22, End: 0.38}}, []string{"hum"}, false},
		{"a reviewer's case: twenty-first / 21st", "twentyfirst", []deepgramWord{{Word: "21st", Start: 0.22, End: 0.38}}, []string{"hum"}, false},
		{"a reviewer's case: 2024 / twenty twenty four", "2024", []deepgramWord{{Word: "twenty", Start: 0.22, End: 0.28}, {Word: "twenty", Start: 0.28, End: 0.33}, {Word: "four", Start: 0.33, End: 0.38}}, []string{"hum"}, false},
	} {
		tr := &timelineTrace{dir: t.TempDir(), n: 2 * timelineRate}
		scored := []timelineScored{{
			word:     timelineWord{text: tc.target, omitted: tc.omitted, wide: [2]int64{0, timelineRate}},
			windowed: true, window: window,
			audioStart: timelineRate / 10, audioEnd: 3 * timelineRate / 10,
		}}
		if err := relistenOutside(t.Context(), tr, insertAnswer(t, tc.heard), scored, bytes.NewReader(pcm), sound); err != nil {
			t.Fatal(err)
		}
		s := &scored[0]
		if got := s.unknown == unknownReheard; got != tc.unknown || got == s.outside() || (s.relisten == nil) != (tc.omitted == nil) {
			t.Errorf("%s: unknown %v, outside %v, re-listen %+v, re-timed %v; want unknown %v", tc.name, got, s.outside(), s.relisten, s.retimed, tc.unknown)
		}
	}
	// A refused re-listen is no evidence either.
	tr := &timelineTrace{dir: t.TempDir(), n: 2 * timelineRate}
	scored := []timelineScored{{word: timelineWord{text: "together", omitted: []string{"hum"}, wide: [2]int64{0, timelineRate}}, windowed: true, window: window, audioStart: timelineRate / 10, audioEnd: 3 * timelineRate / 10}}
	refusing := newFakeListen(t)
	refusing.refuse = 500
	if err := relistenOutside(t.Context(), tr, refusing.client(), scored, bytes.NewReader(pcm), sound); err != nil {
		t.Fatal(err)
	}
	if s := &scored[0]; !s.outside() || s.relisten == nil || s.relisten.Error == "" {
		t.Errorf("a refused re-listen: outside %v, re-listen %+v; want it outside, the error kept", s.outside(), s.relisten)
	}
}
