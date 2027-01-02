package main

import (
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/tts"
	"github.com/sjawhar/ghost-wispr/internal/wake/local"
)

// clipSpeech is the speech a clipSpeaker gives for one line: frames of PCM16 at rate, each frame
// channels copies of sample(i), i the frame's index.
type clipSpeech struct {
	rate, channels, frames int
	sample                 func(i int) int16
}

// clipTone is a 440 Hz tone at rate, well inside what 16 kHz holds.
func clipTone(rate int) func(int) int16 {
	return func(i int) int16 { return int16(8000 * math.Sin(2*math.Pi*440*float64(i)/float64(rate))) }
}

// clipClick is silence with one sample of 20000 at frame at.
func clipClick(at int) func(int) int16 {
	return func(i int) int16 {
		if i == at {
			return 20000
		}
		return 0
	}
}

// clipSpeaker is tts-clip's text-to-speech provider in its tests: it keeps each request and the
// config it was built from, and answers the n'th request with speeches[n-1] (the last one for
// any request past them). failAt, when set, is the request (from 1) that fails.
type clipSpeaker struct {
	speeches []clipSpeech
	failAt   int

	mu       sync.Mutex
	requests []tts.SpeechRequest
	built    []config.Config
}

func (f *clipSpeaker) build(cfg *config.Config) (tts.Provider, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.built = append(f.built, *cfg)
	return f, nil
}

func (f *clipSpeaker) Name() string { return "clip-fake" }

func (f *clipSpeaker) Synthesize(_ context.Context, req tts.SpeechRequest) (*tts.SpeechResponse, error) {
	f.mu.Lock()
	f.requests = append(f.requests, req)
	n := len(f.requests)
	f.mu.Unlock()
	if n == f.failAt {
		return nil, errors.New("the fake provider refused the speech: quota exhausted")
	}
	s := f.speeches[min(n, len(f.speeches))-1]
	pcm := make([]byte, 0, 2*s.frames*s.channels)
	for i := range s.frames {
		v := s.sample(i)
		for range s.channels {
			pcm = binary.LittleEndian.AppendUint16(pcm, uint16(v))
		}
	}
	return &tts.SpeechResponse{
		Audio:      pcm,
		Format:     audio.AudioFormat{SampleRate: s.rate, Channels: s.channels, Encoding: audio.EncodingPCM16},
		DurationMs: int64(s.frames) * 1000 / int64(s.rate),
		Model:      "fake-model-v1",
		Voice:      cmp.Or(req.Voice, "fake-default-voice"),
	}, nil
}

func (f *clipSpeaker) texts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var texts []string
	for _, r := range f.requests {
		texts = append(texts, r.Text)
	}
	return texts
}

func (f *clipSpeaker) voices() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var voices []string
	for _, r := range f.requests {
		voices = append(voices, r.Voice)
	}
	return voices
}

// clipUnit writes a unit's config, yaml, in a new directory and returns its path and the
// directory.
func clipUnit(t *testing.T, yaml string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "ghost-wispr.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, dir
}

