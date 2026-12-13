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
	"testing"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"

	"github.com/sjawhar/ghost-wispr/internal/wake/local"
)

// eventResults are a stream's results for the event tests: every call but the first heard ("Wispr,
// status?"), the first written as Deepgram wrote one of the 2026-12-06 run's misses ("is infra"
// heard as "isn't for", the comma lost), an interim false wake before it, and an ordinary
// "whisper" that only the position-off rule counts.
func eventResults(calls []expectedCall) []timedText {
	results := []timedText{
		{From: .5, To: 1.2, Text: "Wispr, what time is it?", Words: []timedWord{{From: .5, To: .7, Text: "Wispr,"}}},
		{From: .5, To: 1.4, Text: "Wispr, what time is it?", Final: true, Words: []timedWord{{From: .5, To: .7, Text: "Wispr,"}}},
		{From: 1.5, To: 1.9, Text: "We should whisper it quietly.", Final: true, Words: []timedWord{{From: 1.6, To: 1.8, Text: "whisper"}}},
		{From: calls[0].From, To: calls[0].To, Text: "Whisper isn't for 40, six twenty, three blocked on anything?", Final: true, Words: []timedWord{
			{From: calls[0].From, To: calls[0].From + .1, Text: "Whisper"}, {From: calls[0].From + .1, To: calls[0].To, Text: "isn't"}}},
	}
	for _, call := range calls[1:] {
		results = append(results, timedText{From: call.From, To: call.To, Text: "Wispr, status?", Final: true,
			Words: []timedWord{{From: call.From, To: call.To, Text: "Wispr,"}}})
	}
	return results
}

func eventStream(results []timedText) transcriptStreamFunc {
	return func(context.Context, []string, []string, *measurementStatus) (transcriptRun, error) {
		return transcriptRun{files: 1, samples: 10 * 60 * 60 * local.SampleRate, text: results, final: true}, nil
	}
}

// TestMeasureTranscriptPrintsEachMissedCallAndFalseWake fails if a run gives only totals: each
// false wake is printed with its time, text and whether Deepgram's result was interim or final,
// and each missed call with its span and the final text Deepgram wrote over it, so that a FAIL can
// be read without replaying the corpus.
func TestMeasureTranscriptPrintsEachMissedCallAndFalseWake(t *testing.T) {
	audio, callsPath := transcriptMeasurementInputs(t)
	calls, err := readExpectedCalls(callsPath)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	runMeasureTranscriptFor([]string{"-status-url", safeMeasureStatus(t), "-audio", audio, "-calls", callsPath}, &out, &out,
		eventStream(eventResults(calls)))
	var events []string
	for _, line := range strings.Split(out.String(), "\n") {
		if strings.HasPrefix(line, "false_wake ") || strings.HasPrefix(line, "missed_call ") {
			events = append(events, line)
		}
	}
	// Every mode's events, in order: the interim and final results of one utterance are one false
	// wake, as the count says; the ordinary "whisper" counts only with position off; position off
	// hears the first call.
	var want []string
	for _, keyterms := range []string{"on", "off"} {
		want = append(want,
			`false_wake keyterms=`+keyterms+` position=on at=0.500 to=0.700 final=false text="Wispr, what time is it?"`,
			`missed_call keyterms=`+keyterms+` position=on call=0 from=2.000 to=2.200 heard="Whisper isn't for 40, six twenty, three blocked on anything?"`,
			`false_wake keyterms=`+keyterms+` position=off at=0.500 to=0.700 final=false text="Wispr, what time is it?"`,
			`false_wake keyterms=`+keyterms+` position=off at=1.600 to=1.800 final=true text="We should whisper it quietly."`)
	}
	if strings.Join(events, "\n") != strings.Join(want, "\n") {
		t.Fatalf("events:\n%s\nwant:\n%s\nwhole output:\n%s", strings.Join(events, "\n"), strings.Join(want, "\n"), out.String())
	}
}

// TestMeasurementResultsMarkInterimAndFinal fails if a result does not keep whether Deepgram sent
// it as an interim or a final hypothesis.
func TestMeasurementResultsMarkInterimAndFinal(t *testing.T) {
	results := &measurementResults{}
	for _, final := range []bool{false, true} {
		message := &api.MessageResponse{IsFinal: final}
		message.Channel.Alternatives = []api.Alternative{{Transcript: "Wispr, status?"}}
		if err := results.Message(message); err != nil {
			t.Fatal(err)
		}
	}
	text := results.texts()
	if len(text) != 2 || text[0].Final || !text[1].Final {
		t.Fatalf("results = %+v, want one interim then one final", text)
	}
}

