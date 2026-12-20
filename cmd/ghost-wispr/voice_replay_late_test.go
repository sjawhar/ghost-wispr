package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// lateBase is when the late-answer tests' first exchange opened.
var lateBase = time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)

// lateLog is a run's log of session S1 with two exchanges, the first at
// lateBase and the second 20 s later, and spoken, its speeches, said by the
// conversations: one kept for the meeting (GPT-Live) when keeps, else one
// for each exchange (Deepgram), each opened a second after its exchange.
func lateLog(keeps bool, spoken ...spokenText) *replayLog {
	log := &replayLog{
		exchanges: []exchangeEntry{{Recording: "S1", N: 1, At: lateBase}, {Recording: "S1", N: 2, At: lateBase.Add(20 * time.Second)}},
		spoken:    spoken,
	}
	log.conversations = append(log.conversations, conversationEntry{N: 1, Session: "S1", Opened: lateBase.Add(time.Second), Keeps: keeps})
	if !keeps {
		log.conversations = append(log.conversations, conversationEntry{N: 2, Session: "S1", Opened: lateBase.Add(21 * time.Second), Keeps: false})
	}
	return log
}

// lateRecord is what the room said in the two exchanges of lateLog: a
// delegation, then second, another request or "Wispr, go ahead."
func lateRecord(second string) *replayRecord {
	return &replayRecord{heard: []storage.VoiceItem{
		{SessionID: "S1", Exchange: 1, Kind: "heard", Text: "Wispr, when does the tap ship?"},
		{SessionID: "S1", Exchange: 2, Kind: "heard", Text: second},
	}}
}

// played is a speech of conversation n that started at after past lateBase.
func played(n int, speech uint64, text string, after time.Duration) spokenText {
	at := lateBase.Add(after)
	return spokenText{At: at, Recording: "S1", Conversation: n, Speech: speech, Text: text, Played: at.Add(100 * time.Millisecond), Ended: true, EndedAt: at.Add(2 * time.Second)}
}

// TestTheLateAnswerCountFindsAPlantedLateAnswer fails if the late-answer
// count of decision 7 misses a late answer the room did not ask for, counts
// one it asked for, or gives a number where it cannot tie each speech that
// started inside an exchange to one request. On a kept session (GPT-Live)
// the judge ties each speech; on a conversation for each exchange
// (Deepgram) the conversation names the exchange, and no judge is needed.
// A speech the speaker never started counts nothing; one that played inside
// another's speech, untied or holding two answers makes the count UNKNOWN.
// Its counterpart through the loop, the loopback and the speaker is
// theLateAnswerCountThroughTheLoop, a test of TestTheLoopReplays.
func TestTheLateAnswerCountFindsAPlantedLateAnswer(t *testing.T) {
	answer := "The tap ships on Friday."
	for _, c := range []struct {
		name   string
		keeps  bool
		second string // what the room said in exchange 2
		spoken []spokenText
		ties   string // the judge's answer; "" for no judge
		count  int    // -1: UNKNOWN
	}{
		{"a kept session speaks delegation 1's answer unasked inside exchange 2", true, "Wispr, what is new on ABC-12?",
			[]spokenText{played(1, 41, answer, 22*time.Second)}, `{"speeches": [{"speech": 1, "answers": [1], "asked": false}]}`, 1},
		{"exchange 2 is Wispr, go ahead, and the kept session speaks exchange 1's held answer", true, "Wispr, go ahead.",
			[]spokenText{played(1, 41, answer, 22*time.Second)}, `{"speeches": [{"speech": 1, "answers": [1], "asked": true}]}`, 0},
		{"a speech the judge ties to no request", true, "Wispr, what is new on ABC-12?",
			[]spokenText{played(1, 41, "Hmm.", 22*time.Second)}, `{"speeches": [{"speech": 1, "answers": [], "asked": false}]}`, -1},
		{"a speech that holds two requests' answers", true, "Wispr, what is new on ABC-12?",
			[]spokenText{played(1, 41, answer+" ABC-12 is in review.", 22*time.Second)}, `{"speeches": [{"speech": 1, "answers": [1, 2], "asked": false}]}`, -1},
		{"a kept session's speech in exchange 2 with no judge", true, "Wispr, what is new on ABC-12?",
			[]spokenText{played(1, 41, answer, 22*time.Second)}, "", -1},
		{"a speech cut before its first frame counts nothing", true, "Wispr, what is new on ABC-12?",
			[]spokenText{{At: lateBase.Add(22 * time.Second), Recording: "S1", Conversation: 1, Speech: 41, Text: answer}}, "", 0},
		{"a speech that played inside another's speech", true, "Wispr, what is new on ABC-12?",
			[]spokenText{{At: lateBase.Add(22 * time.Second), Recording: "S1", Conversation: 1, Speech: 41, Text: answer, Joined: true}}, "", -1},
		{"a speech of the session's first exchange needs no judge", true, "Wispr, what is new on ABC-12?",
			[]spokenText{played(1, 40, "Let me check.", 2*time.Second)}, "", 0},
		{"a conversation for each exchange: exchange 2's answers its own request", false, "Wispr, what is new on ABC-12?",
			[]spokenText{played(2, 42, "ABC-12 is in review.", 22*time.Second)}, "", 0},
		{"a conversation for each exchange: exchange 1's answer plays inside exchange 2", false, "Wispr, what is new on ABC-12?",
			[]spokenText{played(1, 41, answer, 22*time.Second)}, "", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			var judge *replayJudge
			model := &judgeClient{answer: c.ties}
			if c.ties != "" {
				judge = &replayJudge{client: model}
			}
			run := &replayRun{Engine: config.VoiceEngineGPTLive}
			run.countLateAnswers(t.Context(), lateLog(c.keeps, c.spoken...), lateRecord(c.second), judge)
			late := run.LateAnswers
			var text strings.Builder
			late.print(&text)
			switch {
			case c.count < 0 && late.Count != nil:
				t.Errorf("the count is %d; want UNKNOWN\n%s", *late.Count, text.String())
			case c.count < 0 && !strings.Contains(text.String(), "late answers: UNKNOWN"):
				t.Errorf("the text report does not print UNKNOWN:\n%s", text.String())
			case c.count >= 0 && late.Count == nil:
				t.Errorf("the count is UNKNOWN (%s); want %d", late.Unknown, c.count)
			case c.count >= 0 && *late.Count != c.count:
				t.Errorf("the count is %d; want %d\n%s", *late.Count, c.count, text.String())
			}
			if c.ties != "" {
				prompt := model.prompt()
				for _, want := range []string{"exchange 1, +0.0 s: Wispr, when does the tap ship?", "exchange 2, +20.0 s: " + c.second, "started in exchange 2", c.spoken[0].Text} {
					if !strings.Contains(prompt, want) {
						t.Errorf("the judge was not given %q:\n%s", want, prompt)
					}
				}
			}
		})
	}
}

