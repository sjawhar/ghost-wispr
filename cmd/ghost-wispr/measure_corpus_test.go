package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/wake/local"
)

// The corpus tests build corpora from synthetic WAVs whose samples say where they came from:
// speech is positive, call clips are negative and the builder's silence is 0, and each file's
// samples are noise of its own seed, so a sample out of place shows.

// noisePCM is n samples of seed's own noise, each from 1 to 32000.
func noisePCM(seed, n int) []int16 {
	pcm := make([]int16, n)
	x := uint32(seed)*2654435761 + 1
	for i := range pcm {
		x = x*1664525 + 1013904223
		pcm[i] = int16((x>>17)%32000) + 1
	}
	return pcm
}

// clipPCM is a call clip's samples: seed's noise, negated.
func clipPCM(seed, n int) []int16 {
	pcm := noisePCM(seed, n)
	for i := range pcm {
		pcm[i] = -pcm[i]
	}
	return pcm
}

// clipSeed is the seed of the k'th clip writeTranscriptInputs writes.
func clipSeed(k int) int { return 1000 + k }

// runCorpus runs `ghost-wispr measure corpus ARGS...` as main runs it.
func runCorpus(args ...string) (code int, stdout, stderr string) {
	var out, errs bytes.Buffer
	code = runMeasureCommand(append([]string{"measure", "corpus"}, args...), &out, &errs)
	return code, out.String(), errs.String()
}

// snapshot maps each directory and file under root, by its path from root, to "dir" or to the
// file's bytes, so two snapshots differ when a run wrote, moved or removed anything under root.
func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	entries := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if entry.IsDir() {
			entries[rel] = "dir"
			return nil
		}
		data, err := os.ReadFile(path)
		entries[rel] = string(data)
		return err
	})
	if err != nil {
		t.Fatalf("snapshot %s: %v", root, err)
	}
	return entries
}

// decodeCorpusJSON decodes the JSON file path into v.
func decodeCorpusJSON(t *testing.T, path string, v any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
}

// corpusDirs are a test's directories: in, for its inputs, and outDir, which holds nothing but
// what a run makes there, the corpus out. Their paths have no symbolic link in them, as the paths
// the builder reads its inputs at have none.
type corpusDirs struct{ in, outDir, out string }

