package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// readingFixtureUtterance is one utterance of the synthetic corpus: its id, how long it is in
// samples, and its transcript line's words. Every sample of its audio is the one value level, a
// value no other utterance has, so that a test finds it in the clip by that value alone.
type readingFixtureUtterance struct {
	id      string
	samples int
	words   string
}

// writeReadingWAV writes pcm to path as a WAV of rate Hz, mono, 16-bit.
func writeReadingWAV(t *testing.T, path string, pcm []int16, rate int) {
	t.Helper()
	var b bytes.Buffer
	b.Write(pcmWAVHeader(len(pcm), rate))
	for _, s := range pcm {
		_ = binary.Write(&b, binary.LittleEndian, s)
	}
	if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// readingCorpus writes a synthetic LibriSpeech tree under root: for each speaker, its chapters,
// each with its utterances' WAVs and its transcript. It returns each utterance's sample value.
func readingCorpus(t *testing.T, root string, speakers map[string]map[string][]readingFixtureUtterance) map[string]int16 {
	t.Helper()
	values := make(map[string]int16)
	next := int16(1000)
	for speaker, chapters := range speakers {
		for chapter, utterances := range chapters {
			dir := filepath.Join(root, speaker, chapter)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			var transcript strings.Builder
			for _, u := range utterances {
				pcm := make([]int16, u.samples)
				for i := range pcm {
					pcm[i] = next
				}
				values[u.id] = next
				next += 7
				writeReadingWAV(t, filepath.Join(dir, u.id+".wav"), pcm, 16000)
				transcript.WriteString(u.id + " " + u.words + "\n")
			}
			if err := os.WriteFile(filepath.Join(dir, speaker+"-"+chapter+".trans.txt"), []byte(transcript.String()), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	return values
}

// readingFixture is two speakers. With -paragraph-seconds 1 (16000 samples):
//   - 1001's chapter 10 gives two paragraphs: 1001-10-0000..0002 (6000+6000+6000 = 18000; the first
//     two are 12000, short) and 1001-10-0003..0004 (4000+13000); chapter 11's one utterance, 9000,
//     is short at the chapter's end and is skipped; chapter 12 gives 1001-12-0000 (17000 alone);
//   - 2002's chapter 20 gives 2002-20-0000 (16000 exactly, which reaches it), then 2002-20-0001..2
//     (8000+8000).
//
// The chapters are listed here in no order; 9 sorts before 10 numerically, and 1001's chapter 9 has
// no transcript, so it is not a chapter.
func readingFixture(t *testing.T) (string, string, string, map[string]int16) {
	t.Helper()
	root := t.TempDir()
	corpus := filepath.Join(root, "LibriSpeech", "test-clean")
	values := readingCorpus(t, corpus, map[string]map[string][]readingFixtureUtterance{
		"1001": {
			"12": {{"1001-12-0000", 17000, "LAST CHAPTER WORDS"}},
			"10": {
				{"1001-10-0000", 6000, "AMBER LANTERNS DRIFT"},
				{"1001-10-0001", 6000, "ACROSS THE HARBOR"},
				{"1001-10-0002", 6000, "BEFORE DAWN"},
				{"1001-10-0003", 4000, "DON'T WAKE"},
				{"1001-10-0004", 13000, "THE SLEEPING CAT"},
			},
			"11": {{"1001-11-0000", 9000, "TOO SHORT ALONE"}},
		},
		"2002": {
			"20": {
				{"2002-20-0000", 16000, "COPPER KETTLES WHISTLE"},
				{"2002-20-0001", 8000, "INSIDE NARROW"},
				{"2002-20-0002", 8000, "KITCHENS EVERY MORNING"},
			},
		},
	})
	if err := os.MkdirAll(filepath.Join(corpus, "1001", "9"), 0o755); err != nil {
		t.Fatal(err)
	}
	return root, filepath.Join(corpus, "1001"), filepath.Join(corpus, "2002"), values
}

// readingRun is a run of equal samples in a clip: the value, where it starts, and how long it is.
type readingRun struct {
	value         int16
	start, length int
}

// readingRuns splits pcm into its runs of equal samples.
func readingRuns(pcm []int16) []readingRun {
	var runs []readingRun
	for i, s := range pcm {
		if len(runs) > 0 && runs[len(runs)-1].value == s {
			runs[len(runs)-1].length++
			continue
		}
		runs = append(runs, readingRun{value: s, start: i, length: 1})
	}
	return runs
}

func runReadingClip(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := runMeasureCommand(append([]string{"measure", "reading-clip"}, args...), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

// TestReadingClipAlternatesTheSpeakersAParagraphEach fails unless the clip holds the two speakers'
// paragraphs in turn, speaker A's first, each the shortest run of consecutive utterances of one
// chapter that reaches -paragraph-seconds (a run the chapter's end cuts short skipped), with
// -gap of silence between two; unless reading.txt holds each paragraph's words in order in lower
// case, a line each; and unless manifest.json places each utterance where its samples are.
func TestReadingClipAlternatesTheSpeakersAParagraphEach(t *testing.T) {
	runParallel(t)
	root, a, b, values := readingFixture(t)
	out := filepath.Join(root, "clip")
	code, stdout, stderr := runReadingClip(t, "-out", out, "-paragraphs", "4", "-paragraph-seconds", "1", "-gap", "250ms", a, b)
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	if !strings.Contains(stdout, "4 paragraphs") {
		t.Errorf("stdout %q does not say 4 paragraphs", stdout)
	}
	want := [][]string{
		{"1001-10-0000", "1001-10-0001", "1001-10-0002"},
		{"2002-20-0000"},
		{"1001-10-0003", "1001-10-0004"},
		{"2002-20-0001", "2002-20-0002"},
	}
	const gap = 4000 // 250 ms at 16 kHz
	pcm, err := os.ReadFile(filepath.Join(out, "reading.wav"))
	if err != nil {
		t.Fatal(err)
	}
	samples, err := decodeTestWAV(pcm)
	if err != nil {
		t.Fatal(err)
	}
	runs := readingRuns(samples)
	type place struct{ from, to int }
	found := make(map[string]place)
	var order [][]string
	var current []string
	for i, r := range runs {
		if r.value == 0 {
			if i == 0 || i == len(runs)-1 {
				t.Fatalf("the clip starts or ends with silence: runs %v", runs)
			}
			if r.length != gap {
				t.Errorf("a gap of %d samples at %d, want %d (250 ms)", r.length, r.start, gap)
			}
			order = append(order, current)
			current = nil
			continue
		}
		var id string
		for k, v := range values {
			if v == r.value {
				id = k
			}
		}
		if id == "" {
			t.Fatalf("a run of value %d at %d is no utterance's", r.value, r.start)
		}
		current = append(current, id)
		found[id] = place{r.start, r.start + r.length}
	}
	order = append(order, current)
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("paragraphs in the clip %v, want %v", order, want)
	}

	text, err := os.ReadFile(filepath.Join(out, "reading.txt"))
	if err != nil {
		t.Fatal(err)
	}
	wantText := "amber lanterns drift across the harbor before dawn\ncopper kettles whistle\ndon't wake the sleeping cat\ninside narrow kitchens every morning\n"
	if string(text) != wantText {
		t.Errorf("reading.txt %q, want %q", text, wantText)
	}

	data, err := os.ReadFile(filepath.Join(out, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest readingClipManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.Corpus.Licence != "CC BY 4.0" || !strings.Contains(manifest.Corpus.URL, "openslr.org/12") {
		t.Errorf("manifest corpus %+v does not name LibriSpeech's URL and CC BY 4.0", manifest.Corpus)
	}
	if len(manifest.Paragraphs) != len(want) {
		t.Fatalf("manifest holds %d paragraphs, want %d", len(manifest.Paragraphs), len(want))
	}
	for i, p := range manifest.Paragraphs {
		wantSpeaker := "1001"
		if i%2 == 1 {
			wantSpeaker = "2002"
		}
		if p.Speaker != wantSpeaker {
			t.Errorf("paragraph %d: speaker %s, want %s", i, p.Speaker, wantSpeaker)
		}
		for j, u := range p.Utterances {
			if u.ID != want[i][j] {
				t.Errorf("paragraph %d utterance %d: %s, want %s", i, j, u.ID, want[i][j])
			}
			at := found[u.ID]
			if int(u.From*16000+0.5) != at.from || int(u.To*16000+0.5) != at.to {
				t.Errorf("%s: manifest %.5f-%.5f s, its samples lie at %d-%d", u.ID, u.From, u.To, at.from, at.to)
			}
			if len(u.SHA256) != 64 {
				t.Errorf("%s: sha256 %q", u.ID, u.SHA256)
			}
		}
	}
}

// decodeTestWAV reads a 16 kHz mono 16-bit WAV as the measurements do.
func decodeTestWAV(data []byte) ([]int16, error) {
	var pcm []int16
	if len(data) < 44 {
		return nil, os.ErrInvalid
	}
	if rate := binary.LittleEndian.Uint32(data[24:28]); rate != 16000 {
		return nil, os.ErrInvalid
	}
	for i := 44; i+1 < len(data); i += 2 {
		pcm = append(pcm, int16(binary.LittleEndian.Uint16(data[i:])))
	}
	return pcm, nil
}

// TestReadingClipRefuses fails unless each input the builder cannot build from exits 1 with a
// message that names the trouble, and leaves no -out and no partial directory beside it.
func TestReadingClipRefuses(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, root, a, b string) []string
		want  string
	}{
		{"the same speaker twice", func(t *testing.T, root, a, b string) []string {
			other := filepath.Join(root, "LibriSpeech", "dev-clean", "1001")
			readingCorpus(t, filepath.Dir(other), map[string]map[string][]readingFixtureUtterance{
				"1001": {"30": {{"1001-30-0000", 20000, "SAME READER"}}},
			})
			return []string{a, other}
		}, "both speaker 1001"},
		{"too little speech", func(t *testing.T, root, a, b string) []string {
			return []string{"-paragraphs", "6", a, b}
		}, "speaker 2002"},
		{"a FLAC with no WAV", func(t *testing.T, root, a, b string) []string {
			wav := filepath.Join(b, "20", "2002-20-0001.wav")
			if err := os.Rename(wav, strings.TrimSuffix(wav, ".wav")+".flac"); err != nil {
				t.Fatal(err)
			}
			return []string{a, b}
		}, "ffmpeg"},
		{"a WAV at 44.1 kHz", func(t *testing.T, root, a, b string) []string {
			writeReadingWAV(t, filepath.Join(b, "20", "2002-20-0000.wav"), make([]int16, 16000), 44100)
			return []string{a, b}
		}, "ffmpeg -i"},
		{"an existing -out", func(t *testing.T, root, a, b string) []string {
			if err := os.Mkdir(filepath.Join(root, "clip"), 0o755); err != nil {
				t.Fatal(err)
			}
			return []string{a, b}
		}, "exists"},
		{"an utterance of another chapter", func(t *testing.T, root, a, b string) []string {
			path := filepath.Join(b, "20", "2002-20.trans.txt")
			if err := os.WriteFile(path, []byte("2002-21-0000 WRONG CHAPTER\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			return []string{a, b}
		}, "not of speaker 2002, chapter 20"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, a, b, _ := readingFixture(t)
			args := tc.setup(t, root, a, b)
			out := filepath.Join(root, "clip")
			existed := false
			if _, err := os.Stat(out); err == nil {
				existed = true
			}
			flags := []string{"-out", out, "-paragraphs", "4", "-paragraph-seconds", "1"}
			code, stdout, stderr := runReadingClip(t, append(flags, args...)...)
			if code != 1 || stdout != "" || !strings.Contains(stderr, tc.want) {
				t.Fatalf("exit %d, stdout %q, stderr %q; want 1, nothing, and a message with %q", code, stdout, stderr, tc.want)
			}
			entries, err := os.ReadDir(root)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				if strings.Contains(e.Name(), ".partial-") {
					t.Errorf("a partial directory %s is left", e.Name())
				}
			}
			if !existed {
				if _, err := os.Stat(out); err == nil {
					t.Errorf("-out %s was written", out)
				}
			} else if left, _ := os.ReadDir(out); len(left) != 0 {
				t.Errorf("the existing -out was changed: %v", left)
			}
		})
	}
}

// TestReadingClipRefusesAWrongCommandLine fails unless a command line the builder cannot build
// from exits 2 with its usage, before anything is read.
func TestReadingClipRefusesAWrongCommandLine(t *testing.T) {
	runParallel(t)
	root, a, b, _ := readingFixture(t)
	out := filepath.Join(root, "clip")
	for name, args := range map[string][]string{
		"one speaker":       {"-out", out, a},
		"no -out":           {a, b},
		"one paragraph":     {"-out", out, "-paragraphs", "1", a, b},
		"no seconds":        {"-out", out, "-paragraph-seconds", "0", a, b},
		"a negative gap":    {"-out", out, "-gap", "-1s", a, b},
		"three speakers":    {"-out", out, a, b, a},
		"an unknown flag":   {"-out", out, "-speed", "2", a, b},
		"a flag's no value": {"-out"},
	} {
		code, stdout, stderr := runReadingClip(t, args...)
		if code != 2 || stdout != "" || !strings.Contains(stderr, "reading-clip") {
			t.Errorf("%s: exit %d, stdout %q, stderr %q; want 2 and the usage", name, code, stdout, stderr)
		}
	}
	if _, err := os.Stat(out); err == nil {
		t.Errorf("a wrong command line wrote -out")
	}
}
