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

// retainedEngineWords is the region's words with "engine" ending at engineEnd s from the region's start,
// the retained match the wide clip's start stops at, and "together" at 2.105 to 2.300 s.
func retainedEngineWords(engineEnd float64) []deepgramWord {
	return []deepgramWord{{Word: "lead", End: 0.5}, {Word: "engine", Start: 1, End: engineEnd}, {Word: "together", Start: 2.105, End: 2.3}, {Word: "padding", Start: 3, End: 3.5}}
}

// TestAClipEdgeNeverTakesAWordOut fails if a re-listen takes a word out of its FAIL because of
// where its wide clip starts or ends. A reviewer's probe on PR #294, round 4: the retained match before
// "together" ended 5 ms into a 20 ms frame, so the clip started there; trimming dropped that whole
// frame, sound and all, as it started before the clip, and the word Deepgram heard at the very
// times it first had, 15 ms before its window, read as re-heard inside it (5a79e5e2). Now the part
// of a frame inside the clip keeps its sound at sample precision, and a word re-timed within one
// frame of the clip's start or end stays outside, as the clip cannot show its audio past the
// edge. Its control, the clip starting on a frame, FAILs as it did; a word heard well inside its
// window and the clip's edges is unknown.
func TestAClipEdgeNeverTakesAWordOut(t *testing.T) {
	for _, tc := range []struct {
		name    string
		c       clipEdgeCase
		clip    [2]int64
		retimed [2]int64
		unknown bool
	}{
		{"a reviewer's case: the clip starts 5 ms into a sounding frame", clipEdgeCase{words: retainedEngineWords(2.105), window: [2]float64{12120, 12400}, heard: [2]float64{12105, 12300}},
			[2]int64{290520, 312000}, [2]int64{290520, 295200}, false},
		{"a reviewer's control: the clip starts on a frame", clipEdgeCase{words: retainedEngineWords(2.1), window: [2]float64{12120, 12400}, heard: [2]float64{12105, 12300}},
			[2]int64{290400, 312000}, [2]int64{290520, 295200}, false},
		{"a silent frame after the cut one", clipEdgeCase{words: retainedEngineWords(2.105), window: [2]float64{12120, 12400}, silent: [2]float64{12120, 12140}, heard: [2]float64{12105, 12300}},
			[2]int64{290520, 312000}, [2]int64{290520, 295200}, false},
		{"re-heard inside its window, 15 ms after the clip's start", clipEdgeCase{words: retainedEngineWords(2.105), window: [2]float64{12120, 12400}, heard: [2]float64{12120, 12300}},
			[2]int64{290520, 312000}, [2]int64{290880, 295200}, false},
		{"re-heard inside its window, 15 ms before the clip's end", clipEdgeCase{
			words:  []deepgramWord{{Word: "lead", End: 0.5}, {Word: "engine", Start: 1, End: 1.5}, {Word: "together", Start: 2.05, End: 2.43}, {Word: "padding", Start: 2.43, End: 3}},
			window: [2]float64{12000, 12420}, heard: [2]float64{12100, 12415},
		}, [2]int64{276000, 298320}, [2]int64{290400, 297960}, false},
		// 0.275 s from the clip's start is 6600.000000000001 samples as a float, rounded up to 6601.
		{"control: re-heard well inside its window and the clip", clipEdgeCase{words: retainedEngineWords(2.105), window: [2]float64{12120, 12400}, heard: [2]float64{12200, 12380}},
			[2]int64{290520, 312000}, [2]int64{292800, 297121}, true},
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

// TestAWordOneFrameFromTheClipsEdgeStaysOutside fails if a word re-heard exactly one frame (480
// samples) from its clip's start or end, inside its window, is anything but outside, or one
// sample farther is anything but unknown: the edge is part of nearEdge's guard. Deepgram's times
// between two samples round toward the clip's edge (480.6 samples from it is 480). A reviewer's probe on
// PR #294, round 5: the clip [385, 3265), not on a frame; Deepgram's 0.02 s from its start,
// re-timed through ms, came to 480.00000000000011 samples, past the guard, and the word read as
// re-heard inside its window (5d39c4b7). Re-timing is in whole samples now (relistenSample).
func TestAWordOneFrameFromTheClipsEdgeStaysOutside(t *testing.T) {
	clip := [2]int64{385, 3265}
	pcm := bytes.Repeat([]byte{1}, 2*4000)
	sound := timelineSoundFrames([]timelineDelta{timelineDeltaOf(0, pcm)})
	for _, tc := range []struct {
		name       string
		start, end float64 // Deepgram's, in s from the clip's start
		unknown    bool
	}{
		{"control: 479 samples from the clip's start", 479.0 / timelineRate, 0.08, false},
		{"a reviewer's case: 480 samples from the clip's start (0.02 s)", 0.02, 0.08, false},
		{"480.6 samples from the clip's start, rounded toward it", 480.6 / timelineRate, 0.08, false},
		{"control: 481 samples from the clip's start", 481.0 / timelineRate, 0.08, true},
		{"480 samples from the clip's end", 0.03, float64(clip[1]-clip[0]-480) / timelineRate, false},
		{"480.6 samples from the clip's end, rounded toward it", 0.03, (float64(clip[1]-clip[0]) - 480.6) / timelineRate, false},
		{"control: 481 samples from the clip's end", 0.03, float64(clip[1]-clip[0]-481) / timelineRate, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := []timelineScored{{
				word:     timelineWord{text: "together", omitted: []string{"hum"}, wide: clip},
				windowed: true, window: gptlive.Span{Start: 785, End: 2865},
				audioStart: 585, audioEnd: 2305,
			}}
			if !s[0].outside() {
				t.Fatal("control: the word is not outside its window")
			}
			answer := []deepgramWord{{Word: "together", Start: tc.start, End: tc.end}}
			if err := relistenOutside(t.Context(), &timelineTrace{dir: t.TempDir(), n: 4000}, insertAnswer(t, answer), s, bytes.NewReader(pcm), sound); err != nil {
				t.Fatal(err)
			}
			if s[0].retimed == nil || s[0].window.Start > s[0].retimed[0] || s[0].retimed[1] > s[0].window.End {
				t.Fatalf("control: re-timed %v, not inside its window [785, 2865]", s[0].retimed)
			}
			if got := s[0].unknown == unknownReheard; got != tc.unknown || got == s[0].outside() {
				t.Errorf("re-timed %v in clip %v: unknown %v, outside %v; want unknown %v", *s[0].retimed, clip, got, s[0].outside(), tc.unknown)
			}
		})
	}
	// A reviewer's sweep: 0.02 s from the start of a clip starting at each of samples 1 to 479 is one
	// frame from its edge at every start (round 5 took 32 of them out in Python).
	for from := int64(1); from < timelineFrame; from++ {
		rl := timelineRelisten{Clip: [2]int64{from, from + 2880}, Words: []deepgramWord{{Word: "together", Start: 0.02, End: 0.08}}}
		if span, ok := rl.retimed("together", sound, pcm[2*rl.Clip[0]:2*rl.Clip[1]]); !ok || span[0]-from != relistenEdge || !rl.nearEdge(span) {
			t.Errorf("clip from %d: re-timed %v (%v), %d samples from its start; want %d, near its edge", from, span, ok, span[0]-from, relistenEdge)
		}
	}
}
