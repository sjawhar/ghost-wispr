package main

import (
	"context"
	"errors"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/tts"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// readbackSpeaker plays one synthesized sentence on the shared voice input.
type readbackSpeaker struct {
	provider interface {
		Synthesize(context.Context, tts.SpeechRequest) (*tts.SpeechResponse, error)
	}
	output *audio.Output
}

func (s *readbackSpeaker) Say(ctx context.Context, text string) (monoclock.Stamp, error) {
	if s.provider == nil || s.output == nil {
		return monoclock.Stamp{}, errors.New("readback: speaker is unavailable")
	}
	speech, err := s.provider.Synthesize(ctx, tts.SpeechRequest{Text: text})
	if err != nil {
		return monoclock.Stamp{}, err
	}
	if speech == nil || len(speech.Audio) == 0 {
		return monoclock.Stamp{}, errors.New("readback: synthesis returned no audio")
	}
	if err := ctx.Err(); err != nil {
		return monoclock.Stamp{}, err
	}
	// A sentence must own its speech end: queued voice audio otherwise
	// makes Output report the first playback's owner for both playbacks.
	owner := new(byte)
	ended := make(chan audio.SpeechEvent, 1)
	remove := s.output.OnSpeech(func(event audio.SpeechEvent) {
		if event.Input == audio.InputVoice && event.Owner == owner && !event.Started {
			select {
			case ended <- event:
			default:
			}
		}
	})
	defer remove()
	s.output.Cancel(audio.InputVoice)
	p := s.output.Begin(audio.InputVoice, owner)
	if err := p.WriteAll(ctx, speech.Audio, speech.Format); err != nil {
		return monoclock.Stamp{}, err
	}
	if err := p.Drain(ctx); err != nil {
		return monoclock.Stamp{}, err
	}
	select {
	case <-ctx.Done():
		return monoclock.Stamp{}, ctx.Err()
	case event := <-ended:
		if event.Cancelled {
			return monoclock.Stamp{}, audio.ErrCancelled
		}
		if event.AudibleEnd.IsZero() {
			return monoclock.Stamp{}, tools.ErrNoAudibleEnd
		}
		return monoclock.Stamp{Wall: event.AudibleEnd, Mono: event.AudibleEndMono}, nil
	}
}
