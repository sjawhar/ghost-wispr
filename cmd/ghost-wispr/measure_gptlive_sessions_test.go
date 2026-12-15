package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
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
// never ends waits other than searchWait after its audio, or is not marked search_timeout in
// questions.jsonl. The D23 run of 2026-12-15 (release 7bd85fc2) asked each next question 5.0 s
// after the acknowledgement, 13 web answers came in later questions' answers and 12 never, and
// web had 30 measured words.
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
	if len(kept) != 6 {
		t.Fatalf("questions.jsonl holds %+v, want six questions\n%s", kept, report)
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
	// The bound counts from where the stream was when the clip had played, which the feeder
	// times on the wall clock and the test stream by its ticks: they drift up to some 100 ms.
	clipEnd := kept[4].N + 400*timelinePerMS
	if wait := kept[5].N - clipEnd; wait < 19500*timelinePerMS || wait > 21000*timelinePerMS {
		t.Errorf("6-list.wav started %.0f ms after 5-web.wav's audio, whose search never ended; want searchWait, 19500 to 21000", ms(wait))
	}
	for k, q := range kept {
		if q.SearchTimeout != (k == 4) {
			t.Errorf("%s: search_timeout %v, want %v", q.Name, q.SearchTimeout, k == 4)
		}
	}
	if want := "\nweb: 3 asked; GPT-Live began a search in 2 of their answers; the run stopped waiting for the search's answer of 1: 5-web.wav\n"; !strings.Contains(report, want) {
		t.Errorf("the report lacks %q:\n%s", want, report)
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
// the second question has played (else it answers none after the first), whether the new
// session answers, the questions each session must ask, why the first must have ended and the
// run stopped, and its verdict.
type reopenCase struct {
	closes, newAnswers   bool
	first, reopened      []string
	ended, stop, verdict string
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
// run's verdict live and under -score, each session's questions.jsonl and run-end.json.
func checkReopen(t *testing.T, tc *reopenCase) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "run")
	o := liveOptions(t, writeQuestions(t, []string{"1-list.wav", "2-list.wav", "3-list.wav", "4-list.wav"}, 400))
	// A second of the wall clock: three unanswered questions end the session in a few seconds,
	// and an answer that comes, or GPT-Live's close, is seen well within it on a loaded machine.
	o.out, o.keep, o.answerTimeout, o.playRate = out, true, time.Second, timelineQuestionRate*liveSpeed
	server, deepgram := gptlivetest.NewServer(t), newFakeListen(t)
	var stdout, stderr strings.Builder
	done := make(chan int, 1)
	go func() {
		done <- runTimeline(t.Context(), o, fakeLiveBackends(server, deepgram, liveSpeed), &stdout, &stderr)
	}()
	session := func(answerFor func(int) *liveAnswer) (*gptlivetest.Conn, chan int, chan struct{}) {
		conn := server.Connection(t)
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
	if tc.closes {
		for q := range heard {
			if q == 2 {
				conn.Send(map[string]any{"type": "session.closed", "reason": "expired"})
				break
			}
		}
	} else {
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
	// can see that close only after 2-list.wav's second of waiting is over and 3-list.wav began,
	// which the close then cuts short (1 run in 10 on two busy CPUs). Either way the new session
	// must ask again from 2-list.wav, the first left unanswered.
	got := keptNames(t, out)
	cut := append(slices.Clone(tc.first), "3-list.wav")
	asked := slices.Equal(got, tc.first) || (tc.closes && slices.Equal(got, cut))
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
		t.Errorf("%s holds %s; want final, reopened once for %q, stopped %q", timelineEndFile, data, tc.ended, tc.stop)
	}
	var scored strings.Builder
	scoreTimeline(t.Context(), &timelineOptions{score: out}, deepgram.client(), &scored, &stderr)
	if last := lastLine(scored.String()); !verdictIs(last, tc.verdict) {
		t.Errorf("-score of the kept run: %q, want %q\n%s", last, tc.verdict, scored.String())
	}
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
	// The answer begins 2,000 ms after the clip; its reply came while the clip played.
	answerStart := loud[sort.Search(len(loud), func(i int) bool { return loud[i] >= kept[2].N+(clip+1000)*timelinePerMS })]
	if gap := *kept[2].Interrupt - answerStart; gap < 4000*timelinePerMS || gap > (4000+paceSlack)*timelinePerMS {
		t.Errorf("interrupt.wav started %.0f ms after the barge answer's first loud frame, want 4000 to %d", ms(gap), 4000+paceSlack)
	}
}

// paceSlack is how late, in ms of stream, a live test's step may come past its rule: the run
// places each step where the stream was when it played it, and at liveSpeed 10 ms of the wall
// clock is 100 ms of stream. With 100, main 7bd85fc2 failed 4 of 30 runs under load (a back
// question 2,180 ms after the answer before it); with 500, this branch failed 1 run in 30 on two
// CPUs that two busy loops shared (a list question 5,980 ms after the answer before it). The
// faults the bounds guard are 3,000 ms away: a back question that waits 5,000 ms, not 2,000.
const paceSlack = 1000
