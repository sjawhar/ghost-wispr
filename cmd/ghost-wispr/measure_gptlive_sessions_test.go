package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
)

// loudIn counts the kept stream's loud frames (keptLoud) from from to before to.
func loudIn(loud []int64, from, to int64) int {
	return sort.Search(len(loud), func(i int) bool { return loud[i] >= to }) - sort.Search(len(loud), func(i int) bool { return loud[i] >= from })
}

// lastLoudEnd is the end of the kept stream's last loud frame before at.
func lastLoudEnd(loud []int64, at int64) int64 {
	return loud[sort.Search(len(loud), func(i int) bool { return loud[i] >= at })-1] + timelineFrame
}

// TestAWebQuestionWaitsForItsSearchsAnswer fails if, over GPT-Live's test server, the question
// after a web question plays before that question's search (a Responses delegation) has been
// answered and the answer has had 5 s with no loud frame (D23: "one sec", then the answer); if a
// web question with no search waits more than the 5 s every answer waits; or if one whose search
// never ends waits other than searchWait after its audio, is not marked search_timeout in
// questions.jsonl where the run stopped waiting, or is followed by another question in its
// session, instead of the run going on in a new one from the question after it. The D23 run of
// 2026-12-15 (release 7bd85fc2) asked each next question 5.0 s after the acknowledgement, 13 web
// answers came in later questions' answers and 12 never, and web had 30 measured words.
func TestAWebQuestionWaitsForItsSearchsAnswer(t *testing.T) {
	runParallel(t)
	dir := writeQuestions(t, []string{"1-web.wav", "2-list.wav", "3-web.wav", "4-list.wav", "5-web.wav", "6-list.wav"}, 400)
	out := filepath.Join(t.TempDir(), "run")
	o := liveOptions(t, dir)
	o.out, o.keep, o.searchWait = out, true, 20*time.Second
	answers := map[int]*liveAnswer{
		1: {words: 23, late: -1, reset: -1, ack: 3, search: 12000},
		2: plainAnswer(3),
		3: plainAnswer(5),
		4: plainAnswer(3),
		5: {words: 23, late: -1, reset: -1, ack: 3, search: -1},
		6: plainAnswer(3),
	}
	_, report, _ := liveRun(t, o, newFakeListen(t), func(q int) *liveAnswer { return answers[q] })
	kept := questionsKept(t, out)
	if len(kept) != 5 {
		t.Fatalf("the first session's questions.jsonl holds %+v, want five questions, the last 5-web.wav\n%s", kept, report)
	}
	loud := keptLoud(t, out)
	ms := func(samples int64) float64 { return float64(samples) / timelinePerMS }
	if n := loudIn(loud, kept[0].N, kept[1].N); n != 23 {
		t.Errorf("1-web.wav's answer holds %d loud frames before 2-list.wav, want 23: the acknowledgement's 3 and, after the 12 s search, the answer's 20\n%s", n, report)
	}
	for _, k := range []int{1, 3} {
		if gap := kept[k].N - lastLoudEnd(loud, kept[k].N); gap < 5000*timelinePerMS || gap > (5000+paceSlack)*timelinePerMS {
			t.Errorf("%s started %.0f ms after the answer before it, want 5000 to %d", kept[k].Name, ms(gap), 5000+paceSlack)
		}
	}
	for k, q := range kept {
		if (q.SearchTimeout != nil) != (k == 4) {
			t.Errorf("%s: search_timeout %v, want one %v", q.Name, q.SearchTimeout, k == 4)
		}
	}
	// The bound counts from where the stream was when the clip had played, which the feeder
	// times on the wall clock and the test stream by its ticks.
	if at := kept[4].SearchTimeout; at != nil {
		if wait := *at - (kept[4].N + 400*timelinePerMS); wait < 19500*timelinePerMS || wait > (20000+paceSlack)*timelinePerMS {
			t.Errorf("the run stopped waiting for 5-web.wav's search %.0f ms after its audio, want searchWait, 19500 to %d", ms(wait), 20000+paceSlack)
		}
	}
	if got := keptNames(t, filepath.Join(out, "session-2")); !slices.Equal(got, []string{"6-list.wav"}) {
		t.Errorf("session-2 asked %v, want 6-list.wav, the question after the one whose search timed out", got)
	}
	data, err := os.ReadFile(filepath.Join(out, timelineEndFile))
	if err != nil {
		t.Fatal(err)
	}
	var end timelineEndLine
	if err := json.Unmarshal(data, &end); err != nil || len(end.Reopened) != 1 || !strings.HasPrefix(end.Reopened[0], "the search of 5-web.wav did not answer within 20s after ") || !slices.Equal(end.Asked, []int{5, 1}) {
		t.Errorf("%s holds %s; want one reopen for 5-web.wav's search, and sessions that asked 5 and 1 questions", timelineEndFile, data)
	}
	if want := "\nsession 1: web: 3 asked; GPT-Live began a search in 2 of their answers; the run stopped waiting for the search's answer of 1: 5-web.wav\n"; !strings.Contains(report, want) {
		t.Errorf("the report lacks %q:\n%s", want, report)
	}
}

