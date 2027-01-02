package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/call"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/tts"
	"github.com/sjawhar/ghost-wispr/internal/wake/local"
)

const ttsClipUsage = "usage: ghost-wispr tts-clip -out FILE.wav [-voice NAME] [-gap 600ms] TEXT_FILE"

// ttsClipRate is the clip's rate: 16 kHz, the rate local.ReadWAV reads and every measurement
// takes.
const ttsClipRate = local.SampleRate

// ttsClipResult is the line tts-clip prints once the clip is in place: the clip, the lines it
// holds, its length in seconds, and the model and voice that spoke it (each one that spoke a
// line, joined by ", ", when the lines' differ).
type ttsClipResult struct {
	File    string  `json:"file"`
	Lines   int     `json:"lines"`
	Seconds float64 `json:"seconds"`
	Model   string  `json:"model"`
	Voice   string  `json:"voice"`
}

// ttsClipLine is one line of the text to speak, trimmed, and its number in the file, from 1.
type ttsClipLine struct {
	number int
	text   string
}

// unitSpeaker is the unit's text-to-speech provider as POST /api/tts/speak builds it
// (newSpeechProvider): tts.model's provider and model, in tts.voice, refusing a text longer than
// tts.max_length.
func unitSpeaker(cfg *config.Config) (tts.Provider, error) {
	p, err := newSpeechProvider(cfg)
	if err != nil {
		return nil, err
	}
	return p, nil
}

