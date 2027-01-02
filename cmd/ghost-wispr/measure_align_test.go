package main

import (
	"bytes"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/wake/local"
)

// alignSpeech is n samples of a seeded stand-in for speech: noise through a one-pole low-pass
// of about 1 kHz, in bursts of 150 to 400 ms with pauses of 50 to 300 ms between them.
func alignSpeech(seed uint64, n int) []float64 {
	r := rand.New(rand.NewPCG(seed, 7))
	out := make([]float64, n)
	var low float64
	for i := 0; i < n; {
		burst := local.SampleRate * (150 + r.IntN(250)) / 1000
		for j := 0; j < burst && i < n; j, i = j+1, i+1 {
			low += 0.33 * (r.NormFloat64() - low)
			out[i] = 8000 * low
		}
		i += local.SampleRate * (50 + r.IntN(250)) / 1000
	}
	return out
}

// alignNoise is n samples of seeded white noise of the standard deviation level.
func alignNoise(seed uint64, n int, level float64) []float64 {
	r := rand.New(rand.NewPCG(seed, 11))
	out := make([]float64, n)
	for i := range out {
		out[i] = level * r.NormFloat64()
	}
	return out
}

// alignAdd adds gain times src into dst from sample at, src read at a clock drift parts per
// million fast: dst's sample at+m holds src at m/(1+drift), by linear interpolation.
func alignAdd(dst, src []float64, at int, gain, drift float64) {
	for m := 0; at+m < len(dst); m++ {
		if at+m < 0 {
			continue
		}
		t := float64(m) / (1 + drift*1e-6)
		i := int(t)
		if i+1 >= len(src) {
			break
		}
		frac := t - float64(i)
		dst[at+m] += gain * (src[i]*(1-frac) + src[i+1]*frac)
	}
}

// alignPCM is x as 16-bit samples, clipped.
func alignPCM(x []float64) []int16 {
	out := make([]int16, len(x))
	for i, v := range x {
		out[i] = int16(max(-32768, min(32767, math.Round(v))))
	}
	return out
}

// alignWAV writes x as the WAV name in dir and returns its path.
func alignWAV(t *testing.T, dir, name string, x []float64) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := writeCorpusWAV(path, alignPCM(x)); err != nil {
		t.Fatal(err)
	}
	return path
}

// alignValues is measure align's key=value line as a map, and its verdict line.
func alignValues(t *testing.T, stdout string) (map[string]string, string) {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("stdout %q: want a line of values and a verdict", stdout)
	}
	values := make(map[string]string)
	for _, field := range strings.Fields(lines[0]) {
		key, value, ok := strings.Cut(field, "=")
		if !ok {
			t.Fatalf("field %q of %q is no key=value", field, lines[0])
		}
		values[key] = value
	}
	for _, key := range []string{"offset_ms", "peak", "next_peak", "peak_ratio", "end_offset_ms", "end_peak", "end_next_peak", "end_peak_ratio", "drift_ppm"} {
		if _, ok := values[key]; !ok {
			t.Fatalf("line %q has no %s", lines[0], key)
		}
	}
	return values, lines[1]
}

func alignNumber(t *testing.T, values map[string]string, key string) float64 {
	t.Helper()
	v, err := strconv.ParseFloat(values[key], 64)
	if err != nil {
		t.Fatalf("%s=%q: %v", key, values[key], err)
	}
	return v
}

