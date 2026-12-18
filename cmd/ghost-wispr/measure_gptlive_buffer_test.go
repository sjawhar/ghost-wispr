package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// bufferQuestions are the questions of TestTheInputBufferSendsEachExchangesRoomAudioInItsWay:
// exchanges 0 (1-list.wav and its back question) and 1 in 250 ms buffers, 2 and 3 in 20 ms
// frames, 4 in buffers again, so that each way follows an exchange of each.
var bufferQuestions = []string{"1-list.wav", "2-back.wav", "3-list.wav", "4-list.wav", "5-list.wav", "6-list.wav"}

// questionChunks is, for each run of appends with sound in appends (a question), the appends'
// lengths in ms of GPT-Live's 24 kHz input, each rounded to the ms.
func questionChunks(appends []burstAppend) [][]int {
	var out [][]int
	for k := 0; k < len(appends); k++ {
		if !appends[k].sound {
			continue
		}
		var run []int
		for ; k < len(appends) && appends[k].sound; k++ {
			run = append(run, (appends[k].samples+12)/24)
		}
		out = append(out, run)
	}
	return out
}

// TestTheInputBufferSendsEachExchangesRoomAudioInItsWay fails if -product -input-buffer 250ms does
// not keep one session and send each exchange's room audio, by exchange in pairs from the first,
// through the unit's tap in 250 ms buffers or in 20 ms frames: on the wire, every append of
// 1-list.wav, its back question and 3-list.wav must be 250 ms, every one of 4-list.wav and
// 5-list.wav 20 ms, and 6-list.wav's 250 ms again. The report must give each answer's way, each
// way's pacing with the session's own G-b, and each way's pacing after an exchange of each way,
// live and under -score. The control, -product alone, sends every question in 20 ms frames and
// reports no way.
func TestTheInputBufferSendsEachExchangesRoomAudioInItsWay(t *testing.T) {
	runParallel(t)
	allOf := func(run []int, ms int) bool {
		return len(run) > 0 && !slices.ContainsFunc(run, func(x int) bool { return x != ms })
	}

	t.Run("-input-buffer 250ms", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "run")
		sessions, report := appendsRun(t, bufferQuestions, 1000, liveSpeed, out, func(o *timelineOptions) { o.inputBuffer = 250 * time.Millisecond })
		if len(sessions) != 1 {
			t.Fatalf("%d sessions, want the one: -input-buffer keeps -product's session\n%s", len(sessions), report)
		}
		chunks := questionChunks(sessions[0])
		t.Logf("each question's appends, in ms: %v", chunks)
		if len(chunks) != len(bufferQuestions) {
			t.Fatalf("the server heard %d questions, want %d: %v", len(chunks), len(bufferQuestions), chunks)
		}
		for k, ms := range []int{250, 250, 250, 20, 20, 250} {
			if !allOf(chunks[k], ms) {
				t.Errorf("%s reached GPT-Live in appends of %v ms, want each %d ms", bufferQuestions[k], chunks[k], ms)
			}
		}
		var stdout, stderr strings.Builder
		scoreTimeline(t.Context(), &timelineOptions{score: out}, newFakeListen(t).client(), &stdout, &stderr)
		for _, run := range []struct{ name, report string }{{"live", report}, {"-score", stdout.String()}} {
			for _, want := range []string{
				"\nsessions: -input-buffer: one session; each exchange's room audio goes to it in 250 ms buffers through the unit's tap",
				"by exchange in pairs from the first: 250 ms, 250 ms, 20 ms, 20 ms, and on\n",
				"\npacing 1-list.wav (list, 250 ms): text ",
				"\npacing 2-back.wav (back, 250 ms): text ",
				"\npacing 3-list.wav (list, 250 ms): text ",
				"\npacing 4-list.wav (list, 20 ms): text ",
				"\npacing 5-list.wav (list, 20 ms): text ",
				"\npacing 6-list.wav (list, 250 ms): text ",
				"\npacing 250 ms: 4 answers; ",
				"\npacing 20 ms: 2 answers; ",
				"\npacing 250 ms back: 1 answers; ",
				"\npacing 250 ms after a 250 ms exchange: 1 answers; ",
				"\npacing 250 ms after a 20 ms exchange: 1 answers; ",
				"\npacing 20 ms after a 250 ms exchange: 1 answers; ",
				"\npacing 20 ms after a 20 ms exchange: 1 answers; ",
			} {
				if !strings.Contains(run.report, want) {
					t.Errorf("%s: the report lacks %q:\n%s", run.name, want, run.report)
				}
			}
			for _, way := range []string{"250 ms", "20 ms"} {
				if line := reportLine(run.report, "pacing "+way+": "); !strings.Contains(line, "; the session's own G-b fired on ") {
					t.Errorf("%s: the %s pacing %q gives no session's own G-b", run.name, way, line)
				}
			}
		}
	})

	t.Run("control: -product alone", func(t *testing.T) {
		sessions, report := appendsRun(t, bufferQuestions, 1000, liveSpeed, filepath.Join(t.TempDir(), "run"), func(*timelineOptions) {})
		if len(sessions) != 1 {
			t.Fatalf("%d sessions, want 1:\n%s", len(sessions), report)
		}
		chunks := questionChunks(sessions[0])
		t.Logf("each question's appends, in ms: %v", chunks)
		if len(chunks) != len(bufferQuestions) {
			t.Fatalf("the server heard %d questions, want %d: %v", len(chunks), len(bufferQuestions), chunks)
		}
		for k, run := range chunks {
			if !allOf(run, 20) {
				t.Errorf("%s reached GPT-Live in appends of %v ms, want each 20 ms", bufferQuestions[k], run)
			}
		}
		for _, line := range []string{"-input-buffer", "pacing 250 ms", "pacing 20 ms", ", 250 ms)", ", 20 ms)", "exchange:"} {
			if strings.Contains(report, line) {
				t.Errorf("the report holds %q without -input-buffer:\n%s", line, report)
			}
		}
	})
}