// TestASearchsLateAnswerIsNotTheNextQuestions fails if, over GPT-Live's test server, a web
// answer that comes after its search timed out (searchWait, 90 s) counts as the answer of the
// question after it, live or under -score: here 2-web.wav's search ends 97 s on and 3-list.wav
// gets no answer of its own, so list has no measured word; or if the run goes on asking in the
// session that can still bring that answer. Sol's reproduction on PR #277, round 1: the late web
// answer gave list 109 measured words and the run read PASS, exit 0, live and under -score; with
// searchWait 120 s, the control, it read UNKNOWN: list 0.
func TestASearchsLateAnswerIsNotTheNextQuestions(t *testing.T) {
	runParallel(t)
	out := filepath.Join(t.TempDir(), "run")
	o := liveOptions(t, writeQuestions(t, []string{"1-web.wav", "2-web.wav", "3-list.wav"}, 400))
	// 3-list.wav gets no answer: 5 s of the wall clock (50 s of stream) shows it. 2-web.wav's
	// answer must begin within the same wait, or 2-web.wav counts as unanswered and 3-list.wav
	// plays in the first session: at 2 s, a held-up fake's answer that began more than 2 s after
	// its question did that on CI (#299 at a85b3932), and a fake whose answer begins 2.1 s late
	// does it every time.
	o.out, o.keep, o.answerTimeout = out, true, 5*time.Second
	deepgram := newFakeListen(t)
	code, report, _ := liveRun(t, o, deepgram, func(q int) *liveAnswer {
		switch q {
		case 1:
			return plainAnswer(110)
		case 2:
			return &liveAnswer{words: 113, late: -1, reset: -1, ack: 3, search: 97000}
		}
		return nil
	})
	var stdout, stderr strings.Builder
	rescored := scoreTimeline(t.Context(), &timelineOptions{score: out}, deepgram.client(), &stdout, &stderr)
	if code == 0 || rescored == 0 {
		t.Fatalf("an unanswered list question passed on a late web answer: live exit %d, -score exit %d\n%s\n%s", code, rescored, report, stdout.String())
	}
	if got := keptNames(t, out); !slices.Equal(got, []string{"1-web.wav", "2-web.wav"}) {
		t.Errorf("the first session asked %v, want 1-web.wav and 2-web.wav: no question after a search timed out in the session that can still bring its answer", got)
	}
	if got := keptNames(t, filepath.Join(out, "session-2")); !slices.Equal(got, []string{"3-list.wav"}) {
		t.Errorf("session-2 asked %v, want 3-list.wav", got)
	}
	if last := lastLine(stdout.String()); !strings.HasPrefix(last, "UNKNOWN: measured words by kind: list 0") {
		t.Errorf("-score: %q, want UNKNOWN for list's 0 measured words\n%s", last, stdout.String())
	}
}

