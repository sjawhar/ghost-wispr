package main

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// relistenFixture is the D23d run's excerpt for "together" (release 4c635c2a, 2026-12-16,
// run-d23d-20261216-0549/keep, word 1254 of 058-explain.wav): from its question's start to the
// next question's, each 20 ms frame's peak (loud.json, no audio), its fragments, Deepgram region
// and question, moved back by the question's start. Deepgram heard "engine together" for GPT-Live's
// "engine hum. Together", and gave "together" hum's audio and the pause after it: 105 ms before
// its window. expect.json holds the word's window and the audio the instrument took for it.
func relistenFixture() string {
	return filepath.Join("testdata", "timeline-d23d-relisten", "together")
}

// relistenExpect is the relisten fixture's expect.json, in samples.
type relistenExpect struct {
	Text   string     `json:"text"`
	Window [2]int64   `json:"window"`
	Audio  [2]float64 `json:"audio"`
}

// relistenLine is what these tests read of a windows.jsonl line: its own fields, so that the
// tests build against main's instrument too.
type relistenLine struct {
	Text          string  `json:"text"`
	WindowStart   *int64  `json:"window_start"`
	WindowEnd     *int64  `json:"window_end"`
	AudioStart    float64 `json:"audio_start"`
	AudioEnd      float64 `json:"audio_end"`
	Covered       *bool   `json:"covered"`
	Outcome       string  `json:"outcome"`
	UnknownReason string  `json:"unknown_reason"`
	Relisten      *struct {
		Clip  [2]int64 `json:"clip"`
		Heard []string `json:"heard"`
		Error string   `json:"error"`
	} `json:"relisten"`
}

func relistenLineOf(t *testing.T, dir, text string) relistenLine {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, timelineWindowsFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var line relistenLine
		if err := json.Unmarshal(raw, &line); err != nil {
			t.Fatal(err)
		}
		if line.Text == text {
			return line
		}
	}
	t.Fatalf("windows.jsonl holds no %q", text)
	return relistenLine{}
}

// TestASpanThatHoldsAnotherWordIsUnknown fails if a measured word whose audio lies outside its
// window is not given to Deepgram again, alone, as the clip the instrument took for it, with the
// clip and the words heard in windows.jsonl and the report; or if the word is not unknown,
// "Deepgram's span holds another word: cum", with no coverage, when Deepgram hears a word in the
// clip and not this one, as it heard "cum" in the D23d run's span of "together" (the run read
// FAIL on it); or if the word does not stay outside, and the excerpt FAIL, when the clip holds
// the word, holds nothing, or Deepgram refuses it: none of those is evidence that the span is
// another word's. A kept re-listen is read again, not asked again.
func TestASpanThatHoldsAnotherWordIsUnknown(t *testing.T) {
	var want relistenExpect
	readFixture(t, filepath.Join(relistenFixture(), "expect.json"), &want)
	clip := [2]int64{int64(math.Floor(want.Audio[0])), int64(math.Ceil(want.Audio[1]))}
	const fail = "FAIL: 1 of the measured words lie outside their windows (explain 1)"
	for _, tc := range []struct {
		name          string
		clip          fakeClip
		verdict       string
		heard, reason string
	}{
		{"Deepgram hears another word", fakeClip{words: []deepgramWord{{Word: "cum", Start: 0, End: 0.32}}}, "UNKNOWN", "cum", "Deepgram's span holds another word: cum"},
		{"control: Deepgram hears the word", fakeClip{words: []deepgramWord{{Word: "hum", Start: 0, End: 0.32}, {Word: "Together", Start: 0.4, End: 0.8}}}, fail, "hum Together", ""},
		{"control: Deepgram hears nothing", fakeClip{words: []deepgramWord{}}, fail, "", ""},
		{"control: Deepgram refuses", fakeClip{status: 500}, fail, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, deepgram := keptFixture(t, relistenFixture())
			deepgram.clip = &tc.clip
			var stdout, stderr strings.Builder
			scoreTimeline(t.Context(), &timelineOptions{score: dir}, deepgram.client(), &stdout, &stderr)
			report := stdout.String()
			if got := lastLine(report); !strings.HasPrefix(got, tc.verdict) {
				t.Fatalf("the excerpt reads %q, want %q\n%s", got, tc.verdict, report)
			}
			line := relistenLineOf(t, dir, want.Text)
			if line.WindowStart == nil || line.WindowEnd == nil || *line.WindowStart != want.Window[0] || *line.WindowEnd != want.Window[1] ||
				math.Abs(line.AudioStart-want.Audio[0]) > 1e-6 || math.Abs(line.AudioEnd-want.Audio[1]) > 1e-6 {
				t.Fatalf("%q: window %v to %v, audio %.3f to %.3f; want the run's, %v and %v", want.Text, line.WindowStart, line.WindowEnd, line.AudioStart, line.AudioEnd, want.Window, want.Audio)
			}
			if deepgram.clip.asked != 1 || line.Relisten == nil || line.Relisten.Clip != clip || strings.Join(line.Relisten.Heard, " ") != tc.heard || (tc.clip.status != 0) != (line.Relisten.Error != "") {
				t.Fatalf("%d clips asked; re-listen %+v, want clip %v heard %q, an error only when refused", deepgram.clip.asked, line.Relisten, clip, tc.heard)
			}
			if !strings.Contains(report, `re-listen: "together" (word `) {
				t.Errorf("the report names no re-listen:\n%s", report)
			}
			if tc.reason == "" {
				if line.Outcome != "confirmed" || line.Covered == nil || *line.Covered {
					t.Fatalf("%q: outcome %q, covered %v; want it outside its window", want.Text, line.Outcome, line.Covered)
				}
				return
			}
			if line.Outcome != "unknown" || line.UnknownReason != tc.reason || line.Covered != nil {
				t.Fatalf("%q: outcome %q (%q), covered %v; want unknown (%q) with no coverage", want.Text, line.Outcome, line.UnknownReason, line.Covered, tc.reason)
			}
			// -score again reads the kept re-listen: a Deepgram that would refuse is not asked.
			deepgram.clip = &fakeClip{status: 500}
			stdout.Reset()
			scoreTimeline(t.Context(), &timelineOptions{score: dir}, deepgram.client(), &stdout, &stderr)
			if got := lastLine(stdout.String()); deepgram.clip.asked != 0 || !strings.HasPrefix(got, tc.verdict) {
				t.Fatalf("again: %d clips asked, %q; want none asked and %q", deepgram.clip.asked, got, tc.verdict)
			}
		})
	}
}
