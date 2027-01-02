package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"math"
	"math/bits"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/wake/local"
	"github.com/sjawhar/ghost-wispr/internal/xcorr"
)

const alignUsageLine = `ghost-wispr measure align -source A.wav -recording B.wav [-search-from DUR] [-search-to DUR] [-min-ratio 2] [-labels IN.json -labels-out OUT.json] [-cut OUT.wav [-cut-margin 250ms]]`

const (
	// alignOneWindow is the longest source aligned on one window, with no drift measured: 60 s.
	alignOneWindow = 60 * local.SampleRate
	// alignWindow is the stretch of the source one correlation matches: 8 s, or the whole source
	// when it is shorter. A drift of 100 ppm, the most a sound card's clock is usually off, moves
	// the end of a window 0.8 ms against its start, about the width of speech's correlation peak;
	// a longer window would blur the peak it looks for.
	alignWindow = 8 * local.SampleRate
	// alignEndRegion is where a longer source's two windows are taken: its first 30 s and its last.
	alignEndRegion = 30 * local.SampleRate
	// alignWindowStep is the step between the places a window is chosen from: 0.5 s.
	alignWindowStep = local.SampleRate / 2
	// alignPeakGap is how far from the best peak the next peak must be: 50 ms.
	alignPeakGap = local.SampleRate / 20
	// alignEndSlack and alignMaxDriftPPM bound the search for the end window: around the place the
	// start window's offset puts it, 2 s plus a drift of 1000 ppm (ten times the 100 ppm a sound
	// card's clock is usually within) either way.
	alignEndSlack    = 2 * local.SampleRate
	alignMaxDriftPPM = 1000
)

// alignOptions are measure align's flags.
type alignOptions struct {
	source, recording    string
	searchFrom, searchTo time.Duration
	fromSet, toSet       bool
	minRatio             float64
	labels, labelsOut    string
	cut                  string
	cutMargin            time.Duration
}

