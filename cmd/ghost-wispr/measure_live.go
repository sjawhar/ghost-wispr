package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"io"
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

const measurementStatusEvery = 30 * time.Second

// runMeasureTranscript measures the wake rule on stored PCM16 WAV audio. It
// deliberately streams in real time so Deepgram sees the same pacing as the
// recorder and produces interim results that the recorder would examine.
func runMeasureTranscript(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("measure wake", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var mode, audioPath, callsPath, keytermModes, positionModes, statusURL string
	flags.StringVar(&mode, "mode", "transcript", "what to measure: transcript")
	flags.StringVar(&audioPath, "audio", "", "WAV file or directory of 16 kHz mono PCM16 audio")
	flags.StringVar(&callsPath, "calls", "", "JSON array of expected calls with from and to seconds")
	flags.StringVar(&keytermModes, "keyterms", "on,off", "comma-separated keyterm modes: on,off")
	flags.StringVar(&positionModes, "position", "on,off", "comma-separated wake-position modes: on,off")
	flags.StringVar(&statusURL, "status-url", defaultStatusURL, "the local /api/status endpoint; it must say paused with no active recorder session")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if mode != "transcript" {
		_, _ = fmt.Fprintf(stderr, "measure wake -mode %q: only transcript is measured here\n", mode)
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
	if err := checkSafeUnit(context.Background(), statusURL); err != nil {
		_, _ = fmt.Fprintf(stdout, "UNKNOWN: %v\n", err)
		return 1
	}
	audio, err := readMeasurementAudio(audioPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "measure wake: %v\n", err)
		return 1
	}
	if hours := float64(len(audio)) / (2 * local.SampleRate * 3600); hours < 10 {
		_, _ = fmt.Fprintf(stdout, "UNKNOWN: %.3f h of audio, fewer than 10 h\n", hours)
		return 1
	}
	calls, err := readExpectedCalls(callsPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "measure wake: %v\n", err)
		return 1
	}

	var selected *wakeMeasurement
	for _, keytermsOn := range keyterms {
		for _, positionOn := range positions {
			results, err := streamMeasurement(context.Background(), audio, transcriptKeyterms(keytermsOn), statusURL, false)
			if err != nil {
				if results != nil {
					_, _ = fmt.Fprintf(stdout, "keyterms=%s position=%s audio_hours=%.3f transcript_results=%d interrupted=true\n", onOff(keytermsOn), onOff(positionOn), float64(len(audio))/(2*local.SampleRate*3600), len(results.Text))
				}
				_, _ = fmt.Fprintf(stdout, "UNKNOWN: %v\n", err)
				return 1
			}
			score := scoreTranscriptWake(results.Text, calls, positionOn)
			hours := float64(len(audio)) / (2 * local.SampleRate * 3600)
			missedRate := 0.0
			if len(calls) > 0 {
				missedRate = float64(score.MissedCalls) / float64(len(calls))
			}
			item := wakeMeasurement{keyterms: keytermsOn, position: positionOn, score: score, hours: hours, missedRate: missedRate}
			_, _ = fmt.Fprintf(stdout, "keyterms=%s position=%s audio_hours=%.3f calls=%d false_wakes=%d false_wakes_per_hour=%.3f missed_calls=%d missed_rate=%.3f\n", onOff(keytermsOn), onOff(positionOn), hours, len(calls), score.FalseWakes, item.falseWakeRate(), score.MissedCalls, missedRate)
			if keytermsOn && positionOn {
				selected = &item
			}
			if !positionOn && score.FalseWakes == 0 {
				_, _ = fmt.Fprintln(stdout, "UNKNOWN: position-off control counted no false wakes")
				return 1
			}
		}
	}
	if selected == nil {
		_, _ = fmt.Fprintln(stdout, "UNKNOWN: keyterms=on and position=on are required for a verdict")
		return 1
	}
	switch {
	case selected.hours == 0:
		_, _ = fmt.Fprintln(stdout, "UNKNOWN: no audio was read")
	case selected.falseWakeRate() > .5 || selected.missedRate > .05:
		_, _ = fmt.Fprintln(stdout, "FAIL")
	default:
		_, _ = fmt.Fprintln(stdout, "PASS")
		return 0
	}
	return 1
}

type wakeMeasurement struct {
	keyterms, position bool
	score              wakeScore
	hours, missedRate  float64
}

