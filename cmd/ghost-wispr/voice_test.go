package main

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/meeting"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// TestTheVoiceLinkIsInertUntilTheVoiceStarts fails if a gate closing, a
// Jabra press, a transcript, a fact of the meeting stream, a line delete, the
// floor or shutdown reaching the link before the voice is built panics or
// blocks.
func TestTheVoiceLinkIsInertUntilTheVoiceStarts(t *testing.T) {
	var link voiceLink
	link.GateClosed(1)
	link.Stop("Jabra button")
	link.Heard(&voice.Transcript{Text: "Wispr, hello", GateOpen: true})
	link.Apply(meeting.Ended{Session: "s1"})
	link.SegmentsDeleted("s1", []storage.ErasedSpan{{To: time.Now()}})
	link.OnUtteranceEnd(0, true, time.Now(), monoclock.Now())
	if err := link.WithFloor(t.Context(), func() {}); err != nil {
		t.Fatalf("WithFloor with no voice: %v", err)
	}
	link.Close()
}

// TestVoiceCTakesTheKeyTheWakePhrasesAndTheThinkModel fails if voice C is
// not built with the unit's Deepgram key, the wake phrases as Flux keyterms,
// so Deepgram hears the name the room calls it by, and the think model
// voice.dgagent.think_model names.
func TestVoiceCTakesTheKeyTheWakePhrasesAndTheThinkModel(t *testing.T) {
	key := strings.Repeat("k", 8)
	base := deepgramKeyConfig(key)
	cfg := &base
	cfg.Voice = config.Voice{
		Enabled: true, Engine: config.VoiceEngineDGAgent, WakePhrases: []string{"Wispr", "Ghost Wispr"},
		DGAgent: config.DGAgent{Provider: "deepgram", ThinkModel: "google/gemini-3.1-flash-lite"},
	}
	c, err := voiceCConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if c.APIKey != key {
		t.Errorf("voice C's key = %q, want the unit's Deepgram key", c.APIKey)
	}
	if want := transcript.Keyterms(cfg.Voice.WakePhrases, nil); !slices.Equal(c.Keyterms, want) {
		t.Errorf("voice C's keyterms = %q, want the wake phrases %q", c.Keyterms, want)
	}
	if c.ThinkModel != "google/gemini-3.1-flash-lite" {
		t.Errorf("voice C's think model = %q, want voice.dgagent.think_model's", c.ThinkModel)
	}
}

// TestKeytermsOnlyForNova3 fails if keyterms go to a Deepgram model that does
// not take them, as voiceKeyterms gives them and as the live stream's dials
// read them (newLiveKeyterms), or if with no project keys a dial does not
// read the wake phrases alone.
func TestKeytermsOnlyForNova3(t *testing.T) {
	base := deepgramKeyConfig("")
	cfg := &base
	cfg.Transcription.Model = "deepgram/nova-2"
	cfg.SpeakerEnabled, cfg.Voice.WakePhrases = true, []string{"Wispr"}
	if got := voiceKeyterms(cfg, nil); len(got) != 0 {
		t.Fatalf("keyterms %q for nova-2, want none", got)
	}
	if newLiveKeyterms(cfg, nil) != nil {
		t.Fatal("the live stream's dials read keyterms on nova-2, want none")
	}
	cfg.Transcription.Model = "deepgram/nova-3-general"
	if got := voiceKeyterms(cfg, nil); !slices.Equal(got, []string{"Wispr", "Whisper"}) {
		t.Fatalf("keyterms %q for nova-3-general, want the wake phrase", got)
	}
	if live := newLiveKeyterms(cfg, nil); live == nil || !slices.Equal(live(), []string{"Wispr", "Whisper"}) {
		t.Fatal("with no project keys, the live stream's dials on nova-3-general do not read the wake phrase alone")
	}
}

// closingsHeard is a voice that records the gate closings it hears.
type closingsHeard struct {
	mu       sync.Mutex
	closings []int
	stops    []string
	// enabledChanges counts the settings changes of voice.enabled it heard.
	enabledChanges int
}

func (c *closingsHeard) GateClosed(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closings = append(c.closings, n)
}

func (c *closingsHeard) Stop(reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stops = append(c.stops, reason)
}
func (*closingsHeard) Heard(*voice.Transcript) {}

// Apply runs a barrier in its place, as the loop does, and keeps no other fact.
func (*closingsHeard) Apply(f any) {
	if b, ok := f.(meeting.Barrier); ok {
		b.Run()
	}
}
func (*closingsHeard) OnUtteranceEnd(int, bool, time.Time, monoclock.Stamp) {}
func (*closingsHeard) WithFloor(_ context.Context, start func()) error      { start(); return nil }
func (*closingsHeard) Close()                                               {}
func (c *closingsHeard) EnabledChanged() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.enabledChanges++
}
func (*closingsHeard) SessionsDeleted([]string)                     {}
func (*closingsHeard) SegmentsDeleted(string, []storage.ErasedSpan) {}
func (*closingsHeard) Started()                                     {}
func (*closingsHeard) RedCheckFailed()                              {}
func (*closingsHeard) Deliver(context.Context, *envoy.Message) error {
	return nil
}
func (*closingsHeard) MidAnswerGaps() int64 { return 0 }

// TestAPauseStopsTheVoiceThroughTheGate fails if a pause or a light hold of
// the real capture gate does not reach the voice the link holds.
func TestAPauseStopsTheVoiceThroughTheGate(t *testing.T) {
	var link voiceLink
	heard := &closingsHeard{}
	link.set(heard)
	capture := newCaptureGate(nil, nil, nil)
	wireVoiceToCapture(capture, &link)
	capture.Pause()
	capture.Resume()
	waitOpen(t, capture)
	capture.HoldForLight()
	deadline := time.Now().Add(time.Second)
	for {
		heard.mu.Lock()
		got := slices.Clone(heard.closings)
		heard.mu.Unlock()
		if slices.Equal(got, []int{1, 2}) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the voice heard closings %v after a pause and a light hold, want [1 2]", got)
		}
		time.Sleep(time.Millisecond)
	}
}
