package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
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
// twice, a think model that is not provider/model, or no --engine. Its rows
// replay beside each other (replaySlot), in a process of its own
// (runInOwnProcess): it sets the environment they share.
func TestEachVoiceAndModelIsARun(t *testing.T) {
	if runInOwnProcess(t) {
		return
	}
	parallelUnitEnv(t)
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
			replaySlot(t)
			configPath := unitConfig(t, fakeURLs{}, playUnit)
			session, recording, now := sharedPlayedExport(t)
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
			configPath := unitConfig(t, fakeURLs{}, playUnit)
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

// judgeWire is a model provider of every wire API the judge can speak, at
// one URL: OpenAI's chat completions, Anthropic's messages, and Gemini's
// generateContent, on Vertex AI (a path in a project) and on the Gemini
// API. It answers each call with the judge's verdict, and keeps the body of
// each request by its API.
type judgeWire struct {
	t      *testing.T
	mu     sync.Mutex
	bodies map[string]map[string]any // by API: openai, anthropic, vertex, gemini
}

func startJudgeWire(t *testing.T) (*judgeWire, string) {
	t.Helper()
	w := &judgeWire{t: t, bodies: map[string]map[string]any{}}
	srv := httptest.NewServer(w)
	t.Cleanup(srv.Close)
	return w, srv.URL
}

func (w *judgeWire) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	const verdict = `{"useful": true, "why": "It said the tap merged."}`
	raw, err := io.ReadAll(r.Body)
	var body map[string]any
	if err == nil {
		err = json.Unmarshal(raw, &body)
	}
	if err != nil {
		w.t.Errorf("%s: the request body is no JSON object (%v): %s", r.URL.Path, err, raw)
	}
	var api string
	var answer any
	switch {
	case strings.HasSuffix(r.URL.Path, "/chat/completions"):
		api = config.APIOpenAI
		answer = map[string]any{"id": "c-1", "object": "chat.completion", "model": "judge", "choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": verdict}, "finish_reason": "stop"}}}
	case strings.HasSuffix(r.URL.Path, "/messages"):
		api = config.APIAnthropic
		answer = map[string]any{"id": "m-1", "type": "message", "role": "assistant", "model": "judge", "content": []any{map[string]any{"type": "text", "text": verdict}}, "stop_reason": "end_turn", "usage": map[string]any{"input_tokens": 1, "output_tokens": 1}}
	case strings.HasSuffix(r.URL.Path, ":generateContent"):
		api = config.APIGemini
		if strings.Contains(r.URL.Path, "/projects/") {
			api = config.APIVertex
		}
		answer = map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"role": "model", "parts": []any{map[string]any{"text": verdict}}}}}}
	default:
		w.t.Errorf("the judge called %s, which no API of the judge's has", r.URL.Path)
		http.NotFound(rw, r)
		return
	}
	w.mu.Lock()
	w.bodies[api] = body
	w.mu.Unlock()
	rw.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(rw).Encode(answer)
}

func (w *judgeWire) body(api string) (map[string]any, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	body, ok := w.bodies[api]
	return body, ok
}

// TestTheJudgeAsksAtTemperatureZero fails if the replay's judge, built as a
// replay builds it from the unit's config, does not send temperature 0 in
// its call on each provider that takes one: Anthropic's Messages API,
// Vertex AI and the Gemini API. It also fails if the judge sends any
// temperature on an OpenAI API provider, where the model gateway's
// reasoning models refuse every temperature but 1, or gives no verdict.
func TestTheJudgeAsksAtTemperatureZero(t *testing.T) {
	wire, url := startJudgeWire(t)
	configPath := firstAudioUnitAt(t, fakeURLs{vertex: url}, "")
	addProvider(t, configPath, fmt.Sprintf("judge-openai: {api: openai, url: %q, auth: {kind: api_key, env: REPLAY_TEST_JUDGE_KEY}}", url+"/v1"))
	addProvider(t, configPath, fmt.Sprintf("judge-anthropic: {api: anthropic, url: %q, auth: {kind: api_key, env: REPLAY_TEST_JUDGE_KEY}}", url))
	addProvider(t, configPath, fmt.Sprintf("judge-gemini: {api: gemini, url: %q, auth: {kind: api_key, env: REPLAY_TEST_JUDGE_KEY}}", url))
	store, _, err := loadRuntimeConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := store.Get()
	for _, c := range []struct {
		api, judge string
		zero       bool // false: no temperature at all
	}{
		{config.APIAnthropic, "judge-anthropic/claude-judge", true},
		{config.APIVertex, "vertex/gemini-judge", true},
		{config.APIGemini, "judge-gemini/gemini-judge", true},
		{config.APIOpenAI, "judge-openai/claude-judge", false},
	} {
		t.Run(c.api, func(t *testing.T) {
			judge, err := newReplayJudge(&cfg, c.judge, []string{config.VoiceEngineGPTLive})
			if err != nil {
				t.Fatal(err)
			}
			got, err := judge.judge(t.Context(), &judgeInput{Said: "Wispr, is the tap merged?", Spoken: []string{"+1.00 s (played): PR 80 merged the tap."}, Outcomes: []corpusOutcome{{Answer: true}}})
			if err != nil || !got.Useful {
				t.Fatalf("the judge's verdict %+v (%v), want useful", got, err)
			}
			body, ok := wire.body(c.api)
			if !ok {
				t.Fatalf("the judge sent nothing on the %s API", c.api)
			}
			value, sent := body["temperature"]
			if generation, isMap := body["generationConfig"].(map[string]any); !sent && isMap {
				value, sent = generation["temperature"]
			}
			switch {
			case c.zero && !sent:
				t.Errorf("the judge sent no temperature on the %s API; want 0", c.api)
			case c.zero:
				if f, isNumber := value.(float64); !isNumber || math.Abs(f) > 1e-9 {
					t.Errorf("the judge sent temperature %v on the %s API; want 0", value, c.api)
				}
			case sent:
				t.Errorf("the judge sent temperature %v on the OpenAI API, whose reasoning models refuse it; want none", value)
			}
		})
	}
}

