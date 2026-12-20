package main

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
)

// forcedStreamEvery is how often the test stream sends its 100 ms delta: StreamDelta/liveSpeed,
// or with GW_FORCE_STREAM_PACE_PCT=<p> (INFRA-7852 control, not for merge) at p % of that pace, as
// a stream whose ticker loses time under load does.
func forcedStreamEvery() time.Duration {
	every := gptlivetest.StreamDelta / liveSpeed
	if p, err := strconv.Atoi(os.Getenv("GW_FORCE_STREAM_PACE_PCT")); err == nil && p > 0 {
		every = every * 100 / time.Duration(p)
	}
	return every
}

// TestDiagPacedFragmentPositions is the INFRA-7852 row 1595 diagnostic, not a product test: it
// runs TestTheQuestionsArePacedByKind's scenario and prints, for 4-back.wav, where the clip
// started on the primary stream and where the predecessor's resumption (fragment " w15", the
// first word of answer 3 after its pause) arrived on that same stream, with the kind
// recorded. It never fails on the kind: it records the positions of a passing and of a failing
// run alike.
func TestDiagPacedFragmentPositions(t *testing.T) {
	runParallel(t)
	dir := writeQuestions(t, []string{"1-list.wav", "2-back.wav", "3-list.wav", "4-back.wav", "5-barge.wav"}, 1000)
	writeTone(t, filepath.Join(dir, timelineInterruptName), 400)
	out := filepath.Join(t.TempDir(), "run")
	o := liveOptions(t, dir)
	o.out, o.keep = out, true
	answers := map[int]*liveAnswer{
		1: plainAnswer(5),
		2: plainAnswer(5),
		3: {words: 10, late: -1, reset: -1, resume: map[int]int{4: 700}},
		4: plainAnswer(3),
		5: {words: 60, late: -1, reset: -1, delay: 1000},
	}
	clipMarks := &diagClipMarks{}
	_, report, heard := diagLiveRun(t, o, newFakeListen(t), func(q int) *liveAnswer { return answers[q] }, clipMarks)
	if heard != 6 {
		t.Fatalf("the server heard %d questions, want 6\n%s", heard, report)
	}
	kept := questionsKept(t, out)
	if len(kept) < 4 {
		t.Fatalf("questions.jsonl holds %d questions\n%s", len(kept), report)
	}
	frags := diagFragments(t, out)
	loud := keptLoud(t, out)
	start := kept[3].N
	ms := func(n int64) float64 { return float64(n) / timelinePerMS }
	// " w14" is answer 3's last word before its pause; " w15" its first word after it.
	before, resume := diagFragment(frags, " w14"), diagFragment(frags, " w15")
	line := fmt.Sprintf("DIAG kind=%s 4-back.start=%.0fms w14.arrival=%.0fms w15.arrival=%.0fms w15-start=%+.0fms",
		kept[3].Kind, ms(start), ms(before.N), ms(resume.N), ms(resume.N-start))
	// The loud frames on either side of the clip's start: the predecessor's audio before it, and
	// the first loud frame at or after it.
	var lastBefore, firstAfter int64 = -1, -1
	for _, at := range loud {
		if at < start {
			lastBefore = at
			continue
		}
		firstAfter = at
		break
	}
	line += fmt.Sprintf(" loud.lastBefore=%.0fms loud.firstAfter=%.0fms", ms(lastBefore), ms(firstAfter))
	// The server's view of each clip: the stream's count and the wall clock (ms since the run
	// began) when it heard the clip's sound begin and end.
	clipMarks.mu.Lock()
	for _, m := range clipMarks.marks {
		line += fmt.Sprintf("\n  server q%d %s: stream=%.0fms wall=%.1fms", m.q, m.what, ms(m.stream), m.wall)
	}
	clipMarks.mu.Unlock()
	// The arrival order of answer 3's and answer 4's words, with each one's D18 run.
	runs := gptlive.DeliveryRule.Runs(frags, gptlive.TranscriptWords(frags))
	runOf := func(i int) int {
		k := -1
		for j := range runs {
			if runs[j].First <= i {
				k = j
			}
		}
		return k
	}
	for i, f := range frags {
		var id int
		if _, err := fmt.Sscanf(strings.TrimSpace(f.Text), "w%d", &id); err != nil || id < 13 || id > 21 {
			continue
		}
		line += fmt.Sprintf("\n  frag %-4s arrived stream=%.0fms start_ms=%d run=%d", strings.TrimSpace(f.Text), ms(f.N), *f.StartMS, runOf(i))
	}
	// 5-barge.wav: its answer's first loud frame, the frame the check takes (the first one 1,500 ms
	// or more after the question began), the word each says, and the interrupt.
	if len(kept) >= 5 && kept[4].Interrupt != nil {
		n5 := kept[4].N
		after := func(at int64) int64 {
			if k := sort.Search(len(loud), func(i int) bool { return loud[i] >= at }); k < len(loud) {
				return loud[k]
			}
			return -1
		}
		first, taken := after(n5), after(n5+1500*timelinePerMS)
		word := func(at int64) int { return (keptAmp(t, out, at) - 3000) / 10 }
		line += fmt.Sprintf("\n  5-barge.wav began %.0f; its answer's first loud frame +%.0f (w%d); the check's frame +%.0f (w%d); interrupt.wav +%.0f, %.0f ms after the check's frame",
			ms(n5), ms(first-n5), word(first), ms(taken-n5), word(taken), ms(*kept[4].Interrupt-n5), ms(*kept[4].Interrupt-taken))
	}
	t.Log(line)
	if f, err := os.OpenFile(os.Getenv("GW_DIAG_FILE"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		_, _ = fmt.Fprintln(f, line)
		_ = f.Close()
	}
}

// diagFragments reads the kept transcript.jsonl.
func diagFragments(t *testing.T, dir string) []gptlive.Fragment {
	t.Helper()
	f, err := os.Open(filepath.Join(dir, "transcript.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []gptlive.Fragment
	s := bufio.NewScanner(f)
	s.Buffer(make([]byte, 1<<20), 1<<20)
	for s.Scan() {
		var frag gptlive.Fragment
		if err := json.Unmarshal(s.Bytes(), &frag); err != nil {
			t.Fatal(err)
		}
		out = append(out, frag)
	}
	return out
}

func diagFragment(frags []gptlive.Fragment, text string) gptlive.Fragment {
	for _, f := range frags {
		if strings.TrimSpace(f.Text) == strings.TrimSpace(text) {
			return f
		}
	}
	return gptlive.Fragment{N: -1}
}

type diagClipMark struct {
	q      int
	what   string
	stream int64
	wall   float64
}

type diagClipMarks struct {
	mu    sync.Mutex
	marks []diagClipMark
}

// diagLiveRun is liveRun with the server's view of each clip's start and end kept in marks.
func diagLiveRun(t *testing.T, o *timelineOptions, deepgram *fakeListen, answerFor func(int) *liveAnswer, marks *diagClipMarks) (code int, report string, heard int) {
	t.Helper()
	server := gptlivetest.NewServer(t)
	var stdout, stderr strings.Builder
	o.playRate = timelineQuestionRate * liveSpeed
	finished := make(chan struct{})
	begun := time.Now()
	go func() {
		defer close(finished)
		code = runTimeline(t.Context(), o, fakeLiveBackends(server, deepgram, liveSpeed), &stdout, &stderr)
	}()
	questions := make(chan int, 256)
	conn := server.Connection(t)
	conn.Start(t)
	conn.Expect(t, gptlivetest.SessionUnmute)
	conn.StreamEvery(t, forcedStreamEvery())
	closed := make(chan struct{})
	inQuestion, q := false, 0
	seen := func(e gptlivetest.ClientEvent) {
		if e.Type != gptlivetest.SessionAudioAppend {
			return
		}
		raw, _ := base64.StdEncoding.DecodeString(e.Audio)
		sound := strings.Trim(string(raw), "\x00") != ""
		if sound == inQuestion {
			return
		}
		inQuestion = sound
		what := "clip end heard"
		if sound {
			q++
			what = "clip start heard"
		}
		marks.mu.Lock()
		marks.marks = append(marks.marks, diagClipMark{q: q, what: what, stream: conn.PrimarySamples(), wall: float64(time.Since(begun).Microseconds()) / 1000})
		marks.mu.Unlock()
	}
	go speakAnswersSeeing(t, conn, answerFor, questions, closed, seen)
	select {
	case <-finished:
	case <-time.After(90 * time.Second):
		t.Fatal("the run did not end")
	}
	<-closed
	return code, stdout.String() + stderr.String(), len(questions)
}
