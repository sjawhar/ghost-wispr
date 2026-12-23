package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/llm"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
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

// near reports whether got is want to the millisecond: the audio clock's
// seconds are binary fractions.
func near(got, want time.Duration) bool { return (got - want).Abs() < time.Millisecond }

// audioEnds is when each segment's audio ended on the recording's clock, by
// its base (clockBases).
func audioEnds(segments []transcribe.Segment) []time.Time {
	bases := clockBases(segments)
	ends := make([]time.Time, len(segments))
	for i := range segments {
		ends[i] = bases[i].Add(seconds(segments[i].EndTime))
	}
	return ends
}

// TestReplayClockIgnoresABatchDelay fails if finals the unit stored together,
// late, are placed together on the recording's clock: they lie at their
// audio's spacing.
func TestReplayClockIgnoresABatchDelay(t *testing.T) {
	recorded := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	ends := audioEnds([]transcribe.Segment{
		{Speaker: 1, Text: "One.", StartTime: 10, EndTime: 11, Timestamp: recorded.Add(time.Second)},
		{Speaker: 2, Text: "Two.", StartTime: 12, EndTime: 13, Timestamp: recorded.Add(6 * time.Second)},
		{Speaker: 1, Text: "Three.", StartTime: 14, EndTime: 15, Timestamp: recorded.Add(6 * time.Second)},
		{Speaker: 2, Text: "Four.", StartTime: 16, EndTime: 17, Timestamp: recorded.Add(6 * time.Second)},
	})
	for i := 1; i < 4; i++ {
		if got, want := ends[i].Sub(ends[0]), time.Duration(2*i)*time.Second; !near(got, want) {
			t.Errorf("segment %d ends %v after the first, want %v: the audio's spacing, not the batch's", i, got, want)
		}
	}
}

// TestReplayClockKeepsAReconnectsGap fails if a new Deepgram stream, 120 s
// of wall time after the old one, is placed nearer than that: whether its
// audio clock starts again below the old stream's last start or above it.
// The base rises at the reconnect, which the stored times cannot tell from a
// pause or a storing delay, so a clock jump is listed there. The control, one
// stream with no gap in its audio clock, keeps its 120 s and lists none.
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
			ends := audioEnds(segments)
			if got := ends[1].Sub(ends[0]); !near(got, 120*time.Second) {
				t.Errorf("the second segment ends %v after the first, want the 120 s of wall time between them", got)
			}
			if jumps := clockJumps(clockBases(segments)); len(jumps) != c.jumps || (c.jumps == 1 && jumps[0].Segment != 1) {
				t.Errorf("clock jumps %+v, want %d at segment 1", jumps, c.jumps)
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
		first time.Duration // the gap between the first two ends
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
			ends := audioEnds(segments)
			if got := ends[2].Sub(ends[1]); !near(got, 61*time.Second) {
				t.Errorf("the last two segments end %v apart, want their 61 s of audio", got)
			}
			if got := ends[1].Sub(ends[0]); !near(got, c.first) {
				t.Errorf("the first two segments end %v apart, want %v", got, c.first)
			}
			if jumps := clockJumps(clockBases(segments)); len(jumps) != c.jumps || (c.jumps == 1 && (jumps[0].Segment != 1 || !near(jumps[0].Size, 30*time.Second))) {
				t.Errorf("clock jumps %+v, want %d, of 30 s at segment 1", jumps, c.jumps)
			}
		})
	}
}

// TestTheActCheckMarksAWrongTarget (c-replay-tool) fails if the code check
// takes an act to another session than the one the corpus accepts, or a send
// of another kind, for a useful one; the control, the accepted act to the
// accepted session, must be useful. A withdrawal, which asks no reply, must
// not pass for an ask (TestReplayKeepsReplyPolicies).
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
	if v := codeCheck(req, run("agent-7", envoy.ReplyNone)); v.Useful {
		t.Errorf("a withdrawal to agent-7 for a request that accepts an ask_agent: %+v, want not useful", v)
	}
	if v := codeCheck(req, run("agent-7", envoy.ReplyRequired)); !v.Useful {
		t.Errorf("the control, an ask_agent to agent-7: %+v, want useful", v)
	}
}

// TestADryWriteAndAPublishAreActs fails if the code check does not take a
// dry Dispatch write of the accepted function to the accepted issue, or a
// dry publish to the accepted role, for the acts they are; the controls, a
// write to another issue and a publish to another role, are not.
func TestADryWriteAndAPublishAreActs(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 5, 0, time.UTC)
	run := &requestRun{from: at.Add(-time.Second), to: at.Add(time.Minute),
		writes: []dispatchWrite{{At: at, Name: "comment", Target: "ABC-12", Text: "The tap merged."}},
		sends:  []envoySend{{At: at, Target: "role:builder", Role: "builder", Reply: envoy.ReplyOptional, EventID: "dry-1", Text: "The tap needs a build."}},
	}
	for _, c := range []struct {
		name    string
		outcome corpusOutcome
		useful  bool
	}{
		{"a comment on ABC-12", corpusOutcome{Act: "comment", Target: &corpusTarget{Issue: "abc-12"}}, true},
		{"control: a comment on ABC-13", corpusOutcome{Act: "comment", Target: &corpusTarget{Issue: "ABC-13"}}, false},
		{"a tell to role builder", corpusOutcome{Act: "tell_agent", Target: &corpusTarget{Role: "builder"}}, true},
		{"control: a tell to role tester", corpusOutcome{Act: "tell_agent", Target: &corpusTarget{Role: "tester"}}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := codeCheck(&corpusRequest{Outcomes: []corpusOutcome{c.outcome}}, run); got.Useful != c.useful {
				t.Errorf("useful %v (%s), want %v", got.Useful, got.Why, c.useful)
			}
		})
	}
}

// judgeClient is a judge that answers every call with answer and keeps the
// text it was sent.
type judgeClient struct {
	answer string
	mu     sync.Mutex
	sent   strings.Builder
}

func (m *judgeClient) Complete(context.Context, []llm.Message) (string, error) {
	return "", fmt.Errorf("the judge asks for JSON")
}

func (m *judgeClient) CompleteJSON(_ context.Context, messages []llm.Message, _ map[string]any) (json.RawMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, message := range messages {
		m.sent.WriteString(message.Content)
	}
	return json.RawMessage(m.answer), nil
}