// lateWebAnswer keeps a session of 1-web.wav answered in 110 words, 2-web.wav answered "one sec"
// in 3 words, and 3-list.wav, after which comes 2-web.wav's late answer, 110 words that go on its
// timeline; at, the stream's count 2 s after the 3 words, where the run stopped waiting for
// 2-web.wav's search when timedOut. It returns the kept directory, scored under -score.
func lateWebAnswer(t *testing.T, timedOut bool) (dir, verdict string, code int) {
	t.Helper()
	b := newSynthRun()
	b.quiet(1000)
	b.question("1-web.wav")
	b.offset = 700
	b.quiet(500)
	for range 110 {
		b.word(0, 100)
	}
	b.quiet(5000)
	b.question("2-web.wav")
	b.offset = 800
	b.quiet(500)
	for range 3 {
		b.word(0, 100)
	}
	b.quiet(2000)
	at := b.sent
	b.quiet(3000)
	b.question("3-list.wav")
	b.quiet(500)
	for range 110 {
		b.word(0, 100)
	}
	b.quiet(5000)
	r, err := newTimelineRecorder(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b.feed(r)
	if timedOut {
		r.questions[1].searchTimeout = at
	}
	if err := r.close(); err != nil {
		t.Fatal(err)
	}
	verdict, code = scoreKept(t, r.dir)
	return r.dir, verdict, code
}

// scoreKept is -score's verdict and exit code for the kept run in dir.
func scoreKept(t *testing.T, dir string) (verdict string, code int) {
	t.Helper()
	var stdout, stderr strings.Builder
	code = scoreTimeline(t.Context(), &timelineOptions{score: dir}, newFakeListen(t).client(), &stdout, &stderr)
	return lastLine(stdout.String()), code
}

// editJSON rewrites line (from 1; 0 for a whole-file record) of the JSON file at path as edit
// leaves its fields.
func editJSON(t *testing.T, path string, line int, edit func(fields map[string]json.RawMessage)) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	if line == 0 {
		lines, line = [][]byte{bytes.TrimSpace(data)}, 1
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(lines[line-1], &fields); err != nil {
		t.Fatal(err)
	}
	edit(fields)
	if lines[line-1], err = json.Marshal(fields); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(bytes.Join(lines, []byte("\n")), '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestAKeptRunOfAnOldFormatReadsUnknown fails if -score reads a kept run of a format d11c3210
// wrote, which no kept run uses, as anything but UNKNOWN naming the format: a web question whose
// search_timeout is true, which says the run stopped waiting but not where, so its late answer's
// words could count for the next question; or a run of more than one session whose run-end.json
// keeps no `asked`, so a session's lost questions.jsonl could take its kinds out of the verdict
// (Sol's reproductions on PR #277, round 2: the first could not be read; the second, with the
// first session's questions.jsonl removed, read PASS, list 462). The controls: a single session
// with no `asked` still reads PASS, as runs kept before it do; the timeout as a stream position
// reads UNKNOWN for list's 0 words.
func TestAKeptRunOfAnOldFormatReadsUnknown(t *testing.T) {
	runParallel(t)
	noAsked := func(fields map[string]json.RawMessage) { delete(fields, "asked") }
	t.Run("search_timeout true", func(t *testing.T) {
		dir, _, _ := lateWebAnswer(t, false)
		editJSON(t, filepath.Join(dir, timelineEndFile), 0, noAsked)
		if verdict, code := scoreKept(t, dir); code != 0 {
			t.Fatalf("control, one session with no asked and no timeout: exit %d, %q; want PASS", code, verdict)
		}
		editJSON(t, filepath.Join(dir, timelineQuestionsFile), 2, func(fields map[string]json.RawMessage) {
			fields["search_timeout"] = json.RawMessage("true")
		})
		if verdict, code := scoreKept(t, dir); code != 1 || !strings.HasPrefix(verdict, "UNKNOWN: ") || !strings.Contains(verdict, "search_timeout true is the format of d11c3210") {
			t.Fatalf("search_timeout true: exit %d, %q; want UNKNOWN naming d11c3210's format", code, verdict)
		}
		if _, verdict, code := lateWebAnswer(t, true); code != 1 || !strings.HasPrefix(verdict, "UNKNOWN: measured words by kind: list 0") {
			t.Fatalf("control, search_timeout a stream position: exit %d, %q; want UNKNOWN for list's 0 words", code, verdict)
		}
	})
	t.Run("sessions with no asked", func(t *testing.T) {
		dir := twoSessions(t, 1)
		editJSON(t, filepath.Join(dir, timelineEndFile), 0, noAsked)
		for _, damage := range []string{"intact", "the first session's questions.jsonl removed"} {
			if damage != "intact" {
				if err := os.Remove(filepath.Join(dir, timelineQuestionsFile)); err != nil {
					t.Fatal(err)
				}
			}
			if verdict, code := scoreKept(t, dir); code != 1 || !strings.Contains(verdict, "keeps no asked, the format of d11c3210") {
				t.Errorf("%s: exit %d, %q; want UNKNOWN naming d11c3210's format", damage, code, verdict)
			}
		}
	})
}

// TestWordsAfterASearchTimedOutAreUnknown fails if -score of a kept session counts a word whose
// audio comes after the run stopped waiting for a web question's search as known, or as a later
// question's: here 2-web.wav's late answer, which comes in 3-list.wav's answer, must leave list
// with no measured word. The control, the same session with no timeout, gives list its 109.
func TestWordsAfterASearchTimedOutAreUnknown(t *testing.T) {
	runParallel(t)
	if _, verdict, code := lateWebAnswer(t, false); code != 0 || !strings.Contains(verdict, "list 109 measured, 0 unknown") {
		t.Fatalf("control, no timeout: exit %d, %q; want PASS with list's 109 words", code, verdict)
	}
	_, verdict, code := lateWebAnswer(t, true)
	if code == 0 || !strings.HasPrefix(verdict, "UNKNOWN: measured words by kind: list 0") {
		t.Fatalf("2-web.wav's search timed out before its late answer: exit %d, %q; want UNKNOWN, list 0 measured", code, verdict)
	}
}

// TestARunsLongAnalysisIsNotAMissingSession fails if liveRun, which serves every session a run
// opens, takes a run's analysis after its last session, here held up 4 s in Deepgram, for a
// session that never connected. Sol's reproduction on PR #277, round 2: "no connection reached
// the GPT-Live test server", where the control, with no hold-up, read PASS.
func TestARunsLongAnalysisIsNotAMissingSession(t *testing.T) {
	runParallel(t)
	for _, delay := range []time.Duration{0, 4 * time.Second} {
		o := liveOptions(t, writeQuestions(t, []string{"1-list.wav"}, 400))
		deepgram := newFakeListen(t)
		var once sync.Once
		deepgram.edit = func(name string) (string, bool) {
			once.Do(func() { time.Sleep(delay) })
			return name, true
		}
		code, report, _ := liveRun(t, o, deepgram, func(q int) *liveAnswer {
			if q == 1 {
				return plainAnswer(110)
			}
			return nil
		})
		if code != 0 {
			t.Fatalf("Deepgram held up %v: exit %d; want PASS\n%s", delay, code, report)
		}
	}
}

// twoSessions keeps a run of two synthetic sessions (synthAnswers), the first question of session
// web renamed q1-web.wav, and returns its directory: list has 432 measured words and web 29, so
// the run reads UNKNOWN for web.
func twoSessions(t *testing.T, web int) string {
	t.Helper()
	session := func(n int) *synthRun {
		b := synthAnswers()
		if n == web {
			for i := range b.steps {
				if b.steps[i].question == "q1.wav" {
					b.steps[i].question = "q1-web.wav"
				}
			}
		}
		return b
	}
	first := recordSynth(t, session(1))
	run := &timelineRun{dir: first.dir, sessions: []*timelineRecorder{first}}
	if err := run.reopen("3 questions in a row were not answered after 9.0 s of answer audio"); err != nil {
		t.Fatal(err)
	}
	session(2).feed(run.current())
	if err := run.close(); err != nil {
		t.Fatal(err)
	}
	return first.dir
}

// TestASessionsQuestionsMustAllBeKept fails if -score of a kept run passes when a session's
// questions.jsonl is missing or lacks a question the session asked: the kinds of the questions
// lost leave the verdict, and their words count as another's. The control: the whole run reads
// UNKNOWN for web. Sol's reproduction on PR #277, round 1: session-2's questions.jsonl removed,
// the run read PASS, exit 0, list 462 measured.
func TestASessionsQuestionsMustAllBeKept(t *testing.T) {
	runParallel(t)
	dropFirstLine := func(t *testing.T, path string) {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		_, rest, _ := bytes.Cut(data, []byte("\n"))
		if err := os.WriteFile(path, rest, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		web    int
		damage func(t *testing.T, dir string)
	}{
		{"session-2's questions.jsonl missing", 2, func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, "session-2", timelineQuestionsFile)); err != nil {
				t.Fatal(err)
			}
		}},
		{"session-2's questions.jsonl short of its first question", 2, func(t *testing.T, dir string) {
			dropFirstLine(t, filepath.Join(dir, "session-2", timelineQuestionsFile))
		}},
		{"the first session's questions.jsonl short of its first question", 1, func(t *testing.T, dir string) {
			dropFirstLine(t, filepath.Join(dir, timelineQuestionsFile))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := twoSessions(t, tc.web)
			deepgram := newFakeListen(t)
			score := func() (string, int) {
				var stdout, stderr strings.Builder
				code := scoreTimeline(t.Context(), &timelineOptions{score: dir}, deepgram.client(), &stdout, &stderr)
				return lastLine(stdout.String()), code
			}
			if verdict, code := score(); code != 1 || !strings.HasPrefix(verdict, "UNKNOWN: measured words by kind: web 29") {
				t.Fatalf("control: exit %d, %q; want UNKNOWN for web's 29 words", code, verdict)
			}
			tc.damage(t, dir)
			if verdict, code := score(); code != 1 || !strings.HasPrefix(verdict, "UNKNOWN: ") || !strings.Contains(verdict, timelineQuestionsFile) {
				t.Fatalf("exit %d, %q; want UNKNOWN naming %s", code, verdict, timelineQuestionsFile)
			}
		})
	}
}

// keptNames is the names questions.jsonl in dir holds, in order.
func keptNames(t *testing.T, dir string) []string {
	t.Helper()
	var names []string
	for _, q := range questionsKept(t, dir) {
		names = append(names, q.Name)
	}
	return names
}

// TestAStalledSessionIsReopened fails if, over GPT-Live's test server, a session that answered a
// question and then answered none of three in a row (or, in TestASessionGPTLiveClosesIsReopened,
// that GPT-Live itself closed) ends the run, instead of the run going on in a new session, kept
// in session-2, from the first question the old one left unanswered; if the verdict is not taken
// over both sessions' words, each scored on its own session's stream (list: 54 in session 1 and
// 58 in session 2, short of 100 in each alone); if run-end.json does not keep why the first
// session ended; or if -score of the kept directory does not read both. The control
// (TestANewSessionThatAnswersNothingEndsTheRun): a new session that answers nothing ends the run
// UNKNOWN with no third session. The D23 run of 2026-12-15 stopped UNKNOWN when GPT-Live stopped
// answering 3,305 s into its one session, short of 3,600 s of stream.
func TestAStalledSessionIsReopened(t *testing.T) {
	runParallel(t)
	checkReopen(t, &reopenCase{
		newAnswers: true, first: []string{"1-list.wav", "2-list.wav", "3-list.wav", "4-list.wav"}, reopened: []string{"2-list.wav", "3-list.wav", "4-list.wav"},
		ended: "3 questions in a row were not answered after ", verdict: "PASS: every measured word lies inside its window; list 112 measured, 0 unknown",
	})
}

// TestASessionGPTLiveClosesIsReopened: see TestAStalledSessionIsReopened.
func TestASessionGPTLiveClosesIsReopened(t *testing.T) {
	runParallel(t)
	checkReopen(t, &reopenCase{
		closes: true, newAnswers: true, first: []string{"1-list.wav", "2-list.wav"}, reopened: []string{"2-list.wav", "3-list.wav", "4-list.wav"},
		ended: "the session ended after ", verdict: "PASS: every measured word lies inside its window; list 112 measured, 0 unknown",
	})
}

// TestALostConnectionIsReopenedAndSaysHow fails if a GPT-Live connection lost with no
// session.closed, as the D23c run of 2026-12-16 lost two, is not followed by a new session, or if
// run-end.json and the report do not say how it ended: that run's said "the session ended", and
// its stderr only "gptlive: Live connection ended". The test server drops the connection while
// the run streams audio to it, and how the network reports that varies from run to run: the
// reader can find a close 1006 or a reset, the writer a reset or a broken pipe (on two busy CPUs,
// 10 runs in 100 found other than the close 1006 this test once required). Each is a lost
// connection, and must be named as one, with its cause, whatever its words.
func TestALostConnectionIsReopenedAndSaysHow(t *testing.T) {
	runParallel(t)
	checkReopen(t, &reopenCase{
		drops: true, newAnswers: true, first: []string{"1-list.wav", "2-list.wav"}, reopened: []string{"2-list.wav", "3-list.wav", "4-list.wav"},
		ended: "the session ended (gptlive: Live connection ended: ", cause: true,
		verdict: "PASS: every measured word lies inside its window; list 112 measured, 0 unknown",
	})
}

// TestANewSessionThatAnswersNothingEndsTheRun: see TestAStalledSessionIsReopened (the control).
func TestANewSessionThatAnswersNothingEndsTheRun(t *testing.T) {
	runParallel(t)
	checkReopen(t, &reopenCase{
		first: []string{"1-list.wav", "2-list.wav", "3-list.wav", "4-list.wav"}, reopened: []string{"2-list.wav", "3-list.wav", "4-list.wav"},
		ended: "3 questions in a row were not answered after ", stop: "3 questions in a row were not answered after ",
		verdict: "UNKNOWN: 3 questions in a row were not answered after ",
	})
}

// reopenCase is one run of checkReopen: whether GPT-Live closes the first session itself once
// the second question has played (closes), or its connection is lost then (drops), else it
// answers none after the first; whether the new session answers, the questions each session must
// ask, why the first must have ended and the run stopped, and its verdict. With cause, the
// reason why the first ended must go on past ended with a cause, before its closing parenthesis.
type reopenCase struct {
	closes, drops, newAnswers, cause bool
	first, reopened                  []string
	ended, stop, verdict             string
}

// verdictIs says whether last is the verdict want names: a PASS by what follows its colon, with
// or without a sample's note before it; else by its start.
func verdictIs(last, want string) bool {
	if pass, ok := strings.CutPrefix(want, "PASS: "); ok {
		return strings.HasPrefix(last, "PASS") && strings.HasSuffix(last, "): "+pass) || last == want
	}
	return strings.HasPrefix(last, want)
}

// checkReopen runs four list questions over GPT-Live's test server as tc says, and checks the
// run's verdict live and under -score, each session's questions.jsonl and run-end.json, and that
// both reports say why the first session ended, as run-end.json keeps it.
func checkReopen(t *testing.T, tc *reopenCase) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "run")
	o := liveOptions(t, writeQuestions(t, []string{"1-list.wav", "2-list.wav", "3-list.wav", "4-list.wav"}, 400))
	// Two seconds of the wall clock: three unanswered questions end the session in a few
	// seconds, and an answer that comes, or GPT-Live's close, is seen well within it on a loaded
	// machine (at one second, a held-up fake's answer to 3-list.wav came after it in 4 of 30 runs
	// on two busy CPUs).
	o.out, o.keep, o.answerTimeout, o.playRate = out, true, 2*time.Second, timelineQuestionRate*liveSpeed
	server, deepgram := gptlivetest.NewServer(t), newFakeListen(t)
	var stdout, stderr strings.Builder
	done := make(chan int, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		done <- runTimeline(t.Context(), o, fakeLiveBackends(server, deepgram, liveSpeed), &stdout, &stderr)
	}()
	deadlineAt := time.Now().Add(90 * time.Second)
	// Each session is waited for within the run's 90 s, as liveRun does: the instrument opens
	// the second only after closing the first, which a held-up machine can make slow.
	session := func(answerFor func(int) *liveAnswer) (*gptlivetest.Conn, chan int, chan struct{}) {
		conn := server.ConnectionBefore(t, finished, time.Until(deadlineAt))
		if conn == nil {
			t.Fatal("the run ended before its session opened")
		}
		conn.Start(t)
		conn.Expect(t, gptlivetest.SessionUnmute)
		conn.StreamEvery(t, gptlivetest.StreamDelta/liveSpeed)
		heard, closed := make(chan int, 64), make(chan struct{})
		go speakAnswers(t, conn, answerFor, heard, closed)
		return conn, heard, closed
	}
	conn, heard, closed := session(func(q int) *liveAnswer {
		if q == 1 {
			return plainAnswer(55)
		}
		return nil
	})
	switch {
	case tc.closes || tc.drops:
		for q := range heard {
			if q == 2 {
				if tc.drops {
					conn.Drop()
				} else {
					conn.Send(map[string]any{"type": "session.closed", "reason": "expired"})
				}
				break
			}
		}
	default:
		<-closed
	}
	second := map[int]*liveAnswer{1: plainAnswer(55), 2: plainAnswer(3), 3: plainAnswer(3)}
	session(func(q int) *liveAnswer {
		if !tc.newAnswers {
			return nil
		}
		return second[q]
	})
	var code int
	select {
	case code = <-done:
	case <-time.After(90 * time.Second):
		t.Fatal("the run did not end")
	}
	server.RequireNoConnection(t, 200*time.Millisecond)
	report := stdout.String() + stderr.String()
	if last := lastLine(stdout.String()); !verdictIs(last, tc.verdict) || code != map[bool]int{true: 0, false: 1}[strings.HasPrefix(tc.verdict, "PASS")] {
		t.Fatalf("exit %d, verdict %q; want %q\n%s", code, last, tc.verdict, report)
	}
	// GPT-Live closes the first session once it has heard 2-list.wav; on a loaded machine the run
	// can see that close only after 2-list.wav's wait for an answer is over and 3-list.wav began,
	// which the close then cuts short (1 run in 10 on two busy CPUs). Either way the new session
	// must ask again from 2-list.wav, the first left unanswered.
	got := keptNames(t, out)
	cut := append(slices.Clone(tc.first), "3-list.wav")
	asked := slices.Equal(got, tc.first) || ((tc.closes || tc.drops) && slices.Equal(got, cut))
	if !asked {
		t.Errorf("the first session asked %v, want %v", got, tc.first)
	}
	if got := keptNames(t, filepath.Join(out, "session-2")); !slices.Equal(got, tc.reopened) {
		t.Errorf("session-2 asked %v, want %v", got, tc.reopened)
	}
	data, err := os.ReadFile(filepath.Join(out, timelineEndFile))
	if err != nil {
		t.Fatal(err)
	}
	var end timelineEndLine
	if err := json.Unmarshal(data, &end); err != nil || end.Stopped == nil || !end.Final || len(end.Reopened) != 1 || !strings.HasPrefix(end.Reopened[0], tc.ended) ||
		!strings.HasPrefix(*end.Stopped, tc.stop) || tc.stop == "" && *end.Stopped != "" {
		t.Fatalf("%s holds %s; want final, reopened once for %q, stopped %q", timelineEndFile, data, tc.ended, tc.stop)
	}
	if cause := strings.TrimSpace(parenthesised(strings.TrimPrefix(end.Reopened[0], tc.ended))); tc.cause && cause == "" {
		t.Errorf("%s says the first session ended %q, with no cause after %q", timelineEndFile, end.Reopened[0], tc.ended)
	}
	// analyseRun's line for the session that ended short, live and under -score.
	said := ": " + end.Reopened[0] + "; the run went on in session 2 "
	if !strings.Contains(stdout.String(), said) {
		t.Errorf("the live report does not say why the first session ended (%q)\n%s", end.Reopened[0], report)
	}
	var scored strings.Builder
	scoreTimeline(t.Context(), &timelineOptions{score: out}, deepgram.client(), &scored, &stderr)
	if last := lastLine(scored.String()); !verdictIs(last, tc.verdict) {
		t.Errorf("-score of the kept run: %q, want %q\n%s", last, tc.verdict, scored.String())
	}
	if !strings.Contains(scored.String(), said) {
		t.Errorf("-score of the kept run does not say why the first session ended (%q)\n%s", end.Reopened[0], scored.String())
	}
}

