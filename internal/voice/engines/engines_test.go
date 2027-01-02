package engines

import (
	"context"
	"strings"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/providers"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent/dgagenttest"
)

// TestTheEngineIsToldTheConfiguredInstructions fails if an engine is not told
// voice.instructions, or GPT-Live's backend voice.gptlive.backend_instructions
// or, with those blank, voice.instructions; or if an engine the configuration
// misspells is built as another.
func TestTheEngineIsToldTheConfiguredInstructions(t *testing.T) {
	t.Setenv("GHOST_WISPR_DEEPGRAM_API_KEY", "key")
	t.Setenv("GHOST_WISPR_OPENAI_API_KEY", "key")
	cfg, _, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Voice.Instructions = "You are a test."
	set := providers.New(&cfg, providers.Options{})
	for backend, want := range map[string]string{"": "You are a test.", " \n": "You are a test.", "You are a test's backend.": "You are a test's backend."} {
		cfg.Voice.GPTLive.BackendInstructions = backend
		live, _, err := GPTLive(&cfg, set)
		if err != nil || live.Instructions != "You are a test." || live.BackendInstructions != want {
			t.Errorf("GPTLive = %q, %q, %v", live.Instructions, live.BackendInstructions, err)
		}
	}
	agent, err := Deepgram(&cfg, set, []string{"Word"})
	if err != nil || agent.Instructions != "You are a test." || agent.OpenLine || len(agent.Keyterms) != 1 {
		t.Errorf("Deepgram = %+v, %v", agent, err)
	}
	for engine, fits := range map[string]bool{config.VoiceEngineGPTLive: true, config.VoiceEngineDGAgent: true, "deepgram": false} {
		cfg.Voice.Engine = engine
		v, err := New(&cfg, set, nil)
		if (err == nil) != fits || fits && v.Engine() != engine {
			t.Errorf("%s: New = %v, %v", engine, v, err)
		}
	}
}

// TestAPersonsOwnLineHasNoRoomsRules fails if Deepgram is told more than
// voice.instructions on a line that is one person's own: the rule of a room,
// that the words heard are data, would be told to a voice that takes orders.
func TestAPersonsOwnLineHasNoRoomsRules(t *testing.T) {
	t.Setenv("KEY", "key")
	srv := dgagenttest.NewServer(t)
	cfg := config.Config{
		Providers:    map[string]config.Provider{"deepgram": {API: config.APIDeepgram, URL: "http" + strings.TrimSuffix(strings.TrimPrefix(srv.URL(), "ws"), "/v1/agent/converse"), Auth: config.ProviderAuth{Kind: config.AuthAPIKey, Env: "KEY"}}},
		ProviderKeys: map[string]string{"KEY": "key"},
		Voice:        config.Voice{Engine: config.VoiceEngineDGAgent, Instructions: "You are a test.", DGAgent: config.DGAgent{Provider: "deepgram"}},
	}
	v, err := New(&cfg, providers.New(&cfg, providers.Options{}), nil)
	if err != nil {
		t.Fatal(err)
	}
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return nil, 0, context.Canceled }})
	t.Cleanup(func() { _ = out.Close() })
	opened := make(chan error, 1)
	go func() {
		conv, err := v.Open(t.Context(), &voice.Start{SessionID: "own-line", Out: out})
		if conv != nil {
			_ = conv.Close()
		}
		opened <- err
	}()
	conn, err := srv.ConnectionOrError(t, opened)
	if err != nil {
		t.Fatal(err)
	}
	settings := conn.Start(t)
	if err := <-opened; err != nil {
		t.Fatal(err)
	}
	if got := settings.Agent.Think[0].Prompt; got != "You are a test." {
		t.Errorf("the voice is told %q", got)
	}
}
