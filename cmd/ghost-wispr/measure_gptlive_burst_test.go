package main

import (
	"encoding/base64"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
)

// burstSpeed is how many times as fast as real time burstRun runs: slower than liveSpeed, so that
// a 250 ms microphone buffer takes 62.5 ms, and real-time input stays apart from a burst on a
// loaded machine.
const burstSpeed = 4

// burstAppend is an input audio append GPT-Live's test server took: when, how many 24 kHz samples
// it holds, and whether any of them is not zero.
type burstAppend struct {
	at      time.Time
	samples int
	sound   bool
}

// burstRun runs the instrument with -product, and -burst as burst says, over GPT-Live's test
// server at burstSpeed times real time, on 1-list.wav, 2-back.wav and 3-list.wav, 1,800 ms tones
// each answered with plainAnswer(4), kept in out; it returns each session's input audio appends as
// the server took them, and the report.
func burstRun(t *testing.T, burst bool, out string) (sessions [][]burstAppend, report string) {
	t.Helper()
	return appendsRun(t, []string{"1-list.wav", "2-back.wav", "3-list.wav"}, 1800, burstSpeed, out, func(o *timelineOptions) { o.burst = burst }, nil)
}

// appendsRun runs the instrument with -product, as set changes its options, over GPT-Live's test
// server at speed times real time, on questions under names, ms-long tones each answered as
// answerFor says, numbered across sessions from 1 (plainAnswer(4) each when nil), kept in out; it
// serves each session the run opens, and returns each one's input audio appends as the server
// took them, and the report.
func appendsRun(t *testing.T, names []string, ms, speed int, out string, set func(o *timelineOptions), answerFor func(q int) *liveAnswer) (sessions [][]burstAppend, report string) {
	t.Helper()
	if answerFor == nil {
		answerFor = func(int) *liveAnswer { return plainAnswer(4) }
	}
	cfg := productConfig()
	o := liveOptions(t, writeQuestions(t, names, ms))
	o.product = timelineProductFor(t.Context(), &cfg, slog.New(slog.DiscardHandler))
	o.playRate, o.out, o.keep = timelineQuestionRate*speed, out, true
	set(o)
	server := gptlivetest.NewServer(t)
	var stdout, stderr strings.Builder
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		runTimeline(t.Context(), o, fakeLiveBackends(server, newFakeListen(t), speed), &stdout, &stderr)
	}()
	var mu sync.Mutex
	heard := make(chan int, 256)
	deadlineAt := time.Now().Add(90 * time.Second)
	for first := true; ; first = false {
		var conn *gptlivetest.Conn
		if first {
			conn = server.Connection(t)
		} else if conn = server.ConnectionBefore(t, finished, time.Until(deadlineAt)); conn == nil {
			break
		}
		conn.Start(t)
		conn.StreamEvery(t, gptlivetest.StreamDelta/time.Duration(speed))
		mu.Lock()
		k := len(sessions)
		sessions = append(sessions, nil)
		mu.Unlock()
		closed, before := make(chan struct{}), len(heard)
		go speakAnswersSeeing(t, conn, func(q int) *liveAnswer { return answerFor(before + q) }, heard, closed, func(e gptlivetest.ClientEvent) {
			if e.Type != gptlivetest.SessionAudioAppend {
				return
			}
			raw, _ := base64.StdEncoding.DecodeString(e.Audio)
			mu.Lock()
			sessions[k] = append(sessions[k], burstAppend{at: time.Now(), samples: len(raw) / 2, sound: strings.Trim(string(raw), "\x00") != ""})
			mu.Unlock()
		})
		select {
		case <-closed:
			continue
		case <-finished:
		case <-time.After(time.Until(deadlineAt)):
			t.Fatal("the run did not end")
		}
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Fatal("the run ended without closing its session")
		}
		break
	}
	<-finished
	mu.Lock()
	defer mu.Unlock()
	return sessions, stdout.String() + stderr.String()
}

