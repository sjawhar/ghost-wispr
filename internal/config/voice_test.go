package config

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func clearVoiceEnv(t *testing.T) {
	t.Helper()
	clearEnv(t)
	for _, key := range []string{
		"VOICE_ENABLED", "VOICE_ENGINE", "VOICE_BACKEND_MODEL", "VOICE_GPTLIVE_REASONING_EFFORT", "VOICE_GPTLIVE_SERVICE_TIER",
		"VOICE_TTS_ENGINE", "VOICE_TTS_MODEL", "VOICE_TTS_VOICE", "VOICE_TTS_LOCATION",
		"VOICE_PAUSED_LISTENER", "VOICE_PAUSED_LISTENER_THREADS",
		"VOICE_DISPATCH_URL", "VOICE_ENVOY_URL", "VOICE_JOIN_POINTER_INTERVAL",
		"CONCIERGE_MODEL", "CONCIERGE_DISPATCH_URL", "CONCIERGE_ENVOY_URL", "DISPATCH_TOKEN",
	} {
		t.Setenv(EnvPrefix+key, "")
	}
}

// TestVoiceIsOffByDefault fails if a config without a voice section turns the
// voice on, or has no wake phrases, no engine, no GPT-Live and backend
// models, or a listener for when paused.
func TestVoiceIsOffByDefault(t *testing.T) {
	clearVoiceEnv(t)
	cfg, _, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	v := cfg.Voice
	if v.Enabled || v.PausedListener {
		t.Errorf("voice enabled %v, paused listener %v by default; want both off", v.Enabled, v.PausedListener)
	}
	if v.Engine != VoiceEngineGPTLive || v.GPTLive.Model != "openai/gpt-live-1.1" || v.BackendModel != "gpt-6-luna" || v.DGAgent.Provider != "deepgram" {
		t.Errorf("engine %q, gptlive %q, backend model %q, dgagent provider %q; want gptlive, openai/gpt-live-1.1, gpt-6-luna, deepgram", v.Engine, v.GPTLive.Model, v.BackendModel, v.DGAgent.Provider)
	}
	if !slices.Equal(v.WakePhrases, []string{"Wispr", "Ghost Wispr"}) {
		t.Errorf("wake phrases %q, want Wispr and Ghost Wispr", v.WakePhrases)
	}
}