// parenthesised is s up to the parenthesis that closes one opened before it, nested ones kept:
// "close 1006 (abnormal closure)" of "close 1006 (abnormal closure)) after 5.4 s". It is ""
// when none closes it.
func parenthesised(s string) string {
	depth := 1
	for i, r := range s {
		switch r {
		case '(':
			depth++
		case ')':
			if depth--; depth == 0 {
				return s[:i]
			}
		}
	}
	return ""
}

// TestTheRunKeepsGPTLivesOtherEvents fails if a live run over GPT-Live's test server does not
// keep every server event the session drops or reads beyond its deltas in events.jsonl, or if its
// report, and that of -score of the kept directory, does not give what they say: the context
// window's usage, an info notice, the searches and the session's close. The D23 run of
// 2026-12-15 went silent 3,305 s into its stream with no error and no close, and kept none of
// them, so nothing showed why.
func TestTheRunKeepsGPTLivesOtherEvents(t *testing.T) {
	runParallel(t)
	out := filepath.Join(t.TempDir(), "run")
	o := liveOptions(t, writeQuestions(t, []string{"1-web.wav"}, 400))
	o.out, o.keep = out, true
	answer := &liveAnswer{words: 8, late: -1, reset: -1, ack: 3, search: 3000, events: []map[string]any{
		{"type": "session.usage.updated", "usage": map[string]any{"seconds": 12}, "context_window": map[string]any{"usage_ratio": 0.42}},
		{"type": "info", "code": "notice", "message": "a notice"},
	}}
	deepgram := newFakeListen(t)
	_, report, _ := liveRun(t, o, deepgram, func(q int) *liveAnswer {
		if q == 1 {
			return answer
		}
		return nil
	})
	data, err := os.ReadFile(filepath.Join(out, timelineEventsFile))
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var e struct {
			N     *int64 `json:"n"`
			Event struct {
				Type string `json:"type"`
			} `json:"event"`
		}
		if err := json.Unmarshal(line, &e); err != nil || e.N == nil {
			t.Fatalf("%s line %q: %v, or no n", timelineEventsFile, line, err)
		}
		types = append(types, e.Event.Type)
	}
	for _, want := range []string{"session.started", "session.usage.updated", "info", "session.delegation.created", "response.event", "session.closed"} {
		if !slices.Contains(types, want) {
			t.Errorf("%s holds %v, no %s", timelineEventsFile, types, want)
		}
	}
	wants := []string{
		"\nGPT-Live context window: usage_ratio last 0.42 at ",
		"\nGPT-Live searches: 1 created, 1 ended (0 failed or incomplete), 0 never ended\n",
		"\nGPT-Live info \"notice\" (a notice) at ",
		"\nGPT-Live session.closed: reason none given at ",
	}
	for _, want := range wants {
		if !strings.Contains(report, want) {
			t.Errorf("the live report lacks %q:\n%s", want, report)
		}
	}
	var stdout, stderr strings.Builder
	scoreTimeline(t.Context(), &timelineOptions{score: out}, deepgram.client(), &stdout, &stderr)
	for _, want := range wants {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("-score's report lacks %q:\n%s", want, stdout.String())
		}
	}
}

