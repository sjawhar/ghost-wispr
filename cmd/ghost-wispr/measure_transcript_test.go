package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"

	"github.com/sjawhar/ghost-wispr/internal/wake/local"
)

func TestMeasureTranscriptUsesWholeResultForWake(t *testing.T) {
	results := []timedText{{
		From:  0,
		To:    1,
		Text:  "Whisper it quietly.",
		Words: []timedWord{{From: 0, To: .2, Text: "Whisper"}},
	}}

	if got := scoreTranscriptWake(results, nil, nil, true); got.FalseWakes != 0 {
		t.Fatalf("false wakes = %d, want 0", got.FalseWakes)
	}
}

func TestMeasureTranscriptUsesMatchedWakeWordInterval(t *testing.T) {
	results := []timedText{{
		From: 0,
		To:   12,
		Text: "Wispr, then a different staged call",
		Words: []timedWord{
			{From: 0, To: .4, Text: "Wispr"},
			{From: 10, To: 11, Text: "call"},
		},
	}}

	got := scoreTranscriptWake(results, nil, []expectedCall{{From: 10, To: 11}}, true)
	if got.FalseWakes != 1 || got.MissedCalls != 1 {
		t.Fatalf("false wakes=%d missed calls=%d, want 1 and 1", got.FalseWakes, got.MissedCalls)
	}
}

func TestMeasureTranscriptPositionOffUsesProductionSpellings(t *testing.T) {
	results := []timedText{{
		From:  0,
		To:    1,
		Text:  "Whispr, status?",
		Words: []timedWord{{From: 0, To: .3, Text: "Whispr,"}},
	}}

	if got := scoreTranscriptWake(results, nil, nil, false); got.FalseWakes != 1 {
		t.Fatalf("false wakes = %d, want 1", got.FalseWakes)
	}
}

func TestMeasureTranscriptPositionOffRequiresCompletePhrase(t *testing.T) {
	bareGhost := []timedText{{
		From:  0,
		To:    1,
		Text:  "We discussed ghost stories.",
		Words: []timedWord{{From: .2, To: .4, Text: "ghost"}},
	}}
	if got := scoreTranscriptWake(bareGhost, nil, nil, false); got.FalseWakes != 0 {
		t.Fatalf("bare ghost false wakes = %d, want 0", got.FalseWakes)
	}

	complete := []timedText{{
		From:  0,
		To:    1,
		Text:  "ghost whispr, status?",
		Words: []timedWord{{From: .2, To: .4, Text: "ghost"}, {From: .4, To: .7, Text: "whispr,"}},
	}}
	if got := scoreTranscriptWake(complete, nil, nil, false); got.FalseWakes != 1 {
		t.Fatalf("complete phrase false wakes = %d, want 1", got.FalseWakes)
	}
}

func TestMeasureTranscriptChecksStatusBeforeCorpusIO(t *testing.T) {
	requests := 0
	status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		_, _ = w.Write([]byte(`{"paused":false,"capturing":true,"active_session_id":"meeting-1"}`))
	}))
	t.Cleanup(status.Close)

	var out bytes.Buffer
	code := runMeasureTranscript([]string{
		"-status-url", status.URL,
		"-audio", filepath.Join(t.TempDir(), "absent"),
		"-calls", filepath.Join(t.TempDir(), "absent.json"),
	}, &out, &out)

	if code != 1 {
		t.Fatalf("exit = %d, want 1:\n%s", code, out.String())
	}
	if requests != 1 {
		t.Fatalf("status requests = %d, want 1 before corpus I/O", requests)
	}
	if !strings.Contains(out.String(), "UNKNOWN: refusing to run while recording") {
		t.Fatalf("output = %q, want unsafe status", out.String())
	}
	if strings.Contains(out.String(), "absent") {
		t.Fatalf("output = %q, want no corpus read", out.String())
	}
}

