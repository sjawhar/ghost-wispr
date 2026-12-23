package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// barsRun is a played run of engine with wake requests that hold the wake
// word, the first wakeUseful of them useful, and others that hold none,
// each useful but the ones of notUseful; late is its late-answer count, nil
// for UNKNOWN.
func barsRun(engine string, wake, wakeUseful, others int, notUseful []string, late *int) *replayRun {
	run := &replayRun{Engine: engine, LateAnswers: &lateAnswerReport{Count: late}}
	for i := range wake {
		run.Requests = append(run.Requests, requestReport{ID: fmt.Sprintf("w%d", i+1), WakeWord: true, Useful: i < wakeUseful})
	}
	for i := range others {
		id := fmt.Sprintf("o%d", i+1)
		useful := true
		for _, n := range notUseful {
			useful = useful && n != id
		}
		run.Requests = append(run.Requests, requestReport{ID: id, Useful: useful})
	}
	return run
}

// TestEachVoiceMeetsTheBarsOnItsOwn fails if a run is taken that misses a
// bar, or refused that meets them, or if the replay's exit status and its
// text report do not say so: at least 9 in 10 of the requests whose words
// hold the wake word useful, rounded up (9 of 10, 3 of 3); every request
// whose words hold none useful; on Deepgram, whose conversation names the
// exchange, a late-answer count of 0 as counted, so that an UNKNOWN count
// misses it, while on GPT-Live a late answer is reported and is no bar. It
// fails too if a request's words that hold the wake word, or a sound-alike
// of it, are not read as holding it.
func TestEachVoiceMeetsTheBarsOnItsOwn(t *testing.T) {
	one, none := 1, 0
	for _, c := range []struct {
		name   string
		run    *replayRun
		met    bool
		missed string
	}{
		{"9 of the 10 wake-word requests, and the 3 others", barsRun(config.VoiceEngineGPTLive, 10, 9, 3, nil, &none), true, ""},
		{"8 of the 10 wake-word requests", barsRun(config.VoiceEngineGPTLive, 10, 8, 3, nil, &none), false, "8 of the 10 requests that hold the wake word are useful, fewer than 9"},
		{"2 of 3 wake-word requests: 9 in 10 rounds up to all 3", barsRun(config.VoiceEngineGPTLive, 3, 2, 0, nil, &none), false, "2 of the 3 requests that hold the wake word are useful, fewer than 3"},
		{"one of the 3 others not useful", barsRun(config.VoiceEngineGPTLive, 10, 10, 3, []string{"o2"}, &none), false, "of the requests that hold no wake word, o2 not useful"},
		{"Deepgram with a late answer", barsRun(config.VoiceEngineDGAgent, 10, 10, 3, nil, &one), false, "Deepgram's late-answer count is 1"},
		{"Deepgram with a count of 0", barsRun(config.VoiceEngineDGAgent, 10, 10, 3, nil, &none), true, ""},
		{"GPT-Live with a late answer", barsRun(config.VoiceEngineGPTLive, 10, 10, 3, nil, &one), true, ""},
		{"GPT-Live with an UNKNOWN count", barsRun(config.VoiceEngineGPTLive, 10, 10, 3, nil, nil), true, ""},
		{"Deepgram with an UNKNOWN count", barsRun(config.VoiceEngineDGAgent, 10, 10, 3, nil, nil), false, "Deepgram's late-answer count is UNKNOWN"},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.run.Bars = barsOf(c.run)
			doc := &replayDocument{Runs: []*replayRun{c.run}}
			var text strings.Builder
			c.run.print(&text)
			wantCode := map[bool]int{true: 0, false: 1}[c.met]
			switch {
			case c.run.Bars == nil || c.run.Bars.Met != c.met:
				t.Errorf("the bars are %+v; want met %v", c.run.Bars, c.met)
			case !c.met && !strings.Contains(strings.Join(c.run.Bars.Missed, "; "), c.missed):
				t.Errorf("the bars missed %q; want %q among them", c.run.Bars.Missed, c.missed)
			case doc.exitCode(-1) != wantCode:
				t.Errorf("the replay exits %d; want %d", doc.exitCode(-1), wantCode)
			case c.met && !strings.Contains(text.String(), "bars: met"), !c.met && !strings.Contains(text.String(), "bars: MISSED: "+c.missed):
				t.Errorf("the text report says:\n%s", text.String())
			}
		})
	}
	t.Run("a Deepgram run whose joined speech makes its count UNKNOWN", func(t *testing.T) {
		run := barsRun(config.VoiceEngineDGAgent, 10, 10, 3, nil, nil)
		joined := spokenText{At: lateBase.Add(22 * time.Second), Recording: "S1", Conversation: 2, Speech: 99, Text: "The tap merged.", Joined: true}
		run.countLateAnswers(t.Context(), lateLog(false, joined), lateRecord("Wispr, what is new?"), nil)
		if run.LateAnswers.Count != nil {
			t.Fatalf("the count is %d; want UNKNOWN for a speech that played inside another", *run.LateAnswers.Count)
		}
		run.Bars = barsOf(run)
		if run.Bars.Met || (&replayDocument{Runs: []*replayRun{run}}).exitCode(-1) != 1 {
			t.Errorf("the bars are %+v; want them missed, and exit 1, as an UNKNOWN count is no 0", run.Bars)
		}
	})
	t.Run("the wake word in a request's words", func(t *testing.T) {
		detector := transcript.New([]string{"Wispr", "Ghost Wispr"})
		for said, want := range map[string]bool{
			"Wispr, what is new on ABC-12?":                 true,
			"Whisper. / Tell the agent the build is green.": true,
			"Yeah. ABC, / Whisper. Go ahead.":               true,
			"Oh, actually, Whisper. / Tell the tap agent.":  true,
			"Go ahead. What have you got?":                  false,
			"The light is flashing green. What is it?":      false,
		} {
			if got := holdsWakeWord(detector, said); got != want {
				t.Errorf("%q holds the wake word: %v; want %v", said, got, want)
			}
		}
	})
}