// TestEveryKeptSessionMustBeNamed fails if -score of a kept run passes, or reads at all, a
// session directory that run-end.json does not name: session-2 with no reopen recorded (the
// control), or session-3 after a gap, here with a clock fault. Sol's reproduction on this change:
// the loader stopped at the missing session-2, never read session-3, and the run read PASS, exit
// 0.
func TestEveryKeptSessionMustBeNamed(t *testing.T) {
	runParallel(t)
	for _, n := range []int{2, 3} {
		r := recordSynth(t, synthAnswers())
		dir := timelineSessionDir(r.dir, n)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		later, err := newTimelineRecorder(dir)
		if err != nil {
			t.Fatal(err)
		}
		synthAnswers().feed(later)
		later.later, later.clockFault = true, "injected"
		if err := later.close(); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr strings.Builder
		code := scoreTimeline(t.Context(), &timelineOptions{score: r.dir}, newFakeListen(t).client(), &stdout, &stderr)
		if last := lastLine(stdout.String()); code != 1 || !strings.HasPrefix(last, "UNKNOWN: ") || !strings.Contains(last, "session-") {
			t.Errorf("an unnamed session-%d: exit %d, verdict %q; want 1 and UNKNOWN naming the session directories", n, code, last)
		}
	}
}

// TestAStoppedStreamEndsTheSession fails if an answer the run waits on, with a search running or
// with its loud audio not yet quiet, waits on once GPT-Live's primary stream stops: those waits
// count the stream's samples, which a stopped stream never brings. A stream that brings nothing
// for answerTimeout ends the session short, which the run goes on from. Sol's reproduction on
// this change: a delegation created and no audio after it blocked the run with both timeouts at
// 1 ms.
func TestAStoppedStreamEndsTheSession(t *testing.T) {
	for _, tc := range []struct {
		name         string
		search, loud bool
	}{{"a search running", true, false}, {"loud audio not yet quiet", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := newTimelineRecorder(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = r.close() }()
			i, start := r.questionStarted("1-web.wav", kindWeb)
			if tc.search {
				r.trace(gptlive.TraceEvent{Kind: gptlive.TraceServer, Event: []byte(`{"type":"session.delegation.created","delegation":{"id":"d"}}`)})
			}
			if tc.loud {
				r.trace(gptlive.TraceEvent{Kind: gptlive.TraceAudio, Audio: int16Bytes(slices.Repeat([]int16{2000}, synthDelta))})
			}
			p := &timelinePlay{o: &timelineOptions{answerTimeout: 50 * time.Millisecond, searchWait: time.Hour}, rec: r, stop: make(chan struct{})}
			done := make(chan struct{})
			var heard, ok bool
			go func() {
				defer close(done)
				heard, ok = p.answer(i, start, start, samplesOf(5*time.Second), nil, true)
			}()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				p.end("")
				<-done
				t.Fatal("the answer still waited 5 s after the stream stopped, answerTimeout 50 ms")
			}
			if ok || heard != tc.loud || !strings.HasPrefix(p.shortReason(), "GPT-Live's primary stream stopped") {
				t.Fatalf("heard %v, ok %v, session ended short for %q; want heard %v, not ok, the stream stopped", heard, ok, p.shortReason(), tc.loud)
			}
		})
	}
}

