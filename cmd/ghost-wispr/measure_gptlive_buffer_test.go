package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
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
// through the unit's tap in 250 ms buffers or in 20 ms frames: on the wire every append of every
// question must be 20 ms, the unit's tap giving the session its live audio in 20 ms frames since
// INFRA-4592's input-frames fix (it gave 250 ms appends before). The report must give each
// answer's way, exchange, session and the session's age, each way's pacing with the session's own
// G-b, and each way's pacing after an exchange of each way, live and under -score; with one
// session, no line "in session 1". The control, -product alone, sends every question in 20 ms
// frames and reports no way.
func TestTheInputBufferSendsEachExchangesRoomAudioInItsWay(t *testing.T) {
	runParallel(t)
	allOf := func(run []int, ms int) bool {
		return len(run) > 0 && !slices.ContainsFunc(run, func(x int) bool { return x != ms })
	}

	t.Run("-input-buffer 250ms", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "run")
			sessions, report := appendsRun(t, bufferQuestions, 1000, liveSpeed, out, func(o *timelineOptions) { o.inputBuffer = 250 * time.Millisecond }, nil, nil)
			if len(sessions) != 1 {
				t.Fatalf("%d sessions, want the one: -input-buffer keeps -product's session\n%s", len(sessions), report)
			}
			chunks := questionChunks(sessions[0])
			t.Logf("each question's appends, in ms: %v", chunks)
			if len(chunks) != len(bufferQuestions) {
				t.Fatalf("the server heard %d questions, want %d: %v", len(chunks), len(bufferQuestions), chunks)
			}
			for k := range bufferQuestions {
				if !allOf(chunks[k], 20) {
					t.Errorf("%s reached GPT-Live in appends of %v ms, want each 20 ms: the tap paces 20 ms frames", bufferQuestions[k], chunks[k])
				}
			}
			var stdout, stderr strings.Builder
			scoreTimeline(t.Context(), &timelineOptions{score: out}, newFakeListen(t).client(), &stdout, &stderr)
			for _, run := range []struct{ name, report string }{{"live", report}, {"-score", stdout.String()}} {
				for _, want := range []string{
					"\nsessions: -input-buffer: -product's one session, a new one only after a short end; each exchange's room audio goes to it in 250 ms buffers through the unit's tap",
					"by exchange in pairs from the first: 250 ms, 250 ms, 20 ms, 20 ms, and on\n",
					"\npacing 1-list.wav (list, 250 ms; exchange 0, session 1 ",
					"\npacing 2-back.wav (back, 250 ms; exchange 0, session 1 ",
					"\npacing 3-list.wav (list, 250 ms; exchange 1, session 1 ",
					"\npacing 4-list.wav (list, 20 ms; exchange 2, session 1 ",
					"\npacing 5-list.wav (list, 20 ms; exchange 3, session 1 ",
					"\npacing 6-list.wav (list, 250 ms; exchange 4, session 1 ",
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
				if strings.Contains(run.report, "in session 1") {
					t.Errorf("%s: a run of one session gives lines \"in session 1\":\n%s", run.name, run.report)
				}
				for _, way := range []string{"250 ms", "20 ms"} {
					if line := reportLine(run.report, "pacing "+way+": "); !strings.Contains(line, "; the session's own G-b fired on ") {
						t.Errorf("%s: the %s pacing %q gives no session's own G-b", run.name, way, line)
					}
				}
			}
		})
	})

	t.Run("control: -product alone", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sessions, report := appendsRun(t, bufferQuestions, 1000, liveSpeed, filepath.Join(t.TempDir(), "run"), func(*timelineOptions) {}, nil, nil)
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
			for _, line := range []string{"-input-buffer", "pacing 250 ms", "pacing 20 ms", ", 250 ms;", ", 20 ms;", "; exchange ", "in session 1"} {
				if strings.Contains(report, line) {
					t.Errorf("the report holds %q without -input-buffer:\n%s", line, report)
				}
			}
		})
	})
}

// reopenedAge matches 3-list.wav's pacing in an -input-buffer run's second session: its session's
// age when its audio began, and where its loud audio began on that session's stream.
var reopenedAge = regexp.MustCompile(`\nsession 2: pacing 3-list\.wav \(list, 20 ms; exchange 2, session 2 ([\d.]+) s old\): text [\d.]+ to [\d.]+ s, loud audio ([\d.]+) to `)

// reopenedEnd matches the report's line on why session 1 ended, and where on its stream.
var reopenedEnd = regexp.MustCompile(`\nsession 1 ended short at ([\d.]+) s of its stream: the search of 2-web\.wav did not answer within 3s`)

