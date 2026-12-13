package main

import (
	"cmp"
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
)

// measurementFrameSamples is one 100 ms frame of the audio a measurement
// streams to Deepgram.
const measurementFrameSamples = local.SampleRate / 10

// transcriptRun is one completed or interrupted Deepgram run. files and
// samples count the corpus's files and audio the run reached, each once,
// whatever a reconnect sent again; reconnects are its connections' drops, each
// with the cut where the next connection started (heardResults); and
// finalDrop is a drop after Deepgram had finalized all the corpus, which
// needed no new connection (Stream).
type transcriptRun struct {
	files, samples int
	text           []timedText
	final          bool
	reconnects     []transcriptReconnect
	finalDrop      *transcriptReconnect
}

// transcriptMaxReconnects is how often a stream may reconnect after Deepgram
// dropped it: the next drop ends the run UNKNOWN.
const transcriptMaxReconnects = 3

// transcriptReconnect is one drop of a stream's connection and the connection
// that replaced it. SentTo is how far into the corpus the dropped connection
// had sent audio, and CutSample the corpus sample the new connection starts at
// (Cut, in seconds), inside ResumeFile: a seam no result of the dropped
// connection splits (transcriptSeam). The new connection sends the audio from
// Cut to SentTo again, and the score counts the dropped connection's results
// before Cut and the new one's from it (heardResults). For a final drop, Cut is
// where the last final result ends.
type transcriptReconnect struct {
	SentTo     float64 `json:"sent_to"`
	Cut        float64 `json:"cut"`
	CutSample  int     `json:"cut_sample"`
	ResumeFile string  `json:"resume_file"`
	Error      string  `json:"error"`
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
// Each keyterms setting is one real-time Nova-3 stream, as the recorder would
// send it, scored with the position rule on and off, so interim and final
// hypotheses both enter the score.
func runMeasureTranscript(args []string, stdout, stderr io.Writer) int {
	return runMeasureTranscriptFor(args, stdout, stderr, newLiveTranscriptStreamer())
}

// transcriptOptions are the transcript measurement's flags.
type transcriptOptions struct {
	mode, audio, calls, keyterms, position, statusURL, save, saved string
}

// transcriptFlags defines the transcript measurement's flags into o. The
// measure command's router reads the same definitions to pick a parser.
func transcriptFlags(o *transcriptOptions, stderr io.Writer) *flag.FlagSet {
	flags := flag.NewFlagSet("measure wake", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&o.mode, "mode", "transcript", "what to measure: transcript")
	flags.StringVar(&o.audio, "audio", "", "directory of 16 kHz mono PCM16 WAV audio")
	flags.StringVar(&o.calls, "calls", "", "JSON array of expected calls with from and to seconds")
	flags.StringVar(&o.keyterms, "keyterms", "on,off", "the keyterms streams: on,off, or on for the verdict's stream alone, in half the time")
	flags.StringVar(&o.position, "position", "on,off", "comma-separated wake-position modes: on,off")
	flags.StringVar(&o.statusURL, "status-url", defaultStatusURL, "the local /api/status endpoint; it must say paused with no active recorder session")
	flags.StringVar(&o.save, "save", "", "a directory to create, that does not exist, for each stream's results: keyterms-on.json, and keyterms-off.json when that stream runs")
	flags.StringVar(&o.saved, "saved", "", "score the results -save wrote in this directory, in place of -audio: no status read and no stream; give the -keyterms the saving run had")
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
	switch {
	case o.saved != "" && (audioPath != "" || o.save != ""):
		_, _ = fmt.Fprintln(stderr, "measure wake -mode transcript: -saved scores saved results; give it no -audio or -save")
		return 2
	case callsPath == "" || audioPath == "" && o.saved == "":
		_, _ = fmt.Fprintln(stderr, "measure wake -mode transcript: give -audio and -calls, or -saved and -calls")
		return 2
	}
	if o.save != "" {
		if _, err := os.Lstat(o.save); err == nil {
			_, _ = fmt.Fprintf(stderr, "measure wake: -save %s: exists; give a directory that does not, so no earlier run's results are overwritten\n", o.save)
			return 2
		} else if !errors.Is(err, fs.ErrNotExist) {
			_, _ = fmt.Fprintf(stderr, "measure wake: -save %s: %v\n", o.save, err)
			return 2
		}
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
	// The verdict is keyterms on, position on, and needs its position-off control: a run may stream
	// keyterms on alone, the verdict's stream in half the time, but never keyterms off alone.
	switch {
	case len(positions) != 2:
		_, _ = fmt.Fprintln(stderr, "measure wake -mode transcript: -position must be on,off: the verdict needs position on and its position-off control")
		return 2
	case !keyterms[0]:
		_, _ = fmt.Fprintln(stderr, "measure wake -mode transcript: -keyterms off gives no verdict: give on, or on,off")
		return 2
	}

	var files []string
	if o.saved == "" {
		// This is deliberately before calls or audio are read. A measurement that
		// loses this race must never inspect a corpus or send it to a provider.
		if err := checkSafeUnit(context.Background(), statusURL); err != nil {
			_, _ = fmt.Fprintf(stdout, "UNKNOWN: %v\n", err)
			return 1
		}
		if files, err = transcriptAudioFiles(audioPath); err != nil {
			_, _ = fmt.Fprintf(stderr, "measure wake: %v\n", err)
			return 1
		}
	}
	calls, err := readExpectedCalls(callsPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "measure wake: %v\n", err)
		return 1
	}

	// The save directory is made before the status polling starts, so a run that cannot save reads
	// no status it would have to report.
	if o.save != "" {
		if err := os.Mkdir(o.save, 0o750); err != nil {
			_, _ = fmt.Fprintf(stderr, "measure wake: -save: %v\n", err)
			return 1
		}
	}
	// -saved scores the results an earlier run saved: it reads no status, as
	// it reads no corpus and sends nothing to a provider.
	var status *measurementStatus
	var stopPolling func() error
	if o.saved != "" {
		if streamer, stopPolling, err = savedTranscriptStreamer(o.saved, keyterms); err != nil {
			_, _ = fmt.Fprintf(stderr, "measure wake: %v\n", err)
			return 1
		}
	} else {
		status = newMeasurementStatus(statusURL)
		stopPolling = status.startPolling()
	}
	partial := func(keyterms bool, run *transcriptRun) {
		for _, positionOn := range positions {
			printTranscriptPartial(stdout, keyterms, positionOn, run)
		}
	}

	// The verdict reads only the keyterms-on stream, scored with position on, and its own
	// position-off control. The keyterms-off stream, when it runs, is a comparison: its counts are
	// printed, and an error, an incomplete stream, a status failure or a silent control of its own is
	// printed as the comparison's UNKNOWN, never as the verdict's. One stream for each keyterms
	// setting serves both position settings: -position changes only how its results are scored.
	type scoredRun struct {
		score             wakeScore
		hours, missedRate float64
	}
	verdict := map[bool]scoredRun{} // keyterms-on, by position
	// Reporting and saving are independent. A save that fails is reported on stderr and makes the
	// run exit 1; it never stops a stream's lines, its end, or a status failure from being printed.
	saveFailed := false
	saveErr := func(err error) {
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "measure wake: -save: %v\n", err)
			saveFailed = true
		}
	}
	// printed is the status failure a stream's line reports, and held the one a saved stream file
	// holds; the status keeps the first failure it reads, so there is at most one.
	var printed, held error
	// end stops the status polling once the run streams no more, and ends the run with last, its
	// final line, and code. A status failure no stream's line reports was read after the last
	// stream: it is printed as `status after the streams:` before last, and changes no verdict.
	// outcome.json keeps the status failure no saved stream file holds.
	end := func(last string, code int) int {
		late := stopPolling()
		if printed != nil {
			late = nil // the failure a stream's line reports
		}
		if o.save != "" {
			kept := late
			if held == nil && printed != nil {
				kept = printed
			}
			saveErr(saveOutcome(o.save, kept))
		}
		if late != nil {
			_, _ = fmt.Fprintf(stdout, "status after the streams: %v\n", late)
		}
		_, _ = fmt.Fprintln(stdout, last)
		if saveFailed {
			return 1
		}
		return code
	}
	for _, keytermsOn := range keyterms {
		run, streamErr := streamer.Stream(context.Background(), files, transcriptKeyterms(keytermsOn), status)
		if streamErr == nil && !run.final {
			streamErr = errors.New("deepgram stream ended before final completion")
		}
		// A status failure the recorder read while this stream ran belongs to this stream: its
		// error, or beside the error it ended on, unless that error is the failure itself.
		failure := status.Err()
		if failure != nil {
			printed = failure
			switch {
			case streamErr == nil:
				streamErr = failure
			case !errors.Is(streamErr, failure):
				streamErr = fmt.Errorf("%w; %w", streamErr, failure)
			}
		}
		// A stream's results, and the error it ended on, are saved whether or
		// not it completed, so an interrupted run's results can be read too.
		if o.save != "" {
			if err := saveTranscriptRun(o.save, keytermsOn, &run, streamErr); err != nil {
				saveErr(err)
			} else if failure != nil {
				held = failure
			}
		}
		printTranscriptReconnects(stdout, keytermsOn, run.reconnects)
		printTranscriptFinalDrop(stdout, keytermsOn, run.finalDrop)
		if streamErr != nil {
			partial(keytermsOn, &run)
			if keytermsOn {
				return end(fmt.Sprintf("UNKNOWN: %v", streamErr), 1)
			}
			_, _ = fmt.Fprintf(stdout, "comparison keyterms=off UNKNOWN: %v\n", streamErr)
		} else {
			hours := float64(run.samples) / local.SampleRate / 3600
			heard := heardResults(run.text, run.seams())
			for _, positionOn := range positions {
				score := scoreTranscriptWake(heard, calls, positionOn)
				missedRate := float64(score.MissedCalls) / float64(len(calls))
				if keytermsOn {
					verdict[positionOn] = scoredRun{score: score, hours: hours, missedRate: missedRate}
				}
				_, _ = fmt.Fprintf(stdout, "keyterms=%s position=%s audio_files=%d audio_hours=%.3f calls=%d false_wakes=%d false_wakes_per_hour=%.3f missed_calls=%d missed_rate=%.3f\n",
					onOff(keytermsOn), onOff(positionOn), run.files, hours, len(calls), score.FalseWakes, falseWakeRate(score, hours), score.MissedCalls, missedRate)
				printTranscriptEvents(stdout, keytermsOn, positionOn, heard, calls, score)
				if !keytermsOn && !positionOn && score.FalseWakes == 0 {
					_, _ = fmt.Fprintln(stdout, "comparison keyterms=off UNKNOWN: position-off control counted no false wakes")
				}
			}
		}
		// A stream whose results could not be saved ends the run: its lines are printed above.
		if saveFailed {
			return end(fmt.Sprintf("UNKNOWN: the keyterms=%s stream's results could not be saved (-save)", onOff(keytermsOn)), 1)
		}
	}

	selected, control := verdict[true], verdict[false]
	switch {
	case control.score.FalseWakes == 0:
		return end("UNKNOWN: position-off control counted no false wakes", 1)
	case selected.hours < transcriptMinimumHours:
		return end(fmt.Sprintf("UNKNOWN: %.3f h of audio, fewer than %d h", selected.hours, transcriptMinimumHours), 1)
	case falseWakeRate(selected.score, selected.hours) > .5 || selected.missedRate > .05:
		return end("FAIL", 1)
	default:
		return end("PASS", 0)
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

func printTranscriptPartial(out io.Writer, keyterms, position bool, run *transcriptRun) {
	_, _ = fmt.Fprintf(out, "keyterms=%s position=%s audio_files=%d audio_samples=%d audio_seconds=%.3f transcript_results=%d completed=%t interrupted=true\n",
		onOff(keyterms), onOff(position), run.files, run.samples, float64(run.samples)/local.SampleRate, len(run.text), run.final)
}

// printTranscriptReconnects prints each reconnect of a stream: how far the dropped connection had
// sent, its cut, the seam the new connection starts at, in seconds and as a corpus sample, the file
// that sample is in, the audio the new connection is to send again, and the error the old
// connection ended on.
func printTranscriptReconnects(out io.Writer, keyterms bool, reconnects []transcriptReconnect) {
	for i, r := range reconnects {
		_, _ = fmt.Fprintf(out, "reconnect keyterms=%s n=%d sent_to=%.3f cut=%.3f cut_sample=%d resume_file=%s resend_seconds=%.3f error=%q\n",
			onOff(keyterms), i+1, r.SentTo, r.Cut, r.CutSample, r.ResumeFile, max(0, r.SentTo-r.Cut), r.Error)
	}
}

// printTranscriptFinalDrop prints a stream's drop after Deepgram had finalized all the corpus, if
// it had one: how far the connection had sent (the corpus's end), its cut in seconds and as a
// corpus sample, and the error it ended on. No connection replaced it, and the stream is complete.
func printTranscriptFinalDrop(out io.Writer, keyterms bool, drop *transcriptReconnect) {
	if drop != nil {
		_, _ = fmt.Fprintf(out, "final_drop keyterms=%s sent_to=%.3f cut=%.3f cut_sample=%d error=%q\n",
			onOff(keyterms), drop.SentTo, drop.Cut, drop.CutSample, drop.Error)
	}
}

// seams are the cuts of run's reconnects, in order (heardResults).
func (run *transcriptRun) seams() []float64 {
	seams := make([]float64, len(run.reconnects))
	for i, r := range run.reconnects {
		seams[i] = r.Cut
	}
	return seams
}

// printTranscriptEvents prints each false wake of a score, with its wake phrase's span, whether
// Deepgram's result was final, and its text, and each missed call, with its span and what Deepgram
// wrote over it in its final results (heardOver).
func printTranscriptEvents(out io.Writer, keyterms, position bool, results []timedText, calls []expectedCall, score wakeScore) {
	for _, wake := range score.FalseWake {
		_, _ = fmt.Fprintf(out, "false_wake keyterms=%s position=%s at=%.3f to=%.3f final=%t text=%q\n",
			onOff(keyterms), onOff(position), wake.From, wake.To, wake.Result.Final, wake.Result.Text)
	}
	for _, i := range score.Missed {
		_, _ = fmt.Fprintf(out, "missed_call keyterms=%s position=%s call=%d from=%.3f to=%.3f heard=%q\n",
			onOff(keyterms), onOff(position), i, calls[i].From, calls[i].To, heardOver(results, calls[i]))
	}
}

// savedTranscriptRun is one stream's results as -save writes them: the files and samples it sent,
// whether Deepgram completed it, the error it ended on, if any, its reconnects, and each result,
// interim and final, with the connection that heard it.
type savedTranscriptRun struct {
	Keyterms   string                `json:"keyterms"`
	Files      int                   `json:"audio_files"`
	Samples    int                   `json:"audio_samples"`
	Final      bool                  `json:"final"`
	Error      string                `json:"error,omitempty"`
	Reconnects []transcriptReconnect `json:"reconnects,omitempty"`
	FinalDrop  *transcriptReconnect  `json:"final_drop,omitempty"`
	Results    []timedText           `json:"results"`
}

// savedOutcome is how a run ended once it streamed no more (outcome.json): a status failure the
// recorder read after the last stream, if any.
type savedOutcome struct {
	StatusError string `json:"status_error,omitempty"`
}

func savedRunPath(dir string, keyterms bool) string {
	return filepath.Join(dir, "keyterms-"+onOff(keyterms)+".json")
}

// saveJSON writes value as DIR/NAME, through a file beside it that is renamed into place once whole.
func saveJSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", data, 0o640); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// saveTranscriptRun writes run, and the error its stream ended on, as DIR/keyterms-on.json or
// keyterms-off.json.
func saveTranscriptRun(dir string, keyterms bool, run *transcriptRun, streamErr error) error {
	saved := savedTranscriptRun{Keyterms: onOff(keyterms), Files: run.files, Samples: run.samples, Final: run.final,
		Reconnects: run.reconnects, FinalDrop: run.finalDrop, Results: run.text}
	if streamErr != nil {
		saved.Error = streamErr.Error()
	}
	return saveJSON(savedRunPath(dir, keyterms), saved)
}

// saveOutcome writes how a run ended once it streamed no more, a status failure read after the last
// stream or none, as DIR/outcome.json.
func saveOutcome(dir string, statusErr error) error {
	var outcome savedOutcome
	if statusErr != nil {
		outcome.StatusError = statusErr.Error()
	}
	return saveJSON(filepath.Join(dir, "outcome.json"), outcome)
}

func readSaved(path string, value any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read saved run %s: %w", path, err)
	}
	if err := json.Unmarshal(data, value); err != nil {
		return fmt.Errorf("read saved run %s: %w", path, err)
	}
	return nil
}

