package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// builtVoices is a replay's voice factory (replayDeps.voice) that keeps the
// engine and the model of each config it builds a voice from, and gives the
// test's silent voice.
type builtVoices struct {
	mu    sync.Mutex
	built []string // "engine model"
}

func (b *builtVoices) of(engine string, cfg *config.Config) voice.Voice {
	model := cfg.Voice.BackendModel
	if engine == config.VoiceEngineDGAgent {
		model = cfg.Voice.DGAgent.ThinkModel
	}
	b.mu.Lock()
	b.built = append(b.built, engine+" "+model)
	b.mu.Unlock()
	return &replayTestVoice{}
}

func (b *builtVoices) models() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.built)
}

// runsReport is what the runs tests read of a replay's --json report.
type runsReport struct {
	Unknown string `json:"unknown"`
	Runs    []struct {
		Voice    string `json:"voice"`
		Engine   string `json:"engine"`
		Model    string `json:"model"`
		Unknown  string `json:"unknown"`
		Stopped  string `json:"stopped"`
		Sessions []struct {
			Played int `json:"played"`
		} `json:"sessions"`
		Requests []struct {
			Result string `json:"result"`
		} `json:"requests"`
	} `json:"runs"`
}

// TestEachVoiceAndModelIsARun fails if a replay does not play the sessions
// once for each voice --engine names and each model it compares, in the
// order given: GPT-Live with each --backend-model, or with gpt-6-luna and
// gpt-6-sol when none is given; Deepgram with each --think-model, or with
// the config's think model (the voice's default when the config names none).
// It fails if a run's voice is not built from the config with the run's
// model, if the report does not name each run's voice with its model, or if
// a run does not mark the request. It also fails if wrong voice arguments
// are taken: an engine the loop does not run or given twice, a backend model
// with no GPT-Live run, a think model with no Deepgram run, a model given
// twice, a think model that is not provider/model, or no --engine.
func TestEachVoiceAndModelIsARun(t *testing.T) {
	for _, c := range []struct {
		name string
		args []string
		runs []string // "engine model", in order
	}{
		{"both voices, the backend models by default, two think models",
			[]string{"--engine", "gptlive", "--engine", "dgagent", "--think-model", "open_ai/gpt-5.6-luna", "--think-model", "google/gemini-3.5-flash"},
			[]string{"gptlive gpt-6-luna", "gptlive gpt-6-sol", "dgagent open_ai/gpt-5.6-luna", "dgagent google/gemini-3.5-flash"}},
		{"Deepgram first, the default think model, then a backend model given",
			[]string{"--engine", "dgagent", "--engine", "gptlive", "--backend-model", "gpt-backend-example"},
			[]string{"dgagent open_ai/gpt-5.6-luna", "gptlive gpt-backend-example"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			configPath := firstAudioUnit(t, playUnit)
			session, recording, now := playedExport(t)
			corpus := writeJSON(t, "corpus.json", map[string]any{"requests": []any{withOutcomes(
				map[string]any{"id": "1", "session": "S1", "from": now.Add(-time.Second), "to": now, "said": "The room talks about a tap."},
				map[string]any{"say_nothing": true})}})
			built := &builtVoices{}
			deps := playDeps()
			deps.voice = built.of
			var stdout, stderr cliOutput
			args := append([]string{"--session", session, "--audio", recording, "--corpus", corpus, "--dry-run-acts", "--json"}, c.args...)
			code := runVoiceReplay(t.Context(), args, configPath, deps, &stdout, &stderr)
			var report runsReport
			if err := json.Unmarshal([]byte(stdout.String()), &report); err != nil {
				t.Fatalf("exit %d, the report is no JSON document (%v)\nstdout %s\nstderr %s", code, err, stdout.String(), stderr.String())
			}
			var runs []string
			for _, r := range report.Runs {
				runs = append(runs, r.Engine+" "+r.Model)
			}
			if code != 0 || report.Unknown != "" || !slices.Equal(runs, c.runs) {
				t.Fatalf("exit %d, unknown %q, runs %q; want exit 0 and the runs %q\nstderr %s", code, report.Unknown, runs, c.runs, stderr.String())
			}
			for i, r := range report.Runs {
				if !strings.Contains(r.Voice, r.Engine) || !strings.Contains(r.Voice, r.Model) {
					t.Errorf("run %d's voice is %q; want it to name %s and %s", i+1, r.Voice, r.Engine, r.Model)
				}
				if r.Unknown != "" || r.Stopped != "" || len(r.Sessions) != 1 || r.Sessions[0].Played != 1 || len(r.Requests) != 1 || r.Requests[0].Result != resultUseful {
					t.Errorf("run %d (%s): unknown %q, stopped %q, sessions %+v, requests %+v; want the session played and its request useful", i+1, runs[i], r.Unknown, r.Stopped, r.Sessions, r.Requests)
				}
			}
			for _, want := range c.runs {
				if !slices.Contains(built.models(), want) {
					t.Errorf("the voices were built for %q; none for %s", built.models(), want)
				}
			}
			for _, model := range built.models() {
				if !slices.Contains(c.runs, model) {
					t.Errorf("a voice was built for %s, which is no run of %q", model, c.runs)
				}
			}
		})
	}
	refusals := []struct {
		name, problem string
		args          []string
	}{
		{"no --engine", "give --engine", nil},
		{"an engine the loop does not run", `--engine "tts" is no voice`, []string{"--engine", "tts"}},
		{"an engine given twice", "--engine gptlive is given twice", []string{"--engine", "gptlive", "--engine", "gptlive"}},
		{"a backend model with no GPT-Live run", "--backend-model names", []string{"--engine", "dgagent", "--backend-model", "gpt-6-sol"}},
		{"a think model with no Deepgram run", "--think-model names", []string{"--engine", "gptlive", "--think-model", "google/gemini-3.5-flash"}},
		{"a backend model given twice", "gpt-6-sol is given twice", []string{"--engine", "gptlive", "--backend-model", "gpt-6-sol", "--backend-model", "gpt-6-sol"}},
		{"a think model that is not provider/model", "is no think model", []string{"--engine", "dgagent", "--think-model", "gemini-3.5-flash"}},
	}
	for _, c := range refusals {
		t.Run("refused: "+c.name, func(t *testing.T) {
			configPath := firstAudioUnit(t, playUnit)
			var stdout, stderr cliOutput
			args := append([]string{"--session", "S1", "--corpus", writeJSON(t, "corpus.json", map[string]any{"requests": []any{}}), "--dry-run-acts"}, c.args...)
			code := runVoiceReplay(t.Context(), args, configPath, playDeps(), &stdout, &stderr)
			// The refusal is stderr's first line; the usage under it names
			// every flag.
			if first, _, _ := strings.Cut(stderr.String(), "\n"); code != 2 || !strings.Contains(first, c.problem) {
				t.Errorf("%s: exit %d, stderr %q; want exit 2, its first line naming %s", fmt.Sprint(c.args), code, stderr.String(), c.problem)
			}
		})
	}
}