// TestMeasureTranscriptSavesAndRescoresItsResults fails if a run's results cannot be scored again
// without a new stream: -save writes each stream's results, and -saved scores them with no status
// read, no audio and no stream, to the same lines.
func TestMeasureTranscriptSavesAndRescoresItsResults(t *testing.T) {
	audio, callsPath := transcriptMeasurementInputs(t)
	calls, err := readExpectedCalls(callsPath)
	if err != nil {
		t.Fatal(err)
	}
	saved := filepath.Join(t.TempDir(), "saved")
	var first bytes.Buffer
	firstCode := runMeasureTranscriptFor([]string{"-status-url", safeMeasureStatus(t), "-audio", audio, "-calls", callsPath, "-save", saved},
		&first, &first, eventStream(eventResults(calls)))
	for _, name := range []string{"keyterms-on.json", "keyterms-off.json"} {
		if _, err := os.Stat(filepath.Join(saved, name)); err != nil {
			t.Fatalf("-save wrote no %s: %v\n%s", name, err, first.String())
		}
	}

	status := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("-saved read the recorder's status")
	}))
	t.Cleanup(status.Close)
	var second bytes.Buffer
	secondCode := runMeasureTranscriptFor([]string{"-status-url", status.URL, "-calls", callsPath, "-saved", saved}, &second, &second,
		transcriptStreamFunc(func(context.Context, []string, []string, *measurementStatus) (transcriptRun, error) {
			t.Error("-saved streamed")
			return transcriptRun{}, errors.New("no stream")
		}))
	if secondCode != firstCode || second.String() != first.String() {
		t.Fatalf("rescored = exit %d:\n%s\nwant exit %d:\n%s", secondCode, second.String(), firstCode, first.String())
	}
}

// TestMeasureTranscriptRefusesAnExistingSaveDirectory fails if -save could write into a directory
// that holds an earlier run's results: it is refused before anything streams.
func TestMeasureTranscriptRefusesAnExistingSaveDirectory(t *testing.T) {
	audio, callsPath := transcriptMeasurementInputs(t)
	saved := t.TempDir()
	var out bytes.Buffer
	code := runMeasureTranscriptFor([]string{"-status-url", safeMeasureStatus(t), "-audio", audio, "-calls", callsPath, "-save", saved},
		&out, &out, transcriptStreamFunc(func(context.Context, []string, []string, *measurementStatus) (transcriptRun, error) {
			t.Error("streamed with a -save directory that exists")
			return transcriptRun{}, errors.New("no stream")
		}))
	if code != 2 || !strings.Contains(out.String(), "-save "+saved+": exists") {
		t.Fatalf("exit %d, output %q; want exit 2 naming the directory", code, out.String())
	}
}

// TestMeasureTranscriptSavedNeedsBothStreams fails if -saved scores a run that lacks one keyterms
// setting's results.
func TestMeasureTranscriptSavedNeedsBothStreams(t *testing.T) {
	audio, callsPath := transcriptMeasurementInputs(t)
	calls, err := readExpectedCalls(callsPath)
	if err != nil {
		t.Fatal(err)
	}
	saved := filepath.Join(t.TempDir(), "saved")
	var out bytes.Buffer
	runMeasureTranscriptFor([]string{"-status-url", safeMeasureStatus(t), "-audio", audio, "-calls", callsPath, "-save", saved},
		&out, &out, eventStream(eventResults(calls)))
	if err := os.Remove(filepath.Join(saved, "keyterms-off.json")); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	code := runMeasureTranscriptFor([]string{"-calls", callsPath, "-saved", saved}, &out, &out, nil)
	if code != 1 || !strings.Contains(out.String(), "keyterms-off.json") {
		t.Fatalf("exit %d, output %q; want exit 1 naming the missing file", code, out.String())
	}
}