// savedTranscriptStreamer reads what -save wrote in dir for the keyterms settings a run streamed, in
// its order, as far as the run that wrote it got: the keyterms-on stream's file; once that stream
// completed, the keyterms-off stream's when the run streamed it, whether or not it completed; and
// outcome.json. It returns a streamer that gives each keyterms setting its saved run and the error
// it ended on, and the stop that gives the saved status failure read after the last stream, so the
// run scores and ends as the run that saved it did.
func savedTranscriptStreamer(dir string, settings []bool) (transcriptStreamer, func() error, error) {
	runs := map[bool]savedTranscriptRun{}
	for _, keyterms := range settings {
		var saved savedTranscriptRun
		path := savedRunPath(dir, keyterms)
		if err := readSaved(path, &saved); err != nil {
			return nil, nil, err
		}
		if saved.Keyterms != onOff(keyterms) {
			return nil, nil, fmt.Errorf("read saved run %s: it holds keyterms=%q", path, saved.Keyterms)
		}
		runs[keyterms] = saved
		if keyterms && (saved.Error != "" || !saved.Final) {
			break
		}
	}
	var outcome savedOutcome
	if err := readSaved(filepath.Join(dir, "outcome.json"), &outcome); err != nil {
		return nil, nil, err
	}
	stream := transcriptStreamFunc(func(_ context.Context, _ []string, keyterms []string, _ *measurementStatus) (transcriptRun, error) {
		saved := runs[len(keyterms) > 0]
		run := transcriptRun{files: saved.Files, samples: saved.Samples, final: saved.Final, text: saved.Results,
			reconnects: saved.Reconnects, finalDrop: saved.FinalDrop}
		if saved.Error != "" {
			return run, errors.New(saved.Error)
		}
		return run, nil
	})
	stop := func() error {
		if outcome.StatusError != "" {
			return errors.New(outcome.StatusError)
		}
		return nil
	}
	return stream, stop, nil
}