// runMeasureAlign finds where a source that was played lies in a recording of it:
//
//	ghost-wispr measure align -source A.wav -recording B.wav [-search-from DUR] [-search-to DUR] [-min-ratio 2] [-labels IN.json -labels-out OUT.json] [-cut OUT.wav [-cut-margin 250ms]]
//
// Both are 16 kHz mono 16-bit WAVs. It prints one line,
//
//	offset_ms=<int> peak=<float> next_peak=<float> peak_ratio=<float> end_offset_ms=<int> end_peak=<float> end_next_peak=<float> end_peak_ratio=<float> drift_ppm=<float>
//
// then ALIGNED (exit 0), or UNKNOWN: and the reason (exit 1) when a match is not clear; a usage
// error, an input it cannot read or an output it cannot write exits 2. offset_ms is the
// recording's time, in ms from its first sample, of the source's first sample: negative when the
// recording began after the source started.
//
// A window of the source, its loudest 8 s (the whole source when it is shorter; for a source of
// more than 60 s, its loudest 8 s of its first 30 s), is cross-correlated with the recording at
// each lag: the lag is where the window's first sample lies in the recording. A lag's height is
// the normalized correlation's size,
//
//	|Σ w[n]·r[n+lag]| / sqrt(Σ w[n]² · Σ r[n+lag]²)
//
// over the n where the window w and the recording r overlap: 1 for a copy at any gain, of either
// polarity, and near 0 for unrelated sound, so loudness never decides the match. The lags searched
// are those where at least half of the window lies in the recording and, with -search-from and
// -search-to, the source's start lies between those times of the recording. A peak is a searched
// lag whose height is at least that of each neighbouring lag that is searched; peak is the highest,
// and next_peak the highest other peak at least 50 ms from it (the sound a room adds to a copy lies
// closer than that). The match is clear when peak_ratio = peak / next_peak is at least -min-ratio
// and the best peak is not at either end of the searched lags (where the true place may lie past
// the end); peak_ratio is inf when every other peak is 0.
//
// A source longer than 60 s is also aligned on the loudest 8 s of its last 30 s, searched within
// 2 s plus 1000 ppm of where the first window's offset puts it, so that drift between the player's
// and the recorder's clocks is measured: drift_ppm is how much longer the recording's copy is than
// the source, in parts per million, from the two windows' offsets (a correlation peak places a
// window's middle); offset_ms and end_offset_ms are the recording's time of the source's first
// and last sample, less the source's time of it. A source of 60 s or less gives
// end_offset_ms = offset_ms, end_* = the first window's values, and drift_ppm = 0.0. Values it did
// not measure are printed as na.
//
// With -labels, it writes -labels-out: each stretch of IN.json (the format measure labels reads, in
// the source's seconds) at the recording's time, offset + t·(1 + drift), stretches wholly outside
// the recording dropped and the rest clipped to it; the result must pass the labels' own checks.
// With -cut, it writes the recording from the source's start less -cut-margin to its end plus
// -cut-margin, clipped to the recording. It writes nothing unless ALIGNED, refuses an output that
// exists, and writes each beside its place and renames it there. Memory: the two inputs' samples
// and FFT blocks of about twice the window, whatever the recording's length.
func runMeasureAlign(args []string, stdout, stderr io.Writer) int {
	var o alignOptions
	flags := flag.NewFlagSet("measure align", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&o.source, "source", "", "16 kHz mono 16-bit WAV that was played")
	flags.StringVar(&o.recording, "recording", "", "16 kHz mono 16-bit WAV that recorded it")
	flags.Func("search-from", "the earliest time of the recording the source's start may lie at (may be negative)", func(s string) error {
		d, err := time.ParseDuration(s)
		o.searchFrom, o.fromSet = d, true
		return err
	})
	flags.Func("search-to", "the latest time of the recording the source's start may lie at", func(s string) error {
		d, err := time.ParseDuration(s)
		o.searchTo, o.toSet = d, true
		return err
	})
	flags.Float64Var(&o.minRatio, "min-ratio", 2, "the least peak / next_peak of a clear match")
	flags.StringVar(&o.labels, "labels", "", "hand labels of the source, in its seconds")
	flags.StringVar(&o.labelsOut, "labels-out", "", "where to write the labels at the recording's time")
	flags.StringVar(&o.cut, "cut", "", "where to write the recording of the source")
	flags.DurationVar(&o.cutMargin, "cut-margin", 250*time.Millisecond, "the recording kept before and after the source in -cut")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	usage := func(format string, a ...any) int {
		_, _ = fmt.Fprintf(stderr, "measure align: "+format+"\nusage: %s\n", append(a, alignUsageLine)...)
		return 2
	}
	switch {
	case o.source == "" || o.recording == "" || flags.NArg() > 0:
		return usage("give -source and -recording, and no other argument")
	case !(o.minRatio >= 1):
		return usage("-min-ratio %g: at least 1", o.minRatio)
	case (o.labels == "") != (o.labelsOut == ""):
		return usage("give -labels and -labels-out together")
	case o.cutMargin < 0:
		return usage("-cut-margin %s: at least 0", o.cutMargin)
	case o.fromSet && o.toSet && o.searchFrom > o.searchTo:
		return usage("-search-from %s is after -search-to %s", o.searchFrom, o.searchTo)
	case o.labelsOut != "" && o.labelsOut == o.cut:
		return usage("-labels-out and -cut are both %s", o.cut)
	}
	for _, out := range []string{o.labelsOut, o.cut} {
		if out == "" {
			continue
		}
		if _, err := os.Lstat(out); !errors.Is(err, fs.ErrNotExist) {
			return usage("%s exists, or cannot be checked: give a path that does not exist", out)
		}
	}
	fail := func(err error) int {
		_, _ = fmt.Fprintf(stderr, "measure align: %v; nothing written\n", err)
		return 2
	}
	src, _, err := readCorpusSource(o.source)
	if err != nil {
		return fail(err)
	}
	rec, _, err := readCorpusSource(o.recording)
	if err != nil {
		return fail(err)
	}
	var labels []handLabel
	if o.labels != "" {
		if labels, err = readHandLabels(o.labels); err != nil {
			return fail(err)
		}
	}

	search := alignRange{fromSet: o.fromSet, toSet: o.toSet}
	if o.fromSet {
		search.from = cutSamples(o.searchFrom)
	}
	if o.toSet {
		search.to = cutSamples(o.searchTo)
	}
	result, reason := alignSource(src, rec, search, o.minRatio)
	printAlign(stdout, result)
	var outputs []alignOutput
	if reason == "" && o.labels != "" {
		mapped := alignLabels(labels, result, len(rec))
		if err := validateHandLabels(mapped); err != nil {
			reason = fmt.Sprintf("the labels at the recording's time: %v", err)
		}
		outputs = append(outputs, alignOutput{o.labelsOut, func(buf *bufio.Writer) error {
			data, err := json.MarshalIndent(mapped, "", "  ")
			if err == nil {
				_, err = buf.Write(append(data, '\n'))
			}
			return err
		}})
	}
	if reason != "" {
		_, _ = fmt.Fprintf(stdout, "UNKNOWN: %s\n", reason)
		return 1
	}
	if o.cut != "" {
		start, end := alignCut(result, len(src), len(rec), cutSamples(o.cutMargin))
		outputs = append(outputs, alignOutput{o.cut, func(buf *bufio.Writer) error {
			if _, err := buf.Write(pcmWAVHeader(end-start, local.SampleRate)); err != nil {
				return err
			}
			return writeSamples(buf, rec[start:end])
		}})
	}
	if err := writeAlignOutputs(outputs); err != nil {
		return fail(err)
	}
	_, _ = fmt.Fprintln(stdout, "ALIGNED")
	return 0
}