// TestAJudgeThatPassesWhatWisprSaidMakesTheRunUnknown fails if a judge that
// marks useful more of what Wispr said on the replayed day (the question
// log's export, --judge-control) than --control-max-useful lets the replay
// play and score its runs: the replay must print UNKNOWN, saying the judge
// cannot tell a bad answer, exit 1, and play nothing. The judge must be
// given what Wispr said that day. Its control, a judge that marks it not
// useful, lets the run play. Wrong control arguments are refused. It runs in
// a process of its own (runInOwnProcess): its units set the environment
// (unitEnv) and the providers every replay reads (unitProviders).
func TestAJudgeThatPassesWhatWisprSaidMakesTheRunUnknown(t *testing.T) {
	if runInOwnProcess(t) {
		return
	}
	for _, c := range []struct {
		name   string
		passes bool // the judge marks what Wispr said that day useful
	}{
		{"a judge that marks what Wispr said that day useful", true},
		{"control: a judge that marks it not useful", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			var given atomic.Bool
			endpoint := startScriptedJudge(t, func(_, user string) string {
				if strings.Contains(user, "OLD-ANSWER The tap is blue.") {
					given.Store(true)
					if !c.passes {
						return `{"useful": false, "why": "It said the tap is blue, which nobody asked."}`
					}
				}
				return `{"useful": true, "why": "It stayed silent, as asked."}`
			})
			configPath := firstAudioUnit(t, playUnit)
			addJudgeProvider(t, configPath, endpoint)
			session, recording, now := playedExport(t)
			corpus := writeJSON(t, "corpus.json", map[string]any{"requests": []any{withOutcomes(
				map[string]any{"id": "1", "session": "S1", "from": now.Add(-time.Second), "to": now, "said": "The room talks about a tap."},
				map[string]any{"say_nothing": true})}})
			questions := writeJSON(t, "questions.json", []any{map[string]any{
				"id": 1, "session_id": "S1", "asked_at": now, "heard_from": now.Add(-time.Second), "heard_to": now, "heard": "the room talks about a tap",
				"vendor_wording": "", "engine": "tts", "issue_key": "", "outcome": "answered", "answer": "OLD-ANSWER The tap is blue.", "first_audio_ms": 900, "took_ms": 1200,
			}})
			var stdout, stderr cliOutput
			code := runVoiceReplay(t.Context(), []string{"--session", session, "--audio", recording, "--corpus", corpus, "--engine", "gptlive", "--backend-model", "gpt-6-luna", "--dry-run-acts",
				"--judge", "judge-local/claude-test", "--judge-control", questions, "--control-max-useful", "0", "--json"}, configPath, playDeps(), &stdout, &stderr)
			var report struct {
				Unknown string `json:"unknown"`
				Header  struct {
					JudgeControl *controlReport `json:"judge_control"`
				} `json:"header"`
				Runs []json.RawMessage `json:"runs"`
			}
			if err := json.Unmarshal([]byte(stdout.String()), &report); err != nil {
				t.Fatalf("exit %d, the report is no JSON document (%v)\nstdout %s\nstderr %s", code, err, stdout.String(), stderr.String())
			}
			if !given.Load() {
				t.Errorf("the judge was never given what Wispr said that day")
			}
			control := report.Header.JudgeControl
			switch {
			case control == nil || control.Requests != 1 || len(control.Verdicts) != 1 || control.Verdicts[0].Rows != 1:
				t.Errorf("the header's control is %+v; want the one request, with its one question-log row", control)
			case c.passes && (code != 1 || !strings.Contains(report.Unknown, "cannot tell a bad answer") || len(report.Runs) != 0):
				t.Errorf("exit %d, unknown %q, %d runs; want exit 1, UNKNOWN as the judge cannot tell a bad answer, and no run played\nstderr %s", code, report.Unknown, len(report.Runs), stderr.String())
			case !c.passes && (code != 0 || report.Unknown != "" || len(report.Runs) != 1 || control.Useful != 0):
				t.Errorf("exit %d, unknown %q, %d runs, control %+v; want the run played, exit 0\nstderr %s", code, report.Unknown, len(report.Runs), control, stderr.String())
			}
		})
	}
	for _, c := range []struct {
		name, problem string
		args          []string
	}{
		{"a control with no most useful", "go together", []string{"--judge", "judge-local/claude-test", "--judge-control", "questions.json"}},
		{"a most useful with no control", "go together", []string{"--judge", "judge-local/claude-test", "--control-max-useful", "4"}},
		{"a control with no judge", "give --judge", []string{"--judge-control", "questions.json", "--control-max-useful", "4"}},
	} {
		t.Run("refused: "+c.name, func(t *testing.T) {
			configPath := firstAudioUnit(t, playUnit)
			var stdout, stderr cliOutput
			args := append([]string{"--session", "S1", "--corpus", writeJSON(t, "corpus.json", map[string]any{"requests": []any{}}), "--engine", "gptlive", "--dry-run-acts"}, c.args...)
			code := runVoiceReplay(t.Context(), args, configPath, playDeps(), &stdout, &stderr)
			if first, _, _ := strings.Cut(stderr.String(), "\n"); code != 2 || !strings.Contains(first, c.problem) {
				t.Errorf("exit %d, stderr %q; want exit 2, its first line saying %s", code, stderr.String(), c.problem)
			}
		})
	}
}

