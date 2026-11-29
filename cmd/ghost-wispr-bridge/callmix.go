package main

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/call"
)

// callMixSamples is one 20 ms frame of the call mix: 480 samples at 24 kHz
// (C2, stream 1).
const callMixSamples = 480

// mixGate is what the call mix reads of runBridge's loop, which alone
// changes it: the nonce of the call's bot once its chat check passed (""
// before, and with no bot), the link-up whose hello the bridge answered,
// and when the loop gave the call mix the latest of these two.
type mixGate struct {
	nonce    string
	answered uint64
	since    time.Time
}

// callMix carries the call's mixed audio from Attendee to the Pi as stream 1
// (spec, the table of streams): in a call, after the chat check, in every
// state of the Pi, and only while the link is up on the link-up the bridge
// answered with a link version both sides share, so the bridge sends the Pi
// nothing while the link is down. It also counts the call's bot's audio for
// the rate count (R10). It runs beside runBridge's loop and never waits on
// it: the loop waits up to its call bounds on Attendee, and in a call after
// the chat check the call mix is the Pi's keepalive, which it counts down
// after 250 ms with no message (spec, "Keepalive and a lost link"), while
// the rate count must see every sample.
type callMix struct {
	link  call.PiLink
	clock clock
	log   *slog.Logger
	gate  atomic.Pointer[mixGate]

	// The rate count of the call's bot, from its creation: the call mix adds
	// each of its messages as it takes it, and the loop closes the windows
	// that end with no audio and names the bot.
	rateMu  sync.Mutex
	rateBot string // the nonce of the bot counted; "" with no bot
	rate    rateCount

	// Only take's goroutine reads and writes these.
	pcm  [callMixSamples]int16 // the frame being filled
	n    int                   // its samples so far
	from mixGate               // the gate its samples passed
	seq  uint32                // the next frame's sequence
}

// run takes each of Attendee's audio messages from in until ctx ends.
func (m *callMix) run(ctx context.Context, in <-chan audioIn) {
	for {
		select {
		case <-ctx.Done():
			return
		case a := <-in:
			m.take(&a)
		}
	}
}

// take counts a message of Attendee's mixed audio of the call's bot for the
// rate count, and adds it to the frame being filled, and sends each frame it
// fills: stream 1, the next sequence, and the bridge's clock at the message
// that filled it. A message the gate or the link does not let through drops
// the frame being filled too, so no frame holds audio of two bots, two
// link-ups or both sides of a time down. A message received before the loop
// gave the call mix the check's pass, or its answer to the link-up, is not
// carried: the office hears nothing of the call from before the chat check,
// or from a time down.
func (m *callMix) take(a *audioIn) {
	if !a.Mixed {
		return
	}
	at := a.At
	if at.IsZero() {
		at = m.clock.Now()
	}
	m.countRate(a.Nonce, at, len(a.PCM))
	g := m.gate.Load()
	if g == nil || g.nonce == "" || a.Nonce != g.nonce || at.Before(g.since) || !m.linkReady(g.answered) {
		m.n = 0
		return
	}
	if *g != m.from {
		m.n, m.from = 0, *g
	}
	for pcm := a.PCM; len(pcm) > 0; {
		k := copy(m.pcm[m.n:], pcm)
		m.n += k
		pcm = pcm[k:]
		if m.n < callMixSamples {
			return
		}
		m.n = 0
		f := call.Frame{Stream: call.StreamCallMix, Seq: m.seq, ClockUS: at.UnixMicro(), PCM: m.pcm[:]}
		m.seq++
		if m.link.SendAudio(g.answered, f) != nil {
			return // the link went down, or came back on a link-up not yet answered, since the check
		}
	}
}

// countRate counts n samples of the bot of nonce received at at, when it is
// the call's bot, and reports each window that at closed. Audio from a
// connection of another bot than the call's is not the call's.
func (m *callMix) countRate(nonce string, at time.Time, n int) {
	m.rateMu.Lock()
	defer m.rateMu.Unlock()
	if nonce == "" || nonce != m.rateBot {
		return
	}
	m.reportRate(m.rate.add(at, n))
}

// rateFor names the call's bot, by its nonce ("" for none), whose audio the
// rate count counts; another bot starts a new count.
func (m *callMix) rateFor(nonce string) {
	m.rateMu.Lock()
	defer m.rateMu.Unlock()
	if nonce != m.rateBot {
		m.rateBot = nonce
		m.rate.start, m.rate.samples = time.Time{}, 0
	}
}

// closeRate closes the rate count's windows that ended at or before until,
// so a window with no audio reports too.
func (m *callMix) closeRate(until time.Time) {
	m.rateMu.Lock()
	defer m.rateMu.Unlock()
	m.reportRate(m.rate.close(until))
}

// reportRate logs each closed window's rate, and tells the Pi of a fault
// while the link is ready, as the loop's own controls go; m.rateMu is held.
func (m *callMix) reportRate(windows []int) {
	for _, sps := range windows {
		m.log.Info(fmt.Sprintf("RATE samples_per_second=%d", sps))
		if !rateFault(sps) {
			continue
		}
		m.log.Warn(fmt.Sprintf("RATE-FAULT samples_per_second=%d", sps))
		if g := m.gate.Load(); g == nil || !m.linkReady(g.answered) {
			continue
		}
		if err := m.link.Send(call.Control{Type: call.TypeRateFault, RateFault: &call.RateFault{SamplesPerSecond: sps}}); err != nil {
			m.log.Warn("LINK-SEND-FAILED type="+call.TypeRateFault, "error", errorClass(err))
		}
	}
}

// linkReady: the link is up on the link-up the bridge answered, and both
// sides share a link version, as bridge.linkReady holds for control
// messages.
func (m *callMix) linkReady(answered uint64) bool {
	if !m.link.Up() || m.link.Generation() != answered {
		return false
	}
	_, ok := call.Choose(call.Accepted, m.link.Hello().LinkVersions)
	return ok
}

// publishMix gives the call mix the loop's state it reads, and names the
// call's bot for the rate count; runBridge calls it at the end of each turn
// of its loop (publish), and release as it frees the call. A bot that is
// leaving, by the bridge's leave or the meeting's end, is counted no more:
// its audio stops while its ended webhook may come many seconds later, so
// the window it cuts short is not a fault. It builds the gate as a value and
// stores a new one only when the gate changed, so a turn that changes
// nothing allocates nothing.
func (b *bridge) publishMix() {
	if b.mix == nil {
		return
	}
	bot := ""
	if lb := b.bot; lb != nil && !lb.leaving && !leavingState(lb.state) {
		bot = lb.nonce
	}
	b.mix.rateFor(bot)
	cur := b.mix.gate.Load()
	g := mixGate{answered: b.answered}
	if lb := b.bot; lb != nil && lb.check.state == checkPassed {
		g.nonce = lb.nonce
	}
	g.since = b.clock.Now()
	if cur != nil && cur.nonce == g.nonce && cur.answered == g.answered {
		g.since = cur.since
	}
	if cur != nil && *cur == g {
		return
	}
	stored := new(mixGate)
	*stored = g
	b.mix.gate.Store(stored)
}
