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

// relistenLine is what these tests read of a windows.jsonl line.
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
		Clip  [2]int64       `json:"clip"`
		Words []deepgramWord `json:"words"`
		Error string         `json:"error"`
	} `json:"relisten"`
	OmittedBeside []string    `json:"omitted_beside"`
	Retimed       *[2]float64 `json:"retimed"`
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

// relistenRun is one -score of the relisten fixture: its kept directory, the report, the word's
// windows.jsonl line, the wide clip's bounds, and the fake Deepgram.
type relistenRun struct {
	dir, report string
	line        relistenLine
	clip        [2]int64
	deepgram    *fakeListen
}

// relistenScore is -score of the relisten fixture with the fake Deepgram answering the wide clip
// with answer, given its bounds (read from a first -score, whose kept re-listen is then removed).
func relistenScore(t *testing.T, answer func(clip [2]int64) fakeClip) relistenRun {
	t.Helper()
	dir, deepgram := keptFixture(t, relistenFixture())
	deepgram.clip = &fakeClip{words: []deepgramWord{}}
	var stdout, stderr strings.Builder
	scoreTimeline(t.Context(), &timelineOptions{score: dir}, deepgram.client(), &stdout, &stderr)
	first := relistenLineOf(t, dir, "together")
	if first.Relisten == nil {
		t.Fatalf("control: the first -score re-listened to nothing:\n%s", stdout.String())
	}
	clip := first.Relisten.Clip
	if err := os.Remove(filepath.Join(dir, timelineRelistenFile)); err != nil {
		t.Fatal(err)
	}
	a := answer(clip)
	deepgram.clip = &a
	stdout.Reset()
	scoreTimeline(t.Context(), &timelineOptions{score: dir}, deepgram.client(), &stdout, &stderr)
	return relistenRun{dir: dir, report: stdout.String(), line: relistenLineOf(t, dir, "together"), clip: clip, deepgram: deepgram}
}

// at is word w at [from, to) on the excerpt's stream, in samples, timed in clip.
func at(w string, clip [2]int64, from, to int64) deepgramWord {
	return deepgramWord{Word: w, Start: float64(from-clip[0]) / timelineRate, End: float64(to-clip[0]) / timelineRate}
}

// TestAWordReheardOnceInsideItsWindowIsUnknown fails if "together", outside its window in the
// D23d excerpt beside "hum", which Deepgram left out, is not given to Deepgram again as a wide clip
// (its span widened by 1.5 s on each side, short of the retained matches beside it), with the
// clip, its words, the word left out and the word re-timed in windows.jsonl and the report; or if
// it is not unknown ("re-heard inside its window"), with no coverage, when the clip holds
// "together" once inside its window, where the run's own audio has it (from 1,265.50 s, short of
// "with" at 1,265.855 s, where the clip ends); or if it does not stay outside, and the excerpt
// FAIL, when the clip holds it re-timed outside its window, inside it but within a frame of the
// clip's end, twice, not at all (as "cum", or only "to"), nothing, or Deepgram refuses it.
func TestAWordReheardOnceInsideItsWindowIsUnknown(t *testing.T) {
	runParallel(t)
	var want relistenExpect
	readFixture(t, filepath.Join(relistenFixture(), "expect.json"), &want)
	// "together" at 1,265.50 to 1,265.80 s of the run, on the excerpt's stream (from 29,886,720).
	own := [2]int64{30372000 - 29886720, 30379200 - 29886720}
	const fail = "FAIL: 1 of the measured words lie outside their windows (explain 1)"
	for _, tc := range []struct {
		name    string
		answer  func(clip [2]int64) fakeClip
		verdict string
		unknown bool
	}{
		{"Deepgram hears the word once, inside its window", func(c [2]int64) fakeClip {
			return fakeClip{words: []deepgramWord{at("cum", c, c[0], c[0]+7200), at("together", c, own[0], own[1]), at("with", c, own[1], own[1]+4800)}}
		}, "UNKNOWN", true},
		{"control: the word re-timed inside its window, within a frame of the clip's end", func(c [2]int64) fakeClip {
			return fakeClip{words: []deepgramWord{at("together", c, own[0], c[1]-120)}}
		}, fail, false},
		{"control: the word re-timed outside its window", func(c [2]int64) fakeClip {
			return fakeClip{words: []deepgramWord{at("together", c, c[0], c[0]+7200)}}
		}, fail, false},
		{"control: the word twice", func(c [2]int64) fakeClip {
			return fakeClip{words: []deepgramWord{at("together", c, c[0], c[0]+7200), at("together", c, own[0], own[1])}}
		}, fail, false},
		{"control: another word", func(c [2]int64) fakeClip {
			return fakeClip{words: []deepgramWord{at("cum", c, c[0], c[0]+7200)}}
		}, fail, false},
		{"control: only the word's first letters", func(c [2]int64) fakeClip {
			return fakeClip{words: []deepgramWord{at("to", c, own[0], own[0]+2400)}}
		}, fail, false},
		{"control: nothing", func([2]int64) fakeClip { return fakeClip{words: []deepgramWord{}} }, fail, false},
		{"control: Deepgram refuses", func([2]int64) fakeClip { return fakeClip{status: 500} }, fail, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := relistenScore(t, tc.answer)
			report, line, clip, deepgram := r.report, r.line, r.clip, r.deepgram
			if got := lastLine(report); !strings.HasPrefix(got, tc.verdict) {
				t.Fatalf("the excerpt reads %q, want %q\n%s", got, tc.verdict, report)
			}
			if line.WindowStart == nil || *line.WindowStart != want.Window[0] || *line.WindowEnd != want.Window[1] ||
				math.Abs(line.AudioStart-want.Audio[0]) > 1e-6 || math.Abs(line.AudioEnd-want.Audio[1]) > 1e-6 {
				t.Fatalf("window %v to %v, audio %.3f to %.3f; want the run's, %v and %v", line.WindowStart, line.WindowEnd, line.AudioStart, line.AudioEnd, want.Window, want.Audio)
			}
			if clip[0] > int64(want.Audio[0]) || clip[1] < own[1] || deepgram.clip.asked != 1 || strings.Join(line.OmittedBeside, " ") != "hum" ||
				line.Relisten == nil || (tc.answer(clip).status != 0) != (line.Relisten.Error != "") {
				t.Fatalf("clip %v (want it to hold the word's audio and its own, %v), %d asked, left out %q, re-listen %+v", clip, own, deepgram.clip.asked, line.OmittedBeside, line.Relisten)
			}
			if !strings.Contains(report, `re-listen: "together" (word `) || !strings.Contains(report, `Deepgram left out "hum" beside it`) {
				t.Errorf("the report names no re-listen with the word left out:\n%s", report)
			}
			if !tc.unknown {
				if line.Outcome != "confirmed" || line.Covered == nil || *line.Covered {
					t.Fatalf("outcome %q, covered %v; want it outside its window", line.Outcome, line.Covered)
				}
				return
			}
			if line.Outcome != "unknown" || line.UnknownReason != unknownReheard || line.Covered != nil || line.Retimed == nil ||
				line.Retimed[0] < float64(*line.WindowStart) || line.Retimed[1] > float64(*line.WindowEnd) {
				t.Fatalf("outcome %q (%q), covered %v, re-timed %v; want unknown (%q), no coverage, re-timed inside its window", line.Outcome, line.UnknownReason, line.Covered, line.Retimed, unknownReheard)
			}
		})
	}
}