// saveThenReplay runs the measurement with -save and the given status and streamer, then with
// -saved, and fails the test if the second's output or exit code differs from the first's, or if
// it read the status or streamed. It returns the first run's output.
func saveThenReplay(t *testing.T, statusURL string, stream transcriptStreamFunc) string {
	t.Helper()
	audio, callsPath := transcriptMeasurementInputs(t)
	saved := filepath.Join(t.TempDir(), "saved")
	var first bytes.Buffer
	firstCode := runMeasureTranscriptFor([]string{"-status-url", statusURL, "-audio", audio, "-calls", callsPath, "-save", saved},
		&first, &first, stream)
	status := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("-saved read the recorder's status")
	}))
	t.Cleanup(status.Close)
	var second bytes.Buffer
	secondCode := runMeasureTranscriptFor([]string{"-status-url", status.URL, "-calls", callsPath, "-saved", saved}, &second, &second,
		transcriptStreamFunc(func(context.Context, []string, []string, *measurementStatus) (transcriptRun, error) {
			t.Error("-saved streamed")
			return transcriptRun{}, errors.New("no stream")
		}))
	if secondCode != firstCode || second.String() != first.String() {
		t.Fatalf("rescored = exit %d:\n%s\nwant exit %d:\n%s", secondCode, second.String(), firstCode, first.String())
	}
	return first.String()
}

// TestMeasureTranscriptReplaysAStreamError fails if -saved scores a run whose first stream failed as
// though it had not: the saving run ended UNKNOWN with that stream's partial counts, and so must its
// replay, though the second stream never ran (Sol's review of #251 at ee3ed281).
func TestMeasureTranscriptReplaysAStreamError(t *testing.T) {
	out := saveThenReplay(t, safeMeasureStatus(t),
		func(context.Context, []string, []string, *measurementStatus) (transcriptRun, error) {
			return transcriptRun{files: 1, samples: 2 * local.SampleRate, final: true}, errors.New("deepgram reported a stream error")
		})
	if !strings.Contains(out, "UNKNOWN: deepgram reported a stream error\n") {
		t.Fatalf("the saving run did not end on the stream error:\n%s", out)
	}
}

// TestMeasureTranscriptReplaysAStatusFailureDuringTheVerdictStream fails if -saved gives a verdict
// for a run whose status read failed while its keyterms-on stream ran, though the stream reported
// success: the saving run ended UNKNOWN on it, and so must its replay, which reads no status (Sol's
// reviews of #251 at ee3ed281 and #261 at 64c6fc33). A status failure read after the last stream
// is TestALateStatusFailureIsPrintedAndChangesNoVerdict's.
func TestMeasureTranscriptReplaysAStatusFailureDuringTheVerdictStream(t *testing.T) {
	reads := 0
	status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reads++
		if reads > 1 {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"paused":true,"capturing":false,"active_session_id":""}`))
	}))
	t.Cleanup(status.Close)
	_, callsPath := transcriptMeasurementInputs(t)
	calls, err := readExpectedCalls(callsPath)
	if err != nil {
		t.Fatal(err)
	}
	out := saveThenReplay(t, status.URL,
		func(_ context.Context, _ []string, _ []string, status *measurementStatus) (transcriptRun, error) {
			_ = status.Check(true)
			return transcriptRun{files: 1, samples: 10 * 60 * 60 * local.SampleRate, text: eventResults(calls), final: true}, nil
		})
	if !strings.Contains(out, "UNKNOWN: status: HTTP 500\n") || strings.Contains(out, "PASS") || strings.Contains(out, "FAIL") {
		t.Fatalf("the saving run did not end UNKNOWN on the status failure:\n%s", out)
	}
}

// TestHeardOverTakesFinalResultsThatOverlapTheCall fails if a missed call's heard text takes an
// interim result, or a final one that only touches the call's span, or drops one that overlaps it.
func TestHeardOverTakesFinalResultsThatOverlapTheCall(t *testing.T) {
	call := expectedCall{From: 10, To: 12}
	results := []timedText{
		{From: 8, To: 10, Text: "ends where the call starts", Final: true},
		{From: 9, To: 10.5, Text: "overlaps its start", Final: true},
		{From: 10.5, To: 11, Text: "an interim inside it"},
		{From: 11, To: 13, Text: "overlaps its end", Final: true},
		{From: 12, To: 14, Text: "starts where the call ends", Final: true},
	}
	if got, want := heardOver(results, call), "overlaps its start | overlaps its end"; got != want {
		t.Fatalf("heardOver = %q, want %q", got, want)
	}
}
