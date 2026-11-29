package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/call"
)

// rateMixed is mixed audio of n samples received at at on the call's bot's
// connection.
func rateMixed(h *botHarness, n int, at time.Time) *audioIn {
	return &audioIn{Mixed: true, PCM: make([]int16, n), At: at, Nonce: h.b.bot.nonce}
}

// rateFeed gives the bridge 10 s and one frame of mixed audio at rate
// samples a second, in 20 ms frames timed on the bridge's clock.
func rateFeed(h *botHarness, rate int) {
	start := h.clk.Now()
	for i := 0; i <= 500; i++ {
		h.b.mix.take(rateMixed(h, rate/50, start.Add(time.Duration(i)*20*time.Millisecond)))
	}
}

func rateLines(h *botHarness, t *testing.T) []string {
	var out []string
	for _, m := range h.logs.messages(t) {
		if strings.HasPrefix(m, "RATE") {
			out = append(out, m)
		}
	}
	return out
}

// rateFeedTotal gives the bridge one window of mixed audio of total samples,
// in 500 frames of 20 ms from the clock's now, then the next window's first
// frame, which closes it.
func rateFeedTotal(h *botHarness, total int) {
	start := h.clk.Now()
	for i := range 500 {
		n := total*(i+1)/500 - total*i/500
		h.b.mix.take(rateMixed(h, n, start.Add(time.Duration(i)*20*time.Millisecond)))
	}
	h.b.mix.take(rateMixed(h, 480, start.Add(rateWindow)))
}

// rateRun feeds rate samples a second of mixed audio in 20 ms frames stamped
// from from for d, and moves the bridge's clock along with it, one tick a
// second, so the loop's ticks run as the audio comes.
func rateRun(h *botHarness, rate int, from time.Time, d time.Duration) {
	rateRunStalled(h, rate, from, d, 0, 0)
}

// rateRunStalled is rateRun with the bridge stalled for stall from stallAt
// after from: Attendee's frames of the stall wait in the socket and the
// bridge reads them in one burst at the stall's end, then on time again.
func rateRunStalled(h *botHarness, rate int, from time.Time, d, stallAt, stall time.Duration) {
	stallFrom, stallTo := from.Add(stallAt), from.Add(stallAt+stall)
	for ft := from; ft.Before(from.Add(d)); ft = ft.Add(20 * time.Millisecond) {
		at := ft
		if !ft.Before(stallFrom) && ft.Before(stallTo) {
			at = stallTo
		}
		for at.Sub(h.clk.Now()) >= tickEvery {
			h.advance(tickEvery)
		}
		h.b.mix.take(rateMixed(h, rate/50, at))
	}
}

func TestTheRateCountReportsAFault(t *testing.T) {
	t.Run("22,050 a second", func(t *testing.T) {
		h, _ := joinOneBot(t)
		h.inCall()
		rateFeed(h, 22050)
		want := []string{"RATE samples_per_second=22050", "RATE-FAULT samples_per_second=22050"}
		if got := rateLines(h, t); !slices.Equal(got, want) {
			t.Fatalf("rate lines = %q, want %q", got, want)
		}
		faults := h.link.sentOf(call.TypeRateFault)
		if len(faults) != 1 || faults[0].RateFault.SamplesPerSecond != 22050 {
			t.Fatalf("rate_fault controls = %+v, want one of 22050", faults)
		}
	})
	t.Run("24,000 a second", func(t *testing.T) {
		h, _ := joinOneBot(t)
		h.inCall()
		rateFeed(h, 24000)
		if got, want := rateLines(h, t), []string{"RATE samples_per_second=24000"}; !slices.Equal(got, want) {
			t.Fatalf("rate lines = %q, want %q", got, want)
		}
		if faults := h.link.sentOf(call.TypeRateFault); len(faults) != 0 {
			t.Fatalf("rate_fault controls at 24,000 = %+v, want none", faults)
		}
	})
	// R10's 1 %: 23,760 and 24,240 are in, one sample a second beyond each
	// is a fault.
	for _, tc := range []struct {
		rate  int
		fault bool
	}{{23759, true}, {23760, false}, {24240, false}, {24241, true}} {
		t.Run(fmt.Sprintf("%d a second", tc.rate), func(t *testing.T) {
			h, _ := joinOneBot(t)
			h.inCall()
			rateFeedTotal(h, 10*tc.rate)
			want := []string{fmt.Sprintf("RATE samples_per_second=%d", tc.rate)}
			if tc.fault {
				want = append(want, fmt.Sprintf("RATE-FAULT samples_per_second=%d", tc.rate))
			}
			if got := rateLines(h, t); !slices.Equal(got, want) {
				t.Fatalf("rate lines = %q, want %q", got, want)
			}
			if faults := h.link.sentOf(call.TypeRateFault); (len(faults) == 1) != tc.fault || len(faults) > 1 {
				t.Fatalf("rate_fault controls = %+v, want a fault %v", faults, tc.fault)
			}
		})
	}
}

