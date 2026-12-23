package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// crossingAnswers is two list answers: the first's five words, its last text 2.7 s into the
// stream; then the second's question, quietMS of quiet, 200 ms of loud audio with no text of its
// own (a word Deepgram hears and the transcript never names), and its five words.
func crossingAnswers(quietMS int) *synthRun {
	b := newSynthRun()
	b.quiet(1000)
	b.question("1-list.wav")
	b.offset = 700
	b.quiet(500)
	for w := range 5 {
		b.word(0, map[bool]int{true: 0, false: 100}[w == 4])
	}
	b.question("2-list.wav")
	b.quiet(quietMS)
	for i := range 4800 {
		b.pending = append(b.pending, int16(3990)*int16(1-2*(i%2)))
	}
	b.lastLoud, b.endAt = b.total(), b.total()+2*gptlive.SampleRate
	b.quiet(100)
	for w := range 5 {
		b.word(0, map[bool]int{true: 0, false: 100}[w == 4])
	}
	b.quiet(5000)
	return b
}

var (
	pacingFired  = regexp.MustCompile(`\npacing list: [^\n]*; (\d+) answers with a loud frame more than 1860 ms after the latest text`)
	pacingAnswer = regexp.MustCompile(`\npacing 2-list\.wav \(list\): [^\n]*largest gap from the latest text to a loud frame's end (\d+) ms`)
	tallyGap     = regexp.MustCompile(`\nG-b list: largest gap from the latest text to a loud frame's end (\d+) ms`)
)

// TestPacingReadsG-bAcrossAnAnswersStart fails if an answer's pacing does not read G-b as the
// product does, over the session's continuous stream: the latest text before a loud frame is the
// latest of the session, the answer before's included. Sol's reproduction on PR #297, round 1:
// text at 1.00 s, the next question at 3.00 s, its loud frames ending at 4.02 and 5.02 s and its
// first text at 5.00 s; G-b saw 3,020 ms and fired, and 10fc728a's pacing, which read only the
// answer's own text, said 20 ms and 0 answers past the guard. Here the second answer's loud audio
// before its own text comes 2.4 s after the first answer's last text: G-b fires, the answer's
// pacing gives the session's largest gap (the tally's) and counts it. The control, that audio
// 1.4 s after it, fires on neither.
func TestPacingReadsGbAcrossAnAnswersStart(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name    string
		quietMS int
		fired   string
	}{
		{"loud audio 2.4 s after the answer before's last text", 2000, "1"},
		{"control: 1.4 s after it", 1000, "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := recordSynth(t, crossingAnswers(tc.quietMS))
			var stdout, stderr strings.Builder
			scoreTimeline(t.Context(), &timelineOptions{score: r.dir}, newFakeListen(t).client(), &stdout, &stderr)
			report := stdout.String()
			fired, answer, tally := pacingFired.FindStringSubmatch(report), pacingAnswer.FindStringSubmatch(report), tallyGap.FindStringSubmatch(report)
			if fired == nil || answer == nil || tally == nil {
				t.Fatalf("the report lacks the kind's pacing, the second answer's gap or the tally's:\n%s", report)
			}
			if fired[1] != tc.fired {
				t.Errorf("the kind's pacing counts %s answers past G-b's guard, want %s:\n%s", fired[1], tc.fired, report)
			}
			if answer[1] != tally[1] {
				t.Errorf("the second answer's largest gap is %s ms, and G-b's over the session %s ms: the answer's must be the session's", answer[1], tally[1])
			}
			if gap, _ := strconv.Atoi(tally[1]); (gap > 1860) != (tc.fired == "1") {
				t.Errorf("control: G-b's largest gap is %d ms, want it past 1,860 ms only when it fires", gap)
			}
		})
	}
}

// productRig is a -product run that opens no session: its Deepgram serves listen with each
// request first given to before (which may answer it, true), and its GPT-Live factory counts the
// sessions it was asked for and opens none.
type productRig struct {
	listen   *fakeListen
	sessions atomic.Int32
	asked    atomic.Int32
}

