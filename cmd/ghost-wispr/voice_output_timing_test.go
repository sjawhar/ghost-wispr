package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// Both engines listen to the same Output. Each completed speech must produce
// one timing line, whether the loop or an external TTS request owns it.
func TestSharedVoiceOutputTimesEachSpeechEndOnce(t *testing.T) {
	output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return &pacedSilence{rate: 48000}, 48000, nil
	}})
	t.Cleanup(func() { _ = output.Close() })
	var mu sync.Mutex
	ends := map[uint64]int{}
	var link voiceLink
	if err := startVoice(&voiceDeps{
		output: output, tap: voice.NewTap(), concierge: stubConcierge{answers: make(chan voice.PendingAnswer)}, link: &link,
		engine:  func() string { return config.VoiceEngineGPTLive },
		session: func() string { return "meeting" },
		timing: func(event, _ string, _ monoclock.Stamp, kv ...any) {
			if event != "speech_end" {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			for i := 0; i+1 < len(kv); i += 2 {
				if kv[i] == "speech" {
					ends[kv[i+1].(uint64)]++
				}
			}
		},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(link.Close)
	for _, owner := range []any{uint64(1), nil} {
		pb := output.Begin(audio.InputVoice, owner)
		for range 5 {
			if err := pb.Write(context.Background(), make([]byte, 960), voice.ChimeFormat); err != nil {
				t.Fatal(err)
			}
		}
		if err := pb.Drain(context.Background()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(200 * time.Millisecond)
		output.FlushSpeech()
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ends) != 2 {
		t.Fatalf("timed %d speeches, want 2: %v", len(ends), ends)
	}
	for id, n := range ends {
		if n != 1 {
			t.Errorf("speech %d has %d speech_end lines, want 1", id, n)
		}
	}
}