// soundsAtOnce is, for each run of appends with sound in appends (a question), how many ms of its
// sound the server took within within of the run's first append.
func soundsAtOnce(appends []burstAppend, within time.Duration) []float64 {
	var out []float64
	for k := 0; k < len(appends); k++ {
		if !appends[k].sound {
			continue
		}
		first, samples := appends[k].at, 0
		for ; k < len(appends) && appends[k].sound; k++ {
			if appends[k].at.Sub(first) <= within {
				samples += appends[k].samples
			}
		}
		out = append(out, float64(samples)/24)
	}
	return out
}

// TestTheBurstWaySendsTheQuestionAsTheTapDoes fails if -burst does not send each exchange's
// question to GPT-Live, in turn, as the unit's tap sends it and in real time, each exchange in a
// session of its own. In the first exchange's session the server must take more than 1,000 ms of
// its first question's sound within 50 ms of its first: the tap's replay of the 1,290 ms from the
// wake word (timelineWakeHeard), and what queued while the session connected, at once when the
// session starts. The back question after it, in the same session, and the second exchange's
// question, in its own, must come in real time: no more than 500 ms, two 250 ms microphone
// buffers, which real time gives in 125 ms at burstSpeed. The report must give each answer's way,
// the back question's its exchange's, and each way's pacing, live and under -score, with each
// session ended by its exchange's end and none short; the kept run with the back question's way
// removed, or the second session's question given the burst way, must read UNKNOWN. The control,
// -product without -burst, sends every question in real time in one session, and its report gives
// no way.
func TestTheBurstWaySendsTheQuestionAsTheTapDoes(t *testing.T) {
	runParallel(t)
	const within, burstMS, realMS = 50 * time.Millisecond, 1000.0, 500.0

	t.Run("-burst", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "run")
		sessions, report := burstRun(t, true, out)
		if len(sessions) != 2 {
			t.Fatalf("%d sessions, want one for each of the 2 exchanges:\n%s", len(sessions), report)
		}
		for k, want := range []struct {
			way       string
			questions string
			atLeast   []float64
			atMost    []float64
		}{
			{wayBurst, "1-list.wav and 2-back.wav", []float64{burstMS, 0}, []float64{1e9, realMS}},
			{wayRealTime, "3-list.wav", []float64{0}, []float64{realMS}},
		} {
			sounds := soundsAtOnce(sessions[k], within)
			t.Logf("session %d (%s, the %s way): %v ms of its questions' sound within %v of each one's first", k+1, want.questions, want.way, sounds, within)
			ok := len(sounds) == len(want.atLeast)
			for j := 0; ok && j < len(sounds); j++ {
				ok = sounds[j] > want.atLeast[j] && sounds[j] <= want.atMost[j]
			}
			if !ok {
				t.Errorf("session %d (%s, the %s way) took %v ms of its questions' sound within %v of each one's first; want more than %v ms and no more than %v",
					k+1, want.questions, want.way, sounds, within, want.atLeast, want.atMost)
			}
		}
		var stdout, stderr strings.Builder
		scoreTimeline(t.Context(), &timelineOptions{score: out}, newFakeListen(t).client(), &stdout, &stderr)
		for _, run := range []struct{ name, report string }{{"live", report}, {"-score", stdout.String()}} {
			for _, want := range []string{
				"\nsessions: -burst: a session for each exchange, its question sent in turn as the unit's tap sends it (burst: the session opens 1.29 s after the question's first word starts",
				"its exchange done (" + timelineBurstEnd + "); the run went on in session 2 (session-2)",
				"\nsession 1: pacing 1-list.wav (list, burst): text ",
				"\nsession 1: pacing 2-back.wav (back, burst): text ",
				"\nsession 2: pacing 3-list.wav (list, real time): text ",
				"\nall sessions: pacing burst: 2 answers; ",
				"\nall sessions: pacing burst list: 1 answers; ",
				"\nall sessions: pacing burst back: 1 answers; ",
				"\nall sessions: pacing real time: 1 answers; ",
				"\nall sessions: pacing real time list: 1 answers; ",
			} {
				if !strings.Contains(run.report, want) {
					t.Errorf("%s: the report lacks %q:\n%s", run.name, want, run.report)
				}
			}
			if strings.Contains(run.report, "ended short") {
				t.Errorf("%s: a session of -burst ended short:\n%s", run.name, run.report)
			}
		}
		// Sol's review of PR #299, round 1: with the back question's way removed, the kept run read
		// as before, its burst pacing one answer short; so would session 2's question with the
		// other way's. Each must read UNKNOWN, naming the line.
		for _, tc := range []struct {
			file, from, to string
			line           int
			want           string
		}{
			{timelineQuestionsFile, `,"way":"burst"`, "", 1, `UNKNOWN: questions.jsonl line 2 of session 1: way ""; a -burst run sends session 1's questions the burst way`},
			{filepath.Join("session-2", timelineQuestionsFile), `"way":"real time"`, `"way":"burst"`, 0, `UNKNOWN: questions.jsonl line 1 of session 2: way "burst"; a -burst run sends session 2's questions the real time way`},
		} {
			path := filepath.Join(out, tc.file)
			kept, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(string(kept), "\n")
			if edited := strings.Replace(lines[tc.line], tc.from, tc.to, 1); edited != lines[tc.line] {
				lines[tc.line] = edited
			} else {
				t.Fatalf("%s line %d holds no %s: %s", tc.file, tc.line+1, tc.from, lines[tc.line])
			}
			if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
				t.Fatal(err)
			}
			stdout.Reset()
			scoreTimeline(t.Context(), &timelineOptions{score: out}, newFakeListen(t).client(), &stdout, &stderr)
			if last := lastLine(stdout.String()); last != tc.want {
				t.Errorf("%s with line %d's %s made %s: %q, want %q", tc.file, tc.line+1, tc.from, tc.to, last, tc.want)
			}
			if err := os.WriteFile(path, kept, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	})

	t.Run("control: -product without -burst", func(t *testing.T) {
		sessions, report := burstRun(t, false, filepath.Join(t.TempDir(), "run"))
		if len(sessions) != 1 {
			t.Fatalf("%d sessions, want 1:\n%s", len(sessions), report)
		}
		sounds := soundsAtOnce(sessions[0], within)
		t.Logf("the session: %v ms of its questions' sound within %v of each one's first", sounds, within)
		if len(sounds) != 3 || slices.Max(sounds) > realMS {
			t.Errorf("the session took %v ms of its questions' sound within %v of each one's first; want 3 questions, each no more than %.0f ms", sounds, within, realMS)
		}
		for _, line := range []string{"-burst", "pacing burst", "pacing real time", ", burst)", ", real time)"} {
			if strings.Contains(report, line) {
				t.Errorf("the report holds %q without -burst:\n%s", line, report)
			}
		}
	})
}

