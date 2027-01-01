package engines

import (
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/providers"
)

// TestTheEngineIsToldTheConfiguredInstructions fails if an engine, or
// GPT-Live's backend, is not told voice.instructions, or if an engine the
// configuration misspells is built as another.
func TestTheEngineIsToldTheConfiguredInstructions(t *testing.T) {
	t.Setenv("GHOST_WISPR_DEEPGRAM_API_KEY", "key")
	t.Setenv("GHOST_WISPR_OPENAI_API_KEY", "key")
	cfg, _, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Voice.Instructions = "You are a test."
	set := providers.New(&cfg, providers.Options{})
	live, _, err := GPTLive(&cfg, set)
	if err != nil || live.Instructions != "You are a test." || live.BackendInstructions != "You are a test." {
		t.Errorf("GPTLive = %q, %q, %v", live.Instructions, live.BackendInstructions, err)
	}
	agent, err := Deepgram(&cfg, set, []string{"Word"})
	if err != nil || agent.Instructions != "You are a test." || len(agent.Keyterms) != 1 {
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
