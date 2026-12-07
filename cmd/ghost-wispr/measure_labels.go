package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"

	"github.com/sjawhar/ghost-wispr/internal/wake/local"
)

const (
	handLabelsMinSpeakers = 4
	handLabelsMaxSpeakers = 8
)

// labelsRun is one completed or interrupted run of a meeting through
// Deepgram. samples counts only audio Deepgram accepted; cut is the sample
// where the second socket takes over (labelsReconnectCut), 0 before the audio
// is read; words are the final words collected.
type labelsRun struct {
	samples, cut int
	words        []labelWord
	final        bool
}

// labelsStreamer streams a meeting to Deepgram. Its implementation keeps the
// test seam at the vendor boundary: the command still owns flags, status
// checks, hand labels, scoring and reporting.
type labelsStreamer interface {
	Stream(context.Context, string, *measurementStatus) (labelsRun, error)
}

type labelsStreamFunc func(context.Context, string, *measurementStatus) (labelsRun, error)

func (f labelsStreamFunc) Stream(ctx context.Context, audio string, status *measurementStatus) (labelsRun, error) {
	return f(ctx, audio, status)
}

// runMeasureLabels scores Deepgram's speaker labels on a recorded meeting
// against hand labels, with the recorder paused:
//
//	ghost-wispr measure labels -audio FILE -vendors deepgram [-labels FILE]
//
// -audio is a 16 kHz mono 16-bit WAV of the meeting, and -labels its hand
// labels, by default <audio>.labels.json beside it (readHandLabels). The
// meeting goes to Deepgram in real time with the recorder's live options over
// two sockets, the second from the 100 ms frame that holds the meeting's
// middle, as a reconnect would (streamLabels). The report gives DER's missed
// speech, false alarm and speaker confusion (scoreLabels), and each speaker's
// label on each of their turns before and after the reconnect. It passes only
// when confusion is at most 15 % and every speaker keeps one label across a
// pause and across the reconnect, and is UNKNOWN when a control stretch of one
// speaker alone does not get exactly one label (labelsVerdict).
//
// Before it reads the labels or the audio, and every 30 seconds while it
// streams, it requires -status-url (http://localhost:8080/api/status by
// default) to report a paused recorder with no active session. When that
// read fails or recording starts, it prints the audio sent and the final words
// collected, then UNKNOWN.
func runMeasureLabels(args []string, stdout, stderr io.Writer) int {
	return runMeasureLabelsFor(args, stdout, stderr, liveLabelsStreamer{})
}

// labelsOptions are the labels measurement's flags.
type labelsOptions struct {
	audio, vendors, labels, statusURL string
}

func labelsFlags(o *labelsOptions, stderr io.Writer) *flag.FlagSet {
	flags := flag.NewFlagSet("measure labels", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&o.audio, "audio", "", "16 kHz mono PCM16 WAV of the meeting")
	flags.StringVar(&o.vendors, "vendors", "", "comma-separated vendors to score: deepgram")
	flags.StringVar(&o.labels, "labels", "", "the hand labels' JSON (default: <audio>.labels.json)")
	flags.StringVar(&o.statusURL, "status-url", defaultStatusURL, "the local /api/status endpoint; it must say paused with no active recorder session")
	return flags
}

func runMeasureLabelsFor(args []string, stdout, stderr io.Writer, streamer labelsStreamer) int {
	var o labelsOptions
	if err := labelsFlags(&o, stderr).Parse(args); err != nil {
		return 2
	}
	if o.audio == "" || o.vendors == "" {
		_, _ = fmt.Fprintln(stderr, "measure labels: give -audio FILE -vendors deepgram")
		return 2
	}
	if err := labelsVendors(o.vendors); err != nil {
		_, _ = fmt.Fprintf(stderr, "measure labels: %v\n", err)
		return 2
	}
	labelsPath := o.labels
	if labelsPath == "" {
		labelsPath = o.audio + ".labels.json"
	}

	// This is deliberately before the labels or the audio are read. A
	// measurement that loses this race must never read a meeting or send it
	// to a provider.
	if err := checkSafeUnit(context.Background(), o.statusURL); err != nil {
		_, _ = fmt.Fprintf(stdout, "UNKNOWN: %v\n", err)
		return 1
	}
	reference, err := readHandLabels(labelsPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "measure labels: %v\n", err)
		return 1
	}

	status := newMeasurementStatus(o.statusURL)
	stopPolling := status.startPolling()
	run, err := streamer.Stream(context.Background(), o.audio, status)
	if err == nil && !run.final {
		err = errors.New("deepgram stream ended before final completion")
	}
	pollErr := stopPolling()
	if err == nil {
		err = pollErr
	}
	if err != nil {
		printLabelsPartial(stdout, run)
		_, _ = fmt.Fprintf(stdout, "UNKNOWN: %v\n", err)
		return 1
	}

	score := scoreLabels(reference, run.words, float64(run.cut)/local.SampleRate)
	printLabelsScore(stdout, run, &score)
	verdict := labelsVerdict(&score)
	_, _ = fmt.Fprintln(stdout, verdict)
	if verdict != "PASS" {
		return 1
	}
	return 0
}

