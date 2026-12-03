package main

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// TestTheVoiceLinkIsInertUntilTheVoiceStarts fails if a gate closing, a
// Jabra press, a transcript, the floor or shutdown reaching the link before
// the voice is built panics or blocks.
func TestTheVoiceLinkIsInertUntilTheVoiceStarts(t *testing.T) {
	var link voiceLink
	link.GateClosed(1)
	link.Stop("Jabra button")
	link.OnTranscript(&voice.Transcript{Text: "Wispr, hello", GateOpen: true})
	link.OnUtteranceEnd(0, true, time.Now(), monoclock.Now())
	if err := link.WithFloor(t.Context(), func() {}); err != nil {
		t.Fatalf("WithFloor with no voice: %v", err)
	}
	link.Close()
}

type stubConcierge struct{ answers chan voice.PendingAnswer }

func (stubConcierge) Tools(*voice.Exchange) voice.ToolRunner         { return nil }
func (stubConcierge) Heard(context.Context, *voice.Exchange, string) {}
func (stubConcierge) Answer(context.Context, *voice.Exchange, string, voice.SayFunc) error {
	return nil
}
func (c stubConcierge) Answers() <-chan voice.PendingAnswer                   { return c.answers }
func (stubConcierge) Spoken(context.Context, string) error                    { return nil }
func (stubConcierge) Dropped(context.Context, string) error                   { return nil }
func (stubConcierge) Holds(context.Context, string) bool                      { return true }
func (stubConcierge) QuestionsAsked() uint64                                  { return 0 }
func (stubConcierge) NeverMind(context.Context, string, uint64) (bool, error) { return false, nil }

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
// not take them.
func TestKeytermsOnlyForNova3(t *testing.T) {
	base := deepgramKeyConfig("")
	cfg := &base
	cfg.Transcription.Model = "deepgram/nova-2"
	cfg.SpeakerEnabled, cfg.Voice.WakePhrases = true, []string{"Wispr"}
	if got := voiceKeyterms(cfg, nil); len(got) != 0 {
		t.Fatalf("keyterms %q for nova-2, want none", got)
	}
	cfg.Transcription.Model = "deepgram/nova-3-general"
	if got := voiceKeyterms(cfg, nil); !slices.Equal(got, []string{"Wispr", "Whisper"}) {
		t.Fatalf("keyterms %q for nova-3-general, want the wake phrase", got)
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
func (*closingsHeard) OnTranscript(*voice.Transcript)                       {}
func (*closingsHeard) OnUtteranceEnd(int, bool, time.Time, monoclock.Stamp) {}
func (*closingsHeard) WithFloor(_ context.Context, start func()) error      { start(); return nil }
func (*closingsHeard) Close()                                               {}
func (*closingsHeard) SessionStarted(string, uint64)                        {}
func (*closingsHeard) SessionEnded(string)                                  {}
func (c *closingsHeard) EnabledChanged() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.enabledChanges++
}
func (*closingsHeard) SessionsDeleted([]string) {}
func (*closingsHeard) SegmentsDeleted(string)   {}
func (*closingsHeard) Started()                 {}
func (*closingsHeard) RedCheckFailed()          {}

// TestAPauseStopsTheVoiceThroughTheGate fails if a pause or a light hold of
// the real capture gate does not reach the voice the link holds.
func TestAPauseStopsTheVoiceThroughTheGate(t *testing.T) {
	var link voiceLink
	heard := &closingsHeard{}
	link.set(heard)
	capture := newCaptureGate(nil, nil, nil)
	wireVoiceToCapture(capture, &link, nil)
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
