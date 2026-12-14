package gptlive

import (
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

func TestCancelledSpeechEndSurvivesHoldRelease(t *testing.T) {
	for _, bounded := range []bool{false, true} {
		for _, releaseFirst := range []bool{false, true} {
			name := "ordinary"
			if bounded {
				name = "bounded"
			}
			if releaseFirst {
				name += "/release before callback"
			} else {
				name += "/callback before release"
			}
			t.Run(name, func(t *testing.T) {
				out := audio.NewOutput(audio.OutputConfig{})
				t.Cleanup(func() { _ = out.Close() })
				s, _ := openLifecycleSession(t, out, nil)
				id := speechOwners.Add(1)
				s.mu.Lock()
				active := &speech{id: id, playback: out.Begin(audio.InputVoice, id), savedIndex: -1, transcriptBounded: bounded, done: make(chan struct{})}
				s.current = active
				s.speeches[id] = active
				s.mu.Unlock()
				s.onSpeech(audio.SpeechEvent{Owner: id, Started: true, At: time.Now()})
				lifecycleEvent(t, s, voice.SpeechStarted)
				s.HoldAudio(true)
				if releaseFirst {
					s.HoldAudio(false)
				}
				s.onSpeech(audio.SpeechEvent{Owner: id, Cancelled: true, At: time.Now()})
				if !releaseFirst {
					s.HoldAudio(false)
				}
				// A consumed owner must not accept a repeated delayed callback.
				s.onSpeech(audio.SpeechEvent{Owner: id, Cancelled: true, At: time.Now()})
				s.emit(&voice.TalkEvent{Kind: voice.Heard, Text: "callback barrier"})
				ended := 0
				for event := range s.Events() {
					if event.Kind == voice.SpeechEnded && event.Speech == id {
						ended++
					}
					if event.Kind == voice.Heard {
						break
					}
				}
				if ended != 1 {
					t.Fatalf("cancelled owner %d delivered %d end events, want 1", id, ended)
				}
			})
		}
	}
}
