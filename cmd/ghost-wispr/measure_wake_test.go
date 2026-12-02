package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/wake/local"
)

// The tests run the tool's counting on a fake spotter, so they read what the
// tool counts, not how well the model hears: the real spotter's own tests are
// internal/wake/local's, and its accuracy is what this tool measures.

// measureWakePhraseSample marks a test clip's start phrase: the fake spotter
// hears a buffer that holds it.
const measureWakePhraseSample = 4242

// commonSample marks the common keyword of the speech, "and then": only the
// control's detector, built for -control-keyword, hears it.
const commonSample = 4243

// phraseSeconds is a test phrase's length: one 100 ms buffer, which the tool
// feeds at a stream's own 100 ms steps, so that the fake spotter hears it
// once.
const phraseSeconds = 0.1

// markSpotter is stage 1: the listener's hears measureWakePhraseSample, and
// the control's commonSample.
type markSpotter struct{ control bool }

func (s markSpotter) Accept(samples []float32) bool {
	mark := measureWakePhraseSample
	if s.control {
		mark = commonSample
	}
	return slices.Contains(samples, float32(mark)/32768)
}
func (markSpotter) Reset() {}
func (markSpotter) Close() {}

// textVerifier is stage 2: it says text.
type textVerifier string

func (v textVerifier) Text([]float32) string { return string(v) }
func (textVerifier) Close()                  {}

type blockingVerifier struct {
	started chan<- struct{}
	release <-chan struct{}
	once    sync.Once
}

func (v *blockingVerifier) Text([]float32) string {
	v.once.Do(func() { close(v.started) })
	<-v.release
	return "WHISPER START RECORDING"
}
func (*blockingVerifier) Close() {}

// fakeDetector is the tool's detector on the fake stages; stage 2 refuses
// every hit when -stage2 is on and refuse is set. A detector built for a
// keyword, the control's, hears commonSample in place of the phrase.
func fakeDetector(refuse bool) func(*options) (*local.Detector, error) {
	return func(o *options) (*local.Detector, error) {
		text := textVerifier("WHISPER START RECORDING")
		if refuse && o.stage2 {
			text = "WHISPER STOP RECORDING"
		}
		return local.NewDetectorOf(markSpotter{control: o.keyword != ""}, text), nil
	}
}