// clipText writes text to a file in dir and returns its path.
func clipText(t *testing.T, dir, text string) string {
	t.Helper()
	path := filepath.Join(dir, "lines.txt")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// runTTSClip runs ghost-wispr tts-clip with args, its provider built by build (nil: the unit's).
func runTTSClip(t *testing.T, configPath string, build func(*config.Config) (tts.Provider, error), args ...string) cliRun {
	t.Helper()
	var stdout, stderr cliOutput
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	code := runTTSClipCommand(ctx, append([]string{"tts-clip"}, args...), configPath, build, &stdout, &stderr)
	return cliRun{stdout: stdout.String(), stderr: stderr.String(), code: code}
}

// clipWAV is a WAV file as the test reads it from its bytes, by the RIFF layout itself.
type clipWAV struct {
	riffSize, rate, byteRate             uint32
	format, channels, blockAlign, bits   uint16
	fileSize                             int
	samples                              []int16
	fmtSeen, dataSeen, riffOK, waveChunk bool
}

func readClipWAV(t *testing.T, path string) clipWAV {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	le := binary.LittleEndian
	w := clipWAV{fileSize: len(data)}
	if len(data) < 12 {
		t.Fatalf("%s holds %d bytes, too few for a WAV", path, len(data))
	}
	w.riffOK, w.waveChunk = string(data[:4]) == "RIFF", string(data[8:12]) == "WAVE"
	w.riffSize = le.Uint32(data[4:8])
	for rest := data[12:]; len(rest) >= 8; {
		id, size := string(rest[:4]), int(le.Uint32(rest[4:8]))
		body := rest[8:]
		if size > len(body) {
			t.Fatalf("%s: chunk %q says %d bytes, %d follow", path, id, size, len(body))
		}
		switch id {
		case "fmt ":
			w.fmtSeen = true
			w.format, w.channels = le.Uint16(body[0:2]), le.Uint16(body[2:4])
			w.rate, w.byteRate = le.Uint32(body[4:8]), le.Uint32(body[8:12])
			w.blockAlign, w.bits = le.Uint16(body[12:14]), le.Uint16(body[14:16])
		case "data":
			w.dataSeen = true
			for i := 0; i+1 < size; i += 2 {
				w.samples = append(w.samples, int16(le.Uint16(body[i:])))
			}
		}
		rest = body[size+size%2:]
	}
	return w
}

// checkClipHeader fails unless w is a 16 kHz mono 16-bit PCM WAV whose sizes agree with its bytes.
func checkClipHeader(t *testing.T, w clipWAV) {
	t.Helper()
	if !w.riffOK || !w.waveChunk || !w.fmtSeen || !w.dataSeen {
		t.Fatalf("RIFF %v, WAVE %v, fmt %v, data %v; want a RIFF WAVE file with a fmt and a data chunk", w.riffOK, w.waveChunk, w.fmtSeen, w.dataSeen)
	}
	if w.format != 1 || w.channels != 1 || w.rate != 16000 || w.bits != 16 || w.blockAlign != 2 || w.byteRate != 32000 {
		t.Fatalf("format %d, %d channels, %d Hz, %d bits, block %d, %d bytes/s; want PCM (1), 1 channel, 16000 Hz, 16 bits, block 2, 32000 bytes/s",
			w.format, w.channels, w.rate, w.bits, w.blockAlign, w.byteRate)
	}
	if int(w.riffSize) != w.fileSize-8 {
		t.Fatalf("the RIFF chunk says %d bytes, the file holds %d after its first 8", w.riffSize, w.fileSize-8)
	}
}

// clipPrinted is tts-clip's line on stdout.
type clipPrinted struct {
	File    string  `json:"file"`
	Lines   int     `json:"lines"`
	Seconds float64 `json:"seconds"`
	Model   string  `json:"model"`
	Voice   string  `json:"voice"`
}

func readClipPrinted(t *testing.T, stdout string) clipPrinted {
	t.Helper()
	if strings.Count(stdout, "\n") != 1 || !strings.HasSuffix(stdout, "\n") {
		t.Fatalf("stdout %q; want one line", stdout)
	}
	var p clipPrinted
	dec := json.NewDecoder(strings.NewReader(stdout))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		t.Fatalf("stdout %q: %v", stdout, err)
	}
	return p
}