// alignPeak is a window's best match in the recording: the lag of the best peak (the recording's
// sample where the window's first sample lies) and its height, and the height and lag of the next
// peak, the highest at least 50 ms from it.
type alignPeak struct {
	lag, nextLag int
	height, next float64
}

// ratio is the best peak's height over the next peak's; +Inf when the next is 0.
func (p alignPeak) ratio() float64 {
	if p.next == 0 {
		return math.Inf(1)
	}
	return p.height / p.next
}

// alignResult is what alignSource measured. offset and endOffset are in samples of the recording,
// drift is the recording's copy's length over the source's, less 1. start is measured whenever
// the first window was correlated (started); end only for a source of more than 60 s (long) whose
// first window's match was clear (ended).
type alignResult struct {
	start, end        alignPeak
	started, ended    bool
	long              bool
	offset, endOffset float64
	drift             float64
}

// alignRange is -search-from and -search-to in samples, where given.
type alignRange struct {
	from, to       int
	fromSet, toSet bool
}

// alignSource aligns src in rec, the source's start limited to search, and returns the reason the
// match is not clear, or "".
func alignSource(src, rec []int16, search alignRange, minRatio float64) (alignResult, string) {
	r := alignResult{long: len(src) > alignOneWindow}
	if len(src) == 0 {
		return r, "the source holds no sample"
	}
	n := min(len(src), alignWindow)
	half := n / 2
	// Lags at which at least n-half of the window's samples lie in the recording.
	lowest, highest := -half, len(rec)-(n-half)
	region := len(src)
	if r.long {
		region = alignEndRegion
	}
	first := alignLoudest(src, n, 0, region-n)
	start := newAlignSearcher(src[first:first+n], rec)
	if start.energy[n] == 0 {
		return r, "the source is silent where its first window is taken"
	}
	lo, hi := lowest, highest
	if search.fromSet {
		lo = max(lo, search.from+first)
	}
	if search.toSet {
		hi = min(hi, search.to+first)
	}
	if lo > hi {
		return r, fmt.Sprintf("no place in the searched range puts half of the source's %.3f s window in the %.3f s recording",
			cutSeconds(n), cutSeconds(len(rec)))
	}
	var reason string
	r.start, reason = start.find(lo, hi, minRatio)
	r.started = true
	if reason != "" {
		return r, reason
	}
	startOffset := float64(r.start.lag - first)
	if !r.long {
		r.end, r.offset, r.endOffset = r.start, startOffset, startOffset
		return r, ""
	}

	last := alignLoudest(src, n, len(src)-alignEndRegion, len(src)-n)
	end := newAlignSearcher(src[last:last+n], rec)
	if end.energy[n] == 0 {
		return r, "the source is silent in its last 30 s, where its last window is taken"
	}
	predicted := r.start.lag + last - first
	slack := alignEndSlack + (last-first)*alignMaxDriftPPM/1_000_000
	lo, hi = max(lowest, predicted-slack), min(highest, predicted+slack)
	if lo > hi {
		return r, fmt.Sprintf("the %.3f s recording ends before the source's last window could lie in it", cutSeconds(len(rec)))
	}
	r.end, reason = end.find(lo, hi, minRatio)
	r.ended = true
	if reason != "" {
		return r, "the source's last window: " + reason
	}
	// Each window's offset is the recording's time less the source's at the window's middle, so
	// the offset grows by the drift from one middle to the other.
	endOffset := float64(r.end.lag - last)
	r.drift = (endOffset - startOffset) / float64(last-first)
	r.offset = startOffset - r.drift*(float64(first)+float64(n-1)/2)
	r.endOffset = r.offset + r.drift*float64(len(src)-1)
	return r, ""
}