func TestMeasureTranscriptReportsPartialCountsWhenStatusFailsDuringStream(t *testing.T) {
	requests := 0
	status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		if requests == 1 {
			_, _ = w.Write([]byte(`{"paused":true,"capturing":false,"active_session_id":""}`))
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(status.Close)
	audio, calls := transcriptMeasurementInputs(t)

	var out bytes.Buffer
	code := runMeasureTranscriptFor([]string{"-status-url", status.URL, "-audio", audio, "-calls", calls}, &out, &out,
		transcriptStreamFunc(func(_ context.Context, _ []string, _ []string, status *measurementStatus) (transcriptRun, error) {
			return transcriptRun{files: 1, samples: local.SampleRate / 10}, status.Check(true)
		}))

	if code != 1 {
		t.Fatalf("exit = %d, want 1:\n%s", code, out.String())
	}
	for _, want := range []string{
		"audio_files=1 audio_samples=1600 audio_seconds=0.100",
		"interrupted=true",
		"UNKNOWN: status: HTTP 503",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestMeasureTranscriptRequiresFinalCompletion(t *testing.T) {
	audio, calls := transcriptMeasurementInputs(t)

	var out bytes.Buffer
	code := runMeasureTranscriptFor([]string{"-status-url", safeMeasureStatus(t), "-audio", audio, "-calls", calls}, &out, &out,
		transcriptStreamFunc(func(context.Context, []string, []string, *measurementStatus) (transcriptRun, error) {
			return transcriptRun{files: 1, samples: local.SampleRate}, nil
		}))

	if code != 1 {
		t.Fatalf("exit = %d, want 1:\n%s", code, out.String())
	}
	for _, want := range []string{
		"audio_files=1 audio_samples=16000 audio_seconds=1.000",
		"interrupted=true",
		"UNKNOWN: deepgram stream ended before final completion",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestMeasureTranscriptReportsProviderErrorWithPartialCounts(t *testing.T) {
	audio, calls := transcriptMeasurementInputs(t)

	var out bytes.Buffer
	code := runMeasureTranscriptFor([]string{"-status-url", safeMeasureStatus(t), "-audio", audio, "-calls", calls}, &out, &out,
		transcriptStreamFunc(func(context.Context, []string, []string, *measurementStatus) (transcriptRun, error) {
			return transcriptRun{files: 1, samples: 2 * local.SampleRate}, errors.New("deepgram reported a stream error")
		}))

	if code != 1 {
		t.Fatalf("exit = %d, want 1:\n%s", code, out.String())
	}
	for _, want := range []string{
		"audio_files=1 audio_samples=32000 audio_seconds=2.000",
		"interrupted=true",
		"UNKNOWN: deepgram reported a stream error",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output lacks %q:\n%s", want, out.String())
		}
	}
}

// TestMeasureTranscriptStreamsOncePerKeytermsSetting fails if the run streams
// the corpus again for each position setting: -position changes only how a
// stream's results are scored, so one stream with keyterms and one without
// serve all four lines. It is also the control that the two position settings
// still differ where they should: from one stream, the position-off line counts
// "whisper it quietly" as a false wake and the position-on line does not. And
// each keyterms setting is scored on its own stream: the stream without
// keyterms misses its first call, so only its lines count a missed call.
func TestMeasureTranscriptStreamsOncePerKeytermsSetting(t *testing.T) {
	audio, callsPath := transcriptMeasurementInputs(t)
	calls, err := readExpectedCalls(callsPath)
	if err != nil {
		t.Fatal(err)
	}
	results := []timedText{{
		From:  .5,
		To:    1,
		Text:  "We should whisper it quietly.",
		Words: []timedWord{{From: .5, To: .7, Text: "whisper"}},
	}}
	for _, call := range calls {
		results = append(results, timedText{
			From:  call.From,
			To:    call.To,
			Text:  "Wispr, status?",
			Words: []timedWord{{From: call.From, To: call.To, Text: "Wispr,"}},
		})
	}

	var withKeyterms, withoutKeyterms int
	var out bytes.Buffer
	code := runMeasureTranscriptFor([]string{"-status-url", safeMeasureStatus(t), "-audio", audio, "-calls", callsPath}, &out, &out,
		transcriptStreamFunc(func(_ context.Context, _ []string, keyterms []string, _ *measurementStatus) (transcriptRun, error) {
			text := results
			if len(keyterms) > 0 {
				withKeyterms++
			} else {
				withoutKeyterms++
				text = slices.Delete(slices.Clone(results), 1, 2)
			}
			return transcriptRun{
				files:   1,
				samples: 10 * 60 * 60 * local.SampleRate,
				text:    text,
				final:   true,
			}, nil
		}))

	if code != 0 {
		t.Fatalf("exit = %d, want 0:\n%s", code, out.String())
	}
	if withKeyterms != 1 || withoutKeyterms != 1 {
		t.Fatalf("streams with keyterms = %d, without = %d; want one of each", withKeyterms, withoutKeyterms)
	}
	for _, want := range []string{
		"keyterms=on position=on audio_files=1 audio_hours=10.000 calls=200 false_wakes=0 false_wakes_per_hour=0.000 missed_calls=0 ",
		"keyterms=on position=off audio_files=1 audio_hours=10.000 calls=200 false_wakes=1 false_wakes_per_hour=0.100 missed_calls=0 ",
		"keyterms=off position=on audio_files=1 audio_hours=10.000 calls=200 false_wakes=0 false_wakes_per_hour=0.000 missed_calls=1 ",
		"keyterms=off position=off audio_files=1 audio_hours=10.000 calls=200 false_wakes=1 false_wakes_per_hour=0.100 missed_calls=1 ",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestMeasureTranscriptMarksUnknownWhenPositionControlIsSilent(t *testing.T) {
	audio, callsPath := transcriptMeasurementInputs(t)
	calls, err := readExpectedCalls(callsPath)
	if err != nil {
		t.Fatal(err)
	}
	results := make([]timedText, 0, len(calls))
	for _, call := range calls {
		results = append(results, timedText{
			From:  call.From,
			To:    call.To,
			Text:  "Wispr, status?",
			Words: []timedWord{{From: call.From, To: call.To, Text: "Wispr,"}},
		})
	}

	var out bytes.Buffer
	code := runMeasureTranscriptFor([]string{"-status-url", safeMeasureStatus(t), "-audio", audio, "-calls", callsPath}, &out, &out,
		transcriptStreamFunc(func(context.Context, []string, []string, *measurementStatus) (transcriptRun, error) {
			return transcriptRun{
				files:   1,
				samples: 10 * 60 * 60 * local.SampleRate,
				text:    results,
				final:   true,
			}, nil
		}))

	if code != 1 {
		t.Fatalf("exit = %d, want 1:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "UNKNOWN: position-off control counted no false wakes") {
		t.Fatalf("output = %q, want a failed position-off control", out.String())
	}
}

func TestMeasurementResultsRequireFinalizeReplyBeforeCompletion(t *testing.T) {
	results := &measurementResults{}
	if err := results.Message(&api.MessageResponse{IsFinal: true}); err != nil {
		t.Fatal(err)
	}
	if err := results.Close(&api.CloseResponse{}); err != nil {
		t.Fatal(err)
	}
	if closed, final, _ := results.state(); !closed || final {
		t.Fatalf("ordinary final then close = closed %t final %t, want closed without final completion", closed, final)
	}

	if err := results.Message(&api.MessageResponse{IsFinal: true, FromFinalize: true}); err != nil {
		t.Fatal(err)
	}
	if _, final, _ := results.state(); !final {
		t.Fatal("finalize reply did not complete the stream")
	}
}

func TestMeasurementResultsRejectsAbnormalCloseAfterFinalize(t *testing.T) {
	results := &measurementResults{}
	if err := results.Message(&api.MessageResponse{FromFinalize: true}); err != nil {
		t.Fatal(err)
	}
	results.SocketClosed(io.ErrUnexpectedEOF)
	if err := results.Close(&api.CloseResponse{}); err != nil {
		t.Fatal(err)
	}
	closed, final, err := results.state()
	if !closed || !final || err == nil {
		t.Fatalf("state = closed %t final %t err %v, want abnormal close error", closed, final, err)
	}
}

func transcriptMeasurementInputs(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	audio := filepath.Join(root, "audio")
	writeWAV(t, audio, "speech.wav", .1, 0)
	calls := make([]expectedCall, 200)
	for i := range calls {
		calls[i] = expectedCall{From: float64(2 + 2*i), To: float64(2+2*i) + .2}
	}
	data, err := json.Marshal(calls)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "calls.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return audio, path
}