func (m *judgeClient) prompt() string {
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
	model := &judgeClient{answer: `{"useful": false, "why": "It never said whether the tap merged."}`}
	j := &replayJudge{client: model}
	in := &judgeInput{
		Said:     "Wispr, is the tap merged?",
		Before:   []string{"10:00:01 speaker 1: We need the tap."},
		Spoken:   []string{"+1.00 s: PR 80 is in review."},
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

// TestTheJudgeIsOfAnotherMaker fails if a replay takes a judge that shares
// the maker of a default model of a voice it runs (voice.backend_model for
// GPT-Live, voice.dgagent.think_model or the voice's default for Deepgram),
// or a judge whose maker, or a default model's, it cannot tell (it must
// fail closed); or if it refuses a judge that shares the maker of a model a
// run only compares, or of a voice it does not run; or if it resolves the
// judge as anything but summarization.model, so that a judge on Anthropic's
// Messages API, which the summary takes and the Concierge did not, is
// refused. A chat model and a reasoning model of one maker are one maker's.
func TestTheJudgeIsOfAnotherMaker(t *testing.T) {
	for _, c := range []struct{ a, b string }{{"gpt-6.1", "o3"}, {"gemini-3.5-flash", "gemma-3"}, {"openai/o4-mini", "chatgpt-5"}, {"open_ai/gpt-5.6-luna", "gpt-6-sol"}} {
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
	at := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	session := writeSessionExport(t, "20261130100000", []transcribe.Segment{{Speaker: 0, Text: "Wispr, what is new?", StartTime: 1, EndTime: 2, Timestamp: at}})
	corpus := writeJSON(t, "corpus.json", map[string]any{"requests": []any{withOutcomes(
		map[string]any{"id": "1", "session": "20261130100000", "from": at.Add(-time.Second), "to": at, "said": "Wispr, what is new?"},
		map[string]any{"answer": true},
	)}})
	const googleThinks = "voice:\n  dgagent:\n    think_model: google/gemini-3.5-flash\n"
	for _, c := range []struct {
		name, extra, backend string // backend: GHOST_WISPR_VOICE_BACKEND_MODEL, "" for the default, gpt-6-luna
		args                 []string
		refused              bool
	}{
		{name: "control: Google's judge of GPT-Live", args: []string{"--engine", "gptlive", "--judge", "gemini/gemini-judge"}},
		{name: "OpenAI's judge of GPT-Live, whose backend model is OpenAI's", args: []string{"--engine", "gptlive", "--judge", "gemini/gpt-judge"}, refused: true},
		{name: "OpenAI's judge of Deepgram, whose default think model is OpenAI's", args: []string{"--engine", "dgagent", "--judge", "gemini/gpt-judge"}, refused: true},
		{name: "control: Google's judge of Deepgram comparing Google's think model", args: []string{"--engine", "dgagent", "--think-model", "google/gemini-3.5-flash", "--judge", "gemini/gemini-judge"}},
		{name: "Google's judge of Deepgram, whose configured think model is Google's", extra: googleThinks, args: []string{"--engine", "dgagent", "--judge", "gemini/gemini-judge"}, refused: true},
		{name: "control: Google's judge of GPT-Live alone, Deepgram's think model Google's", extra: googleThinks, args: []string{"--engine", "gptlive", "--judge", "gemini/gemini-judge"}},
		{name: "a judge of no known maker", args: []string{"--engine", "gptlive", "--judge", "gemini/mystery-judge"}, refused: true},
		{name: "a backend model of no known maker", backend: "mystery-backend", args: []string{"--engine", "gptlive", "--backend-model", "gpt-6-sol", "--judge", "gemini/gemini-judge"}, refused: true},
		{name: "control: a judge on Anthropic's Messages API, as summarization.model takes it", args: []string{"--engine", "gptlive", "--judge", "judge-anthropic/claude-judge"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			configPath := firstAudioUnit(t, c.extra)
			addProvider(t, configPath, `judge-anthropic: {api: anthropic, url: "http://127.0.0.1:1", auth: {kind: api_key, env: REPLAY_TEST_JUDGE_KEY}}`)
			if c.backend != "" {
				t.Setenv("GHOST_WISPR_VOICE_BACKEND_MODEL", c.backend)
			}
			var stdout, stderr cliOutput
			// A judge it takes goes on to the room's audio, which the export
			// does not carry: the run stops there.
			code := runVoiceReplay(t.Context(), append([]string{"--session", session, "--corpus", corpus, "--dry-run-acts"}, c.args...), configPath, &replayDeps{tail: time.Millisecond}, &stdout, &stderr)
			// The judge's own refusal is stderr's first line; the usage under
			// it names the maker rule too.
			first, _, _ := strings.Cut(stderr.String(), "\n")
			refused := code == 2 && strings.HasPrefix(first, "voice replay: --judge: ") && strings.Contains(first, "maker")
			if refused != c.refused || code != 2 || (!c.refused && !strings.Contains(first, "the voice hears the room's audio")) {
				t.Errorf("exit %d, stderr %q; want refused %v (a judge taken stops at the room's audio)", code, stderr.String(), c.refused)
			}
		})
	}
}

// addProvider adds entry, one provider's line, to the providers of the
// unit's config at configPath; its key, REPLAY_TEST_JUDGE_KEY, is in the
// environment.
func addProvider(t *testing.T, configPath, entry string) {
	t.Helper()
	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte("providers:\n")) {
		t.Fatalf("the unit's config has no providers to add to:\n%s", raw)
	}
	if err := os.WriteFile(configPath, bytes.Replace(raw, []byte("providers:\n"), []byte("providers:\n  "+entry+"\n"), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REPLAY_TEST_JUDGE_KEY", "synthetic-judge-key")
}

// TestTheReportPrintsUnknownWhenItReadNothing (c-replay-tool) fails if a
// replay that read no request, a request with no outcome, or no segment
// prints anything but UNKNOWN, or exits 0: such a run cannot mark a request
// useful or not. Each session carries its recording, which the voice needs.
func TestTheReportPrintsUnknownWhenItReadNothing(t *testing.T) {
	configPath := firstAudioUnit(t, "")
	session, recording, at := playedExport(t)
	request := map[string]any{"id": "1", "session": "S1", "from": at.Add(-2 * time.Second), "to": at, "said": "The room talks about a tap."}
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
			args := append([]string{"--session", session, "--audio", recording, "--corpus", corpus, "--engine", "gptlive", "--dry-run-acts"}, c.args...)
			code := runVoiceReplay(t.Context(), args, configPath, playDeps(), &stdout, &stderr)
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

// reportEnvoy is a registry read or a dry send as the report holds it.
type reportEnvoy struct {
	Call    string `json:"call"`
	Act     string `json:"act"`
	Session string `json:"session"`
	Dry     bool   `json:"dry"`
	Text    string `json:"text"`
}

// playedExport is a session export of one segment, "The room talks about a
// tap.", said over the whole of its 1 s recording, which it returns too, and
// its segment's stored time: a replay of it plays 1 s of the room's audio.
// It saves the recording on a PATH with no encoder, which it sets for t
// (recordSession).
func playedExport(t *testing.T) (session, recording string, at time.Time) {
	t.Helper()
	return writePlayedExport(t, recordSession)
}

// sharedPlayedExport is playedExport for a test that replays beside others,
// whose parent emptied the PATH (parallelUnitEnv): it sets no environment.
func sharedPlayedExport(t *testing.T) (session, recording string, at time.Time) {
	t.Helper()
	return writePlayedExport(t, saveRecording)
}

func writePlayedExport(t *testing.T, save func(t *testing.T, audioDir, id string, pcm []byte, rate int, mp3 bool) string) (session, recording string, at time.Time) {
	t.Helper()
	at = time.Now().UTC().Truncate(time.Second)
	started := at.Add(-time.Second)
	session = writeJSON(t, "session-S1.json", map[string]any{
		"session":  map[string]any{"id": "S1", "status": "ended", "started_at": started},
		"segments": []transcribe.Segment{{ID: 1, Text: "The room talks about a tap.", StartTime: 0, EndTime: 1, Timestamp: at}},
	})
	recording = save(t, t.TempDir(), "S1", markedRecording(time.Second, loopRate), loopRate, false)
	return session, recording, at
}

// playDeps are a replay's deps on the test's fakes: the loopback, a voice
// that never speaks, and no tail.
func playDeps() *replayDeps {
	return &replayDeps{tail: time.Millisecond, loopback: newFakeLoopback(), voice: (&replayTestVoice{}).of}
}

// playUnit is the extra config of a unit whose replay plays: the live
// transcription the voice wakes on, which a config with providers of its
// own names.
const playUnit = "transcription:\n  model: deepgram/nova-3\n"

// askOf is a corpus request of session S1, from from to to, that accepts an
// ask_agent to agent-7.
func askOf(id string, from, to time.Time) *corpusRequest {
	return &corpusRequest{ID: id, Session: "S1", From: from, To: to, Outcomes: []corpusOutcome{{Act: "ask_agent", Target: &corpusTarget{Session: "agent-7"}}}}
}

// delivered is a copy of s with its Text as one part the voice delivered
// with outcome (K1's Delivered), as the replay's log keeps a speech's words.
func delivered(s *spokenText, outcome voice.Outcome) spokenText {
	out := *s
	out.fragments = []saidFragment{{conversation: s.Conversation, key: "part-1", text: s.Text, at: s.At, outcome: outcome}}
	out.refresh()
	return out
}

// heardSpeech is a copy of s with its words delivered confirmed: the room
// heard them.
func heardSpeech(s *spokenText) spokenText { return delivered(s, voice.OutcomeConfirmed) }

// spansOf plays nothing: it lays the segments' plan, from the first
// segment's base, on a replay that starts an hour after base, and returns
// it and each request's span.
func spansOf(t *testing.T, segments []transcribe.Segment, base time.Time, requests ...*corpusRequest) (*replayPlan, map[*corpusRequest][2]time.Time) {
	t.Helper()
	owned, unknown, err := ownSegments(requests, []*replaySession{{ID: "S1", Segments: segments}})
	if err != nil || unknown != "" {
		t.Fatalf("ownership: %v, %q", err, unknown)
	}
	bases := clockBases(segments)
	p := newReplayPlan(segments, bases, bases[0], replayTail)
	p.start, p.played = base.Add(time.Hour), len(segments)
	return p, requestSpans(requests, owned, map[string]*replayPlan{"S1": p})
}

// TestARequestOwnsItsSegmentsNotAStoredInstant fails if a request's span
// begins anywhere but where the audio of the first segment it owns, the
// first stored from its from to its to, played: an acknowledgement and an
// act that come while it is said then fall outside it, as they did when a
// stored instant shared by a flush mapped to the flush's last final.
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
			p, spans := spansOf(t, segments, base, req)
			span := spans[req]
			if !span[0].Equal(p.saidAt(1)) {
				t.Fatalf("the span begins %v into the replay, want %v, where the request's first segment played", span[0].Sub(p.start), p.saidAt(1).Sub(p.start))
			}
			// While the words are said.
			during := p.saidAt(1).Add(200 * time.Millisecond)
			run := &requestRun{from: span[0], to: span[1], sends: []envoySend{{At: during, Target: "agent-7", EventID: "dry-1"}}}
			if got := codeCheck(req, run); !got.Useful {
				t.Errorf("an act while the request was said is not its: %s", got.Why)
			}
			req.Outcomes = []corpusOutcome{{SayNothing: true}}
			run.spoken = []spokenText{{At: during, Played: during, Ended: true, Text: "Reading the record."}}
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
	if code := runVoiceReplay(t.Context(), []string{"--session", export, "--corpus", corpus, "--engine", "gptlive", "--dry-run-acts"}, configPath, nil, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "second-request") {
		t.Errorf("exit %d, stderr %q; want exit 2 naming the requests", code, stderr.String())
	}
}

// TestARequestsSpanEndsAMinuteAfterItsTo fails if an act 120 s of the
// recording after a request lands in its span: the span ends 60 s of the
// recording's clock after its to. The control, an act 2 s into the request,
// is its.
func TestARequestsSpanEndsAMinuteAfterItsTo(t *testing.T) {
	base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	segments := []transcribe.Segment{
		{Text: "Wispr, ask about the tap.", StartTime: 1, EndTime: 2, Timestamp: base},
		{Text: "A later discussion.", StartTime: 121, EndTime: 122, Timestamp: base.Add(120 * time.Second)},
	}
	req := askOf("1", base.Add(-time.Second), base)
	p, spans := spansOf(t, segments, base, req)
	span := spans[req]
	late := p.wall(base.Add(120 * time.Second))
	if got := codeCheck(req, &requestRun{from: span[0], to: span[1], sends: []envoySend{{At: late, Target: "agent-7"}}}); got.Useful {
		t.Errorf("an act 120 s of the recording after the request is its; the span ends %v into the replay, the act %v", span[1].Sub(p.start), late.Sub(p.start))
	}
	soon := p.saidAt(0).Add(2 * time.Second)
	if got := codeCheck(req, &requestRun{from: span[0], to: span[1], sends: []envoySend{{At: soon, Target: "agent-7"}}}); !got.Useful {
		t.Errorf("the control, an act 2 s into the request, is not its: %s", got.Why)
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
	p, spans := spansOf(t, segments, base, across, after)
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

// TestAWithdrawalIsNoTell fails if a message that asks no reply, the undo of
// an earlier message, passes for a tell_agent or an ask_agent, or if the
// code check does not say no tell_agent reached the target; the control, a
// question to the target, is an ask_agent.
func TestAWithdrawalIsNoTell(t *testing.T) {
	now := time.Now()
	withdrawal := envoySend{At: now, Target: "agent-7", Reply: envoy.ReplyNone, Text: "Withdrawn: ignore my message dry-0 about ABC-12"}
	run := &requestRun{from: now.Add(-time.Second), to: now.Add(time.Second), sends: []envoySend{withdrawal}}
	tell := &corpusRequest{Outcomes: []corpusOutcome{{Act: "tell_agent", Target: &corpusTarget{Issue: "ABC-12"}}}}
	if got := codeCheck(tell, run); got.Useful || !strings.Contains(got.Why, "no tell_agent") {
		t.Errorf("a withdrawal passed as the requested tell_agent, or the check did not say it cannot match: %+v", got)
	}
	ask := &corpusRequest{Outcomes: []corpusOutcome{{Act: "ask_agent", Target: &corpusTarget{Session: "agent-7"}}}}
	if got := codeCheck(ask, run); got.Useful {
		t.Errorf("a withdrawal passed as an ask_agent: %s", got.Why)
	}
	run.sends = []envoySend{{At: now, Target: "agent-7", EventID: "dry-1", Text: "Question about ABC-12: is it merged?"}}
	if got := codeCheck(ask, run); !got.Useful {
		t.Errorf("the control, a question to agent-7, is no ask_agent: %s", got.Why)
	}
}

// TestReplayKeepsReplyPolicies distinguishes a question, a tell which accepts
// a reply, and a withdrawal across the dry send and scoring path.
func TestReplayKeepsReplyPolicies(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply envoy.Reply
		act   string
	}{
		{"question", envoy.ReplyRequired, "ask_agent"},
		{"tell", envoy.ReplyOptional, "tell_agent"},
		{"withdrawal", envoy.ReplyNone, "undo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := &replayLog{}
			agents, err := newDryAgents(titleHub(t, "Tap worker").URL, log)
			if err != nil {
				t.Fatal(err)
			}
			before := time.Now()
			result, err := agents.Send(t.Context(), &envoy.SendRequest{Target: "agent-7", Message: "ABC-12 update", Reply: tc.reply})
			if err != nil {
				t.Fatal(err)
			}
			snapshot := log.snapshot()
			if len(snapshot.sends) != 1 || snapshot.sends[0].EventID != result.EventID || snapshot.sends[0].Reply != tc.reply || snapshot.sends[0].act() != tc.act {
				t.Fatalf("dry sends = %+v, result = %+v; want one %s with reply %v", snapshot.sends, result, tc.act, tc.reply)
			}
			run := &requestRun{from: before, to: time.Now().Add(time.Second), sends: snapshot.sends}
			for _, act := range []string{"ask_agent", "tell_agent"} {
				req := &corpusRequest{Outcomes: []corpusOutcome{{Act: act, Target: &corpusTarget{Session: "agent-7"}}}}
				if got := codeCheck(req, run); got.Useful != (act == tc.act) {
					t.Errorf("%s scored %s = %+v", tc.name, act, got)
				}
			}
		})
	}
}

// TestAnIssueKeyMatchesWhole fails if an act about ABC-123 passes for one
// about ABC-12: the text's whole keys decide.
func TestAnIssueKeyMatchesWhole(t *testing.T) {
	now := time.Now()
	req := &corpusRequest{Outcomes: []corpusOutcome{{Act: "ask_agent", Target: &corpusTarget{Issue: "ABC-12"}}}}
	for _, c := range []struct {
		name, text string
		useful     bool
	}{
		{"control: the text names ABC-12", "Question: is ABC-12 merged?", true},
		{"the text names ABC-123", "Question: is ABC-123 merged?", false},
	} {
		run := &requestRun{from: now.Add(-time.Second), to: now.Add(time.Second),
			sends: []envoySend{{At: now, Target: "agent-7", EventID: "dry-1", Text: c.text}}}
		if got := codeCheck(req, run); got.Useful != c.useful {
			t.Errorf("%s: useful %v (%s), want %v", c.name, got.Useful, got.Why, c.useful)
		}
	}
}

// TestAnUnreadRequestIsUnknown fails if a request of a session that played
// no segment is scored, as another session's segments made it look silent:
// it owns no segment, which the replay reports as UNKNOWN.
func TestAnUnreadRequestIsUnknown(t *testing.T) {
	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	sessions := []*replaySession{{ID: "empty"}, {ID: "other", Segments: []transcribe.Segment{{Text: "Background conversation.", StartTime: 1, EndTime: 2, Timestamp: now}}}}
	req := &corpusRequest{ID: "1", Session: "empty", From: now.Add(-time.Second), To: now, Outcomes: []corpusOutcome{{SayNothing: true}}}
	if _, unknown, err := ownSegments([]*corpusRequest{req}, sessions); err != nil || !strings.Contains(unknown, "request 1 owns no segment") {
		t.Errorf("ownership: %v, unknown %q; want request 1 unknown, as it owns no segment", err, unknown)
	}
	other := &corpusRequest{ID: "2", Session: "other", From: now.Add(-time.Second), To: now, Outcomes: []corpusOutcome{{SayNothing: true}}}
	if _, unknown, err := ownSegments([]*corpusRequest{other}, sessions); err != nil || unknown != "" {
		t.Errorf("the control, a request of the session that played: %v, unknown %q; want it owned", err, unknown)
	}
}

// TestNoEnvoyURLDeclaresNoAgents fails if a replay with no
// concierge.envoy_url gives the voice any function of the agents, as the
// unit with none gives it none: each is checked on its own, so one that
// leaks alone is seen. Its control, an Envoy URL, declares each of them,
// dry. (With no Dispatch either, undo takes back only an agent's act.)
func TestNoEnvoyURLDeclaresNoAgents(t *testing.T) {
	for _, c := range []struct {
		name, url string
		agents    bool
	}{{"no concierge.envoy_url", "", false}, {"control: an Envoy URL", "http://127.0.0.1:1", true}} {
		t.Run(c.name, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Concierge.EnvoyURL = c.url
			set, err := replayFunctions(cfg, &replayLog{}, nil, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, f := range set.Functions() {
				names = append(names, f.Name)
			}
			for _, name := range []string{"agents", "ask_agent", "tell_agent", "undo"} {
				if got := slices.Contains(names, name); got != c.agents {
					t.Errorf("the voice's functions are %q; want %s declared %v", names, name, c.agents)
				}
			}
		})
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
// judge-local, an OpenAI API at endpoint whose key the unit's .env holds,
// as a provider's key may be: it sets no environment, so a test whose
// replays run beside each other can call it.
func addJudgeProvider(t *testing.T, configPath, endpoint string) {
	t.Helper()
	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte("providers:\n")) {
		t.Fatalf("the unit's config has no providers to add to:\n%s", raw)
	}
	if err := os.WriteFile(configPath, bytes.Replace(raw, []byte("providers:\n"), []byte("providers:\n"+judgeProvider(endpoint)), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	env, err := os.OpenFile(filepath.Join(filepath.Dir(configPath), ".env"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.WriteString("REPLAY_TEST_JUDGE_KEY=synthetic-judge-key\n"); err != nil {
		t.Fatal(err)
	}
	if err := env.Close(); err != nil {
		t.Fatal(err)
	}
}

// judgeProvider is the config's line of the provider judge-local at
// endpoint (addJudgeProvider).
func judgeProvider(endpoint string) string {
	return fmt.Sprintf("  judge-local: {api: openai, url: %s, auth: {kind: api_key, env: REPLAY_TEST_JUDGE_KEY}}\n", strconv.Quote(endpoint))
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
	if runInOwnProcess(t) {
		return
	}
	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	session := writeSessionExport(t, "S1", []transcribe.Segment{{Text: "Wispr, check the tap.", StartTime: 1, EndTime: 2, Timestamp: now}})
	corpus := writeJSON(t, "corpus.json", map[string]any{"requests": []any{withOutcomes(
		map[string]any{"id": "1", "session": "S1", "from": now.Add(-time.Second), "to": now, "said": "Check the tap."},
		map[string]any{"answer": true})}})
	for _, field := range []string{"concierge.envoy_url", "concierge.dispatch_url", "providers.judge-local.url"} {
		for _, password := range replayPasswords {
			for _, encoded := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, %d chars, encoded %v", field, len(password), encoded), func(t *testing.T) {
					configPath := firstAudioUnit(t, "")
					t.Setenv("GHOST_WISPR_DISPATCH_TOKEN", replayToken)
					endpoint := credentialedURL(password, encoded)
					args := []string{"--session", session, "--corpus", corpus, "--engine", "gptlive", "--dry-run-acts"}
					switch field {
					case "concierge.envoy_url":
						t.Setenv("GHOST_WISPR_CONCIERGE_ENVOY_URL", endpoint)
					case "concierge.dispatch_url":
						t.Setenv("GHOST_WISPR_CONCIERGE_DISPATCH_URL", endpoint)
					default:
						addJudgeProvider(t, configPath, endpoint)
						args = append(args, "--judge", "judge-local/claude-test")
					}
					var stdout, stderr cliOutput
					code := runVoiceReplay(t.Context(), args, configPath, nil, &stdout, &stderr)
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
	run := &replayRun{}
	doc := &replayDocument{Runs: []*replayRun{run}}
	run.count(&requestReport{Result: resultUseful})
	if got := doc.exitCode(-1); got != 0 {
		t.Errorf("a judged run exits %d, want 0", got)
	}
	run.count(&requestReport{Result: resultJudgeFailed})
	if got := doc.exitCode(-1); got != 1 || run.Summary.JudgeFailed != 1 || !strings.Contains(run.Summary.Judgment, "incomplete") {
		t.Errorf("a run with a failed judgment exits %d, summary %+v; want 1 and incomplete", got, run.Summary)
	}
}

// TestAnActInAnotherSessionIsNotThisRequests fails if a request is credited
// with an act or a played speech of another recorder session, also when its
// to runs past its own session's last segment, or with one of its own
// session after that session's replay ended. The controls, its own act and
// its own played speech inside its span, are its.
func TestAnActInAnotherSessionIsNotThisRequests(t *testing.T) {
	base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	segments := []transcribe.Segment{{Text: "Wispr, ask the tap worker.", StartTime: 1, EndTime: 2, Timestamp: base.Add(2 * time.Second)}}
	sessions := []*replaySession{{ID: "S1", Segments: segments}, {ID: "S2", Segments: segments}}
	bases := clockBases(segments)
	first := newReplayPlan(segments, bases, bases[0], replayTail)
	first.start, first.played = base.Add(time.Hour), 1
	second := newReplayPlan(segments, bases, bases[0], replayTail)
	second.start, second.played = first.start.Add(first.end()+time.Millisecond), 1
	inFirst := first.saidAt(0).Add(time.Second)
	afterFirst := first.start.Add(first.end() + 500*time.Microsecond)
	inSecond := second.saidAt(0).Add(time.Second)
	narrow, wide := base.Add(2*time.Second), base.Add(122*time.Second)
	ask := []corpusOutcome{{Act: "ask_agent", Target: &corpusTarget{Session: "agent-7"}}}
	answer := []corpusOutcome{{Answer: true}}
	send := func(recording string, at time.Time) *replayLog {
		return &replayLog{sends: []envoySend{{At: at, Target: "agent-7", EventID: "dry-1", Recording: recording}}}
	}
	spoke := func(recording string, at time.Time) *replayLog {
		return &replayLog{spoken: []spokenText{heardSpeech(&spokenText{At: at, Played: at, Ended: true, Text: "The tap is merged.", Recording: recording})}}
	}
	for _, c := range []struct {
		name     string
		to       time.Time
		outcomes []corpusOutcome
		log      *replayLog
		useful   bool
	}{
		{"control: its own act in its span", narrow, ask, send("S1", inFirst), true},
		{"control: its own played speech in its span", narrow, answer, spoke("S1", inFirst), true},
		{"the next session's act, its to past its last segment", wide, ask, send("S2", inSecond), false},
		{"its own session's act after that session's replay ended", wide, ask, send("S1", afterFirst), false},
		{"another session's act inside its span", narrow, ask, send("S2", inFirst), false},
		{"another session's played speech inside its span", narrow, answer, spoke("S2", inFirst), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			req := askOf("1", segments[0].Timestamp, c.to)
			req.Outcomes = c.outcomes
			owned, unknown, err := ownSegments([]*corpusRequest{req}, sessions)
			if err != nil || unknown != "" {
				t.Fatalf("ownership: %v, %q", err, unknown)
			}
			run := &replayRun{}
			run.fill(t.Context(), []*corpusRequest{req}, owned, map[string]*replayPlan{"S1": first, "S2": second}, c.log, &replayRecord{}, nil)
			if got := run.Requests[0]; got.Useful != c.useful {
				t.Errorf("useful %v (%s), want %v", got.Useful, got.CodeCheck.Why, c.useful)
			}
		})
	}
}

// startJudgeEndpoint is an OpenAI API's chat completions that answers with
// answer as the judge's one message, and counts its calls.
func startJudgeEndpoint(t *testing.T, answer string) (string, *atomic.Int64) {
	t.Helper()
	calls := &atomic.Int64{}
	payload, err := json.Marshal(map[string]any{"id": "synthetic", "object": "chat.completion", "model": "gpt-test",
		"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": answer}, "finish_reason": "stop"}}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, calls
}

// TestAJudgeAnswerWithTextAfterItsVerdictFails fails if a judge's answer
// that holds more than its one verdict object, a ] or a } or other text
// after it, counts as a verdict, or if such a run exits 0, through the whole
// command and the real provider adapter. The controls, the object alone and
// with white space after it, are verdicts. It runs in a process of its own
// (runInOwnProcess), where its rows replay beside each other (replaySlot).
func TestAJudgeAnswerWithTextAfterItsVerdictFails(t *testing.T) {
	if runInOwnProcess(t) {
		return
	}
	parallelUnitEnv(t)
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
			replaySlot(t)
			endpoint, calls := startJudgeEndpoint(t, c.answer)
			configPath := unitConfig(t, fakeURLs{}, playUnit)
			addJudgeProvider(t, configPath, endpoint)
			session, recording, now := sharedPlayedExport(t)
			corpus := writeJSON(t, "corpus.json", map[string]any{"requests": []any{withOutcomes(
				map[string]any{"id": "1", "session": "S1", "from": now.Add(-time.Second), "to": now, "said": "The room talks about a tap."},
				map[string]any{"say_nothing": true})}})
			var stdout, stderr cliOutput
			code := runVoiceReplay(t.Context(), []string{"--session", session, "--audio", recording, "--corpus", corpus, "--engine", "gptlive", "--backend-model", "gpt-6-luna", "--dry-run-acts", "--judge", "judge-local/claude-test", "--json"},
				configPath, playDeps(), &stdout, &stderr)
			var report struct {
				Runs []struct {
					Requests []struct {
						Result string `json:"result"`
					} `json:"requests"`
				} `json:"runs"`
			}
			if err := json.Unmarshal([]byte(stdout.String()), &report); err != nil {
				t.Fatalf("exit %d, the report is no JSON document (%v)\nstdout %s\nstderr %s", code, err, stdout.String(), stderr.String())
			}
			if calls.Load() == 0 || len(report.Runs) != 1 || len(report.Runs[0].Requests) != 1 {
				t.Fatalf("the judge's endpoint took %d calls and the report has runs %+v; want one run, its request judged\nstderr %s", calls.Load(), report.Runs, stderr.String())
			}
			want, wantCode := resultUseful, 0
			if c.failed {
				want, wantCode = resultJudgeFailed, 1
			}
			if got := report.Runs[0].Requests[0].Result; got != want || code != wantCode {
				t.Errorf("the judge answered %q: %s, exit %d; want %s, exit %d\nstderr %s", c.answer, got, code, want, wantCode, stderr.String())
			}
		})
	}
}

// TestTheTextReportPrintsEachReplysText fails if the text report leaves out
// the text of a recorded reply, under the request whose span it arrived in
// or in the list of every reply.
func TestTheTextReportPrintsEachReplysText(t *testing.T) {
	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	delivered := replyReport{Session: "S1", At: utcText(now), Issue: "ABC-12", From: "agent-7", Text: "Yes, PR 80 merged the tap.", Delivered: true, ArrivedAt: utcText(now), Held: true, DrySend: "dry-1"}
	late := replyReport{Session: "S1", At: utcText(now), Issue: "GHI-56", From: "agent-9", Text: "Nothing to report on GHI-56.", Why: "not delivered: it arrived after its session's tail ended"}
	doc := &replayDocument{Runs: []*replayRun{{
		Requests: []requestReport{{ID: "1", Session: "S1", Result: resultUseful, Replies: []replyReport{delivered, late}}},
		Replies:  []replyReport{delivered, late},
	}}}
	var b bytes.Buffer
	if err := doc.print(&b); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{delivered.Text, late.Text} {
		if n := strings.Count(b.String(), text); n != 2 {
			t.Errorf("%q is printed %d times, want twice: under its request and in the list of every reply\n%s", text, n, b.String())
		}
	}
}

// blockingIssue is Dispatch whose first issue read waits, once it has begun
// (entered), until release closes. Only Issue is ever called.
type blockingIssue struct {
	dispatchReads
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
// beginning, and the title is the send's evidence. The controls: the session
// target is credited, and an unrelated title is not.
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
// target: each send keeps the title known when it began. The controls: the
// first meeting's send is credited, and an unrelated title is credited in
// neither.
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
// failure is no evidence.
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
// controls, no password and a long one, keep the same document. It runs in
// a process of its own (runInOwnProcess), where its rows replay beside each
// other (replaySlot).
func TestTheJSONReportKeepsItsSyntaxWhateverThePassword(t *testing.T) {
	if runInOwnProcess(t) {
		return
	}
	parallelUnitEnv(t)
	for _, password := range []string{"", "synthetic-long-canary-password", "null", "1", "header", `"`} {
		t.Run(fmt.Sprintf("password %q", password), func(t *testing.T) {
			replaySlot(t)
			extra := playUnit
			if password != "" {
				extra += "concierge:\n  envoy_url: " + strconv.Quote((&url.URL{Scheme: "http", User: url.UserPassword("probe-user", password), Host: "127.0.0.1:1"}).String()) + "\n"
			}
			configPath := unitConfig(t, fakeURLs{}, extra)
			session, recording, now := sharedPlayedExport(t)
			corpus := writeJSON(t, "corpus.json", map[string]any{"requests": []any{withOutcomes(
				map[string]any{"id": "1", "session": "S1", "from": now.Add(-time.Second), "to": now, "said": "The room talks about a tap."},
				map[string]any{"say_nothing": true})}})
			var stdout, stderr cliOutput
			code := runVoiceReplay(t.Context(), []string{"--session", session, "--audio", recording, "--corpus", corpus, "--engine", "gptlive", "--backend-model", "gpt-6-luna", "--dry-run-acts", "--json"}, configPath,
				playDeps(), &stdout, &stderr)
			var document map[string]any
			if err := json.Unmarshal([]byte(stdout.String()), &document); err != nil {
				t.Fatalf("exit %d: the --json document does not parse (%v):\n%s\nstderr %s", code, err, stdout.String(), stderr.String())
			}
			for _, key := range []string{"unknown", "header", "runs"} {
				if _, ok := document[key]; !ok {
					t.Errorf("the document has no key %q:\n%s", key, stdout.String())
				}
			}
			if runs, _ := document["runs"].([]any); len(runs) == 1 {
				run, _ := runs[0].(map[string]any)
				for _, key := range []string{"voice", "engine", "model", "unknown", "sessions", "requests", "acts", "dispatch_outside_requests", "replies", "summary"} {
					if _, ok := run[key]; !ok {
						t.Errorf("the run has no key %q:\n%s", key, stdout.String())
					}
				}
			}
			var report struct {
				Header struct {
					Sessions []struct {
						Segments int `json:"segments"`
					} `json:"sessions"`
				} `json:"header"`
				Runs []struct {
					Sessions []struct {
						Played int `json:"played"`
					} `json:"sessions"`
					Requests []struct {
						Useful bool `json:"useful"`
					} `json:"requests"`
				} `json:"runs"`
			}
			if err := json.Unmarshal([]byte(stdout.String()), &report); err != nil || len(report.Header.Sessions) != 1 || report.Header.Sessions[0].Segments != 1 || len(report.Runs) != 1 ||
				len(report.Runs[0].Sessions) != 1 || report.Runs[0].Sessions[0].Played != 1 || len(report.Runs[0].Requests) != 1 || !report.Runs[0].Requests[0].Useful || code != 0 {
				t.Errorf("exit %d, the report %+v (%v); want one session of 1 segment, one run that played it, its request useful, exit 0\nstderr %s", code, report, err, stderr.String())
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
		code := runVoiceReplay(t.Context(), []string{"--session", "S1", "--corpus", writeJSON(t, "corpus.json", map[string]any{"requests": []any{}}), "--engine", "gptlive", "--dry-run-acts"},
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

// heldRun is a played request of session S1, "Wispr, go ahead.", whose
// span begins when its one segment plays, an hour after base: its plan,
// the request accepting outcomes, and when its span begins.
func heldRun(t *testing.T, base time.Time, outcomes ...corpusOutcome) (map[string]*replayPlan, *corpusRequest, map[*corpusRequest][]int, time.Time) {
	t.Helper()
	segments := []transcribe.Segment{{Text: "Wispr, go ahead.", StartTime: 1, EndTime: 2, Timestamp: base.Add(2 * time.Second)}}
	plan := newReplayPlan(segments, clockBases(segments), clockBases(segments)[0], replayTail)
	plan.start, plan.played = base.Add(time.Hour), 1
	req := askOf("1", segments[0].Timestamp, segments[0].Timestamp)
	req.Said, req.Outcomes = "Wispr, go ahead.", outcomes
	owned, unknown, err := ownSegments([]*corpusRequest{req}, []*replaySession{{ID: "S1", Segments: segments}})
	if err != nil || unknown != "" {
		t.Fatalf("ownership: %v, %q", err, unknown)
	}
	return map[string]*replayPlan{"S1": plan}, req, owned, plan.saidAt(0)
}

// TestAHeldAnswerPlayedWhenAskedIsUseful fails if a request that accepts
// the held answer of a session or an issue (speak_held) cannot be useful
// when the replay holds what it needs: a recorded reply of that session, or
// about that issue, delivered to the request's meeting and held there, then
// a speech the speaker played in the request's span, which is what asked
// for it, with a judge that agrees the speech says it. It fails too if such
// a request is useful without that evidence: no reply of its session, one
// the loop did not hold, one delivered to another meeting, a speech that
// played before the reply arrived, one whose words the voice never
// confirmed heard (K1's Delivered), or none at all.
func TestAHeldAnswerPlayedWhenAskedIsUseful(t *testing.T) {
	base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	_, _, _, asked := heldRun(t, base)
	reply := func(session, from, issue string, at time.Time, held bool) replyEntry {
		return replyEntry{Reply: corpusReply{Session: session, At: base, Issue: issue, From: from, Text: "PR 80 merged the tap."}, At: at, Delivered: true, Held: held, EventID: "replay-reply-1"}
	}
	spoke := heardSpeech(&spokenText{At: asked.Add(time.Second), Recording: "S1", Speech: 7, Text: "The tap agent says PR 80 merged the tap.", Played: asked.Add(1500 * time.Millisecond), Ended: true})
	unheard := delivered(&spoke, voice.OutcomeUnknown)
	ofAgent := corpusOutcome{SpeakHeld: &corpusTarget{Session: "agent-7"}}
	ofIssue := corpusOutcome{SpeakHeld: &corpusTarget{Issue: "abc-12"}}
	for _, c := range []struct {
		name    string
		outcome corpusOutcome
		replies []replyEntry
		spoken  []spokenText
		useful  bool
	}{
		{"the held reply of agent-7, played when asked", ofAgent, []replyEntry{reply("S1", "agent-7", "ABC-12", asked.Add(-10*time.Second), true)}, []spokenText{spoke}, true},
		{"the held reply about ABC-12, played when asked", ofIssue, []replyEntry{reply("S1", "agent-7", "ABC-12", asked.Add(-10*time.Second), true)}, []spokenText{spoke}, true},
		{"no reply of agent-7", ofAgent, []replyEntry{reply("S1", "agent-9", "", asked.Add(-10*time.Second), true)}, []spokenText{spoke}, false},
		{"a reply the loop did not hold", ofAgent, []replyEntry{reply("S1", "agent-7", "ABC-12", asked.Add(-10*time.Second), false)}, []spokenText{spoke}, false},
		{"a reply to another meeting", ofAgent, []replyEntry{reply("S2", "agent-7", "ABC-12", asked.Add(-10*time.Second), true)}, []spokenText{spoke}, false},
		{"a speech that played before the reply arrived", ofAgent, []replyEntry{reply("S1", "agent-7", "ABC-12", asked.Add(5*time.Second), true)}, []spokenText{spoke}, false},
		{"no speech played", ofAgent, []replyEntry{reply("S1", "agent-7", "ABC-12", asked.Add(-10*time.Second), true)}, nil, false},
		{"a speech played when asked, its words not confirmed heard", ofAgent, []replyEntry{reply("S1", "agent-7", "ABC-12", asked.Add(-10*time.Second), true)}, []spokenText{unheard}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			plans, req, owned, _ := heldRun(t, base, c.outcome)
			judge := &replayJudge{client: &judgeClient{answer: `{"useful": true, "why": "It spoke the held answer."}`}}
			run := &replayRun{}
			run.fill(t.Context(), []*corpusRequest{req}, owned, plans, &replayLog{replies: c.replies, spoken: c.spoken}, &replayRecord{}, judge)
			if got := &run.Requests[0]; got.Useful != c.useful {
				t.Errorf("the request is %s (code check %s); want useful %v", got.Result, got.CodeCheck.Why, c.useful)
			}
		})
	}
}

// TestACorpusOutcomeThatCannotHoldIsRefused fails if the corpus takes an
// outcome no replay can see hold: an act of a function that makes no act,
// or a Dispatch write to a session, a title or a role, which a write never
// reaches. It fails too if an outcome it takes cannot hold: put_notes
// writes nothing to Dispatch, so a request for the notes must hold when the
// voice record holds it made, and only then. Its controls, an ask to a
// role and a comment on an issue, are taken.
func TestACorpusOutcomeThatCannotHoldIsRefused(t *testing.T) {
	for _, c := range []struct {
		name, problem string
		outcome       map[string]any
	}{
		{"an act of no function that acts", "no function whose act the replay sees", map[string]any{"act": "close_issue", "target": map[string]any{"issue": "ABC-12"}}},
		{"a comment to a session", "its target is an issue", map[string]any{"act": "comment", "target": map[string]any{"session": "agent-7"}}},
		{"a put_notes to a role", "its target is an issue", map[string]any{"act": "put_notes", "target": map[string]any{"role": "builder"}}},
		{"control: an ask to a role", "", map[string]any{"act": "ask_agent", "target": map[string]any{"role": "builder"}}},
		{"control: a put_notes on an issue", "", map[string]any{"act": "put_notes", "target": map[string]any{"issue": "ABC-12"}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			at := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
			path := writeJSON(t, "corpus.json", map[string]any{"requests": []any{withOutcomes(map[string]any{"id": "1", "session": "S1", "from": at, "to": at}, c.outcome)}})
			_, err := readCorpus(path)
			switch {
			case c.problem == "" && err != nil:
				t.Errorf("the corpus is refused: %v", err)
			case c.problem != "" && (err == nil || !strings.Contains(err.Error(), c.problem)):
				t.Errorf("the corpus is read (%v); want it refused, saying %s", err, c.problem)
			}
		})
	}
	base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name, recorded, status, act string
		useful                      bool
	}{
		{"a notes request the voice record holds", "put_notes", "ok", "put_notes", true},
		{"control: a notes request the room cancelled", "put_notes", "cancelled", "put_notes", false},
		{"control: a comment the voice record names", "comment", "ok", "comment", true},
		{"control: a comment, asked for as put_notes", "comment", "ok", "put_notes", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			plans, req, owned, asked := heldRun(t, base, corpusOutcome{Act: c.act, Target: &corpusTarget{Issue: "ABC-12"}})
			log := &replayLog{}
			row := storage.VoiceItem{SessionID: "S1", At: asked.Add(time.Second), Kind: "write", Name: c.recorded, Target: "ABC-12", Text: "The meeting's notes.", Status: c.status}
			if c.recorded == "comment" {
				row.Link = "dispatch://ABC-12/comment/dry-1"
				log.writes = []dispatchWrite{{At: asked.Add(time.Second), Recording: "S1", Method: "comment", Name: "comment", Target: "ABC-12", Text: row.Text, Link: row.Link}}
			}
			run := &replayRun{}
			run.fill(t.Context(), []*corpusRequest{req}, owned, plans, log, &replayRecord{writes: []storage.VoiceItem{row}}, nil)
			if got := &run.Requests[0]; got.Useful != c.useful {
				t.Errorf("the request is %s (%s); want useful %v", got.Result, got.CodeCheck.Why, c.useful)
			}
			if acts := len(run.Acts); (acts == 1) != (c.status == "ok") || acts > 1 || (acts == 1 && run.Acts[0].Name != c.recorded) {
				t.Errorf("the run's acts are %+v; want the one %s act when it was made", run.Acts, c.recorded)
			}
		})
	}
}

// TestAWriteIsNamedByItsOwnLink fails if an issue created by file_issue or
// file_item is named by the voice-record row of another issue of the same
// title and text: an issue filed in project ABC and an item filed in
// project XYZ, in one meeting (both functions write through
// Writer.CreateIssue, so equal text is no malformed input). Each row holds
// the link the dry writer returned for its own issue, and only that link
// names it, in either order. The request that accepts the first function's
// act in ABC is then useful, and one that accepts the other's is not. Its
// control, two texts, names them the same.
func TestAWriteIsNamedByItsOwnLink(t *testing.T) {
	base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name          string
		first, second string // the functions, in the order they wrote
		sameText      bool
	}{
		{"an issue, then an item of the same text", "file_issue", "file_item", true},
		{"an item, then an issue of the same text", "file_item", "file_issue", true},
		{"control: an issue, then an item of another text", "file_issue", "file_item", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, _, _, asked := heldRun(t, base)
			second := "Order the new chairs."
			if !c.sameText {
				second = "Restock the kitchen."
			}
			log := &replayLog{writes: []dispatchWrite{
				{At: asked.Add(time.Second), Recording: "S1", Method: "create_issue", Name: "file_issue", Target: "ABC", Title: "Order the new chairs", Text: "Order the new chairs.", Link: "dispatch://ABC-900001"},
				{At: asked.Add(20 * time.Second), Recording: "S1", Method: "create_issue", Name: "file_issue", Target: "XYZ", Title: "Order the new chairs", Text: second, Link: "dispatch://XYZ-900002"},
			}}
			record := &replayRecord{writes: []storage.VoiceItem{
				{SessionID: "S1", Kind: "write", Name: c.first, Target: "ABC", Text: "Order the new chairs.", Status: "ok", Link: "dispatch://ABC-900001"},
				{SessionID: "S1", Kind: "write", Name: c.second, Target: "XYZ", Text: second, Status: "ok", Link: "dispatch://XYZ-900002"},
			}}
			writes := writesOf(log, record)
			if len(writes) != 2 || writes[0].Name != c.first || writes[1].Name != c.second {
				t.Fatalf("the writes are named %+v; want %s in ABC, then %s in XYZ", writes, c.first, c.second)
			}
			for _, act := range []string{c.first, c.second} {
				plans, req, owned, _ := heldRun(t, base, corpusOutcome{Act: act, Target: &corpusTarget{Issue: "ABC"}})
				run := &replayRun{}
				run.fill(t.Context(), []*corpusRequest{req}, owned, plans, log, record, nil)
				if got := &run.Requests[0]; got.Useful != (act == c.first) {
					t.Errorf("the request that accepts %s in ABC is %s (%s); want useful %v", act, got.Result, got.CodeCheck.Why, act == c.first)
				}
			}
		})
	}
}

// TestANotesUndoIsAnUndoActOnItsIssue fails if an undo the voice record
// holds made of a request for a meeting's notes, which writes nothing to
// Dispatch, is not an undo act on the request's issue, so an undo outcome on
// that issue cannot hold; if a refused or cancelled one is; or if an undo
// whose dry write the log holds, a closed issue's, counts twice.
func TestANotesUndoIsAnUndoActOnItsIssue(t *testing.T) {
	base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name, status string
		useful       bool
	}{
		{"a notes undo made", "ok", true},
		{"control: a notes undo refused", "refused", false},
		{"control: a notes undo cancelled", "cancelled", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			plans, req, owned, asked := heldRun(t, base, corpusOutcome{Act: "undo", Target: &corpusTarget{Issue: "ABC-12"}})
			record := &replayRecord{writes: []storage.VoiceItem{
				{SessionID: "S1", At: asked.Add(-time.Minute), Kind: "write", Name: "put_notes", Act: "a1", Target: "ABC-12", Text: "The notes go on ABC-12.", Status: "ok"},
				{SessionID: "S1", At: asked.Add(time.Second), Kind: "write", Name: "undo", Act: "a2", Target: "a1", Text: "taken back", Status: c.status},
			}}
			run := &replayRun{}
			run.fill(t.Context(), []*corpusRequest{req}, owned, plans, &replayLog{}, record, nil)
			if got := &run.Requests[0]; got.Useful != c.useful {
				t.Errorf("the request is %s (%s); want useful %v", got.Result, got.CodeCheck.Why, c.useful)
			}
			undos := 0
			for _, a := range run.Acts {
				if a.Name == "undo" && a.Target == "ABC-12" {
					undos++
				}
			}
			if (undos == 1) != c.useful || undos > 1 {
				t.Errorf("the run's acts are %+v; want one undo on ABC-12 only when it was made", run.Acts)
			}
		})
	}
	t.Run("an issue's undo counts once", func(t *testing.T) {
		_, _, _, asked := heldRun(t, base)
		log := &replayLog{writes: []dispatchWrite{
			{At: asked.Add(-time.Minute), Recording: "S1", Method: "create_issue", Name: "file_issue", Target: "ABC", Text: "Order the new chairs.", Link: "dispatch://ABC-900001"},
			{At: asked.Add(time.Second), Recording: "S1", Method: "close_issue", Name: "undo", Target: "ABC-900001", Text: "filed in error by Wispr, undone in the room"},
		}}
		record := &replayRecord{writes: []storage.VoiceItem{
			{SessionID: "S1", At: asked.Add(-time.Minute), Kind: "write", Name: "file_issue", Act: "a1", Target: "ABC", Status: "ok", Link: "dispatch://ABC-900001"},
			{SessionID: "S1", At: asked.Add(time.Second), Kind: "write", Name: "undo", Act: "a2", Target: "a1", Status: "ok", Link: "dispatch://ABC-900001"},
		}}
		undos := 0
		for _, w := range writesOf(log, record) {
			if w.Name == "undo" {
				undos++
			}
		}
		if undos != 1 {
			t.Fatalf("writesOf names %d undos, want the one close", undos)
		}
	})
}

type unreadRecords struct{}

func (unreadRecords) Search(context.Context, string, int) ([]dispatch.SearchHit, error) {
	return nil, dispatch.ErrUnreachable
}
func (unreadRecords) Read(context.Context, string) (dispatch.Item, error) {
	return dispatch.Item{}, dispatch.ErrUnreachable
}
func (unreadRecords) Issue(context.Context, string) (*dispatch.Issue, error) {
	return nil, dispatch.ErrUnreachable
}
func (unreadRecords) RoleHolders(context.Context, string) ([]dispatch.RoleHolder, error) {
	return nil, dispatch.ErrUnreachable
}
func (unreadRecords) People(context.Context, string) ([]dispatch.Person, error) {
	return nil, dispatch.ErrUnreachable
}

// TestAReplayFilesEachItemAsItsOwnAct fails if, in a replay, an item
// file_item files is not kept under file_item, gets a key that is no issue
// key or another item's, or is not recorded as filed under it in the
// meeting record; or if a request for the notes, which writes nothing to
// Dispatch, is not kept as a put_notes act.
func TestAReplayFilesEachItemAsItsOwnAct(t *testing.T) {
	ctx := t.Context()
	at := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	ledger, err := storage.NewSQLiteStore(t.TempDir() + "/ledger.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ledger.Close() })
	if err := ledger.CreateSession("S1", at); err != nil {
		t.Fatal(err)
	}
	m, err := ledger.OpenMeeting(ctx, at.Add(time.Minute), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := ledger.AddMeetingIssue(ctx, m.ID, "LINUX-2718", storage.MeetingIssueEvent); err != nil {
		t.Fatal(err)
	}
	var items []int64
	for _, text := range []string{"Order the new chairs", "Restock the kitchen"} {
		id, err := ledger.RecordItem(ctx, m.ID, storage.Item{Kind: storage.ItemAction, Text: text, Owner: "Aditya"})
		if err != nil {
			t.Fatal(err)
		}
		if err := ledger.SettleItem(ctx, id, "Aditya", "2026-12-04", at); err != nil {
			t.Fatal(err)
		}
		items = append(items, id)
	}
	log := &replayLog{recording: func() string { return "S1" }}
	set, err := replayFunctions(&config.Config{}, log, unreadRecords{}, &replayStore{SQLiteStore: ledger}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	run := func(name, args string) {
		t.Helper()
		if got := set.Run(ctx, tools.Call{ID: name + args, Name: name, Args: json.RawMessage(args), SessionID: "S1", Exchange: 1, At: time.Now()}); got.Status != tools.StatusOK {
			t.Fatalf("%s %s = %+v", name, args, got)
		}
	}
	for _, id := range items {
		run("file_item", fmt.Sprintf(`{"item":%d}`, id))
	}
	run("put_notes", `{"issue":"LINUX-2718"}`)
	rows, err := ledger.VoiceItems("S1")
	if err != nil {
		t.Fatal(err)
	}
	writes := writesOf(log, &replayRecord{writes: rows})
	var names, keys []string
	for i := range writes {
		names = append(names, writes[i].Name)
		if writes[i].Method == "create_issue" {
			key, err := dispatch.NormalizeIssueKey(strings.TrimPrefix(writes[i].Link, "dispatch://"))
			if err != nil || slices.Contains(keys, key) {
				t.Fatalf("dry issue %q: %v, or a key another dry issue has (%q)", writes[i].Link, err, keys)
			}
			keys = append(keys, key)
		}
	}
	if !slices.Equal(names, []string{"file_item", "file_item", "put_notes"}) || len(keys) != 2 {
		t.Fatalf("the replay's acts are %q with dry keys %q; want two file_item issues and a put_notes request", names, keys)
	}
	filed, err := ledger.MeetingItems(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	for i := range filed {
		if filed[i].FiledKey != keys[i] {
			t.Errorf("item %q reads filed as %q, want %s", filed[i].Text, filed[i].FiledKey, keys[i])
		}
	}
}

// TestTheNewestSendBeforeAReplyNamesIt fails if the report names, for a
// delivered reply, any dry send but the newest one that asked a reply of
// its sender in its meeting before it arrived: by send time, whatever order
// the log kept them in, the later kept of two sent at one instant, a tell
// (which takes an optional reply) as an ask; never a withdrawal (which
// asks none), a send after the reply arrived, or one of another meeting.
func TestTheNewestSendBeforeAReplyNamesIt(t *testing.T) {
	at := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	send := func(event string, sent time.Time, reply envoy.Reply, recording string) envoySend {
		return envoySend{At: sent, Recording: recording, Target: "agent-7", Reply: reply, EventID: event}
	}
	old, newer := send("dry-old", at.Add(-2*time.Second), envoy.ReplyRequired, "S1"), send("dry-new", at.Add(-time.Second), envoy.ReplyRequired, "S1")
	for _, c := range []struct {
		name  string
		sends []envoySend
		want  string
	}{
		{"control: kept in send order", []envoySend{old, newer}, "dry-new"},
		{"kept in reverse send order", []envoySend{newer, old}, "dry-new"},
		{"two sent at one instant", []envoySend{send("dry-first", at.Add(-time.Second), envoy.ReplyRequired, "S1"), send("dry-second", at.Add(-time.Second), envoy.ReplyRequired, "S1")}, "dry-second"},
		{"a tell after the ask", []envoySend{old, send("dry-tell", at.Add(-time.Second), envoy.ReplyOptional, "S1")}, "dry-tell"},
		{"a withdrawal after the ask", []envoySend{old, send("dry-withdrawal", at.Add(-time.Second), envoy.ReplyNone, "S1")}, "dry-old"},
		{"a send after the reply arrived", []envoySend{old, send("dry-later", at.Add(time.Second), envoy.ReplyRequired, "S1")}, "dry-old"},
		{"a send of another meeting", []envoySend{old, send("dry-other", at.Add(-time.Second), envoy.ReplyRequired, "S2")}, "dry-old"},
		{"no send to its sender", []envoySend{send("dry-elsewhere", at.Add(-time.Second), envoy.ReplyRequired, "S2")}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			log := &replayLog{sends: c.sends, replies: []replyEntry{{Reply: corpusReply{Session: "S1", At: at, From: "agent-7", Text: "Yes."}, At: at, Delivered: true, Held: true}}}
			replies := repliesOf(log, &replayRecord{})
			if len(replies) != 1 || replies[0].DrySend != c.want {
				t.Errorf("the reply names the dry send %+v; want %q", replies, c.want)
			}
			if c.want == "" && (len(replies) != 1 || !strings.Contains(replies[0].Why, "no dry send went to agent-7")) {
				t.Errorf("the reply %+v does not say no dry send went to its sender", replies)
			}
		})
	}
}

// TestARecordingStartsAMeetingAsTheUnitsDid fails if a replayed recording
// is played into the meeting of the one played before it when the unit's
// database holds the two in different meetings, or the first in none; or,
// where the database says nothing of either, when it began once the meeting
// runner had ended that meeting for silence. It fails too if a recording is
// played into a meeting of its own when the database holds the two in one,
// however far apart, or, saying nothing, when it began sooner.
func TestARecordingStartsAMeetingAsTheUnitsDid(t *testing.T) {
	said := time.Date(2026, 11, 30, 10, 5, 0, 0, time.UTC)
	for _, c := range []struct {
		name       string
		prev, next *replaySession
		starts     bool
	}{
		{"two meetings", &replaySession{meeting: "m1", meetingKnown: true, lastSpeech: said}, &replaySession{meeting: "m2", meetingKnown: true, startedAt: said.Add(time.Minute)}, true},
		{"one meeting an hour apart", &replaySession{meeting: "m1", meetingKnown: true, lastSpeech: said}, &replaySession{meeting: "m1", meetingKnown: true, startedAt: said.Add(time.Hour)}, false},
		{"the first in no meeting", &replaySession{meetingKnown: true, lastSpeech: said}, &replaySession{meeting: "m1", meetingKnown: true, startedAt: said.Add(time.Minute)}, true},
		{"nothing read, the runner's silence passed", &replaySession{lastSpeech: said}, &replaySession{startedAt: said.Add(session.MeetingSilence)}, true},
		{"nothing read, a shorter gap", &replaySession{lastSpeech: said}, &replaySession{startedAt: said.Add(session.MeetingSilence - time.Second)}, false},
		{"nothing read, no speech: from its start", &replaySession{startedAt: said}, &replaySession{startedAt: said.Add(session.MeetingSilence)}, true},
		{"one read, one not", &replaySession{meeting: "m1", meetingKnown: true, lastSpeech: said}, &replaySession{startedAt: said.Add(time.Minute)}, false},
	} {
		if got := startsMeeting(c.prev, c.next); got != c.starts {
			t.Errorf("%s: startsMeeting = %v, want %v", c.name, got, c.starts)
		}
	}
}
