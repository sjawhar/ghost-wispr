package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/wake/local"
)

// cutBurst is a stretch of tone in a test recording, in seconds.
type cutBurst struct{ from, to float64 }

// phraseTake is a test recording of one person saying the phrase five times
// at rate: room noise throughout, a 440 Hz tone for each phrase, and pauses
// of at least 1.5 s between them. The third phrase has a pause of 0.3 s
// inside it, as "Wispr, start recording" has after its first word. Every
// edge falls on a 20 ms frame.
func phraseTake(rate int) (samples []int16, phrases []cutBurst) {
	tones := []cutBurst{{1.0, 2.0}, {3.5, 4.5}, {6.0, 6.4}, {6.7, 7.4}, {9.0, 10.0}, {11.5, 12.5}}
	samples = make([]int16, 14*rate)
	noise := uint32(1)
	for i := range samples {
		noise = noise*1664525 + 1013904223
		samples[i] = int16(int32(noise>>16)%101 - 50) // about -61 dBFS
	}
	for _, b := range tones {
		for i := int(b.from * float64(rate)); i < int(b.to*float64(rate)); i++ {
			samples[i] = int16(8000 * math.Sin(2*math.Pi*440*float64(i)/float64(rate)))
		}
	}
	return samples, []cutBurst{{1.0, 2.0}, {3.5, 4.5}, {6.0, 7.4}, {9.0, 10.0}, {11.5, 12.5}}
}

// writePCMWAV writes samples as a WAV of 16-bit PCM of channels at rate,
// the channels' samples interleaved.
func writePCMWAV(t *testing.T, path string, rate, channels int, samples []int16) {
	t.Helper()
	data := int16Bytes(samples)
	le := binary.LittleEndian
	header := make([]byte, 44)
	copy(header, "RIFF")
	le.PutUint32(header[4:], uint32(36+len(data)))
	copy(header[8:], "WAVEfmt ")
	le.PutUint32(header[16:], 16)
	le.PutUint16(header[20:], 1)
	le.PutUint16(header[22:], uint16(channels))
	le.PutUint32(header[24:], uint32(rate))
	le.PutUint32(header[28:], uint32(2*channels*rate))
	le.PutUint16(header[32:], uint16(2*channels))
	le.PutUint16(header[34:], 16)
	copy(header[36:], "data")
	le.PutUint32(header[40:], uint32(len(data)))
	if err := os.WriteFile(path, append(header, data...), 0o644); err != nil {
		t.Fatal(err)
	}
}

