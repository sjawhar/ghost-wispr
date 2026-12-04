package voice

import (
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

func loopActHooks(t *testing.T, r *loopRig) tools.ActHooks {
	t.Helper()
	eventually(t, "act hooks", func() bool { r.tools.mu.Lock(); defer r.tools.mu.Unlock(); return len(r.tools.hooks) > 0 })
	r.tools.mu.Lock()
	defer r.tools.mu.Unlock()
	return r.tools.hooks[len(r.tools.hooks)-1]
}

// This fails if the quiet timer ignores the function set's outstanding act.
func TestAWriteWindowKeepsTheExchangeOpen(t *testing.T) {
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			c := r.wake("write a comment")
			r.tools.mu.Lock()
			r.tools.busy = true
			r.tools.mu.Unlock()
			r.clock.Advance(20 * time.Second)
			if !r.exchangeOpen() || c.muted() {
				t.Fatal("exchange closed during write")
			}
			r.tools.mu.Lock()
			r.tools.busy = false
			r.tools.mu.Unlock()
			r.clock.Advance(loopCheckEvery)
			eventually(t, "exchange closes after write", func() bool { return !r.exchangeOpen() })
		})
	}
}

func TestActHooksHoldAudioAndCancelOnConsent(t *testing.T) {
	r := newLoopRig(t, true, nil)
	c := r.wake("write a comment")
	h := loopActHooks(t, r)
	if h.Context == nil || h.Context.Err() != nil {
		t.Fatal("missing active context")
	}
	h.HoldVoiceAudio(true)
	if !c.isHeld() {
		t.Fatal("voice not held")
	}
	h.HoldVoiceAudio(false)
	if c.isHeld() {
		t.Fatal("voice not released between sentences")
	}
	r.closeGate()
	select {
	case <-h.Context.Done():
	case <-time.After(time.Second):
		t.Fatal("consent did not cancel act")
	}
}

// The fake voice drops held frames itself, and writes a tone to the real
// Output when released; observing the Output catches a missing hold or release.
func TestTheVoiceIsHeardInTheWindowBetweenSentences(t *testing.T) {
	r := newLoopRig(t, true, nil)
	c := r.wake("write a comment")
	h := loopActHooks(t, r)
	h.HoldVoiceAudio(true)
	held := c.startSpeaking(t)
	c.endSpeaking(t, held)
	never(t, "voice audio during readback", 100*time.Millisecond, func() bool { return len(r.voiceSpeeches()) > 0 })
	h.HoldVoiceAudio(false)
	r.clock.Advance(3 * time.Second)
	playing := c.startSpeaking(t)
	eventually(t, "voice audio in the write window", func() bool { return len(r.voiceSpeeches()) > 0 })
	c.endSpeaking(t, playing)
}

func TestAWakeDuringTheWindowKeepsTheAct(t *testing.T) {
	r := newLoopRig(t, true, nil)
	r.wake("write a comment")
	h := loopActHooks(t, r)
	r.tools.mu.Lock()
	r.tools.busy = true
	r.tools.mu.Unlock()
	r.clock.Advance(3 * time.Second)
	r.hear("Wispr, please continue", true)
	if h.Context.Err() != nil || !r.exchangeOpen() {
		t.Fatal("wake cancelled the active act")
	}
}

func TestActAndBetweenExchangeHoldsCompose(t *testing.T) {
	r := newLoopRig(t, true, nil)
	c := r.wake("write a comment")
	h := loopActHooks(t, r)
	h.HoldVoiceAudio(true)
	r.quiet()
	eventually(t, "the exchange to end", func() bool { return !r.exchangeOpen() })
	h.HoldVoiceAudio(false)
	if !c.isHeld() {
		t.Fatal("releasing the act also released the between-exchange hold")
	}
	h.HoldVoiceAudio(true)
	r.hear("Wispr, another question", true)
	eventually(t, "the new exchange", r.exchangeOpen)
	if !c.isHeld() {
		t.Fatal("the wake released the act's hold")
	}
	h.HoldVoiceAudio(false)
	if c.isHeld() {
		t.Fatal("the last release did not free voice audio")
	}
}

func TestActErrorSoundStopsAtConsent(t *testing.T) {
	r := newLoopRig(t, true, func(c *LoopConfig, _ *loopRig) { c.Red = func() bool { return true } })
	r.wake("write a comment")
	h := loopActHooks(t, r)
	h.ErrorSound()
	eventually(t, "one error sound", func() bool { return r.count("error_sound") == 1 })
	r.closeGate()
	h.ErrorSound()
	never(t, "error sound after consent", 100*time.Millisecond, func() bool { return r.count("error_sound") > 1 })
}