// liveTranscriptStreamer is the concrete Nova-3 stream. It reads one WAV at a
// time and reuses one frame buffer, so a corpus never needs a second, combined
// audio allocation merely to replay it in real time. open gives the opener of
// a keyterms setting's connections, paceFrom the time its audio is paced from
// (a time long past sends it at once), redial the wait before a new
// connection after a drop, and seamGap the shortest gap between words that a
// new connection may start in (transcriptSeam).
type liveTranscriptStreamer struct {
	open     func(ctx context.Context, keyterms []string) (measurementSocketOpener, error)
	paceFrom func() time.Time
	redial   time.Duration
	seamGap  float64
}

// transcriptSeamGap is the shortest gap between a dropped connection's words, in seconds, that its
// replacement starts in: the replacement's first sample lies half of it or more from either word,
// so it starts in the pause and no word of the audio it hears again is cut.
const transcriptSeamGap = 0.5

// newLiveTranscriptStreamer streams to the recorder's Deepgram, with its config's host and
// credential, in real time, waits 5 s before a new connection, and starts one in a pause of at
// least transcriptSeamGap.
func newLiveTranscriptStreamer() *liveTranscriptStreamer {
	return &liveTranscriptStreamer{open: openTranscriptDeepgram, paceFrom: time.Now, redial: 5 * time.Second, seamGap: transcriptSeamGap}
}