// dirNames lists dir's entries.
func dirNames(t *testing.T, dir string) []string {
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

// TestTTSClipSpeaksEachLineAt16kHzWithTheGapBetween fails if tts-clip does not speak each
// non-empty line of the text, in order, resample each line's speech from its own rate and
// channels to 16 kHz mono, join the lines with -gap of silence, and write a 16 kHz mono 16-bit
// WAV; or if its line on stdout does not give the file, the lines, the seconds, the model and the
// voice.
func TestTTSClipSpeaksEachLineAt16kHzWithTheGapBetween(t *testing.T) {
	runParallel(t)
	configPath, dir := clipUnit(t, "tts:\n  model: fake/tts-model\n  voice: config-voice\n")
	text := clipText(t, dir, "  The first line.  \n\n   \nThe second line.\r\nThe third line\n\n")
	speeches := []clipSpeech{
		{rate: 24000, channels: 1, frames: 18000, sample: clipTone(24000)},
		{rate: 16000, channels: 1, frames: 4000, sample: clipTone(16000)},
		{rate: 48000, channels: 2, frames: 30000, sample: clipTone(48000)},
	}
	speaker := &clipSpeaker{speeches: speeches}
	out := filepath.Join(dir, "clip.wav")
	run := runTTSClip(t, configPath, speaker.build, "-out", out, "-gap", "250ms", text)
	if run.code != 0 {
		t.Fatalf("exit %d, stderr %q; want 0", run.code, run.stderr)
	}
	if want := []string{"The first line.", "The second line.", "The third line"}; !slices.Equal(speaker.texts(), want) {
		t.Fatalf("spoke %q; want %q, each non-empty line trimmed, in order", speaker.texts(), want)
	}
	if len(speaker.built) != 1 || speaker.built[0].TTS.Model != "fake/tts-model" || speaker.built[0].TTS.Voice != "config-voice" {
		t.Fatalf("the provider was built %d times, from %+v; want once, from the unit's config (tts.model fake/tts-model, tts.voice config-voice)", len(speaker.built), speaker.built)
	}

	w := readClipWAV(t, out)
	checkClipHeader(t, w)
	// Each line's length at 16 kHz, and the gap's, from the fake's own frame counts and rates.
	gap := 16000 * 250 / 1000
	var spans [][2]int // each line's [from, to) in the clip
	at := 0
	for i, s := range speeches {
		if i > 0 {
			at += gap
		}
		n := s.frames * 16000 / s.rate
		spans = append(spans, [2]int{at, at + n})
		at += n
	}
	if len(w.samples) != at {
		t.Fatalf("the clip holds %d samples; want %d: the lines' %v at 16 kHz and 2 gaps of %d", len(w.samples), at, spans, gap)
	}
	for i := 1; i < len(spans); i++ {
		for j := spans[i-1][1]; j < spans[i][0]; j++ {
			if w.samples[j] != 0 {
				t.Fatalf("sample %d, in the gap before line %d, is %d; want silence", j, i+1, w.samples[j])
			}
		}
	}
	for i, span := range spans {
		var energy float64
		for _, v := range w.samples[span[0]:span[1]] {
			energy += float64(v) * float64(v)
		}
		if rms := math.Sqrt(energy / float64(span[1]-span[0])); rms < 4000 {
			t.Fatalf("line %d's span %v has an RMS of %.0f; want its tone, about 5657", i+1, span, rms)
		}
	}
	if _, err := local.ReadWAV(out); err != nil {
		t.Fatalf("the measurements' reader refuses the clip: %v", err)
	}

	printed := readClipPrinted(t, run.stdout)
	want := clipPrinted{File: out, Lines: 3, Seconds: float64(at) / 16000, Model: "fake-model-v1", Voice: "config-voice"}
	if printed != want {
		t.Fatalf("printed %+v; want %+v", printed, want)
	}
	if names := dirNames(t, dir); !slices.Equal(names, []string{"clip.wav", "ghost-wispr.yaml", "lines.txt"}) {
		t.Fatalf("the directory holds %q; want the clip and nothing else new", names)
	}
}

// TestTTSClipKeepsEachLinesTiming fails if a sample of a line's speech does not land in the clip
// where its time puts it: at its frame times 16000 over the line's rate, from the line's start,
// within one sample; at the line's first and last frame too, so that the resampler's filter
// neither shifts a line nor cuts its end.
func TestTTSClipKeepsEachLinesTiming(t *testing.T) {
	runParallel(t)
	configPath, dir := clipUnit(t, "tts:\n  model: fake/tts-model\n")
	text := clipText(t, dir, "one\ntwo\nthree\n")
	speeches := []clipSpeech{
		{rate: 24000, channels: 1, frames: 12000, sample: clipClick(6000)},
		{rate: 8000, channels: 1, frames: 4000, sample: clipClick(3999)},
		{rate: 48000, channels: 1, frames: 9600, sample: clipClick(0)},
	}
	clicks := []int{6000, 3999, 0}
	speaker := &clipSpeaker{speeches: speeches}
	out := filepath.Join(dir, "clip.wav")
	if run := runTTSClip(t, configPath, speaker.build, "-out", out, "-gap", "100ms", text); run.code != 0 {
		t.Fatalf("exit %d, stderr %q; want 0", run.code, run.stderr)
	}
	w := readClipWAV(t, out)
	checkClipHeader(t, w)
	at := 0
	for i, s := range speeches {
		if i > 0 {
			at += 1600
		}
		n := s.frames * 16000 / s.rate
		if at+n > len(w.samples) {
			t.Fatalf("the clip holds %d samples, too few for line %d at [%d, %d)", len(w.samples), i+1, at, at+n)
		}
		peak, where := 0, -1
		for j, v := range w.samples[at : at+n] {
			if a := int(v); a*a > peak*peak {
				peak, where = a, j
			}
		}
		want := float64(clicks[i]) * 16000 / float64(s.rate)
		if where < 0 || math.Abs(float64(where)-want) > 1 {
			t.Fatalf("line %d (%d Hz): its click, at frame %d, peaks at sample %d of the line (%d); want %.2f within 1",
				i+1, s.rate, clicks[i], where, peak, want)
		}
		at += n
	}
}

// TestTTSClipPassesTheVoice fails if tts-clip does not ask for -voice's voice, or tts.voice's
// when -voice is not given, for every line, and print the voice that spoke.
func TestTTSClipPassesTheVoice(t *testing.T) {
	runParallel(t)
	configPath, dir := clipUnit(t, "tts:\n  model: fake/tts-model\n  voice: config-voice\n")
	text := clipText(t, dir, "one\ntwo\n")
	speech := []clipSpeech{{rate: 16000, channels: 1, frames: 1600, sample: clipTone(16000)}}
	for _, tc := range []struct {
		name  string
		args  []string
		voice string
	}{
		{"-voice", []string{"-voice", "Example-Voice-2"}, "Example-Voice-2"},
		{"tts.voice", nil, "config-voice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			speaker := &clipSpeaker{speeches: speech}
			out := filepath.Join(dir, tc.name+".wav")
			run := runTTSClip(t, configPath, speaker.build, append(append([]string{"-out", out}, tc.args...), text)...)
			if run.code != 0 {
				t.Fatalf("exit %d, stderr %q; want 0", run.code, run.stderr)
			}
			if got := speaker.voices(); !slices.Equal(got, []string{tc.voice, tc.voice}) {
				t.Fatalf("asked for the voices %q; want %q for each line", got, tc.voice)
			}
			if printed := readClipPrinted(t, run.stdout); printed.Voice != tc.voice {
				t.Fatalf("printed the voice %q; want %q", printed.Voice, tc.voice)
			}
		})
	}
}