func newCorpusDirs(t *testing.T) corpusDirs {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d := corpusDirs{in: filepath.Join(root, "in"), outDir: filepath.Join(root, "out")}
	d.out = filepath.Join(d.outDir, "corpus")
	for _, dir := range []string{d.in, d.outDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

// callSilence is the silence the runbook promises before and after each call: 1 s at 16 kHz.
const callSilence = 16000

// requireRefused fails unless a run exited 1 with want on stderr, left outDir empty, so that it
// wrote no corpus, whole or partial, and left d.in as inputs, an earlier snapshot of it, holds it.
func (d corpusDirs) requireRefused(t *testing.T, inputs map[string]string, code int, stderr, want string) {
	t.Helper()
	if code != 1 || !strings.Contains(stderr, want) {
		t.Fatalf("exit = %d, stderr = %q; want 1 and %q", code, stderr, want)
	}
	entries, err := os.ReadDir(d.outDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("%s holds %d entries (%v) after a refusal; want none", d.outDir, len(entries), err)
	}
	if !maps.Equal(snapshot(t, d.in), inputs) {
		t.Fatal("a refused run changed its inputs")
	}
}

// writeWrongFormat writes dir/name as a 24 kHz WAV, which the measurements cannot read, and
// returns its path.
func writeWrongFormat(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, wav24k(make([]byte, 4800)), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// convertHint is what the refusal of the file path must say: the ffmpeg command that converts it.
func convertHint(path string) string {
	return "ffmpeg -i " + shellWord(path) + " -ar 16000 -ac 1 -sample_fmt s16 OUT.wav"
}

// requireSameSamples fails unless the WAVs got and want hold the same samples.
func requireSameSamples(t *testing.T, got, want string) {
	t.Helper()
	gotPCM, err := local.ReadWAV(got)
	if err != nil {
		t.Fatal(err)
	}
	wantPCM, err := local.ReadWAV(want)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(gotPCM, wantPCM) {
		t.Errorf("%s holds %d samples that are not the %d of %s", got, len(gotPCM), len(wantPCM), want)
	}
}

// requireHours fails unless got is the hours of samples at 16 kHz.
func requireHours(t *testing.T, what string, got float64, samples int) {
	t.Helper()
	if want := float64(samples) / local.SampleRate / 3600; math.Abs(got-want) > 1e-12 {
		t.Errorf("%s = %g h, want %g h (%d samples)", what, got, want, samples)
	}
}

// TestCorpusListenerKeepsEachDirectorysFilesTogetherInOrder fails if the listener corpus does not
// hold each directory of WAV files under its inputs as one stream directory, with that
// directory's files in their sorted order and their samples unchanged, as measure wake -mode
// listener reads a tree (streams); or if its manifest does not give the total hours, each
// stream's hours and files, and the source of each.
func TestCorpusListenerKeepsEachDirectorysFilesTogetherInOrder(t *testing.T) {
	d := newCorpusDirs(t)
	a, sub, b := filepath.Join(d.in, "a"), filepath.Join(d.in, "a", "sub"), filepath.Join(d.in, "b")
	samples := map[string]int{}
	write := func(dir, name string, seed, n int) string {
		writeListenerWAV(t, dir, name, noisePCM(seed, n))
		path := filepath.Join(dir, name)
		samples[path] = n
		return path
	}
	// Sorted, a's files are 1.WAV, 10.wav and 2.wav: written in another order, so the corpus must sort.
	a2, a10, a1 := write(a, "2.wav", 1, 1600), write(a, "10.wav", 2, 2400), write(a, "1.WAV", 3, 800)
	x := write(sub, "x.wav", 4, 1600)
	z, y := write(b, "z.wav", 5, 1600), write(b, "y.wav", 6, 3200)
	if err := os.WriteFile(filepath.Join(a, "notes.txt"), []byte("not audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	want := [][]string{{a1, a10, a2}, {x}, {y, z}}
	wantSources := []string{a, sub, b}
	total := 0
	for _, n := range samples {
		total += n
	}

	code, stdout, stderr := runCorpus("-mode", "listener", "-min-hours", "0.0001", "-out", d.out, a, b)
	if code != 0 {
		t.Fatalf("exit = %d, stdout = %q, stderr = %q; want 0", code, stdout, stderr)
	}

	got, err := streams(d.out)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("the corpus holds %d streams %v; want %d, one for each directory of WAVs: %v", len(got), got, len(want), want)
	}
	for i := range want {
		if len(got[i]) != len(want[i]) {
			t.Fatalf("stream %d holds %v; want the files of %v, in that order", i, got[i], want[i])
		}
		for j := range want[i] {
			requireSameSamples(t, got[i][j], want[i][j])
		}
	}

	var manifest struct {
		Mode    string  `json:"mode"`
		Hours   float64 `json:"hours"`
		Streams []struct {
			Dir    string  `json:"dir"`
			Source string  `json:"source"`
			Hours  float64 `json:"hours"`
			Files  []struct {
				File    string `json:"file"`
				Source  string `json:"source"`
				Samples int    `json:"samples"`
			} `json:"files"`
		} `json:"streams"`
	}
	decodeCorpusJSON(t, filepath.Join(d.out, "manifest.json"), &manifest)
	if manifest.Mode != "listener" || len(manifest.Streams) != len(want) {
		t.Fatalf("manifest has mode %q and %d streams; want listener and %d", manifest.Mode, len(manifest.Streams), len(want))
	}
	requireHours(t, "the manifest's hours", manifest.Hours, total)
	for i, stream := range manifest.Streams {
		if stream.Source != wantSources[i] || filepath.Join(d.out, stream.Dir) != filepath.Dir(got[i][0]) || len(stream.Files) != len(want[i]) {
			t.Fatalf("manifest stream %d = %+v; want source %s, dir %s and the files of %v", i, stream, wantSources[i], filepath.Dir(got[i][0]), want[i])
		}
		streamSamples := 0
		for j, file := range stream.Files {
			if file.Source != want[i][j] || filepath.Join(d.out, file.File) != got[i][j] || file.Samples != samples[want[i][j]] {
				t.Errorf("manifest stream %d file %d = %+v; want %s from %s, %d samples", i, j, file, got[i][j], want[i][j], samples[want[i][j]])
			}
			streamSamples += samples[want[i][j]]
		}
		requireHours(t, fmt.Sprintf("manifest stream %d's hours", i), stream.Hours, streamSamples)
	}
}

// TestCorpusListenerRefusesTooLittleSpeech fails if the listener corpus is built from less speech
// than -min-hours, or if its refusal writes anything.
func TestCorpusListenerRefusesTooLittleSpeech(t *testing.T) {
	d := newCorpusDirs(t)
	a := filepath.Join(d.in, "a")
	writeListenerWAV(t, a, "1.wav", noisePCM(1, 1600))
	writeListenerWAV(t, a, "2.wav", noisePCM(2, 1600))
	inputs := snapshot(t, d.in)

	// 0.2 s of speech, and 0.001 h is 3.6 s.
	code, _, stderr := runCorpus("-mode", "listener", "-min-hours", "0.001", "-out", d.out, a)

	d.requireRefused(t, inputs, code, stderr, "fewer than -min-hours 0.001")
}

// TestCorpusListenerRefusesAnotherFormat fails if the listener corpus takes a WAV that is not
// 16 kHz mono 16-bit PCM, anywhere in its inputs, or if the refusal does not name the file and the
// ffmpeg command that converts it, or writes anything.
func TestCorpusListenerRefusesAnotherFormat(t *testing.T) {
	d := newCorpusDirs(t)
	a, b := filepath.Join(d.in, "a"), filepath.Join(d.in, "b")
	writeListenerWAV(t, a, "1.wav", noisePCM(1, 1600))
	writeListenerWAV(t, b, "1.wav", noisePCM(2, 1600))
	bad := writeWrongFormat(t, b, "2.wav")
	inputs := snapshot(t, d.in)

	code, _, stderr := runCorpus("-mode", "listener", "-min-hours", "0", "-out", d.out, a, b)

	d.requireRefused(t, inputs, code, stderr, bad)
	if !strings.Contains(stderr, convertHint(bad)) {
		t.Fatalf("stderr = %q; want the conversion %q", stderr, convertHint(bad))
	}
}

// TestCorpusRefusesAnOutputThatExistsOrLiesInAnInput fails if the builder puts the corpus inside
// one of its inputs, which would change that input, or writes into a directory that exists.
func TestCorpusRefusesAnOutputThatExistsOrLiesInAnInput(t *testing.T) {
	d := newCorpusDirs(t)
	a := filepath.Join(d.in, "a")
	writeListenerWAV(t, a, "1.wav", noisePCM(1, 1600))
	inputs := snapshot(t, d.in)

	code, _, stderr := runCorpus("-mode", "listener", "-min-hours", "0", "-out", filepath.Join(a, "corpus"), a)
	d.requireRefused(t, inputs, code, stderr, "lies in the input")

	if err := os.Mkdir(d.out, 0o755); err != nil {
		t.Fatal(err)
	}
	code, _, stderr = runCorpus("-mode", "listener", "-min-hours", "0", "-out", d.out, a)
	if code != 1 || !strings.Contains(stderr, "exists") {
		t.Fatalf("exit = %d, stderr = %q; want 1 and that -out exists", code, stderr)
	}
	if entries, err := os.ReadDir(d.out); err != nil || len(entries) != 0 {
		t.Fatalf("the existing -out holds %d entries (%v); want it left empty", len(entries), err)
	}
	if entries, err := os.ReadDir(d.outDir); err != nil || len(entries) != 1 {
		t.Fatalf("%s holds %d entries (%v); want only the existing -out", d.outDir, len(entries), err)
	}
}

// TestCorpusListenerRefusesAnInputWithNoWAV fails if the listener corpus quietly leaves out an
// input directory that holds no WAV file, or writes anything when it refuses it.
func TestCorpusListenerRefusesAnInputWithNoWAV(t *testing.T) {
	d := newCorpusDirs(t)
	a, b := filepath.Join(d.in, "a"), filepath.Join(d.in, "b")
	writeListenerWAV(t, a, "1.wav", noisePCM(1, 1600))
	if err := os.MkdirAll(b, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b, "notes.txt"), []byte("not audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	inputs := snapshot(t, d.in)

	code, _, stderr := runCorpus("-mode", "listener", "-min-hours", "0", "-out", d.out, a, b)

	d.requireRefused(t, inputs, code, stderr, b+" holds no WAV file")
}

// setCorpusChecked makes f run in each build of the test once the build has checked its inputs,
// and before it writes anything: where another process could change an input or -out.
func setCorpusChecked(t *testing.T, f func()) {
	t.Helper()
	before := corpusChecked
	corpusChecked = f
	t.Cleanup(func() { corpusChecked = before })
}

// TestCorpusRefusesAnInputChangedAfterItsCheck fails if a build writes an input that changed
// after the build checked it, even one that keeps its length; or puts a transcript corpus in place
// after a clip changed, even a clip that no call holds, since the build chose the calls' clips
// from all of them; or leaves anything at -out when it refuses.
func TestCorpusRefusesAnInputChangedAfterItsCheck(t *testing.T) {
	for _, tc := range []struct {
		name, mode, input, file string
	}{
		{"listener speech", "listener", "background", "01.wav"},
		{"transcript background", "transcript", "background", "01.wav"},
		{"transcript clip a call holds", "transcript", "clips", "000.wav"},
		// Of the 201 clips, the 200 calls hold the first 200: the k'th call holds clip k*201/200.
		{"transcript clip no call holds", "transcript", "clips", "200.wav"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newCorpusDirs(t)
			bg, clips := writeTranscriptInputs(t, d.in, []int{16000, 16000}, callClipLengths(transcriptMinimumCalls+1, 300))
			dir := filepath.Join(d.in, tc.input)
			changed := filepath.Join(dir, tc.file)
			checked, err := local.ReadWAV(changed)
			if err != nil {
				t.Fatal(err)
			}
			ran := false
			setCorpusChecked(t, func() {
				// The same number of samples, others than the build checked.
				writeListenerWAV(t, dir, tc.file, noisePCM(99, len(checked)))
				ran = true
			})
			args := []string{"-mode", "listener", "-min-hours", "0", "-out", d.out, bg}
			if tc.mode == "transcript" {
				args = []string{"-mode", "transcript", "-background", bg, "-clips", clips, "-min-hours", "0", "-out", d.out}
			}

			code, _, stderr := runCorpus(args...)

			if !ran {
				t.Fatal("the build never ran corpusChecked between its check and its write")
			}
			if want := changed + " changed while the corpus was built"; code != 1 || !strings.Contains(stderr, want) {
				t.Fatalf("exit = %d, stderr = %q; want 1 and %q", code, stderr, want)
			}
			if entries, err := os.ReadDir(d.outDir); err != nil || len(entries) != 0 {
				t.Fatalf("%s holds %d entries (%v) after the refusal; want none", d.outDir, len(entries), err)
			}
		})
	}
}

// TestCorpusTranscriptRefusesASentencesFileChangedAfterItsCheck fails if a build writes a
// transcript corpus after a sentences file changed between the build's check and its write (Sol's
// review of #257 at b9e27e8a): a file of no sentences becomes one whose sentence holds call 0's
// point, which the build placed by the file it checked, so call 0 would go inside it.
func TestCorpusTranscriptRefusesASentencesFileChangedAfterItsCheck(t *testing.T) {
	d := newCorpusDirs(t)
	bg, clips := writeTranscriptInputs(t, d.in, []int{20100}, callClipLengths(transcriptMinimumCalls, 300))
	changed := filepath.Join(bg, "00.sentences.json")
	ran := false
	setCorpusChecked(t, func() {
		if err := os.WriteFile(changed, []byte(`[[0.003125, 0.009375]]`), 0o600); err != nil {
			t.Fatal(err)
		}
		ran = true
	})

	code, _, stderr := runCorpus("-mode", "transcript", "-background", bg, "-clips", clips, "-min-hours", "0", "-out", d.out)

	if !ran {
		t.Fatal("the build never ran corpusChecked between its check and its write")
	}
	if want := changed + " changed while the corpus was built"; code != 1 || !strings.Contains(stderr, want) {
		t.Fatalf("exit = %d, stderr = %q; want 1 and %q", code, stderr, want)
	}
	if entries, err := os.ReadDir(d.outDir); err != nil || len(entries) != 0 {
		t.Fatalf("%s holds %d entries (%v) after the refusal; want none", d.outDir, len(entries), err)
	}
}

// TestCorpusTranscriptKeepsCallsWhoseEvenPointsCoincide fails if a background with no sentences
// that main's builder builds is refused (Sol's review of #257 at b9e27e8a): in a one-sample
// background every call's even point is sample 0, and main puts them all there. Only calls that a
// sentence brings to one sample are refused.
func TestCorpusTranscriptKeepsCallsWhoseEvenPointsCoincide(t *testing.T) {
	runParallel(t)
	d := newCorpusDirs(t)
	bg, clips := writeTranscriptInputs(t, d.in, []int{1}, callClipLengths(transcriptMinimumCalls, 300))

	makeTranscriptCorpus(t, d.out, bg, clips, "-min-hours", "0")

	for k, at := range callInsertionPoints(t, d.out) {
		if at != 0 {
			t.Fatalf("call %d went before background sample %d, want 0, with every other call", k, at)
		}
	}
}

// TestCorpusLeavesADirectoryThatAppearsAtOutAsItWas fails if a build puts its corpus in place of
// an empty directory that appeared at -out after the build found -out absent, as rename(2) does,
// or leaves its partial directory behind when it refuses.
func TestCorpusLeavesADirectoryThatAppearsAtOutAsItWas(t *testing.T) {
	d := newCorpusDirs(t)
	a := filepath.Join(d.in, "a")
	writeListenerWAV(t, a, "1.wav", noisePCM(1, 1600))
	var before os.FileInfo
	setCorpusChecked(t, func() {
		if err := os.Mkdir(d.out, 0o755); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(d.out)
		if err != nil {
			t.Fatal(err)
		}
		before = info
	})

	code, _, stderr := runCorpus("-mode", "listener", "-min-hours", "0", "-out", d.out, a)

	if before == nil {
		t.Fatal("the build never ran corpusChecked between its check and its write")
	}
	if code != 1 || !strings.Contains(stderr, "appeared while the corpus was built") {
		t.Fatalf("exit = %d, stderr = %q; want 1 and that -out appeared during the build", code, stderr)
	}
	after, err := os.Stat(d.out)
	if err != nil || !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) || after.Mode() != before.Mode() {
		t.Fatalf("-out after the build = %v (%v); want the directory that appeared, as it was: %v", after, err, before)
	}
	if entries, err := os.ReadDir(d.out); err != nil || len(entries) != 0 {
		t.Fatalf("-out holds %d entries (%v); want it left empty", len(entries), err)
	}
	if entries, err := os.ReadDir(d.outDir); err != nil || len(entries) != 1 {
		t.Fatalf("%s holds %d entries (%v); want only -out, and no partial corpus", d.outDir, len(entries), err)
	}
}

// setCorpusFileSamples makes each WAV of a transcript corpus at most n samples long for the test.
func setCorpusFileSamples(t *testing.T, n int) {
	t.Helper()
	before := corpusFileSamples
	corpusFileSamples = n
	t.Cleanup(func() { corpusFileSamples = before })
}

// writeTranscriptInputs writes background speech files of the given lengths, in/background/00.wav,
// 01.wav and so on, the i'th of seed i+1, each with a sentences file that names no sentence, and
// call clips of the given lengths, in/clips/000.wav and so on, the k'th of clipSeed(k); it returns
// the two directories.
func writeTranscriptInputs(t *testing.T, in string, background, clips []int) (backgroundDir, clipsDir string) {
	t.Helper()
	backgroundDir, clipsDir = filepath.Join(in, "background"), filepath.Join(in, "clips")
	for i, n := range background {
		writeListenerWAV(t, backgroundDir, fmt.Sprintf("%02d.wav", i), noisePCM(i+1, n))
		writeSentences(t, filepath.Join(backgroundDir, fmt.Sprintf("%02d.wav", i)), nil)
	}
	for k, n := range clips {
		writeListenerWAV(t, clipsDir, fmt.Sprintf("%03d.wav", k), clipPCM(clipSeed(k), n))
	}
	return backgroundDir, clipsDir
}

// writeSentences writes the sentences file of the background WAV wav (corpusSentencesPath): the
// spans of its sentences, given in samples, as seconds.
func writeSentences(t *testing.T, wav string, spans [][2]int) {
	t.Helper()
	seconds := make([][2]float64, 0, len(spans))
	for _, span := range spans {
		seconds = append(seconds, [2]float64{float64(span[0]) / local.SampleRate, float64(span[1]) / local.SampleRate})
	}
	data, err := json.Marshal(seconds)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(strings.TrimSuffix(wav, filepath.Ext(wav))+".sentences.json", data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// callClipLengths is the lengths of n call clips, from base samples up and varied, so that a clip
// out of place shows.
func callClipLengths(n, base int) []int {
	lengths := make([]int, n)
	for k := range lengths {
		lengths[k] = base + k%13*10
	}
	return lengths
}

// backgroundPCM is the background writeTranscriptInputs writes for lengths, as one timeline.
func backgroundPCM(lengths []int) []int16 {
	var pcm []int16
	for i, n := range lengths {
		pcm = append(pcm, noisePCM(i+1, n)...)
	}
	return pcm
}

// corpusTimeline is the transcript corpus out as measure wake -mode transcript streams it: every
// WAV under out in sorted path order (transcriptAudioFiles), one after the other; and the length of
// each file.
func corpusTimeline(t *testing.T, out string) (timeline []int16, lengths []int) {
	t.Helper()
	files, err := transcriptAudioFiles(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		pcm, err := local.ReadWAV(file)
		if err != nil {
			t.Fatal(err)
		}
		timeline = append(timeline, pcm...)
		lengths = append(lengths, len(pcm))
	}
	return timeline, lengths
}

// sampleAt is the timeline's sample at seconds.
func sampleAt(seconds float64) int { return int(math.Round(seconds * local.SampleRate)) }

// corpusCalls reads out/calls.json, a JSON array of calls, and returns each call's span as sample
// indices of the timeline.
func corpusCalls(t *testing.T, out string) [][2]int {
	t.Helper()
	var calls []expectedCall
	decodeCorpusJSON(t, filepath.Join(out, "calls.json"), &calls)
	spans := make([][2]int, len(calls))
	for k, call := range calls {
		spans[k] = [2]int{sampleAt(call.From), sampleAt(call.To)}
	}
	return spans
}

// makeTranscriptCorpus runs the transcript builder on background and clips with args, and fails
// the test unless it succeeds.
func makeTranscriptCorpus(t *testing.T, out, background, clips string, args ...string) {
	t.Helper()
	args = append([]string{"-mode", "transcript", "-background", background, "-clips", clips, "-min-hours", "0.0001", "-out", out}, args...)
	if code, stdout, stderr := runCorpus(args...); code != 0 {
		t.Fatalf("exit = %d, stdout = %q, stderr = %q; want 0", code, stdout, stderr)
	}
}

// TestCorpusTranscriptCallsHoldTheirClipsAcrossFiles fails if, in the timeline that a transcript
// corpus's WAVs make in sorted path order, the span calls.json gives a call does not hold that
// call's clip exactly, sample for sample, when the timeline spans several files and each call
// crosses from one file into the next.
func TestCorpusTranscriptCallsHoldTheirClipsAcrossFiles(t *testing.T) {
	if runInOwnProcess(t) {
		return
	}
	const fileSamples = 30001
	setCorpusFileSamples(t, fileSamples)
	d := newCorpusDirs(t)
	// Each clip is longer than a file, so each call crosses at least one boundary between files.
	clipLengths := callClipLengths(transcriptMinimumCalls, fileSamples+1)
	bg, clips := writeTranscriptInputs(t, d.in, []int{16000, 24000, 8000}, clipLengths)

	makeTranscriptCorpus(t, d.out, bg, clips)

	timeline, lengths := corpusTimeline(t, d.out)
	if len(lengths) < 2 {
		t.Fatalf("the corpus is %d file(s); the test needs several", len(lengths))
	}
	for i, n := range lengths {
		if n > fileSamples || (i < len(lengths)-1 && n != fileSamples) {
			t.Fatalf("file %d of %d holds %d samples; want %d in each but the last, and at most that in the last", i, len(lengths), n, fileSamples)
		}
	}
	spans := corpusCalls(t, d.out)
	if len(spans) != len(clipLengths) {
		t.Fatalf("calls.json holds %d calls; want %d", len(spans), len(clipLengths))
	}
	for k, span := range spans {
		from, to := span[0], span[1]
		if from < 0 || to > len(timeline) || !slices.Equal(timeline[from:to], clipPCM(clipSeed(k), clipLengths[k])) {
			t.Errorf("call %d, samples %d to %d of %d, is not clip %d's %d samples", k, from, to, len(timeline), k, clipLengths[k])
		}
		if from/fileSamples == (to-1)/fileSamples {
			t.Errorf("call %d lies in one file; the test needs each call to cross files", k)
		}
	}
}

// TestCorpusTranscriptInsertsCallsEvenlyBetweenSilences fails if a transcript corpus lays a call
// over the background instead of inserting it, leaves out a call's silence before or after it,
// puts a call inside another, or does not spread the calls evenly through the background.
func TestCorpusTranscriptInsertsCallsEvenlyBetweenSilences(t *testing.T) {
	runParallel(t)
	d := newCorpusDirs(t)
	background, clipLengths := []int{16000, 24000, 8000}, callClipLengths(transcriptMinimumCalls, 300)
	bg, clips := writeTranscriptInputs(t, d.in, background, clipLengths)

	makeTranscriptCorpus(t, d.out, bg, clips)

	timeline, _ := corpusTimeline(t, d.out)
	spans := corpusCalls(t, d.out)
	if len(spans) != len(clipLengths) {
		t.Fatalf("calls.json holds %d calls; want %d", len(spans), len(clipLengths))
	}
	nonzero := func(v int16) bool { return v != 0 }
	var rest []int16 // the timeline without its calls and their silences
	var at []int     // where in the background each call went
	next := 0
	for k, span := range spans {
		from, to := span[0], span[1]
		if from-callSilence < next || to+callSilence > len(timeline) {
			t.Fatalf("call %d, samples %d to %d, with its silence overlaps the call before it or ends after the timeline's %d samples", k, from, to, len(timeline))
		}
		if slices.ContainsFunc(timeline[from-callSilence:from], nonzero) || slices.ContainsFunc(timeline[to:to+callSilence], nonzero) {
			t.Errorf("call %d, samples %d to %d, has no %d samples of silence before and after it", k, from, to, callSilence)
		}
		rest = append(rest, timeline[next:from-callSilence]...)
		at = append(at, len(rest))
		next = to + callSilence
	}
	rest = append(rest, timeline[next:]...)
	if want := backgroundPCM(background); !slices.Equal(rest, want) {
		t.Fatalf("the timeline less its calls and their silences is %d samples that are not the background's %d: a call was laid over the background, not inserted", len(rest), len(want))
	}
	gaps := []int{at[0]}
	for k := 1; k < len(at); k++ {
		gaps = append(gaps, at[k]-at[k-1])
	}
	gaps = append(gaps, len(rest)-at[len(at)-1])
	if slices.Max(gaps)-slices.Min(gaps) > 1 {
		t.Fatalf("the stretches of background around the calls are %v samples long; want the calls spread evenly", gaps)
	}
}

// callInsertionPoints are where in the background each call of the transcript corpus out went:
// the background sample before which the builder inserted it, from calls.json and the silences.
func callInsertionPoints(t *testing.T, out string) []int {
	t.Helper()
	spans := corpusCalls(t, out)
	at := make([]int, len(spans))
	inserted := 0 // the samples of the calls before, with their silences
	for k, span := range spans {
		at[k] = span[0] - callSilence - inserted
		inserted += 2*callSilence + span[1] - span[0]
	}
	return at
}

// TestCorpusTranscriptPutsNoCallInsideASentence fails if a call goes inside a sentence of the
// background, as call 155 of the office Pi's run of 2026-12-08 went into "I mostly elicit into
// | The... A good spec for security of a messaging app.", and Deepgram joined the two into one
// result in which the name opened no sentence (dispatch://INFRA-7461). Each call goes where its
// even share of the background ends, unless a sentence its file's sentences file names holds that
// point; then it goes at that sentence's nearer end. The background is 201 shares of 1600 samples,
// in two files: a sentence holds the point of every third call nearer its start, and of every
// third call from the second nearer its end, unless it would cross the files' boundary.
func TestCorpusTranscriptPutsNoCallInsideASentence(t *testing.T) {
	runParallel(t)
	const share = 1600
	lengths := []int{100 * share, 101 * share}
	d := newCorpusDirs(t)
	bg, clips := writeTranscriptInputs(t, d.in, lengths, callClipLengths(transcriptMinimumCalls, 300))
	want := make([]int, transcriptMinimumCalls)
	var sentences [][2]int         // in the background's samples
	perFile := make([][][2]int, 2) // in each file's own
	moved := 0
	for k := range want {
		point := (k + 1) * share
		want[k] = point
		file, start := 0, 0
		if point >= lengths[0] {
			file, start = 1, lengths[0]
		}
		var span [2]int
		var to int
		switch k % 3 {
		case 0:
			span, to = [2]int{point - 300, point + 500}, point-300
		case 1:
			span, to = [2]int{point - 500, point + 200}, point+200
		default:
			continue
		}
		if span[0] < start || span[1] > start+lengths[file] {
			continue
		}
		want[k], moved = to, moved+1
		sentences = append(sentences, span)
		perFile[file] = append(perFile[file], [2]int{span[0] - start, span[1] - start})
	}
	for file := range lengths {
		writeSentences(t, filepath.Join(bg, fmt.Sprintf("%02d.wav", file)), perFile[file])
	}

	makeTranscriptCorpus(t, d.out, bg, clips)

	got := callInsertionPoints(t, d.out)
	if moved < 120 || !slices.Equal(got, want) {
		t.Fatalf("the calls went before background samples %v; want %v (%d moved out of a sentence)", got, want, moved)
	}
	for k, at := range got {
		for _, s := range sentences {
			if s[0] < at && at < s[1] {
				t.Errorf("call %d went before background sample %d, inside the sentence %v", k, at, s)
			}
		}
	}
}

// TestCorpusTranscriptRefusesWhatHidesTheSentences fails if a transcript corpus is built when the
// builder cannot tell where the background's sentences are, or when two calls would go at one
// point: a background WAV with no sentences file, a sentences file that is no list of spans
// (three numbers, a top-level null, a null time: Sol's review of #257 at 7b2b27a5), a sentence
// that ends before it starts, starts before its file or reaches past its end, by seconds as
// written and not as rounded to samples, and one sentence long enough to hold the points of two
// calls. Each is refused before anything is written.
func TestCorpusTranscriptRefusesWhatHidesTheSentences(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name  string
		build func(t *testing.T, in string) (args []string, want string)
	}{
		{"no sentences file", func(t *testing.T, in string) ([]string, string) {
			bg, clips := writeTranscriptInputs(t, in, []int{16000, 16000}, callClipLengths(transcriptMinimumCalls, 300))
			missing := filepath.Join(bg, "01.sentences.json")
			if err := os.Remove(missing); err != nil {
				t.Fatal(err)
			}
			return []string{"-background", bg, "-clips", clips}, "has no sentences file " + missing
		}},
		{"a sentences file that is no list of spans", func(t *testing.T, in string) ([]string, string) {
			bg, clips := writeTranscriptInputs(t, in, []int{16000}, callClipLengths(transcriptMinimumCalls, 300))
			if err := os.WriteFile(filepath.Join(bg, "00.sentences.json"), []byte(`[[0.1, 0.2, 0.3]]`), 0o600); err != nil {
				t.Fatal(err)
			}
			return []string{"-background", bg, "-clips", clips}, filepath.Join(bg, "00.sentences.json")
		}},
		{"a sentences file that is null", func(t *testing.T, in string) ([]string, string) {
			bg, clips := writeTranscriptInputs(t, in, []int{20100}, callClipLengths(transcriptMinimumCalls, 300))
			if err := os.WriteFile(filepath.Join(bg, "00.sentences.json"), []byte(`null`), 0o600); err != nil {
				t.Fatal(err)
			}
			return []string{"-background", bg, "-clips", clips}, filepath.Join(bg, "00.sentences.json")
		}},
		{"a sentence with a null time", func(t *testing.T, in string) ([]string, string) {
			bg, clips := writeTranscriptInputs(t, in, []int{20100}, callClipLengths(transcriptMinimumCalls, 300))
			if err := os.WriteFile(filepath.Join(bg, "00.sentences.json"), []byte(`[[null, 0.003]]`), 0o600); err != nil {
				t.Fatal(err)
			}
			return []string{"-background", bg, "-clips", clips}, filepath.Join(bg, "00.sentences.json")
		}},
		{"a sentence that starts a hundredth of a millisecond before its file", func(t *testing.T, in string) ([]string, string) {
			bg, clips := writeTranscriptInputs(t, in, []int{20100}, callClipLengths(transcriptMinimumCalls, 300))
			if err := os.WriteFile(filepath.Join(bg, "00.sentences.json"), []byte(`[[-0.00001, 0.003]]`), 0o600); err != nil {
				t.Fatal(err)
			}
			return []string{"-background", bg, "-clips", clips}, "starts before its file"
		}},
		{"a sentence that ends a hundredth of a millisecond past its file", func(t *testing.T, in string) ([]string, string) {
			bg, clips := writeTranscriptInputs(t, in, []int{20100}, callClipLengths(transcriptMinimumCalls, 300))
			if err := os.WriteFile(filepath.Join(bg, "00.sentences.json"), []byte(`[[1.25, 1.25626]]`), 0o600); err != nil {
				t.Fatal(err)
			}
			return []string{"-background", bg, "-clips", clips}, "past its end"
		}},
		{"a sentence that ends past its file by less than a float64 holds", func(t *testing.T, in string) ([]string, string) {
			// 1.25625000000000001 s decodes to the float64 of 1.25625 s, the file's end (Sol's
			// review of #257 at a7c765bf); as written it is past it.
			bg, clips := writeTranscriptInputs(t, in, []int{20100}, callClipLengths(transcriptMinimumCalls, 300))
			if err := os.WriteFile(filepath.Join(bg, "00.sentences.json"), []byte(`[[1.25, 1.25625000000000001]]`), 0o600); err != nil {
				t.Fatal(err)
			}
			return []string{"-background", bg, "-clips", clips}, "past its end"
		}},
		{"a sentence that ends a million orders past its file", func(t *testing.T, in string) ([]string, string) {
			bg, clips := writeTranscriptInputs(t, in, []int{20100}, callClipLengths(transcriptMinimumCalls, 300))
			if err := os.WriteFile(filepath.Join(bg, "00.sentences.json"), []byte(`[[0.001, 1e1000001]]`), 0o600); err != nil {
				t.Fatal(err)
			}
			return []string{"-background", bg, "-clips", clips}, "past its end"
		}},
		{"a sentence that starts a million orders before its file", func(t *testing.T, in string) ([]string, string) {
			bg, clips := writeTranscriptInputs(t, in, []int{20100}, callClipLengths(transcriptMinimumCalls, 300))
			if err := os.WriteFile(filepath.Join(bg, "00.sentences.json"), []byte(`[[-1e1000001, 0.003]]`), 0o600); err != nil {
				t.Fatal(err)
			}
			return []string{"-background", bg, "-clips", clips}, "starts before its file"
		}},
		{"a sentence that ends before it starts, by a millionth exponent", func(t *testing.T, in string) ([]string, string) {
			bg, clips := writeTranscriptInputs(t, in, []int{20100}, callClipLengths(transcriptMinimumCalls, 300))
			if err := os.WriteFile(filepath.Join(bg, "00.sentences.json"), []byte(`[[2e-1000001, 1e-1000001]]`), 0o600); err != nil {
				t.Fatal(err)
			}
			return []string{"-background", bg, "-clips", clips}, "ends before it starts"
		}},
		{"a sentence that ends before it starts", func(t *testing.T, in string) ([]string, string) {
			bg, clips := writeTranscriptInputs(t, in, []int{16000}, callClipLengths(transcriptMinimumCalls, 300))
			writeSentences(t, filepath.Join(bg, "00.wav"), [][2]int{{8000, 4000}})
			return []string{"-background", bg, "-clips", clips}, "ends before it starts"
		}},
		{"a sentence past its file", func(t *testing.T, in string) ([]string, string) {
			bg, clips := writeTranscriptInputs(t, in, []int{16000}, callClipLengths(transcriptMinimumCalls, 300))
			writeSentences(t, filepath.Join(bg, "00.wav"), [][2]int{{12000, 17600}})
			return []string{"-background", bg, "-clips", clips}, "past its end"
		}},
		{"one sentence for two calls", func(t *testing.T, in string) ([]string, string) {
			// 201 shares of 100 samples: the sentence holds the points of calls 9 to 12, and the
			// nearer end of calls 9 (at 1000) and 10 (at 1100) is its start.
			bg, clips := writeTranscriptInputs(t, in, []int{20100}, callClipLengths(transcriptMinimumCalls, 300))
			writeSentences(t, filepath.Join(bg, "00.wav"), [][2]int{{950, 1400}})
			return []string{"-background", bg, "-clips", clips}, "both go before background sample 950"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newCorpusDirs(t)
			args, want := tc.build(t, d.in)
			inputs := snapshot(t, d.in)

			code, _, stderr := runCorpus(append([]string{"-mode", "transcript", "-min-hours", "0", "-out", d.out}, args...)...)

			d.requireRefused(t, inputs, code, stderr, want)
		})
	}
}

// TestCorpusTranscriptMovesACallOutOfASentenceThatEndsBetweenSamples fails if a call goes
// strictly inside a sentence whose times fall between two samples (Sol's reviews of #257 at
// 7b2b27a5 and a7c765bf): the background is 201 shares of 100 samples, and call 0's point, sample
// 100 (6.25 ms), lies inside 6.225 ms to 9.375 ms, inside 3.125 ms to 6.275 ms, and inside 3.125
// ms to 6.2500000000000001 ms, which decodes to the float64 of 6.25 ms. Rounding the sentence's
// times, to the nearest sample or to a float64, put it on the point, and the call stayed there.
// The sentence's samples must hold its whole span as written: the point goes to the sentence's
// nearer end, the sample before its start (99, 6.1875 ms) or the one after its end (101, 6.3125
// ms). A time that is a sample's own keeps it: a sentence that ends at 6.25 ms leaves the call at
// sample 100. Overlapping sentences are one: the second case's sentence, given again as two that
// overlap, moves the call the same way.
func TestCorpusTranscriptMovesACallOutOfASentenceThatEndsBetweenSamples(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name      string
		sentences string
		want      int
	}{
		{"a start between samples", `[[0.006225, 0.009375]]`, 99},
		{"an end between samples", `[[0.003125, 0.006275]]`, 101},
		{"an end between samples, in two overlapping sentences", `[[0.004, 0.006275], [0.003125, 0.005]]`, 101},
		{"an end past a sample by less than a float64 holds", `[[0.003125, 0.0062500000000000001]]`, 101},
		{"an end on the sample, the control", `[[0.003125, 0.00625]]`, 100},
		// Sol's review of #257 at b9e27e8a: exponents no big.Rat takes are valid JSON numbers.
		{"a start with an exponent past a million", `[[1e-1000001, 0.0062500000000000001]]`, 101},
		{"a start with an exponent of a thousand, the control", `[[1e-1000, 0.0062500000000000001]]`, 101},
		{"times in exponent form", `[[3.125E-3, 6.275e-3]]`, 101},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newCorpusDirs(t)
			bg, clips := writeTranscriptInputs(t, d.in, []int{20100}, callClipLengths(transcriptMinimumCalls, 300))
			if err := os.WriteFile(filepath.Join(bg, "00.sentences.json"), []byte(tc.sentences), 0o600); err != nil {
				t.Fatal(err)
			}

			makeTranscriptCorpus(t, d.out, bg, clips, "-min-hours", "0")

			got := callInsertionPoints(t, d.out)
			if got[0] != tc.want || got[1] != 200 {
				t.Fatalf("calls 0 and 1 went before background samples %d and %d, want %d, out of the sentence %s, and 200", got[0], got[1], tc.want, tc.sentences)
			}
		})
	}
}

// TestCorpusTranscriptTakesASentenceOfNoLength fails if a sentence whose start and end are the
// same time is refused, or moves a call (Sol's review of #257 at 7ae74c43): it holds no point
// strictly inside it, so the corpus is the one a file of no sentences gives. The sentences lie on
// call 0's point (6.25 ms, sample 100), and between two samples (3.1251 ms).
func TestCorpusTranscriptTakesASentenceOfNoLength(t *testing.T) {
	runParallel(t)
	build := func(sentences string) string {
		d := newCorpusDirs(t)
		bg, clips := writeTranscriptInputs(t, d.in, []int{20100}, callClipLengths(transcriptMinimumCalls, 300))
		if err := os.WriteFile(filepath.Join(bg, "00.sentences.json"), []byte(sentences), 0o600); err != nil {
			t.Fatal(err)
		}
		makeTranscriptCorpus(t, d.out, bg, clips, "-min-hours", "0")
		data, err := os.ReadFile(filepath.Join(d.out, "calls.json"))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if none, zero := build(`[]`), build(`[[0.00625, 0.00625], [0.0031251, 0.0031251]]`); zero != none {
		t.Fatalf("sentences of no length gave calls.json\n%.300s\nwant the one of no sentences\n%.300s", zero, none)
	}
}

// TestCorpusTranscriptManifestStartsEachBackgroundFileAtItsFirstSample fails if manifest.json
// places a background file where a call and its silences go, not where the file's first sample is
// (Sol's review of #257 at 7b2b27a5): a sentence that starts at a file's start moves a call there,
// so the call and its silences come before the file's first sample. At the corpus's start, the
// file's first sample comes after call 0, a 1-sample clip, and its silences, at corpus sample
// 32,001. At a later file's start, the second of two 10,050-sample files, after the 100 calls
// before it and call 100, moved there by a sentence from its start to 12.5 ms.
func TestCorpusTranscriptManifestStartsEachBackgroundFileAtItsFirstSample(t *testing.T) {
	runParallel(t)
	t.Run("the corpus's start", func(t *testing.T) {
		d := newCorpusDirs(t)
		lengths := callClipLengths(transcriptMinimumCalls, 300)
		lengths[0] = 1
		bg, clips := writeTranscriptInputs(t, d.in, []int{20100}, lengths)
		writeSentences(t, filepath.Join(bg, "00.wav"), [][2]int{{0, 200}})

		makeTranscriptCorpus(t, d.out, bg, clips, "-min-hours", "0")

		var manifest transcriptManifest
		decodeCorpusJSON(t, filepath.Join(d.out, "manifest.json"), &manifest)
		if at := callInsertionPoints(t, d.out)[0]; at != 0 || manifest.Background[0].From != corpusSeconds(2*callSilence+1) {
			t.Fatalf("call 0 went before background sample %d and the background starts at %g s, want sample 0 and %g s",
				at, manifest.Background[0].From, corpusSeconds(2*callSilence+1))
		}
	})
	t.Run("a later file's start", func(t *testing.T) {
		d := newCorpusDirs(t)
		lengths := callClipLengths(transcriptMinimumCalls, 300)
		bg, clips := writeTranscriptInputs(t, d.in, []int{10050, 10050}, lengths)
		writeSentences(t, filepath.Join(bg, "01.wav"), [][2]int{{0, 200}})

		makeTranscriptCorpus(t, d.out, bg, clips, "-min-hours", "0")

		var manifest transcriptManifest
		decodeCorpusJSON(t, filepath.Join(d.out, "manifest.json"), &manifest)
		before := 0 // the samples inserted before the second file's first sample: calls 0 to 100
		for k := 0; k <= 100; k++ {
			before += 2*callSilence + lengths[k]
		}
		at := callInsertionPoints(t, d.out)
		if at[100] != 10050 || at[101] != 10250 || manifest.Background[1].From != corpusSeconds(10050+before) {
			t.Fatalf("calls 100 and 101 went before background samples %d and %d and the second file starts at %g s, want 10050, 10250 and %g s",
				at[100], at[101], manifest.Background[1].From, corpusSeconds(10050+before))
		}
	})
}

// TestCorpusTranscriptWritesCallsTheMeasurementReads fails if measure wake -mode transcript's own
// reader (readExpectedCalls) refuses the calls.json of a corpus built with the default -calls, the
// fewest calls the builder takes, or if a call it reads does not hold its clip.
func TestCorpusTranscriptWritesCallsTheMeasurementReads(t *testing.T) {
	runParallel(t)
	d := newCorpusDirs(t)
	clipLengths := callClipLengths(transcriptMinimumCalls, 80)
	bg, clips := writeTranscriptInputs(t, d.in, []int{16000, 16000, 16000}, clipLengths)

	makeTranscriptCorpus(t, d.out, bg, clips)

	calls, err := readExpectedCalls(filepath.Join(d.out, "calls.json"))
	if err != nil || len(calls) != len(clipLengths) {
		t.Fatalf("readExpectedCalls = %d calls, %v; want %d and no error", len(calls), err, len(clipLengths))
	}
	timeline, _ := corpusTimeline(t, d.out)
	for k, call := range calls {
		from, to := sampleAt(call.From), sampleAt(call.To)
		if to > len(timeline) || !slices.Equal(timeline[from:to], clipPCM(clipSeed(k), clipLengths[k])) {
			t.Errorf("call %d, samples %d to %d of %d, is not clip %d", k, from, to, len(timeline), k)
		}
	}
}

// TestCorpusTranscriptManifestSaysWhichClipWentWhere fails if a transcript corpus's manifest does
// not name, for each call, the clip it holds, its span as calls.json gives it, and the background
// file and the point in it where it was inserted; or if a clip goes into two calls.
func TestCorpusTranscriptManifestSaysWhichClipWentWhere(t *testing.T) {
	runParallel(t)
	d := newCorpusDirs(t)
	background := []int{16000, 24000, 8000}
	bg, clips := writeTranscriptInputs(t, d.in, background, callClipLengths(350, 300))

	makeTranscriptCorpus(t, d.out, bg, clips)

	var manifest struct {
		Mode  string `json:"mode"`
		Calls []struct {
			Clip       string  `json:"clip"`
			From       float64 `json:"from"`
			To         float64 `json:"to"`
			InsertedIn string  `json:"inserted_in"`
			InsertedAt float64 `json:"inserted_at"`
		} `json:"calls"`
	}
	decodeCorpusJSON(t, filepath.Join(d.out, "manifest.json"), &manifest)
	spans := corpusCalls(t, d.out)
	timeline, _ := corpusTimeline(t, d.out)
	if n := transcriptMinimumCalls; manifest.Mode != "transcript" || len(manifest.Calls) != n || len(spans) != n {
		t.Fatalf("manifest has mode %q and %d calls, calls.json %d; want transcript and %d each", manifest.Mode, len(manifest.Calls), len(spans), n)
	}
	used := map[string]bool{}
	inserted := 0 // the samples of the calls before, with their silences
	for k, call := range manifest.Calls {
		if filepath.Dir(call.Clip) != clips || used[call.Clip] {
			t.Errorf("call %d names the clip %s; want a clip of %s that no other call holds", k, call.Clip, clips)
		}
		used[call.Clip] = true
		clip, err := local.ReadWAV(call.Clip)
		if err != nil {
			t.Fatal(err)
		}
		from, to := sampleAt(call.From), sampleAt(call.To)
		if [2]int{from, to} != spans[k] {
			t.Errorf("manifest call %d spans samples %d to %d, calls.json %v", k, from, to, spans[k])
		}
		if to > len(timeline) || !slices.Equal(timeline[from:to], clip) {
			t.Errorf("call %d, samples %d to %d, is not the clip %s the manifest names", k, from, to, call.Clip)
		}
		at := from - callSilence - inserted // where in the background it went
		inserted += 2*callSilence + len(clip)
		file, start := 0, 0
		for file < len(background)-1 && at >= start+background[file] {
			start += background[file]
			file++
		}
		if want := filepath.Join(bg, fmt.Sprintf("%02d.wav", file)); call.InsertedIn != want || sampleAt(call.InsertedAt) != at-start {
			t.Errorf("call %d was inserted in %s at %g s; want %s at sample %d", k, call.InsertedIn, call.InsertedAt, want, at-start)
		}
	}
}

// TestCorpusTranscriptIsTheSameForTheSameInputs fails if two builds of a transcript corpus from
// the same inputs differ in any byte.
func TestCorpusTranscriptIsTheSameForTheSameInputs(t *testing.T) {
	runParallel(t)
	d := newCorpusDirs(t)
	bg, clips := writeTranscriptInputs(t, d.in, []int{16000, 8000}, callClipLengths(transcriptMinimumCalls+1, 300))
	again := filepath.Join(d.outDir, "again")

	makeTranscriptCorpus(t, d.out, bg, clips)
	makeTranscriptCorpus(t, again, bg, clips)

	if !maps.Equal(snapshot(t, d.out), snapshot(t, again)) {
		t.Fatal("two builds from the same inputs differ")
	}
}

// TestCorpusTranscriptRefusesWithoutWriting fails if the transcript builder takes fewer clips
// than -calls, less background than -min-hours, a WAV of another format among the background or
// the clips, an empty clip, a background with no speech at all, or clips inside the background,
// or if a refusal writes anything.
func TestCorpusTranscriptRefusesWithoutWriting(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name  string
		build func(t *testing.T, in string) (args []string, want string)
	}{
		{"fewer clips than calls", func(t *testing.T, in string) ([]string, string) {
			bg, clips := writeTranscriptInputs(t, in, []int{16000}, callClipLengths(transcriptMinimumCalls-1, 300))
			return []string{"-background", bg, "-clips", clips}, fmt.Sprintf("fewer than -calls %d", transcriptMinimumCalls)
		}},
		{"too little background", func(t *testing.T, in string) ([]string, string) {
			// 1 s of background, and 0.001 h is 3.6 s.
			bg, clips := writeTranscriptInputs(t, in, []int{16000}, callClipLengths(transcriptMinimumCalls, 300))
			return []string{"-background", bg, "-clips", clips, "-min-hours", "0.001"}, "fewer than -min-hours 0.001"
		}},
		{"background of another format", func(t *testing.T, in string) ([]string, string) {
			bg, clips := writeTranscriptInputs(t, in, []int{16000}, callClipLengths(transcriptMinimumCalls, 300))
			return []string{"-background", bg, "-clips", clips}, convertHint(writeWrongFormat(t, bg, "01.wav"))
		}},
		{"clip of another format", func(t *testing.T, in string) ([]string, string) {
			bg, clips := writeTranscriptInputs(t, in, []int{16000}, callClipLengths(transcriptMinimumCalls, 300))
			return []string{"-background", bg, "-clips", clips}, convertHint(writeWrongFormat(t, clips, "003.wav"))
		}},
		{"empty clip", func(t *testing.T, in string) ([]string, string) {
			clipLengths := callClipLengths(transcriptMinimumCalls, 300)
			clipLengths[1] = 0
			bg, clips := writeTranscriptInputs(t, in, []int{16000}, clipLengths)
			return []string{"-background", bg, "-clips", clips}, filepath.Join(clips, "001.wav") + " holds no audio"
		}},
		{"background with no speech", func(t *testing.T, in string) ([]string, string) {
			bg, clips := writeTranscriptInputs(t, in, []int{0, 0}, callClipLengths(transcriptMinimumCalls, 300))
			return []string{"-background", bg, "-clips", clips, "-min-hours", "0"}, "holds no speech"
		}},
		{"clips inside the background", func(t *testing.T, in string) ([]string, string) {
			bg, _ := writeTranscriptInputs(t, in, []int{16000}, nil)
			clips := filepath.Join(bg, "calls")
			for k := range transcriptMinimumCalls {
				writeListenerWAV(t, clips, fmt.Sprintf("%03d.wav", k), clipPCM(clipSeed(k), 300))
			}
			return []string{"-background", bg, "-clips", clips}, "overlap"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newCorpusDirs(t)
			args, want := tc.build(t, d.in)
			inputs := snapshot(t, d.in)

			code, _, stderr := runCorpus(append([]string{"-mode", "transcript", "-min-hours", "0.0001", "-out", d.out}, args...)...)

			d.requireRefused(t, inputs, code, stderr, want)
		})
	}
}

// TestCorpusLeavesItsInputsAsTheyWere fails if building either corpus writes, moves or removes
// anything among its inputs.
func TestCorpusLeavesItsInputsAsTheyWere(t *testing.T) {
	runParallel(t)
	d := newCorpusDirs(t)
	speech := filepath.Join(d.in, "speech")
	writeListenerWAV(t, speech, "1.wav", noisePCM(1, 1600))
	writeListenerWAV(t, filepath.Join(speech, "sub"), "1.wav", noisePCM(2, 1600))
	bg, clips := writeTranscriptInputs(t, d.in, []int{16000}, callClipLengths(transcriptMinimumCalls, 300))
	inputs := snapshot(t, d.in)

	if code, _, stderr := runCorpus("-mode", "listener", "-min-hours", "0", "-out", filepath.Join(d.outDir, "listener"), speech); code != 0 {
		t.Fatalf("listener: exit = %d, stderr = %q; want 0", code, stderr)
	}
	makeTranscriptCorpus(t, filepath.Join(d.outDir, "transcript"), bg, clips)

	if !maps.Equal(snapshot(t, d.in), inputs) {
		t.Fatal("building the corpora changed their inputs")
	}
}

// TestMeasureCorpusRefusesUsageErrors fails if a command line the builder cannot build from does
// not exit 2 with its reason and the usage, or writes anything.
func TestMeasureCorpusRefusesUsageErrors(t *testing.T) {
	d := newCorpusDirs(t)
	a := filepath.Join(d.in, "a")
	writeListenerWAV(t, a, "1.wav", noisePCM(1, 1600))
	bg, clips := writeTranscriptInputs(t, d.in, []int{16000}, []int{300})
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"no mode", []string{"-out", d.out, a}, `-mode ""`},
		{"another mode", []string{"-mode", "both", "-out", d.out, a}, `-mode "both"`},
		{"no out", []string{"-mode", "listener", a}, "-out"},
		{"listener without speech", []string{"-mode", "listener", "-out", d.out}, "SPEECH_DIR"},
		{"listener with clips", []string{"-mode", "listener", "-clips", clips, "-out", d.out, a}, "-mode listener takes no -clips"},
		{"listener with calls", []string{"-mode", "listener", "-calls", "200", "-out", d.out, a}, "-mode listener takes no -calls"},
		{"transcript without clips", []string{"-mode", "transcript", "-background", bg, "-out", d.out}, "-clips"},
		{"transcript with speech", []string{"-mode", "transcript", "-background", bg, "-clips", clips, "-out", d.out, a}, "SPEECH_DIR"},
		{"no calls", []string{"-mode", "transcript", "-background", bg, "-clips", clips, "-calls", "0", "-out", d.out}, "-calls 0"},
		// measure wake -mode transcript refuses a calls.json of fewer calls (readExpectedCalls).
		{"fewer calls than the measurement reads", []string{"-mode", "transcript", "-background", bg, "-clips", clips, "-calls", fmt.Sprint(transcriptMinimumCalls - 1), "-out", d.out},
			fmt.Sprintf("-calls %d: give %d or more", transcriptMinimumCalls-1, transcriptMinimumCalls)},
		{"negative hours", []string{"-mode", "listener", "-min-hours", "-1", "-out", d.out, a}, "-min-hours -1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, _, stderr := runCorpus(tc.args...)

			if code != 2 || !strings.Contains(stderr, "measure corpus: ") || !strings.Contains(stderr, tc.want) || !strings.Contains(stderr, "ghost-wispr measure corpus -mode listener") {
				t.Fatalf("exit = %d, stderr = %q; want 2, %q and the usage", code, stderr, tc.want)
			}
			if entries, err := os.ReadDir(d.outDir); err != nil || len(entries) != 0 {
				t.Fatalf("%s holds %d entries (%v) after a usage error; want none", d.outDir, len(entries), err)
			}
		})
	}
}

