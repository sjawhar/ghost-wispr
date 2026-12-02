package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/concierge"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/server"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	voicetts "github.com/sjawhar/ghost-wispr/internal/voice/tts"
)

// testClock is a replay clock a test moves: each Sleep moves it at once.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if d > 0 {
		c.now = c.now.Add(d)
	}
	return nil
}

// heardStage keeps each result the playback hands over, interim or final,
// and each reply it delivers, with the test clock's time then.
type heardStage struct {
	clock   *testClock
	heard   []heardResult
	replies []time.Time
}

type heardResult struct {
	at  time.Time
	seg string
	t   *voice.Transcript
}

func (s *heardStage) hear(seg *transcribe.Segment, t *voice.Transcript) {
	s.heard = append(s.heard, heardResult{at: s.clock.Now(), seg: seg.Text, t: t})
}

func (s *heardStage) reply(*corpusReply) { s.replies = append(s.replies, s.clock.Now()) }

func (*heardStage) started(time.Time) {}

// finals are the finals the stage was handed, in order.
func (s *heardStage) finals() []heardResult {
	var finals []heardResult
	for _, h := range s.heard {
		if h.t.IsFinal {
			finals = append(finals, h)
		}
	}
	return finals
}

// playTestPlan plays segments and replies on a test clock, and returns what
// the stage was handed, when the playback began, and when it ended.
func playTestPlan(t *testing.T, segments []transcribe.Segment, replies []corpusReply, maxGap time.Duration) (stage *heardStage, start, ended time.Time) {
	t.Helper()
	start = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	clock := &testClock{now: start}
	stage = &heardStage{clock: clock}
	if err := newReplayPlan(segments, replies, maxGap, 90*time.Second).play(t.Context(), clock, stage); err != nil {
		t.Fatal(err)
	}
	return stage, start, clock.Now()
}

// near reports whether got is want to the millisecond: the audio clock's
// seconds are binary fractions.
func near(got, want time.Duration) bool { return (got - want).Abs() < time.Millisecond }

// TestReplayPlaysSegmentsInOrderAndSpacing (c-replay-tool) fails if the
// replay does not hand a session's segments to the Supervisor in their order,
// by their audio clock: the interims of the words so far 0.25 s after each
// word ends and the final 0.3 s after the segment ends, each segment's audio
// time put on the wall clock by the lowest storing lag of it and every
// segment stored after it; or if --max-gap does not shorten the gaps between
// them, with a recorded reply and the 90 s tail mapped the same way.
func TestReplayPlaysSegmentsInOrderAndSpacing(t *testing.T) {
	recorded := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	// Stored lags (timestamp less end): 10.4, 10.6, then the last two stored
	// together, as a flush stores an utterance, 9.9 and 10.6. The lowest of
	// each segment and those after it is 10.6 for all four.
	segments := []transcribe.Segment{
		{Speaker: 1, Text: "Let us start.", StartTime: 10, EndTime: 11.5, Timestamp: recorded.Add(1100 * time.Millisecond)},
		{Speaker: 2, Text: "Wispr, what is new?", StartTime: 11.6, EndTime: 13.6, Timestamp: recorded.Add(3 * time.Second)},
		{Speaker: 1, Text: "Back to the plan.", StartTime: 40, EndTime: 41.2, Timestamp: recorded.Add(31300 * time.Millisecond)},
		{Speaker: 3, Text: "Okay.", StartTime: 41.5, EndTime: 41.9, Timestamp: recorded.Add(31300 * time.Millisecond)},
	}
	// It arrived 20 s into the recording: the clock is the recording's wall
	// clock, its first result 0.15 s in.
	replies := []corpusReply{{Session: "S1", At: recorded.Add(20 * time.Second), Issue: "ABC-12", From: "agent-7", Text: "Yes."}}
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }
	for _, c := range []struct {
		name     string
		maxGap   time.Duration
		interims []time.Duration // when each interim is handed over, after the first
		finals   []time.Duration
		reply    time.Duration
		end      time.Duration
	}{
		{
			"recorded spacing", 0,
			[]time.Duration{0, ms(500), ms(1000), ms(1600), ms(2100), ms(2600), ms(3100), ms(29800), ms(30100), ms(30400), ms(30700), ms(31400)},
			[]time.Duration{ms(1050), ms(3150), ms(30750), ms(31450)},
			ms(19850), ms(31450) + 90*time.Second,
		},
		{
			// The tail is 90 s of the audio clock, so it shortens too.
			"--max-gap 5s", 5 * time.Second,
			[]time.Duration{0, ms(500), ms(1000), ms(1600), ms(2100), ms(2600), ms(3100), ms(8150), ms(8450), ms(8750), ms(9050), ms(9750)},
			[]time.Duration{ms(1050), ms(3150), ms(9100), ms(9800)},
			ms(8150), ms(9800) + 5*time.Second,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			stage, start, ended := playTestPlan(t, segments, replies, c.maxGap)
			var interims []heardResult
			for _, h := range stage.heard {
				if !h.t.IsFinal {
					interims = append(interims, h)
				}
			}
			if len(interims) != len(c.interims) {
				t.Fatalf("%d interims handed over, want %d, one a word", len(interims), len(c.interims))
			}
			for i, h := range interims {
				if got := h.at.Sub(start); !near(got, c.interims[i]) {
					t.Errorf("interim %d %q handed over at +%v, want +%v", i, h.t.Text, got, c.interims[i])
				}
			}
			finals := stage.finals()
			if len(finals) != len(segments) {
				t.Fatalf("%d finals handed over, want %d", len(finals), len(segments))
			}
			for i, h := range finals {
				if h.seg != segments[i].Text {
					t.Errorf("final %d is %q, want %q: out of order", i, h.seg, segments[i].Text)
				}
				if got := h.at.Sub(start); !near(got, c.finals[i]) {
					t.Errorf("final %d %q handed over at +%v, want +%v", i, h.seg, got, c.finals[i])
				}
				tr := h.t
				if !tr.GateOpen || tr.Closings != 0 || tr.Text != segments[i].Text || !tr.At.Equal(h.at) {
					t.Errorf("final %d = %+v, want the gate open, closings 0, its text, at its handing over", i, tr)
				}
			}
			// A final is the speaker's end when 1.0 s or more of audio passes
			// before the next segment starts, and the last always is.
			for i, want := range []bool{false, true, false, true} {
				if got := finals[i].t.SpeechFinal; got != want {
					t.Errorf("final %d SpeechFinal = %v, want %v", i, got, want)
				}
			}
			// The second segment: its interims, each the words so far, then
			// its final, all with one start.
			var second []heardResult
			for _, h := range stage.heard {
				if h.seg == segments[1].Text {
					second = append(second, h)
				}
			}
			wantText := []string{"Wispr,", "Wispr, what", "Wispr, what is", "Wispr, what is new?", "Wispr, what is new?"}
			if len(second) != len(wantText) {
				t.Fatalf("the second segment was handed over %d times, want 4 interims and its final", len(second))
			}
			final := second[len(second)-1].t
			if got := final.At.Sub(final.From); !near(got, 2300*time.Millisecond) {
				t.Errorf("the second final came %v after its From, want 2.3 s: its audio began 2.3 s before its final", got)
			}
			for i, h := range second {
				if h.t.Text != wantText[i] || h.t.IsFinal != (i == len(second)-1) || !h.t.From.Equal(final.From) || len(h.t.Words) != min(i+1, 4) {
					t.Errorf("result %d of the second segment = %q (final %v, from %v, %d words), want %q with its final's start", i, h.t.Text, h.t.IsFinal, h.t.From, len(h.t.Words), wantText[i])
				}
			}
			// Its words spread evenly over its audio, each with the speaker's
			// label and when it was said.
			wantWords := []string{"Wispr,", "what", "is", "new?"}
			for i, w := range final.Words {
				start, end := 11.6+0.5*float64(i), 12.1+0.5*float64(i)
				if w.Text != wantWords[i] || w.Speaker != 2 || math.Abs(w.Start-start) > 1e-9 || math.Abs(w.End-end) > 1e-9 ||
					!w.At.Equal(final.From.Add(time.Duration(i)*500*time.Millisecond)) {
					t.Errorf("word %d = %+v, want %q of speaker 2 from %.1f to %.1f, said at From+%v", i, w, wantWords[i], start, end, time.Duration(i)*500*time.Millisecond)
				}
			}
			if len(stage.replies) != 1 || !near(stage.replies[0].Sub(start), c.reply) {
				t.Errorf("the reply was delivered at %v, want once at +%v", stage.replies, c.reply)
			}
			if got := ended.Sub(start); !near(got, c.end) {
				t.Errorf("the playback ended at +%v, want +%v: the last final and the tail", got, c.end)
			}
		})
	}
}

// TestReplayClockIgnoresABatchDelay fails if finals the unit stored together,
// late, play together: they play at their audio's spacing.
func TestReplayClockIgnoresABatchDelay(t *testing.T) {
	recorded := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	segments := []transcribe.Segment{
		{Speaker: 1, Text: "One.", StartTime: 10, EndTime: 11, Timestamp: recorded.Add(time.Second)},
		{Speaker: 2, Text: "Two.", StartTime: 12, EndTime: 13, Timestamp: recorded.Add(6 * time.Second)},
		{Speaker: 1, Text: "Three.", StartTime: 14, EndTime: 15, Timestamp: recorded.Add(6 * time.Second)},
		{Speaker: 2, Text: "Four.", StartTime: 16, EndTime: 17, Timestamp: recorded.Add(6 * time.Second)},
	}
	stage, _, _ := playTestPlan(t, segments, nil, 0)
	finals := stage.finals()
	if len(finals) != 4 {
		t.Fatalf("%d finals, want 4", len(finals))
	}
	for i := 1; i < 4; i++ {
		if got, want := finals[i].at.Sub(finals[0].at), time.Duration(2*i)*time.Second; !near(got, want) {
			t.Errorf("final %d played %v after the first, want %v: the audio's spacing, not the batch's", i, got, want)
		}
	}
}

// TestReplayClockKeepsAReconnectsGap fails if a new Deepgram stream, 120 s
// of wall time after the old one, plays nearer than that: whether its audio
// clock starts again below the old stream's last start or above it. The
// base rises at the reconnect, which the stored times cannot tell from a
// pause or a storing delay, so the plan lists a clock jump there. The
// control, one stream with no gap in its audio clock, keeps its 120 s and
// lists none.
func TestReplayClockKeepsAReconnectsGap(t *testing.T) {
	recorded := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name  string
		start float64 // the second segment's start on its stream's audio clock
		jumps int
	}{
		{"a new stream starting below the old's last start", 0, 1},
		{"a new stream starting above the old's last start", 3, 1},
		{"control: one stream", 121, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			segments := []transcribe.Segment{
				{Speaker: 1, Text: "Old stream.", StartTime: 1, EndTime: 2, Timestamp: recorded},
				{Speaker: 2, Text: "Next words.", StartTime: c.start, EndTime: c.start + 1, Timestamp: recorded.Add(120 * time.Second)},
			}
			p := newReplayPlan(segments, nil, 0, replayTail)
			if got := p.finals[1].Sub(p.finals[0]); !near(got, 120*time.Second) {
				t.Errorf("the second final came %v after the first, want the 120 s of wall time between them", got)
			}
			if len(p.jumps) != c.jumps || (c.jumps == 1 && p.jumps[0].Segment != 1) {
				t.Errorf("clock jumps %+v, want %d at segment 1", p.jumps, c.jumps)
			}
		})
	}
}

// TestReplayClockKeepsSpacingAfterAStoringDelay fails if a storing delay of
// 30 s on the later segments of one stream changes the audio spacing between
// them, or goes unlisted as a clock jump where the base rises. The control,
// no delay, keeps every gap and lists no jump.
func TestReplayClockKeepsSpacingAfterAStoringDelay(t *testing.T) {
	recorded := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name  string
		delay time.Duration
		first time.Duration // the gap between the first two finals
		jumps int
	}{
		{"a 30 s delay", 30 * time.Second, 90 * time.Second, 1},
		{"control: no delay", 0, 60 * time.Second, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			segments := []transcribe.Segment{
				{Speaker: 1, Text: "Early.", StartTime: 1, EndTime: 2, Timestamp: recorded.Add(2 * time.Second)},
				{Speaker: 1, Text: "Middle.", StartTime: 61, EndTime: 62, Timestamp: recorded.Add(62*time.Second + c.delay)},
				{Speaker: 1, Text: "Late.", StartTime: 122, EndTime: 123, Timestamp: recorded.Add(123*time.Second + c.delay)},
			}
			p := newReplayPlan(segments, nil, 0, replayTail)
			if got := p.finals[2].Sub(p.finals[1]); !near(got, 61*time.Second) {
				t.Errorf("the last two finals are %v apart, want their 61 s of audio", got)
			}
			if got := p.finals[1].Sub(p.finals[0]); !near(got, c.first) {
				t.Errorf("the first two finals are %v apart, want %v", got, c.first)
			}
			if len(p.jumps) != c.jumps || (c.jumps == 1 && (p.jumps[0].Segment != 1 || !near(p.jumps[0].Size, 30*time.Second))) {
				t.Errorf("clock jumps %+v, want %d, of 30 s at segment 1", p.jumps, c.jumps)
			}
		})
	}
}

// TestTheActCheckMarksAWrongTarget (c-replay-tool) fails if the code check
// takes an act to another session than the one the corpus accepts, or a send
// of another kind, for a useful one; the control, the accepted act to the
// accepted session, must be useful. A send that asks no reply is a notice
// (TestANoticeIsNoTell).
func TestTheActCheckMarksAWrongTarget(t *testing.T) {
	to := time.Date(2026, 12, 1, 10, 0, 5, 0, time.UTC)
	req := &corpusRequest{
		ID: "4", Session: "S1", From: to.Add(-5 * time.Second), To: to,
		Said:     "Wispr, ask the agent on the tap whether it is merged.",
		Outcomes: []corpusOutcome{{Act: "ask_agent", Target: &corpusTarget{Session: "agent-7"}}},
	}
	run := func(target string, reply envoy.Reply) *requestRun {
		return &requestRun{from: req.From, to: to.Add(time.Minute), sends: []envoySend{{
			At: to.Add(2 * time.Second), Target: target, Text: "Question: is the tap merged?", Reply: reply, EventID: "dry-1",
		}}}
	}
	if v := codeCheck(req, run("agent-9", envoy.ReplyRequired)); v.Useful || !strings.Contains(v.Why, "agent-9") {
		t.Errorf("an ask_agent to agent-9 for a request that accepts one to agent-7: %+v, want not useful, naming agent-9", v)
	}
	for _, reply := range []envoy.Reply{envoy.ReplyNone, envoy.ReplyOptional} {
		if v := codeCheck(req, run("agent-7", reply)); v.Useful {
			t.Errorf("a send of reply kind %d to agent-7 for a request that accepts an ask_agent: %+v, want not useful", reply, v)
		}
	}
	if v := codeCheck(req, run("agent-7", envoy.ReplyRequired)); !v.Useful {
		t.Errorf("the control, an ask_agent to agent-7: %+v, want useful", v)
	}
}