// runCutPhrases runs ghost-wispr measure cut-phrases with args, through the
// measure command's router, and returns its exit status, stdout and stderr.
func runCutPhrases(args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := runMeasureCommand(append([]string{"measure", "cut-phrases"}, args...), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

// expectNothingWritten fails the test unless out does not exist.
func expectNothingWritten(t *testing.T, out, why string) {
	t.Helper()
	if entries, err := os.ReadDir(out); !errors.Is(err, os.ErrNotExist) {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("%s, the cutter left %s (%v) holding %v; it must write nothing", why, out, err, names)
	}
}

// TestCutPhrasesWritesOneClipAPhrase fails if measure cut-phrases, given a
// recording of five phrases with pauses between, does not write exactly
// 01.wav to 05.wav, each the phrase's own samples with 250 ms of the
// recording before and after, in the listener's format (local.ReadWAV reads
// it); if a pause shorter than -min-gap inside a phrase splits it; or if it
// does not print each phrase's start, end and length. It breaks if the
// cutter is not routed from measure, finds regions by another rule, pads
// them otherwise, or writes another format.
func TestCutPhrasesWritesOneClipAPhrase(t *testing.T) {
	samples, phrases := phraseTake(local.SampleRate)
	in := filepath.Join(t.TempDir(), "take.wav")
	writePCMWAV(t, in, local.SampleRate, 1, samples)
	out := filepath.Join(t.TempDir(), "phrases", "amy-1m")

	code, stdout, stderr := runCutPhrases("-audio", in, "-out", out, "-expect", "5")
	if code != 0 {
		t.Fatalf("measure cut-phrases = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	entries, err := os.ReadDir(out)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if want := []string{"01.wav", "02.wav", "03.wav", "04.wav", "05.wav"}; !slices.Equal(names, want) {
		t.Fatalf("%s holds %v, want %v", out, names, want)
	}
	const margin = local.SampleRate / 4
	for i, phrase := range phrases {
		name := names[i]
		start, end := int(phrase.from*local.SampleRate), int(phrase.to*local.SampleRate)
		clip, err := local.ReadWAV(filepath.Join(out, name))
		if err != nil {
			t.Fatalf("the listener cannot read %s: %v", name, err)
		}
		if want := samples[start-margin : end+margin]; !slices.Equal(clip, want) {
			t.Errorf("%s holds %d samples that are not the recording's from %.3f s to %.3f s (%d samples)",
				name, len(clip), float64(start-margin)/local.SampleRate, float64(end+margin)/local.SampleRate, len(want))
		}
		line := strings.TrimSuffix(name, ".wav") + " start=" + strconv.FormatFloat(phrase.from, 'f', 3, 64) +
			" end=" + strconv.FormatFloat(phrase.to, 'f', 3, 64) + " length=" + strconv.FormatFloat(phrase.to-phrase.from, 'f', 3, 64)
		if !strings.Contains(stdout, line) {
			t.Errorf("the cutter does not print %q:\n%s", line, stdout)
		}
	}
}

// TestCutPhrasesRefusesAnotherCount fails if measure cut-phrases writes
// anything, or exits 0, when the recording holds another number of phrases
// than -expect, more or fewer, or when no speech stands out of it at all.
// It breaks if the count check is dropped or comes after the first clip is
// written.
func TestCutPhrasesRefusesAnotherCount(t *testing.T) {
	samples, _ := phraseTake(local.SampleRate)
	dir := t.TempDir()
	in := filepath.Join(dir, "take.wav")
	writePCMWAV(t, in, local.SampleRate, 1, samples)
	for _, expect := range []string{"4", "6"} {
		out := filepath.Join(dir, "expect-"+expect)
		code, stdout, stderr := runCutPhrases("-audio", in, "-out", out, "-expect", expect)
		if code == 0 {
			t.Errorf("-expect %s on five phrases exits 0\nstdout:\n%s", expect, stdout)
		}
		if !strings.Contains(stderr, "found 5 phrases") {
			t.Errorf("-expect %s on five phrases does not say it found 5: %s", expect, stderr)
		}
		expectNothingWritten(t, out, "-expect "+expect+" on five phrases")
	}

	quiet := filepath.Join(dir, "quiet.wav")
	noise := slices.Clone(samples[:local.SampleRate]) // the room alone: the first second
	writePCMWAV(t, quiet, local.SampleRate, 1, slices.Repeat(noise, 5))
	out := filepath.Join(dir, "quiet")
	if code, stdout, _ := runCutPhrases("-audio", quiet, "-out", out, "-expect", "1"); code == 0 {
		t.Errorf("a recording of the room alone exits 0\nstdout:\n%s", stdout)
	}
	expectNothingWritten(t, out, "on a recording of the room alone")
}

// TestCutPhrasesRefusesAnotherFormat fails if measure cut-phrases cuts a
// WAV that is not 16 kHz mono 16-bit, the format the listener and the
// measurements read, or a file that is no WAV at all (an MP3, as a release
// from before test sessions were kept as WAV saves them). It breaks if the
// cutter reads its audio with a reader that takes any rate or channel count.
func TestCutPhrasesRefusesAnotherFormat(t *testing.T) {
	runParallel(t)
	dir := t.TempDir()
	at48k, _ := phraseTake(48000)
	at16k, _ := phraseTake(local.SampleRate)
	stereo := make([]int16, 0, 2*len(at16k))
	for _, s := range at16k {
		stereo = append(stereo, s, s)
	}
	cases := map[string]func(path string){
		"48 kHz":  func(path string) { writePCMWAV(t, path, 48000, 1, at48k) },
		"stereo":  func(path string) { writePCMWAV(t, path, local.SampleRate, 2, stereo) },
		"an MP3":  func(path string) { mustWrite(t, path, []byte("ID3\x04\x00\x00\x00\x00\x00\x00 fake mp3")) },
		"no file": func(string) {},
	}
	for name, write := range cases {
		in := filepath.Join(dir, strings.ReplaceAll(name, " ", "-")+".wav")
		write(in)
		out := filepath.Join(dir, "out-"+strings.ReplaceAll(name, " ", "-"))
		code, stdout, _ := runCutPhrases("-audio", in, "-out", out, "-expect", "5")
		if code == 0 {
			t.Errorf("%s: measure cut-phrases exits 0\nstdout:\n%s", name, stdout)
		}
		expectNothingWritten(t, out, name)
	}
}

// mustWrite writes data to path.
func mustWrite(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestCutPhrasesRefusesADirectoryThatHoldsClips fails if measure
// cut-phrases writes into a -out that already holds a file, which a later
// measurement would read with this cut's clips, or changes that file.
func TestCutPhrasesRefusesADirectoryThatHoldsClips(t *testing.T) {
	samples, _ := phraseTake(local.SampleRate)
	dir := t.TempDir()
	in := filepath.Join(dir, "take.wav")
	writePCMWAV(t, in, local.SampleRate, 1, samples)
	out := filepath.Join(dir, "amy-1m")
	if err := os.Mkdir(out, 0o755); err != nil {
		t.Fatal(err)
	}
	earlier := filepath.Join(out, "07.wav")
	mustWrite(t, earlier, []byte("an earlier cut's clip"))
	if code, stdout, _ := runCutPhrases("-audio", in, "-out", out, "-expect", "5"); code == 0 {
		t.Errorf("measure cut-phrases into a directory that holds a clip exits 0\nstdout:\n%s", stdout)
	}
	entries, err := os.ReadDir(out)
	if err != nil || len(entries) != 1 {
		t.Errorf("%s holds %d entries (%v), want the earlier clip alone", out, len(entries), err)
	}
	if got, err := os.ReadFile(earlier); err != nil || string(got) != "an earlier cut's clip" {
		t.Errorf("the earlier clip was changed: %q (%v)", got, err)
	}
}

// TestCutPhrasesRefusesBadFlags fails if measure cut-phrases runs without
// -audio, -out or a positive -expect, or with a -margin of half of -min-gap
// or more, which would put a neighbouring phrase's audio in a clip. The two
// largest margins fail if the check doubles -margin: 2*1281024h and
// 2*2562047h overflow a time.Duration, so the check would pass them and the
// cutter would write clips of the whole recording.
func TestCutPhrasesRefusesBadFlags(t *testing.T) {
	samples, _ := phraseTake(local.SampleRate)
	dir := t.TempDir()
	in := filepath.Join(dir, "take.wav")
	writePCMWAV(t, in, local.SampleRate, 1, samples)
	out := filepath.Join(dir, "out")
	for _, args := range [][]string{
		{"-out", out, "-expect", "5"},
		{"-audio", in, "-expect", "5"},
		{"-audio", in, "-out", out},
		{"-audio", in, "-out", out, "-expect", "0"},
		{"-audio", in, "-out", out, "-expect", "5", "-margin", "500ms"},
		{"-audio", in, "-out", out, "-expect", "5", "-min-gap", "10ms"},
		{"-audio", in, "-out", out, "-expect", "5", "-margin", "1281024h"},
		{"-audio", in, "-out", out, "-expect", "5", "-margin", "2562047h"},
	} {
		if code, _, _ := runCutPhrases(args...); code != 2 {
			t.Errorf("measure cut-phrases %v = %d, want 2", args, code)
		}
		expectNothingWritten(t, out, strings.Join(args, " "))
	}
}

// TestCutPhrasesTakesTheLargestMinGap fails if a -min-gap near the largest
// time.Duration overflows when the cutter turns it into frames: no quiet in
// the take is that long, so the whole take is one phrase and -expect 1 writes
// one clip. Rounding up with minGap+cutFrame-1 overflows to a negative gap,
// which splits the take into its five phrases and refuses -expect 1.
func TestCutPhrasesTakesTheLargestMinGap(t *testing.T) {
	samples, _ := phraseTake(local.SampleRate)
	dir := t.TempDir()
	in := filepath.Join(dir, "take.wav")
	writePCMWAV(t, in, local.SampleRate, 1, samples)
	out := filepath.Join(dir, "out")

	code, stdout, stderr := runCutPhrases("-audio", in, "-out", out, "-expect", "1", "-min-gap", "9223372036854775807ns")
	if code != 0 {
		t.Fatalf("exit = %d, want 0\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	entries, err := os.ReadDir(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "01.wav" {
		t.Fatalf("clips = %v, want one, 01.wav", entries)
	}
}

// TestMeasureUsageNamesCutPhrases fails if the measure command's usage does
// not name cut-phrases.
func TestMeasureUsageNamesCutPhrases(t *testing.T) {
	if !strings.Contains(measureUsage, "ghost-wispr measure cut-phrases -audio FILE -out DIR -expect N") {
		t.Fatalf("measureUsage does not name measure cut-phrases:\n%s", measureUsage)
	}
}