func (m wakeMeasurement) falseWakeRate() float64 {
	if m.hours == 0 {
		return 0
	}
	return float64(m.score.FalseWakes) / m.hours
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
	var list []expectedCall
	if err := json.Unmarshal(data, &list); err == nil {
		return validateCalls(list)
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
	if len(calls) < 200 {
		return nil, fmt.Errorf("calls contain %d staged calls, fewer than 200", len(calls))
	}
	for _, call := range calls {
		if call.From < 0 || call.To <= call.From {
			return nil, fmt.Errorf("calls contain invalid span %.3f..%.3f", call.From, call.To)
		}
	}
	return calls, nil
}

func readMeasurementAudio(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("stat audio %s: %w", path, err)
	}
	var files []string
	if !info.IsDir() {
		files = []string{path}
	} else {
		err = filepath.WalkDir(path, func(file string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if !entry.IsDir() && strings.EqualFold(filepath.Ext(file), ".wav") {
				files = append(files, file)
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("walk audio %s: %w", path, err)
		}
		sort.Strings(files)
	}
	var all []byte
	for _, file := range files {
		pcm, err := local.ReadWAV(file)
		if err != nil {
			return nil, fmt.Errorf("read audio %s: %w", file, err)
		}
		chunk := make([]byte, 2*len(pcm))
		for i, sample := range pcm {
			binary.LittleEndian.PutUint16(chunk[2*i:], uint16(sample))
		}
		all = append(all, chunk...)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("audio %s holds no WAV file", path)
	}
	return all, nil
}

// measurementResults collects the live words the measurement needs without
// involving a recorder session or writing any transcript to disk.
type measurementResults struct {
	transcriptCallback
	mu       sync.Mutex
	offset   float64
	err      error
	closed   bool
	Text     []timedText
	Speakers []speakerSpan
}

func (r *measurementResults) Message(message *api.MessageResponse) error {
	if len(message.Channel.Alternatives) == 0 {
		return nil
	}
	alternative := message.Channel.Alternatives[0]
	text := strings.TrimSpace(alternative.Transcript)
	r.mu.Lock()
	defer r.mu.Unlock()
	if text != "" {
		words := make([]timedWord, 0, len(alternative.Words))
		for _, word := range alternative.Words {
			wordText := word.PunctuatedWord
			if wordText == "" {
				wordText = word.Word
			}
			words = append(words, timedWord{From: r.offset + word.Start, To: r.offset + word.End, Text: wordText})
		}
		r.Text = append(r.Text, timedText{From: r.offset + message.Start, To: r.offset + message.Start + message.Duration, Text: text, Words: words})
	}
	if message.IsFinal {
		for _, word := range alternative.Words {
			if word.Speaker == nil {
				continue
			}
			label := fmt.Sprintf("speaker-%d", *word.Speaker)
			r.Speakers = append(r.Speakers, speakerSpan{Label: label, From: r.offset + word.Start, To: r.offset + word.End})
		}
	}
	return nil
}

func (r *measurementResults) Error(*api.ErrorResponse) error {
	r.mu.Lock()
	r.err = fmt.Errorf("deepgram reported a stream error")
	r.mu.Unlock()
	return nil
}

func (r *measurementResults) Close(*api.CloseResponse) error {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	return nil
}

func (r *measurementResults) prepare(offset float64) {
	r.mu.Lock()
	r.offset, r.err, r.closed = offset, nil, false
	r.mu.Unlock()
}

func (r *measurementResults) streamState() (error, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err, r.closed
}

func streamMeasurement(ctx context.Context, audio []byte, keyterms []string, statusURL string, reconnect bool) (*measurementResults, error) {
	cfgStore, _, err := loadRuntimeConfig(config.PathFromEnvironment())
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	cfg := cfgStore.Get()
	provider, _, err := unitProviders.of(&cfg).Model(&cfg, config.RoleTranscription, cfg.Transcription.Model)
	if err != nil {
		return nil, fmt.Errorf("find Deepgram provider: %w", err)
	}
	key, err := provider.Credential(ctx)
	if err != nil {
		return nil, fmt.Errorf("read Deepgram credential: %w", err)
	}
	opts := &interfaces.LiveTranscriptionOptions{Model: "nova-3", Language: "en-US", Diarize: true, Punctuate: true, SmartFormat: true, Encoding: "linear16", SampleRate: local.SampleRate, Channels: 1, InterimResults: true, Keyterm: keyterms}
	results := &measurementResults{}
	parts := []struct {
		audio  []byte
		offset float64
	}{{audio: audio}}
	const frame = local.SampleRate * 2 / 10
	if reconnect && len(audio) > frame {
		cut := reconnectCut(len(audio), frame)
		if cut > 0 && cut < len(audio) {
			parts = []struct {
				audio  []byte
				offset float64
			}{
				{audio: audio[:cut]},
				{audio: audio[cut:], offset: float64(cut) / (2 * local.SampleRate)},
			}
		}
	}

	for _, part := range parts {
		results.prepare(part.offset)
		if err := streamMeasurementPart(ctx, part.audio, key, &cfg, opts, results, statusURL); err != nil {
			return results, err
		}
	}
	results.mu.Lock()
	defer results.mu.Unlock()
	results.Text = slices.Clone(results.Text)
	results.Speakers = slices.Clone(results.Speakers)
	return results, nil
}
func reconnectCut(length, frame int) int {
	return length / 2 / frame * frame
}

func streamMeasurementPart(ctx context.Context, audio []byte, key string, cfg *config.Config, options *interfaces.LiveTranscriptionOptions, results *measurementResults, statusURL string) error {
	socket, err := dialDeepgramLive(ctx, key, &interfaces.ClientOptions{Host: liveTranscriptionHost(cfg), EnableKeepAlive: true}, options, results, deepgramWriteTimeout)
	if err != nil {
		return fmt.Errorf("open Deepgram stream: %w", err)
	}

	const frame = local.SampleRate * 2 / 10
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	statusTick := time.NewTicker(measurementStatusEvery)
	defer statusTick.Stop()
	for from := 0; from < len(audio); from += frame {
		to := min(from+frame, len(audio))
		if _, err := socket.Write(audio[from:to]); err != nil {
			_ = socket.Close()
			return fmt.Errorf("write Deepgram audio: %w", err)
		}
		select {
		case <-statusTick.C:
			if err := checkSafeUnit(ctx, statusURL); err != nil {
				_ = socket.Close()
				return err
			}
		case <-tick.C:
		case <-ctx.Done():
			_ = socket.Close()
			return ctx.Err()
		}
	}
	if err := socket.Finalize(); err != nil {
		_ = socket.Close()
		return fmt.Errorf("finalize Deepgram stream: %w", err)
	}
	if err := socket.CloseGracefully(10 * time.Second); err != nil {
		return fmt.Errorf("complete Deepgram stream: %w", err)
	}
	if err, closed := results.streamState(); err != nil {
		return err
	} else if !closed {
		return fmt.Errorf("deepgram stream closed without completion")
	}
	if err := checkSafeUnit(ctx, statusURL); err != nil {
		return err
	}
	return nil
}

// runMeasureLabels compares Deepgram diarization against the hand labels.
func runMeasureLabels(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("measure labels", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var audioPath, vendors, labelsPath, statusURL string
	flags.StringVar(&audioPath, "audio", "", "16 kHz mono PCM16 WAV meeting audio")
	flags.StringVar(&vendors, "vendors", "", "comma-separated vendors; only deepgram is supported")
	flags.StringVar(&labelsPath, "labels", "", "hand labels JSON (default: <audio>.labels.json)")
	flags.StringVar(&statusURL, "status-url", defaultStatusURL, "the local /api/status endpoint; it must say paused with no active recorder session")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if audioPath == "" || vendors != "deepgram" {
		_, _ = fmt.Fprintln(stderr, "measure labels: give -audio FILE -vendors deepgram")
		return 2
	}
	if labelsPath == "" {
		labelsPath = audioPath + ".labels.json"
	}
	if err := checkSafeUnit(context.Background(), statusURL); err != nil {
		_, _ = fmt.Fprintf(stdout, "UNKNOWN: %v\n", err)
		return 1
	}
	reference, err := readHandLabels(labelsPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "measure labels: %v\n", err)
		return 1
	}
	audio, err := readMeasurementAudio(audioPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "measure labels: %v\n", err)
		return 1
	}

	results, err := streamMeasurement(context.Background(), audio, nil, statusURL, true)
	if err != nil {
		if results != nil {
			_, _ = fmt.Fprintf(stdout, "vendor=deepgram transcript_results=%d diarization_words=%d interrupted=true\n", len(results.Text), len(results.Speakers))
		}
		_, _ = fmt.Fprintf(stdout, "UNKNOWN: %v\n", err)
		return 1
	}
	score := scoreLabels(reference, results.Speakers, float64(reconnectCut(len(audio), local.SampleRate*2/10))/(2*local.SampleRate))
	_, _ = fmt.Fprintf(stdout, "vendor=deepgram der=%.3f missed_speech=%.3f false_alarm=%.3f speaker_confusion=%.3f stable_labels=%t control=%t\n", score.Missed+score.FalseAlarm+score.Confusion, score.Missed, score.FalseAlarm, score.Confusion, score.Stable, score.Control)
	_, _ = fmt.Fprintln(stdout, score.Verdict)
	if score.Verdict != "PASS" {
		return 1
	}
	return 0
}

func readHandLabels(path string) ([]labelSpan, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read labels %s: %w", path, err)
	}
	var labels []labelSpan
	if err := json.Unmarshal(data, &labels); err == nil {
		return validateLabels(labels)
	}
	var document struct {
		Segments []labelSpan `json:"segments"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		return nil, fmt.Errorf("decode labels %s: %w", path, err)
	}
	return validateLabels(document.Segments)
}

func validateLabels(labels []labelSpan) ([]labelSpan, error) {
	if len(labels) == 0 {
		return nil, fmt.Errorf("labels hold no speaker segment")
	}
	speakers := make(map[string]bool)
	hasControl := false
	for _, label := range labels {
		if strings.TrimSpace(label.Speaker) == "" || label.From < 0 || label.To <= label.From {
			return nil, fmt.Errorf("labels contain invalid segment %q %.3f..%.3f", label.Speaker, label.From, label.To)
		}
		speakers[label.Speaker] = true
		hasControl = hasControl || label.Control
	}
	if len(speakers) < 4 || len(speakers) > 8 {
		return nil, fmt.Errorf("labels contain %d speakers, not 4 to 8", len(speakers))
	}
	if !hasControl {
		return nil, fmt.Errorf("labels contain no one-speaker control stretch")
	}
	return labels, nil
}
