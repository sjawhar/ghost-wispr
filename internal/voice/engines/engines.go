// Package engines sets up the voice that a configuration's voice section
// names: the engine, its models, its sign-in and its instructions. Every
// program with a voice uses it.
package engines

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/providers"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
)

// New builds the voice cfg names for a line that is one person's own, such as
// a phone, signed in through set. keyterms are words Deepgram's speech-to-text
// listens for; GPT-Live takes none.
func New(cfg *config.Config, set *providers.Set, keyterms []string) (voice.Voice, error) {
	switch cfg.Voice.Engine {
	case config.VoiceEngineGPTLive:
		c, _, err := GPTLive(cfg, set)
		if err != nil {
			return nil, err
		}
		return gptlive.New(&c)
	case config.VoiceEngineDGAgent:
		c, err := Deepgram(cfg, set, keyterms)
		if err != nil {
			return nil, err
		}
		c.OpenLine = true
		return dgagent.New(c)
	default:
		return nil, fmt.Errorf("voice.engine %q is neither %s nor %s", cfg.Voice.Engine, config.VoiceEngineGPTLive, config.VoiceEngineDGAgent)
	}
}

// GPTLive is voice B's configuration, and the provider it signs in to:
// GPT-Live on the OpenAI provider voice.gptlive.model names, which hands each
// turn to voice.backend_model through Responses delegation.
func GPTLive(cfg *config.Config, set *providers.Set) (gptlive.Config, *providers.Provider, error) {
	backend := strings.TrimSpace(cfg.Voice.BackendModel)
	if backend == "" {
		return gptlive.Config{}, nil, errors.New("voice B: set voice.backend_model to the model GPT-Live hands its turns to")
	}
	p, model, err := set.Model(cfg, config.RoleGPTLive, cfg.Voice.GPTLive.Model)
	if err != nil {
		return gptlive.Config{}, nil, fmt.Errorf("voice B: %w", err)
	}
	if err := p.Ready(); err != nil {
		return gptlive.Config{}, nil, fmt.Errorf("voice B: %w", err)
	}
	told := cfg.Voice.GPTLive.BackendInstructions
	if strings.TrimSpace(told) == "" {
		told = cfg.Voice.Instructions
	}
	return gptlive.Config{URL: socketURL(p, "/live/sessions"), Model: model, BackendModel: backend,
		ReasoningEffort: cfg.Voice.GPTLive.ReasoningEffort, ServiceTier: cfg.Voice.GPTLive.ServiceTier, Token: p.Credential,
		Instructions: cfg.Voice.Instructions, BackendInstructions: told}, p, nil
}

// Deepgram is voice C's configuration, in a room: the key of the Deepgram provider
// voice.dgagent.provider names (Deepgram has no workload identity), and the
// model voice.dgagent.think_model names.
func Deepgram(cfg *config.Config, set *providers.Set, keyterms []string) (*dgagent.Config, error) {
	m, err := cfg.ResolveProvider(config.RoleVoiceAgent, cfg.Voice.DGAgent.Provider)
	if err != nil {
		return nil, fmt.Errorf("voice C: %w", err)
	}
	p, err := set.Get(m.Provider)
	if err != nil {
		return nil, fmt.Errorf("voice C: %w", err)
	}
	key, err := p.Credential(context.Background())
	if err != nil {
		return nil, fmt.Errorf("voice C: %w", err)
	}
	return &dgagent.Config{APIKey: key, URL: socketURL(p, "/v1/agent/converse"), Keyterms: keyterms,
		ThinkModel: cfg.Voice.DGAgent.ThinkModel, Instructions: cfg.Voice.Instructions}, nil
}

// socketURL is the WebSocket URL of path on a provider that names a url; ""
// when it names none, for the engine's default.
func socketURL(p *providers.Provider, path string) string {
	if p.URL == "" {
		return ""
	}
	return p.SocketURL() + path
}