// The rate count judges a window of continuous audio only: a window that
// holds a gap of more than 200 ms in Attendee's audio gives no verdict, and
// the next window starts at the audio after the gap. Attendee's mixed audio
// flows in silence too, so such a gap is a pause or its audio socket
// reconnecting, not a wrong sample rate; and ± 1 % of a window is 100 ms of
// audio, so a rule that judged every window read each gap as a fault, which
// the Pi's page then showed for the rest of the call. Each case runs at
// 24,000 a second, with the loop's ticks, and gives a RATE line for each
// window of continuous audio and no fault.
func TestAGapInAttendeesAudioGivesNoRateFault(t *testing.T) {
	type run struct{ from, d time.Duration }
	for _, c := range []struct {
		name    string
		runs    []run
		until   time.Duration
		windows int
	}{
		{"a 3 s pause inside a window", []run{{0, 14 * time.Second}, {17 * time.Second, 14 * time.Second}}, 33 * time.Second, 2},
		{"a 2.5 s socket reconnect across a window's end", []run{{0, 18500 * time.Millisecond}, {21 * time.Second, 12 * time.Second}}, 35 * time.Second, 2},
		{"25 s with no audio, a reconnect at Attendee's third try", []run{{0, rateWindow + 20*time.Millisecond}, {35 * time.Second, 5 * time.Second}}, 42 * time.Second, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, _ := joinOneBot(t)
			h.inCall()
			t0 := h.clk.Now()
			for _, r := range c.runs {
				rateRun(h, 24000, t0.Add(r.from), r.d)
			}
			h.advanceTo(t0.Add(c.until))
			want := slices.Repeat([]string{"RATE samples_per_second=24000"}, c.windows)
			if got := rateLines(h, t); !slices.Equal(got, want) {
				t.Fatalf("rate lines = %q, want %q: a window with a gap gives no verdict", got, want)
			}
			if faults := h.link.sentOf(call.TypeRateFault); len(faults) != 0 {
				t.Fatalf("rate_fault controls = %+v, want none", faults)
			}
		})
	}
}

// The fault the rate count is for: a sample rate mislabelled, as PulseAudio
// at 44.1 kHz under a 48 kHz label gives about 22,050 a second
// (research-attendee-md section 1.6). Its audio flows with no gap, so its
// first window gives the fault at that window's end, and the Pi hears it.
func TestASteadyWrongRateStillFaultsWithinItsWindow(t *testing.T) {
	h, _ := joinOneBot(t)
	h.inCall()
	t0 := h.clk.Now()
	rateRun(h, 22050, t0, rateWindow+20*time.Millisecond)
	if now := h.clk.Now(); now.After(t0.Add(rateWindow)) {
		t.Fatalf("the feed ended at %v, after the window's end %v", now, t0.Add(rateWindow))
	}
	want := []string{"RATE samples_per_second=22050", "RATE-FAULT samples_per_second=22050"}
	if got := rateLines(h, t); !slices.Equal(got, want) {
		t.Fatalf("rate lines at the first window's end = %q, want %q", got, want)
	}
	if faults := h.link.sentOf(call.TypeRateFault); len(faults) != 1 || faults[0].RateFault.SamplesPerSecond != 22050 {
		t.Fatalf("rate_fault controls = %+v, want one of 22050", faults)
	}
}

