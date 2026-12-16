package main

import (
	"bytes"
	"slices"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
)

// TestARelistenTakesAWordOutOnlyWithAWordLeftOutBesideIt fails if relistenOutside makes a word
// outside its window unknown on its re-listen alone: it needs both a transcript word right beside
// it that Deepgram's transcript left out (timelineWord.omitted) and a re-listen that heard words
// none of which could be the word. Sol's ten rows on PR #294, round 2, stay outside even with a
// word left out beside them; a re-listen that hears an unrelated word stays outside with none
// left out; "cum" with "hum" left out, as in the D23d run, is unknown.
func TestARelistenTakesAWordOutOnlyWithAWordLeftOutBesideIt(t *testing.T) {
	for _, tc := range []struct {
		target  string
		heard   []string
		omitted []string
		unknown bool
	}{
		{"two", []string{"too"}, []string{"hum"}, false},
		{"four", []string{"for"}, []string{"hum"}, false},
		{"right", []string{"write"}, []string{"hum"}, false},
		{"won't", []string{"will", "not"}, []string{"hum"}, false},
		{"i'm", []string{"I", "am"}, []string{"hum"}, false},
		{"we've", []string{"we", "have"}, []string{"hum"}, false},
		{"twentyone", []string{"21"}, []string{"hum"}, false},
		{"together", []string{"to"}, []string{"hum"}, false},
		{"inside", []string{"in"}, []string{"hum"}, false},
		{"xray", []string{"x"}, []string{"hum"}, false},
		{"together", []string{"cum"}, nil, false},
		{"together", []string{"cum"}, []string{"hum"}, true},
	} {
		var words []deepgramWord
		for k, h := range tc.heard {
			words = append(words, deepgramWord{Word: h, Start: float64(k) * 0.1, End: float64(k+1) * 0.1})
		}
		tr := &timelineTrace{dir: t.TempDir(), n: 24000}
		scored := []timelineScored{{
			word:     timelineWord{text: tc.target, omitted: tc.omitted},
			windowed: true, window: gptlive.Span{Start: 4800, End: 9600},
			audioStart: 2400, audioEnd: 7200,
		}}
		if err := relistenOutside(t.Context(), tr, insertAnswer(t, words), scored, bytes.NewReader(make([]byte, 2*24000))); err != nil {
			t.Fatal(err)
		}
		s := &scored[0]
		if got := s.unknown == unknownOtherWord; got != tc.unknown || got == s.outside() || s.relisten == nil {
			t.Errorf("%q, heard %q, %q left out beside it: unknown %v, outside %v, re-listen %+v; want unknown %v", tc.target, tc.heard, tc.omitted, got, s.outside(), s.relisten, tc.unknown)
		}
	}
}

// TestTheAlignmentNamesAWordDeepgramLeftOutBesideAWord fails if timelineOmittedBeside does not
// name the transcript word right before or after a matched word that Deepgram's transcript left
// out, as "hum" before "together" in the D23d run ("engine hum. Together" heard as "engine
// together"), or names one where Deepgram's neighbour is the transcript's own, or neither.
func TestTheAlignmentNamesAWordDeepgramLeftOutBesideAWord(t *testing.T) {
	said := func(words ...string) []gptlive.Word {
		out := make([]gptlive.Word, len(words))
		for i, w := range words {
			out[i] = gptlive.Word{Norm: w}
		}
		return out
	}
	heard := func(words ...string) []deepgramWord {
		out := make([]deepgramWord, len(words))
		for i, w := range words {
			out[i] = deepgramWord{Word: w}
		}
		return out
	}
	for _, tc := range []struct {
		name  string
		said  []gptlive.Word
		m     int
		heard []deepgramWord
		i     int
		want  []string
	}{
		{"D23d: hum left out before", said("like", "engine", "hum", "together", "with"), 3, heard("like", "engine", "Together", "with"), 2, []string{"hum"}},
		{"a word left out after", said("engine", "together", "with", "padding"), 1, heard("engine", "together", "padding"), 1, []string{"with"}},
		{"nothing left out", said("engine", "hum", "together", "with"), 2, heard("engine", "hum", "together", "with"), 2, nil},
		{"neighbours that are neither", said("a", "b", "together", "c", "d"), 2, heard("x", "together", "y"), 1, nil},
		{"at a region's edge", said("hum", "together"), 1, heard("together"), 0, nil},
	} {
		if got := timelineOmittedBeside(tc.said, tc.m, tc.heard, tc.i); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}