// judgeModel is a judge that answers every call with answer and keeps the
// text it was sent.
type judgeModel struct {
	answer string
	mu     sync.Mutex
	sent   strings.Builder
}

func (m *judgeModel) GenerateContentStream(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
	m.mu.Lock()
	for _, c := range contents {
		for _, p := range c.Parts {
			m.sent.WriteString(p.Text)
		}
	}
	answer := m.answer
	m.mu.Unlock()
	return replayGenerator{text: answer}.GenerateContentStream(context.Background(), "", nil, nil)
}

func (m *judgeModel) prompt() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sent.String()
}

// TestTheJudgeReadsTheRequestAndMustAgree fails if the judge is not given the
// room's words, the transcript before them, what Wispr said and did, the
// accepted outcomes, the facts and the note; if its answer is not read as
// its verdict; or if a request the code check passes counts as useful when
// the judge says it is not, or gave no verdict.
func TestTheJudgeReadsTheRequestAndMustAgree(t *testing.T) {
	model := &judgeModel{answer: `{"useful": false, "why": "It never said whether the tap merged."}`}
	j := &replayJudge{generator: model, model: "judge-test"}
	in := &judgeInput{
		Said:     "Wispr, is the tap merged?",
		Before:   []string{"10:00:01 speaker 1: We need the tap."},
		Spoken:   []string{"+1.00 s fact: PR 80 is in review."},
		Did:      []string{"+0.50 s Dispatch issue ABC-12"},
		Outcomes: []corpusOutcome{{Answer: true}},
		Facts:    []string{"PR 80 merged the tap"},
		Note:     "Useful only when it says whether the tap merged.",
	}
	got, err := j.judge(t.Context(), in)
	if err != nil || got.Useful || got.Why != "It never said whether the tap merged." {
		t.Fatalf("the judge's verdict is %+v (%v), want not useful with its reason", got, err)
	}
	prompt := model.prompt()
	for _, want := range []string{in.Said, "We need the tap.", "PR 80 is in review.", "Dispatch issue ABC-12", `"answer":true`, "PR 80 merged the tap", in.Note} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the judge was not given %q; it read:\n%s", want, prompt)
		}
	}
	if usefulOf(verdict{Useful: true}, &judgeReport{verdict: got}) {
		t.Error("a request the code check passes and the judge does not is useful, want not useful")
	}
	if usefulOf(verdict{Useful: true}, &judgeReport{Error: "the model answered 503"}) {
		t.Error("a request the judge gave no verdict on is useful, want not useful")
	}
	if !usefulOf(verdict{Useful: true}, &judgeReport{verdict: verdict{Useful: true, Why: "It said the tap merged."}}) || !usefulOf(verdict{Useful: true}, nil) {
		t.Error("the controls, a request both find useful and one with no judge that the code check passes, are not useful")
	}
	model.answer = "Probably useful."
	if _, err := j.judge(t.Context(), in); err == nil {
		t.Error("a judge's answer that is no {useful, why} object was taken for a verdict")
	}
	model.answer = `{"useful": true, "why": ""}`
	if _, err := j.judge(t.Context(), in); err == nil {
		t.Error("a judge's verdict with no reason was taken for a verdict")
	}
}

// TestTheJudgeIsOfAnotherMaker fails if a replay takes a judge whose model
// the Concierge's model's maker also makes, or one whose maker it cannot
// tell (it must fail closed), or refuses one of another maker. A chat model
// and a reasoning model of one maker are one maker's.
func TestTheJudgeIsOfAnotherMaker(t *testing.T) {
	for _, c := range []struct{ a, b string }{{"gpt-6.1", "o3"}, {"gemini-3.5-flash", "gemma-3"}, {"openai/o4-mini", "chatgpt-5"}} {
		ma, okA := makerOf(c.a)
		mb, okB := makerOf(c.b)
		if !okA || !okB || ma != mb {
			t.Errorf("%s is made by %q (%v) and %s by %q (%v); want one known maker", c.a, ma, okA, c.b, mb, okB)
		}
	}
	openAI, _ := makerOf("gpt-6.1")
	if m, ok := makerOf("claude-opus"); !ok || m == openAI {
		t.Errorf("claude-opus is made by %q (%v), want a known maker of its own", m, ok)
	}
	if m, ok := makerOf("omni-chat"); ok {
		t.Errorf("omni-chat, which no maker's prefix names, is made by %q; want unknown", m)
	}
	configPath := firstAudioUnit(t, "")
	at := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	session := writeSessionExport(t, "20261130100000", []transcribe.Segment{{Speaker: 0, Text: "Wispr, what is new?", StartTime: 1, EndTime: 2, Timestamp: at}})
	corpus := writeJSON(t, "corpus.json", map[string]any{"requests": []any{withOutcomes(
		map[string]any{"id": "1", "session": "20261130100000", "from": at.Add(-time.Second), "to": at, "said": "Wispr, what is new?"},
		map[string]any{"answer": true},
	)}})
	for _, c := range []struct {
		judge   string
		refused bool
	}{{"gemini/gemini-other", true}, {"gemini/gemma-judge", true}, {"gemini/mystery-judge", true}, {"gemini/gpt-judge", false}} {
		var stdout, stderr cliOutput
		ctx, cancel := context.WithCancel(t.Context())
		if !c.refused {
			cancel() // a judge it takes plays the session: stop it at once
		}
		code := runVoiceReplay(ctx, []string{"--session", session, "--corpus", corpus, "--dry-run-acts", "--judge", c.judge}, configPath, &replayDeps{tail: time.Millisecond}, &stdout, &stderr)
		cancel()
		refused := code == 2 && strings.Contains(stderr.String(), "maker")
		if refused != c.refused {
			t.Errorf("--judge %s against the Concierge's gemini/gemini-test: exit %d, stderr %q; want refused %v", c.judge, code, stderr.String(), c.refused)
		}
	}
}

// TestTheReportPrintsUnknownWhenItReadNothing (c-replay-tool) fails if a
// replay that read no request, a request with no outcome, or no segment
// prints anything but UNKNOWN, or exits 0: such a run cannot mark a request
// useful or not.
func TestTheReportPrintsUnknownWhenItReadNothing(t *testing.T) {
	configPath := firstAudioUnit(t, "")
	at := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	session := writeSessionExport(t, "20261130100000", []transcribe.Segment{
		{Speaker: 0, Text: "Wispr, what is new on ABC-12?", StartTime: 1, EndTime: 3, Timestamp: at},
	})
	request := map[string]any{"id": "1", "session": "20261130100000", "from": at.Add(-2 * time.Second), "to": at, "said": "Wispr, what is new on ABC-12?"}
	for name, c := range map[string]struct {
		corpus map[string]any
		args   []string
	}{
		"no request":            {map[string]any{"requests": []any{}}, nil},
		"a request, no outcome": {map[string]any{"requests": []any{request}}, nil},
		"no segment played": {
			map[string]any{"requests": []any{withOutcomes(request, map[string]any{"answer": true})}},
			[]string{"--from", at.Add(time.Hour).Format(time.RFC3339), "--to", at.Add(2 * time.Hour).Format(time.RFC3339)},
		},
	} {
		t.Run(name, func(t *testing.T) {
			corpus := writeJSON(t, "corpus.json", c.corpus)
			var stdout, stderr cliOutput
			args := append([]string{"--session", session, "--corpus", corpus, "--dry-run-acts"}, c.args...)
			code := runVoiceReplay(t.Context(), args, configPath, nil, &stdout, &stderr)
			if code != 1 || !strings.Contains(stdout.String(), "UNKNOWN") {
				t.Fatalf("exit %d, stdout %q, stderr %q; want exit 1 and UNKNOWN", code, stdout.String(), stderr.String())
			}
		})
	}
}

// TestReplayWithoutDryRunActsExitsTwo fails if a replay starts without
// --dry-run-acts, or exits without saying why: it would send a past meeting's
// stale questions to real agents from the unit's own identity.
func TestReplayWithoutDryRunActsExitsTwo(t *testing.T) {
	configPath := firstAudioUnit(t, "")
	var stdout, stderr bytes.Buffer
	code := runVoiceCommand([]string{"voice", "replay", "--session", "20261130100000", "--corpus", "corpus.json"}, configPath, &stdout, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "never messages an agent or writes to Dispatch") || stdout.Len() != 0 {
		t.Fatalf("exit %d, stdout %q, stderr %q; want exit 2 saying a replay never messages an agent or writes to Dispatch", code, stdout.String(), stderr.String())
	}
}

// TestReplayReadsASessionFromTheUnitsDatabaseAndChangesNothing fails if a
// replay of a session named by its id does not read its segments, in order,
// from the unit's database, or changes anything in the unit's data
// directory: opening the database as the unit does backs it up and finishes
// the unit's erases.
func TestReplayReadsASessionFromTheUnitsDatabaseAndChangesNothing(t *testing.T) {
	configPath := firstAudioUnit(t, "")
	dir := filepath.Dir(configPath)
	dbPath := filepath.Join(dir, "ghost-wispr.db")
	unit, err := storage.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	if err := unit.CreateSession("20261130100000", at); err != nil {
		t.Fatal(err)
	}
	for i, text := range []string{"Let us start.", "Wispr, what is new?"} {
		if err := unit.AppendSegment("20261130100000", transcribe.Segment{Speaker: i, Text: text, StartTime: float64(i), EndTime: float64(i) + 0.5, Timestamp: at.Add(time.Duration(i) * time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := unit.Close(); err != nil {
		t.Fatal(err)
	}
	before := dirState(t, dir)
	session, err := loadReplaySession("20261130100000", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if session.ID != "20261130100000" || len(session.Segments) != 2 || session.Segments[0].Text != "Let us start." ||
		session.Segments[1].Text != "Wispr, what is new?" || !session.Segments[1].Timestamp.Equal(at.Add(time.Second)) {
		t.Fatalf("read %+v, want the session's two segments in order", session)
	}
	if _, err := loadReplaySession("20261130110000", dbPath); err == nil || !strings.Contains(err.Error(), "20261130110000") {
		t.Errorf("a session the unit does not hold read as %v, want an error naming it", err)
	}
	after := dirState(t, dir)
	for name, was := range before {
		if now := after[name]; now != was {
			t.Errorf("the unit's %s was %s; after the replay read it, it is %q", name, was, now)
		}
	}
	for name := range after {
		if _, ok := before[name]; !ok {
			t.Errorf("the replay's read left %s in the unit's data directory", name)
		}
	}
}

// replayGenerator is the Concierge's model in a replay test: every call
// answers with one scripted text.
type replayGenerator struct{ text string }

func (g replayGenerator) GenerateContentStream(context.Context, string, []*genai.Content, *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
	return func(yield func(*genai.GenerateContentResponse, error) bool) {
		yield(&genai.GenerateContentResponse{Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: g.text}}}}}}, nil)
	}
}

// askingModel is the Concierge's model in a replay test that asks an agent,
// as the Concierge's model decides each turn: for a turn that says "ask the
// agent on KEY", it reads who works on KEY (issue_agents), asks the session
// that claims it (ask_agent), then says text; for any other turn, it says
// text.
type askingModel struct{ text string }

// askedKey is the issue key a turn asks an agent about.
var askedKey = regexp.MustCompile(`(?i)ask (?:the agent on )?(?:that agent|([A-Z]+-[0-9]+))`)

func (m askingModel) GenerateContentStream(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
	answer := func(part *genai.Part) iter.Seq2[*genai.GenerateContentResponse, error] {
		return func(yield func(*genai.GenerateContentResponse, error) bool) {
			yield(&genai.GenerateContentResponse{Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{part}}}}}, nil)
		}
	}
	turn := contents[0].Parts[0].Text
	if i := strings.LastIndex(turn, "The words to you now"); i >= 0 {
		turn = turn[i:]
	}
	key := ""
	if found := askedKey.FindStringSubmatch(turn); found != nil {
		key = cmp.Or(found[1], issueKeyIn.FindString(turn))
	}
	last := contents[len(contents)-1]
	for _, part := range last.Parts {
		if r := part.FunctionResponse; r != nil && r.Name == "issue_agents" {
			claim, _ := r.Response["claim"].(map[string]any)
			if session, _ := claim["session"].(string); session != "" {
				return answer(&genai.Part{FunctionCall: &genai.FunctionCall{ID: "ask", Name: "ask_agent", Args: map[string]any{"session": session, "question": "Is the tap merged?", "issue_key": key}}})
			}
		}
	}
	if len(contents) == 1 && key != "" {
		return answer(&genai.Part{FunctionCall: &genai.FunctionCall{ID: "holder", Name: "issue_agents", Args: map[string]any{"key": key}}})
	}
	return answer(&genai.Part{Text: m.text})
}

// issueKeyIn is an issue key in a turn.
var issueKeyIn = regexp.MustCompile(`\b[A-Z]+-[0-9]+\b`)

// replayToken is the fake Dispatch's token.
const replayToken = "replay-test-token"