// TestAStopAsksAgainFromTheFirstUnansweredQuestion fails if a session that ends while a question
// plays, after one left unanswered, has the next session start at the question it cut short,
// so the unanswered one is never asked again. Sol's reproduction on this change: next 2, q3.wav.
func TestAStopAsksAgainFromTheFirstUnansweredQuestion(t *testing.T) {
	r, err := newTimelineRecorder(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.close() }()
	p := &timelinePlay{o: &timelineOptions{once: true, quietAfter: 5 * time.Second, answerTimeout: time.Millisecond}, rec: r,
		clips: make(chan []int16), clipDone: make(chan struct{}), stop: make(chan struct{}), heard: true}
	fed := make(chan struct{})
	go func() { // q2.wav plays and gets no answer; GPT-Live closes the session while q3.wav plays
		defer close(fed)
		<-p.clips
		p.clipDone <- struct{}{}
		<-p.clips
		p.end("the session ended")
	}()
	questions := []timelineQuestionClip{{name: "q1.wav", kind: kindList}, {name: "q2.wav", kind: kindList}, {name: "q3.wav", kind: kindList}}
	next := p.ask(questions, nil, 1)
	<-fed
	if next != 1 {
		t.Fatalf("the next session starts at %s, want q2.wav, the first left unanswered", questions[next].name)
	}
}

