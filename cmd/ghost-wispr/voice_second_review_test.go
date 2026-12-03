package main

import (
	"context"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

func TestEngineChangeKeepsRecentRoomWithoutProcessingWakeTwice(t *testing.T) {
	for _, engineName := range []string{config.VoiceEngineTTS, config.VoiceEngineDGAgent, config.VoiceEngineGPTLive} {
		t.Run(engineName, func(t *testing.T) {
			out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return nil, 0, context.Canceled }})
			t.Cleanup(func() { _ = out.Close() })
			opened := make(chan *voice.Start, 4)
			now := time.Now()
			loop := voice.NewLoop(&voice.LoopConfig{
				Voice:  func() (voice.Voice, error) { return loopVoice{opened: opened}, nil },
				Output: out, Tap: voice.NewTap(), Detector: transcript.New([]string{"Wispr"}),
				Session: func() string { return "meeting" }, Clock: func() time.Time { return now },
			})
			t.Cleanup(loop.Close)
			engine := &settableEngine{engine: engineName}
			sup := &sideCalls{}
			switcher := newEngineSwitch(loop, sup, engine.get)
			switcher.OnTranscript(roomResult("This expired room context must not be seeded."))
			now = now.Add(3 * time.Minute)
			switcher.OnTranscript(roomResult("The release budget is fifty dollars."))
			switcher.OnTranscript(roomResult("Wispr, remember the deadline is Friday."))
			if engineName == config.VoiceEngineGPTLive {
				select {
				case <-opened:
				case <-time.After(2 * time.Second):
					t.Fatal("control: loop wake did not open")
				}
				switcher.Stop("Jabra button")
			} else {
				if !floorFree(loop) {
					t.Fatal("remembering legacy words processed their wake")
				}
				select {
				case <-opened:
					t.Fatal("legacy wake also opened the loop")
				default:
				}
			}
			engine.set(config.VoiceEngineGPTLive)
			switcher.OnTranscript(roomResult("Wispr, what was the budget?"))
			select {
			case start := <-opened:
				counts := map[string]int{}
				for _, turn := range start.Seed.Recent {
					counts[turn.Text]++
				}
				for _, text := range []string{"The release budget is fifty dollars.", "Wispr, remember the deadline is Friday.", "Wispr, what was the budget?"} {
					if counts[text] != 1 {
						t.Errorf("seed %q count = %d, want 1", text, counts[text])
					}
				}
				if counts["This expired room context must not be seeded."] != 0 {
					t.Error("room seed exceeds two minutes")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("GPT-Live did not open after engine change")
			}
			select {
			case <-opened:
				t.Fatal("wake processed twice")
			default:
			}
		})
	}
}