// TestVoiceComesFromTheConfigAndTheEnvironment fails if the voice settings,
// its Dispatch and Envoy URLs included, are not read from ghost-wispr.yaml,
// are not overridden by their GHOST_WISPR_ variables (an acceptance run turns
// the voice on so), are lost by a settings save, or if the Dispatch token is
// read from the file or written to it.
func TestVoiceComesFromTheConfigAndTheEnvironment(t *testing.T) {
	clearVoiceEnv(t)
	path := writeConfig(t, `
speaker_enabled: true
providers:
  deepgram: {api: deepgram, auth: {kind: api_key, env: GHOST_WISPR_DEEPGRAM_API_KEY}}
  vertex: {api: vertex, project: example-project, auth: {kind: google}}
tts:
  model: deepgram/aura-2-thalia-en
voice:
  enabled: true
  engine: dgagent
  wake_phrases: [Wispr]
  backend_model: gpt-example
  dispatch_url: https://dispatch.example.test
  envoy_url: http://envoy.example.test:9020
dispatch_token: from-the-file
`)
	t.Setenv(EnvPrefix+"DISPATCH_TOKEN", "from-the-env")
	cfg, _, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Voice.Enabled || cfg.Voice.Engine != VoiceEngineDGAgent || cfg.TTS.Model != "deepgram/aura-2-thalia-en" || !slices.Equal(cfg.Voice.WakePhrases, []string{"Wispr"}) || cfg.Voice.BackendModel != "gpt-example" {
		t.Errorf("voice %+v, tts %+v, want the file's", cfg.Voice, cfg.TTS)
	}
	if cfg.Voice.DispatchURL != "https://dispatch.example.test" || cfg.Voice.EnvoyURL != "http://envoy.example.test:9020" {
		t.Errorf("voice.dispatch_url %q, voice.envoy_url %q, want the file's", cfg.Voice.DispatchURL, cfg.Voice.EnvoyURL)
	}
	if cfg.DispatchToken != "from-the-env" {
		t.Errorf("dispatch token %q, want the environment's", cfg.DispatchToken)
	}

	t.Setenv(EnvPrefix+"VOICE_ENABLED", "false")
	t.Setenv(EnvPrefix+"VOICE_ENGINE", "gptlive")
	t.Setenv(EnvPrefix+"VOICE_BACKEND_MODEL", "gpt-other")
	t.Setenv(EnvPrefix+"VOICE_DISPATCH_URL", "https://other.example.test")
	t.Setenv(EnvPrefix+"VOICE_ENVOY_URL", "http://other.example.test:9020")
	cfg, _, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Voice.Enabled || cfg.Voice.Engine != VoiceEngineGPTLive || cfg.Voice.BackendModel != "gpt-other" || cfg.Voice.DispatchURL != "https://other.example.test" || cfg.Voice.EnvoyURL != "http://other.example.test:9020" {
		t.Errorf("voice %+v; want the environment's overrides", cfg.Voice)
	}

	clearVoiceEnv(t)
	t.Setenv(EnvPrefix+"DISPATCH_TOKEN", "from-the-env")
	store, _, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Update(func(c *Config) { c.LogLevel = "debug" }); err != nil {
		t.Fatal(err)
	}
	restarted, _, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := restarted.Get(); got.TTS.Model != "deepgram/aura-2-thalia-en" || got.Voice.DispatchURL != "https://dispatch.example.test" || got.Voice.EnvoyURL != "http://envoy.example.test:9020" || got.Voice.BackendModel != "gpt-example" {
		t.Errorf("after a settings save tts.model %q, voice.dispatch_url %q, voice.envoy_url %q, voice.backend_model %q; want the file's", got.TTS.Model, got.Voice.DispatchURL, got.Voice.EnvoyURL, got.Voice.BackendModel)
	}
	saved, err := os.ReadFile(LocalSettingsPath(path))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(saved), "from-the-env") {
		t.Errorf("a settings save wrote the Dispatch token:\n%s", saved)
	}
}

// TestTheJoinPointerIntervalComesFromTheConfigAndTheEnvironment fails if
// voice.join_pointer_interval is not a minute by default, is not read from
// the config file, is not overridden by
// GHOST_WISPR_VOICE_JOIN_POINTER_INTERVAL, or if a value that is no duration
// is read as one or passes with no warning naming the setting. Each good
// value is the control: it starts with no warning about the setting.
func TestTheJoinPointerIntervalComesFromTheConfigAndTheEnvironment(t *testing.T) {
	clearVoiceEnv(t)
	warnedAboutIt := func(warnings []string) bool {
		return slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, "join_pointer_interval") })
	}

	cfg, warnings, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Voice.JoinPointerInterval != "60s" || cfg.ParsedJoinPointerInterval() != time.Minute {
		t.Errorf("by default voice.join_pointer_interval is %q, read as %v; want 60s", cfg.Voice.JoinPointerInterval, cfg.ParsedJoinPointerInterval())
	}
	if warnedAboutIt(warnings) {
		t.Errorf("the default interval warned: %q", warnings)
	}

	path := writeConfig(t, "voice:\n  join_pointer_interval: 20s\n")
	cfg, warnings, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Voice.JoinPointerInterval != "20s" || cfg.ParsedJoinPointerInterval() != 20*time.Second {
		t.Errorf("voice.join_pointer_interval is %q, read as %v; want the file's 20s", cfg.Voice.JoinPointerInterval, cfg.ParsedJoinPointerInterval())
	}
	if warnedAboutIt(warnings) {
		t.Errorf("the file's 20s warned: %q", warnings)
	}

	t.Setenv(EnvPrefix+"VOICE_JOIN_POINTER_INTERVAL", "90s")
	cfg, _, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ParsedJoinPointerInterval() != 90*time.Second {
		t.Errorf("with %sVOICE_JOIN_POINTER_INTERVAL 90s the interval is %v; want the environment's", EnvPrefix, cfg.ParsedJoinPointerInterval())
	}

	t.Setenv(EnvPrefix+"VOICE_JOIN_POINTER_INTERVAL", "")
	cfg, warnings, err = Load(writeConfig(t, "voice:\n  join_pointer_interval: now and then\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ParsedJoinPointerInterval() != time.Minute {
		t.Errorf("an interval that is no duration is read as %v; want the default minute", cfg.ParsedJoinPointerInterval())
	}
	if !warnedAboutIt(warnings) {
		t.Errorf("an interval that is no duration passed with the warnings %q; want one naming voice.join_pointer_interval", warnings)
	}
}

