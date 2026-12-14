package config

import (
	"encoding/json"
	"maps"
	"path/filepath"
	"slices"
	"testing"
)

// piConfigPath is the office Pi's config, deploy/pi/files/ghost-wispr.yaml.
var piConfigPath = filepath.Join("..", "..", "deploy", "pi", "files", "ghost-wispr.yaml")

// TestTheShippedConfigsLoadWithNoWarning fails if the office Pi's config or
// the example config, with the keys their providers name set, starts with a
// warning: a removed setting left in, a role that names no provider, or a
// provider that cannot sign in. Either file would then ship a unit with a
// role quietly off.
func TestTheShippedConfigsLoadWithNoWarning(t *testing.T) {
	for _, path := range []string{
		piConfigPath,
		filepath.Join("..", "..", "ghost-wispr.yaml.example"),
	} {
		t.Run(filepath.Base(path), func(t *testing.T) {
			clearVoiceEnv(t)
			t.Setenv(EnvPrefix+"DEEPGRAM_API_KEY", "dg-1")
			t.Setenv(EnvPrefix+"OPENAI_API_KEY", "sk-1")
			cfg, warnings, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			// The OpenAI key is set for the example; the Pi signs in to
			// OpenAI by workload identity and reads none.
			var kept []string
			for _, w := range warnings {
				if cfg.Providers["openai"].Auth.Kind != AuthAPIKey && w == EnvPrefix+"OPENAI_API_KEY is set, but no provider's auth.env names it, so nothing reads it — name it in a provider's auth, or remove it." {
					continue
				}
				kept = append(kept, w)
			}
			if len(kept) > 0 {
				t.Fatalf("%s warned:\n%q", path, kept)
			}
			if len(cfg.Providers) == 0 || cfg.Summarization.Model == "" || cfg.Transcription.Model == "" {
				t.Fatalf("%s loaded no providers or roles: %+v", path, cfg.Providers)
			}
		})
	}
}

// TestThePiConfigHoldsTheDeepgramKeyReadOnly fails if the Pi's loaded
// provider configuration cannot serve Deepgram's api_key auth as read_only:
// the settings page could offer to replace the Secret Manager key.
func TestThePiConfigHoldsTheDeepgramKeyReadOnly(t *testing.T) {
	clearVoiceEnv(t)
	cfg, _, err := Load(piConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(cfg.Providers["deepgram"].Auth)
	if err != nil {
		t.Fatal(err)
	}
	var auth map[string]any
	if err := json.Unmarshal(raw, &auth); err != nil {
		t.Fatal(err)
	}
	if auth["kind"] != AuthAPIKey || auth["env"] != EnvPrefix+"DEEPGRAM_API_KEY" || auth["read_only"] != true {
		t.Errorf("the Pi's served Deepgram auth = %s, want api_key from %sDEEPGRAM_API_KEY with read_only true", raw, EnvPrefix)
	}
}

// TestThePiConfigSearchesOnVertexAI fails if the office Pi's config embeds for
// search with anything but gemini-embedding-2 on Vertex AI at global, signed
// in by the Pi's Google identity: the model and location of the vectors the Pi
// already holds, so a deploy embeds no session again.
func TestThePiConfigSearchesOnVertexAI(t *testing.T) {
	clearVoiceEnv(t)
	cfg, _, err := Load(piConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	m, err := cfg.ResolveModel(RoleEmbedding, cfg.Embedding.Model)
	if err != nil || m.Model != "gemini-embedding-2" || m.Config.API != APIVertex || m.Config.Location != "global" || m.Config.Auth.Kind != AuthGoogle {
		t.Errorf("search embeds with %q: %+v, %v; want gemini-embedding-2 on Vertex AI at global by Google sign-in", cfg.Embedding.Model, m, err)
	}
}

// piProviders are the office Pi's providers: the ones deploy/pi/accept-slice2.sh's
// A8 (expected_running_providers) checks the running process against.
var piProviders = []string{"deepgram", "openai", "vertex", "vertex-us"}

// TestThePiConfigNamesExactlyThePisProviders fails if the office Pi's config,
// read by the loader the unit runs, lacks one of piProviders or names another
// provider beside them, such as a model gateway, whose row on the settings page
// can read Fails. It names each missing or extra provider.
func TestThePiConfigNamesExactlyThePisProviders(t *testing.T) {
	clearVoiceEnv(t)
	cfg, _, err := Load(piConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range piProviders {
		if _, ok := cfg.Providers[name]; !ok {
			t.Errorf("%s names no provider %q", piConfigPath, name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Providers)) {
		if !slices.Contains(piProviders, name) {
			t.Errorf("%s names the provider %q, which is not one of the Pi's %q", piConfigPath, name, piProviders)
		}
	}
}

// TestThePiConfigLabelsItsGeminiSpendWithItsOwnerProjectAndStream fails if
// the office Pi's config does not name its Vertex AI providers vertex and
// vertex-us, or if a generate call on one of its Vertex AI providers would
// carry labels other than exactly owner sjawhar, project infra (the Dispatch
// project of the recorder's work) and stream agents-no-stream: Vertex AI copies
// them into Cloud Billing, which attributes the Pi's Gemini spend by them.
func TestThePiConfigLabelsItsGeminiSpendWithItsOwnerProjectAndStream(t *testing.T) {
	clearVoiceEnv(t)
	cfg, _, err := Load(piConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"vertex", "vertex-us"} {
		if p, ok := cfg.Providers[name]; !ok || p.API != APIVertex {
			t.Errorf("the Pi's config has no Vertex AI provider %s: %+v", name, p)
		}
	}
	want := map[string]string{"owner": "sjawhar", "project": "infra", "stream": "agents-no-stream"}
	for _, name := range slices.Sorted(maps.Keys(cfg.Providers)) {
		p := cfg.Providers[name]
		if p.API != APIVertex {
			continue
		}
		if got := p.GenerateLabels(); !maps.Equal(got, want) {
			t.Errorf("a generate call on %s carries the labels %v, want %v", name, got, want)
		}
	}
}

// TestThePiConfigTurnsEnvoyOnAtTheHub fails if the office Pi's config does not
// publish to the Envoy hub it names (envoy_enabled, envoy_hub_url), or does not
// have the Concierge ask an issue's agent through that hub's listener
// (concierge.envoy_url). With either off, a provision would turn it off on the
// Pi. deploy/pi/provision_models_test.sh checks that envoy_hub_url is the hub
// pi.env's PI_NATS_SERVER names.
func TestThePiConfigTurnsEnvoyOnAtTheHub(t *testing.T) {
	clearVoiceEnv(t)
	cfg, _, err := Load(piConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.EnvoyEnabled {
		t.Error("the Pi's config does not publish to Envoy (envoy_enabled: false); want it on")
	}
	if cfg.EnvoyHubURL == "" {
		t.Error("the Pi's config names no envoy_hub_url; want the hub's listener")
	}
	if cfg.Concierge.EnvoyURL != cfg.EnvoyHubURL {
		t.Errorf("the Pi's Concierge asks agents through %q; want the hub's listener, envoy_hub_url %q", cfg.Concierge.EnvoyURL, cfg.EnvoyHubURL)
	}
}