func (r *productRig) run(t *testing.T, questions []string, interrupt bool, status string, statusClient *http.Client, every time.Duration, before func(w http.ResponseWriter, body []byte) bool) (code int, out string) {
	t.Helper()
	dir := writeQuestions(t, questions, 400)
	if interrupt {
		writeTone(t, filepath.Join(dir, timelineInterruptName), 400)
	}
	r.listen = newFakeListen(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.asked.Add(1)
		body, _ := io.ReadAll(req.Body)
		if before != nil && before(w, body) {
			return
		}
		req.Body = io.NopCloser(strings.NewReader(string(body)))
		r.listen.serve(w, req)
	}))
	t.Cleanup(srv.Close)
	o := liveOptions(t, dir)
	o.statusURL, o.statusClient, o.statusEvery = status, statusClient, every
	o.product = &timelineProduct{functions: func() []tools.Function { return nil }}
	b := timelineBackends{
		voice: func(func(gptlive.TraceEvent)) (voice.Voice, error) {
			r.sessions.Add(1)
			return nil, errors.New("the test opens no GPT-Live session")
		},
		deepgram: &timelineDeepgram{url: srv.URL + "/v1/listen?" + timelineDeepgramQuery, client: srv.Client()},
		output: func() *audio.Output {
			return audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
				return &pacedSilence{rate: gptlive.SampleRate}, gptlive.SampleRate, nil
			}})
		},
	}
	var stdout, stderr strings.Builder
	code = runTimeline(t.Context(), o, b, &stdout, &stderr)
	return code, stdout.String() + stderr.String()
}

// TestAnAbsentInterruptIsNotTranscribed fails if -product sends Deepgram a clip that will not
// play: interrupt.wav, which a run with no barge question need not have. Sol's reproduction on PR
// #297, round 1: one 1-list.wav, no interrupt.wav, and a transcriber that refuses a WAV of no
// samples; 10fc728a sent interrupt.wav's 44-byte header and stopped with "interrupt.wav: deepgram:
// HTTP 400" before any session. The control: a barge question, which plays interrupt.wav, has it
// transcribed.
func TestAnAbsentInterruptIsNotTranscribed(t *testing.T) {
	runParallel(t)
	var empty atomic.Int32
	refuseEmpty := func(w http.ResponseWriter, body []byte) bool {
		if len(body) > 44 {
			return false
		}
		empty.Add(1)
		http.Error(w, `{"err_code":"INVALID_AUDIO"}`, http.StatusBadRequest)
		return true
	}
	t.Run("no barge question, no interrupt.wav", func(t *testing.T) {
		var r productRig
		url, client := statusServer(t, new(atomic.Bool))
		_, out := r.run(t, []string{"1-list.wav"}, false, url, client, 100*time.Millisecond, refuseEmpty)
		if empty.Load() != 0 || r.asked.Load() != 1 || r.sessions.Load() != 1 {
			t.Fatalf("%d empty clips sent, %d asked, %d sessions asked for; want none, the question's alone, and a session:\n%s", empty.Load(), r.asked.Load(), r.sessions.Load(), out)
		}
	})
	t.Run("control: a barge question plays interrupt.wav", func(t *testing.T) {
		var r productRig
		url, client := statusServer(t, new(atomic.Bool))
		_, out := r.run(t, []string{"1-barge.wav"}, true, url, client, 100*time.Millisecond, refuseEmpty)
		if r.asked.Load() != 2 || r.sessions.Load() != 1 {
			t.Fatalf("%d asked, %d sessions asked for; want the question's and interrupt.wav's, and a session:\n%s", r.asked.Load(), r.sessions.Load(), out)
		}
	})
}

// TestTheQuestionsWordsWaitOnTheRecordersStatus fails if -product's requests for the questions'
// words run outside the guard that reads the recorder's status, or a session opens without the
// status read again after them. Sol's reproduction on PR #297, round 1: with the production 5 s
// between reads, the recorder became active once the first request was answered, and 10fc728a
// went on to open GPT-Live with the recorder active. Here it must stop UNKNOWN, refusing, and ask
// for no session. The control: a recorder that stays paused gets its session.
func TestTheQuestionsWordsWaitOnTheRecordersStatus(t *testing.T) {
	runParallel(t)
	for _, starts := range []bool{true, false} {
		name := map[bool]string{true: "a meeting starts during the requests", false: "control: the recorder stays paused"}[starts]
		t.Run(name, func(t *testing.T) {
			active := new(atomic.Bool)
			var r productRig
			url, client := statusServer(t, active)
			code, out := r.run(t, []string{"1-list.wav", "2-list.wav"}, false, url, client, 5*time.Second, func(http.ResponseWriter, []byte) bool {
				active.Store(starts)
				return false
			})
			if starts {
				if r.sessions.Load() != 0 || code != 1 || !strings.Contains(out, "UNKNOWN: refusing to run while recording") {
					t.Fatalf("exit %d, %d sessions asked for:\n%s\nwant exit 1, none, and UNKNOWN for the recorder", code, r.sessions.Load(), out)
				}
				return
			}
			if r.sessions.Load() != 1 {
				t.Fatalf("%d sessions asked for, want 1:\n%s", r.sessions.Load(), out)
			}
		})
	}
}
