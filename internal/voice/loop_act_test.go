package voice

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

func loopActHooks(t *testing.T, r *loopRig) tools.ActHooks {
	t.Helper()
	eventually(t, "act hooks", func() bool { r.tools.mu.Lock(); defer r.tools.mu.Unlock(); return len(r.tools.hooks) > 0 })
	eventually(t, "conversation attached", func() bool {
		r.l.mu.Lock()
		defer r.l.mu.Unlock()
		return r.l.ex != nil && r.l.ex.talk != nil && r.l.ex.talk.conv != nil
	})
	r.tools.mu.Lock()
	defer r.tools.mu.Unlock()
	return r.tools.hooks[len(r.tools.hooks)-1]
}

// This fails if the quiet timer ignores the function set's outstanding act.
func TestAWriteWindowKeepsTheExchangeOpen(t *testing.T) {
	runParallel(t)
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
	runParallel(t)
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

func TestActHoldBeforeVoiceOpenIsApplied(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	r.voice.mu.Lock()
	r.voice.openGate = gate
	r.voice.mu.Unlock()
	r.hear("Wispr, write a comment", true)
	eventually(t, "act hooks before open", func() bool {
		r.tools.mu.Lock()
		defer r.tools.mu.Unlock()
		return len(r.tools.hooks) > 0
	})
	r.tools.mu.Lock()
	h := r.tools.hooks[len(r.tools.hooks)-1]
	r.tools.mu.Unlock()
	h.HoldVoiceAudio(true)
	release()
	c := r.waitOpen()
	eventually(t, "hold applied when voice opens", c.isHeld)
	h.HoldVoiceAudio(false)
	if c.isHeld() {
		t.Fatal("voice not released after open")
	}
}

// A sentence-only hold releases audio after the sentence ends.
// The write runner separately holds the cancellation window.
func TestTheVoiceIsHeardAfterASentenceOnlyHold(t *testing.T) {
	runParallel(t)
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
	eventually(t, "voice audio after the sentence-only hold", func() bool { return len(r.voiceSpeeches()) > 0 })
	c.endSpeaking(t, playing)
}

func TestQueuedTextKeepsBackendDropAttributionAcrossTheWindow(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	c := r.wake("write a comment")
	h := loopActHooks(t, r)

	// The first event was emitted before the hold, but reaches the loop after it.
	h.HoldCancelWindow(true)
	if !c.send(TalkEvent{Kind: Said, Speech: 101, Fragment: "before", Text: "Before."}) ||
		!c.send(TalkEvent{Kind: Delivered, Speech: 101, Fragments: []string{"before"}, Outcome: OutcomeConfirmed}) ||
		!c.send(TalkEvent{Kind: Said, Speech: 102, Fragment: "interrupted", Text: "Interrupted."}) ||
		!c.send(TalkEvent{Kind: Delivered, Speech: 102, Fragments: []string{"interrupted"}, Outcome: OutcomeUnknown}) {
		t.Fatal("the pre-hold events did not reach the loop")
	}
	h.HoldCancelWindow(false)
	if !c.send(TalkEvent{Kind: Said, Speech: 103, Fragment: "unconfirmed", Text: "Unconfirmed."}) ||
		!c.send(TalkEvent{Kind: Delivered, Speech: 103, Fragments: []string{"unconfirmed"}, Outcome: OutcomeUnknown}) {
		t.Fatal("the late unconfirmed event did not reach the loop")
	}
	// This event was emitted after a wake, even if another hold is active now.
	h.HoldCancelWindow(true)
	if !c.send(TalkEvent{Kind: Said, Speech: 104, Fragment: "after", Text: "After."}) ||
		!c.send(TalkEvent{Kind: Delivered, Speech: 104, Fragments: []string{"after"}, Outcome: OutcomeConfirmed}) {
		t.Fatal("the post-wake event did not reach the loop")
	}
	h.HoldCancelWindow(false)
	r.quiet()
	drainRecord(t, r)
	rows := r.rec.rows("said")
	if len(rows) != 4 {
		t.Fatalf("got %d said rows, want 4: %+v", len(rows), rows)
	}
	for i, want := range []struct {
		text   string
		status string
	}{{"Before.", ""}, {"Interrupted.", storage.VoiceDeliveryUnknown}, {"Unconfirmed.", storage.VoiceDeliveryUnknown}, {"After.", ""}} {
		if rows[i].Text != want.text || rows[i].Status != want.status || rows[i].Held {
			t.Errorf("row %d = %+v, want text %q status %q and not held", i, rows[i], want.text, want.status)
		}
	}
}

func TestInterruptedSpeechUpdatesAnAlreadyStoredRow(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	c := r.wake("write an issue")
	c.setPending(1)
	if !c.send(TalkEvent{Kind: Said, Speech: 301, Fragment: "interrupted", Text: "Possibly heard."}) {
		t.Fatal("the speech event did not reach the loop")
	}
	c.barrier(t)
	r.quiet()
	drainRecord(t, r)
	before := r.rec.rows("said")
	if len(before) != 1 || before[0].Status != storage.VoiceDeliveryPending {
		t.Fatalf("pending control = %+v", before)
	}
	if !c.send(TalkEvent{Kind: Delivered, Speech: 301, Fragments: []string{"interrupted"}, Outcome: OutcomeUnknown}) {
		t.Fatal("the interrupted-speech event did not reach the loop")
	}
	c.barrier(t)
	r.clock.Advance(loopSaidSettle)
	drainRecord(t, r)
	after := r.rec.rows("said")
	if len(after) != 1 || after[0].Status != storage.VoiceDeliveryUnknown || after[0].Held {
		t.Fatalf("interrupted speech = %+v", after)
	}
}

func TestAWakeDuringTheWindowKeepsTheAct(t *testing.T) {
	runParallel(t)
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
	runParallel(t)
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
	runParallel(t)
	r := newLoopRig(t, true, func(c *LoopConfig, _ *loopRig) { c.Red = func() bool { return true } })
	r.wake("write a comment")
	h := loopActHooks(t, r)
	h.ErrorSound("sess-1", "a1")
	eventually(t, "one error sound", func() bool { return r.count("error_sound") == 1 })
	r.closeGate()
	h.ErrorSound("sess-1", "a1")
	never(t, "error sound after consent", 100*time.Millisecond, func() bool { return r.count("error_sound") > 1 })
}

type actTimedDevice struct{}

func (*actTimedDevice) Write(p []int16) error {
	time.Sleep(time.Duration(len(p)) * time.Second / 48000)
	return nil
}
func (*actTimedDevice) Drop() (int, error)            { return 0, nil }
func (*actTimedDevice) Close() error                  { return nil }
func (*actTimedDevice) Delay() (time.Duration, error) { return 0, nil }

// The act's chime end must come from the Output's own completed speech, not
// from queuing the first frame or from a different sound.
func TestActErrorSoundTimesItsOwnAudibleEnd(t *testing.T) {
	handler := &actTimingHandler{records: make(chan slog.Record, 4)}
	previous := slog.Default()
	slog.SetDefault(slog.New(handler))
	t.Cleanup(func() { slog.SetDefault(previous) })
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return &actTimedDevice{}, 48000, nil
	}})
	t.Cleanup(func() { _ = out.Close() })
	ends := make(chan audio.SpeechEvent, 4)
	remove := out.OnSpeech(func(e audio.SpeechEvent) {
		if e.Input == audio.InputChime && !e.Started {
			ends <- e
		}
	})
	t.Cleanup(remove)
	l := NewLoop(&LoopConfig{Output: out, Red: func() bool { return true }})
	t.Cleanup(l.Close)
	h := l.hooksOf(&talk{sessionID: "sess-1", actCtx: context.Background()})
	h.ErrorSound("sess-1", "a1")
	select {
	case record := <-handler.records:
		t.Fatalf("timed queued chime before its end: %v", record)
	default:
	}
	var end audio.SpeechEvent
	select {
	case end = <-ends:
	case <-time.After(3 * time.Second):
		t.Fatal("missing chime speech end")
	}
	if end.Cancelled || end.AudibleEnd.IsZero() || end.AudibleEndMono == 0 {
		t.Fatalf("control: chime has no audible end: %+v", end)
	}
	select {
	case record := <-handler.records:
		got := map[string]any{}
		record.Attrs(func(a slog.Attr) bool { got[a.Key] = a.Value.Any(); return true })
		want := map[string]any{"event": "failure_chime_end", "session_id": "sess-1", "act": "a1", "at_mono_ns": end.AudibleEndMono}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("chime timing %+v, want %+v", got, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing chime timing")
	}
}