// writeWAV writes seconds of 16 kHz mono PCM16 to dir/name, every sample
// value, so that value measureWakePhraseSample is a start phrase and any other is speech.
func writeWAV(t *testing.T, dir, name string, seconds float64, value int16) {
	t.Helper()
	samples := int(seconds * local.SampleRate)
	wav := make([]byte, 44+2*samples)
	copy(wav, "RIFF")
	binary.LittleEndian.PutUint32(wav[4:], uint32(36+2*samples))
	copy(wav[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(wav[16:], 16)
	binary.LittleEndian.PutUint16(wav[20:], 1)
	binary.LittleEndian.PutUint16(wav[22:], 1)
	binary.LittleEndian.PutUint32(wav[24:], local.SampleRate)
	binary.LittleEndian.PutUint32(wav[28:], 2*local.SampleRate)
	binary.LittleEndian.PutUint16(wav[32:], 2)
	binary.LittleEndian.PutUint16(wav[34:], 16)
	copy(wav[36:], "data")
	binary.LittleEndian.PutUint32(wav[40:], uint32(2*samples))
	for i := range samples {
		binary.LittleEndian.PutUint16(wav[44+2*i:], uint16(value))
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), wav, 0o644); err != nil {
		t.Fatal(err)
	}
}

func runTool(t *testing.T, refuse bool, args ...string) (int, string) {
	t.Helper()
	if !slices.ContainsFunc(args, func(arg string) bool { return arg == "-status-url" || strings.HasPrefix(arg, "-status-url=") }) {
		args = append(args, "-status-url", safeMeasureStatus(t))
	}
	var out bytes.Buffer
	code := runMeasureWake(args, &out, &out, fakeDetector(refuse))
	return code, out.String()
}

func safeMeasureStatus(t *testing.T) string {
	t.Helper()
	status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"paused":true,"capturing":false,"active_session_id":""}`))
	}))
	t.Cleanup(status.Close)
	return status.URL
}

func safeStatusThen(t *testing.T, safeCalls int, failureStatus int) string {
	t.Helper()
	calls := 0
	status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls <= safeCalls {
			_, _ = w.Write([]byte(`{"paused":true,"capturing":false,"active_session_id":""}`))
			return
		}
		w.WriteHeader(failureStatus)
		_, _ = w.Write([]byte(`{"paused":true,"capturing":false,"active_session_id":""}`))
	}))
	t.Cleanup(status.Close)
	return status.URL
}

func shortMeasurementStatusPoll(t *testing.T) {
	t.Helper()
	old := measurementStatusEvery
	measurementStatusEvery = time.Nanosecond
	t.Cleanup(func() { measurementStatusEvery = old })
}

func shortMeasurementStatusBackgroundPoll(t *testing.T) {
	t.Helper()
	oldEvery := measurementStatusEvery
	oldPoll := measurementStatusPollEvery
	measurementStatusEvery = time.Nanosecond
	measurementStatusPollEvery = time.Nanosecond
	t.Cleanup(func() {
		measurementStatusEvery = oldEvery
		measurementStatusPollEvery = oldPoll
	})
}

func TestMeasurementStatusReportsFailedPollWhenStopped(t *testing.T) {
	shortMeasurementStatusBackgroundPoll(t)
	pollStarted := make(chan struct{})
	release := make(chan struct{})
	status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(pollStarted)
		<-release
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(status.Close)

	s := newMeasurementStatus(status.URL)
	stop := s.startPolling()
	<-pollStarted
	done := make(chan error, 1)
	go func() { done <- stop() }()
	select {
	case err := <-done:
		t.Fatalf("stop returned before the poll completed: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	if err := <-done; err == nil || !strings.Contains(err.Error(), "status: HTTP 503") {
		t.Fatalf("stop error = %v, want status HTTP 503", err)
	}
}

// TestMeasureWakeRefusesWhileRecording fails if a measurement can inspect
// audio after /api/status says the recorder is recording. It must stop before
// it reads the requested audio or opens a detector.
func TestMeasureWakeRefusesWhileRecording(t *testing.T) {
	status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"paused":false,"capturing":true,"active_session_id":"meeting-1"}`))
	}))
	t.Cleanup(status.Close)

	opened := false
	var out bytes.Buffer
	code := runMeasureWake([]string{"-status-url", status.URL, "-phrases", t.TempDir()}, &out, &out, func(*options) (*local.Detector, error) {
		opened = true
		return nil, fmt.Errorf("detector opened while recording")
	})
	if opened {
		t.Fatal("measurement opened a detector while recording")
	}
	requireOutput(t, code, out.String(), 1, "refusing to run while recording")
	if strings.Contains(out.String(), "boost=") {
		t.Fatalf("measurement started while recording:\n%s", out.String())
	}
}

func TestMeasureWakePrintsUnknownWhenRecordingStartsDuringTheRun(t *testing.T) {
	requests := 0
	status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		if requests == 1 {
			_, _ = w.Write([]byte(`{"paused":true,"capturing":false,"active_session_id":""}`))
			return
		}
		_, _ = w.Write([]byte(`{"paused":false,"capturing":true,"active_session_id":"meeting-1"}`))
	}))
	t.Cleanup(status.Close)
	root := t.TempDir()
	writeWAV(t, filepath.Join(root, "phrases", "person"), "start.wav", phraseSeconds, measureWakePhraseSample)
	var out bytes.Buffer
	code := runMeasureWake([]string{"-status-url", status.URL, "-phrases", filepath.Join(root, "phrases"), "-min-cell", "1", "-min-hit-rate", "0"}, &out, &out, fakeDetector(false))
	requireOutput(t, code, out.String(), 1, "UNKNOWN: refusing to run while recording")
}