// openTranscriptDeepgram reads the recorder's Deepgram host and credential once and returns the
// opener of keyterms' connections, with the recorder's live options.
func openTranscriptDeepgram(ctx context.Context, keyterms []string) (measurementSocketOpener, error) {
	deepgram, err := loadMeasurementDeepgram(ctx)
	if err != nil {
		return nil, err
	}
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
	return func(ctx context.Context, callback api.LiveMessageCallback) (measurementSocket, error) {
		socket, err := deepgram.dial(ctx, options, callback)
		if err != nil {
			return nil, err
		}
		return socket, nil
	}, nil
}

// Stream sends files to Deepgram as one timeline, a connection at a time. When Deepgram drops a
// connection, its results are kept, and, after redial, a new connection starts at the dropped
// connection's cut (transcriptReconnect): a seam at or before the end of the last final result it
// returned, which no result it returned splits (transcriptSeam). The new connection hears the audio
// from the seam again, with no context, its results are timed from the seam, and the score counts
// each result wholly or not at all (heardResults): the dropped connection's before the seam, the
// new one's from it on. A connection that failed after it had sent all the corpus, when Deepgram
// had replied to its Finalize or its last final ends at the corpus's end, leaves no audio without
// a final result: no connection replaces it, and, if a fresh status read still finds the recorder
// safe to measure on, the stream is complete, with the drop kept as its finalDrop. A replacement
// would send no audio, and Deepgram need not reply to Finalize then. A stream Deepgram closed with a
// normal close and no reply to Finalize, at any point, did not fail: it ends the run, as on main,
// and is neither completed nor reconnected; the socket says so (ClosedNormally), as its own aborts
// leave the stream's state the same. A status failure, a cancelled run or a file that cannot be
// read ends the run at once, as do a drop after transcriptMaxReconnects reconnects and a second
// drop in a row whose cut is in the same file.
func (s *liveTranscriptStreamer) Stream(ctx context.Context, files, keyterms []string, status *measurementStatus) (transcriptRun, error) {
	if err := status.Check(true); err != nil {
		return transcriptRun{}, err
	}
	open, err := s.open(ctx, keyterms)
	if err != nil {
		return transcriptRun{}, err
	}
	var sender *measurementSender
	defer func() {
		if sender != nil {
			sender.stop()
		}
	}()
	corpus := &transcriptCorpus{files: files, starts: []int{0}}
	run := transcriptRun{}
	from, resumed := 0, -1 // the corpus sample the connection starts at, and the file of the last cut
	for {
		results := &measurementResults{offset: float64(from) / local.SampleRate, segment: len(run.reconnects)}
		socket, err := open(ctx, results)
		if err != nil {
			return run, err
		}
		if sender == nil { // pace from the first connection, not its handshake
			sender = newMeasurementSender(s.paceFrom())
		}
		sentTo, err := corpus.send(ctx, socket, results, from, sender, status, &run)
		if err != nil {
			_ = socket.Close()
		} else {
			err = completeMeasurementStream(socket, &results.measurementStream, status)
			if err == nil && ctx.Err() != nil { // cancelled while it completed: not a whole run
				err = ctx.Err()
			}
		}
		run.text = append(run.text, results.texts()...)
		if err == nil {
			run.final = true
			return run, nil
		}
		var unreadable audioReadError
		if status.Err() != nil || ctx.Err() != nil || errors.As(err, &unreadable) {
			return run, err
		}
		_, finalized, _ := results.state()
		if socket.ClosedNormally() && !finalized { // Deepgram ended the stream itself, unfinalized
			return run, err
		}
		// The corpus sample where the last final result the connection returned ends.
		finalEnd := min(max(from, int(math.Round(results.finalTo()*local.SampleRate))), sentTo)
		if end, known := corpus.end(); known && sentTo == end {
			if finalized || finalEnd == end {
				// A failed stream did not reach completeMeasurementStream's status read after the
				// close: read it now, as for a stream that closed cleanly; a failure ends the run,
				// and so does a cancellation during the read, as after a clean close.
				if err := status.Check(true); err != nil {
					return run, err
				}
				if ctx.Err() != nil {
					return run, ctx.Err()
				}
				run.finalDrop = &transcriptReconnect{
					SentTo: float64(sentTo) / local.SampleRate, Cut: float64(finalEnd) / local.SampleRate, CutSample: finalEnd, Error: err.Error(),
				}
				run.final = true
				return run, nil
			}
		}
		if len(run.reconnects) == transcriptMaxReconnects {
			return run, fmt.Errorf("deepgram dropped the stream a %dth time, after %d reconnects: %w", transcriptMaxReconnects+1, transcriptMaxReconnects, err)
		}
		seam := transcriptSeam(results.texts(), float64(from)/local.SampleRate, float64(finalEnd)/local.SampleRate,
			float64(corpus.starts[corpus.fileOf(finalEnd)])/local.SampleRate, s.seamGap)
		cut := min(max(from, int(math.Round(seam*local.SampleRate))), finalEnd)
		file := corpus.fileOf(cut)
		if file == resumed {
			return run, fmt.Errorf("deepgram dropped the stream twice in %s: %w", filepath.Base(files[file]), err)
		}
		run.reconnects = append(run.reconnects, transcriptReconnect{
			SentTo: float64(sentTo) / local.SampleRate, Cut: float64(cut) / local.SampleRate, CutSample: cut,
			ResumeFile: filepath.Base(files[file]), Error: err.Error(),
		})
		from, resumed = cut, file
		if s.redial > 0 {
			select {
			case <-ctx.Done():
				return run, ctx.Err()
			case <-time.After(s.redial):
			}
		}
		// The recorder must still be safe to measure on before a new connection opens.
		if err := status.Check(true); err != nil {
			return run, err
		}
	}
}