// A device with no position account can play the entire sound, but must not
// give the driver an invented audible end.
func TestActErrorSoundWithoutDeviceTimingHasNoAudibleEnd(t *testing.T) {
	handler := &actTimingHandler{records: make(chan slog.Record, 4)}
	previous := slog.Default()
	slog.SetDefault(slog.New(handler))
	t.Cleanup(func() { slog.SetDefault(previous) })
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return &reviewPacedDevice{}, 48000, nil
	}})
	t.Cleanup(func() { _ = out.Close() })
	ends := make(chan audio.SpeechEvent, 1)
	remove := out.OnSpeech(func(e audio.SpeechEvent) {
		if e.Input == audio.InputChime && !e.Started {
			ends <- e
		}
	})
	t.Cleanup(remove)
	l := NewLoop(&LoopConfig{Output: out, Red: func() bool { return true }})
	t.Cleanup(l.Close)
	h := l.hooksOf(&talk{sessionID: "sess-1", actCtx: context.Background()})
	h.ErrorSound("sess-1", "a1")
	select {
	case end := <-ends:
		if end.Cancelled || !end.AudibleEnd.IsZero() || end.AudibleEndMono != 0 {
			t.Fatalf("control: expected an untimed completed sound: %+v", end)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing chime speech end")
	}
	select {
	case record := <-handler.records:
		t.Fatalf("untimed chime produced act timing: %v", record)
	case <-time.After(300 * time.Millisecond):
	}
}