func requireOutput(t *testing.T, code int, text string, wantCode int, want ...string) {
	t.Helper()
	if code != wantCode {
		t.Fatalf("exit %d, want %d:\n%s", code, wantCode, text)
	}
	for _, line := range want {
		if !strings.Contains(text, line) {
			t.Fatalf("output lacks %q:\n%s", line, text)
		}
	}
}

func TestMeasureWakeRejectsIncompleteOrFailedStatus(t *testing.T) {
	root := t.TempDir()
	phrases := filepath.Join(root, "phrases")
	writeWAV(t, filepath.Join(phrases, "person"), "start.wav", phraseSeconds, measureWakePhraseSample)

	cases := []struct {
		name       string
		statusCode int
		body       string
		wantCode   int
		want       string
	}{
		{name: "safe", statusCode: http.StatusOK, body: `{"paused":true,"capturing":false,"active_session_id":""}`, wantCode: 0, want: "PASS"},
		{name: "missing active session", statusCode: http.StatusOK, body: `{"paused":true,"capturing":false}`, wantCode: 1, want: "UNKNOWN: decode status: required recorder state is absent"},
		{name: "null active session", statusCode: http.StatusOK, body: `{"paused":true,"capturing":false,"active_session_id":null}`, wantCode: 1, want: "UNKNOWN: decode status: required recorder state is absent"},
		{name: "unavailable", statusCode: http.StatusServiceUnavailable, body: `{"paused":true,"capturing":false,"active_session_id":""}`, wantCode: 1, want: "UNKNOWN: status: HTTP 503"},
		{name: "recording", statusCode: http.StatusOK, body: `{"paused":false,"capturing":true,"active_session_id":"meeting-1"}`, wantCode: 1, want: "UNKNOWN: refusing to run while recording"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.statusCode)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(status.Close)

			code, text := runTool(t, false, "-status-url", status.URL, "-phrases", phrases, "-min-cell", "1", "-min-hit-rate", "0")
			requireOutput(t, code, text, tc.wantCode, tc.want)
		})
	}
}

func TestMeasureWakeReportsOnlyProcessedAudioWhenStatusFails(t *testing.T) {
	shortMeasurementStatusPoll(t)
	root := t.TempDir()
	writeWAV(t, filepath.Join(root, "audio", "stream"), "speech.wav", 1, 100)

	code, text := runTool(t, false, "-status-url", safeStatusThen(t, 2, http.StatusServiceUnavailable), "-audio", filepath.Join(root, "audio"), "-min-hours", "0")
	requireOutput(t, code, text, 1,
		"audio_files=1 ",
		"audio_samples=1600 audio_seconds=0.100",
		"UNKNOWN: status: HTTP 503",
	)
}

func TestMeasureWakePollsStatusDuringPhraseCell(t *testing.T) {
	shortMeasurementStatusPoll(t)
	root := t.TempDir()
	phrases := filepath.Join(root, "phrases")
	writeWAV(t, filepath.Join(phrases, "person"), "start.wav", phraseSeconds, measureWakePhraseSample)

	code, text := runTool(t, false, "-status-url", safeStatusThen(t, 13, http.StatusServiceUnavailable), "-phrases", phrases, "-min-cell", "1", "-min-hit-rate", "0")
	requireOutput(t, code, text, 1,
		"cell=person clips=1 heard=1",
		"UNKNOWN: status: HTTP 503",
	)
}

func TestMeasureWakePollsStatusWhileStageTwoBlocks(t *testing.T) {
	shortMeasurementStatusBackgroundPoll(t)
	root := t.TempDir()
	phrases := filepath.Join(root, "phrases")
	writeWAV(t, filepath.Join(phrases, "person"), "start.wav", phraseSeconds, measureWakePhraseSample)

	started := make(chan struct{})
	release := make(chan struct{})
	polled := make(chan struct{})
	var polledOnce sync.Once
	status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case <-started:
			polledOnce.Do(func() { close(polled) })
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			_, _ = w.Write([]byte(`{"paused":true,"capturing":false,"active_session_id":""}`))
		}
	}))
	t.Cleanup(status.Close)

	var out bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- runMeasureWake([]string{"-status-url", status.URL, "-phrases", phrases, "-min-cell", "1", "-min-hit-rate", "0"}, &out, &out, func(*options) (*local.Detector, error) {
			return local.NewDetectorOf(markSpotter{}, &blockingVerifier{started: started, release: release}), nil
		})
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("stage-two inference did not start")
	}
	select {
	case <-polled:
	case <-time.After(5 * time.Second):
		t.Fatal("status was not polled while stage-two inference blocked")
	}
	close(release)
	requireOutput(t, <-done, out.String(), 1, "UNKNOWN: status: HTTP 503")
}