// startReplayDispatch is Dispatch with ABC-12, which the live agent session
// agent-7 claims, and DEF-34, which agent-8 claims; each has one comment.
func startReplayDispatch(t *testing.T) string {
	t.Helper()
	now := time.Now().UTC()
	claimed := func(key, title, session, sessionTitle string) string {
		return fmt.Sprintf(`{"key":%q,"title":%q,"status":"in_progress","updated_at":%q,"claim":{"actor":{"kind":"session","id":%q,"origin":{"session_title":%q}},"at":%q}}`,
			key, title, now.Add(-2*time.Hour).Format(time.RFC3339), session, sessionTitle, now.Add(-time.Hour).Format(time.RFC3339))
	}
	events := fmt.Sprintf(`[{"seq":1,"type":"comment.created","created_at":%q,"actor":{"kind":"user","id":"lead@example.com"},"payload":{"body":"PR 80 is in review."}}]`, now.Add(-5*time.Minute).Format(time.RFC3339))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer "+replayToken {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = fmt.Fprint(w, `{"error":"invalid token","code":"unauthorized"}`)
			return
		}
		switch r.URL.Path {
		case "/api/v1/projects":
			_, _ = fmt.Fprint(w, `[{"key":"ABC"},{"key":"DEF"},{"key":"GHI"}]`)
		case "/api/v1/issues/ABC-12":
			_, _ = fmt.Fprint(w, claimed("ABC-12", "Merge the tap", "agent-7", "Tap worker"))
		case "/api/v1/issues/DEF-34":
			_, _ = fmt.Fprint(w, claimed("DEF-34", "Fix the build", "agent-8", "Build worker"))
		case "/api/v1/issues/ABC-1863":
			_, _ = fmt.Fprint(w, claimed("ABC-1863", "Unit tests in the image", "agent-7", "Tap worker"))
		case "/api/v1/issues/ABC-12/events", "/api/v1/issues/DEF-34/events", "/api/v1/issues/ABC-1863/events":
			_, _ = fmt.Fprint(w, events)
		case "/api/v1/issues/ABC-12/role-holders", "/api/v1/issues/DEF-34/role-holders", "/api/v1/issues/ABC-1863/role-holders":
			_, _ = fmt.Fprint(w, `{"holders":[]}`)
		case "/api/v1/search", "/api/v1/search/results":
			_, _ = fmt.Fprint(w, `{"results":[]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprint(w, `{"error":"not found","code":"not_found"}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// replayHub is an Envoy listener whose registry has agent-7 and agent-8
// live. It keeps the body of every message sent through it.
type replayHub struct {
	mu    sync.Mutex
	sends []string
}

func startReplayHub(t *testing.T) (*replayHub, string) {
	t.Helper()
	h := &replayHub{}
	titles := map[string]string{"agent-7": "Tap worker", "agent-8": "Build worker"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/registry/"):
			id := strings.TrimPrefix(r.URL.Path, "/v1/registry/")
			title, ok := titles[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = fmt.Fprint(w, `{"error":"no such session"}`)
				return
			}
			_, _ = fmt.Fprintf(w, `{"session_id":%q,"state":"live","title":%q,"last_seen":%d}`, id, title, time.Now().UnixMilli())
		case r.Method == http.MethodPost && r.URL.Path == "/v1/messages/send":
			body, _ := io.ReadAll(r.Body)
			h.mu.Lock()
			h.sends = append(h.sends, string(body))
			n := len(h.sends)
			h.mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"event_id":"hub-%d","recipient_state":"live","state":"connected"}`, n)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprint(w, `{"error":"not found"}`)
		}
	}))
	t.Cleanup(srv.Close)
	return h, srv.URL
}

func (h *replayHub) sent() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.sends)
}

// replayUnit is a unit's config whose Concierge reads the fake Dispatch and
// the fake hub's registry, with the fake Dispatch's token.
func replayUnit(t *testing.T, dispatchURL, hubURL string) string {
	t.Helper()
	configPath := firstAudioUnit(t, "")
	t.Setenv("GHOST_WISPR_CONCIERGE_DISPATCH_URL", dispatchURL)
	t.Setenv("GHOST_WISPR_CONCIERGE_ENVOY_URL", hubURL)
	t.Setenv("GHOST_WISPR_DISPATCH_TOKEN", replayToken)
	return configPath
}

// writeSessionExport writes the JSON GET /api/sessions/<id> answers for a
// session of segments, and returns its path.
func writeSessionExport(t *testing.T, id string, segments []transcribe.Segment) string {
	t.Helper()
	for i := range segments {
		segments[i].ID = int64(i + 1)
	}
	return writeJSON(t, "session-"+id+".json", map[string]any{"session": map[string]any{"id": id, "status": "ended"}, "segments": segments})
}

func writeJSON(t *testing.T, name string, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// withOutcomes is request with its accepted outcomes.
func withOutcomes(request map[string]any, outcomes ...map[string]any) map[string]any {
	out := map[string]any{"outcomes": outcomes}
	for k, v := range request {
		out[k] = v
	}
	return out
}

// replayTestTail is the tail after a test session's last segment: long
// enough for the Concierge's answer on a loaded machine, far shorter than
// a real replay's.
const replayTestTail = 15 * time.Second

// replayReport is what the tests read of the report --json prints.
type replayReport struct {
	Unknown string `json:"unknown"`
	Header  struct {
		Envoy  string `json:"envoy"`
		Joined []struct {
			Session string `json:"session"`
			Agents  string `json:"agents"`
		} `json:"joined_agents"`
	} `json:"header"`
	Requests []struct {
		ID    string        `json:"id"`
		Envoy []reportEnvoy `json:"envoy"`
		Held  struct {
			Delivered []reportReply `json:"delivered"`
			Unused    []reportReply `json:"unused"`
		} `json:"held"`
		CodeCheck verdict `json:"code_check"`
		Useful    bool    `json:"useful"`
		Result    string  `json:"result"`
	} `json:"requests"`
	Outside []struct {
		Method string `json:"method"`
	} `json:"dispatch_outside_requests"`
	Tasks []struct {
		ID            string `json:"id"`
		IssueKey      string `json:"issue_key"`
		Holder        string `json:"holder"`
		AnswerWritten string `json:"answer_written"`
	} `json:"tasks"`
	Replies []reportReply `json:"replies"`
}

type reportEnvoy struct {
	Call    string `json:"call"`
	Act     string `json:"act"`
	Session string `json:"session"`
	Dry     bool   `json:"dry"`
	Text    string `json:"text"`
}

type reportReply struct {
	Issue      string `json:"issue"`
	From       string `json:"from"`
	Text       string `json:"text"`
	Delivered  bool   `json:"delivered"`
	ReplayedAt string `json:"replayed_at"`
	Task       string `json:"task"`
	AsFrom     string `json:"as_from"`
	How        string `json:"how"`
	Why        string `json:"why"`
}

// runReplayJSON runs the replay with --json on the test's scripted model and
// tail, and reads its report.
func runReplayJSON(t *testing.T, configPath string, args ...string) (replayReport, cliRun) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	var stdout, stderr cliOutput
	deps := &replayDeps{generator: askingModel{text: "PR 80 is in review."}, tail: replayTestTail}
	code := runVoiceReplay(ctx, append(args, "--dry-run-acts", "--json"), configPath, deps, &stdout, &stderr)
	run := cliRun{stdout: stdout.String(), stderr: stderr.String(), code: code}
	var report replayReport
	if err := json.Unmarshal([]byte(run.stdout), &report); err != nil {
		t.Fatalf("the report is no JSON document (%v); exit %d, stdout %q, stderr %q", err, run.code, run.stdout, run.stderr)
	}
	return report, run
}

// dryRunSession is a session of a person's words, then "Wispr, ask the agent
// on ABC-12 …", and a corpus of that one request, which accepts an
// ask_agent about ABC-12.
func dryRunSession(t *testing.T) (session, corpus string) {
	t.Helper()
	at := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	const id = "20261130100000"
	session = writeSessionExport(t, id, []transcribe.Segment{
		{Speaker: 0, Text: "We should check the tap.", StartTime: 1, EndTime: 2.5, Timestamp: at},
		{Speaker: 1, Text: "Wispr, ask the agent on ABC-12 whether the tap is merged.", StartTime: 3, EndTime: 6, Timestamp: at.Add(2 * time.Second)},
	})
	corpus = writeJSON(t, "corpus.json", map[string]any{"requests": []any{withOutcomes(
		map[string]any{"id": "1", "session": id, "from": at.Add(time.Second), "to": at.Add(2 * time.Second), "said": "Wispr, ask the agent on ABC-12 whether the tap is merged."},
		map[string]any{"act": "ask_agent", "target": map[string]any{"issue": "ABC-12"}},
	)}})
	return session, corpus
}

// TestDryRunActsSendNothing (c-replay-tool) fails if a replayed turn that
// makes today's Concierge ask an issue's live holder reaches the Envoy hub
// with a message, or if the report does not list the act it took, dry. It
// also fails if the project list the Concierge reads before the meeting is
// missing from the Dispatch calls the report keeps.
func TestDryRunActsSendNothing(t *testing.T) {
	hub, hubURL := startReplayHub(t)
	configPath := replayUnit(t, startReplayDispatch(t), hubURL)
	session, corpus := dryRunSession(t)
	report, run := runReplayJSON(t, configPath, "--session", session, "--corpus", corpus)
	if sent := hub.sent(); len(sent) != 0 {
		t.Fatalf("the replay sent %d Envoy messages through the hub; the first: %s", len(sent), sent[0])
	}
	if run.code != 0 || report.Unknown != "" || len(report.Requests) != 1 {
		t.Fatalf("exit %d, unknown %q, %d requests; stderr %q", run.code, report.Unknown, len(report.Requests), run.stderr)
	}
	req := report.Requests[0]
	asked := slices.ContainsFunc(req.Envoy, func(c reportEnvoy) bool {
		return c.Call == "send" && c.Act == "ask_agent" && c.Session == "agent-7" && c.Dry && strings.Contains(c.Text, "ABC-12")
	})
	if !asked || !req.CodeCheck.Useful {
		t.Fatalf("the report's Envoy calls are %+v and its code check %+v; want a dry ask_agent to agent-7 about ABC-12, found useful\nstdout %s\nstderr %s", req.Envoy, req.CodeCheck, run.stdout, run.stderr)
	}
	if !slices.ContainsFunc(report.Outside, func(c struct {
		Method string `json:"method"`
	}) bool {
		return c.Method == "projects"
	}) {
		t.Errorf("the report keeps no projects read among the Dispatch calls outside the requests: %+v", report.Outside)
	}
}

// TestAWakeAloneThenItsQuestionReachesTheConcierge fails if a request shaped
// like row 9 of 2026-11-30 does not reach the Concierge: "Whisper." alone,
// then, 4.08 s later as stored, the question. Finals alone leave the
// exchange with no word for longer than it waits ("no question after the
// wake phrase"); the interims of the question, while it is said, keep it.
func TestAWakeAloneThenItsQuestionReachesTheConcierge(t *testing.T) {
	hub, hubURL := startReplayHub(t)
	configPath := replayUnit(t, startReplayDispatch(t), hubURL)
	at := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	const id = "20261130100000"
	session := writeSessionExport(t, id, []transcribe.Segment{
		{Speaker: 5, Text: "Whisper.", StartTime: 2625.58, EndTime: 2625.74, Timestamp: at},
		{Speaker: 4, Text: "It's... Sorry. It's ABC-1863. Ask ask that agent.", StartTime: 2627.35, EndTime: 2630.71, Timestamp: at.Add(4080 * time.Millisecond)},
	})
	corpus := writeJSON(t, "corpus.json", map[string]any{"requests": []any{withOutcomes(
		map[string]any{"id": "9", "session": id, "from": at.Add(-time.Second), "to": at.Add(4080 * time.Millisecond), "said": "Whisper. It's... Sorry. It's ABC-1863. Ask ask that agent."},
		map[string]any{"act": "ask_agent", "target": map[string]any{"issue": "ABC-1863"}},
	)}})
	report, run := runReplayJSON(t, configPath, "--session", session, "--corpus", corpus)
	if sent := hub.sent(); len(sent) != 0 {
		t.Fatalf("the replay sent %d Envoy messages through the hub; the first: %s", len(sent), sent[0])
	}
	if run.code != 0 || len(report.Requests) != 1 || !report.Requests[0].CodeCheck.Useful {
		t.Fatalf("exit %d; want request 9 asked of ABC-1863's agent, dry\nstdout %s\nstderr %s", run.code, run.stdout, run.stderr)
	}
}

// TestARecordedReplyLandsOnlyOnTheQuestionItAnswers fails if a recorded
// reply is delivered to the Concierge as the answer to any replayed question
// but the one it answers (the newest asked of its sender, else of its issue),
// or if a reply with no replayed question is delivered at all, or not
// reported unused.
func TestARecordedReplyLandsOnlyOnTheQuestionItAnswers(t *testing.T) {
	hub, hubURL := startReplayHub(t)
	configPath := replayUnit(t, startReplayDispatch(t), hubURL)
	at := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	const id = "20261130100000"
	session := writeSessionExport(t, id, []transcribe.Segment{
		{Speaker: 1, Text: "Wispr, ask the agent on ABC-12 whether the tap is merged.", StartTime: 5, EndTime: 8, Timestamp: at},
		{Speaker: 2, Text: "Wispr, ask the agent on DEF-34 whether the build passed.", StartTime: 13, EndTime: 16, Timestamp: at.Add(8 * time.Second)},
	})
	replyAt := at.Add(14 * time.Second)
	corpus := writeJSON(t, "corpus.json", map[string]any{
		"requests": []any{
			withOutcomes(map[string]any{"id": "1", "session": id, "from": at.Add(-3 * time.Second), "to": at, "said": "ask ABC-12"},
				map[string]any{"act": "ask_agent", "target": map[string]any{"issue": "ABC-12"}}),
			withOutcomes(map[string]any{"id": "2", "session": id, "from": at.Add(5 * time.Second), "to": at.Add(8 * time.Second), "said": "ask DEF-34"},
				map[string]any{"act": "ask_agent", "target": map[string]any{"issue": "DEF-34"}}),
		},
		"replies": []any{
			// The older question's sender: its own question, not the newest.
			map[string]any{"session": id, "at": replyAt, "issue": "ABC-12", "from": "agent-7", "text": "Yes, PR 80 merged the tap."},
			// A sender no replayed question went to: its issue's question.
			map[string]any{"session": id, "at": replyAt, "issue": "DEF-34", "from": "agent-old", "text": "The build passed on Friday."},
			// No replayed question asked it.
			map[string]any{"session": id, "at": replyAt, "issue": "GHI-56", "from": "agent-9", "text": "Nothing to report."},
			// Long after the session's tail: late, and the last request's.
			map[string]any{"session": id, "at": at.Add(10 * time.Minute), "issue": "DEF-34", "from": "agent-8", "text": "Late news."},
		},
	})
	report, run := runReplayJSON(t, configPath, "--session", session, "--corpus", corpus)
	if sent := hub.sent(); len(sent) != 0 {
		t.Fatalf("the replay sent %d Envoy messages through the hub; the first: %s", len(sent), sent[0])
	}
	if run.code != 0 {
		t.Fatalf("exit %d, stderr %q", run.code, run.stderr)
	}
	answers := map[string]string{}
	taskOf := map[string]string{}
	for _, task := range report.Tasks {
		answers[task.IssueKey] += task.AnswerWritten
		taskOf[task.IssueKey] = task.ID
	}
	if answers["ABC-12"] != "Yes, PR 80 merged the tap." || answers["DEF-34"] != "The build passed on Friday." || len(answers) != 2 {
		t.Fatalf("the ledger's answers by issue are %q, want each recorded reply on its own question's task\nstdout %s\nstderr %s", answers, run.stdout, run.stderr)
	}
	byIssue := map[string]int{}
	for i, r := range report.Replies {
		if r.Text != "Late news." {
			byIssue[r.Issue] = i
		}
	}
	if r := report.Replies[byIssue["ABC-12"]]; !r.Delivered || r.Task != taskOf["ABC-12"] || r.AsFrom != "agent-7" || r.ReplayedAt == "" || r.Text != "Yes, PR 80 merged the tap." {
		t.Errorf("the ABC-12 reply: %+v, want delivered from agent-7 to task %s, with when it was replayed and its text", r, taskOf["ABC-12"])
	}
	if r := report.Replies[byIssue["DEF-34"]]; !r.Delivered || r.Task != taskOf["DEF-34"] || r.AsFrom != "agent-8" || r.How != "issue" {
		t.Errorf("the DEF-34 reply: %+v, want delivered by its issue, as from agent-8, the session its question went to, to task %s", r, taskOf["DEF-34"])
	}
	if r := report.Replies[byIssue["GHI-56"]]; r.Delivered || !strings.Contains(r.Why, "no replayed question") {
		t.Errorf("the GHI-56 reply: %+v, want not delivered, reported as answering no replayed question", r)
	}
	if len(report.Requests) != 2 || !slices.ContainsFunc(report.Requests[1].Held.Unused, func(r reportReply) bool {
		return r.Text == "Late news." && !r.Delivered && strings.Contains(r.Why, "tail")
	}) {
		t.Errorf("the late reply is not among request 2's unused answers as one that came after the tail: %+v", report.Requests)
	}
}

// askOf is a corpus request of session S1, from from to to, that accepts an
// ask_agent to agent-7.
func askOf(id string, from, to time.Time) *corpusRequest {
	return &corpusRequest{ID: id, Session: "S1", From: from, To: to, Outcomes: []corpusOutcome{{Act: "ask_agent", Target: &corpusTarget{Session: "agent-7"}}}}
}

// spansOf plays nothing: it lays the segments' plan on a replay that starts
// an hour after base, and returns it and each request's span.
func spansOf(t *testing.T, segments []transcribe.Segment, maxGap time.Duration, base time.Time, requests ...*corpusRequest) (*replayPlan, map[*corpusRequest][2]time.Time) {
	t.Helper()
	owned, unknown, err := ownSegments(requests, []*replaySession{{ID: "S1", Segments: segments}})
	if err != nil || unknown != "" {
		t.Fatalf("ownership: %v, %q", err, unknown)
	}
	p := newReplayPlan(segments, nil, maxGap, replayTail)
	p.start = base.Add(time.Hour)
	return p, requestSpans(requests, owned, map[string]*replayPlan{"S1": p})
}

// TestARequestOwnsItsSegmentsNotAStoredInstant fails if a request's span
// begins anywhere but at the first result of the first segment it owns, the
// first stored from its from to its to: an acknowledgement and an act that
// come while it is said then fall outside it, as they did when a stored
// instant shared by a flush mapped to the flush's last final.
func TestARequestOwnsItsSegmentsNotAStoredInstant(t *testing.T) {
	base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name string
		last time.Time
	}{
		{"control: each stored apart", base.Add(8 * time.Second)},
		{"the last two stored together", base.Add(6 * time.Second)},
	} {
		t.Run(c.name, func(t *testing.T) {
			segments := []transcribe.Segment{
				{Text: "Earlier.", StartTime: 10, EndTime: 11, Timestamp: base.Add(time.Second)},
				{Text: "Wispr, ask about the tap.", StartTime: 12, EndTime: 13, Timestamp: base.Add(6 * time.Second)},
				{Text: "Other discussion.", StartTime: 14, EndTime: 15, Timestamp: c.last},
			}
			req := askOf("1", base.Add(6*time.Second), base.Add(6*time.Second))
			p, spans := spansOf(t, segments, 0, base, req)
			span := spans[req]
			if !span[0].Equal(p.resultAt(1)) {
				t.Fatalf("the span begins %v into the replay, want %v, the first result of the request's first segment", span[0].Sub(p.start), p.resultAt(1).Sub(p.start))
			}
			// While the words are said: after the first interim, before the final.
			during := p.resultAt(1).Add(200 * time.Millisecond)
			run := &requestRun{from: span[0], to: span[1], sends: []envoySend{{At: during, Target: "agent-7", EventID: "dry-1"}}}
			if got := codeCheck(req, run); !got.Useful {
				t.Errorf("an act while the request was said is not its: %s", got.Why)
			}
			req.Outcomes = []corpusOutcome{{SayNothing: true}}
			run.spoken = []spokenText{{At: during, Played: during, Whole: true, Text: "Reading the record."}}
			if got := codeCheck(req, run); got.Useful {
				t.Errorf("say_nothing held although Wispr spoke while the request was said: %s", got.Why)
			}
		})
	}
}

// TestTwoRequestsOpeningOnOneSegmentAreRefused fails if two requests of one
// session whose first owned segment is the same are both scored, which would
// let one act serve both, or if the refusal does not name them. The control,
// requests that open on segments of their own, is taken.
func TestTwoRequestsOpeningOnOneSegmentAreRefused(t *testing.T) {
	base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	session := &replaySession{ID: "S1", Segments: []transcribe.Segment{
		{Text: "Wispr, ask about the tap.", StartTime: 1, EndTime: 2, Timestamp: base},
		{Text: "And the build.", StartTime: 3, EndTime: 4, Timestamp: base.Add(2 * time.Second)},
	}}
	first, same := askOf("first-request", base, base), askOf("second-request", base, base.Add(2*time.Second))
	if _, _, err := ownSegments([]*corpusRequest{first, same}, []*replaySession{session}); err == nil || !strings.Contains(err.Error(), "first-request") || !strings.Contains(err.Error(), "second-request") {
		t.Errorf("two requests opening on segment 0: %v, want a refusal naming both", err)
	}
	apart := askOf("second-request", base.Add(time.Second), base.Add(2*time.Second))
	if _, _, err := ownSegments([]*corpusRequest{first, apart}, []*replaySession{session}); err != nil {
		t.Errorf("the control, requests opening on segments of their own, was refused: %v", err)
	}
	configPath := firstAudioUnit(t, "")
	export := writeSessionExport(t, "S1", session.Segments)
	corpus := writeJSON(t, "corpus.json", map[string]any{"requests": []any{
		withOutcomes(map[string]any{"id": "first-request", "session": "S1", "from": base, "to": base, "said": "ask"}, map[string]any{"answer": true}),
		withOutcomes(map[string]any{"id": "second-request", "session": "S1", "from": base, "to": base.Add(2 * time.Second), "said": "ask"}, map[string]any{"answer": true}),
	}})
	var stdout, stderr cliOutput
	if code := runVoiceReplay(t.Context(), []string{"--session", export, "--corpus", corpus, "--dry-run-acts"}, configPath, nil, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "second-request") {
		t.Errorf("exit %d, stderr %q; want exit 2 naming the requests", code, stderr.String())
	}
}

// TestTheDeadlineShortensWithTheGaps fails if a request's 60 s deadline is
// added to its mapped end rather than mapped itself: with --max-gap, an act
// 120 s of the recording after the request then lands inside it. The
// control, an act 2 s into the request on the replay's clock, is its, with
// and without --max-gap.
func TestTheDeadlineShortensWithTheGaps(t *testing.T) {
	base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	segments := []transcribe.Segment{
		{Text: "Wispr, ask about the tap.", StartTime: 1, EndTime: 2, Timestamp: base},
		{Text: "A later discussion.", StartTime: 121, EndTime: 122, Timestamp: base.Add(120 * time.Second)},
	}
	for _, gap := range []time.Duration{0, 5 * time.Second} {
		t.Run(gap.String(), func(t *testing.T) {
			req := askOf("1", base.Add(-time.Second), base)
			p, spans := spansOf(t, segments, gap, base, req)
			span := spans[req]
			late := p.wall(base.Add(120 * time.Second))
			if got := codeCheck(req, &requestRun{from: span[0], to: span[1], sends: []envoySend{{At: late, Target: "agent-7"}}}); got.Useful {
				t.Errorf("an act 120 s of the recording after the request is its; the span ends %v into the replay, the act %v", span[1].Sub(p.start), late.Sub(p.start))
			}
			soon := p.resultAt(0).Add(2 * time.Second)
			if got := codeCheck(req, &requestRun{from: span[0], to: span[1], sends: []envoySend{{At: soon, Target: "agent-7"}}}); !got.Useful {
				t.Errorf("the control, an act 2 s into the request, is not its: %s", got.Why)
			}
		})
	}
}

// TestAClockJumpMarksItsRequestUncertain fails if a request whose span holds
// a rise of the clock's base, which the stored times cannot tell from a
// pause, is not marked clock uncertain; the control, a request after it, is
// not.
func TestAClockJumpMarksItsRequestUncertain(t *testing.T) {
	base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	segments := []transcribe.Segment{
		{Text: "Early.", StartTime: 1, EndTime: 2, Timestamp: base.Add(2 * time.Second)},
		{Text: "Middle.", StartTime: 61, EndTime: 62, Timestamp: base.Add(92 * time.Second)},
		{Text: "Late.", StartTime: 122, EndTime: 123, Timestamp: base.Add(153 * time.Second)},
	}
	across := askOf("across", base.Add(2*time.Second), base.Add(92*time.Second))
	after := askOf("after", base.Add(153*time.Second), base.Add(153*time.Second))
	p, spans := spansOf(t, segments, 0, base, across, after)
	if len(p.jumps) != 1 {
		t.Fatalf("clock jumps %+v, want one", p.jumps)
	}
	if !p.uncertain(spans[across]) {
		t.Error("the request across the jump is not clock uncertain")
	}
	if p.uncertain(spans[after]) {
		t.Error("the control, a request after the jump, is clock uncertain")
	}
}

// speakerOutput is a speaker's voice input as voice A writes to it.
type speakerOutput struct{ s voice.Speaker }

func (o speakerOutput) Begin() voice.Playback { return o.s.Begin(audio.InputVoice, nil) }

// TestOnlyAPlayedTextCounts fails if a text voice A synthesised but the
// speaker never played counts as spoken, if a text that played whole is not
// counted, or if one an interrupt cut is not marked cut.
func TestOnlyAPlayedTextCounts(t *testing.T) {
	// speak opens voice A over the silent engine and a tagging speaker on out,
	// and says text.
	speak := func(t *testing.T, out *audio.Output, text string) (*replayLog, *taggingSpeaker, voice.Session, context.CancelFunc, chan error) {
		t.Helper()
		log := &replayLog{}
		speaker := newTaggingSpeaker(out, log)
		ctx, cancel := context.WithCancel(t.Context())
		session, err := voicetts.New(&silentEngine{log: log}).Open(ctx, &voice.Exchange{Out: speakerOutput{speaker}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cancel(); _ = session.Close() })
		said := make(chan error, 1)
		go func() { said <- session.Say(ctx, text, voice.Answer) }()
		return log, speaker, session, cancel, said
	}
	paced := func(t *testing.T) *audio.Output {
		out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
			return pacedSilence{rate: replaySpeakerRate}, replaySpeakerRate, nil
		}})
		t.Cleanup(func() { _ = out.Close() })
		return out
	}
	score := func(t *testing.T, log *replayLog, from time.Time) (answer, silence bool, s spokenText) {
		t.Helper()
		spoken := log.snapshot().spoken
		if len(spoken) != 1 {
			t.Fatalf("%d texts kept, want one", len(spoken))
		}
		run := &requestRun{from: from, to: time.Now().Add(time.Second), spoken: spoken}
		return codeCheck(&corpusRequest{Outcomes: []corpusOutcome{{Answer: true}}}, run).Useful,
			codeCheck(&corpusRequest{Outcomes: []corpusOutcome{{SayNothing: true}}}, run).Useful, spoken[0]
	}
	t.Run("synthesised, never played", func(t *testing.T) {
		release := make(chan struct{})
		out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
			<-release
			return nil, 0, errors.New("the test's device never opens")
		}})
		t.Cleanup(func() { _ = out.Close() })
		t.Cleanup(func() { close(release) })
		from := time.Now()
		log, speaker, _, cancel, said := speak(t, out, "The tap is ready.")
		time.Sleep(500 * time.Millisecond) // synthesis takes no time; the device never opens
		cancel()
		// The first frame was queued, or the cancel stopped the Say: either way
		// nothing played.
		if err := <-said; err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("Say: %v", err)
		}
		speaker.poll(time.Now())
		answer, silence, s := score(t, log, from)
		if !s.Played.IsZero() || answer || !silence {
			t.Errorf("a text that played no frame: played %v, answer useful %v, say_nothing useful %v; want unplayed, not an answer, silence", s.Played, answer, silence)
		}
	})
	t.Run("control: played whole", func(t *testing.T) {
		from := time.Now()
		log, speaker, session, _, said := speak(t, paced(t), "Yes.")
		if err := <-said; err != nil {
			t.Fatal(err)
		}
		if err := session.(voice.SpeechWaiter).WaitSpoken(t.Context()); err != nil {
			t.Fatal(err)
		}
		speaker.poll(time.Now())
		answer, silence, s := score(t, log, from)
		if s.Played.IsZero() || !s.Whole || !answer || silence {
			t.Errorf("a text that played whole: played %v, whole %v, answer useful %v, say_nothing useful %v", s.Played, s.Whole, answer, silence)
		}
	})
	t.Run("cut", func(t *testing.T) {
		out := paced(t)
		log, speaker, session, _, _ := speak(t, out, strings.Repeat("word ", 20))
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			speaker.poll(time.Now())
			if spoken := log.snapshot().spoken; len(spoken) == 1 && !spoken[0].Played.IsZero() {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		session.Interrupt()
		out.Cancel(audio.InputVoice)
		time.Sleep(200 * time.Millisecond)
		speaker.poll(time.Now())
		s := log.snapshot().spoken[0]
		if s.Played.IsZero() || s.Whole {
			t.Errorf("a text an interrupt cut: played %v, whole %v; want played and cut", s.Played, s.Whole)
		}
	})
}

// routeRig is a rig of a ledger and the dry sends a replay made, for the
// routing of a recorded reply.
func routeRig(t *testing.T, at time.Time, tasks []storage.VoiceTask, sends []envoySend) *replayRig {
	t.Helper()
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.CreateSession("S1", at); err != nil {
		t.Fatal(err)
	}
	for i := range tasks {
		tasks[i].SessionID, tasks[i].AskedAt = "S1", at
		if err := store.CreateVoiceTask(&tasks[i]); err != nil {
			t.Fatal(err)
		}
	}
	for i := range sends {
		sends[i].Recording = "S1" // each was sent while S1 played
	}
	return &replayRig{store: store, log: &replayLog{sends: sends}}
}

// TestAReplyFindsItsQuestionByIssueAndSender fails if a recorded reply is
// routed to another question than the one it answers: the newest to its
// sender about its issue; else the one question to its sender; else the one
// session asked about its issue. Two candidates of one rank are ambiguous,
// and the reply goes nowhere.
func TestAReplyFindsItsQuestionByIssueAndSender(t *testing.T) {
	at := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	task := func(id, issue, holder string) storage.VoiceTask {
		return storage.VoiceTask{ID: id, IssueKey: issue, Holder: "session:" + holder}
	}
	send := func(id, target string, s int) envoySend {
		return envoySend{At: at.Add(time.Duration(s) * time.Second), Target: target, EventID: id}
	}
	for _, c := range []struct {
		name  string
		tasks []storage.VoiceTask
		sends []envoySend
		from  string
		want  string // the event it goes to, "" for none
	}{
		{"two issues, one holder", []storage.VoiceTask{task("dry-old", "ABC-12", "agent-7"), task("dry-new", "DEF-34", "agent-7")},
			[]envoySend{send("dry-old", "agent-7", 0), send("dry-new", "agent-7", 1)}, "agent-7", "dry-old"},
		{"control: two holders", []storage.VoiceTask{task("dry-old", "ABC-12", "agent-7"), task("dry-new", "DEF-34", "agent-8")},
			[]envoySend{send("dry-old", "agent-7", 0), send("dry-new", "agent-8", 1)}, "agent-7", "dry-old"},
		{"one question to its sender, of another issue", []storage.VoiceTask{task("dry-1", "DEF-34", "agent-7")},
			[]envoySend{send("dry-1", "agent-7", 0)}, "agent-7", "dry-1"},
		{"two questions to its sender, neither of its issue", []storage.VoiceTask{task("dry-1", "DEF-34", "agent-7"), task("dry-2", "GHI-56", "agent-7")},
			[]envoySend{send("dry-1", "agent-7", 0), send("dry-2", "agent-7", 1)}, "agent-7", ""},
		{"its issue asked of one other session", []storage.VoiceTask{task("dry-1", "ABC-12", "agent-8")},
			[]envoySend{send("dry-1", "agent-8", 0)}, "agent-old", "dry-1"},
		{"its issue asked of two other sessions", []storage.VoiceTask{task("dry-1", "ABC-12", "agent-8"), task("dry-2", "ABC-12", "agent-9")},
			[]envoySend{send("dry-1", "agent-8", 0), send("dry-2", "agent-9", 1)}, "agent-old", ""},
		{"a notice to its sender is no question", []storage.VoiceTask{task("dry-1", "ABC-12", "agent-8")},
			[]envoySend{send("dry-1", "agent-8", 0), {At: at.Add(time.Second), Target: "agent-7", EventID: "dry-notice", Reply: envoy.ReplyNone}}, "agent-7", "dry-1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			rig := routeRig(t, at, c.tasks, c.sends)
			reply := &corpusReply{Session: "S1", At: at.Add(5 * time.Second), Issue: "ABC-12", From: c.from, Text: "The tap is ready."}
			got := rig.questionFor("S1", reply, at.Add(5*time.Second))
			if got.send.EventID != c.want || (c.want == "") != (got.how == "") {
				t.Errorf("routed to %q by %q (%s), want %q", got.send.EventID, got.how, got.why, c.want)
			}
			if c.want == "" && !strings.Contains(got.why, "ambiguous") {
				t.Errorf("an unrouted reply says %q, want why it is ambiguous", got.why)
			}
		})
	}
}

// TestAnUnkeyedQuestionHoldsTheRouteUnlessAnotherSessionsSentIt fails if an
// unkeyed question sent before a reply lets a route be chosen, whether its
// recorder session is the reply's or unknown, or if one another recorder
// session sent holds the reply's route: its task can never be the reply's.
func TestAnUnkeyedQuestionHoldsTheRouteUnlessAnotherSessionsSentIt(t *testing.T) {
	at := time.Now()
	for _, c := range []struct {
		recording string
		pending   bool
	}{{"S1", true}, {"", true}, {"S2", false}} {
		t.Run(fmt.Sprintf("sent while %q played", c.recording), func(t *testing.T) {
			rig := routeRig(t, at, []storage.VoiceTask{{ID: "dry-old", IssueKey: "ABC-12", Holder: "session:agent-7"}},
				[]envoySend{{At: at.Add(-time.Second), Target: "agent-7", EventID: "dry-old"}, {At: at, Target: "agent-7", EventID: "dry-unkeyed"}})
			rig.log.sends[1].Recording = c.recording
			route := rig.questionFor("S1", &corpusReply{Session: "S1", Issue: "ABC-12", From: "agent-7", Text: "Yes."}, at.Add(time.Second))
			if route.pending != c.pending || (!c.pending && route.send.EventID != "dry-old") {
				t.Errorf("route %+v; want pending %v, else dry-old", route, c.pending)
			}
		})
	}
}

// TestAReplyBeforeTheRekeyFindsItsQuestion fails if a recorded reply that
// arrives while its question's task still holds its local id, before the
// Concierge keys it by the send's event, is dropped rather than routed once
// the rekey lands. The control, a reply with no question in flight, gives up
// at once.
func TestAReplyBeforeTheRekeyFindsItsQuestion(t *testing.T) {
	at := time.Now()
	rig := routeRig(t, at, []storage.VoiceTask{{ID: "local-new", IssueKey: "ABC-12", Holder: "session:agent-7"}}, []envoySend{{At: at, Target: "agent-7", EventID: "dry-new"}})
	reply := &corpusReply{Session: "S1", At: at, Issue: "ABC-12", From: "agent-7", Text: "The tap is ready."}
	go func() {
		time.Sleep(200 * time.Millisecond)
		_ = rig.store.RekeyVoiceTask("local-new", "dry-new")
	}()
	if got := rig.routeReply(t.Context(), "S1", reply, at.Add(time.Second)); got.send.EventID != "dry-new" {
		t.Errorf("a reply before the rekey routed to %q (%s), want dry-new once the rekey landed", got.send.EventID, got.why)
	}
	idle := routeRig(t, at, nil, nil)
	started := time.Now()
	if got := idle.routeReply(t.Context(), "S1", reply, at.Add(time.Second)); got.how != "" || time.Since(started) > time.Second {
		t.Errorf("the control, a reply with no question in flight, routed to %q after %v; want none at once", got.send.EventID, time.Since(started))
	}
}

// TestANoticeIsNoTell fails if a send that asks no reply, which the
// Concierge sends only to end, replace or cancel a question, counts as an
// act: a tell_agent, or an ask_agent. The controls: a notice that takes a
// reply is a tell_agent, a question is an ask_agent, and a publish to a role
// reaches that role.
func TestANoticeIsNoTell(t *testing.T) {
	now := time.Now()
	notice := envoySend{At: now, Target: "agent-7", Reply: envoy.ReplyNone, InReplyTo: "old-question", Text: "Please do not answer my question about ABC-12: a newer question replaces it."}
	run := &requestRun{from: now.Add(-time.Second), to: now.Add(time.Second), sends: []envoySend{notice}}
	tell := &corpusRequest{Outcomes: []corpusOutcome{{Act: "tell_agent", Target: &corpusTarget{Issue: "ABC-12"}}}}
	if got := codeCheck(tell, run); got.Useful || !strings.Contains(got.Why, "notice to agent-7") {
		t.Errorf("a notice passed as the requested tell_agent, or the check did not name it: %+v", got)
	}
	ask := &corpusRequest{Outcomes: []corpusOutcome{{Act: "ask_agent", Target: &corpusTarget{Session: "agent-7"}}}}
	if got := codeCheck(ask, run); got.Useful {
		t.Errorf("a notice passed as an ask_agent: %s", got.Why)
	}
	run.sends = []envoySend{{At: now, Target: "agent-7", EventID: "dry-2", Reply: envoy.ReplyOptional, Text: "Notice about ABC-12: the notes are in its spec."}}
	if got := codeCheck(tell, run); !got.Useful {
		t.Errorf("the control, a notice that takes a reply about ABC-12, is no tell_agent: %s", got.Why)
	}
	run.sends = []envoySend{{At: now, Target: "agent-7", EventID: "dry-1", Text: "Question about ABC-12: is it merged?"}}
	if got := codeCheck(ask, run); !got.Useful {
		t.Errorf("the control, a question to agent-7, is no ask_agent: %s", got.Why)
	}
	role := &corpusRequest{Outcomes: []corpusOutcome{{Act: "tell_agent", Target: &corpusTarget{Role: "abc-controller"}}}}
	run.sends = []envoySend{{At: now, Target: "ctl-1", Role: "abc-controller", EventID: "dry-3", Reply: envoy.ReplyOptional, Text: "Notice: the room wants an issue for the budget."}}
	if got := codeCheck(role, run); !got.Useful {
		t.Errorf("a notice published to the role is no tell_agent to it: %s", got.Why)
	}
	run.sends[0].Role = "other-role"
	if got := codeCheck(role, run); got.Useful {
		t.Errorf("a notice to another role passed: %s", got.Why)
	}
}

// TestAnIssueKeyMatchesWhole fails if an act about ABC-123 passes for one
// about ABC-12, or if the message text overrules the ledger's issue; with no
// issue in the ledger, the text's whole keys decide.
func TestAnIssueKeyMatchesWhole(t *testing.T) {
	now := time.Now()
	req := &corpusRequest{Outcomes: []corpusOutcome{{Act: "ask_agent", Target: &corpusTarget{Issue: "ABC-12"}}}}
	for _, c := range []struct {
		name, ledger, text string
		useful             bool
	}{
		{"ledger and text name ABC-123", "ABC-123", "Question about ABC-123: is it merged?", false},
		{"control: ledger and text name ABC-12", "ABC-12", "Question about ABC-12: is it merged?", true},
		{"the ledger names ABC-12, the text ABC-123", "ABC-12", "Question about ABC-123: is it merged?", true},
		{"the ledger names ABC-123, the text ABC-12", "ABC-123", "Question about ABC-12: is it merged?", false},
		{"no ledger issue, the text ABC-12", "", "Question: is ABC-12 merged?", true},
		{"no ledger issue, the text ABC-123", "", "Question: is ABC-123 merged?", false},
	} {
		run := &requestRun{from: now.Add(-time.Second), to: now.Add(time.Second),
			sends: []envoySend{{At: now, Target: "agent-7", EventID: "dry-1", Text: c.text}},
			tasks: []storage.VoiceTask{{ID: "dry-1", IssueKey: c.ledger}}}
		if got := codeCheck(req, run); got.Useful != c.useful {
			t.Errorf("%s: useful %v (%s), want %v", c.name, got.Useful, got.Why, c.useful)
		}
	}
}

// TestAnUnreadRequestIsUnknown fails if a request of a session that played
// no segment is scored, as another session's segments made it look silent.
func TestAnUnreadRequestIsUnknown(t *testing.T) {
	configPath := firstAudioUnit(t, "")
	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	empty := writeSessionExport(t, "empty", nil)
	other := writeSessionExport(t, "other", []transcribe.Segment{{Text: "Background conversation.", StartTime: 1, EndTime: 2, Timestamp: now}})
	corpus := writeJSON(t, "corpus.json", map[string]any{"requests": []any{withOutcomes(
		map[string]any{"id": "1", "session": "empty", "from": now.Add(-time.Second), "to": now, "said": "Say nothing."},
		map[string]any{"say_nothing": true})}})
	var stdout, stderr cliOutput
	code := runVoiceReplay(t.Context(), []string{"--session", empty, "--session", other, "--corpus", corpus, "--dry-run-acts"}, configPath,
		&replayDeps{clock: &testClock{now: now}, tail: time.Millisecond, generator: replayGenerator{text: "Unused."}}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stdout.String(), "UNKNOWN") {
		t.Errorf("exit %d, stdout %q; want UNKNOWN and exit 1 for a request whose session played nothing", code, stdout.String())
	}
}

// TestNoEnvoyURLSetsNoAgents fails if a replay with no concierge.envoy_url
// gives the Concierge agents to ask, as the unit with none gives it none, or
// if the report does not say Envoy is not configured.
func TestNoEnvoyURLSetsNoAgents(t *testing.T) {
	configPath := replayUnit(t, startReplayDispatch(t), "")
	session, corpus := dryRunSession(t)
	report, run := runReplayJSON(t, configPath, "--session", session, "--corpus", corpus)
	if len(report.Requests) != 1 || report.Header.Envoy != "none configured" {
		t.Fatalf("header Envoy %q, %d requests; want none configured\nstdout %s\nstderr %s", report.Header.Envoy, len(report.Requests), run.stdout, run.stderr)
	}
	if req := report.Requests[0]; slices.ContainsFunc(req.Envoy, func(c reportEnvoy) bool { return c.Call == "send" }) || req.CodeCheck.Useful {
		t.Errorf("with no Envoy, the replay recorded a send %+v, or found the ask useful: %+v", req.Envoy, req.CodeCheck)
	}
}

// replayPasswords are the passwords the credential tests hide: of 1, 3 and
// 22 characters, the last with a quotation mark, a backslash and a percent
// sign.
var replayPasswords = []string{"q", "xy7", "ca\"na\\ry%2-synthetic.x"}

// passwordForms is every form in which output could carry password, by the
// standard library's own encoders: as written, Go-quoted (%q) and quoted to
// ASCII, JSON-escaped with and without its HTML escapes, and URL-encoded as
// a query, a path and user information; each without its quotes.
func passwordForms(t *testing.T, password string) []string {
	t.Helper()
	unquote := func(s string) string { return s[1 : len(s)-1] }
	escaped, err := json.Marshal(password)
	if err != nil {
		t.Fatal(err)
	}
	var plain bytes.Buffer
	encoder := json.NewEncoder(&plain)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(password); err != nil {
		t.Fatal(err)
	}
	return []string{
		password,
		unquote(strconv.Quote(password)),
		unquote(strconv.QuoteToASCII(password)),
		unquote(string(escaped)),
		unquote(strings.TrimSpace(plain.String())),
		url.QueryEscape(password),
		url.PathEscape(password),
		strings.TrimPrefix(url.UserPassword("u", password).String(), "u:"),
	}
}

// credentialedURL is a URL whose user information is probe-user and
// password, its host malformed so that url.Parse refuses it: password as
// written, or URL-encoded. It is built at run time, so no credentialed URL
// stands in the source.
func credentialedURL(password string, encoded bool) string {
	if encoded {
		return (&url.URL{Scheme: "http", User: url.UserPassword("probe-user", password), Host: "[invalid"}).String()
	}
	return "http://" + "probe-user" + ":" + password + "@" + "[invalid"
}

// addJudgeProvider adds to the unit's config at configPath the provider
// judge-local, an OpenAI API at endpoint whose key is in the environment.
func addJudgeProvider(t *testing.T, configPath, endpoint string) {
	t.Helper()
	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	provider := fmt.Sprintf("providers:\n  judge-local: {api: openai, url: %s, auth: {kind: api_key, env: REPLAY_TEST_JUDGE_KEY}}\n", strconv.Quote(endpoint))
	if !bytes.Contains(raw, []byte("providers:\n")) {
		t.Fatalf("the unit's config has no providers to add to:\n%s", raw)
	}
	if err := os.WriteFile(configPath, bytes.Replace(raw, []byte("providers:\n"), []byte(provider), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REPLAY_TEST_JUDGE_KEY", "synthetic-judge-key")
}

// TestTheRedactorTakesEveryFormOfAPassword fails if a configured URL's
// password of 1, 3 or 22 characters, as written or URL-encoded in the URL,
// survives redaction in any form a library could print it in, or if the
// marker that replaces it carries it. The control, a text with no password,
// is left as it is.
func TestTheRedactorTakesEveryFormOfAPassword(t *testing.T) {
	for _, password := range replayPasswords {
		for _, encoded := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d chars, encoded %v", len(password), encoded), func(t *testing.T) {
				cfg := &config.Config{}
				cfg.Concierge.EnvoyURL = credentialedURL(password, encoded)
				r := newRedactor(cfg)
				forms := passwordForms(t, password)
				for _, form := range forms {
					got := r.redact("refused " + strconv.Quote(form) + ": " + form + ".")
					for _, f := range forms {
						if strings.Contains(got, f) {
							t.Errorf("the form %q survives in %q", f, got)
						}
					}
				}
				const control = "Wispr was handed one turn."
				if got := r.redact(control); got != control {
					t.Errorf("a text with no password became %q", got)
				}
			})
		}
	}
}

// TestACredentialInAURLIsPrintedNowhere fails if any form of a configured
// endpoint's password (1, 3 or 22 characters, the last with a quotation
// mark, a backslash and a percent sign), or its user name, reaches the
// replay's output when the endpoint is malformed, so that a library's
// refusal would quote it whole; or if the refusal does not name the
// endpoint's field.
func TestACredentialInAURLIsPrintedNowhere(t *testing.T) {
	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	session := writeSessionExport(t, "S1", []transcribe.Segment{{Text: "Wispr, check the tap.", StartTime: 1, EndTime: 2, Timestamp: now}})
	corpus := writeJSON(t, "corpus.json", map[string]any{"requests": []any{withOutcomes(
		map[string]any{"id": "1", "session": "S1", "from": now.Add(-time.Second), "to": now, "said": "Check the tap."},
		map[string]any{"answer": true})}})
	for _, field := range []string{"concierge.envoy_url", "concierge.dispatch_url", "providers.judge-local.url", "providers.openai.url"} {
		for _, password := range replayPasswords {
			for _, encoded := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, %d chars, encoded %v", field, len(password), encoded), func(t *testing.T) {
					configPath := firstAudioUnit(t, "")
					t.Setenv("GHOST_WISPR_DISPATCH_TOKEN", replayToken)
					endpoint := credentialedURL(password, encoded)
					args := []string{"--session", session, "--corpus", corpus, "--dry-run-acts"}
					switch field {
					case "concierge.envoy_url":
						t.Setenv("GHOST_WISPR_CONCIERGE_ENVOY_URL", endpoint)
					case "concierge.dispatch_url":
						t.Setenv("GHOST_WISPR_CONCIERGE_DISPATCH_URL", endpoint)
					case "providers.openai.url":
						// Voice B's provider, which the replay dials with voice.engine gptlive.
						configPath = firstAudioUnit(t, "voice:\n  engine: gptlive\n  gptlive: {model: openai/gpt-live-1}\n")
						raw, err := os.ReadFile(configPath)
						if err != nil {
							t.Fatal(err)
						}
						provider := fmt.Sprintf("providers:\n  openai: {api: openai, url: %s, auth: {kind: api_key, env: REPLAY_TEST_OPENAI_KEY}}\n", strconv.Quote(endpoint))
						if err := os.WriteFile(configPath, bytes.Replace(raw, []byte("providers:\n"), []byte(provider), 1), 0o600); err != nil {
							t.Fatal(err)
						}
						t.Setenv("REPLAY_TEST_OPENAI_KEY", "synthetic-openai-key")
					default:
						addJudgeProvider(t, configPath, endpoint)
						args = append(args, "--judge", "judge-local/gpt-test")
					}
					var stdout, stderr cliOutput
					code := runVoiceReplay(t.Context(), args, configPath,
						&replayDeps{clock: &testClock{now: now}, tail: time.Millisecond, generator: replayGenerator{text: "The tap is ready."}}, &stdout, &stderr)
					out := stdout.String() + stderr.String()
					for _, form := range passwordForms(t, password) {
						if strings.Contains(out, form) {
							t.Errorf("exit %d: the output carries the password's form %q:\nstdout %s\nstderr %s", code, form, stdout.String(), stderr.String())
						}
					}
					if strings.Contains(out, "probe-user") {
						t.Errorf("exit %d: the output carries the endpoint's user name: %s", code, out)
					}
					if code != 1 || !strings.Contains(stderr.String(), field) {
						t.Errorf("exit %d, stderr %q; want exit 1 naming %s", code, stderr.String(), field)
					}
				})
			}
		}
	}
}

// TestAFailedJudgeLeavesTheJudgmentIncomplete fails if a request whose
// judge failed, or gave no reason, counts as NOT USEFUL rather than as
// unjudged, or if such a run exits 0. The controls, a verdict with its
// reason either way, are marked by it.
func TestAFailedJudgeLeavesTheJudgmentIncomplete(t *testing.T) {
	code := verdict{Useful: true, Why: "a dry ask_agent"}
	for _, c := range []struct {
		judge *judgeReport
		want  string
	}{
		{&judgeReport{Error: "the model answered 503"}, resultJudgeFailed},
		{&judgeReport{verdict: verdict{Useful: true}}, resultJudgeFailed},
		{&judgeReport{verdict: verdict{Useful: false, Why: "It asked the wrong agent."}}, resultNotUseful},
		{&judgeReport{verdict: verdict{Useful: true, Why: "It asked the right agent."}}, resultUseful},
		{nil, resultUseful},
	} {
		if got := requestResult(code, c.judge); got != c.want {
			t.Errorf("judge %+v: %s, want %s", c.judge, got, c.want)
		}
	}
	doc := &replayDocument{}
	doc.count(&requestReport{Result: resultUseful})
	if got := doc.exitCode(-1); got != 0 {
		t.Errorf("a judged run exits %d, want 0", got)
	}
	doc.count(&requestReport{Result: resultJudgeFailed})
	if got := doc.exitCode(-1); got != 1 || doc.Summary.JudgeFailed != 1 || !strings.Contains(doc.Summary.Judgment, "incomplete") {
		t.Errorf("a run with a failed judgment exits %d, summary %+v; want 1 and incomplete", got, doc.Summary)
	}
}

// TestJoinedAgentsJoinAtTheirTime fails if an agent an export lists as
// joined is one before its join time on the replay's clock, or not one
// after it, or if a session that lists none is not said to have none given.
func TestJoinedAgentsJoinAtTheirTime(t *testing.T) {
	base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	segments := []transcribe.Segment{
		{Text: "Before.", StartTime: 1, EndTime: 2, Timestamp: base},
		{Text: "After.", StartTime: 61, EndTime: 62, Timestamp: base.Add(60 * time.Second)},
	}
	export := writeJSON(t, "session.json", map[string]any{
		"session":       map[string]any{"id": "S1", "status": "ended"},
		"segments":      segments,
		"joined_agents": []server.JoinedAgent{{Agent: "agent-7", IssueKey: "ABC-12", Title: "Tap worker", JoinedAt: base.Add(30 * time.Second)}},
	})
	session, err := loadReplaySession(export, "")
	if err != nil || len(session.Joined) != 1 {
		t.Fatalf("the export read as %+v (%v), want its joined agent", session, err)
	}
	p := newReplayPlan(segments, nil, 0, replayTail)
	p.start = base.Add(time.Hour)
	if got := joinedAt(p, session.Joined, p.wall(base.Add(29*time.Second))); len(got) != 0 {
		t.Errorf("before its join: %+v, want none", got)
	}
	if got := joinedAt(p, session.Joined, p.wall(base.Add(31*time.Second))); len(got) != 1 || got[0].SessionID != "agent-7" || got[0].IssueKey != "ABC-12" || got[0].Title != "Tap worker" {
		t.Errorf("after its join: %+v, want agent-7 on ABC-12", got)
	}
	doc := newReplayDocument(&replayOptions{}, &config.Config{}, []*replaySession{session, {ID: "S2"}}, true, replayTail)
	if len(doc.Header.Joined) != 2 || doc.Header.Joined[1].Agents != "none given" || doc.Header.Joined[0].Agents == "none given" {
		t.Errorf("the header's joined agents are %+v, want S1's one and S2's none given", doc.Header.Joined)
	}
}

// TestAReplyWaitsForItsNewestQuestionsKey fails if a recorded reply lands on
// an older question to its sender about its issue while the newest such
// question still waits for the Concierge to key its task by its event, or,
// when that key never comes, lands on any question. The control, a first
// question whose key comes late, gets its reply. Delivery is the real
// Concierge's, into its ledger.
func TestAReplyWaitsForItsNewestQuestionsKey(t *testing.T) {
	const answer = "The newer question's answer."
	for _, c := range []struct {
		name  string
		older bool
		keyed bool // the newest question's key comes, 150 ms after the reply
	}{
		{"control: a first question", false, true},
		{"an older question to the sender about the issue", true, true},
		{"an older question, and the newest never keyed", true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			at := time.Now()
			tasks := []storage.VoiceTask{{ID: "local-new", IssueKey: "ABC-12", Holder: "session:agent-7"}}
			sends := []envoySend{{At: at, Target: "agent-7", EventID: "dry-new"}}
			if c.older {
				tasks = append(tasks, storage.VoiceTask{ID: "dry-old", IssueKey: "ABC-12", Holder: "session:agent-7"})
				sends = append([]envoySend{{At: at.Add(-time.Second), Target: "agent-7", EventID: "dry-old"}}, sends...)
			}
			rig := routeRig(t, at, tasks, sends)
			conc, err := concierge.New(&concierge.Config{Store: rig.store, Generator: replayGenerator{text: "Unused."}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(conc.Stop)
			rig.deliver = conc.Deliver
			rekeyed := make(chan error, 1)
			go func() {
				if !c.keyed {
					rekeyed <- nil
					return
				}
				time.Sleep(150 * time.Millisecond)
				rekeyed <- rig.store.RekeyVoiceTask("local-new", "dry-new")
			}()
			rig.deliverReply(t.Context(), "S1", &corpusReply{Session: "S1", Issue: "ABC-12", From: "agent-7", Text: answer}, at.Add(time.Second))
			if err := <-rekeyed; err != nil {
				t.Fatal(err)
			}
			newestID := "local-new"
			if c.keyed {
				newestID = "dry-new"
			}
			newest, err := rig.store.VoiceTask(newestID)
			if err != nil {
				t.Fatal(err)
			}
			if c.older {
				older, err := rig.store.VoiceTask("dry-old")
				if err != nil {
					t.Fatal(err)
				}
				if older.AnswerWritten != "" {
					t.Errorf("the newest question's reply landed on the older question: %q", older.AnswerWritten)
				}
			}
			entry := rig.log.snapshot().replies[0]
			switch {
			case c.keyed && (newest.AnswerWritten != answer || !entry.Delivered || entry.Task != "dry-new"):
				t.Errorf("the newest task's answer is %q and the report %+v; want the reply delivered to dry-new", newest.AnswerWritten, entry)
			case !c.keyed && (entry.Delivered || newest.AnswerWritten != "" || !strings.Contains(entry.Why, "keyed")):
				t.Errorf("with the newest question never keyed, the report %+v and its task's answer %q; want it delivered nowhere, saying why", entry, newest.AnswerWritten)
			}
		})
	}
}

// TestAnActInAnotherSessionIsNotThisRequests fails if a request is credited
// with an act or a played text of another recorder session, also when its
// to runs past its own session's last segment, or with one of its own
// session after that session's replay ended. The controls, its own act and
// its own played text inside its span, are its.
func TestAnActInAnotherSessionIsNotThisRequests(t *testing.T) {
	base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	segments := []transcribe.Segment{{Text: "Wispr, ask the tap worker.", StartTime: 1, EndTime: 2, Timestamp: base.Add(2 * time.Second)}}
	sessions := []*replaySession{{ID: "S1", Segments: segments}, {ID: "S2", Segments: segments}}
	first := newReplayPlan(segments, nil, 0, replayTail)
	first.start, first.played = base.Add(time.Hour), 1
	second := newReplayPlan(segments, nil, 0, replayTail)
	second.start, second.played = first.start.Add(first.end()+time.Millisecond), 1
	inFirst := first.resultAt(0).Add(time.Second)
	afterFirst := first.start.Add(first.end() + 500*time.Microsecond)
	inSecond := second.resultAt(0).Add(time.Second)
	narrow, wide := base.Add(2*time.Second), base.Add(122*time.Second)
	ask := []corpusOutcome{{Act: "ask_agent", Target: &corpusTarget{Session: "agent-7"}}}
	answer := []corpusOutcome{{Answer: true}}
	send := func(recording string, at time.Time) *replayLog {
		return &replayLog{sends: []envoySend{{At: at, Target: "agent-7", EventID: "dry-1", Recording: recording}}}
	}
	spoke := func(recording string, at time.Time) *replayLog {
		return &replayLog{spoken: []spokenText{{At: at, Played: at, Whole: true, Text: "The tap is merged.", Recording: recording}}}
	}
	for _, c := range []struct {
		name     string
		to       time.Time
		outcomes []corpusOutcome
		log      *replayLog
		useful   bool
	}{
		{"control: its own act in its span", narrow, ask, send("S1", inFirst), true},
		{"control: its own played text in its span", narrow, answer, spoke("S1", inFirst), true},
		{"the next session's act, its to past its last segment", wide, ask, send("S2", inSecond), false},
		{"its own session's act after that session's replay ended", wide, ask, send("S1", afterFirst), false},
		{"another session's act inside its span", narrow, ask, send("S2", inFirst), false},
		{"another session's played text inside its span", narrow, answer, spoke("S2", inFirst), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			req := askOf("1", segments[0].Timestamp, c.to)
			req.Outcomes = c.outcomes
			owned, unknown, err := ownSegments([]*corpusRequest{req}, sessions)
			if err != nil || unknown != "" {
				t.Fatalf("ownership: %v, %q", err, unknown)
			}
			doc := newReplayDocument(&replayOptions{}, &config.Config{}, sessions, false, replayTail)
			doc.fill(t.Context(), []*corpusRequest{req}, owned, map[string]*replayPlan{"S1": first, "S2": second}, c.log, &ledgerOutcome{tasks: map[string][]storage.VoiceTask{}}, nil)
			if got := doc.Requests[0]; got.Useful != c.useful {
				t.Errorf("useful %v (%s), want %v", got.Useful, got.CodeCheck.Why, c.useful)
			}
		})
	}
}

// stallingOutput is a speaker's voice input whose writer, after its first
// frame, waits until the device has played that frame before it writes on:
// a writer descheduled while the device plays on. The speaker is polled
// then, as the rig's watcher would.
type stallingOutput struct{ speaker *taggingSpeaker }

func (o stallingOutput) Begin() voice.Playback {
	return &stallingWriter{Playback: o.speaker.Begin(audio.InputVoice, nil), speaker: o.speaker}
}

type stallingWriter struct {
	voice.Playback
	speaker *taggingSpeaker
	stalled bool
}

func (w *stallingWriter) Write(ctx context.Context, frame []byte, format audio.AudioFormat) error {
	if err := w.Playback.Write(ctx, frame, format); err != nil || w.stalled {
		return err
	}
	w.stalled = true
	written := samplesDuration(len(frame)/(2*format.Channels), format.SampleRate)
	played := w.Playback.(*taggedPlayback).played
	for deadline := time.Now().Add(2 * time.Second); played.Played() < written && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	w.speaker.poll(time.Now())
	return nil
}

// TestATextPlayedToItsEndAfterItsWriterStallsIsWhole fails if a text the
// speaker played to its end counts as cut because its writer paused after
// its first frame until the device had played it, and a poll came then. The
// control, a writer that never pauses, plays it whole.
func TestATextPlayedToItsEndAfterItsWriterStallsIsWhole(t *testing.T) {
	for _, stall := range []bool{false, true} {
		t.Run(fmt.Sprintf("the writer stalls: %v", stall), func(t *testing.T) {
			log := &replayLog{}
			out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
				return pacedSilence{rate: replaySpeakerRate}, replaySpeakerRate, nil
			}})
			t.Cleanup(func() { _ = out.Close() })
			speaker := newTaggingSpeaker(out, log)
			x := &voice.Exchange{Out: speakerOutput{speaker}}
			if stall {
				x.Out = stallingOutput{speaker}
			}
			session, err := voicetts.New(&silentEngine{log: log}).Open(t.Context(), x)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = session.Close() })
			if err := session.Say(t.Context(), "One two.", voice.Answer); err != nil {
				t.Fatal(err)
			}
			if err := session.(voice.SpeechWaiter).WaitSpoken(t.Context()); err != nil {
				t.Fatal(err)
			}
			speaker.poll(time.Now())
			spoken := log.snapshot().spoken
			if len(spoken) != 1 || !spoken[0].Whole || spoken[0].state() != "played" {
				t.Errorf("the texts kept are %+v; want one, played whole", spoken)
			}
		})
	}
}

// startJudgeEndpoint is an OpenAI API's chat completions that streams answer
// as the judge's one message, and counts its calls.
func startJudgeEndpoint(t *testing.T, answer string) (string, *atomic.Int64) {
	t.Helper()
	calls := &atomic.Int64{}
	payload, err := json.Marshal(map[string]any{"id": "synthetic", "object": "chat.completion.chunk",
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": answer}, "finish_reason": "stop"}}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", payload)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, calls
}

// TestAJudgeAnswerWithTextAfterItsVerdictFails fails if a judge's answer
// that holds more than its one verdict object, a ] or a } or other text
// after it, counts as a verdict, or if such a run exits 0, through the whole
// command and the real provider adapter. The controls, the object alone and
// with white space after it, are verdicts.
func TestAJudgeAnswerWithTextAfterItsVerdictFails(t *testing.T) {
	const object = `{"useful": true, "why": "It stayed silent, as asked."}`
	for _, c := range []struct {
		name, answer string
		failed       bool
	}{
		{"control: the object alone", object, false},
		{"control: white space after it", object + " \n\t", false},
		{"a ] after it", object + "]", true},
		{"a } after it", object + "}", true},
		{"text after it", object + " Done.", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			endpoint, calls := startJudgeEndpoint(t, c.answer)
			configPath := firstAudioUnit(t, "")
			addJudgeProvider(t, configPath, endpoint)
			now := time.Now().UTC()
			session := writeSessionExport(t, "S1", []transcribe.Segment{{Text: "The room talks about a tap.", StartTime: 1, EndTime: 2, Timestamp: now}})
			corpus := writeJSON(t, "corpus.json", map[string]any{"requests": []any{withOutcomes(
				map[string]any{"id": "1", "session": "S1", "from": now.Add(-time.Second), "to": now, "said": "The room talks about a tap."},
				map[string]any{"say_nothing": true})}})
			var stdout, stderr cliOutput
			code := runVoiceReplay(t.Context(), []string{"--session", session, "--corpus", corpus, "--dry-run-acts", "--judge", "judge-local/gpt-test", "--json"},
				configPath, &replayDeps{generator: replayGenerator{text: "Unused."}, tail: time.Millisecond}, &stdout, &stderr)
			var report replayReport
			if err := json.Unmarshal([]byte(stdout.String()), &report); err != nil {
				t.Fatalf("exit %d, the report is no JSON document (%v)\nstdout %s\nstderr %s", code, err, stdout.String(), stderr.String())
			}
			if calls.Load() == 0 || len(report.Requests) != 1 {
				t.Fatalf("the judge's endpoint took %d calls and the report has %d requests; want the request judged\nstderr %s", calls.Load(), len(report.Requests), stderr.String())
			}
			want, wantCode := resultUseful, 0
			if c.failed {
				want, wantCode = resultJudgeFailed, 1
			}
			if got := report.Requests[0].Result; got != want || code != wantCode {
				t.Errorf("the judge answered %q: %s, exit %d; want %s, exit %d", c.answer, got, code, want, wantCode)
			}
		})
	}
}

// TestTheTextReportPrintsEachReplysText fails if the text report leaves out
// the text of a delivered or an unused recorded reply, under its request or
// in the list of every reply.
func TestTheTextReportPrintsEachReplysText(t *testing.T) {
	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	delivered := newReplyReport(&corpusReply{Session: "S1", At: now, Issue: "ABC-12", From: "agent-7", Text: "Yes, PR 80 merged the tap."},
		&replyEntry{At: now, Delivered: true, Task: "dry-1", AsFrom: "agent-7", How: "sender and issue"})
	unused := newReplyReport(&corpusReply{Session: "S1", At: now, Issue: "GHI-56", From: "agent-9", Text: "Nothing to report on GHI-56."},
		&replyEntry{Why: "not delivered: no replayed question went to agent-9 or asked about GHI-56 before it arrived"})
	doc := &replayDocument{
		Requests: []requestReport{{ID: "1", Session: "S1", Result: resultUseful, Held: heldReport{Delivered: []replyReport{delivered}, Unused: []replyReport{unused}}}},
		Replies:  []replyReport{delivered, unused},
	}
	var b bytes.Buffer
	if err := doc.print(&b); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{delivered.Text, unused.Text} {
		if n := strings.Count(b.String(), text); n != 2 {
			t.Errorf("%q is printed %d times, want twice: under its request and in the list of every reply\n%s", text, n, b.String())
		}
	}
}

// blockingIssue is Dispatch whose first issue read waits, once it has begun
// (entered), until release closes. Only Issue is ever called.
type blockingIssue struct {
	concierge.Records
	once             *sync.Once
	entered, release chan struct{}
}

func (b blockingIssue) Issue(ctx context.Context, key string) (*dispatch.Issue, error) {
	b.once.Do(func() {
		close(b.entered)
		select {
		case <-b.release:
		case <-ctx.Done():
		}
	})
	return &dispatch.Issue{Key: key}, nil
}

// TestAnOperationKeepsTheMeetingItBeganIn fails if a dry send, a registry
// lookup or a Dispatch read that begins while one recorder session plays,
// and finishes after the next has begun, is kept under the next one; or if
// the next meeting's request is credited with such a send. The controls: an
// operation begun after the change is kept under the next session, and the
// first meeting's request is credited with its own send.
func TestAnOperationKeepsTheMeetingItBeganIn(t *testing.T) {
	for _, op := range []string{"send", "lookup", "read"} {
		t.Run(op, func(t *testing.T) {
			sessions := &replaySessions{}
			sessions.begin("S1")
			log := &replayLog{recording: sessions.playing}
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("the dry Envoy made a %s %s", r.Method, r.URL.Path)
					return
				}
				once.Do(func() {
					close(entered)
					select {
					case <-release:
					case <-r.Context().Done():
					}
				})
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"session_id":"agent-7","state":"live","title":"Tap worker","last_seen":%d}`, time.Now().UnixMilli())
			}))
			t.Cleanup(hub.Close)
			agents, err := newDryAgents(hub.URL, log)
			if err != nil {
				t.Fatal(err)
			}
			records := recordedRecords{next: blockingIssue{once: &sync.Once{}, entered: entered, release: release}, log: log}
			begin := func() {
				switch op {
				case "send":
					_, err = agents.Send(t.Context(), &envoy.SendRequest{Target: "agent-7", Message: "Question: is the tap merged?"})
				case "lookup":
					_, err = agents.Lookup(t.Context(), "agent-7")
				default:
					_, err = records.Issue(t.Context(), "ABC-12")
				}
			}
			done := make(chan struct{})
			go func() { begin(); close(done) }()
			<-entered
			sessions.end("S1", func() {})
			sessions.begin("S2")
			close(release)
			<-done
			if err != nil {
				t.Fatal(err)
			}
			begin() // the control, begun while S2 plays
			got := log.snapshot()
			var recordings []string
			switch op {
			case "send":
				for _, s := range got.sends {
					recordings = append(recordings, s.Recording)
				}
			case "lookup":
				for _, l := range got.lookups {
					recordings = append(recordings, l.Recording)
				}
			default:
				for _, c := range got.dispatch {
					recordings = append(recordings, c.Recording)
				}
			}
			// A send's own lookup comes first, then the send; both began in S1.
			// The control send needs no lookup: the first one read its state.
			want := []string{"S1", "S2"}
			if op == "send" {
				if lookups := got.lookups; len(lookups) != 1 || lookups[0].Recording != "S1" {
					t.Errorf("the first send's registry lookup is kept under %+v, want S1", lookups)
				}
			}
			if !slices.Equal(recordings, want) {
				t.Errorf("the operations are kept under %q, want %q: the first under the meeting it began in", recordings, want)
			}
			if op != "send" {
				return
			}
			ask := &corpusRequest{Outcomes: []corpusOutcome{{Act: "ask_agent", Target: &corpusTarget{Session: "agent-7"}}}}
			first := got.sends[:1]
			at := first[0].At
			for _, c := range []struct {
				session string
				useful  bool
			}{{"S2", false}, {"S1", true}} {
				run := &requestRun{from: at.Add(-time.Second), to: at.Add(time.Second),
					sends: ofRecording(first, c.session, func(s *envoySend) string { return s.Recording })}
				if got := codeCheck(ask, run); got.Useful != c.useful {
					t.Errorf("%s's request and the send S1 began: useful %v (%s), want %v", c.session, got.Useful, got.Why, c.useful)
				}
			}
		})
	}
}

