package main

import (
	"bytes"
	"encoding/binary"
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
		// Sol's probes on PR #294, round 1: each read UNKNOWN at 84a9e130, a FAIL taken out on no
		// evidence. The word split into words that join to it, or one that begins or ends it, may be
		// the word itself; an empty or punctuation-only word is no word.
		{"Deepgram hears the word split", fakeClip{words: []deepgramWord{{Word: "to", End: 0.2}, {Word: "get", Start: 0.2, End: 0.4}, {Word: "her", Start: 0.4, End: 0.6}}}, fail, "to get her", ""},
		{"Deepgram hears the word's end", fakeClip{words: []deepgramWord{{Word: "her", Start: 0.4, End: 0.6}}}, fail, "her", ""},
		{"Deepgram hears the word's start", fakeClip{words: []deepgramWord{{Word: "toget", End: 0.4}}}, fail, "toget", ""},
		// Sol's probe on PR #294, round 2: a clip cut to the word's first letters, at 0ccbb835
		// UNKNOWN with "hum" left out beside it.
		{"Deepgram hears the word's first letters", fakeClip{words: []deepgramWord{{Word: "to", End: 0.2}}}, fail, "to", ""},
		{"Deepgram hears an empty word", fakeClip{words: []deepgramWord{{Word: "", End: 0.3}}}, fail, "", ""},
		{"Deepgram hears only punctuation", fakeClip{words: []deepgramWord{{Word: "...", End: 0.3}}}, fail, "...", ""},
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

// TestAKeptRelistenIsOnlyForItsOwnAudio fails if a re-listen deepgram-relisten.json keeps is used
// for other audio at the same bounds. Sol's probe on PR #294, round 1: with one sample of the
// clip changed and its bounds the same, 84a9e130 used the kept "cum", asked Deepgram nothing and
// left the word unknown; asked again, Deepgram hears the word, and it FAILs.
func TestAKeptRelistenIsOnlyForItsOwnAudio(t *testing.T) {
	var want relistenExpect
	readFixture(t, filepath.Join(relistenFixture(), "expect.json"), &want)
	dir, deepgram := keptFixture(t, relistenFixture())
	deepgram.clip = &fakeClip{words: []deepgramWord{{Word: "cum", End: 0.32}}}
	var stdout, stderr strings.Builder
	scoreTimeline(t.Context(), &timelineOptions{score: dir}, deepgram.client(), &stdout, &stderr)
	if line := relistenLineOf(t, dir, want.Text); line.Outcome != "unknown" {
		t.Fatalf("control: the first -score leaves %q %s, want unknown", want.Text, line.Outcome)
	}
	// One sample in the clip's middle negated, in the kept stream and in the fake's region alike:
	// its loudness, frames and bounds stay as they were.
	at := int64(math.Ceil((want.Audio[0] + want.Audio[1]) / 2))
	data, err := os.ReadFile(filepath.Join(dir, "primary.pcm"))
	if err != nil {
		t.Fatal(err)
	}
	pcm := make([]int16, len(data)/2)
	for i := range pcm {
		pcm[i] = int16(binary.LittleEndian.Uint16(data[2*i:]))
	}
	for pcm[at] == 0 {
		at++
	}
	pcm[at] = -pcm[at]
	if err := os.WriteFile(filepath.Join(dir, "primary.pcm"), int16Bytes(pcm), 0o600); err != nil {
		t.Fatal(err)
	}
	var regions []timelineRegion
	readFixture(t, filepath.Join(relistenFixture(), timelineRegionsFile), &regions)
	for k, rg := range regions {
		if rg.Region[0] <= at && at < rg.Region[1] {
			deepgram.stored[k].pcm[at-rg.Region[0]] = pcm[at]
		}
	}
	deepgram.clip = &fakeClip{words: []deepgramWord{{Word: "together", End: 0.5}}}
	stdout.Reset()
	scoreTimeline(t.Context(), &timelineOptions{score: dir}, deepgram.client(), &stdout, &stderr)
	line := relistenLineOf(t, dir, want.Text)
	if got := lastLine(stdout.String()); deepgram.clip.asked != 1 || !strings.HasPrefix(got, "FAIL") || line.Relisten == nil || strings.Join(line.Relisten.Heard, " ") != "together" {
		t.Fatalf("with other audio at the clip's bounds: %d clips asked, re-listen %+v, %q; want it asked again, the word heard, and FAIL", deepgram.clip.asked, line.Relisten, got)
	}
}

// TestARelistenIsAnotherWordOnlyWhenNoHeardWordsCouldBeTheTarget fails if otherWord takes a clip
// for another word's when a run of its heard words, normalised, could be the target: the same,
// joined into it or holding it, any part of its start or end, the same sound, the same number,
// or a contraction said in full; or when it heard no word that normalises to anything; and if it
// does not when it heard only other words. Sol's ten rows on PR #294, round 2 (homophones,
// contractions said in full, a number past twenty, a clip cut to the word's first letters) each
// read as another word at 0ccbb835.
func TestARelistenIsAnotherWordOnlyWhenNoHeardWordsCouldBeTheTarget(t *testing.T) {
	for _, tc := range []struct {
		target string
		heard  []string
		other  bool
	}{
		{"together", []string{"cum"}, true},
		{"together", []string{"engine", "hum"}, true},
		{"together", []string{"to", "get", "her"}, false},
		{"together", []string{"Together!"}, false},
		{"together", []string{"her"}, false},
		{"together", []string{"toget"}, false},
		{"lowfrequency", []string{"low", "frequency"}, false},
		{"can't", []string{"cant"}, false},
		{"weekend", []string{"week"}, false},
		{"together", []string{""}, false},
		{"together", []string{"...", "—"}, false},
		{"together", []string{}, false},
		// Sol's rows on PR #294, round 2.
		{"two", []string{"too"}, false},
		{"four", []string{"for"}, false},
		{"right", []string{"write"}, false},
		{"won't", []string{"will", "not"}, false},
		{"i'm", []string{"I", "am"}, false},
		{"we've", []string{"we", "have"}, false},
		{"twentyone", []string{"21"}, false},
		{"together", []string{"to"}, false},
		{"inside", []string{"in"}, false},
		{"xray", []string{"x"}, false},
		// More of the same kinds.
		{"one", []string{"won"}, false},
		{"twohundredandfive", []string{"205"}, false},
		{"they're", []string{"they", "are"}, false},
		{"together", []string{"cum", "hum"}, true},
	} {
		rl := timelineRelisten{Heard: tc.heard}
		if got := rl.otherWord(tc.target); got != tc.other {
			t.Errorf("otherWord(%q) with %q heard = %v, want %v", tc.target, tc.heard, got, tc.other)
		}
	}
	if rl := (timelineRelisten{Heard: []string{"cum"}, Error: "deepgram: HTTP 500"}); rl.otherWord("together") {
		t.Error("a re-listen with an error is evidence of another word")
	}
}