// TestAControlExportWithNoRowOfTheRequestsIsUnknown fails if the judge's
// control (--judge-control) certifies the judge on an export that holds no
// row of the replayed requests: an empty one, one of another session alone,
// or one whose rows lie far from every request. Such a control gives the
// judge nothing Wispr said that day, so a judge that marks every request
// not useful passes it without reading a single old answer; the replay must
// print UNKNOWN, ask the judge nothing and play nothing. Its control, an
// export that answers one request of two, is taken: a request that truly
// got no answer that day is judged with nothing said, and no answer is
// made up for it.
func TestAControlExportWithNoRowOfTheRequestsIsUnknown(t *testing.T) {
	first := &corpusRequest{ID: "1", Session: "S1", From: lateBase, To: lateBase.Add(time.Second), Said: "Wispr, what is new?", Outcomes: []corpusOutcome{{Answer: true}}}
	second := &corpusRequest{ID: "2", Session: "S1", From: lateBase.Add(5 * time.Minute), To: lateBase.Add(5*time.Minute + time.Second), Said: "Wispr, say nothing.", Outcomes: []corpusOutcome{{SayNothing: true}}}
	row := func(session string, at time.Time) questionRow {
		return questionRow{SessionID: session, HeardFrom: at, HeardTo: at.Add(time.Second), Heard: "wispr what is new", Outcome: "answered", Answer: "OLD-ANSWER The tap is blue."}
	}
	for _, c := range []struct {
		name    string
		rows    []questionRow
		unknown bool
	}{
		{"an empty export", nil, true},
		{"an export of another session", []questionRow{row("S2", lateBase)}, true},
		{"an export whose rows lie far from every request", []questionRow{row("S1", lateBase.Add(time.Hour))}, true},
		{"control: an export that answers one request of two", []questionRow{row("S1", lateBase)}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			model := &judgeClient{answer: `{"useful": false, "why": "It did not answer."}`}
			report, why := runControl(t.Context(), &replayJudge{client: model}, "questions.json", 4, []*corpusRequest{first, second}, nil, c.rows)
			switch {
			case c.unknown && !strings.Contains(why, "holds no question-log row of the replayed requests"):
				t.Errorf("the control is taken (why %q, report %+v); want UNKNOWN, the export holding no row of the requests", why, report)
			case c.unknown && model.prompt() != "":
				t.Errorf("the judge was asked about a control with no row: %s", model.prompt())
			case !c.unknown && (why != "" || report == nil || len(report.Verdicts) != 2 || report.Verdicts[0].Rows != 1 || report.Verdicts[1].Rows != 0):
				t.Errorf("why %q, report %+v; want both requests judged, the second with no row of its own", why, report)
			case !c.unknown && !strings.Contains(model.prompt(), "OLD-ANSWER The tap is blue."):
				t.Errorf("the judge was not given what Wispr said that day: %s", model.prompt())
			}
		})
	}
	t.Run("through the command: an empty export plays nothing", func(t *testing.T) {
		var asked atomic.Int64
		endpoint := startScriptedJudge(t, func(string, string) string {
			asked.Add(1)
			return `{"useful": false, "why": "It did not answer."}`
		})
		configPath := firstAudioUnit(t, playUnit)
		addJudgeProvider(t, configPath, endpoint)
		session, recording, now := playedExport(t)
		corpus := writeJSON(t, "corpus.json", map[string]any{"requests": []any{withOutcomes(
			map[string]any{"id": "1", "session": "S1", "from": now.Add(-time.Second), "to": now, "said": "The room talks about a tap."},
			map[string]any{"say_nothing": true})}})
		var stdout, stderr cliOutput
		code := runVoiceReplay(t.Context(), []string{"--session", session, "--audio", recording, "--corpus", corpus, "--engine", "gptlive", "--backend-model", "gpt-6-luna", "--dry-run-acts",
			"--judge", "judge-local/claude-test", "--judge-control", writeJSON(t, "questions.json", []any{}), "--control-max-useful", "4", "--json"}, configPath, playDeps(), &stdout, &stderr)
		var report struct {
			Unknown string            `json:"unknown"`
			Runs    []json.RawMessage `json:"runs"`
		}
		if err := json.Unmarshal([]byte(stdout.String()), &report); err != nil {
			t.Fatalf("exit %d, the report is no JSON document (%v)\nstdout %s\nstderr %s", code, err, stdout.String(), stderr.String())
		}
		if code != 1 || !strings.Contains(report.Unknown, "holds no question-log row") || len(report.Runs) != 0 || asked.Load() != 0 {
			t.Errorf("exit %d, unknown %q, %d runs, %d judge calls; want exit 1, UNKNOWN for an export with no row, no run and no call\nstderr %s", code, report.Unknown, len(report.Runs), asked.Load(), stderr.String())
		}
	})
}
