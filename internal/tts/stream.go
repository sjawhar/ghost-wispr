// Package tts is the unit's text-to-speech: the streaming engines on the
// provider and model the tts role names (NewEngine), the EngineProvider
// that collects an engine's speech into one clip, for POST /api/tts/speak and
// the voice's read-back, and the Orchestrator that plays it.
package tts

import (
	"context"
	"errors"

	"github.com/sjawhar/ghost-wispr/internal/audio"
)

// Engine synthesises speech as a stream.
type Engine interface {
	// Name names the engine in errors.
	Name() string
	// Format is the audio Stream emits: PCM16 mono at the engine's rate.
	Format() audio.AudioFormat
	// Stream synthesises text and calls emit with each PCM chunk as it
	// arrives, so the first audio plays before the whole text is
	// synthesised. A chunk may hold any number of bytes, and is the
	// engine's again once emit returns: emit copies what it keeps. Stream
	// returns once the text is synthesised, emit fails, or ctx ends.
	Stream(ctx context.Context, text string, emit func(pcm []byte) error) error
}

// ErrNoAudio is a synthesis that gave no audio: an engine whose answer held
// none, or no whole sample. Every engine's such failure wraps it, so a caller
// tells it from a refusal or a stall (errors.Is).
var ErrNoAudio = errors.New("the engine gave no audio")