func TestMeasureWakeDoesNotCountAnUnprocessedPhraseClip(t *testing.T) {
	shortMeasurementStatusPoll(t)
	root := t.TempDir()
	phrases := filepath.Join(root, "phrases")
	writeWAV(t, filepath.Join(phrases, "person"), "start.wav", phraseSeconds, measureWakePhraseSample)

	code, text := runTool(t, false, "-status-url", safeStatusThen(t, 2, http.StatusServiceUnavailable), "-phrases", phrases, "-min-cell", "1", "-min-hit-rate", "0")
	requireOutput(t, code, text, 1,
		"cell=person clips=0 heard=0",
		"UNKNOWN: status: HTTP 503",
	)
}

func TestMeasureWakeKeepsSpliceHitBeforeInterruptedSilence(t *testing.T) {
	shortMeasurementStatusPoll(t)
	root := t.TempDir()
	writeWAV(t, filepath.Join(root, "audio", "stream"), "speech.wav", 1, 100)
	writeWAV(t, filepath.Join(root, "splice"), "start.wav", phraseSeconds, measureWakePhraseSample)

	code, text := runTool(t, false, "-status-url", safeStatusThen(t, 12, http.StatusServiceUnavailable),
		"-audio", filepath.Join(root, "audio"),
		"-splice", filepath.Join(root, "splice"),
		"-splice-every", "1s",
		"-min-hours", "0",
	)
	requireOutput(t, code, text, 1,
		"spliced_clips=1 spliced_heard=1",
		"UNKNOWN: status: HTTP 503",
	)
}

// TestMeasureWakeReportsCompletedClipsWhenStatusStopsBeforeTheNextClip fails
// if a status poll between clips omits the completed part of the cell.
func TestMeasureWakeReportsCompletedClipsWhenStatusStopsBeforeTheNextClip(t *testing.T) {
	shortMeasurementStatusPoll(t)
	root := t.TempDir()
	phrases := filepath.Join(root, "phrases")
	writeWAV(t, filepath.Join(phrases, "person"), "first.wav", phraseSeconds, measureWakePhraseSample)
	writeWAV(t, filepath.Join(phrases, "person"), "second.wav", phraseSeconds, measureWakePhraseSample)

	code, text := runTool(t, false, "-status-url", safeStatusThen(t, 23, http.StatusServiceUnavailable), "-phrases", phrases, "-min-cell", "1", "-min-hit-rate", "0")
	requireOutput(t, code, text, 1,
		"cell=person clips=1 heard=1",
		"UNKNOWN: status: HTTP 503",
	)
}

func TestMeasureWakeNamesItsSubcommand(t *testing.T) {
	var stderr bytes.Buffer
	code := runMeasureWake([]string{"-mode", "transcript", "-phrases", "ignored"}, io.Discard, &stderr, fakeDetector(false))
	requireOutput(t, code, stderr.String(), 2, `measure wake: -mode "transcript"`)

	stderr.Reset()
	code = runMeasureWake([]string{"-help"}, io.Discard, &stderr, fakeDetector(false))
	requireOutput(t, code, stderr.String(), 2, "Usage of measure wake:")
}