func runAlign(args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := runMeasureCommand(append([]string{"measure", "align"}, args...), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

// TestMeasureAlignFindsACopyToTheMillisecond fails unless a copy of the source at a quarter of its
// level, under the room's noise, in a longer recording, is found at the test's own delay within
// 1 ms, with the best peak at least twice the next, ALIGNED and exit 0; a source of 60 s or less
// gives the end values of the start and a drift of 0.0. It also fails unless -cut writes the
// recording from the delay less the margin to the source's end plus the margin, sample for sample.
func TestMeasureAlignFindsACopyToTheMillisecond(t *testing.T) {
	runParallel(t)
	dir := t.TempDir()
	source := alignSpeech(1, 6*local.SampleRate)
	recording := alignNoise(2, 20*local.SampleRate, 30)
	const delay = 86914 // 5.432125 s
	alignAdd(recording, source, delay, 0.25, 0)
	src := alignWAV(t, dir, "source.wav", source)
	rec := alignWAV(t, dir, "recording.wav", recording)
	cut := filepath.Join(dir, "cut.wav")
	code, stdout, stderr := runAlign("-source", src, "-recording", rec, "-cut", cut, "-cut-margin", "250ms")
	if code != 0 {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	values, verdict := alignValues(t, stdout)
	if verdict != "ALIGNED" {
		t.Fatalf("verdict %q", verdict)
	}
	if got := alignNumber(t, values, "offset_ms"); math.Abs(got-delay*1000.0/local.SampleRate) > 1 {
		t.Errorf("offset_ms=%v, want %.3f within 1 ms", got, delay*1000.0/local.SampleRate)
	}
	peak, next, ratio := alignNumber(t, values, "peak"), alignNumber(t, values, "next_peak"), alignNumber(t, values, "peak_ratio")
	if ratio < 2 || math.Abs(ratio-peak/next) > 0.01*ratio+0.01 {
		t.Errorf("peak %v, next_peak %v, peak_ratio %v: want a ratio of at least 2 that is peak/next_peak", peak, next, ratio)
	}
	if values["end_offset_ms"] != values["offset_ms"] || values["end_peak"] != values["peak"] || values["drift_ppm"] != "0.0" {
		t.Errorf("a 6 s source: %q; want the end values of the start and drift_ppm=0.0", stdout)
	}
	got, err := local.ReadWAV(cut)
	if err != nil {
		t.Fatal(err)
	}
	margin := local.SampleRate / 4
	want := alignPCM(recording)[delay-margin : delay+len(source)+margin]
	if len(got) != len(want) {
		t.Fatalf("-cut holds %d samples, want %d", len(got), len(want))
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("-cut sample %d is %d, want %d", i, got[i], want[i])
		}
	}
}

// TestMeasureAlignFindsASourceThatStartedBeforeTheRecording fails unless a recording that began
// 2 s into the source gives offset_ms=-2000 within 1 ms, and its labels drop a stretch wholly
// before the recording and clip one that crosses its start.
func TestMeasureAlignFindsASourceThatStartedBeforeTheRecording(t *testing.T) {
	runParallel(t)
	dir := t.TempDir()
	source := alignSpeech(3, 12*local.SampleRate)
	recording := alignNoise(4, 14*local.SampleRate, 30)
	alignAdd(recording, source[2*local.SampleRate:], 0, 0.5, 0)
	labels := filepath.Join(dir, "labels.json")
	writeAlignLabels(t, labels, []handLabel{
		{Speaker: "A", From: 0.5, To: 1.5},
		{Speaker: "B", From: 1.8, To: 4, Control: false},
		{Speaker: "C", From: 4, To: 9, Control: true},
		{Speaker: "D", From: 9.5, To: 11},
		{Speaker: "E", From: 11, To: 11.9},
	})
	out := filepath.Join(dir, "shifted.json")
	code, stdout, stderr := runAlign("-source", alignWAV(t, dir, "source.wav", source), "-recording", alignWAV(t, dir, "recording.wav", recording),
		"-labels", labels, "-labels-out", out)
	if code != 0 {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	values, _ := alignValues(t, stdout)
	if got := alignNumber(t, values, "offset_ms"); math.Abs(got+2000) > 1 {
		t.Errorf("offset_ms=%v, want -2000 within 1 ms", got)
	}
	// A is wholly before the recording: dropped. B crosses its start: clipped to it.
	assertAlignLabels(t, out, []handLabel{
		{Speaker: "B", From: 0, To: 2},
		{Speaker: "C", From: 2, To: 7, Control: true},
		{Speaker: "D", From: 7.5, To: 9},
		{Speaker: "E", From: 9, To: 9.9},
	}, 0.002)
}

// TestMeasureAlignMeasuresDriftAndMapsTheLabelsWithIt fails unless a 100 s source recorded by a
// clock 100 ppm fast, 1.5 s into the recording, gives drift_ppm within 10 ppm of 100 (the two
// windows are about 85 s apart, and a peak blurred by the drift within a window may move a few
// samples), offset_ms within 1 ms of 1500 and end_offset_ms within 2 ms of 1500 plus the drift
// over the source, and unless its labels land at 1.5 s + t·(1 + 100e-6) within 2 ms: at 95 s, the
// drift alone moves a label 9.5 ms.
func TestMeasureAlignMeasuresDriftAndMapsTheLabelsWithIt(t *testing.T) {
	runParallel(t)
	dir := t.TempDir()
	const drift = 100.0
	source := alignSpeech(5, 100*local.SampleRate)
	recording := alignNoise(6, 104*local.SampleRate, 30)
	alignAdd(recording, source, 3*local.SampleRate/2, 0.3, drift)
	stretches := []handLabel{
		{Speaker: "A", From: 0.2, To: 5},
		{Speaker: "B", From: 5, To: 30, Control: true},
		{Speaker: "C", From: 40, To: 60},
		{Speaker: "D", From: 80, To: 95},
	}
	labels := filepath.Join(dir, "labels.json")
	writeAlignLabels(t, labels, stretches)
	out := filepath.Join(dir, "shifted.json")
	code, stdout, stderr := runAlign("-source", alignWAV(t, dir, "source.wav", source), "-recording", alignWAV(t, dir, "recording.wav", recording),
		"-labels", labels, "-labels-out", out)
	if code != 0 {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	values, _ := alignValues(t, stdout)
	if got := alignNumber(t, values, "drift_ppm"); math.Abs(got-drift) > 10 {
		t.Errorf("drift_ppm=%v, want %v within 10", got, drift)
	}
	if got := alignNumber(t, values, "offset_ms"); math.Abs(got-1500) > 1 {
		t.Errorf("offset_ms=%v, want 1500 within 1 ms", got)
	}
	wantEnd := 1500 + 100*1000*drift*1e-6
	if got := alignNumber(t, values, "end_offset_ms"); math.Abs(got-wantEnd) > 2 {
		t.Errorf("end_offset_ms=%v, want %.1f within 2 ms", got, wantEnd)
	}
	for _, key := range []string{"peak_ratio", "end_peak_ratio"} {
		if got := alignNumber(t, values, key); got < 2 {
			t.Errorf("%s=%v, want at least 2", key, got)
		}
	}
	var want []handLabel
	for _, s := range stretches {
		want = append(want, handLabel{Speaker: s.Speaker, From: 1.5 + s.From*(1+drift*1e-6), To: 1.5 + s.To*(1+drift*1e-6), Control: s.Control})
	}
	assertAlignLabels(t, out, want, 0.002)
}

// TestMeasureAlignSaysUnknownUnlessOnePlaceIsClear fails unless each recording in which the
// source has no one clear place gives UNKNOWN, exit 1, and writes neither -labels-out nor -cut:
// a recording of other speech, one of the room alone, one of digital silence, one where the copy
// lies outside -search-from..-search-to, one that holds the copy twice, and one whose echo 60 ms
// after the copy is more than half as strong as it. An echo 30 ms after the copy lies within
// 50 ms of the best peak, so it is no next peak: that recording is ALIGNED.
func TestMeasureAlignSaysUnknownUnlessOnePlaceIsClear(t *testing.T) {
	runParallel(t)
	source := alignSpeech(7, 6*local.SampleRate)
	ms := local.SampleRate / 1000
	for _, tc := range []struct {
		name    string
		build   func() []float64
		extra   []string
		aligned bool
	}{
		{"other speech", func() []float64 {
			rec := alignNoise(8, 20*local.SampleRate, 30)
			alignAdd(rec, alignSpeech(9, 6*local.SampleRate), 5*local.SampleRate, 0.5, 0)
			return rec
		}, nil, false},
		{"the room alone", func() []float64 { return alignNoise(10, 20*local.SampleRate, 30) }, nil, false},
		{"digital silence", func() []float64 { return make([]float64, 20*local.SampleRate) }, nil, false},
		{"the copy outside the searched range", func() []float64 {
			rec := alignNoise(11, 20*local.SampleRate, 30)
			alignAdd(rec, source, 5*local.SampleRate, 0.5, 0)
			return rec
		}, []string{"-search-from", "8s", "-search-to", "13s"}, false},
		{"the copy twice", func() []float64 {
			rec := alignNoise(12, 24*local.SampleRate, 30)
			alignAdd(rec, source, 3*local.SampleRate, 0.5, 0)
			alignAdd(rec, source, 14*local.SampleRate, 0.5, 0)
			return rec
		}, nil, false},
		{"an echo 60 ms after the copy, at 0.6 of it", func() []float64 {
			rec := alignNoise(13, 20*local.SampleRate, 30)
			alignAdd(rec, source, 5*local.SampleRate, 0.5, 0)
			alignAdd(rec, source, 5*local.SampleRate+60*ms, 0.3, 0)
			return rec
		}, nil, false},
		{"an echo 30 ms after the copy, at 0.9 of it", func() []float64 {
			rec := alignNoise(14, 20*local.SampleRate, 30)
			alignAdd(rec, source, 5*local.SampleRate, 0.5, 0)
			alignAdd(rec, source, 5*local.SampleRate+30*ms, 0.45, 0)
			return rec
		}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			labels := filepath.Join(dir, "labels.json")
			writeAlignLabels(t, labels, []handLabel{
				{Speaker: "A", From: 0, To: 1}, {Speaker: "B", From: 1, To: 2},
				{Speaker: "C", From: 2, To: 3, Control: true}, {Speaker: "D", From: 3, To: 5},
			})
			out, cut := filepath.Join(dir, "shifted.json"), filepath.Join(dir, "cut.wav")
			args := append([]string{"-source", alignWAV(t, dir, "source.wav", source), "-recording", alignWAV(t, dir, "recording.wav", tc.build()),
				"-labels", labels, "-labels-out", out, "-cut", cut}, tc.extra...)
			code, stdout, stderr := runAlign(args...)
			values, verdict := alignValues(t, stdout)
			if tc.aligned {
				if code != 0 || verdict != "ALIGNED" {
					t.Fatalf("exit %d, stdout %q, stderr %q; want ALIGNED", code, stdout, stderr)
				}
				if got := alignNumber(t, values, "offset_ms"); math.Abs(got-5000) > 1 {
					t.Errorf("offset_ms=%v, want 5000", got)
				}
				return
			}
			if code != 1 || !strings.HasPrefix(verdict, "UNKNOWN: ") {
				t.Fatalf("exit %d, stdout %q, stderr %q; want UNKNOWN and exit 1", code, stdout, stderr)
			}
			for _, path := range []string{out, cut} {
				if _, err := os.Lstat(path); err == nil {
					t.Errorf("%s was written", path)
				}
			}
			entries, _ := os.ReadDir(dir)
			for _, e := range entries {
				if strings.Contains(e.Name(), ".partial-") {
					t.Errorf("%s is left", e.Name())
				}
			}
		})
	}
}

// TestMeasureAlignRefusesAWrongCommandLine fails unless each command line or input align cannot
// use exits 2, names the trouble, and writes nothing.
func TestMeasureAlignRefusesAWrongCommandLine(t *testing.T) {
	runParallel(t)
	dir := t.TempDir()
	src := alignWAV(t, dir, "source.wav", alignSpeech(15, local.SampleRate))
	rec := alignWAV(t, dir, "recording.wav", alignNoise(16, 2*local.SampleRate, 30))
	exists := filepath.Join(dir, "exists.wav")
	if err := os.WriteFile(exists, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	stereo := filepath.Join(dir, "stereo.wav")
	header := pcmWAVHeader(4, local.SampleRate)
	header[22] = 2 // two channels
	if err := os.WriteFile(stereo, append(header, make([]byte, 8)...), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"no -recording", []string{"-source", src}, "give -source and -recording"},
		{"-labels without -labels-out", []string{"-source", src, "-recording", rec, "-labels", "x.json"}, "together"},
		{"an existing -cut", []string{"-source", src, "-recording", rec, "-cut", exists}, "exists"},
		{"a ratio below 1", []string{"-source", src, "-recording", rec, "-min-ratio", "0.5"}, "-min-ratio"},
		{"a range the wrong way", []string{"-source", src, "-recording", rec, "-search-from", "2s", "-search-to", "1s"}, "after"},
		{"a stereo recording", []string{"-source", src, "-recording", stereo}, "ffmpeg -i"},
		{"a missing source", []string{"-source", filepath.Join(dir, "none.wav"), "-recording", rec}, "none.wav"},
	} {
		code, stdout, stderr := runAlign(tc.args...)
		if code != 2 || stdout != "" || !strings.Contains(stderr, tc.want) {
			t.Errorf("%s: exit %d, stdout %q, stderr %q; want 2, nothing, and %q", tc.name, code, stdout, stderr, tc.want)
		}
	}
	if regexp.MustCompile(`\.partial-`).MatchString(strings.Join(readDirNames(t, dir), " ")) {
		t.Errorf("a partial file is left in %s", dir)
	}
}

func readDirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func writeAlignLabels(t *testing.T, path string, labels []handLabel) {
	t.Helper()
	if err := writeCorpusJSON(path, labels); err != nil {
		t.Fatal(err)
	}
}

// assertAlignLabels fails unless path holds labels that readHandLabels accepts and that match want
// in order, each time within tolerance seconds.
func assertAlignLabels(t *testing.T, path string, want []handLabel, tolerance float64) {
	t.Helper()
	got, err := readHandLabels(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("labels %+v, want %+v", got, want)
	}
	for i := range got {
		if got[i].Speaker != want[i].Speaker || got[i].Control != want[i].Control ||
			math.Abs(got[i].From-want[i].From) > tolerance || math.Abs(got[i].To-want[i].To) > tolerance {
			t.Errorf("label %d: %+v, want %+v within %v s", i, got[i], want[i], tolerance)
		}
	}
}