// alignLoudest is the start of the loudest stretch of n samples of pcm (the most energy), among
// those that start from from to to, a step of alignWindowStep apart; the first of equals.
func alignLoudest(pcm []int16, n, from, to int) int {
	best, most := from, int64(-1)
	for start := from; start <= to; start += alignWindowStep {
		var energy int64
		for _, v := range pcm[start : start+n] {
			energy += int64(v) * int64(v)
		}
		if energy > most {
			best, most = start, energy
		}
	}
	return best
}

// printAlign prints the line of measure align's values; na for each it did not measure.
func printAlign(w io.Writer, r alignResult) {
	ms := func(samples float64) string { return strconv.Itoa(int(math.Round(samples * 1000 / local.SampleRate))) }
	height := func(h float64) string { return strconv.FormatFloat(h, 'f', 4, 64) }
	ratio := func(p alignPeak) string {
		if p.next == 0 {
			return "inf"
		}
		return strconv.FormatFloat(p.ratio(), 'f', 2, 64)
	}
	offset, peak, next, peakRatio := "na", "na", "na", "na"
	if r.started {
		offset, peak, next, peakRatio = ms(r.offset), height(r.start.height), height(r.start.next), ratio(r.start)
	}
	endOffset, endPeak, endNext, endRatio, drift := "na", "na", "na", "na", "na"
	switch {
	case r.ended:
		endOffset, endPeak, endNext, endRatio = ms(r.endOffset), height(r.end.height), height(r.end.next), ratio(r.end)
		drift = strconv.FormatFloat(r.drift*1e6, 'f', 1, 64)
	case r.started && !r.long:
		endOffset, endPeak, endNext, endRatio, drift = offset, peak, next, peakRatio, "0.0"
	}
	_, _ = fmt.Fprintf(w, "offset_ms=%s peak=%s next_peak=%s peak_ratio=%s end_offset_ms=%s end_peak=%s end_next_peak=%s end_peak_ratio=%s drift_ppm=%s\n",
		offset, peak, next, peakRatio, endOffset, endPeak, endNext, endRatio, drift)
}

// alignLabels is labels, in the source's seconds, at the recording's time: offset + t·(1+drift),
// to the millisecond, dropping a stretch wholly outside the recording of recSamples and clipping
// the rest to it.
func alignLabels(labels []handLabel, r alignResult, recSamples int) []handLabel {
	offset, scale, length := r.offset/local.SampleRate, 1+r.drift, cutSeconds(recSamples)
	milli := func(s float64) float64 { return math.Round(s*1000) / 1000 }
	mapped := []handLabel{}
	for _, label := range labels {
		from := milli(max(offset+label.From*scale, 0))
		to := milli(min(offset+label.To*scale, length))
		if to <= from {
			continue
		}
		mapped = append(mapped, handLabel{Speaker: label.Speaker, From: from, To: to, Control: label.Control})
	}
	return mapped
}