func TestMeasureWakeReportsProcessedControlWhenStatusFails(t *testing.T) {
	shortMeasurementStatusPoll(t)
	root := t.TempDir()
	audio := filepath.Join(root, "audio", "stream")
	speechWithCommonWord(t, audio, 1)
	writeWAV(t, filepath.Join(root, "splice"), "start.wav", phraseSeconds, measureWakePhraseSample)

	code, text := runTool(t, false,
		"-status-url", safeStatusThen(t, 95, http.StatusServiceUnavailable),
		"-audio", filepath.Join(root, "audio"),
		"-splice", filepath.Join(root, "splice"),
		"-splice-every", "1s",
		"-min-hours", "0",
		"-control-min", "1",
	)
	requireOutput(t, code, text, 1,
		`control_keyword="AND THEN" control_hits=0 control_audio_samples=1600`,
		"UNKNOWN: status: HTTP 503",
	)
}

// speechWithCommonWord writes a stream of speech that says the common
// keyword n times: the control hears it, and the listener must not.
func speechWithCommonWord(t *testing.T, dir string, n int) {
	t.Helper()
	writeWAV(t, dir, "0-speech.wav", 2, 100)
	for i := range n {
		writeWAV(t, dir, fmt.Sprintf("%d-and-then.wav", 2*i+1), phraseSeconds, commonSample)
		writeWAV(t, dir, fmt.Sprintf("%d-speech.wav", 2*i+2), 1, 100)
	}
}

// TestSplicedPhrasesAreNotFalseStarts fails if the run counts a phrase it
// spliced in as a control as a false start, misses it, or counts a false start
// in speech with no phrase, or if a run whose two controls both fired does not
// pass.
func TestSplicedPhrasesAreNotFalseStarts(t *testing.T) {
	root := t.TempDir()
	speechWithCommonWord(t, filepath.Join(root, "audio", "chapter"), 1)
	writeWAV(t, filepath.Join(root, "splice"), "start.wav", phraseSeconds, measureWakePhraseSample)
	code, text := runTool(t, false, "-audio", filepath.Join(root, "audio"), "-splice", filepath.Join(root, "splice"), "-splice-every", "1s", "-min-hours", "0", "-control-min", "1")
	requireOutput(t, code, text, 0, "false_starts=0 ", "spliced_clips=", `control_keyword="AND THEN" control_hits=1 `, "PASS")
	if strings.Contains(text, "spliced_heard=0") {
		t.Fatalf("the spliced phrases were not heard:\n%s", text)
	}
}

// TestAFalseStartFails fails if a phrase in the audio that should hold none
// is not counted as a false start, or the run passes with one: a failing
// count fails with or without its controls.
func TestAFalseStartFails(t *testing.T) {
	root := t.TempDir()
	writeWAV(t, filepath.Join(root, "audio", "chapter"), "1-speech.wav", 1, 100)
	writeWAV(t, filepath.Join(root, "audio", "chapter"), "2-start.wav", phraseSeconds, measureWakePhraseSample)
	code, text := runTool(t, false, "-audio", filepath.Join(root, "audio"), "-min-hours", "0")
	requireOutput(t, code, text, 1, "false_starts=1 ", "stage1_hits_in_speech=1 ", "FAIL")
}

// TestStageTwoRefusalsAreCountedApart fails if a stage-1 hit that stage 2
// refuses counts as a false start, or goes uncounted as a stage-1 hit, or if a
// listener that refuses every phrase passes (review 5998292452 of #123): with
// no spliced phrase, nothing shows it can hear one, and with one, it refuses
// it too.
func TestStageTwoRefusalsAreCountedApart(t *testing.T) {
	root := t.TempDir()
	writeWAV(t, filepath.Join(root, "audio", "chapter"), "start.wav", phraseSeconds, measureWakePhraseSample)
	writeWAV(t, filepath.Join(root, "splice"), "start.wav", phraseSeconds, measureWakePhraseSample)
	code, text := runTool(t, true, "-audio", filepath.Join(root, "audio"), "-min-hours", "0")
	requireOutput(t, code, text, 1, "false_starts=0 ", "stage1_hits_in_speech=1 ", "UNKNOWN: no start phrase was spliced into the speech")
	code, text = runTool(t, true, "-audio", filepath.Join(root, "audio"), "-min-hours", "0", "-splice", filepath.Join(root, "splice"), "-splice-every", "1ms")
	requireOutput(t, code, text, 1, "false_starts=0 ", "spliced_heard=0", "UNKNOWN: the listener heard none of the spliced phrases")
	code, text = runTool(t, true, "-audio", filepath.Join(root, "audio"), "-min-hours", "0", "-stage2=false")
	requireOutput(t, code, text, 1, "false_starts=1 ", "stage1_hits_in_speech=1 ", "FAIL")
}