// transcriptSeam is where a dropped connection's replacement starts, in corpus seconds: the latest
// point at or before end, the end of the last final result the connection returned, that lies in a
// gap of at least gap seconds between the words of results, its results, in the gap's middle, and
// that no result has words on both sides of; with none from fileStart, the start of the file end
// lies in, on, that file's start, unless a result's words lie on both sides of it; else from, the
// connection's own start, before all its words. Deepgram does not change audio it has finalized, so
// a connection that never dropped splits no result at the seam either. Audio after end may hold
// speech no result shows yet, so a gap that reaches end counts only to end.
func transcriptSeam(results []timedText, from, end, fileStart, gap float64) float64 {
	splits := func(at float64) bool {
		for _, result := range results {
			before, after := false, false
			for _, word := range result.Words {
				before, after = before || word.From < at, after || word.To > at
			}
			if before && after {
				return true
			}
		}
		return false
	}
	words := []timedWord{{From: end, To: end}} // speech may follow the last final result at once
	for _, result := range results {
		words = append(words, result.Words...)
	}
	slices.SortFunc(words, func(a, b timedWord) int { return cmp.Compare(a.From, b.From) })
	lowest := max(from, fileStart)
	seam, spoken := -1.0, from // spoken: where the words so far end
	for _, word := range words {
		if at := (spoken + word.From) / 2; word.From-spoken >= gap && at >= lowest && at <= end && !splits(at) {
			seam = at
		}
		spoken = max(spoken, word.To)
	}
	switch {
	case seam >= 0:
		return seam
	case fileStart >= from && fileStart <= end && !splits(fileStart):
		return fileStart
	}
	return from
}