// TestTTSClipRefusesATextWithNoLine fails if tts-clip speaks, or writes anything, for a text
// file that holds no line to speak, or one it cannot read; each exits 1 and says why.
func TestTTSClipRefusesATextWithNoLine(t *testing.T) {
	runParallel(t)
	configPath, dir := clipUnit(t, "tts:\n  model: fake/tts-model\n")
	for name, text := range map[string]string{"empty": "", "blank lines": "\n  \n\t\r\n"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "lines.txt")
			if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
			speaker := &clipSpeaker{speeches: []clipSpeech{{rate: 16000, channels: 1, frames: 160, sample: clipTone(16000)}}}
			out := filepath.Join(dir, "clip.wav")
			run := runTTSClip(t, configPath, speaker.build, "-out", out, path)
			if run.code != 1 || !strings.Contains(run.stderr, path) || !strings.Contains(run.stderr, "no line") || run.stdout != "" {
				t.Fatalf("exit %d, stdout %q, stderr %q; want 1, naming %s and that it holds no line", run.code, run.stdout, run.stderr, path)
			}
			if len(speaker.requests) != 0 {
				t.Fatalf("spoke %q; want nothing", speaker.texts())
			}
			if _, err := os.Lstat(out); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the clip: %v; want none written", err)
			}
		})
	}
	t.Run("missing", func(t *testing.T) {
		speaker := &clipSpeaker{}
		missing := filepath.Join(dir, "no-such.txt")
		run := runTTSClip(t, configPath, speaker.build, "-out", filepath.Join(dir, "clip.wav"), missing)
		if run.code != 1 || !strings.Contains(run.stderr, missing) {
			t.Fatalf("exit %d, stderr %q; want 1, naming %s", run.code, run.stderr, missing)
		}
	})
}

