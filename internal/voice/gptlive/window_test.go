package gptlive_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
)

// perMS is the primary clock's samples per ms.
const perMS = gptlive.SampleRate / 1000

// frame is one 20 ms frame of the primary stream, in samples.
const frame = 20 * perMS

func ms(v int64) int64 { return v * perMS }

// run2 is the fixture made from run 2 of `ghost-wispr measure gptlive-timeline` (release
// 57531a6e, kept as run-keep-20261214-2119), the run D18's constants were fitted on
// (dispatch://INFRA-4592, plan decision D18; the drift analysis's README and recommended.py):
//
//   - transcript.jsonl: the run's transcript fragments as kept, each with its n;
//   - loud.json: the stream's length in samples and its loud 20 ms frames, each maximal run of
//     them as [first frame, end frame, D1 speech from 1], from primary.pcm by the analysis's
//     own ports (common.loud_frames and common.speeches);
//   - deepgram-regions.json: the analysis's Deepgram nova-3 answers, one per speech
//     (drift-analysis/asr/deepgram-regions.json);
//   - words.json: the 742 measured words of the analysis's main branch
//     (drift-analysis/words-deepgram-regions.json), audio times in ms on the primary clock.
//
// It holds only GPT-Live's spoken answers to synthesized list questions.
type run2 struct {
	fragments []gptlive.Fragment
	samples   int64
	mask      []bool   // per 20 ms frame: loud
	speech    []uint64 // per 20 ms frame: its D1 speech, 0 when quiet
	measured  []measuredWord
}

type measuredWord struct {
	Word       string  `json:"word"`
	SaidIndex  int     `json:"said_index"`
	AudioStart float64 `json:"audio_start"`
	AudioEnd   float64 `json:"audio_end"`
	FirstFrag  int     `json:"first_frag"`
	LastFrag   int     `json:"last_frag"`
}