// audioReadError is a corpus file the stream could not read: no reconnect sends it.
type audioReadError struct{ err error }

func (e audioReadError) Error() string { return e.err.Error() }
func (e audioReadError) Unwrap() error { return e.err }

// transcriptCorpus is a run's files as one timeline: starts[i] is the sample where file i starts,
// known for each file read so far and the one after it.
type transcriptCorpus struct {
	files  []string
	starts []int
}

// fileOf is the file that holds the corpus sample at, of those whose start is known; the last file
// for the corpus's end.
func (c *transcriptCorpus) fileOf(at int) int {
	file := 0
	for file+1 < len(c.files) && file+1 < len(c.starts) && c.starts[file+1] <= at {
		file++
	}
	return file
}

// end is the corpus sample where the corpus ends, once every file has been read.
func (c *transcriptCorpus) end() (int, bool) {
	if len(c.starts) == len(c.files)+1 {
		return c.starts[len(c.files)], true
	}
	return 0, false
}

// send sends the corpus from its sample from on to socket and returns the corpus sample the
// connection's audio reached. It counts in run the files and samples of the corpus reached, each
// once.
func (c *transcriptCorpus) send(ctx context.Context, socket measurementSocket, results *measurementResults, from int,
	sender *measurementSender, status *measurementStatus, run *transcriptRun) (int, error) {
	sentTo := from
	for i := c.fileOf(from); i < len(c.files); i++ {
		if err := status.Check(true); err != nil {
			return sentTo, err
		}
		pcm, err := local.ReadWAV(c.files[i])
		if err != nil {
			return sentTo, audioReadError{fmt.Errorf("read audio %s: %w", c.files[i], err)}
		}
		if i+1 == len(c.starts) {
			c.starts = append(c.starts, c.starts[i]+len(pcm))
		}
		run.files = max(run.files, i+1)
		skip := min(max(from-c.starts[i], 0), len(pcm)) // into the file the connection starts in
		sent, err := sender.send(ctx, socket, &results.measurementStream, pcm[skip:], status)
		sentTo = c.starts[i] + skip + sent
		run.samples = max(run.samples, sentTo)
		if err != nil {
			return sentTo, err
		}
	}
	return sentTo, nil
}

