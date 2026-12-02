package gptlive

import (
	"context"
	"errors"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// Supervised keeps the old Supervisor selection buildable until S1-6 moves
// cmd/ghost-wispr to the K1 Voice interface. It deliberately does not adapt
// an Exchange into a Responses delegation: that production loop belongs to
// S1-6.
type Supervised struct{}

var _ voice.SupervisedVoice = (*Supervised)(nil)

// NewSupervised returns the temporary old-Supervisor adapter.
func NewSupervised(cfg Config) (*Supervised, error) {
	if cfg.Token == nil {
		return nil, errors.New("gptlive: no access token source")
	}
	return &Supervised{}, nil
}

// Open rejects the obsolete Supervisor protocol rather than recreating the
// removed client-delegation loop.
func (*Supervised) Open(context.Context, *voice.Exchange) (voice.SupervisedSession, error) {
	return nil, errors.New("gptlive: Responses delegation requires S1-6 K1 wiring")
}