// TestAKeptRelistenIsOnlyForItsOwnAudio fails if a re-listen deepgram-relisten.json keeps is used
// for other audio at the same bounds, or not used again for the same audio. A reviewer's probe on PR
// #294, round 1: with one sample of the clip changed and its bounds the same, the kept answer was
// used, and Deepgram not asked again.
func TestAKeptRelistenIsOnlyForItsOwnAudio(t *testing.T) {
	own := [2]int64{30372000 - 29886720, 30379200 - 29886720}
	r := relistenScore(t, func(c [2]int64) fakeClip {
		return fakeClip{words: []deepgramWord{at("together", c, own[0], own[1])}}
	})
	if r.line.Outcome != "unknown" {
		t.Fatalf("control: the word heard once inside its window is %s\n%s", r.line.Outcome, r.report)
	}
	// The same audio: the kept answer, and a Deepgram that would refuse is not asked.
	r.deepgram.clip = &fakeClip{status: 500}
	var stdout, stderr strings.Builder
	scoreTimeline(t.Context(), &timelineOptions{score: r.dir}, r.deepgram.client(), &stdout, &stderr)
	if line := relistenLineOf(t, r.dir, "together"); r.deepgram.clip.asked != 0 || line.Outcome != "unknown" {
		t.Fatalf("the same audio again: %d asked, %s; want the kept answer, none asked, unknown", r.deepgram.clip.asked, line.Outcome)
	}
	// One sample in the wide clip negated, in the kept stream and the fake's region alike: its
	// loudness, frames and bounds stay as they were; the kept answer is for other audio.
	data, err := os.ReadFile(filepath.Join(r.dir, "primary.pcm"))
	if err != nil {
		t.Fatal(err)
	}
	pcm := make([]int16, len(data)/2)
	for i := range pcm {
		pcm[i] = int16(binary.LittleEndian.Uint16(data[2*i:]))
	}
	at := (r.clip[0] + r.clip[1]) / 2
	for pcm[at] == 0 {
		at++
	}
	pcm[at] = -pcm[at]
	if err := os.WriteFile(filepath.Join(r.dir, "primary.pcm"), int16Bytes(pcm), 0o600); err != nil {
		t.Fatal(err)
	}
	var regions []timelineRegion
	readFixture(t, filepath.Join(relistenFixture(), timelineRegionsFile), &regions)
	for k, rg := range regions {
		if rg.Region[0] <= at && at < rg.Region[1] {
			r.deepgram.stored[k].pcm[at-rg.Region[0]] = pcm[at]
		}
	}
	r.deepgram.clip = &fakeClip{words: []deepgramWord{{Word: "cum", End: 0.3}}}
	stdout.Reset()
	scoreTimeline(t.Context(), &timelineOptions{score: r.dir}, r.deepgram.client(), &stdout, &stderr)
	if line := relistenLineOf(t, r.dir, "together"); r.deepgram.clip.asked != 1 || !strings.HasPrefix(lastLine(stdout.String()), "FAIL") || line.Outcome != "confirmed" {
		t.Fatalf("other audio at the clip's bounds: %d asked, %s, %q; want it asked again, not heard, and FAIL", r.deepgram.clip.asked, line.Outcome, lastLine(stdout.String()))
	}
}