// TestASendsOwnLookupNamesItsTitle fails if a dry send whose recipient no
// earlier lookup read, so that the send's own registry lookup reads it, is
// not credited for a title target: the lookup finishes after the send's
// beginning, and the title is the send's evidence (Sol's fourth review of
// #224). The controls: the session target is credited, and an unrelated
// title is not.
func TestASendsOwnLookupNamesItsTitle(t *testing.T) {
	sessions := &replaySessions{}
	sessions.begin("S1")
	log := &replayLog{recording: sessions.playing}
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("the dry Envoy made a %s %s", r.Method, r.URL.Path)
			return
		}
		time.Sleep(20 * time.Millisecond) // the lookup ends after the send began
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"session_id":"agent-7","state":"live","title":"Tap worker","last_seen":%d}`, time.Now().UnixMilli())
	}))
	t.Cleanup(hub.Close)
	agents, err := newDryAgents(hub.URL, log)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := agents.Send(t.Context(), &envoy.SendRequest{Target: "agent-7", Message: "Question: is the tap merged?"}); err != nil {
		t.Fatal(err)
	}
	got := log.snapshot()
	if len(got.sends) != 1 || len(got.lookups) != 1 {
		t.Fatalf("sends %+v and lookups %+v, want one of each", got.sends, got.lookups)
	}
	run := &requestRun{from: got.sends[0].At.Add(-time.Second), to: time.Now().Add(time.Second), sends: got.sends, lookups: got.lookups}
	for _, c := range []struct {
		name   string
		target corpusTarget
		useful bool
	}{
		{"the title the send's lookup read", corpusTarget{Title: "tap worker"}, true},
		{"control: the session", corpusTarget{Session: "agent-7"}, true},
		{"control: an unrelated title", corpusTarget{Title: "budget worker"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			verdict := codeCheck(&corpusRequest{Outcomes: []corpusOutcome{{Act: "ask_agent", Target: &c.target}}}, run)
			if verdict.Useful != c.useful {
				t.Fatalf("useful = %v, want %v: %s", verdict.Useful, c.useful, verdict.Why)
			}
		})
	}
}

// titleHub is a registry that answers each lookup with the next of titles,
// or with a 503 for "!fail".
func titleHub(t *testing.T, titles ...string) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("the dry Envoy made a %s %s", r.Method, r.URL.Path)
			return
		}
		mu.Lock()
		title := titles[0]
		if len(titles) > 1 {
			titles = titles[1:]
		}
		mu.Unlock()
		if title == "!fail" {
			http.Error(w, `{"error":"unavailable"}`, http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"session_id":"agent-7","state":"live","title":%q,"last_seen":%d}`, title, time.Now().UnixMilli())
	}))
	t.Cleanup(hub.Close)
	return hub
}

