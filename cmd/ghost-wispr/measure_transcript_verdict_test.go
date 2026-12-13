package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