// reportLine is report's first line starting with prefix, or "".
func reportLine(report, prefix string) string {
	for _, line := range strings.Split(report, "\n") {
		if strings.HasPrefix(line, prefix) {
			return line
		}
	}
	return ""
}

// withFields is questions.jsonl's data with each line k given fields(k): a nil value deletes the
// field.
func withFields(t *testing.T, data []byte, fields func(k int) map[string]any) []byte {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	for k, line := range lines {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatal(err)
		}
		for key, v := range fields(k) {
			if v == nil {
				delete(m, key)
			} else {
				m[key] = v
			}
		}
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		lines[k] = string(b)
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}

// TestKeptInputBuffersAreChecked fails if -score takes, without reading UNKNOWN and naming the
// file, an -input-buffer run's question whose way is not its exchange's, that has no exchange,
// or whose exchange skips one or goes back; an exchange in a run kept without -input-buffer; or a
// product.json buffer -input-buffer cannot send (20 ms, or beside -burst). The control, an
// -input-buffer run kept as the live run writes it, scores.
func TestKeptInputBuffersAreChecked(t *testing.T) {
	runParallel(t)
	buffered := func([]byte) []byte { return []byte(`{"functions":[],"input_buffer_ms":250}` + "\n") }
	asKept := func(k int) map[string]any {
		return map[string]any{"way": timelineBufferWay(250, k), "exchange": k}
	}
	edited := func(change func(k int, f map[string]any)) func(*testing.T, []byte) []byte {
		return func(t *testing.T, data []byte) []byte {
			return withFields(t, data, func(k int) map[string]any {
				f := asKept(k)
				change(k, f)
				return f
			})
		}
	}
	for _, tc := range []struct {
		name      string
		product   func([]byte) []byte
		questions func(*testing.T, []byte) []byte
		want      string // the verdict's start; "" for the control
	}{
		{"control: as the live run writes it", buffered, edited(func(int, map[string]any) {}), ""},
		{"a way not its exchange's", buffered, edited(func(k int, f map[string]any) {
			if k == 0 {
				f["way"] = wayFrames
			}
		}), "UNKNOWN: questions.jsonl line 1 of session 1: way \"20 ms\"; an -input-buffer run sends exchange 0's room audio in 250 ms"},
		{"no exchange", buffered, edited(func(k int, f map[string]any) {
			if k == 1 {
				f["exchange"] = nil
			}
		}), "UNKNOWN: questions.jsonl line 2 of session 1: exchange -1 after exchange 0"},
		{"an exchange skipped", buffered, edited(func(k int, f map[string]any) {
			if k >= 3 {
				f["exchange"], f["way"] = k+1, timelineBufferWay(250, k+1)
			}
		}), "UNKNOWN: questions.jsonl line 4 of session 1: exchange 4 after exchange 2"},
		{"an exchange back", buffered, edited(func(k int, f map[string]any) {
			if k == 4 {
				f["exchange"], f["way"] = 2, timelineBufferWay(250, 2)
			}
		}), "UNKNOWN: questions.jsonl line 5 of session 1: exchange 2 after exchange 3"},
		{"an exchange without -input-buffer", nil, func(t *testing.T, data []byte) []byte {
			return withFields(t, data, func(k int) map[string]any { return map[string]any{"exchange": k} })
		}, "UNKNOWN: questions.jsonl line 1 of session 1: exchange 0; only an -input-buffer run numbers its exchanges"},
		{"a buffer of 20 ms", func([]byte) []byte { return []byte(`{"functions":[],"input_buffer_ms":20}` + "\n") }, edited(func(int, map[string]any) {}),
			"UNKNOWN: product.json: input_buffer_ms 20 is no buffer -input-buffer sends"},
		{"a buffer beside -burst", func([]byte) []byte { return []byte(`{"functions":[],"burst":true,"input_buffer_ms":250}` + "\n") }, edited(func(int, map[string]any) {}),
			"UNKNOWN: product.json: input_buffer_ms 250 is no buffer -input-buffer sends"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := recordSynth(t, synthAnswers()).dir
			if tc.product != nil {
				if err := os.WriteFile(filepath.Join(dir, timelineProductFile), tc.product(nil), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(dir, timelineQuestionsFile)
			data, err := os.ReadFile(path)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, tc.questions(t, data), 0o600); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr strings.Builder
			scoreTimeline(t.Context(), &timelineOptions{score: dir}, newFakeListen(t).client(), &stdout, &stderr)
			last := lastLine(stdout.String())
			if tc.want == "" {
				if strings.HasPrefix(last, "UNKNOWN: "+timelineQuestionsFile) || strings.HasPrefix(last, "UNKNOWN: "+timelineProductFile) {
					t.Errorf("control: %q", last)
				}
				if want := fmt.Sprintf("\npacing %s: ", timelineBufferWay(250, 0)); !strings.Contains(stdout.String(), want) {
					t.Errorf("control: the report lacks %q:\n%s", want, stdout.String())
				}
				return
			}
			if !strings.HasPrefix(last, tc.want) {
				t.Errorf("%q, want it to start %q", last, tc.want)
			}
		})
	}
}