// measurementSocket is the part of a Deepgram socket a measurement drives:
// deepgramSocket's audio writes, Finalize and closes, and whether Deepgram
// closed the stream with a normal close before the socket aborted it.
type measurementSocket interface {
	io.Writer
	Finalize() error
	CloseGracefully(time.Duration) error
	Close() error
	ClosedNormally() bool
}

// measurementDeepgram is the Deepgram the recorder reaches: its config, for
// the host and the live options, and the credential of its transcription
// provider.
type measurementDeepgram struct {
	cfg config.Config
	key string
}

// loadMeasurementDeepgram reads the recorder's config, as the recorder does,
// and its transcription provider's credential.
func loadMeasurementDeepgram(ctx context.Context) (measurementDeepgram, error) {
	cfgStore, _, err := loadRuntimeConfig(config.PathFromEnvironment())
	if err != nil {
		return measurementDeepgram{}, fmt.Errorf("load config: %w", err)
	}
	cfg := cfgStore.Get()
	provider, _, err := unitProviders.of(&cfg).Model(&cfg, config.RoleTranscription, cfg.Transcription.Model)
	if err != nil {
		return measurementDeepgram{}, fmt.Errorf("find Deepgram provider: %w", err)
	}
	key, err := provider.Credential(ctx)
	if err != nil {
		return measurementDeepgram{}, fmt.Errorf("read Deepgram credential: %w", err)
	}
	return measurementDeepgram{cfg: cfg, key: key}, nil
}

// dial opens one live socket with options; its messages go to callback.
func (d *measurementDeepgram) dial(ctx context.Context, options *interfaces.LiveTranscriptionOptions, callback api.LiveMessageCallback) (*deepgramSocket, error) {
	socket, err := dialDeepgramLive(ctx, d.key, &interfaces.ClientOptions{Host: liveTranscriptionHost(&d.cfg), EnableKeepAlive: true}, options, callback, deepgramWriteTimeout)
	if err != nil {
		return nil, fmt.Errorf("open Deepgram stream: %w", err)
	}
	return socket, nil
}

// measurementSender sends stored PCM to Deepgram in 100 ms frames, each once
// the audio before it would have taken to play, so Deepgram hears it in real
// time. One sender paces a whole run, with one frame buffer and one timer.
type measurementSender struct {
	frame []byte
	next  time.Time
	timer *time.Timer
}

// newMeasurementSender paces audio from start: a run's own start, time.Now().
func newMeasurementSender(start time.Time) *measurementSender {
	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		<-timer.C
	}
	return &measurementSender{frame: make([]byte, 2*measurementFrameSamples), next: start, timer: timer}
}

func (s *measurementSender) stop() {
	s.timer.Stop()
}

