package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/wake/local"
)

// failingAfterStatus is a recorder status that reads safe for its first `safe` reads and fails
// after, so a stream's forced status read can fail at a chosen point.
func failingAfterStatus(t *testing.T, safe int32) string {
	t.Helper()
	var reads atomic.Int32
	status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if reads.Add(1) > safe {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"paused":true,"capturing":false,"active_session_id":""}`))
	}))
	t.Cleanup(status.Close)
	return status.URL
}

// TestTheComparisonStreamNeverChangesTheVerdict fails if the keyterms-off stream, a comparison, can
// change the verdict or the exit code (Sol's review of #261 at da9923f6): the verdict reads only the
// keyterms-on stream and its own position-off control. With the keyterms-on stream the same, the
// keyterms-off stream completes with a position-off control that counts nothing, ends on an error,
// ends incomplete, or meets a status failure; each time -keyterms on,off prints the same keyterms=on
// lines, verdict and exit code as -keyterms on, and a line that names the comparison's UNKNOWN.
// Its -saved replay prints the same lines and exit code, with no status read and no stream.
func TestTheComparisonStreamNeverChangesTheVerdict(t *testing.T) {
	audio, callsPath := transcriptMeasurementInputs(t)
	calls, err := readExpectedCalls(callsPath)
	if err != nil {
		t.Fatal(err)
	}
	onRun := transcriptRun{files: 1, samples: 10 * 60 * 60 * local.SampleRate, text: eventResults(calls), final: true}
	heardOnly := make([]timedText, 0, len(calls))
	for _, call := range calls {
		heardOnly = append(heardOnly, timedText{From: call.From, To: call.To, Text: "Wispr, status?", Final: true,
			Words: []timedWord{{From: call.From, To: call.To, Text: "Wispr,"}}})
	}
	for _, tc := range []struct {
		name, status, want string
		off                func(*measurementStatus) (transcriptRun, error)
	}{
		{"a silent position-off control", "", "comparison keyterms=off UNKNOWN: position-off control counted no false wakes",
			func(*measurementStatus) (transcriptRun, error) {
				return transcriptRun{files: 1, samples: onRun.samples, text: heardOnly, final: true}, nil
			}},
		{"a stream error", "", "comparison keyterms=off UNKNOWN: deepgram reported a stream error",
			func(*measurementStatus) (transcriptRun, error) {
				return transcriptRun{files: 1, samples: 2 * local.SampleRate, final: true}, errors.New("deepgram reported a stream error")
			}},
		{"an incomplete stream", "", "comparison keyterms=off UNKNOWN: deepgram stream ended before final completion",
			func(*measurementStatus) (transcriptRun, error) {
				return transcriptRun{files: 1, samples: onRun.samples, text: eventResults(calls)}, nil
			}},
		{"a status failure", failingAfterStatus(t, 1), "comparison keyterms=off UNKNOWN: status: HTTP 500",
			func(status *measurementStatus) (transcriptRun, error) {
				_ = status.Check(true)
				return transcriptRun{files: 1, samples: onRun.samples, text: eventResults(calls), final: true}, nil
			}},
	} {
		statusURL := tc.status
		if statusURL == "" {
			statusURL = safeMeasureStatus(t)
		}
		stream := transcriptStreamFunc(func(_ context.Context, _ []string, keyterms []string, status *measurementStatus) (transcriptRun, error) {
			if len(keyterms) > 0 {
				return onRun, nil
			}
			return tc.off(status)
		})
		saved := filepath.Join(t.TempDir(), "saved")
		var both, alone, replay bytes.Buffer
		bothCode := runMeasureTranscriptFor([]string{"-status-url", statusURL, "-audio", audio, "-calls", callsPath, "-save", saved},
			&both, &both, stream)
		aloneCode := runMeasureTranscriptFor([]string{"-status-url", safeMeasureStatus(t), "-audio", audio, "-calls", callsPath, "-keyterms", "on"},
			&alone, &alone, stream)
		if bothCode != aloneCode || lastLine(both.String()) != lastLine(alone.String()) ||
			strings.Join(keytermLines(both.String(), "on"), "\n") != strings.Join(keytermLines(alone.String(), "on"), "\n") {
			t.Errorf("%s: -keyterms on,off gave exit %d:\n%s\n-keyterms on gave exit %d:\n%s\nwant the same keyterms=on lines, verdict and exit code",
				tc.name, bothCode, both.String(), aloneCode, alone.String())
		}
		if !strings.Contains(both.String(), "\n"+tc.want+"\n") {
			t.Errorf("%s: -keyterms on,off output lacks %q:\n%s", tc.name, tc.want, both.String())
		}
		replayCode := runMeasureTranscriptFor([]string{"-calls", callsPath, "-saved", saved}, &replay, &replay,
			transcriptStreamFunc(func(context.Context, []string, []string, *measurementStatus) (transcriptRun, error) {
				t.Errorf("%s: -saved streamed", tc.name)
				return transcriptRun{}, errors.New("no stream")
			}))
		if replayCode != bothCode || replay.String() != both.String() {
			t.Errorf("%s: replay = exit %d:\n%s\nwant exit %d:\n%s", tc.name, replayCode, replay.String(), bothCode, both.String())
		}
	}
}

// TestAStatusFailureDuringTheVerdictStreamEndsUnknown fails if a status failure that the recorder
// read while the keyterms-on stream ran gives a verdict, in either mode: the stream's own forced
// read fails, and the run ends UNKNOWN on it before any keyterms-off stream, as on main.
func TestAStatusFailureDuringTheVerdictStreamEndsUnknown(t *testing.T) {
	audio, callsPath := transcriptMeasurementInputs(t)
	calls, err := readExpectedCalls(callsPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, keyterms := range []string{"on,off", "on"} {
		offStreams := 0
		var out bytes.Buffer
		code := runMeasureTranscriptFor([]string{"-status-url", failingAfterStatus(t, 1), "-audio", audio, "-calls", callsPath, "-keyterms", keyterms},
			&out, &out, transcriptStreamFunc(func(_ context.Context, _ []string, terms []string, status *measurementStatus) (transcriptRun, error) {
				if len(terms) == 0 {
					offStreams++
				}
				_ = status.Check(true)
				return transcriptRun{files: 1, samples: 10 * 60 * 60 * local.SampleRate, text: eventResults(calls), final: true}, nil
			}))
		if code != 1 || lastLine(out.String()) != "UNKNOWN: status: HTTP 500" || offStreams != 0 {
			t.Errorf("-keyterms %s: exit %d, %d keyterms-off streams:\n%s\nwant exit 1, UNKNOWN on the status, no keyterms-off stream", keyterms, code, offStreams, out.String())
		}
	}
}

// TestAStreamErrorKeepsItsStatusFailure fails if a status failure the recorder read while a stream
// ran is lost because the same stream also ended on its own error or incomplete (Sol's review of
// #261 at 64c6fc33): the stream's line names both, for the verdict's stream in both modes and for
// the comparison stream, and the -saved replay prints the same.
func TestAStreamErrorKeepsItsStatusFailure(t *testing.T) {
	audio, callsPath := transcriptMeasurementInputs(t)
	calls, err := readExpectedCalls(callsPath)
	if err != nil {
		t.Fatal(err)
	}
	good := transcriptRun{files: 1, samples: 10 * 60 * 60 * local.SampleRate, text: eventResults(calls), final: true}
	for _, own := range []struct {
		name, want string
		run        transcriptRun
		err        error
	}{
		{"an incomplete stream", "deepgram stream ended before final completion", transcriptRun{files: 1, samples: local.SampleRate}, nil},
		{"a stream error", "provider failed", transcriptRun{files: 1, samples: local.SampleRate, final: true}, errors.New("provider failed")},
	} {
		for _, tc := range []struct{ keyterms, failing, line string }{
			{"on,off", "on", "UNKNOWN: "},
			{"on", "on", "UNKNOWN: "},
			{"on,off", "off", "comparison keyterms=off UNKNOWN: "},
		} {
			stream := transcriptStreamFunc(func(_ context.Context, _ []string, terms []string, status *measurementStatus) (transcriptRun, error) {
				if onOff(len(terms) > 0) != tc.failing {
					return good, nil
				}
				_ = status.Check(true)
				return own.run, own.err
			})
			saved := filepath.Join(t.TempDir(), "saved")
			var first, replay bytes.Buffer
			firstCode := runMeasureTranscriptFor([]string{"-status-url", failingAfterStatus(t, 1), "-audio", audio, "-calls", callsPath,
				"-keyterms", tc.keyterms, "-save", saved}, &first, &first, stream)
			want := tc.line + own.want + "; status: HTTP 500"
			if !strings.Contains(first.String(), "\n"+want+"\n") {
				t.Errorf("%s in the keyterms=%s stream, -keyterms %s: output lacks %q:\n%s", own.name, tc.failing, tc.keyterms, want, first.String())
			}
			replayCode := runMeasureTranscriptFor([]string{"-calls", callsPath, "-saved", saved, "-keyterms", tc.keyterms}, &replay, &replay, nil)
			if replayCode != firstCode || replay.String() != first.String() {
				t.Errorf("%s in the keyterms=%s stream, -keyterms %s: replay = exit %d:\n%s\nwant exit %d:\n%s", own.name, tc.failing, tc.keyterms,
					replayCode, replay.String(), firstCode, first.String())
			}
		}
	}
}

// TestALateStatusFailureIsPrintedAndChangesNoVerdict fails if a status failure the recorder read
// after the last stream completed is lost or changes the verdict: a saved run whose outcome.json
// holds one replays with a `status after the streams:` line, the same keyterms=on lines and the
// same verdict and exit code as with none.
func TestALateStatusFailureIsPrintedAndChangesNoVerdict(t *testing.T) {
	audio, callsPath := transcriptMeasurementInputs(t)
	calls, err := readExpectedCalls(callsPath)
	if err != nil {
		t.Fatal(err)
	}
	saved := filepath.Join(t.TempDir(), "saved")
	var first, late bytes.Buffer
	firstCode := runMeasureTranscriptFor([]string{"-status-url", safeMeasureStatus(t), "-audio", audio, "-calls", callsPath, "-save", saved},
		&first, &first, eventStream(eventResults(calls)))
	if err := os.WriteFile(filepath.Join(saved, "outcome.json"), []byte(`{"status_error":"status: HTTP 503"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	lateCode := runMeasureTranscriptFor([]string{"-calls", callsPath, "-saved", saved}, &late, &late, nil)
	if lateCode != firstCode || lastLine(late.String()) != lastLine(first.String()) ||
		strings.Join(keytermLines(late.String(), "on"), "\n") != strings.Join(keytermLines(first.String(), "on"), "\n") ||
		!strings.Contains(late.String(), "\nstatus after the streams: status: HTTP 503\n") {
		t.Fatalf("with a late status failure: exit %d:\n%s\nwant the status line, and the keyterms=on lines, verdict and exit %d of:\n%s",
			lateCode, late.String(), firstCode, first.String())
	}
}

// releaseOnWrite is stdout for a run that closes release once the run prints a line holding mark.
type releaseOnWrite struct {
	bytes.Buffer
	mark    string
	release chan struct{}
	once    sync.Once
}

func (w *releaseOnWrite) Write(p []byte) (int, error) {
	n, err := w.Buffer.Write(p)
	if strings.Contains(w.String(), w.mark) {
		w.once.Do(func() { close(w.release) })
	}
	return n, err
}

// TestASaveDirectoryErrorReadsNoStatus fails if a run whose save directory cannot be made starts
// its background status polling first, and loses a failure a poll reads (Sol's review of #261 at
// ccf2aab5): -save names a directory under a parent that does not exist; the status answers the
// first read safe and every later one HTTP 503, polled every nanosecond. The run must end on the
// save error before any poll, with no stream and the status read once, in each of 20 tries.
func TestASaveDirectoryErrorReadsNoStatus(t *testing.T) {
	shortMeasurementStatusBackgroundPoll(t)
	audio, callsPath := transcriptMeasurementInputs(t)
	for try := range 20 {
		var reads atomic.Int32
		status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if reads.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"paused":true,"capturing":false,"active_session_id":""}`))
				return
			}
			http.Error(w, "down", http.StatusServiceUnavailable)
		}))
		var out, errOut bytes.Buffer
		code := runMeasureTranscriptFor([]string{"-status-url", status.URL, "-audio", audio, "-calls", callsPath,
			"-save", filepath.Join(t.TempDir(), "missing-parent", "saved")}, &out, &errOut,
			transcriptStreamFunc(func(context.Context, []string, []string, *measurementStatus) (transcriptRun, error) {
				t.Error("the run streamed")
				return transcriptRun{}, errors.New("no stream")
			}))
		status.Close()
		if code != 1 || !strings.Contains(errOut.String(), "-save: mkdir ") || reads.Load() != 1 {
			t.Fatalf("try %d: exit %d, %d status reads\nstdout:\n%s\nstderr:\n%s\nwant exit 1, the save error, and one status read",
				try, code, reads.Load(), out.String(), errOut.String())
		}
	}
}

// TestAPendingStatusFailureIsReportedWhenTheSaveFails fails if a status failure that a pending poll
// delivers after a stream's save failed is kept but not printed (Sol's review of #261 at b0290046):
// the failing stream arms the status server, waits until a poll is pending, and returns its own
// error with its file's path obstructed; the poll's HTTP 503 arrives once stderr holds the save
// error. The run prints the failure once, keeps it in outcome.json and exits 1, for the verdict's
// stream in both modes and for the comparison.
func TestAPendingStatusFailureIsReportedWhenTheSaveFails(t *testing.T) {
	shortMeasurementStatusBackgroundPoll(t)
	audio, callsPath := transcriptMeasurementInputs(t)
	calls, err := readExpectedCalls(callsPath)
	if err != nil {
		t.Fatal(err)
	}
	good := transcriptRun{files: 1, samples: 10 * 60 * 60 * local.SampleRate, text: eventResults(calls), final: true}
	for _, tc := range []struct{ keyterms, failing string }{{"on", "on"}, {"on,off", "on"}, {"on,off", "off"}} {
		var armed atomic.Bool
		held := make(chan struct{})
		var heldOnce sync.Once
		errOut := &releaseOnWrite{mark: "-save: ", release: make(chan struct{})}
		status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if !armed.Load() {
				_, _ = w.Write([]byte(`{"paused":true,"capturing":false,"active_session_id":""}`))
				return
			}
			heldOnce.Do(func() { close(held) })
			<-errOut.release
			http.Error(w, "down", http.StatusServiceUnavailable)
		}))
		saved := filepath.Join(t.TempDir(), "saved")
		var out bytes.Buffer
		code := runMeasureTranscriptFor([]string{"-status-url", status.URL, "-audio", audio, "-calls", callsPath, "-keyterms", tc.keyterms, "-save", saved},
			&out, errOut, transcriptStreamFunc(func(_ context.Context, _ []string, terms []string, _ *measurementStatus) (transcriptRun, error) {
				setting := onOff(len(terms) > 0)
				if setting != tc.failing {
					return good, nil
				}
				if err := os.Mkdir(savedRunPath(saved, setting == "on")+".tmp", 0o700); err != nil {
					t.Fatal(err)
				}
				armed.Store(true)
				<-held
				return transcriptRun{files: 1, samples: local.SampleRate, final: true}, errors.New("provider failed")
			}))
		status.Close()
		outcome, readErr := os.ReadFile(filepath.Join(saved, "outcome.json"))
		if code != 1 || strings.Count(out.String()+errOut.String(), "status: HTTP 503") != 1 || readErr != nil || !strings.Contains(string(outcome), "HTTP 503") {
			t.Errorf("keyterms=%s stream fails, -keyterms %s: exit %d, outcome.json %q (%v)\nstdout:\n%s\nstderr:\n%s\nwant exit 1, the status failure printed once and kept",
				tc.failing, tc.keyterms, code, outcome, readErr, out.String(), errOut.String())
		}
	}
}

// TestASaveErrorNeverHidesTheStreamLine fails if a save that fails stops the run from printing what
// a stream heard or how it ended (Sol's review of #261 at b0290046): an obstructed outcome.json after
// the verdict stream read a status failure and ended on its own error, in both modes; and an
// obstructed stream file for a keyterms-on stream that completed. Each run prints the stream's lines,
// the status failure once where there is one, the save error, and exits 1.
func TestASaveErrorNeverHidesTheStreamLine(t *testing.T) {
	audio, callsPath := transcriptMeasurementInputs(t)
	calls, err := readExpectedCalls(callsPath)
	if err != nil {
		t.Fatal(err)
	}
	good := transcriptRun{files: 1, samples: 10 * 60 * 60 * local.SampleRate, text: eventResults(calls), final: true}
	for _, tc := range []struct {
		name, keyterms, obstruct, status, want, failure string
		run                                             func(*measurementStatus) (transcriptRun, error)
	}{
		{"outcome.json obstructed after the verdict stream failed", "on", "outcome.json", failingAfterStatus(t, 1),
			"UNKNOWN: provider failed; status: HTTP 500", "status: HTTP 500", func(status *measurementStatus) (transcriptRun, error) {
				_ = status.Check(true)
				return transcriptRun{files: 1, samples: local.SampleRate, final: true}, errors.New("provider failed")
			}},
		{"outcome.json obstructed after the verdict stream failed, both modes", "on,off", "outcome.json", failingAfterStatus(t, 1),
			"UNKNOWN: provider failed; status: HTTP 500", "status: HTTP 500", func(status *measurementStatus) (transcriptRun, error) {
				_ = status.Check(true)
				return transcriptRun{files: 1, samples: local.SampleRate, final: true}, errors.New("provider failed")
			}},
		{"the stream file obstructed after the verdict stream completed", "on", "keyterms-on.json", safeMeasureStatus(t),
			"keyterms=on position=on audio_files=1", "", func(*measurementStatus) (transcriptRun, error) { return good, nil }},
	} {
		saved := filepath.Join(t.TempDir(), "saved")
		var out, errOut bytes.Buffer
		code := runMeasureTranscriptFor([]string{"-status-url", tc.status, "-audio", audio, "-calls", callsPath, "-keyterms", tc.keyterms, "-save", saved},
			&out, &errOut, transcriptStreamFunc(func(_ context.Context, _ []string, terms []string, status *measurementStatus) (transcriptRun, error) {
				if len(terms) == 0 {
					return good, nil
				}
				if err := os.Mkdir(filepath.Join(saved, tc.obstruct+".tmp"), 0o700); err != nil {
					t.Fatal(err)
				}
				return tc.run(status)
			}))
		all := out.String() + errOut.String()
		if code != 1 || !strings.Contains("\n"+out.String(), "\n"+tc.want) || !strings.Contains(errOut.String(), "-save: ") ||
			tc.failure != "" && strings.Count(all, tc.failure) != 1 || !strings.HasPrefix(lastLine(out.String()), "UNKNOWN: ") {
			t.Errorf("%s: exit %d\nstdout:\n%s\nstderr:\n%s\nwant exit 1, %q, the save error, the status failure once, and an UNKNOWN last line",
				tc.name, code, out.String(), errOut.String(), tc.want)
		}
	}
}

// TestASaveErrorKeepsTheStatusFailure fails if a stream's status failure is lost when the stream's
// results cannot be saved (Sol's review of #261 at 30c434ad): a directory where the stream's file is
// written makes the save fail, after the stream read a status failure and ended on its own error.
// The run still prints the stream's line with the status failure, once, beside the save error, and
// keeps the failure in outcome.json, for the verdict's stream in both modes and for the comparison.
// With nothing in the way, the control, the run prints the failure once and writes outcome.json.
func TestASaveErrorKeepsTheStatusFailure(t *testing.T) {
	audio, callsPath := transcriptMeasurementInputs(t)
	calls, err := readExpectedCalls(callsPath)
	if err != nil {
		t.Fatal(err)
	}
	good := transcriptRun{files: 1, samples: 10 * 60 * 60 * local.SampleRate, text: eventResults(calls), final: true}
	for _, tc := range []struct{ keyterms, failing, line string }{
		{"on", "on", "UNKNOWN: provider failed; status: HTTP 500"},
		{"on,off", "on", "UNKNOWN: provider failed; status: HTTP 500"},
		{"on,off", "off", "comparison keyterms=off UNKNOWN: provider failed; status: HTTP 500"},
	} {
		for _, obstruct := range []bool{false, true} {
			saved := filepath.Join(t.TempDir(), "saved")
			stream := transcriptStreamFunc(func(_ context.Context, _ []string, terms []string, status *measurementStatus) (transcriptRun, error) {
				setting := onOff(len(terms) > 0)
				if setting != tc.failing {
					return good, nil
				}
				if obstruct {
					if err := os.Mkdir(savedRunPath(saved, setting == "on")+".tmp", 0o700); err != nil {
						t.Fatal(err)
					}
				}
				_ = status.Check(true)
				return transcriptRun{files: 1, samples: local.SampleRate, final: true}, errors.New("provider failed")
			})
			var out, errOut bytes.Buffer
			code := runMeasureTranscriptFor([]string{"-status-url", failingAfterStatus(t, 1), "-audio", audio, "-calls", callsPath,
				"-keyterms", tc.keyterms, "-save", saved}, &out, &errOut, stream)
			outcome, readErr := os.ReadFile(filepath.Join(saved, "outcome.json"))
			all := out.String() + errOut.String()
			// A save error ends the run, exit 1; so does a failed verdict stream. A failed comparison
			// alone changes no exit code (the verdict rule).
			wantCode := 1
			if tc.failing == "off" && !obstruct {
				wantCode = code
			}
			if code != wantCode || strings.Count(all, "status: HTTP 500") != 1 || !strings.Contains("\n"+out.String(), "\n"+tc.line+"\n") ||
				obstruct != strings.Contains(errOut.String(), "-save: ") {
				t.Errorf("keyterms=%s stream fails, -keyterms %s, save obstructed %t: exit %d\nstdout:\n%s\nstderr:\n%s\nwant exit %d, %q, the status failure once, a save error only when obstructed",
					tc.failing, tc.keyterms, obstruct, code, out.String(), errOut.String(), wantCode, tc.line)
			}
			if obstruct && (readErr != nil || !strings.Contains(string(outcome), "HTTP 500")) {
				t.Errorf("keyterms=%s stream fails, -keyterms %s, save obstructed: outcome.json = %q (%v), want it to keep the status failure",
					tc.failing, tc.keyterms, outcome, readErr)
			}
			if !obstruct && readErr != nil {
				t.Errorf("keyterms=%s stream fails, -keyterms %s: no outcome.json (%v)", tc.failing, tc.keyterms, readErr)
			}
		}
	}
}

// TestALateStatusFailureIsKeptWhenTheVerdictStreamFails fails if a status failure that a background
// poll reads after the keyterms-on stream ended on its own error is lost (Sol's review of #261 at
// bc9dff34): the poll is pending as the stream returns, and its HTTP 503 arrives once the run printed
// the stream's partial lines, after the stream's status read. The run prints it as `status after
// the streams:` before the stream's UNKNOWN, saves it, and the -saved replay prints the same, in
// both modes.
func TestALateStatusFailureIsKeptWhenTheVerdictStreamFails(t *testing.T) {
	shortMeasurementStatusBackgroundPoll(t)
	audio, callsPath := transcriptMeasurementInputs(t)
	for _, keyterms := range []string{"on", "on,off"} {
		var reads atomic.Int32
		held := make(chan struct{})
		out := &releaseOnWrite{mark: "interrupted=true", release: make(chan struct{})}
		var heldOnce sync.Once
		status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if reads.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"paused":true,"capturing":false,"active_session_id":""}`))
				return
			}
			heldOnce.Do(func() { close(held) })
			<-out.release
			http.Error(w, "down", http.StatusServiceUnavailable)
		}))
		saved := filepath.Join(t.TempDir(), "saved")
		code := runMeasureTranscriptFor([]string{"-status-url", status.URL, "-audio", audio, "-calls", callsPath, "-keyterms", keyterms, "-save", saved},
			out, out, transcriptStreamFunc(func(context.Context, []string, []string, *measurementStatus) (transcriptRun, error) {
				<-held
				return transcriptRun{files: 1, samples: local.SampleRate, final: true}, errors.New("provider failed")
			}))
		status.Close()
		first := out.String()
		if code != 1 || !strings.HasSuffix(first, "\nstatus after the streams: status: HTTP 503\nUNKNOWN: provider failed\n") {
			t.Errorf("-keyterms %s: exit %d:\n%s\nwant exit 1, the late status failure, then the stream's UNKNOWN", keyterms, code, first)
		}
		var replay bytes.Buffer
		replayCode := runMeasureTranscriptFor([]string{"-calls", callsPath, "-saved", saved, "-keyterms", keyterms}, &replay, &replay, nil)
		if replayCode != code || replay.String() != first {
			t.Errorf("-keyterms %s: replay = exit %d:\n%s\nwant exit %d:\n%s", keyterms, replayCode, replay.String(), code, first)
		}
	}
}

// keytermLines are the lines of out that belong to one keyterms setting: its count, false-wake and
// missed-call lines.
func keytermLines(out, keyterms string) []string {
	var lines []string
	for _, line := range strings.Split(out, "\n") {
		for _, prefix := range []string{"keyterms=", "false_wake keyterms=", "missed_call keyterms="} {
			if strings.HasPrefix(line, prefix+keyterms+" ") {
				lines = append(lines, line)
			}
		}
	}
	return lines
}

// lastLine is out's last line, the verdict.
func lastLine(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	return lines[len(lines)-1]
}

// TestMeasureTranscriptStreamsTheVerdictSettingAlone fails if -keyterms on does not stream the
// verdict's keyterms setting alone, in half the time, with the verdict and the position-off control
// of a run that streams both: one stream, with keyterms, scored with position on and off, the same
// keyterms=on lines, verdict and exit code as -keyterms on,off, and no keyterms=off line.
func TestMeasureTranscriptStreamsTheVerdictSettingAlone(t *testing.T) {
	audio, callsPath := transcriptMeasurementInputs(t)
	calls, err := readExpectedCalls(callsPath)
	if err != nil {
		t.Fatal(err)
	}
	var both bytes.Buffer
	bothCode := runMeasureTranscriptFor([]string{"-status-url", safeMeasureStatus(t), "-audio", audio, "-calls", callsPath},
		&both, &both, eventStream(eventResults(calls)))

	var streams [][]string
	var alone bytes.Buffer
	aloneCode := runMeasureTranscriptFor([]string{"-status-url", safeMeasureStatus(t), "-audio", audio, "-calls", callsPath, "-keyterms", "on"},
		&alone, &alone, transcriptStreamFunc(func(ctx context.Context, files, keyterms []string, status *measurementStatus) (transcriptRun, error) {
			streams = append(streams, keyterms)
			return eventStream(eventResults(calls))(ctx, files, keyterms, status)
		}))

	if len(streams) != 1 || len(streams[0]) == 0 {
		t.Fatalf("streamed %d times with keyterms %q; want once, with keyterms", len(streams), streams)
	}
	if got, want := keytermLines(alone.String(), "on"), keytermLines(both.String(), "on"); strings.Join(got, "\n") != strings.Join(want, "\n") || len(got) == 0 {
		t.Fatalf("keyterms=on lines:\n%s\nwant, as with both streams:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if off := keytermLines(alone.String(), "off"); len(off) != 0 {
		t.Fatalf("-keyterms on printed keyterms=off lines:\n%s", strings.Join(off, "\n"))
	}
	if aloneCode != bothCode || lastLine(alone.String()) != lastLine(both.String()) {
		t.Fatalf("verdict %q exit %d; want %q exit %d, as with both streams:\n%s", lastLine(alone.String()), aloneCode,
			lastLine(both.String()), bothCode, alone.String())
	}
}

// TestMeasureTranscriptRefusesSettingsWithNoVerdict fails if a run streams when its settings can give
// no verdict: keyterms off alone has no verdict line, and the verdict needs position on with its
// position-off control. Each is a usage error, before any status read or stream.
func TestMeasureTranscriptRefusesSettingsWithNoVerdict(t *testing.T) {
	audio, callsPath := transcriptMeasurementInputs(t)
	for _, tc := range []struct{ flag, value, want string }{
		{"-keyterms", "off", "-keyterms off"},
		{"-position", "on", "-position must be on,off"},
		{"-position", "off", "-position must be on,off"},
	} {
		var out bytes.Buffer
		code := runMeasureTranscriptFor([]string{"-status-url", "http://127.0.0.1:1", "-audio", audio, "-calls", callsPath, tc.flag, tc.value},
			&out, &out, transcriptStreamFunc(func(context.Context, []string, []string, *measurementStatus) (transcriptRun, error) {
				t.Errorf("%s %s streamed", tc.flag, tc.value)
				return transcriptRun{}, errors.New("no stream")
			}))
		if code != 2 || !strings.Contains(out.String(), tc.want) {
			t.Errorf("%s %s: exit %d, output %q; want exit 2 and %q", tc.flag, tc.value, code, out.String(), tc.want)
		}
	}
}

// TestMeasureTranscriptSavesAndRescoresTheVerdictStream fails if a -keyterms on run cannot be scored
// again: -save writes keyterms-on.json and, once it completed, outcome.json, and no keyterms-off.json;
// -saved -keyterms on scores it to the same lines and exit code; -saved with both settings refuses
// it, naming the stream it lacks.
func TestMeasureTranscriptSavesAndRescoresTheVerdictStream(t *testing.T) {
	audio, callsPath := transcriptMeasurementInputs(t)
	calls, err := readExpectedCalls(callsPath)
	if err != nil {
		t.Fatal(err)
	}
	saved := filepath.Join(t.TempDir(), "saved")
	var first bytes.Buffer
	firstCode := runMeasureTranscriptFor([]string{"-status-url", safeMeasureStatus(t), "-audio", audio, "-calls", callsPath, "-keyterms", "on", "-save", saved},
		&first, &first, eventStream(eventResults(calls)))
	for name, want := range map[string]bool{"keyterms-on.json": true, "outcome.json": true, "keyterms-off.json": false} {
		if _, err := os.Stat(filepath.Join(saved, name)); (err == nil) != want {
			t.Fatalf("-save -keyterms on: %s exists %t, want %t\n%s", name, err == nil, want, first.String())
		}
	}

	var second bytes.Buffer
	secondCode := runMeasureTranscriptFor([]string{"-calls", callsPath, "-saved", saved, "-keyterms", "on"}, &second, &second, nil)
	if secondCode != firstCode || second.String() != first.String() {
		t.Fatalf("rescored = exit %d:\n%s\nwant exit %d:\n%s", secondCode, second.String(), firstCode, first.String())
	}

	var both bytes.Buffer
	if code := runMeasureTranscriptFor([]string{"-calls", callsPath, "-saved", saved}, &both, &both, nil); code != 1 ||
		!strings.Contains(both.String(), "keyterms-off.json") {
		t.Fatalf("-saved with both settings: exit %d, output %q; want exit 1 naming keyterms-off.json", code, both.String())
	}
}
