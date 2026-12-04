package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"
	interfaces "github.com/deepgram/deepgram-go-sdk/v3/pkg/client/interfaces"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/wake/local"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

const (
	transcriptMinimumHours = 10
	transcriptMinimumCalls = 200
	transcriptFrameSamples = local.SampleRate / 10
)

// transcriptRun is one completed or interrupted Deepgram run. samples counts
// only audio accepted by Deepgram before the run stopped.
type transcriptRun struct {
	files, samples int
	text           []timedText
	final          bool
}

// transcriptStreamer sends a corpus to Deepgram. Its implementation keeps the
// test seam at the vendor boundary: the command still owns flags, status
// checks, corpus selection, scoring, and reporting.
type transcriptStreamer interface {
	Stream(context.Context, []string, []string, *measurementStatus) (transcriptRun, error)
}

type transcriptStreamFunc func(context.Context, []string, []string, *measurementStatus) (transcriptRun, error)

func (f transcriptStreamFunc) Stream(ctx context.Context, files, keyterms []string, status *measurementStatus) (transcriptRun, error) {
	return f(ctx, files, keyterms, status)
}

// runMeasureTranscript measures the transcript wake rule on stored audio.
// Each combination is a real-time Nova-3 stream, as the recorder would send
// it, so interim and final hypotheses both enter the score.
func runMeasureTranscript(args []string, stdout, stderr io.Writer) int {
	return runMeasureTranscriptFor(args, stdout, stderr, liveTranscriptStreamer{})
}

// transcriptOptions are the transcript measurement's flags.
type transcriptOptions struct {
	mode, audio, calls, keyterms, position, statusURL string
}

// transcriptFlags defines the transcript measurement's flags into o. The
// measure command's router reads the same definitions to pick a parser.
func transcriptFlags(o *transcriptOptions, stderr io.Writer) *flag.FlagSet {
	flags := flag.NewFlagSet("measure wake", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&o.mode, "mode", "transcript", "what to measure: transcript")
	flags.StringVar(&o.audio, "audio", "", "directory of 16 kHz mono PCM16 WAV audio")
	flags.StringVar(&o.calls, "calls", "", "JSON array of expected calls with from and to seconds")
	flags.StringVar(&o.keyterms, "keyterms", "on,off", "comma-separated keyterm modes: on,off")
	flags.StringVar(&o.position, "position", "on,off", "comma-separated wake-position modes: on,off")
	flags.StringVar(&o.statusURL, "status-url", defaultStatusURL, "the local /api/status endpoint; it must say paused with no active recorder session")
	return flags
}