// TestCorpusLeavesNoOutputWhenItCannotSyncOutsDirectory fails if a build puts its corpus in place
// and then fails to make that durable, leaving -out behind a failed run: here -out's directory
// may be written and searched but not read, so it cannot be opened to sync the rename.
func TestCorpusLeavesNoOutputWhenItCannotSyncOutsDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens a directory it may not read")
	}
	d := newCorpusDirs(t)
	a := filepath.Join(d.in, "a")
	writeListenerWAV(t, a, "1.wav", noisePCM(1, 1600))
	if err := os.Chmod(d.outDir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(d.outDir, 0o755) })

	code, _, stderr := runCorpus("-mode", "listener", "-min-hours", "0", "-out", d.out, a)

	if err := os.Chmod(d.outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if code != 1 || !strings.Contains(stderr, d.outDir) {
		t.Fatalf("exit = %d, stderr = %q; want 1 and the directory it cannot open, %s", code, stderr, d.outDir)
	}
	if entries, err := os.ReadDir(d.outDir); err != nil || len(entries) != 0 {
		t.Fatalf("%s holds %d entries (%v) after the failure; want neither -out nor a partial corpus", d.outDir, len(entries), err)
	}
}

// TestCorpusRemovesItsOutputWhenTheRenamesSyncFails fails if a build whose corpus is in place
// exits 1 with it left there when the sync that makes the rename durable fails.
func TestCorpusRemovesItsOutputWhenTheRenamesSyncFails(t *testing.T) {
	d := newCorpusDirs(t)
	a := filepath.Join(d.in, "a")
	writeListenerWAV(t, a, "1.wav", noisePCM(1, 1600))
	synced := false
	before := corpusSync
	corpusSync = func(f *os.File) error {
		if f.Name() == d.outDir {
			if _, err := os.Stat(d.out); err != nil {
				t.Errorf("-out's directory synced before -out was in place: %v", err)
			}
			synced = true
			return fmt.Errorf("injected sync failure")
		}
		return before(f)
	}
	t.Cleanup(func() { corpusSync = before })

	code, _, stderr := runCorpus("-mode", "listener", "-min-hours", "0", "-out", d.out, a)

	if !synced {
		t.Fatal("the build never synced -out's directory")
	}
	if code != 1 || !strings.Contains(stderr, "injected sync failure") {
		t.Fatalf("exit = %d, stderr = %q; want 1 and the sync's failure", code, stderr)
	}
	if entries, err := os.ReadDir(d.outDir); err != nil || len(entries) != 0 {
		t.Fatalf("%s holds %d entries (%v) after the failure; want neither -out nor a partial corpus", d.outDir, len(entries), err)
	}
}

