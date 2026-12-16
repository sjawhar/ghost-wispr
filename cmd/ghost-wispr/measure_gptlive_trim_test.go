package main

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// paddedFixture is the directory of one excerpt of the D23b rerun's session 1 (release c3a9809e,
// 2026-12-15, run-d23b-20261215-2020/keep): from the word's question's start to the next
// question's, its loudness (loud.json, no audio), fragments, Deepgram region and question, moved
// back by the question's start; expect.json holds the word's window and Deepgram span there,
// and its span trimmed to the loud frames inside it.
func paddedFixture(name string) string {
	return filepath.Join("testdata", "timeline-d23b-padded", name)
}

// paddedExpect is a padded fixture's expect.json, in samples.
type paddedExpect struct {
	Text     string     `json:"text"`
	Window   [2]int64   `json:"window"`
	Deepgram [2]float64 `json:"deepgram"`
	Trimmed  [2]float64 `json:"trimmed"`
}

// TestDeepgramPaddingOverSilenceIsTrimmed fails if -score of either D23b word that FAILed the
// rerun, "cup" (096-list.wav) and "bandsaw" (102-back.wav), takes Deepgram's span as the word's
// audio: Deepgram padded each word's end over exact-zero silence 2,440 and 1,940 ms past the last
// loud frame inside its span, 1,940 and 1,440 ms past the end of the region it was given, and
// 1,160 and 1,080 ms past its window's end (the last loud frame 1,280 and 860 ms before it). The
// word's audio is its span trimmed to the loud frames inside it: then each lies inside its
// window. The excerpt must give the word the window the whole run gave it.
func TestDeepgramPaddingOverSilenceIsTrimmed(t *testing.T) {
	for _, name := range []string{"cup", "bandsaw"} {
		t.Run(name, func(t *testing.T) {
			var want paddedExpect
			readFixture(t, filepath.Join(paddedFixture(name), "expect.json"), &want)
			dir, deepgram := keptFixture(t, paddedFixture(name))
			var stdout, stderr strings.Builder
			scoreTimeline(t.Context(), &timelineOptions{score: dir}, deepgram.client(), &stdout, &stderr)
			var line *timelineWindowLine
			for _, l := range readWindows(t, dir) {
				if l.Text == want.Text {
					line = &l
				}
			}
			if line == nil {
				t.Fatalf("windows.jsonl holds no %q\n%s", want.Text, stdout.String())
			}
			if line.WindowStart == nil || line.WindowEnd == nil || *line.WindowStart != want.Window[0] || *line.WindowEnd != want.Window[1] {
				t.Fatalf("%q's window is %v to %v, want %v as the whole run gave it", want.Text, line.WindowStart, line.WindowEnd, want.Window)
			}
			if covered := line.Covered != nil && *line.Covered; math.Abs(line.AudioStart-want.Trimmed[0]) > 1e-6 || math.Abs(line.AudioEnd-want.Trimmed[1]) > 1e-6 || !covered {
				t.Fatalf("%q's audio is %.3f to %.3f samples, covered %v; want %.0f to %.0f, Deepgram's %.0f to %.0f trimmed to its loud frames, inside the window %v",
					want.Text, line.AudioStart, line.AudioEnd, covered, want.Trimmed[0], want.Trimmed[1], want.Deepgram[0], want.Deepgram[1], want.Window)
			}
			if strings.Contains(stdout.String(), "\nFAIL") {
				t.Fatalf("the excerpt FAILs:\n%s", stdout.String())
			}
		})
	}
}

// paddedRun is eight list answers of 30 words as synthAnswers has them, but with no pause
// inside an answer, and the last word of the fourth answer (w119) lateMS late: its audio, 200 ms
// of tone, comes lateMS after its text and slot.
func paddedRun(lateMS int) *synthRun {
	b := newSynthRun()
	b.quiet(1000)
	for a := range 8 {
		b.question(fmt.Sprintf("q%d.wav", a+1))
		b.offset = int64(700 + 100*a)
		b.quiet(500)
		for w := range 30 {
			late, pause := 0, 100
			if w == 29 {
				pause = 0
				if a == 3 {
					late = lateMS
				}
			}
			b.word(late, pause)
		}
		b.quiet(5000)
	}
	return b
}

// rescoreWith scores the kept run in dir once, which writes deepgram-regions.json, edits each
// word that edit names in it, and scores it again; it returns the second report.
func rescoreWith(t *testing.T, dir string, deepgram *fakeListen, edit func(w *deepgramWord)) string {
	t.Helper()
	var first, stderr strings.Builder
	scoreTimeline(t.Context(), &timelineOptions{score: dir}, deepgram.client(), &first, &stderr)
	path := filepath.Join(dir, timelineRegionsFile)
	var regions []timelineRegion
	readFixture(t, path, &regions)
	for _, rg := range regions {
		for i := range rg.Words {
			edit(&rg.Words[i])
		}
	}
	data, err := json.Marshal(regions)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout strings.Builder
	scoreTimeline(t.Context(), &timelineOptions{score: dir}, deepgram.client(), &stdout, &stderr)
	return stdout.String()
}