// theLateAnswerCountThroughTheLoop, a test of TestTheLoopReplays, fails if
// the late-answer count of a replayed session whose room wakes Wispr twice,
// 15.5 s apart, misses a late answer a kept session (GPT-Live) speaks
// unasked inside exchange 2, or counts one when each exchange has a
// conversation of its own (Deepgram): the count's one started speech must
// be speech 7, in exchange 2. It plays through the loop, the loopback and
// the speaker, its rows beside the group's other replays (replaySlot).
func theLateAnswerCountThroughTheLoop(t *testing.T) {
	t.Parallel()
	phrases := []recognizedPhrase{{text: "Wispr, when does the tap ship?", first: 15, last: 30}, {text: "Wispr, what is new on ABC-12?", first: 170, last: 190}}
	for _, c := range []struct {
		name  string
		keeps bool
		count int
	}{
		{"a kept session speaks exchange 1's answer unasked inside exchange 2", true, 1},
		{"a conversation for each exchange answers its own request", false, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			replaySlot(t)
			late := lateThroughTheLoop(t, phrases, c.keeps)
			if late == nil || late.Count == nil || *late.Count != c.count {
				t.Fatalf("the late-answer count is %+v; want %d", late, c.count)
			}
			var started []speechTie
			for i := range late.Speeches {
				if s := &late.Speeches[i]; s.Started != "" {
					started = append(started, *s)
				}
			}
			if len(started) != 1 || started[0].Exchange != 2 || started[0].Speech != 7 {
				t.Errorf("the count's speeches that started are %+v; want speech 7, in exchange 2", started)
			}
		})
	}
}

// TestAJudgeTieWithNoAskedIsNoTie fails if the judge's tie of a speech that
// leaves out "asked", whether its exchange's words asked for the earlier
// answer it gives, is read as unasked: the late-answer count would then be a
// number the judge never gave. The count must be UNKNOWN, as with any other
// answer of the judge's it cannot use. Its controls, "asked" false and true,
// count 1 and 0.
func TestAJudgeTieWithNoAskedIsNoTie(t *testing.T) {
	answer := "The tap ships on Friday."
	for _, c := range []struct {
		name, ties string
		count      int // -1: UNKNOWN
	}{
		{"no asked", `{"speeches": [{"speech": 1, "answers": [1]}]}`, -1},
		{"control: asked false", `{"speeches": [{"speech": 1, "answers": [1], "asked": false}]}`, 1},
		{"control: asked true", `{"speeches": [{"speech": 1, "answers": [1], "asked": true}]}`, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			run := &replayRun{Engine: config.VoiceEngineGPTLive}
			run.countLateAnswers(t.Context(), lateLog(true, played(1, 41, answer, 22*time.Second)), lateRecord("Wispr, what is new on ABC-12?"), &replayJudge{client: &judgeClient{answer: c.ties}})
			late := run.LateAnswers
			switch {
			case c.count < 0 && late.Count != nil:
				t.Errorf("the count is %d; want UNKNOWN, the judge never said whether exchange 2 asked for it", *late.Count)
			case c.count < 0 && !strings.Contains(late.Unknown, "asked"):
				t.Errorf("the count is UNKNOWN for %q; want it to say the judge left out whether the speech was asked for", late.Unknown)
			case c.count >= 0 && (late.Count == nil || *late.Count != c.count):
				t.Errorf("the count is %v (%s); want %d", late.Count, late.Unknown, c.count)
			}
		})
	}
}