// labelsVendors checks -vendors, a comma-separated list: only Deepgram is
// measured.
func labelsVendors(raw string) error {
	for _, vendor := range strings.Split(raw, ",") {
		if strings.TrimSpace(vendor) != "deepgram" {
			return fmt.Errorf("-vendors %q: only deepgram is measured", raw)
		}
	}
	return nil
}

// readHandLabels reads a meeting's hand labels: a JSON array of stretches,
// {"speaker": "A", "from": 0.0, "to": 3.0, "control": true}, in seconds from
// the meeting's start, or an object that holds that array as "segments".
func readHandLabels(path string) ([]handLabel, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read labels %s: %w", path, err)
	}
	var labels []handLabel
	if err := json.Unmarshal(data, &labels); err != nil {
		var document struct {
			Segments []handLabel `json:"segments"`
		}
		if err := json.Unmarshal(data, &document); err != nil {
			return nil, fmt.Errorf("decode labels %s: %w", path, err)
		}
		labels = document.Segments
	}
	if err := validateHandLabels(labels); err != nil {
		return nil, fmt.Errorf("labels %s: %w", path, err)
	}
	return labels, nil
}

// validateHandLabels requires 4 to 8 speakers, a non-empty stretch for each
// label, and at least one control stretch, which no other speaker's stretch
// overlaps: one speaker alone.
func validateHandLabels(labels []handLabel) error {
	speakers := make(map[string]bool)
	controls := 0
	for _, label := range labels {
		if strings.TrimSpace(label.Speaker) == "" || label.From < 0 || label.To <= label.From {
			return fmt.Errorf("invalid stretch %q %.3f-%.3f s", label.Speaker, label.From, label.To)
		}
		speakers[label.Speaker] = true
		if label.Control {
			controls++
		}
	}
	if len(speakers) < handLabelsMinSpeakers || len(speakers) > handLabelsMaxSpeakers {
		return fmt.Errorf("%d speakers, not %d to %d", len(speakers), handLabelsMinSpeakers, handLabelsMaxSpeakers)
	}
	if controls == 0 {
		return errors.New(`no control stretch: mark a stretch of one speaker alone "control": true`)
	}
	for _, control := range labels {
		if !control.Control {
			continue
		}
		for _, other := range labels {
			if other.Speaker != control.Speaker && other.From < control.To && control.From < other.To {
				return fmt.Errorf("control stretch of %s at %.3f-%.3f s overlaps %s: a control is one speaker alone",
					control.Speaker, control.From, control.To, other.Speaker)
			}
		}
	}
	return nil
}

func printLabelsPartial(out io.Writer, run labelsRun) {
	_, _ = fmt.Fprintf(out, "vendor=deepgram audio_samples=%d audio_seconds=%.3f reconnect_at=%.3f final_words=%d completed=%t interrupted=true\n",
		run.samples, float64(run.samples)/local.SampleRate, float64(run.cut)/local.SampleRate, len(run.words), run.final)
}

func printLabelsScore(out io.Writer, run labelsRun, score *labelsScore) {
	control := "untrusted"
	if score.trusted() {
		control = "trusted"
	}
	_, _ = fmt.Fprintf(out, "vendor=deepgram audio_seconds=%.3f reconnect_at=%.3f final_words=%d speech_seconds=%.3f der=%.3f missed_speech=%.3f false_alarm=%.3f speaker_confusion=%.3f control=%s\n",
		float64(run.samples)/local.SampleRate, float64(run.cut)/local.SampleRate, len(run.words), score.speech,
		score.missed+score.falseAlarm+score.confusion, score.missed, score.falseAlarm, score.confusion, control)
	for _, speaker := range score.speakers {
		_, _ = fmt.Fprintf(out, "speaker=%s before=%s after=%s pause=%s reconnect=%s\n",
			speaker.speaker, formatLabels(speaker.before), formatLabels(speaker.after), speaker.pause(), speaker.reconnect())
	}
}