// A stall of the bridge itself loses no audio: Attendee goes on sending, its
// messages wait in the socket, and the bridge reads them in one burst at the
// stall's end. That backlog is late audio, not a gap and not extra audio: it
// must not count into the next window, which would then read 24,000 × (10 s
// + the stall) / 10 s and fault. Each case runs 35 s with the bridge stalled
// 13 s in; the wrong rate still faults in each window it judges.
func TestABridgeStallIsNoGapInAttendeesAudio(t *testing.T) {
	for _, c := range []struct {
		name  string
		rate  int
		stall time.Duration
	}{
		{"a 300 ms stall at 24,000 a second", 24000, 300 * time.Millisecond},
		{"a 500 ms stall at 24,000 a second", 24000, 500 * time.Millisecond},
		{"a 500 ms stall at 22,050 a second", 22050, 500 * time.Millisecond},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, _ := joinOneBot(t)
			h.inCall()
			rateRunStalled(h, c.rate, h.clk.Now(), 35*time.Second, 13*time.Second, c.stall)
			// The window before the stall, and the two after its backlog.
			window, wantFaults := []string{fmt.Sprintf("RATE samples_per_second=%d", c.rate)}, 0
			if rateFault(c.rate) {
				window, wantFaults = append(window, fmt.Sprintf("RATE-FAULT samples_per_second=%d", c.rate)), 3
			}
			want := slices.Concat(window, window, window)
			if got := rateLines(h, t); !slices.Equal(got, want) {
				t.Fatalf("rate lines = %q, want %q", got, want)
			}
			if faults := h.link.sentOf(call.TypeRateFault); len(faults) != wantFaults {
				t.Fatalf("rate_fault controls = %+v, want %d", faults, wantFaults)
			}
		})
	}
}

// One call at a time (PC14): the rate count takes the call's bot's audio
// alone, and audio that another bot's connection carried is not the call's.
func TestAudioOfAnotherBotIsNotCounted(t *testing.T) {
	h, _ := joinOneBot(t)
	h.inCall()
	start := h.clk.Now()
	for i := 0; i <= 500; i++ {
		h.b.mix.take(&audioIn{Mixed: true, PCM: make([]int16, 480), At: start.Add(time.Duration(i) * 20 * time.Millisecond), Nonce: "another-bots-nonce"})
	}
	if got := rateLines(h, t); len(got) != 0 {
		t.Fatalf("rate lines from another bot's audio = %q, want none", got)
	}
	rateFeed(h, 24000)
	if got, want := rateLines(h, t), []string{"RATE samples_per_second=24000"}; !slices.Equal(got, want) {
		t.Fatalf("rate lines from the call's bot's audio = %q, want %q", got, want)
	}
}

// R10's rate count is of the call's audio. Once the bot leaves, by the
// bridge's leave or by the end of the meeting, Attendee's mixed audio stops,
// and its ended webhook may come many seconds later: the window that the end
// cut short is not a fault, and the Pi hears no rate_fault for it. Each case
// feeds 15 s at 24,000 a second, a second at a time on the bridge's clock,
// then nothing for 15 s before the end; the first window reports 24,000.
func TestTheEndOfACallReportsNoRateFault(t *testing.T) {
	// feedTo feeds 24,000 samples a second until to, a second a tick.
	feedTo := func(h *botHarness, to time.Time) {
		for h.clk.Now().Before(to) {
			from := h.clk.Now()
			for i := range 50 {
				h.b.mix.take(rateMixed(h, 480, from.Add(time.Duration(i)*20*time.Millisecond)))
			}
			h.advance(time.Second)
		}
	}
	check := func(t *testing.T, h *botHarness, id string) {
		t.Helper()
		h.advance(15 * time.Second)
		h.end(id, "ended", botRecord(h.clk.Now(), "leave_requested/user_requested", "left_meeting", "post_processing_completed")...)
		h.advance(15 * time.Second)
		if got, want := rateLines(h, t), []string{"RATE samples_per_second=24000"}; !slices.Equal(got, want) {
			t.Fatalf("rate lines = %q, want %q: the window the end cut short is not a fault", got, want)
		}
		if faults := h.link.sentOf(call.TypeRateFault); len(faults) != 0 {
			t.Fatalf("rate_fault controls = %+v, want none", faults)
		}
	}
	t.Run("the bridge's leave", func(t *testing.T) {
		h, id := joinOneBot(t)
		h.inCall()
		end := botT0.Add(32 * time.Minute)
		h.advanceTo(end.Add(-15 * time.Second))
		feedTo(h, end) // the tick at the end, with an empty roster, leaves
		if leaves := h.api.callsOf("Leave"); len(leaves) != 1 {
			t.Fatalf("Leave calls at the end with an empty roster = %d, want 1", len(leaves))
		}
		check(t, h, id)
	})
	t.Run("the meeting's end, with no leave of the bridge", func(t *testing.T) {
		h, id := joinOneBot(t)
		h.inCall()
		from := h.clk.Now()
		feedTo(h, from.Add(15*time.Second))
		h.webhook(webhookEvent{Trigger: "bot.state_change", BotID: id, State: &stateChange{New: "post_processing", Old: "joined_recording"}})
		check(t, h, id)
	})
}