// TestTheControlMustFireToPass fails if 0 false starts passes when the
// common-keyword control, the same pipeline listening for a keyword the
// speech says often, counts fewer than -control-min hits on the same speech:
// the counter then is not shown to see spontaneous hits in it (check
// c-listener-accuracy).
func TestTheControlMustFireToPass(t *testing.T) {
	root := t.TempDir()
	writeWAV(t, filepath.Join(root, "audio", "chapter"), "speech.wav", 3, 100)
	writeWAV(t, filepath.Join(root, "splice"), "start.wav", phraseSeconds, measureWakePhraseSample)
	code, text := runTool(t, false, "-audio", filepath.Join(root, "audio"), "-splice", filepath.Join(root, "splice"), "-splice-every", "1s", "-min-hours", "0")
	requireOutput(t, code, text, 1, "false_starts=0 ", "control_hits=0 ", `UNKNOWN: the common-keyword control heard "AND THEN" 0 times, fewer than 10`)

	speechWithCommonWord(t, filepath.Join(root, "audio2", "chapter"), 2)
	code, text = runTool(t, false, "-audio", filepath.Join(root, "audio2"), "-splice", filepath.Join(root, "splice"), "-splice-every", "1s", "-min-hours", "0", "-control-min", "3")
	requireOutput(t, code, text, 1, "control_hits=2 ", `UNKNOWN: the common-keyword control heard "AND THEN" 2 times, fewer than 3`)
	code, text = runTool(t, false, "-audio", filepath.Join(root, "audio2"), "-splice", filepath.Join(root, "splice"), "-splice-every", "1s", "-min-hours", "0", "-control-min", "2")
	requireOutput(t, code, text, 0, "control_hits=2 ", "PASS")
}

// TestTheControlRunsTheSamePipeline fails if the control's detector is not
// the listener's with the keyword in place of the start phrase: the same
// boost, threshold and stage 2, and no decoys, on the same speech with no
// phrase spliced in, so that its hits show what the listener's counter can
// see in the speech.
func TestTheControlRunsTheSamePipeline(t *testing.T) {
	root := t.TempDir()
	speechWithCommonWord(t, filepath.Join(root, "audio", "chapter"), 1)
	writeWAV(t, filepath.Join(root, "splice"), "start.wav", phraseSeconds, measureWakePhraseSample)
	var built []options
	var fedSplice []*bool
	var out bytes.Buffer
	runMeasureWake([]string{"-status-url", safeMeasureStatus(t), "-audio", filepath.Join(root, "audio"), "-splice", filepath.Join(root, "splice"), "-splice-every", "1s", "-min-hours", "0",
		"-boost", "1.5", "-threshold", "0.2", "-decoys", "stop", "-control-keyword", "the man"}, &out, &out, func(o *options) (*local.Detector, error) {
		built = append(built, *o)
		fed := new(bool)
		fedSplice = append(fedSplice, fed)
		return local.NewDetectorOf(spliceSpotter{markSpotter{control: o.keyword != ""}, fed}, textVerifier("WHISPER START RECORDING")), nil
	})
	if len(built) != 2 {
		t.Fatalf("built %d detectors, want the listener's and the control's:\n%s", len(built), out.String())
	}
	listener, control := built[0], built[1]
	if listener.keyword != "" || listener.decoys != "stop" {
		t.Fatalf("the listener's detector: keyword %q, decoys %q; want none and stop", listener.keyword, listener.decoys)
	}
	if control.keyword != "THE MAN" || control.boost != 1.5 || control.threshold != 0.2 || !control.stage2 || control.decoys != "" {
		t.Fatalf("the control's detector: keyword %q, boost %g, threshold %g, stage 2 %t, decoys %q; want THE MAN, 1.5, 0.2, true, none",
			control.keyword, control.boost, control.threshold, control.stage2, control.decoys)
	}
	if !*fedSplice[0] || *fedSplice[1] {
		t.Fatalf("a spliced phrase was fed to the listener %t and to the control %t; want the listener only:\n%s", *fedSplice[0], *fedSplice[1], out.String())
	}
}