// TestTheConciergesURLsAreReadAsTheVoices fails if concierge.dispatch_url and
// concierge.envoy_url, which the voice's settings were before the Concierge
// went, are lost from a config file that still names them, or are read with
// no warning that names the setting to rename. A ghost-wispr.local.yaml a
// settings save wrote before the move must keep working under the shipped
// template, which names voice.dispatch_url and voice.envoy_url: its values
// are the person's and win, as every local setting does, also after a
// settings save and a restart. A file that names both keeps the voice's. The
// controls: a file that names only the voice's, and the office Pi's local
// settings as they are, which hold only voice.engine, warn nothing and run on
// the template's URLs.
func TestTheConciergesURLsAreReadAsTheVoices(t *testing.T) {
	const template = "speaker_enabled: true\nvoice:\n  enabled: true\n  engine: gptlive\n  dispatch_url: https://dispatch.template.test\n  envoy_url: http://envoy.template.test:9020\n"
	const moved = "concierge.dispatch_url has moved to voice.dispatch_url"
	const movedEnvoy = "concierge.envoy_url has moved to voice.envoy_url"
	for name, tc := range map[string]struct {
		file, local          string
		dispatch, envoy      string
		warnings, notWarning []string
	}{
		"the local settings of a save before the move": {
			file:     template,
			local:    "concierge:\n  dispatch_url: https://dispatch.local.test\n  envoy_url: http://envoy.local.test:9020\nvoice:\n  engine: gptlive\n",
			dispatch: "https://dispatch.local.test", envoy: "http://envoy.local.test:9020",
			warnings: []string{moved, movedEnvoy, "ghost-wispr.local.yaml"},
		},
		"local settings with no voice section": {
			file:     template,
			local:    "concierge:\n  dispatch_url: https://dispatch.local.test\n",
			dispatch: "https://dispatch.local.test", envoy: "http://envoy.template.test:9020",
			warnings: []string{moved, "ghost-wispr.local.yaml"},
		},
		"a config file from before the move": {
			file:     "speaker_enabled: true\nvoice:\n  enabled: true\nconcierge:\n  model: vertex/gemini-example\n  dispatch_url: https://dispatch.old.test\n  envoy_url: http://envoy.old.test:9020\n",
			dispatch: "https://dispatch.old.test", envoy: "http://envoy.old.test:9020",
			warnings: []string{moved, movedEnvoy, "concierge.model has been removed"},
		},
		"a file that names both": {
			file:     template + "concierge:\n  dispatch_url: https://dispatch.old.test\n",
			dispatch: "https://dispatch.template.test", envoy: "http://envoy.template.test:9020",
			warnings:   []string{"concierge.dispatch_url is not read: voice.dispatch_url is set"},
			notWarning: []string{moved},
		},
		"control: the template alone": {
			file:     template,
			dispatch: "https://dispatch.template.test", envoy: "http://envoy.template.test:9020",
		},
		"control: the office Pi's local settings": {
			file:     template,
			local:    "voice:\n  engine: gptlive\n",
			dispatch: "https://dispatch.template.test", envoy: "http://envoy.template.test:9020",
		},
	} {
		t.Run(name, func(t *testing.T) {
			clearVoiceEnv(t)
			path := writeConfig(t, tc.file)
			if tc.local != "" {
				if err := os.WriteFile(LocalSettingsPath(path), []byte(tc.local), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			check := func(when string, store *Store, warnings []string) {
				t.Helper()
				if v := store.Get().Voice; v.DispatchURL != tc.dispatch || v.EnvoyURL != tc.envoy || !v.Enabled || v.Engine != VoiceEngineGPTLive {
					t.Errorf("%s: voice.dispatch_url %q, voice.envoy_url %q, enabled %v, engine %q; want %q, %q, on, gptlive", when, v.DispatchURL, v.EnvoyURL, v.Enabled, v.Engine, tc.dispatch, tc.envoy)
				}
				all := strings.Join(warnings, "\n")
				for _, want := range tc.warnings {
					if !strings.Contains(all, want) {
						t.Errorf("%s: no warning says %q: %q", when, want, warnings)
					}
				}
				for _, unwanted := range tc.notWarning {
					if strings.Contains(all, unwanted) {
						t.Errorf("%s: a warning says %q: %q", when, unwanted, warnings)
					}
				}
				if len(tc.warnings) == 0 && strings.Contains(all, "concierge") {
					t.Errorf("%s: warnings %q, want none about the Concierge's settings", when, warnings)
				}
			}
			store, warnings, err := NewStore(path)
			if err != nil {
				t.Fatal(err)
			}
			check("at the start", store, warnings)
			if err := store.Update(func(c *Config) { c.LogLevel = "debug" }); err != nil {
				t.Fatal(err)
			}
			restarted, warnings, err := NewStore(path)
			if err != nil {
				t.Fatal(err)
			}
			check("after a settings save and a restart", restarted, warnings)
		})
	}
}

// TestAReleaseFileWithAMovedSettingReportsItsOwnLines fails if a config file
// that names a moved setting and holds a value that does not fit its setting
// is refused with a line of anything but the file as written: reading a moved
// setting under its new name must not move the error's line.
func TestAReleaseFileWithAMovedSettingReportsItsOwnLines(t *testing.T) {
	clearVoiceEnv(t)
	_, _, err := Load(writeConfig(t, "# the unit's settings\nmin_session_segments: abc\nconcierge:\n  dispatch_url: https://dispatch.example.test\n"))
	if err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("Load = %v, want the error at line 2, where the file holds the bad value", err)
	}
}

// TestVoiceBBackendEffortAndTierComeFromTheConfigAndTheEnvironment fails if
// voice.gptlive.reasoning_effort and voice.gptlive.service_tier are not low
// and auto by default, are not read from the file, are not overridden by
// GHOST_WISPR_VOICE_GPTLIVE_REASONING_EFFORT and
// GHOST_WISPR_VOICE_GPTLIVE_SERVICE_TIER, or if a value GPT-Live's delegation
// does not take here is kept, or passes without a warning that names where
// it came from and the default used. Each good value is the control: it
// starts with no warning about either setting. The voice is off throughout:
// measure gptlive-timeline and voice replay open voice B all the same.
func TestVoiceBBackendEffortAndTierComeFromTheConfigAndTheEnvironment(t *testing.T) {
	clearVoiceEnv(t)
	load := func(path string) (GPTLive, []string) {
		t.Helper()
		cfg, warnings, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		var ours []string
		for _, w := range warnings {
			if strings.Contains(w, "reasoning_effort") || strings.Contains(w, "service_tier") || strings.Contains(w, "GPTLIVE") {
				ours = append(ours, w)
			}
		}
		return cfg.Voice.GPTLive, ours
	}
	check := func(label string, got GPTLive, warnings []string, effort, tier string, wantWarnings ...[]string) {
		t.Helper()
		if got.ReasoningEffort != effort || got.ServiceTier != tier {
			t.Errorf("%s: reasoning effort %q, service tier %q; want %q and %q", label, got.ReasoningEffort, got.ServiceTier, effort, tier)
		}
		if len(warnings) != len(wantWarnings) {
			t.Fatalf("%s: warnings %q; want %d naming the setting", label, warnings, len(wantWarnings))
		}
		for i, parts := range wantWarnings {
			for _, part := range parts {
				if !strings.Contains(warnings[i], part) {
					t.Errorf("%s: warning %q does not hold %q", label, warnings[i], part)
				}
			}
		}
	}

	got, warnings := load("")
	check("default", got, warnings, "low", "auto")

	path := writeConfig(t, "voice:\n  gptlive:\n    reasoning_effort: High\n    service_tier: flex\n")
	got, warnings = load(path)
	check("the file's", got, warnings, "high", "flex")

	t.Setenv(EnvPrefix+"VOICE_GPTLIVE_REASONING_EFFORT", "none")
	t.Setenv(EnvPrefix+"VOICE_GPTLIVE_SERVICE_TIER", "priority")
	got, warnings = load(path)
	check("the environment's", got, warnings, "none", "priority")

	// gpt-6-luna takes max; this setting does not.
	t.Setenv(EnvPrefix+"VOICE_GPTLIVE_REASONING_EFFORT", "max")
	t.Setenv(EnvPrefix+"VOICE_GPTLIVE_SERVICE_TIER", "fast")
	got, warnings = load(path)
	check("unknown in the environment", got, warnings, "low", "auto",
		[]string{"Invalid GHOST_WISPR_VOICE_GPTLIVE_REASONING_EFFORT \"max\"", "none, low, medium or high", "using low"},
		[]string{"Invalid GHOST_WISPR_VOICE_GPTLIVE_SERVICE_TIER \"fast\"", "auto, default, flex or priority", "using auto"})

	clearVoiceEnv(t)
	got, warnings = load(writeConfig(t, "voice:\n  gptlive:\n    reasoning_effort: minimal\n    service_tier: scale\n"))
	check("unknown in the file", got, warnings, "low", "auto",
		[]string{"Invalid voice.gptlive.reasoning_effort \"minimal\"", "using low"},
		[]string{"Invalid voice.gptlive.service_tier \"scale\"", "using auto"})
}

// TestThePausedListenerComesFromTheEnvironmentForAnAcceptanceRun fails if
// GHOST_WISPR_VOICE_PAUSED_LISTENER does not override voice.paused_listener,
// as an acceptance run on the Pi turns the listener on (accept-voice.sh
// --step states), or if GHOST_WISPR_VOICE_PAUSED_LISTENER_THREADS, the
// listener-cpu step's control, sets other than 1 to 8 threads, or reaches the
// file at a settings save.
func TestThePausedListenerComesFromTheEnvironmentForAnAcceptanceRun(t *testing.T) {
	clearVoiceEnv(t)
	path := writeConfig(t, "voice:\n  enabled: true\n  paused_listener: false\n")
	cfg, _, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Voice.PausedListener || cfg.Voice.PausedListenerThreads != 1 {
		t.Fatalf("paused listener %t with %d threads from the file, want off with 1", cfg.Voice.PausedListener, cfg.Voice.PausedListenerThreads)
	}
	for _, tc := range []struct {
		on, threads string
		want        bool
		wantThreads int
	}{
		{"true", "4", true, 4},
		{"false", "", false, 1},
		{"true", "0", true, 1},
		{"true", "9", true, 1},
		{"true", "many", true, 1},
	} {
		t.Setenv(EnvPrefix+"VOICE_PAUSED_LISTENER", tc.on)
		t.Setenv(EnvPrefix+"VOICE_PAUSED_LISTENER_THREADS", tc.threads)
		cfg, _, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Voice.PausedListener != tc.want || cfg.Voice.PausedListenerThreads != tc.wantThreads {
			t.Errorf("GHOST_WISPR_VOICE_PAUSED_LISTENER=%s, _THREADS=%s: listener %t with %d threads, want %t with %d",
				tc.on, tc.threads, cfg.Voice.PausedListener, cfg.Voice.PausedListenerThreads, tc.want, tc.wantThreads)
		}
	}
	store, _, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Update(func(c *Config) { c.LogLevel = "debug" }); err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(LocalSettingsPath(path))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(saved), "thread") {
		t.Errorf("a settings save wrote the listener's threads:\n%s", saved)
	}
}