// Closing consent during a chime must cancel it and must never publish a
// completed audible end for the interrupted act.
func TestActErrorSoundCutByConsentHasNoAudibleEnd(t *testing.T) {
	handler := &actTimingHandler{records: make(chan slog.Record, 4)}
	previous := slog.Default()
	slog.SetDefault(slog.New(handler))
	t.Cleanup(func() { slog.SetDefault(previous) })
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return &actTimedDevice{}, 48000, nil
	}})
	t.Cleanup(func() { _ = out.Close() })
	starts := make(chan struct{}, 1)
	ends := make(chan audio.SpeechEvent, 1)
	remove := out.OnSpeech(func(e audio.SpeechEvent) {
		if e.Input != audio.InputChime {
			return
		}
		if e.Started {
			starts <- struct{}{}
		} else {
			ends <- e
		}
	})
	t.Cleanup(remove)
	l := NewLoop(&LoopConfig{Output: out, Red: func() bool { return true }})
	t.Cleanup(l.Close)
	h := l.hooksOf(&talk{sessionID: "sess-1", actCtx: context.Background()})
	h.ErrorSound("sess-1", "a1")
	select {
	case <-starts:
	case <-time.After(3 * time.Second):
		t.Fatal("chime never started")
	}
	l.GateClosed(1)
	select {
	case end := <-ends:
		if !end.Cancelled {
			t.Fatalf("control: consent did not cut the sound: %+v", end)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing cancelled chime end")
	}
	select {
	case record := <-handler.records:
		t.Fatalf("cancelled chime produced act timing: %v", record)
	case <-time.After(300 * time.Millisecond):
	}
}

type actTimingHandler struct{ records chan slog.Record }

func (*actTimingHandler) Enabled(context.Context, slog.Level) bool { return true }

//nolint:gocritic // slog.Handler requires a value.
func (h *actTimingHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "voice act timing" {
		h.records <- r.Clone()
	}
	return nil
}
func (h *actTimingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *actTimingHandler) WithGroup(string) slog.Handler      { return h }

func TestActTimingLogCarriesOnlyIdentifiersAndMonotonicTime(t *testing.T) {
	handler := &actTimingHandler{records: make(chan slog.Record, 3)}
	previous := slog.Default()
	slog.SetDefault(slog.New(handler))
	t.Cleanup(func() { slog.SetDefault(previous) })
	r := newLoopRig(t, true, nil)
	r.wake("write PRIVATE_MEETING_TEXT")
	h := loopActHooks(t, r)
	h.Timing("readback_end", "sess-1", "a1", monoclock.Stamp{Wall: time.Now(), Mono: 123456789})
	h.Timing("write_start", "sess-1", "a1", monoclock.Stamp{Wall: time.Now(), Mono: 123456999})
	h.Timing("readback_end", "sess-1", "a2", monoclock.Stamp{Wall: time.Now()})
	for _, want := range []map[string]any{
		{"event": "readback_end", "session_id": "sess-1", "act": "a1", "at_mono_ns": int64(123456789)},
		{"event": "write_start", "session_id": "sess-1", "act": "a1", "at_mono_ns": int64(123456999)},
		{"event": "readback_end", "session_id": "sess-1", "act": "a2"},
	} {
		select {
		case record := <-handler.records:
			got := map[string]any{}
			record.Attrs(func(a slog.Attr) bool { got[a.Key] = a.Value.Any(); return true })
			if !reflect.DeepEqual(got, want) || strings.Contains(fmt.Sprint(got), "PRIVATE_MEETING_TEXT") {
				t.Fatalf("timing attributes %+v, want %+v", got, want)
			}
		case <-time.After(time.Second):
			t.Fatal("missing act timing log")
		}
	}
}