func runMeasureTranscriptFor(args []string, stdout, stderr io.Writer, streamer transcriptStreamer) int {
	var o transcriptOptions
	if err := transcriptFlags(&o, stderr).Parse(args); err != nil {
		return 2
	}
	mode, audioPath, callsPath, keytermModes, positionModes, statusURL := o.mode, o.audio, o.calls, o.keyterms, o.position, o.statusURL
	if mode != "transcript" {
		_, _ = fmt.Fprintf(stderr, "measure wake: -mode %q: only transcript is measured here\n", mode)
		return 2
	}
	if audioPath == "" || callsPath == "" {
		_, _ = fmt.Fprintln(stderr, "measure wake -mode transcript: give -audio and -calls")
		return 2
	}
	keyterms, err := measurementModes(keytermModes, "keyterms")
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "measure wake: %v\n", err)
		return 2
	}
	positions, err := measurementModes(positionModes, "position")
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "measure wake: %v\n", err)
		return 2
	}
	if len(keyterms) != 2 || len(positions) != 2 {
		_, _ = fmt.Fprintln(stderr, "measure wake -mode transcript: -keyterms and -position must each be on,off")
		return 2
	}

	// This is deliberately before calls or audio are read. A measurement that
	// loses this race must never inspect a corpus or send it to a provider.
	if err := checkSafeUnit(context.Background(), statusURL); err != nil {
		_, _ = fmt.Fprintf(stdout, "UNKNOWN: %v\n", err)
		return 1
	}
	files, err := transcriptAudioFiles(audioPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "measure wake: %v\n", err)
		return 1
	}
	calls, err := readExpectedCalls(callsPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "measure wake: %v\n", err)
		return 1
	}

	status := newMeasurementStatus(statusURL)
	stopPolling := status.startPolling()
	var last struct {
		keyterms, position bool
		run                transcriptRun
	}
	stop := func() error { return stopPolling() }

	type scoredRun struct {
		keyterms, position bool
		run                transcriptRun
		score              wakeScore
		hours, missedRate  float64
	}
	var scored []scoredRun
	for _, keytermsOn := range keyterms {
		for _, positionOn := range positions {
			run, streamErr := streamer.Stream(context.Background(), files, transcriptKeyterms(keytermsOn), status)
			last.keyterms, last.position, last.run = keytermsOn, positionOn, run
			if streamErr == nil && !run.final {
				streamErr = errors.New("deepgram stream ended before final completion")
			}
			if streamErr != nil {
				_ = stop()
				printTranscriptPartial(stdout, keytermsOn, positionOn, run)
				_, _ = fmt.Fprintf(stdout, "UNKNOWN: %v\n", streamErr)
				return 1
			}

			score := scoreTranscriptWake(run.text, calls, positionOn)
			hours := float64(run.samples) / local.SampleRate / 3600
			missedRate := float64(score.MissedCalls) / float64(len(calls))
			scored = append(scored, scoredRun{
				keyterms:   keytermsOn,
				position:   positionOn,
				run:        run,
				score:      score,
				hours:      hours,
				missedRate: missedRate,
			})
			_, _ = fmt.Fprintf(stdout, "keyterms=%s position=%s audio_files=%d audio_hours=%.3f calls=%d false_wakes=%d false_wakes_per_hour=%.3f missed_calls=%d missed_rate=%.3f\n",
				onOff(keytermsOn), onOff(positionOn), run.files, hours, len(calls), score.FalseWakes, falseWakeRate(score, hours), score.MissedCalls, missedRate)
		}
	}
	if err := stop(); err != nil {
		printTranscriptPartial(stdout, last.keyterms, last.position, last.run)
		_, _ = fmt.Fprintf(stdout, "UNKNOWN: %v\n", err)
		return 1
	}

	var selected *scoredRun
	for i := range scored {
		run := &scored[i]
		if !run.position && run.score.FalseWakes == 0 {
			_, _ = fmt.Fprintln(stdout, "UNKNOWN: position-off control counted no false wakes")
			return 1
		}
		if run.keyterms && run.position {
			selected = run
		}
	}
	if selected == nil {
		_, _ = fmt.Fprintln(stdout, "UNKNOWN: keyterms=on and position=on are required for a verdict")
		return 1
	}
	switch {
	case selected.hours < transcriptMinimumHours:
		_, _ = fmt.Fprintf(stdout, "UNKNOWN: %.3f h of audio, fewer than %d h\n", selected.hours, transcriptMinimumHours)
		return 1
	case falseWakeRate(selected.score, selected.hours) > .5 || selected.missedRate > .05:
		_, _ = fmt.Fprintln(stdout, "FAIL")
		return 1
	default:
		_, _ = fmt.Fprintln(stdout, "PASS")
		return 0
	}
}

func measurementModes(raw, name string) ([]bool, error) {
	values := make(map[bool]bool, 2)
	for _, value := range strings.Split(raw, ",") {
		switch strings.TrimSpace(value) {
		case "on":
			values[true] = true
		case "off":
			values[false] = true
		default:
			return nil, fmt.Errorf("-%s %q: only on,off", name, raw)
		}
	}
	out := make([]bool, 0, len(values))
	for _, value := range []bool{true, false} {
		if values[value] {
			out = append(out, value)
		}
	}
	return out, nil
}

func onOff(value bool) string {
	if value {
		return "on"
	}
	return "off"
}

func transcriptKeyterms(enabled bool) []string {
	if !enabled {
		return nil
	}
	return transcript.Keyterms([]string{"Wispr", "Ghost Wispr"}, nil)
}

