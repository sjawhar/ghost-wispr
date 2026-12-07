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
// status?"), the first written as Deepgram wrote one of the 2026-12-06 run's misses, an interim
// false wake before it, and an ordinary "whisper" that only the position-off rule counts.
func eventResults(calls []expectedCall) []timedText {
	results := []timedText{
		{From: .5, To: 1.2, Text: "Wispr, what time is it?", Words: []timedWord{{From: .5, To: .7, Text: "Wispr,"}}},
		{From: .5, To: 1.4, Text: "Wispr, what time is it?", Final: true, Words: []timedWord{{From: .5, To: .7, Text: "Wispr,"}}},
		{From: 1.5, To: 1.9, Text: "We should whisper it quietly.", Final: true, Words: []timedWord{{From: 1.6, To: 1.8, Text: "whisper"}}},
		{From: calls[0].From, To: calls[0].To, Text: "Hey, Whisper. Summarize in for 60.", Final: true, Words: []timedWord{
			{From: calls[0].From, To: calls[0].From + .05, Text: "Hey,"}, {From: calls[0].From + .05, To: calls[0].From + .1, Text: "Whisper."},
			{From: calls[0].From + .1, To: calls[0].To, Text: "Summarize"}}},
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
	for _, want := range []string{
		`false_wake keyterms=on position=on at=0.500 to=0.700 final=false text="Wispr, what time is it?"`,
		`false_wake keyterms=on position=off at=1.600 to=1.800 final=true text="We should whisper it quietly."`,
		`missed_call keyterms=on position=on call=0 from=2.000 to=2.200 heard="Hey, Whisper. Summarize in for 60."`,
		`missed_call keyterms=off position=on call=0 from=2.000 to=2.200 heard="Hey, Whisper. Summarize in for 60."`,
	} {
		if !strings.Contains(out.String(), want+"\n") {
			t.Fatalf("output lacks %q:\n%s", want, out.String())
		}
	}
	// The interim and final results of one utterance are one false wake, as the count says.
	if got := strings.Count(out.String(), "false_wake keyterms=on position=on "); got != 1 {
		t.Fatalf("position-on false wake lines = %d, want 1:\n%s", got, out.String())
	}
	if strings.Contains(out.String(), "missed_call keyterms=on position=off") {
		t.Fatalf("position off hears the first call, but a missed call is printed:\n%s", out.String())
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