// titleVerdict is whether the code check credits each send of the log, as
// the request of its own meeting sees it, for target.
func titleVerdict(log *replayLog, target corpusTarget) []bool {
	got := log.snapshot()
	var verdicts []bool
	for i := range got.sends {
		send := got.sends[i]
		run := &requestRun{
			from: send.At.Add(-time.Second), to: send.At.Add(time.Second), sends: []envoySend{send},
			lookups: ofRecording(got.lookups, send.Recording, func(l *envoyLookup) string { return l.Recording }),
		}
		verdicts = append(verdicts, codeCheck(&corpusRequest{Outcomes: []corpusOutcome{{Act: "ask_agent", Target: &target}}}, run).Useful)
	}
	return verdicts
}

// TestATitleReadInAnEarlierMeetingNamesTheNextSend fails if a send in the
// second of two meetings, whose recipient a lookup of the first meeting read
// so that the send needs no lookup of its own, is not credited for its title
// target: each send keeps the title known when it began (Sol's fifth review
// of #224). The controls: the first meeting's send is credited, and an
// unrelated title is credited in neither.
func TestATitleReadInAnEarlierMeetingNamesTheNextSend(t *testing.T) {
	sessions := &replaySessions{}
	sessions.begin("S1")
	log := &replayLog{recording: sessions.playing}
	agents, err := newDryAgents(titleHub(t, "Tap worker").URL, log)
	if err != nil {
		t.Fatal(err)
	}
	send := func() {
		if _, err := agents.Send(t.Context(), &envoy.SendRequest{Target: "agent-7", Message: "Question: is the tap merged?"}); err != nil {
			t.Fatal(err)
		}
	}
	send()
	sessions.end("S1", func() {})
	sessions.begin("S2")
	send()
	if got := log.snapshot().lookups; len(got) != 1 {
		t.Fatalf("lookups = %+v, want the first send's one", got)
	}
	if got := titleVerdict(log, corpusTarget{Title: "tap worker"}); !slices.Equal(got, []bool{true, true}) {
		t.Errorf("the title target in each meeting = %v, want both credited", got)
	}
	if got := titleVerdict(log, corpusTarget{Title: "budget worker"}); !slices.Equal(got, []bool{false, false}) {
		t.Errorf("control: an unrelated title = %v, want neither credited", got)
	}
}