// TestTTSClipReportsAProviderError fails if a line the provider refuses does not end tts-clip
// with exit 1, naming the line and the provider's error, with no clip written and nothing left
// beside it.
func TestTTSClipReportsAProviderError(t *testing.T) {
	runParallel(t)
	configPath, dir := clipUnit(t, "tts:\n  model: fake/tts-model\n")
	text := clipText(t, dir, "one\ntwo\nthree\n")
	speaker := &clipSpeaker{speeches: []clipSpeech{{rate: 16000, channels: 1, frames: 1600, sample: clipTone(16000)}}, failAt: 2}
	out := filepath.Join(dir, "clip.wav")
	run := runTTSClip(t, configPath, speaker.build, "-out", out, text)
	if run.code != 1 || !strings.Contains(run.stderr, "line 2") || !strings.Contains(run.stderr, "quota exhausted") || run.stdout != "" {
		t.Fatalf("exit %d, stdout %q, stderr %q; want 1, naming line 2 and the provider's error", run.code, run.stdout, run.stderr)
	}
	if names := dirNames(t, dir); !slices.Equal(names, []string{"ghost-wispr.yaml", "lines.txt"}) {
		t.Fatalf("the directory holds %q; want no clip and nothing left beside it", names)
	}
}

// TestTTSClipRefusesALineLongerThanTheMaxLength fails if tts-clip speaks any line when one line
// is longer than tts.max_length, or does not name that line; a line exactly that long is
// spoken.
func TestTTSClipRefusesALineLongerThanTheMaxLength(t *testing.T) {
	runParallel(t)
	configPath, dir := clipUnit(t, "tts:\n  model: fake/tts-model\n  max_length: 20\n")
	twenty := strings.Repeat("a", 20)
	speech := []clipSpeech{{rate: 16000, channels: 1, frames: 160, sample: clipTone(16000)}}

	text := clipText(t, dir, twenty+"\nshort\n"+twenty+"b\n")
	speaker := &clipSpeaker{speeches: speech}
	out := filepath.Join(dir, "clip.wav")
	run := runTTSClip(t, configPath, speaker.build, "-out", out, text)
	if run.code != 1 || !strings.Contains(run.stderr, "line 3") || !strings.Contains(run.stderr, "20") || run.stdout != "" {
		t.Fatalf("exit %d, stdout %q, stderr %q; want 1, naming line 3 and the limit of 20", run.code, run.stdout, run.stderr)
	}
	if len(speaker.requests) != 0 {
		t.Fatalf("spoke %q; want nothing once a line is too long", speaker.texts())
	}
	if _, err := os.Lstat(out); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the clip: %v; want none written", err)
	}

	text = clipText(t, dir, twenty+"\n")
	speaker = &clipSpeaker{speeches: speech}
	if run := runTTSClip(t, configPath, speaker.build, "-out", out, text); run.code != 0 || !slices.Equal(speaker.texts(), []string{twenty}) {
		t.Fatalf("a line of exactly 20: exit %d, stderr %q, spoke %q; want 0 and the line spoken", run.code, run.stderr, speaker.texts())
	}
}

