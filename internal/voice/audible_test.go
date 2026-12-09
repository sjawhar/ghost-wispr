package voice

import (
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
)

// hearer stands for the Output's audible events (audio.Output.OnAudible),
// which only a device that reports its play position sends: the test sends
// them (hear).
type hearer struct {
	mu   sync.Mutex
	fns  map[int]func(audio.AudibleEvent)
	next int
}

func (h *hearer) OnAudible(fn func(audio.AudibleEvent)) func() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.fns == nil {
		h.fns = map[int]func(audio.AudibleEvent){}
	}
	id := h.next
	h.next++
	h.fns[id] = fn
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.fns, id)
	}
}

func (h *hearer) hear(e *audio.AudibleEvent) {
	h.mu.Lock()
	fns := make([]func(audio.AudibleEvent), 0, len(h.fns))
	for _, fn := range h.fns {
		fns = append(fns, fn)
	}
	h.mu.Unlock()
	for _, fn := range fns {
		fn(*e)
	}
}

// newAudibleRig is a loop rig whose loop hears h's audible events.
func newAudibleRig(t *testing.T, h *hearer) *loopRig {
	t.Helper()
	return newLoopRig(t, true, func(_ *LoopConfig, r *loopRig) { r.onAudible = h.OnAudible })
}

// audibleLines is every "audible" timing line r's loop wrote, in order.
func audibleLines(r *loopRig) []timingLine {
	var out []timingLine
	for _, l := range r.timingLines() {
		if l.event == "audible" {
			out = append(out, l)
		}
	}
	return out
}

// TestTheOutputsAudibleTimesReachTheTimingLog fails if an audible event of
// the Output, the chime's or the voice's, does not reach the timing log as an
// "audible" line with its input, its speech, its time, lead and error on
// CLOCK_MONOTONIC, and its disruptions, which the acceptance driver reads to
// time the answer against the chime; or if the loop still hears the Output
// once it is closed.
func TestTheOutputsAudibleTimesReachTheTimingLog(t *testing.T) {
	runParallel(t)
	h := &hearer{}
	r := newAudibleRig(t, h)
	wall := time.Unix(1_800_000_000, 0)
	sent := []audio.AudibleEvent{
		{Input: audio.InputChime, Speech: 7, At: monoclock.Stamp{Wall: wall, Mono: 1_000_000_123}, Lead: 0, Err: 1001, Disruptions: 2},
		{Input: audio.InputVoice, Speech: 8, At: monoclock.Stamp{Wall: wall.Add(900 * time.Millisecond), Mono: 1_900_000_456}, Lead: 666_667, Err: 1500, Disruptions: 2},
	}
	for i := range sent {
		h.hear(&sent[i])
	}
	got := audibleLines(r)
	if len(got) != len(sent) {
		t.Fatalf("%d audible lines, want %d: %+v", len(got), len(sent), got)
	}
	for i, e := range sent {
		want := []any{"input", e.Input, "speech", e.Speech, "audible_mono_ns", e.At.Mono, "audible_lead_ns", e.Lead, "audible_err_ns", e.Err, "disruptions", e.Disruptions}
		if len(got[i].kv) != len(want) {
			t.Fatalf("audible line %d: %v, want %v", i, got[i].kv, want)
		}
		for j := range want {
			if got[i].kv[j] != want[j] {
				t.Fatalf("audible line %d: %v, want %v", i, got[i].kv, want)
			}
		}
		// The line is stamped at the audible instant, on both clocks: its
		// at_mono_ns is its audible_mono_ns, and its wall time goes with it.
		if got[i].at.Mono != e.At.Mono || !got[i].at.Wall.Equal(e.At.Wall) {
			t.Fatalf("audible line %d is stamped %+v, want the event's instant %+v", i, got[i].at, e.At)
		}
		if got[i].sessionID != "sess-1" {
			t.Fatalf("audible line %d names session %q, want the session now, sess-1", i, got[i].sessionID)
		}
	}

	r.l.Close()
	h.hear(&sent[0])
	if n := len(audibleLines(r)); n != len(sent) {
		t.Fatalf("the closed loop logged %d more audible lines", n-len(sent))
	}
}

// TestAnAudibleLineNamesItsExchangesSession fails if an audible line heard
// while an exchange waits for its recording session names no session, or a
// later one: like the exchange's other timing lines, it waits for the session
// that started after the exchange opened, and keeps its own time. The
// control, a sound of no exchange, names the session now.
func TestAnAudibleLineNamesItsExchangesSession(t *testing.T) {
	runParallel(t)
	h := &hearer{}
	r := newAudibleRig(t, h)
	r.setSession("sess-0")
	h.hear(&audio.AudibleEvent{Input: audio.InputChime, At: monoclock.Stamp{Wall: time.Now(), Mono: 1_000}, Err: 1001})
	if got := audibleLines(r); len(got) != 1 || got[0].sessionID != "sess-0" {
		t.Fatalf("control: a sound of no exchange gave %+v, want one audible line naming sess-0", got)
	}
	r.setSession("")
	r.hear("Wispr, what is happening?", true)
	if !r.exchangeOpen() {
		t.Fatal("the wake opened no exchange")
	}
	held := audio.AudibleEvent{Input: audio.InputChime, At: monoclock.Stamp{Wall: time.Now(), Mono: 2_000}, Err: 1001}
	h.hear(&held)
	if got := audibleLines(r); len(got) != 1 {
		t.Fatalf("before its session the exchange's audible line was written: %+v", got[1:])
	}
	r.startSession("sess-1")
	got := audibleLines(r)
	if len(got) != 2 || got[1].sessionID != "sess-1" {
		t.Fatalf("as its session started the exchange wrote %+v, want its audible line naming sess-1", got)
	}
	if got[1].at.Mono != held.At.Mono || !got[1].at.Wall.Equal(held.At.Wall) {
		t.Fatalf("the held audible line is stamped %+v, want its event's instant %+v", got[1].at, held.At)
	}
}
