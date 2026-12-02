package main

import (
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// TestEverySpeakerVoiceAPlaysThroughReportsWhatPlayed fails if a speaker
// voice A plays through outside tests, the unit's (voice.SpeakerOf) or the
// replay's (taggingSpeaker), gives the voice input a playback that cannot
// report how much of it played: the Supervisor ends a request's continuation
// when the first fact's first frame played (audio.Playback.Played), and a
// playback that cannot tell counts it played once queued, the boundary Sol's
// second review of #225 refused (finding 1). Voices B and C drive their own
// turns, so no continuation reads their playbacks.
func TestEverySpeakerVoiceAPlaysThroughReportsWhatPlayed(t *testing.T) {
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return pacedSilence{rate: replaySpeakerRate}, replaySpeakerRate, nil
	}})
	t.Cleanup(func() { _ = out.Close() })
	for name, speaker := range map[string]voice.Speaker{
		"the unit's":   voice.SpeakerOf(out),
		"the replay's": newTaggingSpeaker(out, &replayLog{}),
	} {
		pb := speaker.Begin(audio.InputVoice, nil)
		if _, ok := pb.(interface{ Played() time.Duration }); !ok {
			t.Errorf("%s speaker gives the voice a %T, which does not report what played", name, pb)
		}
	}
}