// TestTTSClipRefusesAnExistingOut fails if tts-clip speaks, or changes -out, when -out exists.
func TestTTSClipRefusesAnExistingOut(t *testing.T) {
	runParallel(t)
	configPath, dir := clipUnit(t, "tts:\n  model: fake/tts-model\n")
	text := clipText(t, dir, "one\n")
	out := filepath.Join(dir, "clip.wav")
	if err := os.WriteFile(out, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	speaker := &clipSpeaker{speeches: []clipSpeech{{rate: 16000, channels: 1, frames: 160, sample: clipTone(16000)}}}
	run := runTTSClip(t, configPath, speaker.build, "-out", out, text)
	if run.code != 1 || !strings.Contains(run.stderr, out) || !strings.Contains(run.stderr, "exists") {
		t.Fatalf("exit %d, stderr %q; want 1, saying %s exists", run.code, run.stderr, out)
	}
	if data, _ := os.ReadFile(out); string(data) != "keep me" || len(speaker.requests) != 0 {
		t.Fatalf("-out holds %q and %d lines were spoken; want it as it was and nothing spoken", data, len(speaker.requests))
	}
}

// TestTTSClipRefusesAWrongCommandLine fails if a command line without -out, with no TEXT_FILE or
// two, or with a negative -gap, does not exit 2 with the usage, speaking nothing; or if a unit
// whose tts.model is empty, which speaks nothing, does not exit 1 saying so.
func TestTTSClipRefusesAWrongCommandLine(t *testing.T) {
	runParallel(t)
	configPath, dir := clipUnit(t, "tts:\n  model: fake/tts-model\n")
	text := clipText(t, dir, "one\n")
	out := filepath.Join(dir, "clip.wav")
	for name, args := range map[string][]string{
		"no -out":      {text},
		"no text":      {"-out", out},
		"two texts":    {"-out", out, text, text},
		"negative gap": {"-out", out, "-gap", "-1ms", text},
		"unknown flag": {"-out", out, "-speed", "2", text},
	} {
		t.Run(name, func(t *testing.T) {
			speaker := &clipSpeaker{}
			run := runTTSClip(t, configPath, speaker.build, args...)
			if run.code != 2 || !strings.Contains(run.stderr, ttsClipUsage) || len(speaker.requests) != 0 {
				t.Fatalf("exit %d, stderr %q, %d spoken; want 2, the usage and nothing spoken", run.code, run.stderr, len(speaker.requests))
			}
		})
	}
	t.Run("tts off", func(t *testing.T) {
		offPath, offDir := clipUnit(t, "tts:\n  model: \"\"\n")
		speaker := &clipSpeaker{}
		run := runTTSClip(t, offPath, speaker.build, "-out", filepath.Join(offDir, "clip.wav"), text)
		if run.code != 1 || !strings.Contains(run.stderr, "tts.model") || len(speaker.built) != 0 {
			t.Fatalf("exit %d, stderr %q, built %d; want 1, naming tts.model, no provider built", run.code, run.stderr, len(speaker.built))
		}
	})
}

// TestTTSClipSpeaksWithTheUnitsProviderAndKey fails if tts-clip, with no provider of a test's,
// does not speak through the provider POST /api/tts/speak speaks with (newSpeechProvider) as the
// unit's config names it: tts.model's provider and model, tts.voice or -voice, with the key the
// .env beside the config holds. The provider is an OpenAI API stand-in on the loopback
// (httptest), so no request leaves the machine. It builds the unit's providers
// (unitProviders), so it runs alone.
func TestTTSClipSpeaksWithTheUnitsProviderAndKey(t *testing.T) {
	type request struct {
		path, auth string
		body       map[string]string
	}
	var mu sync.Mutex
	var requests []request
	const frames = 2400 // 0.1 s at the OpenAI speech API's 24 kHz
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		var body map[string]string
		_ = json.Unmarshal(data, &body)
		mu.Lock()
		requests = append(requests, request{path: r.URL.Path, auth: r.Header.Get("Authorization"), body: body})
		mu.Unlock()
		pcm := make([]byte, 0, 2*frames)
		tone := clipTone(24000)
		for i := range frames {
			pcm = binary.LittleEndian.AppendUint16(pcm, uint16(tone(i)))
		}
		w.Header().Set("Content-Type", "audio/pcm")
		_, _ = w.Write(pcm)
	}))
	t.Cleanup(srv.Close)
	configPath, dir := clipUnit(t, "providers:\n  speaker:\n    api: openai\n    url: "+srv.URL+"/v1\n    auth:\n      kind: api_key\n      env: EXAMPLE_CLIP_TTS_KEY\n"+
		"tts:\n  model: speaker/example-tts-model\n  voice: example-voice\n")
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("EXAMPLE_CLIP_TTS_KEY=k-example-clip\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	text := clipText(t, dir, "first words\nsecond words\n")
	for _, tc := range []struct {
		name, voice string
		args        []string
	}{
		{"tts.voice", "example-voice", nil},
		{"-voice", "other-voice", []string{"-voice", "other-voice"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			requests = nil
			mu.Unlock()
			out := filepath.Join(dir, tc.name+".wav")
			run := runTTSClip(t, configPath, nil, append(append([]string{"-out", out, "-gap", "50ms"}, tc.args...), text)...)
			if run.code != 0 {
				t.Fatalf("exit %d, stderr %q; want 0", run.code, run.stderr)
			}
			mu.Lock()
			got := slices.Clone(requests)
			mu.Unlock()
			if len(got) != 2 {
				t.Fatalf("the provider got %d requests; want 2, one a line", len(got))
			}
			for i, input := range []string{"first words", "second words"} {
				r := got[i]
				if r.path != "/v1/audio/speech" || r.auth != "Bearer k-example-clip" || r.body["model"] != "example-tts-model" || r.body["voice"] != tc.voice || r.body["input"] != input {
					t.Fatalf("request %d: %s, Authorization %q, body %v; want /v1/audio/speech with the .env's key, the model example-tts-model, the voice %s and %q",
						i+1, r.path, r.auth, r.body, tc.voice, input)
				}
			}
			w := readClipWAV(t, out)
			checkClipHeader(t, w)
			if want := 2*frames*16000/24000 + 16000*50/1000; len(w.samples) != want {
				t.Fatalf("the clip holds %d samples; want %d: two lines of %d frames at 24 kHz, at 16 kHz, and the gap", len(w.samples), want, frames)
			}
			if p := readClipPrinted(t, run.stdout); p.Model != "example-tts-model" || p.Voice != tc.voice || p.Lines != 2 {
				t.Fatalf("printed %+v; want 2 lines, the model example-tts-model and the voice %s", p, tc.voice)
			}
		})
	}
}

// TestTTSClipUsageIsListed fails if ghost-wispr's help does not name tts-clip with its flags.
func TestTTSClipUsageIsListed(t *testing.T) {
	runParallel(t)
	if !strings.Contains(commandsUsage, "\n  tts-clip ") || !strings.Contains(commandsUsage, "-out FILE.wav") {
		t.Fatalf("commandsUsage does not name tts-clip and its -out FILE.wav:\n%s", commandsUsage)
	}
	if !strings.Contains(ttsClipUsage, "ghost-wispr tts-clip -out FILE.wav [-voice NAME] [-gap 600ms] TEXT_FILE") {
		t.Fatalf("ttsClipUsage is %q; want the contract's command line", ttsClipUsage)
	}
}