// TestASharedMakerIsNamedBesideItsScore fails if a run that compares a
// think model of the judge's maker (Google's, as google/gemini-3.5-flash is
// in v16's run) is refused, or if the report, the --json document and the
// text alike, does not name that maker beside that run's score; or if it
// names one beside a run whose model the judge's maker does not make. It
// runs in a process of its own (runInOwnProcess): its unit sets the
// environment (unitEnv) and the providers every replay reads (unitProviders).
func TestASharedMakerIsNamedBesideItsScore(t *testing.T) {
	if runInOwnProcess(t) {
		return
	}
	endpoint, _ := startJudgeEndpoint(t, `{"useful": true, "why": "It stayed silent, as asked."}`)
	configPath := firstAudioUnit(t, playUnit)
	addJudgeProvider(t, configPath, endpoint)
	session, recording, now := playedExport(t)
	corpus := writeJSON(t, "corpus.json", map[string]any{"requests": []any{withOutcomes(
		map[string]any{"id": "1", "session": "S1", "from": now.Add(-time.Second), "to": now, "said": "The room talks about a tap."},
		map[string]any{"say_nothing": true})}})
	args := []string{"--session", session, "--audio", recording, "--corpus", corpus, "--dry-run-acts", "--judge", "judge-local/gemini-judge",
		"--engine", "dgagent", "--think-model", "open_ai/gpt-5.6-luna", "--think-model", "google/gemini-3.5-flash"}
	var stdout, stderr cliOutput
	code := runVoiceReplay(t.Context(), append(args, "--json"), configPath, playDeps(), &stdout, &stderr)
	var report struct {
		Runs []struct {
			Model       string `json:"model"`
			SharedMaker string `json:"shared_maker"`
		} `json:"runs"`
	}
	if err := json.Unmarshal([]byte(stdout.String()), &report); err != nil || code != 0 || len(report.Runs) != 2 {
		t.Fatalf("exit %d, the report %+v (%v); want exit 0 and two runs\nstderr %s", code, report.Runs, err, stderr.String())
	}
	if report.Runs[0].SharedMaker != "" || report.Runs[1].SharedMaker != "Google" {
		t.Errorf("the runs' shared makers are %+v; want none for open_ai/gpt-5.6-luna, Google for google/gemini-3.5-flash", report.Runs)
	}
	var text, textErr cliOutput
	if code := runVoiceReplay(t.Context(), args, configPath, playDeps(), &text, &textErr); code != 0 {
		t.Fatalf("exit %d of the text report\nstderr %s", code, textErr.String())
	}
	runs := strings.Split(text.String(), "\n== run ")
	if len(runs) != 3 {
		t.Fatalf("the text report holds %d runs, want 2:\n%s", len(runs)-1, text.String())
	}
	const named = "the judge shares the maker of google/gemini-3.5-flash, Google"
	if !strings.Contains(runs[2], "summary: 1 of 1 requests useful") || !strings.Contains(runs[2], named) || strings.Contains(runs[1], "the judge shares") {
		t.Errorf("the text report's runs do not name the shared maker beside the second run's score alone:\n%s", text.String())
	}
}