// alignCut is the samples [start, end) of the recording, of recSamples, that hold the source of
// srcSamples with margin samples before and after, clipped to the recording.
func alignCut(r alignResult, srcSamples, recSamples, margin int) (int, int) {
	start := int(math.Round(r.offset)) - margin
	end := int(math.Round(r.offset+float64(srcSamples)*(1+r.drift))) + margin
	return min(max(start, 0), recSamples), min(max(end, 0), recSamples)
}

// alignSearcher correlates one window of the source with the recording.
type alignSearcher struct {
	window []float32
	energy []int64 // energy[k] is the sum of the window's first k samples squared
	rec    []int16
	buf    []float32 // the recording's stretch one correlation reads
	chunk  int       // the lags one correlation computes
}

// newAlignSearcher makes the searcher of window in rec. One correlation computes chunk lags in an
// FFT block of size, the least power of two of at least twice the window (and 2^15): with
// chunk = size - len(window) + 1, xcorr.Correlate takes the window in one block of that size.
func newAlignSearcher(window, rec []int16) *alignSearcher {
	n := len(window)
	s := &alignSearcher{window: make([]float32, n), energy: make([]int64, n+1), rec: rec}
	for i, v := range window {
		s.window[i] = float32(v)
		s.energy[i+1] = s.energy[i] + int64(v)*int64(v)
	}
	size := max(1<<bits.Len(uint(2*n-1)), 1<<15)
	s.chunk = size - n + 1
	return s
}

// each calls fn with each lag from lo to hi, in order, and its height: |Σ w[n]·r[n+lag]| over
// sqrt(Σ w[n]² · Σ r[n+lag]²), the sums over the n where the window w and the recording r
// overlap; 0 where either is silent there. The recording's sum slides from lag to lag in exact
// integers.
func (s *alignSearcher) each(lo, hi int, fn func(lag int, height float64)) {
	n, r := len(s.window), s.rec
	clamp := func(v, top int) int { return min(max(v, 0), top) }
	for first := lo; first <= hi; first += s.chunk {
		last := min(first+s.chunk-1, hi)
		base, top := clamp(first, len(r)), clamp(last+n, len(r))
		var sums []float64
		if base < top {
			s.buf = s.buf[:0]
			for _, v := range r[base:top] {
				s.buf = append(s.buf, float32(v))
			}
			sums = xcorr.Correlate(s.window, s.buf, first-base, last-base)
		}
		var recEnergy int64
		for _, v := range r[clamp(first, len(r)):clamp(first+n, len(r))] {
			recEnergy += int64(v) * int64(v)
		}
		for lag := first; lag <= last; lag++ {
			height := 0.0
			winEnergy := s.energy[clamp(len(r)-lag, n)] - s.energy[clamp(-lag, n)]
			if sums != nil && winEnergy > 0 && recEnergy > 0 {
				height = math.Abs(sums[lag-first]) / math.Sqrt(float64(winEnergy)*float64(recEnergy))
			}
			fn(lag, height)
			if lag >= 0 && lag < len(r) {
				recEnergy -= int64(r[lag]) * int64(r[lag])
			}
			if m := lag + n; m >= 0 && m < len(r) {
				recEnergy += int64(r[m]) * int64(r[m])
			}
		}
	}
}

