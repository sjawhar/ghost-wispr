package config

import (
	"strings"
	"testing"
)

// TestAnAudioDirWithACommaIsRefused fails if an audio directory whose path
// holds a comma loads, from the config file or the environment, or is set
// by a change. A session's audio path lists its recordings separated by
// commas, so a recording in such a directory could not be found again: its
// refinement, its deletions' cuts and its Retry would fail. The control:
// the same directory without the comma loads.
func TestAnAudioDirWithACommaIsRefused(t *testing.T) {
	clearEnv(t)
	if _, _, err := Load(writeConfig(t, "audio_dir: /var/lib/ghost-wispr/audio,old\n")); err == nil ||
		!strings.Contains(err.Error(), "audio_dir") || !strings.Contains(err.Error(), "audio,old") || !strings.Contains(err.Error(), "comma") {
		t.Fatalf("Load with audio_dir /var/lib/ghost-wispr/audio,old: err = %v, want a refusal naming audio_dir, the directory and the comma", err)
	}
	if _, _, err := NewStore(writeConfig(t, "audio_dir: /var/lib/ghost-wispr/audio,old\n")); err == nil {
		t.Fatal("NewStore accepted audio_dir /var/lib/ghost-wispr/audio,old")
	}

	clearEnv(t)
	t.Setenv(EnvPrefix+"AUDIO_DIR", "/srv/audio,2026")
	if _, _, err := Load(""); err == nil || !strings.Contains(err.Error(), EnvPrefix+"AUDIO_DIR") || !strings.Contains(err.Error(), "audio,2026") {
		t.Fatalf("Load with %sAUDIO_DIR=/srv/audio,2026: err = %v, want a refusal naming the variable and the directory", EnvPrefix, err)
	}

	clearEnv(t)
	store, _, err := NewStore(writeConfig(t, "audio_dir: /var/lib/ghost-wispr/audio\n"))
	if err != nil {
		t.Fatalf("control: audio_dir /var/lib/ghost-wispr/audio: %v", err)
	}
	if got := store.Get().AudioDir; got != "/var/lib/ghost-wispr/audio" {
		t.Fatalf("control: the audio directory loaded as %q", got)
	}
	if err := store.Update(func(c *Config) { c.AudioDir = "/var/lib/ghost-wispr/audio,old" }); err == nil || !strings.Contains(err.Error(), "comma") {
		t.Fatalf("a change to audio_dir /var/lib/ghost-wispr/audio,old: err = %v, want a refusal naming the comma", err)
	}
	if got := store.Get().AudioDir; got != "/var/lib/ghost-wispr/audio" {
		t.Fatalf("the refused change left the audio directory %q", got)
	}
}