// ownGuardLine is 1-list.wav's pacing: the loud frames G-b fired on and the measured words it made
// unknown, as the analysis reads them, and the session's own G-b's frames and words.
var ownGuardLine = regexp.MustCompile(`\npacing 1-list\.wav \(list\): [^\n]*; G-b fired on (\d+) loud frames, (\d+) of (\d+) measured words unknown; the session's own G-b fired on (\d+) loud frames and made (\d+) words unknown\n`)

// TestTheReportGivesTheSessionsOwnGuard fails if an answer's pacing does not give, beside the
// measured words G-b made unknown, the session's own G-b as its trace gave it (guard.jsonl): the
// loud frames it fired on and the words it made unknown, which the "voice delivery guard" log
// counts, live and under -score. An answer with a late word, 2,400 ms after its fragment, must show
// the session firing on the frames the analysis fires on, and making unknown one word or more, no
// fewer than the measured words the analysis counts: the analysis's count is a lower bound (on the
// D23p run of 2026-12-17 the session logged words=6 where the analysis said 0 of 4). The control,
// an answer with no late word, shows no firing and no word. A kept run with no guard.jsonl, kept
// before it, says the session's own G-b was not recorded, not 0.
func TestTheReportGivesTheSessionsOwnGuard(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name   string
		answer *liveAnswer
		late   bool
	}{
		{"a late word", &liveAnswer{words: 10, late: 5, reset: -1}, true},
		{"control: no late word", plainAnswer(10), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeQuestions(t, []string{"1-list.wav"}, 400)
			out := filepath.Join(t.TempDir(), "run")
			o := liveOptions(t, dir)
			o.out, o.keep = out, true
			deepgram := newFakeListen(t)
			_, report, _ := liveRun(t, o, deepgram, func(q int) *liveAnswer {
				if q == 1 {
					return tc.answer
				}
				return nil
			})
			var stdout, stderr strings.Builder
			scoreTimeline(t.Context(), &timelineOptions{score: out}, deepgram.client(), &stdout, &stderr)
			for _, run := range []struct{ name, report string }{{"live", report}, {"-score", stdout.String()}} {
				m := ownGuardLine.FindStringSubmatch(run.report)
				if m == nil {
					t.Fatalf("%s: no pacing of 1-list.wav with the session's own G-b:\n%s", run.name, run.report)
				}
				t.Logf("%s:%s", run.name, strings.TrimSuffix(m[0], "\n"))
				n := make([]int, 5)
				for k := range n {
					n[k], _ = strconv.Atoi(m[k+1])
				}
				fired, guarded, ownFired, ownWords := n[0], n[1], n[3], n[4]
				switch {
				case tc.late && (fired == 0 || ownFired != fired || ownWords == 0 || ownWords < guarded):
					t.Errorf("%s: the analysis's G-b fired on %d frames with %d measured words unknown, the session's on %d with %d words; want the same frames, one or more, and no fewer words:\n%s",
						run.name, fired, guarded, ownFired, ownWords, m[0])
				case !tc.late && (fired != 0 || ownFired != 0 || ownWords != 0):
					t.Errorf("control: %s: the analysis's G-b fired on %d frames, the session's on %d with %d words; want none:\n%s", run.name, fired, ownFired, ownWords, m[0])
				}
			}
			if err := os.Remove(filepath.Join(out, timelineGuardFile)); err != nil {
				t.Fatal(err)
			}
			stdout.Reset()
			scoreTimeline(t.Context(), &timelineOptions{score: out}, deepgram.client(), &stdout, &stderr)
			if want := "; the session's own G-b not recorded (a run kept before guard.jsonl)\n"; !strings.Contains(stdout.String(), want) {
				t.Errorf("a kept run with no %s: the report lacks %q:\n%s", timelineGuardFile, want, stdout.String())
			}
		})
	}
}