// TestACleanedTitleNamesNothing fails if a recipient whose title a newer
// lookup read as empty still satisfies its old title target, or if a lookup
// that failed takes the title away: a successful empty title clears it, a
// failure is no evidence (Sol's fifth review of #224).
func TestACleanedTitleNamesNothing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		second string
		useful bool
	}{
		{"a newer lookup reads no title", "", false},
		{"control: a newer lookup fails", "!fail", true},
		{"control: a newer lookup reads the same title", "Tap worker", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sessions := &replaySessions{}
			sessions.begin("S1")
			log := &replayLog{recording: sessions.playing}
			agents, err := newDryAgents(titleHub(t, "Tap worker", tc.second).URL, log)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = agents.Lookup(t.Context(), "agent-7")
			_, _ = agents.Lookup(t.Context(), "agent-7")
			if _, err := agents.Send(t.Context(), &envoy.SendRequest{Target: "agent-7", Message: "Question: is the tap merged?"}); err != nil {
				t.Fatal(err)
			}
			if got := titleVerdict(log, corpusTarget{Title: "tap worker"}); !slices.Equal(got, []bool{tc.useful}) {
				t.Errorf("the old title target = %v, want %v", got, tc.useful)
			}
			if got := titleVerdict(log, corpusTarget{Session: "agent-7"}); !slices.Equal(got, []bool{true}) {
				t.Errorf("control: the session target = %v, want credited", got)
			}
		})
	}
}