// TestVoiceConfigWarnings fails if a voice that cannot speak or a voice URL
// that is not absolute passes without its own warning. Each case names the
// warning it wants, so another voice warning, such as an unset key of the
// provider voice.gptlive.model names, cannot stand in for it; a whole voice
// section, the control, warns none of them.
func TestVoiceConfigWarnings(t *testing.T) {
	clearVoiceEnv(t)
	wants := []string{
		"voice.enabled needs speaker_enabled",
		"Invalid voice.engine",
		"voice.dispatch_url must be an absolute",
		"voice.envoy_url must be an absolute",
		"voice.wake_phrases is empty",
	}
	for _, tc := range []struct{ name, yaml, want string }{
		{"no speaker", "voice:\n  enabled: true\n", wants[0]},
		{"unknown engine", "speaker_enabled: true\nvoice:\n  enabled: true\n  engine: telepathy\n", wants[1]},
		{"relative dispatch", "speaker_enabled: true\nvoice:\n  enabled: true\n  dispatch_url: dispatch.example.test\n", wants[2]},
		{"relative envoy", "speaker_enabled: true\nvoice:\n  enabled: true\n  envoy_url: envoy.example.test:9020\n", wants[3]},
		{"no wake phrase", "speaker_enabled: true\nvoice:\n  enabled: true\n  wake_phrases: []\n", wants[4]},
		{"control: a whole voice", "speaker_enabled: true\nvoice:\n  enabled: true\n  dispatch_url: https://dispatch.example.test\n  envoy_url: http://envoy.example.test:9020\n", ""},
	} {
		_, warnings, err := Load(writeConfig(t, tc.yaml))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		for _, want := range wants {
			got := slices.ContainsFunc(warnings, func(w string) bool { return strings.HasPrefix(w, want) })
			if got != (want == tc.want) {
				t.Errorf("%s: warning %q given %v, want %v; warnings %q", tc.name, want, got, want == tc.want, warnings)
			}
		}
	}
}