func readExpectedCalls(path string) ([]expectedCall, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read calls %s: %w", path, err)
	}
	var calls []expectedCall
	if err := json.Unmarshal(data, &calls); err == nil {
		return validateCalls(calls)
	}
	var document struct {
		Calls []expectedCall `json:"calls"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		return nil, fmt.Errorf("decode calls %s: %w", path, err)
	}
	return validateCalls(document.Calls)
}

func validateCalls(calls []expectedCall) ([]expectedCall, error) {
	if len(calls) < transcriptMinimumCalls {
		return nil, fmt.Errorf("calls contain %d staged calls, fewer than %d", len(calls), transcriptMinimumCalls)
	}
	for _, call := range calls {
		if call.From < 0 || call.To <= call.From {
			return nil, fmt.Errorf("calls contain invalid span %.3f..%.3f", call.From, call.To)
		}
	}
	return calls, nil
}

// transcriptAudioFiles names the corpus without reading its audio. The safe
// recorder status has already been checked by its caller; Stream checks again
// before reading every file, so a later recording start cannot leak another
// file to Deepgram.
func transcriptAudioFiles(path string) ([]string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("stat audio %s: %w", path, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("audio %s is not a directory", path)
	}
	var files []string
	if err := filepath.WalkDir(path, func(file string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.IsDir() && strings.EqualFold(filepath.Ext(file), ".wav") {
			files = append(files, file)
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("walk audio %s: %w", path, err)
	}
	sort.Strings(files)
	if len(files) == 0 {
		return nil, fmt.Errorf("audio %s holds no WAV file", path)
	}
	return files, nil
}

func falseWakeRate(score wakeScore, hours float64) float64 {
	if hours == 0 {
		return 0
	}
	return float64(score.FalseWakes) / hours
}

func printTranscriptPartial(out io.Writer, keyterms, position bool, run transcriptRun) {
	_, _ = fmt.Fprintf(out, "keyterms=%s position=%s audio_files=%d audio_samples=%d audio_seconds=%.3f transcript_results=%d completed=%t interrupted=true\n",
		onOff(keyterms), onOff(position), run.files, run.samples, float64(run.samples)/local.SampleRate, len(run.text), run.final)
}

// liveTranscriptStreamer is the concrete Nova-3 stream. It reads one WAV at a
// time and reuses one frame buffer, so a corpus never needs a second, combined
// audio allocation merely to replay it in real time.
type liveTranscriptStreamer struct{}

func (liveTranscriptStreamer) Stream(ctx context.Context, files, keyterms []string, status *measurementStatus) (transcriptRun, error) {
	if err := status.Check(true); err != nil {
		return transcriptRun{}, err
	}
	cfgStore, _, err := loadRuntimeConfig(config.PathFromEnvironment())
	if err != nil {
		return transcriptRun{}, fmt.Errorf("load config: %w", err)
	}
	cfg := cfgStore.Get()
	provider, _, err := unitProviders.of(&cfg).Model(&cfg, config.RoleTranscription, cfg.Transcription.Model)
	if err != nil {
		return transcriptRun{}, fmt.Errorf("find Deepgram provider: %w", err)
	}
	key, err := provider.Credential(ctx)
	if err != nil {
		return transcriptRun{}, fmt.Errorf("read Deepgram credential: %w", err)
	}
	results := &measurementResults{}
	options := &interfaces.LiveTranscriptionOptions{
		Model:          "nova-3",
		Language:       "en-US",
		Punctuate:      true,
		SmartFormat:    true,
		Encoding:       "linear16",
		SampleRate:     local.SampleRate,
		Channels:       1,
		InterimResults: true,
		Keyterm:        keyterms,
	}
	socket, err := dialDeepgramLive(ctx, key, &interfaces.ClientOptions{Host: liveTranscriptionHost(&cfg), EnableKeepAlive: true}, options, results, deepgramWriteTimeout)
	if err != nil {
		return transcriptRun{}, fmt.Errorf("open Deepgram stream: %w", err)
	}

	run := transcriptRun{}
	closeWith := func(err error) (transcriptRun, error) {
		_ = socket.Close()
		run.text = results.texts()
		return run, err
	}
	frame := make([]byte, 2*transcriptFrameSamples)
	nextFrame := time.Now()
	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()
	for _, file := range files {
		if err := status.Check(true); err != nil {
			return closeWith(err)
		}
		pcm, err := local.ReadWAV(file)
		if err != nil {
			return closeWith(fmt.Errorf("read audio %s: %w", file, err))
		}
		run.files++
		for from := 0; from < len(pcm); from += transcriptFrameSamples {
			if err := status.Check(false); err != nil {
				return closeWith(err)
			}
			if closed, _, err := results.state(); err != nil {
				return closeWith(err)
			} else if closed {
				return closeWith(errors.New("deepgram stream ended before final completion"))
			}
			to := min(from+transcriptFrameSamples, len(pcm))
			for i, sample := range pcm[from:to] {
				binary.LittleEndian.PutUint16(frame[2*i:], uint16(sample))
			}
			if _, err := socket.Write(frame[:2*(to-from)]); err != nil {
				return closeWith(fmt.Errorf("write Deepgram audio: %w", err))
			}
			run.samples += to - from
			nextFrame = nextFrame.Add(time.Duration(to-from) * time.Second / local.SampleRate)
			if wait := time.Until(nextFrame); wait > 0 {
				timer.Reset(wait)
				select {
				case <-ctx.Done():
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					return closeWith(ctx.Err())
				case <-timer.C:
				}
			} else {
				select {
				case <-ctx.Done():
					return closeWith(ctx.Err())
				default:
				}
			}
		}
	}
	if err := status.Check(true); err != nil {
		return closeWith(err)
	}
	if _, _, err := results.state(); err != nil {
		return closeWith(err)
	}
	if err := socket.Finalize(); err != nil {
		return closeWith(fmt.Errorf("finalize Deepgram stream: %w", err))
	}
	if err := socket.CloseGracefully(10 * time.Second); err != nil {
		run.text = results.texts()
		return run, fmt.Errorf("complete Deepgram stream: %w", err)
	}
	if err := status.Check(true); err != nil {
		run.text = results.texts()
		return run, err
	}
	closed, final, err := results.state()
	run.text = results.texts()
	if err != nil {
		return run, err
	}
	if !closed || !final {
		return run, errors.New("deepgram stream ended before final completion")
	}
	run.final = true
	return run, nil
}

// measurementResults keeps the result stream independent of recorder state.
// An exchange can start from either an interim or a final result, so both are
// scored; a completed stream needs Deepgram's reply to Finalize and Close.
type measurementResults struct {
	transcriptCallback
	mu     sync.Mutex
	err    error
	closed bool
	final  bool
	text   []timedText
}

func (r *measurementResults) Message(message *api.MessageResponse) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if message.FromFinalize {
		r.final = true
	}
	if len(message.Channel.Alternatives) == 0 {
		return nil
	}
	alternative := message.Channel.Alternatives[0]
	text := strings.TrimSpace(alternative.Transcript)
	if text == "" {
		return nil
	}
	words := make([]timedWord, 0, len(alternative.Words))
	for _, word := range alternative.Words {
		wordText := word.PunctuatedWord
		if wordText == "" {
			wordText = word.Word
		}
		words = append(words, timedWord{From: word.Start, To: word.End, Text: wordText})
	}
	r.text = append(r.text, timedText{
		From:  message.Start,
		To:    message.Start + message.Duration,
		Text:  text,
		Words: words,
	})
	return nil
}

func (r *measurementResults) Error(*api.ErrorResponse) error {
	r.mu.Lock()
	r.err = errors.New("deepgram reported a stream error")
	r.mu.Unlock()
	return nil
}

func (r *measurementResults) SocketClosed(err error) {
	r.mu.Lock()
	if r.err == nil {
		r.err = fmt.Errorf("deepgram stream closed: %w", err)
	}
	r.mu.Unlock()
}

func (r *measurementResults) Close(*api.CloseResponse) error {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	return nil
}

func (r *measurementResults) state() (bool, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed, r.final, r.err
}

func (r *measurementResults) texts() []timedText {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.text)
}