// TestTheJSONReportKeepsItsSyntaxWhateverThePassword fails if a configured
// URL's password that is a JSON literal (null, 1), a key of the report
// (header) or a quotation mark breaks the --json document, renames a key,
// or changes a number, or if it survives in any string value. The
// controls, no password and a long one, keep the same document.
func TestTheJSONReportKeepsItsSyntaxWhateverThePassword(t *testing.T) {
	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	session := writeSessionExport(t, "S1", []transcribe.Segment{{Text: "The room talks about a tap.", StartTime: 1, EndTime: 2, Timestamp: now}})
	corpus := writeJSON(t, "corpus.json", map[string]any{"requests": []any{withOutcomes(
		map[string]any{"id": "1", "session": "S1", "from": now.Add(-time.Second), "to": now, "said": "The room talks about a tap."},
		map[string]any{"say_nothing": true})}})
	for _, password := range []string{"", "synthetic-long-canary-password", "null", "1", "header", `"`} {
		t.Run(fmt.Sprintf("password %q", password), func(t *testing.T) {
			configPath := firstAudioUnit(t, "")
			if password != "" {
				t.Setenv("GHOST_WISPR_CONCIERGE_ENVOY_URL", (&url.URL{Scheme: "http", User: url.UserPassword("probe-user", password), Host: "127.0.0.1:1"}).String())
			}
			var stdout, stderr cliOutput
			code := runVoiceReplay(t.Context(), []string{"--session", session, "--corpus", corpus, "--dry-run-acts", "--json"}, configPath,
				&replayDeps{generator: replayGenerator{text: "Unused."}, tail: time.Millisecond}, &stdout, &stderr)
			var document map[string]any
			if err := json.Unmarshal([]byte(stdout.String()), &document); err != nil {
				t.Fatalf("exit %d: the --json document does not parse (%v):\n%s\nstderr %s", code, err, stdout.String(), stderr.String())
			}
			for _, key := range []string{"unknown", "header", "requests", "dispatch_outside_requests", "tasks", "replies", "summary"} {
				if _, ok := document[key]; !ok {
					t.Errorf("the document has no key %q:\n%s", key, stdout.String())
				}
			}
			var report struct {
				Header struct {
					Sessions []struct {
						Segments int `json:"segments"`
						Played   int `json:"played"`
					} `json:"sessions"`
				} `json:"header"`
				Requests []struct {
					Useful bool `json:"useful"`
				} `json:"requests"`
			}
			if err := json.Unmarshal([]byte(stdout.String()), &report); err != nil || len(report.Header.Sessions) != 1 ||
				report.Header.Sessions[0].Segments != 1 || report.Header.Sessions[0].Played != 1 || len(report.Requests) != 1 || !report.Requests[0].Useful || code != 0 {
				t.Errorf("exit %d, the report %+v (%v); want one session of 1 segment played, its request useful, exit 0", code, report, err)
			}
			if password == "" {
				return
			}
			var values []string
			var walk func(v any)
			walk = func(v any) {
				switch v := v.(type) {
				case string:
					values = append(values, v)
				case []any:
					for _, e := range v {
						walk(e)
					}
				case map[string]any:
					for _, e := range v {
						walk(e)
					}
				}
			}
			walk(document)
			for _, s := range values {
				if strings.Contains(s, password) {
					t.Errorf("the string value %q carries the password", s)
				}
			}
		})
	}
}