// liveLabelsStreamer streams the meeting to Deepgram with the recorder's live
// options, diarization included (liveTranscriptionOptions), and its config's
// Deepgram host and credential.
type liveLabelsStreamer struct{}

func (liveLabelsStreamer) Stream(ctx context.Context, audio string, status *measurementStatus) (labelsRun, error) {
	if err := status.Check(true); err != nil {
		return labelsRun{}, err
	}
	pcm, err := local.ReadWAV(audio)
	if err != nil {
		return labelsRun{}, fmt.Errorf("read audio %s: %w", audio, err)
	}
	deepgram, err := loadMeasurementDeepgram(ctx)
	if err != nil {
		return labelsRun{}, err
	}
	options := liveTranscriptionOptions(&deepgram.cfg, local.SampleRate, nil)
	open := func(ctx context.Context, callback api.LiveMessageCallback) (measurementSocket, error) {
		socket, err := deepgram.dial(ctx, options, callback)
		if err != nil {
			return nil, err
		}
		return socket, nil
	}
	sender := newMeasurementSender(time.Now())
	defer sender.stop()
	return streamLabels(ctx, pcm, open, sender, status)
}

// measurementSocketOpener opens one Deepgram socket whose messages go to callback.
type measurementSocketOpener func(ctx context.Context, callback api.LiveMessageCallback) (measurementSocket, error)

// labelsReconnectCut is the sample where a meeting of samples reconnects: the
// start of the 100 ms frame that holds its middle, so the first socket takes
// whole frames. A 10.1 s meeting reconnects at 5.0 s, not 5.05 s.
func labelsReconnectCut(samples int) int {
	return samples / 2 / measurementFrameSamples * measurementFrameSamples
}

// streamLabels sends the meeting pcm over two sockets in turn, as one stream
// with a reconnect at labelsReconnectCut: the first socket takes the audio
// before the cut and the second the rest. Each socket must complete
// (completeMeasurementStream) before the next opens. The second socket's words
// are timed from the cut, so a speaker's label on each side of it is
// Deepgram's answer across a reconnect. sender keeps one pace for both, so the
// audio of the time the reconnect took goes at once, as the recorder sends
// what it held during a reconnect.
func streamLabels(ctx context.Context, pcm []int16, open measurementSocketOpener, sender *measurementSender, status *measurementStatus) (labelsRun, error) {
	run := labelsRun{cut: labelsReconnectCut(len(pcm))}
	if run.cut == 0 {
		return run, fmt.Errorf("%.3f s of audio is too short to reconnect in", float64(len(pcm))/local.SampleRate)
	}
	for _, part := range [2][2]int{{0, run.cut}, {run.cut, len(pcm)}} {
		results := &labelsResults{offset: float64(part[0]) / local.SampleRate}
		socket, err := open(ctx, results)
		if err != nil {
			return run, err
		}
		sent, err := sender.send(ctx, socket, &results.measurementStream, pcm[part[0]:part[1]], status)
		run.samples += sent
		if err != nil {
			_ = socket.Close()
		} else {
			err = completeMeasurementStream(socket, &results.measurementStream, status)
		}
		run.words = results.appendWords(run.words)
		if err != nil {
			return run, err
		}
	}
	run.final = true
	return run, nil
}

// labelsResults keeps one socket's final words with the speaker Deepgram gave
// each, timed from the meeting's start: offset is where the socket's audio
// starts in the meeting.
type labelsResults struct {
	measurementStream
	offset float64
	words  []labelWord
}

// Message keeps a final result's words. An interim result's speakers are a
// guess that its final revises, so they never enter the score.
func (r *labelsResults) Message(message *api.MessageResponse) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if message.FromFinalize {
		r.final = true
	}
	if !message.IsFinal || len(message.Channel.Alternatives) == 0 {
		return nil
	}
	for _, word := range message.Channel.Alternatives[0].Words {
		speaker := noDeepgramSpeaker
		if word.Speaker != nil {
			speaker = *word.Speaker
		}
		r.words = append(r.words, labelWord{From: r.offset + word.Start, To: r.offset + word.End, Speaker: speaker})
	}
	return nil
}

// appendWords appends the words kept so far to words.
func (r *labelsResults) appendWords(words []labelWord) []labelWord {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append(words, r.words...)
}