// runTTSClipCommand is ghost-wispr tts-clip -out FILE.wav [-voice NAME] [-gap 600ms] TEXT_FILE:
// it speaks each non-empty line of TEXT_FILE, trimmed, in order, with the unit's text-to-speech
// as POST /api/tts/speak speaks (newProvider; main passes nil, unitSpeaker), from the config and
// the .env beside it that the unit loads (loadRuntimeConfig), in -voice or else tts.voice. Each
// line's speech goes to 16 kHz mono (ttsClipSamples), and the lines are joined with -gap of
// silence into FILE.wav, a WAV of 16 kHz mono 16-bit PCM, written beside it and renamed into
// place (writeTTSClip). It prints one JSON line (ttsClipResult). A line longer than the unit
// speaks at once (tts.max_length) is refused before any line is spoken, and a line the provider
// refuses ends the run; each names the line, and neither leaves a clip. It refuses an -out that
// exists, and a unit whose tts.model is empty. A wrong command line exits 2; a refusal or a
// failure, 1 with why on stderr.
//
// accept-voice.sh's measure-echo plays such a clip of --played-text through the rig speaker, in
// the voice the Jabra speaks it in; the start-phrase clips of phrase-clips are such clips too, in
// several voices.
func runTTSClipCommand(ctx context.Context, args []string, configPath string, newProvider func(*config.Config) (tts.Provider, error), stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("tts-clip", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	out := flags.String("out", "", "")
	voice := flags.String("voice", "", "")
	gap := flags.Duration("gap", 600*time.Millisecond, "")
	if err := flags.Parse(args[1:]); err != nil || flags.NArg() != 1 || *out == "" || *gap < 0 {
		_, _ = fmt.Fprintln(stderr, ttsClipUsage)
		return 2
	}
	fail := func(err error) int {
		_, _ = fmt.Fprintf(stderr, "tts-clip: %v\n", err)
		return 1
	}
	if newProvider == nil {
		newProvider = unitSpeaker
	}
	textPath := flags.Arg(0)
	if _, err := os.Lstat(*out); err == nil {
		return fail(fmt.Errorf("-out %s exists: give a file that does not", *out))
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fail(err)
	}
	lines, err := readTTSClipLines(textPath)
	if err != nil {
		return fail(err)
	}
	cfgStore, _, err := loadRuntimeConfig(configPath)
	if err != nil {
		return fail(fmt.Errorf("config: %w", err))
	}
	cfg := cfgStore.Get()
	if strings.TrimSpace(cfg.TTS.Model) == "" {
		return fail(errors.New("tts.model is empty: the unit's text-to-speech is off, so it has no voice to speak the lines in"))
	}
	// The provider refuses a text longer than this (tts.EngineProvider); every line is checked
	// before any is spoken, so a long line costs no speech.
	maxLength := tts.DefaultMaxTextLength
	if cfg.TTS.MaxLength > 0 {
		maxLength = cfg.TTS.MaxLength
	}
	for _, line := range lines {
		if len(line.text) > maxLength {
			return fail(fmt.Errorf("line %d of %s is %d characters, more than the %d the unit speaks at once (tts.max_length): split it", line.number, textPath, len(line.text), maxLength))
		}
	}
	provider, err := newProvider(&cfg)
	if err != nil {
		return fail(fmt.Errorf("the unit's text-to-speech, tts.model %s: %w", cfg.TTS.Model, err))
	}
	asked := strings.TrimSpace(*voice)
	if asked == "" {
		asked = strings.TrimSpace(cfg.TTS.Voice)
	}
	gapSamples := int(int64(*gap) * ttsClipRate / int64(time.Second))
	var clip []int16
	var models, voices []string
	for i, line := range lines {
		resp, err := provider.Synthesize(ctx, tts.SpeechRequest{Text: line.text, Voice: asked})
		if err != nil {
			return fail(fmt.Errorf("line %d of %s: %w", line.number, textPath, err))
		}
		samples, err := ttsClipSamples(resp)
		if err != nil {
			return fail(fmt.Errorf("line %d of %s: %w", line.number, textPath, err))
		}
		if i > 0 {
			clip = append(clip, make([]int16, gapSamples)...)
		}
		clip = append(clip, samples...)
		if !slices.Contains(models, resp.Model) {
			models = append(models, resp.Model)
		}
		if !slices.Contains(voices, resp.Voice) {
			voices = append(voices, resp.Voice)
		}
	}
	if err := writeTTSClip(*out, clip); err != nil {
		return fail(err)
	}
	result, err := json.Marshal(ttsClipResult{
		File: *out, Lines: len(lines), Seconds: float64(len(clip)) / ttsClipRate,
		Model: strings.Join(models, ", "), Voice: strings.Join(voices, ", "),
	})
	if err != nil {
		return fail(err)
	}
	if _, err := fmt.Fprintf(stdout, "%s\n", result); err != nil {
		return fail(err)
	}
	return 0
}

// readTTSClipLines reads the lines to speak from path: each line that holds more than white
// space, trimmed. It refuses a file with none.
func readTTSClipLines(path string) ([]ttsClipLine, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var lines []ttsClipLine
	for i, text := range strings.Split(string(data), "\n") {
		if text = strings.TrimSpace(text); text != "" {
			lines = append(lines, ttsClipLine{number: i + 1, text: text})
		}
	}
	if len(lines) == 0 {
		return nil, fmt.Errorf("%s holds no line to speak", path)
	}
	return lines, nil
}

// ttsClipSamples is resp's speech at 16 kHz mono: decoded to PCM16 (audio.DecodePCM16, which
// decodes an MP3 answer), its channels averaged, and resampled from its rate (resampleTTSClip).
func ttsClipSamples(resp *tts.SpeechResponse) ([]int16, error) {
	pcm, format, err := audio.DecodePCM16(resp.Audio, resp.Format)
	if err != nil {
		return nil, err
	}
	if format.SampleRate <= 0 || format.Channels <= 0 {
		return nil, fmt.Errorf("the speech came at %d Hz with %d channels", format.SampleRate, format.Channels)
	}
	channels := format.Channels
	mono := make([]int16, len(pcm)/(2*channels))
	for i := range mono {
		sum := 0
		for c := range channels {
			sum += int(int16(binary.LittleEndian.Uint16(pcm[2*(i*channels+c):])))
		}
		mono[i] = int16(sum / channels)
	}
	if len(mono) == 0 {
		return nil, errors.New("the provider gave no audio for it")
	}
	return resampleTTSClip(mono, format.SampleRate), nil
}

// resampleTTSClip resamples in, mono at rate from, to ttsClipRate with the call link's resampler
// (call.NewResampler). internal/audio's resampler is the same filter, but only its Output, which
// plays on a device, drives it; call's takes every input sample once, none dropped or repeated,
// and is the one a caller outside internal/audio can run on stored audio. The result holds the
// input's length at 16 kHz, rounded, and each input sample where its time puts it: the filter's
// output lags its input by half its length (resampleTTSClipLag), so the input is followed by
// silence to flush the filter and that many output samples are dropped from the start.
func resampleTTSClip(in []int16, from int) []int16 {
	if from == ttsClipRate {
		return in
	}
	n := int((int64(len(in))*ttsClipRate + int64(from)/2) / int64(from))
	lag := resampleTTSClipLag(from)
	r := call.NewResampler(from, ttsClipRate)
	out := make([]float32, n+lag)
	src := make([]int16, r.Need(len(out)))
	copy(src, in)
	r.Process(out, src)
	samples := make([]int16, n)
	for i := range samples {
		samples[i] = int16(max(math.MinInt16, min(math.MaxInt16, math.Round(float64(out[lag+i])))))
	}
	return samples
}

// resampleTTSClipLag is how many output samples call's resampler from rate from to ttsClipRate
// delays its input by: the output sample where its response to one sample, the first it takes,
// peaks. It measures the filter rather than restate its length. Its half is at most a few
// milliseconds at any rate; the 10 ms looked at hold it.
func resampleTTSClipLag(from int) int {
	r := call.NewResampler(from, ttsClipRate)
	out := make([]float32, ttsClipRate/100)
	in := make([]int16, r.Need(len(out)))
	in[0] = math.MaxInt16
	r.Process(out, in)
	lag := 0
	for i, v := range out {
		if v > out[lag] {
			lag = i
		}
	}
	return lag
}

// writeTTSClip writes samples to out as a WAV of 16 kHz mono 16-bit PCM: into a new file beside
// out, synced, then renamed to out, which the rename never replaces (renameNoReplace), so a run
// that fails leaves no out and an out that appeared meanwhile stays as it was.
func writeTTSClip(out string, samples []int16) error {
	dir := filepath.Dir(out)
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	f, err := os.CreateTemp(dir, filepath.Base(out)+".partial-*")
	if err != nil {
		return err
	}
	partial := f.Name()
	buf := bufio.NewWriterSize(f, 1<<16)
	_, err = buf.Write(pcmWAVHeader(len(samples), ttsClipRate))
	if err == nil {
		err = writeSamples(buf, samples)
	}
	if finishErr := finishCorpusFile(f, buf); err == nil {
		err = finishErr
	}
	if err == nil {
		err = os.Chmod(partial, 0o644)
	}
	if err == nil {
		if err = renameNoReplace(partial, out); errors.Is(err, fs.ErrExist) {
			err = fmt.Errorf("-out %s appeared while the clip was made, and was left as it was: make the clip again into a file that does not exist", out)
		}
	}
	if err != nil {
		_ = os.Remove(partial)
		return err
	}
	if err := parent.Sync(); err != nil {
		_ = os.Remove(out)
		return fmt.Errorf("sync %s: %w; the clip is removed: make it again", dir, err)
	}
	return nil
}