// find is the window's best match among lags lo to hi, and the reason it is not clear, or "". It
// keeps, for each stretch of 50 ms of lags, its highest peak, so its memory does not grow with the
// range; the next peak is the highest of the stretches wholly 50 ms or more from the best, and of
// the peaks in the others, whose heights it computes again.
func (s *alignSearcher) find(lo, hi int, minRatio float64) (alignPeak, string) {
	type peak struct {
		lag    int
		height float64
	}
	blocks := make([]peak, (hi-lo)/alignPeakGap+1)
	for i := range blocks {
		blocks[i].height = -1
	}
	note := func(lag int, height float64) {
		if b := &blocks[(lag-lo)/alignPeakGap]; height > b.height {
			*b = peak{lag, height}
		}
	}
	var before, beforeThat float64 // the heights of lag-1 and lag-2
	s.each(lo, hi, func(lag int, height float64) {
		if lag > lo && (lag-1 == lo || before >= beforeThat) && before >= height {
			note(lag-1, before)
		}
		beforeThat, before = before, height
	})
	if hi == lo || before >= beforeThat {
		note(hi, before)
	}
	best := blocks[0]
	for _, b := range blocks[1:] {
		if b.height > best.height {
			best = b
		}
	}
	p := alignPeak{lag: best.lag, height: best.height, nextLag: best.lag}

	// The stretches that hold a lag less than 50 ms from the best: every peak in them 50 ms or
	// more from it is a candidate. Their lags' heights are computed again, with a lag more on
	// each side, to find their peaks.
	near := func(lag int) int { return (lag - lo) / alignPeakGap }
	firstNear, lastNear := near(max(lo, best.lag-alignPeakGap+1)), near(min(hi, best.lag+alignPeakGap-1))
	found := false
	candidate := func(lag int, height float64) {
		if !found || height > p.next {
			p.next, p.nextLag, found = height, lag, true
		}
	}
	for i, b := range blocks {
		if (i < firstNear || i > lastNear) && b.height >= 0 {
			candidate(b.lag, b.height)
		}
	}
	from, to := lo+firstNear*alignPeakGap, min(hi, lo+(lastNear+1)*alignPeakGap-1)
	var heights []float64
	first := max(lo, from-1)
	s.each(first, min(hi, to+1), func(_ int, height float64) { heights = append(heights, height) })
	for lag := from; lag <= to; lag++ {
		i := lag - first
		if lag > best.lag-alignPeakGap && lag < best.lag+alignPeakGap {
			continue
		}
		if (lag == lo || heights[i] >= heights[i-1]) && (lag == hi || heights[i] >= heights[i+1]) {
			candidate(lag, heights[i])
		}
	}

	switch {
	case p.height <= 0:
		return p, "the source's window matches nothing in the searched range: the recording is silent there"
	case best.lag == lo || best.lag == hi:
		return p, fmt.Sprintf("the best match, at %.3f s, is at the edge of the searched range: the source may lie past it", cutSeconds(best.lag))
	case !found:
		return p, "no lag of the searched range is 50 ms from the best match: widen the range"
	case p.ratio() < minRatio:
		return p, fmt.Sprintf("the best peak, %.4f at %.3f s, is less than %g times the next, %.4f at %.3f s",
			p.height, cutSeconds(p.lag), minRatio, p.next, cutSeconds(p.nextLag))
	}
	return p, ""
}

// alignOutput is a file measure align writes, and what it writes in it.
type alignOutput struct {
	path  string
	write func(*bufio.Writer) error
}

// writeAlignOutputs writes each output in a new file beside its path, then renames each to its
// path without replacing anything (renameNoReplace). If one fails it removes what it wrote, the
// files already renamed included, so a run that fails leaves no output.
func writeAlignOutputs(outputs []alignOutput) error {
	var temps, placed []string
	undo := func() {
		for _, path := range append(temps, placed...) {
			_ = os.Remove(path)
		}
	}
	for _, o := range outputs {
		f, err := os.CreateTemp(filepath.Dir(o.path), filepath.Base(o.path)+".partial-")
		if err != nil {
			undo()
			return err
		}
		temps = append(temps, f.Name())
		buf := bufio.NewWriterSize(f, 1<<16)
		err = o.write(buf)
		if finishErr := finishCorpusFile(f, buf); err == nil {
			err = finishErr
		}
		if err == nil {
			err = os.Chmod(f.Name(), 0o644)
		}
		if err != nil {
			undo()
			return fmt.Errorf("write %s: %w", o.path, err)
		}
	}
	for i, o := range outputs {
		if err := renameNoReplace(temps[i], o.path); err != nil {
			undo()
			if errors.Is(err, fs.ErrExist) {
				return fmt.Errorf("%s appeared while measure align ran, and was left as it was", o.path)
			}
			return &os.LinkError{Op: "rename", Old: temps[i], New: o.path, Err: err}
		}
		placed = append(placed, o.path)
		temps[i] = ""
	}
	return nil
}
