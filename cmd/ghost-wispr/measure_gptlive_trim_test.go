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

	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
)

// paddedFixture is the directory of one excerpt of the D23b rerun's session 1 (release c3a9809e,
// 2026-12-15, run-d23b-20261215-2020/keep): from the word's question's start to the next
// question's, its loudness and each 20 ms frame's peak (loud.json, no audio), fragments, Deepgram
// region and question, moved back by the question's start; expect.json holds the word's window
// and Deepgram span there, and its span less the silent frames at its ends.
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
// audio: Deepgram padded each word's end 2,440 and 1,940 ms past its last loud frame, over a
// faint tail (a peak near 400 falling to 20 or less) and then exact zeros, 1,940 and 1,440 ms past the end of the region
// it was given, and 1,160 and 1,080 ms past its window's end. The word's audio is its span less
// the silent frames at its ends, within its region: then each lies inside its window, the faint
// tail included. The excerpt must give the word the window the whole run gave it.
func TestDeepgramPaddingOverSilenceIsTrimmed(t *testing.T) {
	for _, name := range []string{"cup", "bandsaw"} {
		t.Run(name, func(t *testing.T) {
			var want paddedExpect
			readFixture(t, filepath.Join(paddedFixture(name), "expect.json"), &want)
			dir, deepgram := keptFixture(t, paddedFixture(name))
			var stdout, stderr strings.Builder
			scoreTimeline(t.Context(), &timelineOptions{score: dir}, deepgram.client(), &stdout, &stderr)
			line := windowLine(t, dir, want.Text)
			if line.WindowStart == nil || line.WindowEnd == nil || *line.WindowStart != want.Window[0] || *line.WindowEnd != want.Window[1] {
				t.Fatalf("%q's window is %v to %v, want %v as the whole run gave it", want.Text, line.WindowStart, line.WindowEnd, want.Window)
			}
			if covered := line.Covered != nil && *line.Covered; math.Abs(line.AudioStart-want.Trimmed[0]) > 1e-6 || math.Abs(line.AudioEnd-want.Trimmed[1]) > 1e-6 || !covered {
				t.Fatalf("%q's audio is %.3f to %.3f samples, covered %v; want %.0f to %.0f, Deepgram's %.0f to %.0f less the silent frames at its ends, inside the window %v",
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
	runParallel(t)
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
			for _, s := range []string{want, "; 1 with only digital silence inside Deepgram's span in its region, not measured;"} {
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
	runParallel(t)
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

// wordTail is word, but its 200 ms of audio is its tone for headMS and then a square wave whose
// peak is tail: a quiet last sound below D1's loudness, which is still the word's audio.
func (b *synthRun) wordTail(lateMS, headMS int, tail int16, pauseAfterMS int) {
	id := b.nextID
	b.nextID++
	startMS := b.total()/24 - b.offset
	b.steps = append(b.steps, synthStep{trace: &gptlive.TraceEvent{
		Kind: gptlive.TraceTranscript, N: b.sent, Text: fmt.Sprintf(" w%d", id),
		StartMS: int64Ptr(startMS), EndMS: int64Ptr(startMS + 200), EventID: fmt.Sprintf("event_%d", id),
	}})
	b.pending = append(b.pending, make([]int16, lateMS*24)...)
	s := b.total()
	amp := int16(3000 + 10*id)
	for i := range 4800 {
		if i >= headMS*24 {
			amp = tail
		}
		b.pending = append(b.pending, amp*int16(1-2*(i%2)))
	}
	loudEnd := s + 4800
	if tail < timelineLoudPeak {
		loudEnd = s + int64(headMS*24)
	}
	b.words = append(b.words, synthWord{audioStart: s, audioEnd: s + 4800, first: b.lastLoud < 0 || s-b.lastLoud >= 2*gptlive.SampleRate})
	b.lastLoud, b.endAt = loudEnd, loudEnd+2*gptlive.SampleRate
	b.pending = append(b.pending, make([]int16, pauseAfterMS*24)...)
	b.flush()
}

// windowLine is windows.jsonl's line in dir for text.
func windowLine(t *testing.T, dir, text string) *timelineWindowLine {
	t.Helper()
	lines := readWindows(t, dir)
	for i := range lines {
		if lines[i].Text == text {
			return &lines[i]
		}
	}
	t.Fatalf("windows.jsonl holds no %q", text)
	return nil
}

// TestANeighboursAudioIsNotTheWords fails if a word whose Deepgram span misses its own audio but
// holds the last frame of the word before it is scored on that frame, and certified inside its
// window: it is unknown, never covered. w119's audio comes 1,880 ms late, past its window, and
// the control, with Deepgram's spans as the fake gives them, FAILs; then w118's span ends 20 ms
// short of its audio and w119's runs from there to 10 ms before its own audio. A reviewer's probe on
// PR #288, round 1: the run read PASS with w119 covered.
func TestANeighboursAudioIsNotTheWords(t *testing.T) {
	runParallel(t)
	r := recordSynth(t, paddedRun(1880))
	var stdout, stderr strings.Builder
	scoreTimeline(t.Context(), &timelineOptions{score: r.dir}, newFakeListen(t).client(), &stdout, &stderr)
	if last := lastLine(stdout.String()); last != "FAIL: 1 of the measured words lie outside their windows (list 1)" {
		t.Fatalf("control, Deepgram's spans as the fake gives them: %q, want w119 outside its window", last)
	}
	var prevEnd float64
	report := rescoreWith(t, r.dir, newFakeListen(t), func(w *deepgramWord) {
		switch w.Word {
		case "w118":
			w.End -= 0.02
			prevEnd = w.End
		case "w119":
			w.Start, w.End = prevEnd, w.Start-0.01
		}
	})
	line := windowLine(t, r.dir, "w119")
	if line.Outcome != "unknown" || line.UnknownReason != unknownNeighbour || line.Covered != nil {
		covered := "none"
		if line.Covered != nil {
			covered = fmt.Sprint(*line.Covered)
		}
		t.Fatalf("w119, whose span holds only w118's last frame: outcome %q (%q), covered %s; want unknown, %q, no coverage\n%s",
			line.Outcome, line.UnknownReason, covered, unknownNeighbour, report)
	}
	if line.WindowStart == nil || line.WindowEnd == nil {
		t.Fatalf("w119 lost its window: an unattributed word keeps it, so that what reads windows.jsonl finds one\n%s", report)
	}
}

// TestOnlyANeighboursEdgeIsUnattributed fails if the audio a word keeps is not unknown when it
// lies within one frame of the span of the word before it or after it, on either side, or is
// unknown when it holds more than that. The next-word case on PR #288, round 1: own audio 900
// to 1,000 ms, Deepgram's span 1,000 to 2,020 ms, the next word's audio from 2,000 ms.
func TestOnlyANeighboursEdgeIsUnattributed(t *testing.T) {
	words := []deepgramWord{{Word: "a", Start: 0.6, End: 1.0}, {Word: "b", Start: 1.0, End: 2.02}, {Word: "c", Start: 2.02, End: 2.4}}
	for _, tc := range []struct {
		name       string
		start, end float64
		only       bool
	}{
		{"the next word's first frame", 2000, 2020, true},
		{"the previous word's last frame", 980, 1000, true},
		{"control: its own audio, between its neighbours", 1000, 1400, false},
		{"control: its own audio up to the next word", 1500, 2020, false},
	} {
		if got := timelineOnlyNeighbours(tc.start, tc.end, words, 1, 0); got != tc.only {
			t.Errorf("%s: audio [%.0f, %.0f] ms of b between a %v and c %v: only a neighbour's %v, want %v", tc.name, tc.start, tc.end, words[0], words[2], got, tc.only)
		}
	}
}

// TestAQuietTailStaysInTheWord fails if a word's audio below D1's loudness is trimmed away: w119's
// last 160 ms at peak 900, past its window's end, must FAIL the run as at peak 1000 (the
// control); only exact zeros are silence. A reviewer's probe on PR #288, round 1: at 900 the run read
// PASS, 140 ms of the word's audio past its window gone.
func TestAQuietTailStaysInTheWord(t *testing.T) {
	runParallel(t)
	for _, tail := range []int16{1000, 900} {
		b := newSynthRun()
		b.quiet(1000)
		for a := range 8 {
			b.question(fmt.Sprintf("q%d.wav", a+1))
			b.offset = int64(700 + 100*a)
			b.quiet(500)
			for w := range 30 {
				switch {
				case w == 29 && a == 3:
					b.wordTail(1800, 40, tail, 0)
				case w == 29:
					b.word(0, 0)
				default:
					b.word(0, 100)
				}
			}
			b.quiet(5000)
		}
		r := recordSynth(t, b)
		report := rescoreWith(t, r.dir, newFakeListen(t), func(w *deepgramWord) {
			if w.Word == "w119" {
				w.End = w.Start + 0.2 // Deepgram's span holds the whole word
			}
		})
		if last := lastLine(report); last != "FAIL: 1 of the measured words lie outside their windows (list 1)" {
			t.Errorf("w119's last 160 ms at peak %d past its window: %q, want FAIL", tail, last)
		}
	}
}

// TestControlBSkipsAWordTheZerosSplitInEitherTranscription fails if control (b) compares a word
// whose span in the second transcription runs across the inserted zeros into the next word's
// first frame. A reviewer's probe on PR #288, round 1: c's end at 4.02 s read "3 words before moved at
// most 174 ms", false, though no word's audio moved wrongly.
func TestControlBSkipsAWordTheZerosSplitInEitherTranscription(t *testing.T) {
	runParallel(t)
	names := []string{"a", "b", "c", "d", "e", "f"}
	var before, after []deepgramWord
	var tones [][2]float64
	for i, name := range names {
		before = append(before, deepgramWord{Word: name, Start: float64(i), End: float64(i) + 0.98})
		tones = append(tones, [2]float64{float64(i), float64(i) + 0.2})
		w := before[i]
		if i >= 3 {
			w.Start++
			w.End++
		}
		if i == 2 {
			w.End = 4.02
		}
		after = append(after, w)
	}
	if line, ok := insertControl(t.Context(), insertAnswer(t, after), toneAt(tones...), before); !ok {
		t.Fatalf("control (b) with c's second span across the zeros = %q, false; want true", line)
	}
}

// TestALateWordUnderAPaddedNeighbourStillFails fails if a word whose own Deepgram span holds its
// own audio, past its window, is spared its FAIL because the span of the word before it was
// padded over it: the neighbour rule only takes a word that would be covered. Sixty answers of 30
// words; w119's audio 1,800 ms late; w118 renamed "the", so that it is no measured word. A reviewer's
// reproducer on PR #288, round 2: with w118's end padded to w119's, the run read PASS.
func TestALateWordUnderAPaddedNeighbourStillFails(t *testing.T) {
	runParallel(t)
	for _, pad := range []bool{false, true} {
		t.Run(fmt.Sprintf("the previous span covers its late audio: %v", pad), func(t *testing.T) {
			b := paddedRun(1800)
			for a := 8; a < 60; a++ {
				b.question(fmt.Sprintf("q%d.wav", a+1))
				b.offset = int64(700 + 100*a)
				b.quiet(500)
				for w := range 30 {
					pause := 100
					if w == 29 {
						pause = 0
					}
					b.word(0, pause)
				}
				b.quiet(5000)
			}
			r := recordSynth(t, b)
			var previous *deepgramWord
			report := rescoreWith(t, r.dir, newFakeListen(t), func(w *deepgramWord) {
				switch {
				case w.Word == "w118":
					previous, w.Word = w, "the"
				case w.Word == "w119" && pad:
					previous.End = w.End
				}
			})
			if last := lastLine(report); !strings.HasPrefix(last, "FAIL: 1 of the measured words lie outside their windows") {
				line := windowLine(t, r.dir, "w119")
				t.Fatalf("w119's own audio past its window: %q (w119 %q %q), want FAIL", last, line.Outcome, line.UnknownReason)
			}
		})
	}
}

// TestANeighbourEdgeAtSamplePrecision fails if the neighbour rule's bounds are compared as float
// milliseconds: w118's end moved 20.001 ms early, not 20, leaves the same 20 ms of w118's audio
// in w119's span, and must leave w119 just as unattributed. A reviewer's reproducer on PR #288, round 2:
// w119 read covered.
func TestANeighbourEdgeAtSamplePrecision(t *testing.T) {
	runParallel(t)
	r := recordSynth(t, paddedRun(1880))
	var prevEnd float64
	report := rescoreWith(t, r.dir, newFakeListen(t), func(w *deepgramWord) {
		switch w.Word {
		case "w118":
			w.End -= 0.020001
			prevEnd = w.End
		case "w119":
			w.Start, w.End = prevEnd, w.Start-0.01
		}
	})
	if line := windowLine(t, r.dir, "w119"); line.Outcome != "unknown" || line.UnknownReason != unknownNeighbour || line.Covered != nil {
		t.Fatalf("w119, whose span holds only w118's last frame: outcome %q (%q), covered %v; want unknown, %q, no coverage\n%s",
			line.Outcome, line.UnknownReason, line.Covered != nil && *line.Covered, unknownNeighbour, report)
	}
}

// TestANeighbourWordAfterASearchTimeoutKeepsItsQuestion fails if a word unattributed by the
// neighbour rule, whose audio comes after a search timed out, is given to a later question and
// not to the one whose search timed out. A reviewer's reproducer on PR #288, round 2: question 1.
func TestANeighbourWordAfterASearchTimeoutKeepsItsQuestion(t *testing.T) {
	start, end := int64(100), int64(200)
	tr := &timelineTrace{
		n: 100000,
		questions: []timelineQuestion{
			{name: "1-web.wav", kind: kindWeb, start: 0, searchTimeout: 1000, interrupt: -1},
			{name: "2-list.wav", kind: kindList, start: 2000, searchTimeout: -1, interrupt: -1},
		},
		fragments: []gptlive.Fragment{{Text: " word", StartMS: &start, EndMS: &end, EventID: "event_0", N: 2500}},
	}
	said := []gptlive.Word{{Norm: "word", StartMS: start, EndMS: end, Timed: true, First: 0, Last: 0, Fragments: []int{0}}}
	covering := func([]gptlive.Fragment, []gptlive.Word, int, gptlive.Anchored) (gptlive.Span, bool) {
		return gptlive.Span{Start: 2500, End: 5000}, true
	}
	r := &timelineRuled{runOf: []int{-1}, reset: -1}
	got := r.score(tr, said, []timelineWord{{said: 0, text: "word", audioStartMS: 125, audioEndMS: 145, neighbour: true}}, covering)
	if got[0].question != 0 || got[0].unknown != unknownNeighbour {
		t.Fatalf("a neighbour-only word after 1-web.wav's search timed out: question %d, unknown %q; want 0 (1-web.wav), %q", got[0].question, got[0].unknown, unknownNeighbour)
	}
}