// send writes pcm to socket and returns how many samples the socket took.
// Before each frame it reads the recorder's status, at most every 30 s, and
// the stream's: a stream with an error, or one Deepgram closed, ends it.
func (s *measurementSender) send(ctx context.Context, socket io.Writer, stream *measurementStream, pcm []int16, status *measurementStatus) (int, error) {
	sent := 0
	for from := 0; from < len(pcm); from += measurementFrameSamples {
		if err := status.Check(false); err != nil {
			return sent, err
		}
		if closed, _, err := stream.state(); err != nil {
			return sent, err
		} else if closed {
			return sent, errors.New("deepgram stream ended before final completion")
		}
		to := min(from+measurementFrameSamples, len(pcm))
		for i, sample := range pcm[from:to] {
			binary.LittleEndian.PutUint16(s.frame[2*i:], uint16(sample))
		}
		if _, err := socket.Write(s.frame[:2*(to-from)]); err != nil {
			return sent, fmt.Errorf("write Deepgram audio: %w", err)
		}
		sent += to - from
		s.next = s.next.Add(time.Duration(to-from) * time.Second / local.SampleRate)
		if wait := time.Until(s.next); wait > 0 {
			s.timer.Reset(wait)
			select {
			case <-ctx.Done():
				if !s.timer.Stop() {
					select {
					case <-s.timer.C:
					default:
					}
				}
				return sent, ctx.Err()
			case <-s.timer.C:
			}
		} else {
			select {
			case <-ctx.Done():
				return sent, ctx.Err()
			default:
			}
		}
	}
	return sent, nil
}

// completeMeasurementStream ends a socket's stream as Deepgram documents it:
// Finalize, then a graceful close, which waits for Deepgram's final results.
// It reads the recorder's status before and after, and refuses a stream that
// already has an error. The stream is complete only when Deepgram replied to
// Finalize and closed the stream with no error: a close that its wait forced
// (errDeepgramCloseDeadline) may have lost final results, so it is not.
func completeMeasurementStream(socket measurementSocket, stream *measurementStream, status *measurementStatus) error {
	if err := status.Check(true); err != nil {
		_ = socket.Close()
		return err
	}
	if _, _, err := stream.state(); err != nil {
		_ = socket.Close()
		return err
	}
	if err := socket.Finalize(); err != nil {
		_ = socket.Close()
		return fmt.Errorf("finalize Deepgram stream: %w", err)
	}
	if err := socket.CloseGracefully(10 * time.Second); err != nil {
		return fmt.Errorf("complete Deepgram stream: %w", err)
	}
	if err := status.Check(true); err != nil {
		return err
	}
	closed, final, err := stream.state()
	if err != nil {
		return err
	}
	if !closed || !final {
		return errors.New("deepgram stream ended before final completion")
	}
	return nil
}

// measurementStream is one measurement socket's completion: whether Deepgram
// replied to Finalize (final) and closed the stream (closed), and the error
// it reported or the abnormal close that ended it (err). Each measurement's
// results embed it.
type measurementStream struct {
	transcriptCallback
	mu     sync.Mutex
	err    error
	closed bool
	final  bool
}

// measurementResults keeps the result stream independent of recorder state.
// An exchange can start from either an interim or a final result, so both are
// scored; a completed stream needs Deepgram's reply to Finalize and Close.
// offset is the corpus second where the connection's audio starts, which
// times its results from the corpus's start, and segment the connection's
// place in its stream (timedText.Segment); finalEnd is the corpus second where
// the last final result it returned ends, which its replacement starts at or
// before if it drops (transcriptSeam).
type measurementResults struct {
	measurementStream
	offset   float64
	segment  int
	finalEnd float64
	text     []timedText
}

func (r *measurementResults) Message(message *api.MessageResponse) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if message.FromFinalize {
		r.final = true
	}
	if message.IsFinal {
		r.finalEnd = max(r.finalEnd, r.offset+message.Start+message.Duration)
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
		words = append(words, timedWord{From: r.offset + word.Start, To: r.offset + word.End, Text: wordText})
	}
	r.text = append(r.text, timedText{
		From:    r.offset + message.Start,
		To:      r.offset + message.Start + message.Duration,
		Text:    text,
		Final:   message.IsFinal,
		Segment: r.segment,
		Words:   words,
	})
	return nil
}

// finalTo is the corpus second where the last final result the connection returned ends: its
// start when it returned none.
func (r *measurementResults) finalTo() float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return max(r.offset, r.finalEnd)
}

func (r *measurementStream) Error(*api.ErrorResponse) error {
	r.mu.Lock()
	r.err = errors.New("deepgram reported a stream error")
	r.mu.Unlock()
	return nil
}

func (r *measurementStream) SocketClosed(err error) {
	r.mu.Lock()
	if r.err == nil {
		r.err = fmt.Errorf("deepgram stream closed: %w", err)
	}
	r.mu.Unlock()
}

func (r *measurementStream) Close(*api.CloseResponse) error {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	return nil
}

func (r *measurementStream) state() (bool, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed, r.final, r.err
}

func (r *measurementResults) texts() []timedText {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.text)
}