// lateThroughTheLoop replays a session whose room says phrases (two
// wakes), on a voice that keeps its session (keeps) or opens one for each
// exchange; the voice speaks once exchange 2 opens: on the kept session the
// delegation's answer of exchange 1, on exchange 2's own conversation its
// answer. The judge ties a kept session's speech to exchange 1, unasked. It
// returns the run's late-answer count.
func lateThroughTheLoop(t *testing.T, phrases []recognizedPhrase, keeps bool) *lateAnswerReport {
	t.Helper()
	_, recognizerURL := startPhraseRecognizer(t, phrases...)
	stream := loopStart.Add(1500 * time.Millisecond)
	segments := []transcribe.Segment{
		{Speaker: 1, Text: phrases[0].text, StartTime: 0, EndTime: 1.6, Timestamp: stream.Add(1600 * time.Millisecond)},
		{Speaker: 1, Text: phrases[1].text, StartTime: 15.5, EndTime: 17.6, Timestamp: stream.Add(17600 * time.Millisecond)},
	}
	configPath, _, _, _ := loopUnitOf(t, recognizerURL, startReplayDispatch(t), "", segments, 21*time.Second)
	judgeURL := startScriptedJudge(t, func(system, _ string) string {
		if strings.Contains(system, "exchanges are numbered") {
			return `{"speeches": [{"speech": 1, "answers": [1], "asked": false}]}`
		}
		return `{"useful": true, "why": "It answered."}`
	})
	pointJudge(t, configPath, judgeURL)
	corpus := writeJSON(t, "corpus.json", map[string]any{"requests": []any{
		withOutcomes(map[string]any{"id": "1", "session": loopSession, "from": segments[0].Timestamp, "to": segments[0].Timestamp, "said": phrases[0].text}, map[string]any{"say_nothing": true}),
		withOutcomes(map[string]any{"id": "2", "session": loopSession, "from": segments[1].Timestamp, "to": segments[1].Timestamp, "said": phrases[1].text}, map[string]any{"answer": true}),
	}})
	v := &lateTestVoice{keeps: keeps}
	deps := &replayDeps{tail: 3 * time.Second, loopback: newFakeLoopback(), voice: func(string, *config.Config) voice.Voice { return v }, speak: &replayTestSpeaker{}}
	_, run := runLoopReplay(t, configPath, deps, "--session", loopSession, "--corpus", corpus, "--judge", "judge-local/claude-test")
	var document struct {
		Runs []struct {
			LateAnswers *lateAnswerReport `json:"late_answers"`
		} `json:"runs"`
	}
	if err := json.Unmarshal([]byte(run.stdout), &document); err != nil || len(document.Runs) != 1 {
		t.Fatalf("the report %s (%v); want one run\nstderr %s", run.stdout, err, run.stderr)
	}
	if late := document.Runs[0].LateAnswers; late == nil || late.Count == nil {
		t.Logf("stderr %s", run.stderr)
	}
	return document.Runs[0].LateAnswers
}

// lateTestVoice is a replay test's voice that speaks once exchange 2 opens:
// keeping its session, when the loop unmutes it for exchange 2, the answer
// of exchange 1's delegation; with a conversation for each exchange, as its
// second conversation opens, exchange 2's own answer.
type lateTestVoice struct {
	keeps bool

	mu     sync.Mutex
	opened int
}

func (*lateTestVoice) Engine() string       { return config.VoiceEngineGPTLive }
func (v *lateTestVoice) KeepsSession() bool { return v.keeps }

func (v *lateTestVoice) Open(_ context.Context, s *voice.Start) (voice.Conversation, error) {
	c := &replayTestConversation{start: s, events: make(chan voice.TalkEvent, 64), heard: map[int]int{}}
	go c.listen()
	v.mu.Lock()
	v.opened++
	n := v.opened
	v.mu.Unlock()
	if !v.keeps && n == 2 {
		go c.say(7, "ABC-12 is in review.")
	}
	return &unmutedConversation{replayTestConversation: c, keeps: v.keeps}, nil
}

// unmutedConversation is a test conversation that, kept, speaks exchange
// 1's answer when the loop unmutes it for exchange 2.
type unmutedConversation struct {
	*replayTestConversation
	keeps bool
	once  sync.Once
}

func (c *unmutedConversation) Mute(muted bool) error {
	if c.keeps && !muted {
		c.once.Do(func() { go c.say(7, "The tap ships on Friday.") })
	}
	return nil
}

// startScriptedJudge is an OpenAI API's chat completions whose one message
// answers each call as answer gives it, from the call's system and user
// messages.
func startScriptedJudge(t *testing.T, answer func(system, user string) string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err == nil {
			err = json.Unmarshal(raw, &body)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var system, user string
		for _, m := range body.Messages {
			if m.Role == "system" {
				system += m.Content
			} else {
				user += m.Content
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "synthetic", "object": "chat.completion", "model": "gpt-test",
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": answer(system, user)}, "finish_reason": "stop"}}})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}