// TestCorpusReadsInputsGivenThroughASymbolicLink fails if either corpus finds no WAV in an input
// directory given as a symbolic link to it, which a directory walk does not follow.
func TestCorpusReadsInputsGivenThroughASymbolicLink(t *testing.T) {
	runParallel(t)
	link := func(t *testing.T, target, name string) string {
		t.Helper()
		path := filepath.Join(filepath.Dir(target), name)
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		return path
	}
	t.Run("listener", func(t *testing.T) {
		d := newCorpusDirs(t)
		a := filepath.Join(d.in, "a")
		writeListenerWAV(t, a, "1.wav", noisePCM(1, 1600))
		writeListenerWAV(t, a, "2.wav", noisePCM(2, 800))

		code, _, stderr := runCorpus("-mode", "listener", "-min-hours", "0", "-out", d.out, link(t, a, "a-link"))

		if code != 0 {
			t.Fatalf("exit = %d, stderr = %q; want 0", code, stderr)
		}
		if got, err := streams(d.out); err != nil || len(got) != 1 || len(got[0]) != 2 {
			t.Fatalf("the corpus holds %v (%v); want one stream of a's two files", got, err)
		}
	})
	t.Run("transcript", func(t *testing.T) {
		d := newCorpusDirs(t)
		bg, clips := writeTranscriptInputs(t, d.in, []int{16000, 16000}, callClipLengths(transcriptMinimumCalls, 300))

		makeTranscriptCorpus(t, d.out, link(t, bg, "background-link"), link(t, clips, "clips-link"))

		if n := len(corpusCalls(t, d.out)); n != transcriptMinimumCalls {
			t.Fatalf("calls.json holds %d calls; want %d", n, transcriptMinimumCalls)
		}
	})
}

// TestMeasureCorpusHelpGivesTheFewestCalls fails if the builder's help does not say that -calls
// takes no fewer calls than measure wake -mode transcript reads.
func TestMeasureCorpusHelpGivesTheFewestCalls(t *testing.T) {
	code, _, stderr := runCorpus("-h")

	if want := fmt.Sprintf("at least %d, the fewest", transcriptMinimumCalls); code != 2 || !strings.Contains(stderr, want) {
		t.Fatalf("exit = %d, stderr = %q; want 2 and %q", code, stderr, want)
	}
}

// TestMeasureCommandRoutesCorpus fails if `ghost-wispr measure corpus` does not reach the corpus
// builder, or the measure command's usage does not name it.
func TestMeasureCommandRoutesCorpus(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := runMeasureCommand([]string{"measure", "corpus"}, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "measure corpus: ") {
		t.Fatalf("exit = %d, stderr = %q; want 2 and the corpus builder's own usage error", code, stderr.String())
	}

	stderr.Reset()
	if code := runMeasureCommand([]string{"measure"}, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "ghost-wispr measure corpus -mode transcript") {
		t.Fatalf("exit = %d, stderr = %q; want 2 and a usage that names measure corpus", code, stderr.String())
	}
}