// TestTheRemovedVoiceAWarnsAndSpeaksWithGPTLive fails if voice.engine tts,
// voice A's, which this build removed, is kept, refused, taken as gptlive
// with no warning that says what to set, or changes voice.enabled, whether
// the config file, the local settings a settings save wrote, or the
// environment names it, also after a settings save and a restart: a unit
// whose config still names tts keeps its voice on or off, and speaks with
// GPT-Live. A settings save writes gptlive over the local settings' tts, so
// that warning ends there; the config file and the environment are no save's
// to change. gptlive and dgagent, the controls, warn nothing.
func TestTheRemovedVoiceAWarnsAndSpeaksWithGPTLive(t *testing.T) {
	const removed = "voice.engine tts has been removed — the voice speaks with gptlive; set voice.engine to gptlive or dgagent"
	for name, tc := range map[string]struct {
		file, local, env string
		off              bool // the file turns the voice off
		want             string
		warns, warnsOn   bool // at the start; after a save and a restart
	}{
		"the file":                {file: "tts", want: VoiceEngineGPTLive, warns: true, warnsOn: true},
		"the file, the voice off": {file: "tts", off: true, want: VoiceEngineGPTLive, warns: true, warnsOn: true},
		"the local file":          {file: "dgagent", local: "tts", want: VoiceEngineGPTLive, warns: true},
		"the local file, TTS":     {file: "dgagent", local: " TTS ", want: VoiceEngineGPTLive, warns: true},
		"the environment":         {file: "dgagent", env: "tts", want: VoiceEngineGPTLive, warns: true, warnsOn: true},
		"control: gptlive":        {file: "gptlive", want: VoiceEngineGPTLive},
		"control: dgagent":        {file: "dgagent", want: VoiceEngineDGAgent},
	} {
		t.Run(name, func(t *testing.T) {
			clearVoiceEnv(t)
			path := writeConfig(t, fmt.Sprintf("speaker_enabled: true\nvoice:\n  enabled: %v\n  engine: %s\n", !tc.off, tc.file))
			if tc.local != "" {
				if err := os.WriteFile(LocalSettingsPath(path), []byte("voice:\n  engine: \""+tc.local+"\"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.env != "" {
				t.Setenv(EnvPrefix+"VOICE_ENGINE", tc.env)
			}
			check := func(when string, store *Store, warnings []string, warns bool) {
				t.Helper()
				if v := store.Get().Voice; v.Engine != tc.want || v.Enabled != !tc.off {
					t.Errorf("%s: voice.engine %q, voice.enabled %v; want %q, %v", when, v.Engine, v.Enabled, tc.want, !tc.off)
				}
				if got := slices.ContainsFunc(warnings, func(w string) bool { return strings.HasPrefix(w, removed) }); got != warns {
					t.Errorf("%s: the removed-engine warning = %v, want %v: %q", when, got, warns, warnings)
				}
			}
			store, warnings, err := NewStore(path)
			if err != nil {
				t.Fatal(err)
			}
			check("at the start", store, warnings, tc.warns)
			if err := store.Update(func(c *Config) { c.LogLevel = "debug" }); err != nil {
				t.Fatal(err)
			}
			restarted, warnings, err := NewStore(path)
			if err != nil {
				t.Fatal(err)
			}
			check("after a settings save and a restart", restarted, warnings, tc.warnsOn)
		})
	}
}

// TestVoiceBNamesAnOpenAIProvider fails if voice B's model is not read from
// voice.gptlive.model, or resolves to anything but the OpenAI provider it
// names, which signs in by OpenAI workload identity with two ids (not
// secrets).
func TestVoiceBNamesAnOpenAIProvider(t *testing.T) {
	clearVoiceEnv(t)
	cfg, warnings, err := Load(writeConfig(t, `
providers:
  openai: {api: openai, auth: {kind: openai_wif, identity_provider_id: idp-example, service_account_id: sa-example}}
voice:
  engine: gptlive
  gptlive:
    model: openai/gpt-live-example
`))
	if err != nil {
		t.Fatal(err)
	}
	m, err := cfg.ResolveModel(RoleGPTLive, cfg.Voice.GPTLive.Model)
	if err != nil || m.Model != "gpt-live-example" || m.Config.Auth.IdentityProviderID != "idp-example" || m.Config.Auth.ServiceAccountID != "sa-example" {
		t.Fatalf("voice B resolved %+v, %v; want the file's model on the OpenAI provider's workload identity", m, err)
	}
	if slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, "gptlive") }) {
		t.Fatalf("unexpected voice B warning: %q", warnings)
	}
}