// spliceSpotter is a markSpotter that notes in fed whether it was given a
// spliced phrase.
type spliceSpotter struct {
	markSpotter
	fed *bool
}

func (s spliceSpotter) Accept(samples []float32) bool {
	if slices.Contains(samples, float32(measureWakePhraseSample)/32768) {
		*s.fed = true
	}
	return s.markSpotter.Accept(samples)
}

// TestTheControlKeywordIsTheModelsTokens fails if a control keyword's words
// do not become one keyword line of the model's word tokens, at the
// listener's boost and threshold.
func TestTheControlKeywordIsTheModelsTokens(t *testing.T) {
	if got, want := keywordLine("AND  THEN", 1, 0.25), "▁AND ▁THEN :1 #0.25 @CONTROL\n"; got != want {
		t.Fatalf("keywordLine = %q, want %q", got, want)
	}
}

// TestTheControlsDetectorListensForItsKeyword fails if the real detector the
// tool builds for the control does not listen for the control's keyword in
// place of the start phrase, with stage 2 checking that keyword, or if the
// listener's own detector does: the tests above run on a fake detector, and
// internal/wake/local's TestAControlKeywordReplacesThePhrase shows what these
// options make the real one hear.
func TestTheControlsDetectorListensForItsKeyword(t *testing.T) {
	thresholds := local.Thresholds{Boost: 1.5, Threshold: 0.2}
	for _, tc := range []struct {
		name string
		o    options
		want local.Options
	}{
		{"the control", options{boost: 1.5, threshold: 0.2, stage2: true, keyword: "AND THEN"},
			local.Options{Thresholds: thresholds, Keywords: "▁AND ▁THEN :1.5 #0.2 @CONTROL\n", Mark: "AND THEN"}},
		{"the listener", options{boost: 1.5, threshold: 0.2, stage2: true, decoys: "stop"},
			local.Options{Thresholds: thresholds, Decoys: local.StopDecoys}},
		{"the listener without stage 2", options{boost: 1.5, threshold: 0.2},
			local.Options{Thresholds: thresholds, NoStageTwo: true}},
	} {
		got, err := detectorOptions(&tc.o)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("%s: detector options %+v, want %+v", tc.name, got, tc.want)
		}
	}
	if _, err := detectorOptions(&options{decoys: "start"}); err == nil {
		t.Error("-decoys start: no error, want only stop accepted")
	}
}

// TestThePhrasesAreTheSpliceByDefault fails if a run given -phrases and no
// -splice, as the check's own command line is, splices no phrase into the
// speech, and so can never pass.
func TestThePhrasesAreTheSpliceByDefault(t *testing.T) {
	root := t.TempDir()
	speechWithCommonWord(t, filepath.Join(root, "audio", "chapter"), 1)
	for i := range 10 {
		writeWAV(t, filepath.Join(root, "phrases", "person1-1m"), "start"+string(rune('a'+i))+".wav", phraseSeconds, measureWakePhraseSample)
	}
	code, text := runTool(t, false, "-audio", filepath.Join(root, "audio"), "-phrases", filepath.Join(root, "phrases"), "-splice-every", "1s", "-min-hours", "0", "-control-min", "1")
	requireOutput(t, code, text, 0, "spliced_clips=", "control_hits=1 ", "cell=person1-1m clips=10 heard=10", "PASS")
	if strings.Contains(text, "spliced_heard=0") {
		t.Fatalf("the phrases spliced in were not heard:\n%s", text)
	}
}