func loadRun2(t *testing.T) *run2 {
	t.Helper()
	dir := filepath.Join("testdata", "timeline-run2")
	r := &run2{}
	f, err := os.Open(filepath.Join(dir, "transcript.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	scan := bufio.NewScanner(f)
	scan.Buffer(make([]byte, 1<<16), 1<<20)
	for scan.Scan() {
		var fr gptlive.Fragment
		if err := json.Unmarshal(scan.Bytes(), &fr); err != nil {
			t.Fatal(err)
		}
		r.fragments = append(r.fragments, fr)
	}
	if err := scan.Err(); err != nil {
		t.Fatal(err)
	}
	var loud struct {
		Samples   int64      `json:"samples"`
		Intervals [][3]int64 `json:"intervals"`
	}
	readJSON(t, filepath.Join(dir, "loud.json"), &loud)
	r.samples = loud.Samples
	frames := (loud.Samples + frame - 1) / frame
	r.mask, r.speech = make([]bool, frames), make([]uint64, frames)
	for _, iv := range loud.Intervals {
		for k := iv[0]; k < iv[1]; k++ {
			r.mask[k], r.speech[k] = true, uint64(iv[2])
		}
	}
	readJSON(t, filepath.Join(dir, "words.json"), &r.measured)
	// A fixture that read nothing would reproduce nothing and pass.
	if len(r.fragments) != 1340 || len(loud.Intervals) == 0 || len(r.measured) != 742 {
		t.Fatalf("the fixture holds %d fragments, %d loud runs and %d measured words; want 1340, some and 742", len(r.fragments), len(loud.Intervals), len(r.measured))
	}
	return r
}

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

// loudFrames is mask as the rule reads it: each loud frame, in order, with its speech.
func loudFrames(mask []bool, speech []uint64) []gptlive.LoudFrame {
	var out []gptlive.LoudFrame
	for k, loud := range mask {
		if loud {
			at := int64(k) * frame
			out = append(out, gptlive.LoudFrame{Span: gptlive.Span{Start: at, End: at + frame}, Speech: speech[k]})
		}
	}
	return out
}

// variant is a rule the tests score a trace with: its window, and whether H2 and G-b apply.
// d18 is the rule; the others are its fault controls (D16).
type variant struct {
	name   string
	window func(tr *trace, word int, a gptlive.Anchored) (gptlive.Span, bool)
	h2, gb bool
}

func ruleWindow(rule *gptlive.WindowRule, needsAnchor bool) func(*trace, int, gptlive.Anchored) (gptlive.Span, bool) {
	return func(tr *trace, word int, a gptlive.Anchored) (gptlive.Span, bool) {
		if needsAnchor && a.Reason != "" {
			return gptlive.Span{}, false
		}
		return rule.WordWindow(tr.fragments, tr.words, word, a.A)
	}
}

// far is a bound far enough that it never binds: a variant that drops one side of rule e.
const far = int64(1) << 40

var (
	d18 = variant{name: "D18", window: ruleWindow(&gptlive.DeliveryRule, true), h2: true, gb: true}

	onsetAlone = func() variant {
		rule := gptlive.DeliveryRule
		rule.ArrivalStartMS, rule.ArrivalEndMS, rule.NextEndMS = far, -far, -far
		return variant{name: "the onset window alone", window: ruleWindow(&rule, true), h2: true, gb: true}
	}()
	arrivalAlone = func() variant {
		rule := gptlive.DeliveryRule
		rule.OnsetStartMS, rule.OnsetEndMS = far, -far
		return variant{name: "the arrival window alone", window: ruleWindow(&rule, false), h2: true, gb: true}
	}()
	withoutH2 = variant{name: "H2 removed", window: d18.window, gb: true}
	withoutGb = variant{name: "G-b removed", window: d18.window, h2: true}
	// fixedWindow is the window D18 replaced: [start_ms + 600, end_ms + 2000].
	fixedWindow = variant{name: "the earlier fixed window", h2: true, gb: true,
		window: func(tr *trace, word int, _ gptlive.Anchored) (gptlive.Span, bool) {
			w := tr.words[word]
			return gptlive.Span{Start: ms(w.StartMS + 600), End: ms(w.EndMS + 2000)}, w.Timed
		}}
)

// trace is one whole run as the rule reads it: its fragments and words, its loud frames
// with their speeches, the lettered fragments' arrivals, and its runs and their anchors.
type trace struct {
	fragments []gptlive.Fragment
	words     []gptlive.Word
	loud      []gptlive.LoudFrame
	arrivals  []int64
	samples   int64
	runs      []gptlive.Run
	anchors   []gptlive.Anchored
	runOf     []int // per word; -1 in none
	firings   []int64
}

func newTrace(t *testing.T, fragments []gptlive.Fragment, loud []gptlive.LoudFrame, samples int64) *trace {
	t.Helper()
	tr := &trace{fragments: fragments, words: gptlive.TranscriptWords(fragments), loud: loud, samples: samples}
	for i := range fragments {
		if fragments[i].Lettered() {
			tr.arrivals = append(tr.arrivals, fragments[i].N)
		}
	}
	tr.runs = gptlive.DeliveryRule.Runs(fragments, tr.words)
	tr.runOf = slices.Repeat([]int{-1}, len(tr.words))
	for k, run := range tr.runs {
		a, decided := gptlive.DeliveryRule.Anchor(&fragments[run.First], loud, samples)
		if !decided {
			t.Fatalf("run %d's anchor is undecided on the whole stream", k+1)
		}
		tr.anchors = append(tr.anchors, a)
		for _, w := range run.Words {
			tr.runOf[w] = k
		}
	}
	for after := int64(-1); ; {
		f, fired := gptlive.DeliveryRule.Guard(loud, tr.arrivals, after)
		if !fired {
			break
		}
		tr.firings = append(tr.firings, f.End)
		after = f.End
	}
	return tr
}

// outcome is one measured word scored: its window, whether it covers the word's audio, when it
// is decided (its window's end, then H2's quiet), whether it is unknown and why, and its delays.
type outcome struct {
	window               gptlive.Span
	hasWindow, covered   bool
	decided              int64
	unknown              string
	delayMS, h2DelayMS   float64
	audioStart, audioEnd float64 // samples
}

// score scores the transcript word said, whose audio is [audioStart, audioEnd] ms, as D18 decides
// it in the session: unknown when it holds a fragment at or after the session's timeline reset or
// one with no times or event_id (D15, D19), when its run has no anchor, when G-b fires between its
// first lettered text's arrival and its decision, when its window holds two speeches, or when no
// frame in its window is loud.
func (tr *trace) score(v variant, said int, audioStart, audioEnd float64) (o outcome) {
	o = outcome{audioStart: audioStart * perMS, audioEnd: audioEnd * perMS}
	defer func() {
		if why := gptlive.Invalid(tr.fragments, &tr.words[said], gptlive.Reset(tr.fragments)); why != "" {
			o.unknown = why
		}
	}()
	run := tr.runOf[said]
	a := gptlive.Anchored{Reason: "no run"}
	if run >= 0 {
		a = tr.anchors[run]
	}
	o.window, o.hasWindow = v.window(tr, said, a)
	if !o.hasWindow {
		o.unknown = a.Reason
		return o
	}
	o.covered = float64(o.window.Start) <= o.audioStart && float64(o.window.End) >= o.audioEnd
	o.delayMS = (float64(o.window.End) - o.audioEnd) / perMS
	o.decided = o.window.End
	if v.h2 {
		q, ok := gptlive.DeliveryRule.Quiet(o.window.End, tr.loud, tr.arrivals, tr.samples)
		if !ok {
			q = math.MaxInt64
		}
		o.decided = q
	}
	o.h2DelayMS = (float64(o.decided) - o.audioEnd) / perMS
	arrived := tr.fragments[tr.words[said].First].N
	switch speech, ambiguous := gptlive.Owner(o.window, tr.loud); {
	case v.gb && slices.ContainsFunc(tr.firings, func(at int64) bool { return arrived <= at && at <= o.decided }):
		o.unknown = "G-b"
	case ambiguous:
		o.unknown = "two speeches"
	case speech == 0:
		o.unknown = "no loud frame"
	}
	return o
}

// percentile is numpy's default: linear interpolation between the closest ranks.
func percentile(sorted []float64, p float64) float64 {
	at := p / 100 * float64(len(sorted)-1)
	lo := int(math.Floor(at))
	hi := min(lo+1, len(sorted)-1)
	return sorted[lo] + (sorted[hi]-sorted[lo])*(at-float64(lo))
}

func stats(values []float64) (median, p90, maximum, minimum float64) {
	s := slices.Sorted(slices.Values(values))
	return percentile(s, 50), percentile(s, 90), s[len(s)-1], s[0]
}

// reproduce scores run 2's 742 measured words with v and returns each way the result departs
// from the analysis's published numbers (out/recommended.txt): 39 runs and 39 anchors; 0 words
// uncovered and 0 unknown; the delay after the word's audio end median 795, 90th percentile
// 1,040, max 1,245 and min 375 ms within 1 ms; with H2 median 9,158, 90th percentile 15,260 and
// max 21,260 ms within 20 ms (H2's 20 ms grid).
func reproduce(t *testing.T, r *run2, v variant) []string {
	t.Helper()
	tr := newTrace(t, r.fragments, loudFrames(r.mask, r.speech), r.samples)
	var fails []string
	failf := func(format string, args ...any) { fails = append(fails, fmt.Sprintf(format, args...)) }
	anchored := 0
	for _, a := range tr.anchors {
		if a.Reason == "" {
			anchored++
		}
	}
	if len(tr.runs) != 39 || anchored != 39 {
		failf("%d runs and %d anchors, want 39 and 39", len(tr.runs), anchored)
	}
	uncovered, unknown := 0, 0
	var delays, h2 []float64
	for _, m := range r.measured {
		o := tr.score(v, m.SaidIndex, m.AudioStart, m.AudioEnd)
		if o.unknown != "" {
			unknown++
		}
		if !o.hasWindow {
			continue
		}
		if !o.covered {
			uncovered++
		}
		delays, h2 = append(delays, o.delayMS), append(h2, o.h2DelayMS)
	}
	if uncovered != 0 || unknown != 0 {
		failf("of 742 words %d uncovered and %d unknown, want 0 and 0", uncovered, unknown)
	}
	if len(delays) == 0 {
		return append(fails, "no word has a window")
	}
	near := func(got, want, within float64) bool { return math.Abs(got-want) <= within }
	if md, p90, mx, mn := stats(delays); !near(md, 795, 1) || !near(p90, 1040, 1) || !near(mx, 1245, 1) || !near(mn, 375, 1) {
		failf("delay median %.1f, p90 %.1f, max %.1f, min %.1f ms; want 795, 1040, 1245 and 375 within 1 ms", md, p90, mx, mn)
	}
	if md, p90, mx, _ := stats(h2); !near(md, 9158, 20) || !near(p90, 15260, 20) || !near(mx, 21260, 20) {
		failf("with H2: delay median %.1f, p90 %.1f, max %.1f ms; want 9158, 15260 and 21260 within 20 ms", md, p90, mx)
	}
	return fails
}

// TestTheWindowRuleReproducesTheAnalysis fails if D18's rule, as window.go computes it, does not
// give run 2's published numbers: the words rebuilt as the analysis rebuilt them, 39 runs and
// anchors, 742 words with 0 uncovered and 0 unknown, and the delays with the window alone and
// with H2. Its controls show it can fail: the earlier fixed window, computed here, starts after
// the word's audio for exactly 434 words, and the rule with H2 removed misses the pinned delays.
func TestTheWindowRuleReproducesTheAnalysis(t *testing.T) {
	gptlive.RunParallel(t)
	r := loadRun2(t)
	words := gptlive.TranscriptWords(r.fragments)
	if len(words) != 940 {
		t.Fatalf("rebuilt %d transcript words, want the analysis's 940", len(words))
	}
	for _, m := range r.measured {
		w := words[m.SaidIndex]
		if w.Norm != m.Word || w.First != m.FirstFrag || w.Last != m.LastFrag {
			t.Fatalf("transcript word %d is %q over fragments %d..%d; the analysis has %q over %d..%d", m.SaidIndex, w.Norm, w.First, w.Last, m.Word, m.FirstFrag, m.LastFrag)
		}
	}
	if reset := gptlive.Reset(r.fragments); reset != -1 {
		t.Fatalf("run 2's timeline reset at fragment %d; the analysis saw none", reset)
	}
	if fails := reproduce(t, r, d18); len(fails) > 0 {
		t.Fatalf("D18 does not reproduce the analysis:\n%s", strings.Join(fails, "\n"))
	}
	tr := newTrace(t, r.fragments, loudFrames(r.mask, r.speech), r.samples)
	startsAfter, endsBefore := 0, 0
	for _, m := range r.measured {
		o := tr.score(fixedWindow, m.SaidIndex, m.AudioStart, m.AudioEnd)
		if float64(o.window.Start) > o.audioStart {
			startsAfter++
		}
		if float64(o.window.End) < o.audioEnd {
			endsBefore++
		}
	}
	if startsAfter != 434 || endsBefore != 0 {
		t.Errorf("control: the fixed window starts after the word's audio for %d words and ends before it for %d; want 434 and 0", startsAfter, endsBefore)
	}
	for _, control := range []struct {
		v    variant
		want string
	}{
		{fixedWindow, "434 uncovered"},
		{withoutH2, "with H2: delay median 795"},
	} {
		fails := reproduce(t, r, control.v)
		if !slices.ContainsFunc(fails, func(f string) bool { return strings.Contains(f, control.want) }) {
			t.Errorf("control %s: the reproduction does not fail with %q; it gave %q", control.v.name, control.want, fails)
		}
		t.Logf("control %s fails the reproduction: %s", control.v.name, strings.Join(fails, "; "))
	}
}

// fault is one fault built as a whole trace, as recommended.py builds it: fragments, loud frames
// and the measured words' audio, from which runs, anchors and windows are rebuilt.
type fault struct {
	fragments []gptlive.Fragment
	mask      []bool
	speech    []uint64
	shift     map[int]float64 // measured word (index into words.json) -> ms its audio moved
	of        []int           // the measured words counted
}

// faultResult is what a fault gives over its words: uncovered and unknown words, and words
// confirmed before their audio ended (decided before it, and not unknown).
type faultResult struct {
	uncovered, unknown, early int
	firstFiring               int64
	runs, unanchored          int
}

func (r *run2) inject(t *testing.T, v variant, f *fault) faultResult {
	t.Helper()
	tr := newTrace(t, f.fragments, loudFrames(f.mask, f.speech), r.samples)
	res := faultResult{firstFiring: -1, runs: len(tr.runs)}
	if len(tr.firings) > 0 {
		res.firstFiring = tr.firings[0]
	}
	for _, a := range tr.anchors {
		if a.Reason != "" {
			res.unanchored++
		}
	}
	for _, i := range f.of {
		m := r.measured[i]
		o := tr.score(v, m.SaidIndex, m.AudioStart+f.shift[i], m.AudioEnd+f.shift[i])
		switch {
		case o.unknown != "":
			res.unknown++
		case float64(o.decided) < o.audioEnd:
			res.early++
		}
		if o.hasWindow && !o.covered {
			res.uncovered++
		}
	}
	return res
}

// faults builds recommended.py's faults on answer 20 and returns each way v's results depart
// from out/recommended.txt.
func faults(t *testing.T, r *run2, v variant) []string {
	t.Helper()
	base := newTrace(t, r.fragments, loudFrames(r.mask, r.speech), r.samples)
	// Answer 20 is run 20: its fragments run from its first lettered fragment to the next
	// run's, punctuation included (common.transcript_runs).
	if len(base.runs) < 21 {
		return []string{fmt.Sprintf("%d runs, want 39", len(base.runs))}
	}
	run20 := base.runs[19]
	var frags20 []int
	for i := run20.First; i < base.runs[20].First; i++ {
		frags20 = append(frags20, i)
	}
	var words20 []int // indexes into words.json
	for i, m := range r.measured {
		if base.runOf[m.SaidIndex] == 19 {
			words20 = append(words20, i)
		}
	}
	half := words20[len(words20)/2:]
	halfFrom := r.measured[half[0]].FirstFrag
	var halfFrags []int
	for _, i := range frags20 {
		if i >= halfFrom {
			halfFrags = append(halfFrags, i)
		}
	}
	var fails []string
	failf := func(format string, args ...any) { fails = append(fails, fmt.Sprintf(format, args...)) }
	if len(words20) != 23 || len(half) != 12 || halfFrom != 639 {
		failf("answer 20 has %d measured words, its second half %d from fragment %d; want 23, 12 and 639", len(words20), len(half), halfFrom)
		return fails
	}
	clone := func() *fault {
		return &fault{fragments: slices.Clone(r.fragments), mask: slices.Clone(r.mask), speech: slices.Clone(r.speech), shift: map[int]float64{}}
	}

	// Answer 20's text sent 1,500 ms early: each of its fragments arrives 1,500 ms earlier,
	// and a count never goes down (text sent earlier arrives in a burst after the one before).
	early := clone()
	for _, i := range frags20 {
		early.fragments[i].N -= ms(1500)
	}
	for i := 1; i < len(early.fragments); i++ {
		early.fragments[i].N = max(early.fragments[i].N, early.fragments[i-1].N)
	}
	early.of = words20
	if got := r.inject(t, v, early); got.uncovered != 0 || got.unknown != 23 {
		failf("answer 20's text sent 1500 ms early: %d uncovered, %d unknown of 23; want 0 and 23", got.uncovered, got.unknown)
	}

	// Its timestamps step +720 ms, and separately -720 ms, from fragment 639 on.
	for _, step := range []int64{720, -720} {
		stepped := clone()
		for _, i := range halfFrags {
			s, e := *stepped.fragments[i].StartMS+step, *stepped.fragments[i].EndMS+step
			stepped.fragments[i].StartMS, stepped.fragments[i].EndMS = &s, &e
		}
		stepped.of = half
		if got := r.inject(t, v, stepped); got.uncovered != 0 || got.unknown != 0 || got.runs != 39 || got.unanchored != 0 {
			failf("timestamps step %+d ms mid-answer: %d uncovered, %d unknown of 12, %d runs, %d without an anchor; want 0, 0, 39 and 0", step, got.uncovered, got.unknown, got.runs, got.unanchored)
		}
	}

	// 2.2 s of loud untranscribed audio before answer 20's first loud frame, in its speech.
	first20, last20 := -1, -1
	for k, s := range r.speech {
		if s == 20 {
			if first20 < 0 {
				first20 = k
			}
			last20 = k + 1
		}
	}
	echo := clone()
	for k := first20 - 110; k < first20; k++ {
		echo.mask[k], echo.speech[k] = true, 20
	}
	echo.of = words20
	if got := r.inject(t, v, echo); got.uncovered != 0 || got.unknown != 23 {
		failf("2.2 s of untranscribed audio before answer 20: %d uncovered, %d unknown of 23; want 0 and 23", got.uncovered, got.unknown)
	}

	// The audio stalls (exact zeros) before the words, text and timestamps on time: the frames
	// from the first stalled word's to the end of answer 20 move later by the stall.
	stall := func(words []int, stallMS int64) faultResult {
		s := clone()
		fs := int(r.measured[words[0]].AudioStart / 20)
		sf := int(stallMS / 20)
		for k := last20 - 1; k >= fs; k-- {
			s.mask[k+sf], s.speech[k+sf] = r.mask[k], r.speech[k]
		}
		for k := fs; k < fs+sf; k++ {
			s.mask[k], s.speech[k] = false, 0
		}
		for _, i := range words {
			s.shift[i] = float64(stallMS)
		}
		s.of = words
		return r.inject(t, v, s)
	}
	if got := stall(half, 1500); got.early != 0 || got.unknown != 12 || math.Abs(float64(got.firstFiring)/perMS-500680) > 20 {
		failf("a 1500 ms stall before answer 20's second half: %d confirmed before their audio ended, %d unknown of 12, G-b first at %.2f s; want 0, 12 and 500.68 s", got.early, got.unknown, float64(got.firstFiring)/perMS/1000)
	}
	if got := stall(words20[len(words20)-2:], 3000); got.early != 2 {
		failf("a 3000 ms stall before answer 20's last 2 words: %d confirmed before their audio ended; want 2 (D18's accepted residual)", got.early)
	}
	return fails
}

// TestTheWindowRuleFaultsAsAnalysed fails if D18's rule does not give the drift analysis's
// fault table on answer 20 of run 2 (out/recommended.txt), each fault rebuilt as a whole trace:
// text sent 1,500 ms early (0 uncovered, 23 unknown), timestamps stepped +-720 ms mid-answer
// (0 of 12 uncovered, 0 unknown), 2.2 s of loud untranscribed audio before the text (23
// unknown), a 1,500 ms stall (G-b fires; 0 confirmed before their audio ended, 12 unknown), and
// a 3,000 ms stall before the last 2 words (2 confirmed before their audio ended: the residual
// D18 accepts, a stall that outlasts its own 2 s wait after the answer's last text). Each fault
// control fails it: the onset window alone, the arrival window alone, H2 removed, G-b removed.
func TestTheWindowRuleFaultsAsAnalysed(t *testing.T) {
	gptlive.RunParallel(t)
	r := loadRun2(t)
	if fails := faults(t, r, d18); len(fails) > 0 {
		t.Fatalf("D18 departs from the analysis's fault table:\n%s", strings.Join(fails, "\n"))
	}
	for _, control := range []struct {
		v    variant
		want string
	}{
		{onsetAlone, "timestamps step +720 ms mid-answer: 7 uncovered"},
		{onsetAlone, "timestamps step -720 ms mid-answer: 6 uncovered"},
		{arrivalAlone, "answer 20's text sent 1500 ms early: 23 uncovered"},
		{withoutH2, "a 1500 ms stall before answer 20's second half: 12 confirmed"},
		{withoutGb, "a 1500 ms stall before answer 20's second half: 0 confirmed before their audio ended, 0 unknown"},
	} {
		fails := faults(t, r, control.v)
		if !slices.ContainsFunc(fails, func(f string) bool { return strings.Contains(f, control.want) }) {
			t.Errorf("control %s: the fault table does not fail with %q; it gave %q", control.v.name, control.want, fails)
		}
		t.Logf("control %s fails the fault table: %s", control.v.name, strings.Join(fails, "; "))
	}
}

func int64p(v int64) *int64 { return &v }

func timed(text string, startMS, n int64) gptlive.Fragment {
	return gptlive.Fragment{Text: text, StartMS: int64p(startMS), EndMS: int64p(startMS + 200), EventID: "event_" + text, N: n}
}

// TestTranscriptWordsHoldTheirFragments fails if a rebuilt word does not name its first and last
// lettered fragments and every fragment that holds any of its text, or if a fragment of space or
// punctuation alone is given to a word it does not continue.
func TestTranscriptWordsHoldTheirFragments(t *testing.T) {
	gptlive.RunParallel(t)
	fragments := []gptlive.Fragment{
		timed(" What is", 0, 0),    // 0: two words
		timed(" raind", 200, 2400), // 1
		timed("rops", 400, 4800),   // 2: continues raindrops
		timed(",", 600, 7200),      // 3: punctuation that continues raindrops
		timed(" ", 800, 9600),      // 4: space alone: no word
		timed(" 10", 1000, 12000),  // 5: a number as a word
		{Text: " x", N: 14400},     // 6: no times
		timed(" - ", 1400, 16800),  // 7: punctuation alone: no word
	}
	got := gptlive.TranscriptWords(fragments)
	want := []gptlive.Word{
		{Norm: "what", StartMS: 0, EndMS: 200, Timed: true, First: 0, Last: 0, Fragments: []int{0}},
		{Norm: "is", StartMS: 0, EndMS: 200, Timed: true, First: 0, Last: 0, Fragments: []int{0}},
		{Norm: "raindrops", StartMS: 200, EndMS: 600, Timed: true, First: 1, Last: 2, Fragments: []int{1, 2, 3}},
		{Norm: "ten", StartMS: 1000, EndMS: 1200, Timed: true, First: 5, Last: 5, Fragments: []int{5}},
		{Norm: "x", First: 6, Last: 6, Fragments: []int{6}},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("words\n%v\nwant\n%v", got, want)
	}
}

// TestTheWireRunsWordsAreRebuiltAcrossDeltas fails if the transcript words rebuilt from the
// probe's recorded wire (testdata/wire-run*.jsonl) do not join " raind" and "rops," into
// "raindrops" over both deltas' times, keep a "." delta from moving " Paris"'s end, or start a
// new word at "10" after a delta that is a space alone.
func TestTheWireRunsWordsAreRebuiltAcrossDeltas(t *testing.T) {
	gptlive.RunParallel(t)
	rebuilt := map[string][]gptlive.Word{}
	for _, run := range []string{"wire-run1.jsonl", "wire-run2.jsonl"} {
		f, err := os.Open(filepath.Join("testdata", run))
		if err != nil {
			t.Fatal(err)
		}
		var fragments []gptlive.Fragment
		for scan := bufio.NewScanner(f); scan.Scan(); {
			var e struct {
				Kind string `json:"kind"`
				gptlive.Fragment
			}
			if err := json.Unmarshal(scan.Bytes(), &e); err != nil {
				t.Fatalf("%s: %v", run, err)
			}
			if e.Kind == "text" {
				fragments = append(fragments, e.Fragment)
			}
		}
		_ = f.Close()
		rebuilt[run] = gptlive.TranscriptWords(fragments)
	}
	for _, want := range []struct {
		run, norm  string
		start, end int64
	}{
		{"wire-run2.jsonl", "raindrops", 2400, 2800},
		{"wire-run2.jsonl", "raindrops", 15600, 16000},
		{"wire-run1.jsonl", "paris", 200, 400},
		{"wire-run1.jsonl", "or", 54600, 54800},
		{"wire-run1.jsonl", "ten", 55000, 55200},
	} {
		if !slices.ContainsFunc(rebuilt[want.run], func(w gptlive.Word) bool {
			return w.Norm == want.norm && w.Timed && w.StartMS == want.start && w.EndMS == want.end
		}) {
			t.Errorf("%s: no word %q over [%d, %d] ms in %v", want.run, want.norm, want.start, want.end, rebuilt[want.run])
		}
	}
	for run, words := range rebuilt {
		if len(words) == 0 {
			t.Fatalf("%s: no word rebuilt", run)
		}
		for _, w := range words {
			if w.Norm == "raind" || w.Norm == "rops" || w.Norm == "orten" {
				t.Errorf("%s: a word %q rebuilt from parts of others", run, w.Norm)
			}
		}
	}
}

// TestARunStartsAtAGapOrAReset fails if a lettered fragment 2,000 ms or more after the previous
// lettered fragment's end_ms, or below its start_ms, does not start a run, if a shorter gap or
// a fragment of punctuation does, or if a word is not in the run of its first lettered fragment.
func TestARunStartsAtAGapOrAReset(t *testing.T) {
	gptlive.RunParallel(t)
	fragments := []gptlive.Fragment{
		timed(" a", 0, 0),
		timed(" b", 200+1999, 2400),  // 1,999 ms after a's end: the same run
		timed(".", 9000, 4800),       // punctuation: never a run's start
		timed(" c", 2399+2000, 7200), // 2,000 ms after b's end: a new run
		timed(" d", 100, 9600),       // below c's start: a reset, a new run
	}
	runs := gptlive.DeliveryRule.Runs(fragments, gptlive.TranscriptWords(fragments))
	want := []gptlive.Run{{First: 0, Words: []int{0, 1}}, {First: 3, Words: []int{2}}, {First: 4, Words: []int{3}}}
	if fmt.Sprint(runs) != fmt.Sprint(want) {
		t.Fatalf("runs %v, want %v", runs, want)
	}
}

// TestATimelineResetMakesItsFragmentAndEveryLaterOneUnknown fails if a fragment whose start_ms is
// below the start_ms of the fragment before it that has one, punctuation included, is not the
// session's timeline reset (D15); if a fragment with no start_ms takes part in the comparison; or
// if a word that holds a fragment at or after the reset is not unknown, or one before it is.
func TestATimelineResetMakesItsFragmentAndEveryLaterOneUnknown(t *testing.T) {
	gptlive.RunParallel(t)
	fragments := []gptlive.Fragment{
		timed(" a", 1000, 0),
		timed(".", 1200, 2400),                    // continues a; its start_ms counts
		{Text: " b", EventID: "event_b", N: 4800}, // no times: compared with nothing
		timed(" c", 1100, 7200),                   // below "."'s 1200: the reset
		timed(" d", 5000, 9600),                   // after the reset, though its start_ms rises
	}
	if got := gptlive.Reset(fragments); got != 3 {
		t.Fatalf("reset at fragment %d, want 3", got)
	}
	if got := gptlive.Reset(fragments[:3]); got != -1 {
		t.Fatalf("the stream before the reset reset at fragment %d, want none", got)
	}
	words := gptlive.TranscriptWords(fragments)
	var got []string
	for i := range words {
		got = append(got, gptlive.Invalid(fragments, &words[i], gptlive.Reset(fragments)))
	}
	want := []string{"", gptlive.UnknownIncomplete, gptlive.UnknownReset, gptlive.UnknownReset}
	if !slices.Equal(got, want) {
		t.Fatalf("words %v unknown for %q, want %q", words, got, want)
	}
	rising := slices.Clone(fragments)
	rising[3] = timed(" c", 1300, 7200)
	if got := gptlive.Reset(rising); got != -1 {
		t.Fatalf("control: a timeline that only rises reset at fragment %d", got)
	}
}

// TestAWordHoldingAFragmentWithNoTimesOrEventIDIsUnknown fails if a word that holds a fragment
// with no start_ms, no end_ms or no event_id, its punctuation included, is not unknown (D19), or
// if a word that holds none is.
func TestAWordHoldingAFragmentWithNoTimesOrEventIDIsUnknown(t *testing.T) {
	gptlive.RunParallel(t)
	noID := timed("drops", 200, 2400)
	noID.EventID = ""
	noEnd := timed(",", 600, 7200)
	noEnd.EndMS = nil
	fragments := []gptlive.Fragment{
		timed(" rain", 0, 0),
		noID,                     // continues rain
		timed(" sun", 400, 4800), // its "," has no end_ms
		noEnd,
		timed(" sky", 800, 9600),
	}
	words := gptlive.TranscriptWords(fragments)
	var got []string
	for i := range words {
		got = append(got, gptlive.Invalid(fragments, &words[i], gptlive.Reset(fragments)))
	}
	want := []string{gptlive.UnknownIncomplete, gptlive.UnknownIncomplete, ""}
	if !slices.Equal(got, want) {
		t.Fatalf("words %v unknown for %q, want %q", words, got, want)
	}
}

func frameAt(startMS int64, speech uint64) gptlive.LoudFrame {
	return gptlive.LoudFrame{Span: gptlive.Span{Start: ms(startMS), End: ms(startMS + 20)}, Speech: speech}
}

// TestAnAnchorNeedsQuietBeforeAndAudioWithinItsLead fails if a run whose first text arrives with
// a loud frame in the 300 ms before it, or whose first loud frame after it starts more than 820
// ms later, gets an anchor; if a run whose audio starts within 820 ms does not get A = that
// frame's start less the text's start_ms; or if the anchor is decided before the stream shows
// either.
func TestAnAnchorNeedsQuietBeforeAndAudioWithinItsLead(t *testing.T) {
	gptlive.RunParallel(t)
	first := timed(" a", 1000, ms(5000))
	for _, tc := range []struct {
		name    string
		loud    []gptlive.LoudFrame
		through int64
		want    gptlive.Anchored
		decided bool
	}{
		{"loud 20 ms before the text", []gptlive.LoudFrame{frameAt(4980, 1)}, ms(5000), gptlive.Anchored{Reason: gptlive.NoAnchorLoudBefore}, true},
		{"loud ending 300 ms before the text", []gptlive.LoudFrame{frameAt(4680, 1), frameAt(5200, 1)}, ms(6000), gptlive.Anchored{A: ms(5200 - 1000)}, true},
		{"audio 820 ms after the text", []gptlive.LoudFrame{frameAt(5820, 1)}, ms(6000), gptlive.Anchored{A: ms(5820 - 1000)}, true},
		{"audio 840 ms after the text", []gptlive.LoudFrame{frameAt(5840, 1)}, ms(6000), gptlive.Anchored{Reason: gptlive.NoAnchorTooLate}, true},
		{"no audio yet, the lead not passed", nil, ms(5800), gptlive.Anchored{}, false},
		{"no audio, the lead passed", nil, ms(5900), gptlive.Anchored{Reason: gptlive.NoAnchorTooLate}, true},
	} {
		got, decided := gptlive.DeliveryRule.Anchor(&first, tc.loud, tc.through)
		if got != tc.want || decided != tc.decided {
			t.Errorf("%s: anchor %+v, decided %v; want %+v, %v", tc.name, got, decided, tc.want, tc.decided)
		}
	}
}

// TestAWordsWindowUnitesItsTwoAnchors fails if a word's window is not the union of its onset
// window and its arrival window, with the arrival end bounded by the next word's arrival.
func TestAWordsWindowUnitesItsTwoAnchors(t *testing.T) {
	gptlive.RunParallel(t)
	fragments := []gptlive.Fragment{timed(" a", 1000, ms(3000)), timed(" b", 1200, ms(3100))}
	words := gptlive.TranscriptWords(fragments)
	got, ok := gptlive.DeliveryRule.WordWindow(fragments, words, 0, ms(500))
	// Its start is the lesser of 1000 + 500 - 540 and 3000 - 320, 960 ms; its end the greater
	// of 1200 + 500 + 1340 and the lesser of 3000 + 1860 and 3100 + 1140, 4240 ms.
	if !ok || got != (gptlive.Span{Start: ms(960), End: ms(4240)}) {
		t.Fatalf("window of a: %v, %v; want [960, 4240] ms", got, ok)
	}
	got, ok = gptlive.DeliveryRule.WordWindow(fragments, words, 1, ms(500))
	// The last word has no next word: its end is the greater of 1400 + 500 + 1340 and
	// 3100 + 1860, 4960 ms.
	if !ok || got != (gptlive.Span{Start: ms(1200 + 500 - 540), End: ms(4960)}) {
		t.Fatalf("window of b: %v, %v; want [1160, 4960] ms", got, ok)
	}
}

// TestQuietWaitsForBothAudioAndText fails if H2's release comes before the stream has had 2,000
// ms with no loud frame and no lettered text, off the 20 ms grid, or at all when the stream
// read so far does not reach it.
func TestQuietWaitsForBothAudioAndText(t *testing.T) {
	gptlive.RunParallel(t)
	loud := []gptlive.LoudFrame{frameAt(1000, 1)}
	arrivals := []int64{ms(1500)}
	if got, ok := gptlive.DeliveryRule.Quiet(ms(1010), loud, arrivals, ms(10000)); !ok || got != ms(3500) {
		t.Errorf("quiet after a loud frame ending at 1020 ms and text at 1500 ms: %d, %v; want 3500 ms", got, ok)
	}
	if got, ok := gptlive.DeliveryRule.Quiet(ms(4011), loud, arrivals, ms(10000)); !ok || got != ms(4020) {
		t.Errorf("quiet asked at 4011 ms: %d, %v; want the next boundary, 4020 ms", got, ok)
	}
	if _, ok := gptlive.DeliveryRule.Quiet(ms(1010), loud, arrivals, ms(3480)); ok {
		t.Error("quiet found before the stream read reaches it")
	}
}

// TestGuardFiresOnAudioOutrunningItsText fails if G-b does not fire at the first loud frame
// ending more than 1,860 ms after the latest text before it, fires at one ending 1,860 ms after,
// or fires on audio before any text.
func TestGuardFiresOnAudioOutrunningItsText(t *testing.T) {
	gptlive.RunParallel(t)
	arrivals := []int64{ms(1000)}
	loud := []gptlive.LoudFrame{frameAt(0, 1), frameAt(2840, 1), frameAt(2860, 1)}
	f, ok := gptlive.DeliveryRule.Guard(loud, arrivals, -1)
	if !ok || f.End != ms(2880) {
		t.Fatalf("G-b: %+v, %v; want the frame ending at 2880 ms", f, ok)
	}
	if _, ok := gptlive.DeliveryRule.Guard(loud, arrivals, ms(2880)); ok {
		t.Fatal("G-b fired after its last firing with no frame left")
	}
}

// TestOwnerIsTheOneSpeechInTheWindow fails if a window holding loud frames of one speech is not
// owned by it, one holding two speeches is not ambiguous, or one holding none names a speech.
func TestOwnerIsTheOneSpeechInTheWindow(t *testing.T) {
	gptlive.RunParallel(t)
	loud := []gptlive.LoudFrame{frameAt(0, 1), frameAt(100, 1), frameAt(3000, 2)}
	for _, tc := range []struct {
		window    gptlive.Span
		speech    uint64
		ambiguous bool
	}{
		{gptlive.Span{Start: ms(10), End: ms(200)}, 1, false},
		{gptlive.Span{Start: ms(110), End: ms(3010)}, 0, true},
		{gptlive.Span{Start: ms(120), End: ms(3000)}, 0, false},
	} {
		if speech, ambiguous := gptlive.Owner(tc.window, loud); speech != tc.speech || ambiguous != tc.ambiguous {
			t.Errorf("owner of %v: %d, %v; want %d, %v", tc.window, speech, ambiguous, tc.speech, tc.ambiguous)
		}
	}
}