// withWays is questions.jsonl's data with each line k's way set to way(k), none for "".
func withWays(data []byte, way func(k int) string) []byte {
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	for k, line := range lines {
		if w := way(k); w != "" {
			lines[k] = strings.TrimSuffix(line, "}") + `,"way":"` + w + `"}`
		}
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}

// TestKeptWaysAndGuardsAreChecked fails if -score takes, without reading UNKNOWN and naming the
// file, a questions.jsonl way that is not its session's: any way in a run kept without -burst, and
// in a -burst run a missing way or the other way's; or a guard.jsonl firing that is not on the
// stream, or not after the line above it, the same firing twice included, or has words below 0.
// Sol's review of PR #299, round 1: a question whose way was removed left the per-way pacing, and
// a repeated firing added its words, with the run read as before. The controls score: the run as
// kept, the same run kept as -burst with every question's way burst, and one firing alone.
func TestKeptWaysAndGuardsAreChecked(t *testing.T) {
	runParallel(t)
	keptBurst := func([]byte) []byte { return []byte(`{"functions":[],"burst":true}` + "\n") }
	ways := func(way func(k int) string) func([]byte) []byte {
		return func(data []byte) []byte { return withWays(data, way) }
	}
	firings := func(lines ...string) func([]byte) []byte {
		return func([]byte) []byte { return []byte(strings.Join(lines, "\n") + "\n") }
	}
	for _, tc := range []struct {
		name string
		edit map[string]func(data []byte) []byte
		want string // the file the verdict must name; "" for a control
	}{
		{"control: the run as kept", nil, ""},
		{"control: kept as -burst, every way burst", map[string]func([]byte) []byte{
			timelineProductFile:   keptBurst,
			timelineQuestionsFile: ways(func(int) string { return wayBurst }),
		}, ""},
		{"control: one firing", map[string]func([]byte) []byte{
			timelineGuardFile: firings(`{"frame_end":48000,"gap_ms":1880,"words":6}`),
		}, ""},
		{"a way of neither", map[string]func([]byte) []byte{
			timelineQuestionsFile: ways(func(k int) string { return map[bool]string{true: "sideways"}[k == 0] }),
		}, timelineQuestionsFile},
		{"a way in a run kept without -burst", map[string]func([]byte) []byte{
			timelineQuestionsFile: ways(func(int) string { return wayBurst }),
		}, timelineQuestionsFile},
		{"-burst, one question's way missing", map[string]func([]byte) []byte{
			timelineProductFile:   keptBurst,
			timelineQuestionsFile: ways(func(k int) string { return map[bool]string{true: wayBurst}[k != 1] }),
		}, timelineQuestionsFile},
		{"-burst, the first session's questions the real-time way", map[string]func([]byte) []byte{
			timelineProductFile:   keptBurst,
			timelineQuestionsFile: ways(func(int) string { return wayRealTime }),
		}, timelineQuestionsFile},
		{"a firing past the stream", map[string]func([]byte) []byte{
			timelineGuardFile: firings(`{"frame_end":999999999,"gap_ms":1880,"words":1}`),
		}, timelineGuardFile},
		{"a firing before the one above it", map[string]func([]byte) []byte{
			timelineGuardFile: firings(`{"frame_end":48000,"gap_ms":1880,"words":1}`, `{"frame_end":24000,"gap_ms":1880,"words":0}`),
		}, timelineGuardFile},
		{"the same firing twice", map[string]func([]byte) []byte{
			timelineGuardFile: firings(`{"frame_end":48000,"gap_ms":1880,"words":6}`, `{"frame_end":48000,"gap_ms":1880,"words":6}`),
		}, timelineGuardFile},
		{"a firing with words below 0", map[string]func([]byte) []byte{
			timelineGuardFile: firings(`{"frame_end":48000,"gap_ms":1880,"words":-1}`),
		}, timelineGuardFile},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := recordSynth(t, synthAnswers()).dir
			for file, edit := range tc.edit {
				path := filepath.Join(dir, file)
				data, err := os.ReadFile(path)
				if err != nil && !errors.Is(err, fs.ErrNotExist) {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, edit(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var stdout, stderr strings.Builder
			scoreTimeline(t.Context(), &timelineOptions{score: dir}, newFakeListen(t).client(), &stdout, &stderr)
			last := lastLine(stdout.String())
			if tc.want == "" {
				for _, file := range []string{timelineQuestionsFile, timelineGuardFile, timelineProductFile} {
					if strings.HasPrefix(last, "UNKNOWN: "+file) {
						t.Errorf("control: %q", last)
					}
				}
				return
			}
			if !strings.HasPrefix(last, "UNKNOWN: "+tc.want+" line ") {
				t.Errorf("%q, want UNKNOWN naming %s", last, tc.want)
			}
		})
	}
}