// TestAnAnswerCutShortCountsAsHeard fails if a session whose first answer was loud, and which
// ended before that answer had its quiet, counts as one that answered nothing, so the run ends
// instead of going on in a new session; or if that session does not ask the cut question again.
func TestAnAnswerCutShortCountsAsHeard(t *testing.T) {
	r, err := newTimelineRecorder(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := &timelinePlay{o: &timelineOptions{once: true, quietAfter: 5 * time.Second, answerTimeout: 10 * time.Second}, rec: r,
		clips: make(chan []int16), clipDone: make(chan struct{}), stop: make(chan struct{})}
	fed := make(chan struct{})
	go func() { // the clip plays, then 100 ms of a loud answer, then GPT-Live closes the session
		defer close(fed)
		<-p.clips
		p.clipDone <- struct{}{}
		time.Sleep(50 * time.Millisecond)
		r.trace(gptlive.TraceEvent{Kind: gptlive.TraceAudio, N: r.count(), Audio: int16Bytes(slices.Repeat([]int16{2000}, synthDelta))})
		p.end("the session ended")
	}()
	p.next = p.ask([]timelineQuestionClip{{name: "q1.wav", kind: kindList}}, nil, 0)
	<-fed
	run := &timelineRun{dir: r.dir, sessions: []*timelineRecorder{r}}
	reopen, err := run.settle(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	if err := run.close(); err != nil {
		t.Fatal(err)
	}
	if !reopen || p.next != 0 {
		t.Fatalf("a session whose first answer was loud and cut short: reopen %v, next %d; want a new session asking q1.wav again", reopen, p.next)
	}
}

// TestASessionThatEndsAfterItsLastQuestionIsNoShortEnd fails if GPT-Live closing a session after
// -once asked its last question, before the run closed it, opens a new session with nothing to
// ask, or ends the run short; or if -score does not read a later session that asked nothing, as
// a run stopped while it opened keeps one. Sol's reproduction on this change: the live analysis
// read PASS and -score UNKNOWN (questions.jsonl line 1: unexpected end of JSON input).
func TestASessionThatEndsAfterItsLastQuestionIsNoShortEnd(t *testing.T) {
	runParallel(t)
	r, err := newTimelineRecorder(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := &timelinePlay{o: &timelineOptions{once: true}, rec: r, heard: true, stop: make(chan struct{})}
	p.next = p.ask([]timelineQuestionClip{{name: "last.wav", kind: kindList}}, nil, 1)
	p.end("the session ended")
	run := &timelineRun{dir: r.dir, sessions: []*timelineRecorder{r}}
	if reopen, err := run.settle(t.Context(), p); reopen || err != nil || r.stopped != "" {
		t.Fatalf("a close after the last question: reopen %v, %v, stopped %q; want the run to end as it would have", reopen, err, r.stopped)
	}
	_ = r.close()

	first := recordSynth(t, synthAnswers())
	asked := &timelineRun{dir: first.dir, sessions: []*timelineRecorder{first}}
	if err := asked.reopen("the session ended after 9.0 s of answer audio"); err != nil {
		t.Fatal(err)
	}
	if err := asked.close(); err != nil {
		t.Fatal(err)
	}
	deepgram := newFakeListen(t)
	live := analyseRun(t.Context(), asked.traces(), deepgram.client(), &timelineOptions{})
	var stdout, stderr strings.Builder
	scoreTimeline(t.Context(), &timelineOptions{score: first.dir}, deepgram.client(), &stdout, &stderr)
	if last := lastLine(stdout.String()); last != live.verdict {
		t.Fatalf("a later session that asked nothing: live %q, -score %q; want the same", live.verdict, last)
	}
}

// TestTheWakeWordsAcknowledgementIsNotTheAnswer fails if, over GPT-Live's test server, GPT-Live's
// short reply to a question's wake word ("Yep.", which it speaks while the question still plays)
// counts as the question's answer: if the back question after a list question plays before the
// list answer was spoken, or is recorded as barge for its own reply; or if a barge question's
// interrupt.wav plays 4,000 ms after that reply and not after the answer's first loud frame. In
// the D23 run of 2026-12-15 such a reply opened nearly every answer, the back questions played
// before the answers before them, and most were recorded as barge.
func TestTheWakeWordsAcknowledgementIsNotTheAnswer(t *testing.T) {
	runParallel(t)
	// 6,000 ms clips: the fake's reply to the wake word, queued as it hears the clip begin, plays
	// well inside the clip however slow the test's scheduler is, as GPT-Live's does (about 1.7 s
	// into a 4 to 6 s question in the D23 run).
	const clip = 6000
	dir := writeQuestions(t, []string{"1-list.wav", "2-back.wav", "3-barge.wav"}, clip)
	writeTone(t, filepath.Join(dir, timelineInterruptName), 400)
	out := filepath.Join(t.TempDir(), "run")
	o := liveOptions(t, dir)
	o.out, o.keep = out, true
	answers := map[int]*liveAnswer{
		1: {words: 5, late: -1, reset: -1, wake: true, delay: 3000},
		2: {words: 3, late: -1, reset: -1, wake: true, delay: 1000},
		3: {words: 60, late: -1, reset: -1, wake: true, delay: 2000},
	}
	_, report, _ := liveRun(t, o, newFakeListen(t), func(q int) *liveAnswer { return answers[q] })
	kept := questionsKept(t, out)
	var kinds []string
	for _, q := range kept {
		kinds = append(kinds, q.Kind)
	}
	if !slices.Equal(kinds, []string{kindList, kindBack, kindBarge}) {
		t.Fatalf("questions.jsonl records kinds %v, want list, back, barge: a reply to the back question's wake word is not the list answer going on\n%s", kinds, report)
	}
	loud := keptLoud(t, out)
	ms := func(samples int64) float64 { return float64(samples) / timelinePerMS }
	if n := loudIn(loud, kept[0].N, kept[1].N); n != 6 {
		t.Errorf("1-list.wav's answer holds %d loud frames before 2-back.wav, want 6: the reply to its wake word and its 5-word answer", n)
	}
	if gap := kept[1].N - lastLoudEnd(loud, kept[1].N); gap < 2000*timelinePerMS || gap > (2000+paceSlack)*timelinePerMS {
		t.Errorf("2-back.wav started %.0f ms after the answer before it, want 2000 to %d", ms(gap), 2000+paceSlack)
	}
	if kept[2].Interrupt == nil {
		t.Fatal("questions.jsonl records no interrupt for 3-barge.wav")
	}
	// The fake names each word by its tone's amplitude (3000 + 10*id), the reply to the wake
	// word's id one below the answer's first word's: the frames are found by what they say, not
	// by where a starved test clock would put them (Sol's review of PR #277).
	first := func(at int64) int64 { return loud[sort.Search(len(loud), func(i int) bool { return loud[i] >= at })] }
	reply := first(kept[2].N)
	answerStart := first(reply + timelineFrame)
	if keptAmp(t, out, answerStart) != keptAmp(t, out, reply)+10 {
		t.Fatalf("3-barge.wav's first loud frames at %.0f and %.0f ms say words of amplitude %d and %d, want the reply to the wake word and then the answer's first word",
			ms(reply-kept[2].N), ms(answerStart-kept[2].N), keptAmp(t, out, reply), keptAmp(t, out, answerStart))
	}
	if reply >= kept[2].N+clip*timelinePerMS {
		t.Errorf("the reply to 3-barge.wav's wake word came %.0f ms after the question began, past its %d ms clip: the fake was held up", ms(reply-kept[2].N), clip)
	}
	if gap := *kept[2].Interrupt - answerStart; gap < 4000*timelinePerMS || gap > (4000+paceSlack)*timelinePerMS {
		t.Errorf("interrupt.wav started %.0f ms after the barge answer's first loud frame (the reply to the wake word %.0f ms before it), want 4000 to %d", ms(gap), ms(answerStart-reply), 4000+paceSlack)
	}
}

// paceSlack is how late, in ms of stream, a live test's step may come past its rule: the run
// places each step where the stream was when it played it, and at liveSpeed 10 ms of the wall
// clock is 100 ms of stream. With 100, main 7bd85fc2 failed 4 of 30 runs under load (a back
// question 2,180 ms after the answer before it); with 500, this branch failed 1 run in 30 on two
// CPUs that two busy loops shared (a list question 5,980 ms after the answer before it). The
// faults the bounds guard are 3,000 ms away: a back question that waits 5,000 ms, not 2,000.
const paceSlack = 1000
