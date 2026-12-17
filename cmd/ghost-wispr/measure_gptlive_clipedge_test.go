package main

import (
	"bytes"
	"slices"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
)

// clipEdgeCase is one re-listen of "together" in a region from 10 s to 15 s whose transcript
// says "lead engine hum together padding" and whose Deepgram words are words (times from the
// region's start), so "hum" is left out beside it: its window, in ms on the stream, the stream's
// zero samples, in ms (none when equal), and where Deepgram, given the wide clip alone, hears the
// word, in ms on the stream.
type clipEdgeCase struct {
	words  []deepgramWord
	window [2]float64
	silent [2]float64
	heard  [2]float64
}

// relisten runs the case through the alignment, the wide clip, the trimming of Deepgram's first
// span and relistenOutside over a stream whose every other sample is 257, and returns the word as
// scored and its clip.
func (tc clipEdgeCase) relisten(t *testing.T) (timelineScored, [2]int64) {
	t.Helper()
	pcm := make([]byte, 2*15*timelineRate)
	for i := range pcm {
		if ms := float64(i/2) / timelinePerMS; ms < tc.silent[0] || ms >= tc.silent[1] {
			pcm[i] = 1
		}
	}
	sound := timelineSoundFrames([]timelineDelta{timelineDeltaOf(0, pcm)})
	said := []gptlive.Word{{Norm: "lead"}, {Norm: "engine"}, {Norm: "hum"}, {Norm: "together"}, {Norm: "padding"}}
	rg := timelineRegion{Region: [2]int64{10 * timelineRate, 15 * timelineRate}, Words: tc.words}
	pairs, _ := timelineUniquePairs([]string{"lead", "engine", "hum", "together", "padding"}, []string{"lead", "engine", "together", "padding"})
	a := newTimelineAlignment(said, pairs, []timelineRegion{rg})
	clip, omitted := a.wideClip(2, 15*timelineRate), a.omittedBeside(3)
	if !a.kept[3] || !slices.Equal(omitted, []string{"hum"}) {
		t.Fatalf("control: together kept %v, left out beside it %q; want kept, and hum", a.kept[3], omitted)
	}
	start, end, ok := timelineTrimmed(10000+tc.words[2].Start*1000, 10000+tc.words[2].End*1000, sound, rg.Region[0], rg.Region[1])
	s := []timelineScored{{
		word:     timelineWord{text: "together", omitted: omitted, wide: clip},
		windowed: true, window: gptlive.Span{Start: int64(tc.window[0] * timelinePerMS), End: int64(tc.window[1] * timelinePerMS)},
		audioStart: start * timelinePerMS, audioEnd: end * timelinePerMS,
	}}
	if !ok || !s[0].outside() {
		t.Fatalf("control: Deepgram's first span, trimmed to %.3f to %.3f ms (%v), is not outside its window %v", start, end, ok, tc.window)
	}
	answer := []deepgramWord{at("together", clip, int64(tc.heard[0]*timelinePerMS), int64(tc.heard[1]*timelinePerMS))}
	if err := relistenOutside(t.Context(), &timelineTrace{dir: t.TempDir(), n: 15 * timelineRate}, insertAnswer(t, answer), s, bytes.NewReader(pcm), sound); err != nil {
		t.Fatal(err)
	}
	return s[0], clip
}

// soldEngine is the region's words with "engine" ending at engineEnd s from the region's start,
// the retained match the wide clip's start stops at, and "together" at 2.105 to 2.300 s.
func soldEngine(engineEnd float64) []deepgramWord {
	return []deepgramWord{{Word: "lead", End: 0.5}, {Word: "engine", Start: 1, End: engineEnd}, {Word: "together", Start: 2.105, End: 2.3}, {Word: "padding", Start: 3, End: 3.5}}
}

// TestAClipEdgeNeverTakesAWordOut fails if a re-listen takes a word out of its FAIL because of
// where its wide clip starts or ends. Sol's probe on PR #294, round 4: the retained match before
// "together" ended 5 ms into a 20 ms frame, so the clip started there; trimming dropped that whole
// frame, sound and all, as it started before the clip, and the word Deepgram heard at the very
// times it first had, 15 ms before its window, read as re-heard inside it (5a79e5e2). Now the part
// of a frame inside the clip keeps its sound at sample precision, and a word re-timed within one
// frame of the clip's start or end stays outside, as the clip cannot show its audio past the
// edge. His control, the clip starting on a frame, FAILs as it did; a word heard well inside its
// window and the clip's edges is unknown.
func TestAClipEdgeNeverTakesAWordOut(t *testing.T) {
	for _, tc := range []struct {
		name    string
		c       clipEdgeCase
		clip    [2]int64
		retimed [2]float64
		unknown bool
	}{
		{"Sol: the clip starts 5 ms into a sounding frame", clipEdgeCase{words: soldEngine(2.105), window: [2]float64{12120, 12400}, heard: [2]float64{12105, 12300}},
			[2]int64{290520, 312000}, [2]float64{290520, 295200}, false},
		{"Sol's control: the clip starts on a frame", clipEdgeCase{words: soldEngine(2.1), window: [2]float64{12120, 12400}, heard: [2]float64{12105, 12300}},
			[2]int64{290400, 312000}, [2]float64{290520, 295200}, false},
		{"a silent frame after the cut one", clipEdgeCase{words: soldEngine(2.105), window: [2]float64{12120, 12400}, silent: [2]float64{12120, 12140}, heard: [2]float64{12105, 12300}},
			[2]int64{290520, 312000}, [2]float64{290520, 295200}, false},
		{"re-heard inside its window, 15 ms after the clip's start", clipEdgeCase{words: soldEngine(2.105), window: [2]float64{12120, 12400}, heard: [2]float64{12120, 12300}},
			[2]int64{290520, 312000}, [2]float64{290880, 295200}, false},
		{"re-heard inside its window, 15 ms before the clip's end", clipEdgeCase{
			words:  []deepgramWord{{Word: "lead", End: 0.5}, {Word: "engine", Start: 1, End: 1.5}, {Word: "together", Start: 2.05, End: 2.43}, {Word: "padding", Start: 2.43, End: 3}},
			window: [2]float64{12000, 12420}, heard: [2]float64{12100, 12415},
		}, [2]int64{276000, 298320}, [2]float64{290400, 297960}, false},
		{"control: re-heard well inside its window and the clip", clipEdgeCase{words: soldEngine(2.105), window: [2]float64{12120, 12400}, heard: [2]float64{12200, 12380}},
			[2]int64{290520, 312000}, [2]float64{292800, 297120}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, clip := tc.c.relisten(t)
			if clip != tc.clip || s.retimed == nil || *s.retimed != tc.retimed {
				t.Errorf("clip %v, re-timed %v; want %v and %v", clip, s.retimed, tc.clip, tc.retimed)
			}
			if got := s.unknown == unknownReheard; got != tc.unknown || got == s.outside() {
				t.Errorf("unknown %v (%q), outside %v; want unknown %v", got, s.unknown, s.outside(), tc.unknown)
			}
		})
	}
}