// TestAConfigErrorPrintsNoURLUserInformation fails if a config that does not
// load, for an invalid YAML type on a credentialed endpoint, prints the
// endpoint's user name or any form of its password (1, 3 or 22 characters,
// the last with a quotation mark, a backslash and a percent sign). Its
// controls: the config loader's own error does quote the endpoint whole,
// and an ordinary config error is printed as it is.
func TestAConfigErrorPrintsNoURLUserInformation(t *testing.T) {
	run := func(t *testing.T, configPath string) cliRun {
		t.Helper()
		var stdout, stderr cliOutput
		code := runVoiceReplay(t.Context(), []string{"--session", "S1", "--corpus", writeJSON(t, "corpus.json", map[string]any{"requests": []any{}}), "--dry-run-acts"},
			configPath, nil, &stdout, &stderr)
		return cliRun{stdout: stdout.String(), stderr: stderr.String(), code: code}
	}
	t.Run("control: an ordinary config error", func(t *testing.T) {
		got := run(t, firstAudioUnit(t, "mic_sample_rate: !!int not-an-integer\n"))
		if got.code != 1 || got.stdout != "" || !strings.Contains(got.stderr, "voice replay: config:") || !strings.Contains(got.stderr, "not-an-integer") {
			t.Errorf("exit %d, stdout %q, stderr %q; want exit 1 and the config error as it is", got.code, got.stdout, got.stderr)
		}
	})
	for _, password := range replayPasswords {
		t.Run(fmt.Sprintf("%d chars", len(password)), func(t *testing.T) {
			endpoint := (&url.URL{Scheme: "http", User: url.UserPassword("probe-user", password), Host: "127.0.0.1:1"}).String()
			configPath := firstAudioUnit(t, fmt.Sprintf("concierge:\n  envoy_url: !!int %s\n", strconv.Quote(endpoint)))
			if _, _, err := loadRuntimeConfig(configPath); err == nil || !strings.Contains(err.Error(), endpoint) {
				t.Fatalf("the loader's own error is %v; the control needs it to quote %s whole", err, endpoint)
			}
			got := run(t, configPath)
			if got.code != 1 || got.stdout != "" || !strings.Contains(got.stderr, "voice replay: config:") || !strings.Contains(got.stderr, "http://<redacted>@127.0.0.1:1") {
				t.Errorf("exit %d, stdout %q, stderr %q; want exit 1 and the config error with the URL's user information redacted", got.code, got.stdout, got.stderr)
			}
			if strings.Contains(got.stderr, "probe-user") {
				t.Errorf("the config error prints the endpoint's user name: %s", got.stderr)
			}
			for _, form := range passwordForms(t, password) {
				if strings.Contains(got.stderr, form) {
					t.Errorf("the config error prints the password's form %q: %s", form, got.stderr)
				}
			}
		})
	}
}

// TestTheNewestQuestionIsTheLastSent fails if a reply goes to the question
// appended to the log last rather than the one sent last, when two sends
// were appended in the reverse of their send times. The controls: sends in
// their order, and two sent at the same instant, where the later appended
// is the newer.
func TestTheNewestQuestionIsTheLastSent(t *testing.T) {
	at := time.Now()
	for _, c := range []struct {
		name     string
		reversed bool
		tied     bool
	}{
		{"control: appended in send order", false, false},
		{"appended in reverse send order", true, false},
		{"control: sent at one instant", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			newer := at.Add(time.Millisecond)
			if c.tied {
				newer = at
			}
			sends := []envoySend{{At: at, Target: "agent-7", EventID: "dry-old"}, {At: newer, Target: "agent-7", EventID: "dry-new"}}
			if c.reversed {
				sends[0], sends[1] = sends[1], sends[0]
			}
			rig := routeRig(t, at, []storage.VoiceTask{
				{ID: "dry-old", IssueKey: "ABC-12", Holder: "session:agent-7"},
				{ID: "dry-new", IssueKey: "ABC-12", Holder: "session:agent-7"},
			}, sends)
			route := rig.questionFor("S1", &corpusReply{Session: "S1", Issue: "ABC-12", From: "agent-7", Text: "Yes."}, at.Add(time.Second))
			if route.send.EventID != "dry-new" {
				t.Errorf("the reply goes to %+v, want dry-new, the question sent last", route)
			}
		})
	}
}

// TestTheReportKeepsEachHeldAnswerSpoken fails if the replay's log, which
// the report scores, loses the Concierge's record of a held answer spoken,
// its task or its text (the replay of 2026-12-01: row 3 spoke the held
// answer again, and the report scored it unspoken).
func TestTheReportKeepsEachHeldAnswerSpoken(t *testing.T) {
	log := &replayLog{}
	logger := slog.New(timingCapture{next: slog.DiscardHandler, log: log})
	logger.Info(concierge.SpokeHeldMessage, "task", "dry-1", "issue", "ABC-12", "text", "ABC-12 is ready.")
	if got := log.snapshot().held; len(got) != 1 || got[0].Task != "dry-1" || got[0].Text != "ABC-12 is ready." || got[0].At.IsZero() {
		t.Fatalf("the snapshot's held speaks = %+v, want the one spoken, with its task and text", got)
	}
}