// TestTooLittleIsUnknown fails if a run on less audio than its verdict needs,
// or a cell of phrases with fewer clips than it needs, or a splice control that
// heard nothing, reads as a pass.
func TestTooLittleIsUnknown(t *testing.T) {
	root := t.TempDir()
	writeWAV(t, filepath.Join(root, "audio", "chapter"), "speech.wav", 1, 100)
	writeWAV(t, filepath.Join(root, "phrases", "person1-1m"), "start.wav", phraseSeconds, measureWakePhraseSample)
	code, text := runTool(t, false, "-audio", filepath.Join(root, "audio"), "-phrases", filepath.Join(root, "phrases"))
	requireOutput(t, code, text, 1, "UNKNOWN: 0.000 h of audio, fewer than 10 h", "cell=person1-1m clips=1 heard=1", "UNKNOWN: cell person1-1m holds 1 clips, fewer than 10")
	if !strings.HasSuffix(strings.TrimSpace(text), "UNKNOWN") {
		t.Fatalf("verdict is not UNKNOWN:\n%s", text)
	}

	writeWAV(t, filepath.Join(root, "deaf"), "speech.wav", 0.5, 100) // a "phrase" the spotter cannot hear
	code, text = runTool(t, false, "-audio", filepath.Join(root, "audio"), "-splice", filepath.Join(root, "deaf"), "-splice-every", "1ms", "-min-hours", "0")
	requireOutput(t, code, text, 1, "spliced_heard=0", "UNKNOWN: the listener heard none of the spliced phrases")
}

// TestParallelDetectorsCountEveryStream fails if a run with -parallel 2
// drops or double-counts a stream: three streams, each with one phrase, give
// three false starts.
func TestParallelDetectorsCountEveryStream(t *testing.T) {
	root := t.TempDir()
	for _, stream := range []string{"one", "two", "three"} {
		writeWAV(t, filepath.Join(root, "audio", stream), "start.wav", phraseSeconds, measureWakePhraseSample)
	}
	code, text := runTool(t, false, "-audio", filepath.Join(root, "audio"), "-min-hours", "0", "-parallel", "2")
	requireOutput(t, code, text, 1, "audio_files=3 ", "false_starts=3 ", "stage1_hits_in_speech=3 ")
}

// TestPhraseCellsAreCounted fails if a cell's hits are miscounted, or a hit
// rate under -min-hit-rate passes.
func TestPhraseCellsAreCounted(t *testing.T) {
	root := t.TempDir()
	for i := range 10 {
		writeWAV(t, filepath.Join(root, "phrases", "heard"), "start"+string(rune('a'+i))+".wav", phraseSeconds, measureWakePhraseSample)
		writeWAV(t, filepath.Join(root, "phrases", "missed"), "start"+string(rune('a'+i))+".wav", 0.5, 100)
	}
	code, text := runTool(t, false, "-phrases", filepath.Join(root, "phrases"))
	requireOutput(t, code, text, 1, "cell=heard clips=10 heard=10", "cell=missed clips=10 heard=0", "phrases=20 heard=10 hit_rate=0.500", "FAIL")
}

// TestEachClipIsListed fails if -each does not name every clip of -phrases
// with whether stage 1 fired on it and whether the listener heard it: the
// lines a person reads to see which phrases were missed, and which stage-2
// refusals kept a near miss out.
func TestEachClipIsListed(t *testing.T) {
	root := t.TempDir()
	writeWAV(t, filepath.Join(root, "phrases", "cell"), "a.wav", phraseSeconds, measureWakePhraseSample)
	writeWAV(t, filepath.Join(root, "phrases", "cell"), "b.wav", 0.5, 100)
	code, text := runTool(t, true, "-phrases", filepath.Join(root, "phrases"), "-each", "-min-cell", "1", "-min-hit-rate", "0")
	requireOutput(t, code, text, 0, "clip=cell/a.wav stage1=1 heard=false", "clip=cell/b.wav stage1=0 heard=false")
}