// TestVoiceCThinkModelComesFromTheConfig fails if voice C's think model is
// not read from voice.dgagent.think_model, or is set when the file names
// none, so the voice's own default would be overridden.
func TestVoiceCThinkModelComesFromTheConfig(t *testing.T) {
	clearVoiceEnv(t)
	cfg, _, err := Load(writeConfig(t, "voice:\n  dgagent:\n    think_model: google/gemini-3.1-flash-lite\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Voice.DGAgent.ThinkModel; got != "google/gemini-3.1-flash-lite" {
		t.Fatalf("voice.dgagent.think_model = %q, want the file's", got)
	}
	cfg, _, err = Load("")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Voice.DGAgent.ThinkModel; got != "" {
		t.Fatalf("voice.dgagent.think_model = %q by default, want empty, for the voice's own default", got)
	}
}

// TestVoiceCThinkModelIsChecked fails if a voice.dgagent.think_model voice C
// cannot start with passes without a warning naming the setting: one that
// is not provider/model, or deepgram/think-fast, which Deepgram refuses in a
// session opted out of its model training, as every voice C session is. It
// also fails if a good name is warned about.
func TestVoiceCThinkModelIsChecked(t *testing.T) {
	clearVoiceEnv(t)
	warned := func(model string) bool {
		t.Helper()
		_, warnings, err := Load(writeConfig(t, "speaker_enabled: true\nvoice:\n  enabled: true\n  engine: dgagent\n  dgagent:\n    think_model: \""+model+"\"\n"))
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range warnings {
			if strings.Contains(w, "voice.dgagent.think_model") {
				return true
			}
		}
		return false
	}
	for _, bad := range []string{"gemini-3.1-flash-lite", "google/", "/gemini", "google /gemini-3.1-flash-lite", "deepgram/think-fast", "Deepgram/Think-Fast"} {
		if !warned(bad) {
			t.Errorf("no warning names voice.dgagent.think_model for %q", bad)
		}
	}
	for _, good := range []string{"google/gemini-3.1-flash-lite", "deepgram/phonellm-mini-alpha-2-fp8", "aws_bedrock/anthropic/claude-sonnet"} {
		if warned(good) {
			t.Errorf("a warning names voice.dgagent.think_model for %q, which voice C takes", good)
		}
	}
}

// TestParseThinkModelSplitsAtTheFirstSlash fails if the provider/model
// parser that the config check and voice C share does not split at the
// first slash, so a model name that holds slashes loses its provider.
func TestParseThinkModelSplitsAtTheFirstSlash(t *testing.T) {
	provider, model, err := ParseThinkModel(" aws_bedrock/anthropic/claude-sonnet ")
	if err != nil || provider != "aws_bedrock" || model != "anthropic/claude-sonnet" {
		t.Fatalf("ParseThinkModel = %q, %q, %v, want aws_bedrock, anthropic/claude-sonnet", provider, model, err)
	}
}