// TestAnInputBufferRunSaysWhenASessionReopened fails if an -input-buffer run that a short end
// made go on in a new session mixes the two sessions' answers in its ways' pacing without saying
// so: here 2-web.wav's search never ends, the run stops waiting for it 3 s on and goes on in
// session 2 from 3-list.wav. Each answer's pacing must give its exchange, its session and the
// session's age, 3-list.wav's counted from session 2's open, under session 1's end; the report
// must say the ways' answers are of 2 sessions, give each way's pacing in session 1 alone, and
// count an answer after an exchange's way only when that exchange was in its session (3-list.wav
// follows exchange 1 of session 1, so no "20 ms after a 250 ms exchange"); live and under -score.
// Sol's review of PR #301, round 1: settle reopened the -input-buffer session, the run's ways
// pooled both sessions, and the report still said "one session".
func TestAnInputBufferRunSaysWhenASessionReopened(t *testing.T) {
	runParallel(t)
	synctest.Test(t, func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "run")
		names := []string{"1-list.wav", "2-web.wav", "3-list.wav", "4-list.wav", "5-list.wav"}
		sessions, report := appendsRun(t, names, 1000, liveSpeed, out, func(o *timelineOptions) {
			o.inputBuffer, o.searchWait = 250*time.Millisecond, 3*time.Second
		}, func(q int) *liveAnswer {
			if q == 2 {
				return &liveAnswer{words: 8, late: -1, reset: -1, ack: 3, search: -1}
			}
			return plainAnswer(4)
		}, nil)
		if len(sessions) != 2 {
			t.Fatalf("%d sessions, want 2: session 1 ends at 2-web.wav's search timeout\n%s", len(sessions), report)
		}
		var stdout, stderr strings.Builder
		scoreTimeline(t.Context(), &timelineOptions{score: out}, newFakeListen(t).client(), &stdout, &stderr)
		for _, run := range []struct{ name, report string }{{"live", report}, {"-score", stdout.String()}} {
			for _, want := range []string{
				"\nsession 1: pacing 1-list.wav (list, 250 ms; exchange 0, session 1 ",
				"\nsession 1: pacing 2-web.wav (web, 250 ms; exchange 1, session 1 ",
				"\nsession 2: pacing 3-list.wav (list, 20 ms; exchange 2, session 2 ",
				"\nsession 2: pacing 4-list.wav (list, 20 ms; exchange 3, session 2 ",
				"\nsession 2: pacing 5-list.wav (list, 250 ms; exchange 4, session 2 ",
				"\nall sessions: pacing by way: the answers of 2 sessions: a short end reopened the session, and a new session has a new seed and starts its age again",
				"\nall sessions: pacing 250 ms: 3 answers; ",
				"\nall sessions: pacing 250 ms in session 1: 2 answers; ",
				"\nall sessions: pacing 20 ms: 2 answers; ",
				"\nall sessions: pacing 20 ms in session 1: no answer with loud audio\n",
				"\nall sessions: pacing 250 ms after a 250 ms exchange: 1 answers; ",
				"\nall sessions: pacing 250 ms after a 20 ms exchange: 1 answers; ",
				"\nall sessions: pacing 20 ms after a 20 ms exchange: 1 answers; ",
			} {
				if !strings.Contains(run.report, want) {
					t.Errorf("%s: the report lacks %q:\n%s", run.name, want, run.report)
				}
			}
			if line := "pacing 20 ms after a 250 ms exchange"; strings.Contains(run.report, line) {
				t.Errorf("%s: the report holds %q: 3-list.wav's exchange before was in session 1\n%s", run.name, line, run.report)
			}
			age, end := reopenedAge.FindStringSubmatch(run.report), reopenedEnd.FindStringSubmatch(run.report)
			if age == nil || end == nil {
				t.Errorf("%s: no age of 3-list.wav's session (%v) or end of session 1 (%v):\n%s", run.name, age, end, run.report)
				continue
			}
			ageS, _ := strconv.ParseFloat(age[1], 64)
			endS, _ := strconv.ParseFloat(end[1], 64)
			if age[1] != age[2] || ageS >= endS {
				t.Errorf("%s: 3-list.wav's session %s s old, its loud audio from %s s, session 1 ended at %s s; want its audio's start on session 2's stream, under session 1's end", run.name, age[1], age[2], end[1])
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
// file and line, an -input-buffer run's question whose way is not its exchange's, that has no
// exchange or a negative one, whose exchange skips one, goes back or does not start at 0, a back
// question in an exchange other than the question's before it, or another question in that
// exchange; a negative exchange or any exchange in a run kept without -input-buffer; or a
// product.json buffer -input-buffer cannot send (20 ms, or beside -burst). Sol's review of PR
// #301, round 1: list(0), back(1), list(1) scored, and so did "exchange":-1 and -2 in an ordinary
// run, PASS with 231 measured words. The controls, an -input-buffer run kept as the live run
// writes it, with and without a back question in its exchange, score.
func TestKeptInputBuffersAreChecked(t *testing.T) {
	runParallel(t)
	buffered := func([]byte) []byte { return []byte(`{"functions":[],"input_buffer_ms":250}` + "\n") }
	// exchanges gives questions.jsonl's eight lines the exchanges ex, each with its exchange's way,
	// line 2 renamed a back question when back; change then edits each line's fields.
	exchanges := func(ex []int, back bool, change func(k int, f map[string]any)) func(*testing.T, []byte) []byte {
		return func(t *testing.T, data []byte) []byte {
			return withFields(t, data, func(k int) map[string]any {
				f := map[string]any{"way": timelineBufferWay(250, ex[k]), "exchange": ex[k]}
				if back && k == 1 {
					f["name"], f["kind"] = "q2-back.wav", kindBack
				}
				if change != nil {
					change(k, f)
				}
				return f
			})
		}
	}
	seq := []int{0, 1, 2, 3, 4, 5, 6, 7}
	plain := func(change func(k int, f map[string]any)) func(*testing.T, []byte) []byte {
		return exchanges(seq, false, change)
	}
	for _, tc := range []struct {
		name      string
		product   func([]byte) []byte
		questions func(*testing.T, []byte) []byte
		want      string // the verdict's start; "" for a control
	}{
		{"control: as the live run writes it", buffered, plain(nil), ""},
		{"control: a back question in its exchange", buffered, exchanges([]int{0, 0, 1, 2, 3, 4, 5, 6}, true, nil), ""},
		{"a back question in the next exchange", buffered, exchanges([]int{0, 1, 1, 2, 3, 4, 5, 6}, true, nil),
			"UNKNOWN: questions.jsonl line 2 of session 1: q2-back.wav in exchange 1 after exchange 0; in an -input-buffer run it stays in the exchange of the question before it (0)"},
		{"a question in the exchange before", buffered, exchanges([]int{0, 0, 1, 2, 3, 4, 5, 6}, false, nil),
			"UNKNOWN: questions.jsonl line 2 of session 1: q2.wav in exchange 0 after exchange 0; in an -input-buffer run it opens the next exchange (1)"},
		{"a way not its exchange's", buffered, plain(func(k int, f map[string]any) {
			if k == 0 {
				f["way"] = wayFrames
			}
		}), "UNKNOWN: questions.jsonl line 1 of session 1: way \"20 ms\"; an -input-buffer run sends exchange 0's room audio in 250 ms"},
		{"no exchange", buffered, plain(func(k int, f map[string]any) {
			if k == 1 {
				f["exchange"] = nil
			}
		}), "UNKNOWN: questions.jsonl line 2 of session 1: q2.wav has no exchange"},
		{"a negative exchange", buffered, plain(func(k int, f map[string]any) {
			if k == 2 {
				f["exchange"] = -1
			}
		}), "UNKNOWN: questions.jsonl line 3: exchange -1 is no exchange number"},
		{"exchanges from 1", buffered, exchanges([]int{1, 2, 3, 4, 5, 6, 7, 8}, false, nil),
			"UNKNOWN: questions.jsonl line 1 of session 1: q1.wav in exchange 1 after exchange -1; in an -input-buffer run it opens the next exchange (0)"},
		{"an exchange skipped", buffered, exchanges([]int{0, 1, 2, 4, 5, 6, 7, 8}, false, nil),
			"UNKNOWN: questions.jsonl line 4 of session 1: q4.wav in exchange 4 after exchange 2; in an -input-buffer run it opens the next exchange (3)"},
		{"an exchange back", buffered, exchanges([]int{0, 1, 2, 3, 2, 5, 6, 7}, false, nil),
			"UNKNOWN: questions.jsonl line 5 of session 1: q5.wav in exchange 2 after exchange 3; in an -input-buffer run it opens the next exchange (4)"},
		{"an exchange without -input-buffer", nil, func(t *testing.T, data []byte) []byte {
			return withFields(t, data, func(k int) map[string]any { return map[string]any{"exchange": k} })
		}, "UNKNOWN: questions.jsonl line 1 of session 1: exchange 0; only an -input-buffer run numbers its exchanges"},
		{"exchange -1 without -input-buffer", nil, func(t *testing.T, data []byte) []byte {
			return withFields(t, data, func(int) map[string]any { return map[string]any{"exchange": -1} })
		}, "UNKNOWN: questions.jsonl line 1: exchange -1 is no exchange number"},
		{"exchange -2 without -input-buffer", nil, func(t *testing.T, data []byte) []byte {
			return withFields(t, data, func(int) map[string]any { return map[string]any{"exchange": -2} })
		}, "UNKNOWN: questions.jsonl line 1: exchange -2 is no exchange number"},
		{"a buffer of 20 ms", func([]byte) []byte { return []byte(`{"functions":[],"input_buffer_ms":20}` + "\n") }, plain(nil),
			"UNKNOWN: product.json: input_buffer_ms 20 is no buffer -input-buffer sends"},
		{"a buffer beside -burst", func([]byte) []byte { return []byte(`{"functions":[],"burst":true,"input_buffer_ms":250}` + "\n") }, plain(nil),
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