// TestOnlyLoudAudioInsideDeepgramsSpanIsTheWord fails if a word's audio is Deepgram's span and not
// the loud frames inside it: w119's end padded 3 s over the quiet after its answer must leave it
// inside its window, and the run PASS; the control, the same padding on a w119 whose loud audio
// itself comes 1,800 ms late, past its window, must still FAIL; and a word whose span Deepgram put
// wholly in the zeros between two words (w130, moved 60 ms past its own audio) must not be
// measured, and the report must count it.
func TestOnlyLoudAudioInsideDeepgramsSpanIsTheWord(t *testing.T) {
	for _, tc := range []struct {
		name    string
		lateMS  int
		verdict string
	}{
		{"padded over the quiet", 0, "PASS"},
		{"control: its loud audio past its window", 1800, "FAIL: 1 of the measured words lie outside their windows (list 1)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := paddedRun(tc.lateMS)
			r := recordSynth(t, b)
			report := rescoreWith(t, r.dir, newFakeListen(t), func(w *deepgramWord) {
				switch w.Word {
				case "w119":
					w.End += 3
				case "w130":
					w.Start, w.End = w.End+0.02, w.End+0.06
				}
			})
			if last := lastLine(report); !strings.HasPrefix(last, tc.verdict) {
				t.Fatalf("verdict %q, want %s\n%s", last, tc.verdict, report)
			}
			want := fmt.Sprintf("%d words measured in", len(b.matched())-1)
			for _, s := range []string{want, "; 1 with no loud frame inside Deepgram's span in its region, not measured;"} {
				if !strings.Contains(report, s) {
					t.Errorf("the report lacks %q:\n%s", s, report)
				}
			}
		})
	}
}

// TestControlBComparesTheWordsLoudAudio fails if control (b) compares Deepgram's spans and not
// the loud frames inside them: a transcriber that pads "cup"'s end 500 ms further over silence
// when the zeros are inserted moves no audio, and must not make the control read that Deepgram's
// times do not follow the audio.
func TestControlBComparesTheWordsLoudAudio(t *testing.T) {
	dir, deepgram := keptFixture(t, paddedFixture("cup"))
	deepgram.insertPad = map[string]float64{"cup": 0.5}
	var stdout, stderr strings.Builder
	scoreTimeline(t.Context(), &timelineOptions{score: dir}, deepgram.client(), &stdout, &stderr)
	report := stdout.String()
	if !strings.Contains(report, "words after moved 1000 to 1000 ms") || strings.Contains(report, "UNKNOWN: Deepgram's word times do not follow the audio") {
		t.Fatalf("control (b) with cup padded 500 ms when the zeros are inserted:\n%s", report)
	}
}

// toneAt is 12 s of PCM16 LE with a 2,000-peak tone over each [start, end) given in s.
func toneAt(spans ...[2]float64) []byte {
	pcm := make([]int16, 12*timelineRate)
	for _, s := range spans {
		for i := int(s[0] * timelineRate); i < int(s[1]*timelineRate); i++ {
			pcm[i] = int16(2000 * (1 - 2*(i%2)))
		}
	}
	return int16Bytes(pcm)
}

// insertAnswer is a Deepgram server that answers every request with words.
func insertAnswer(t *testing.T, words []deepgramWord) *timelineDeepgram {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"results": map[string]any{"channels": []any{map[string]any{"alternatives": []any{map[string]any{"words": words}}}}}})
	}))
	t.Cleanup(srv.Close)
	return &timelineDeepgram{url: srv.URL, client: srv.Client()}
}

// TestControlBPlacesEachWordAtItsLoudAudio fails if control (b) compares the edges of each word's
// trimmed span between its two transcriptions rather than where the word's loud audio lies:
// Deepgram's boundary that falls in the silence before the next word in one transcription and a
// frame into it in the other moves a trimmed edge by the whole silence between the words. In
// control (b) of the D23b rerun, 2026-12-15, "arabic" ended at its own last loud frame in one
// transcription and 20 ms into "russian" in the other, a move of 1,320 ms, and the run read
// UNKNOWN. Each case gives words a to f 400 ms of tone at 0 to 5 s and the second transcription's
// times; the controls: times that ignore the zeros, and times moved 1,500 ms, must fail.
func TestControlBPlacesEachWordAtItsLoudAudio(t *testing.T) {
	names := []string{"a", "b", "c", "d", "e", "f"}
	var before []deepgramWord
	var tones [][2]float64
	for i, name := range names {
		before = append(before, deepgramWord{Word: name, Start: float64(i), End: float64(i) + 0.98})
		tones = append(tones, [2]float64{float64(i), float64(i) + 0.4})
	}
	after := func(shift float64, edit func(i int, w *deepgramWord)) []deepgramWord {
		out := slices.Clone(before)
		for i := range out {
			if i >= 3 {
				out[i].Start += shift
				out[i].End += shift
			}
			if edit != nil {
				edit(i, &out[i])
			}
		}
		return out
	}
	for _, tc := range []struct {
		name  string
		after []deepgramWord
		ok    bool
	}{
		{"d's end a frame into e", after(1, func(i int, w *deepgramWord) {
			if i == 3 {
				w.End += 0.04
			}
		}), true},
		{"f padded 500 ms over silence", after(1, func(i int, w *deepgramWord) {
			if i == 5 {
				w.End += 0.5
			}
		}), true},
		{"control: times that ignore the zeros", after(0, nil), false},
		{"control: times moved 1,500 ms", after(1.5, nil), false},
	} {
		line, ok := insertControl(t.Context(), insertAnswer(t, tc.after), toneAt(tones...), before)
		if ok != tc.ok {
			t.Errorf("%s: control (b) = %q, %v; want %v", tc.name, line, ok, tc.ok)
		}
	}
}
