package main

import (
	"context"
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
// nothing while the link is down. It runs beside runBridge's loop, which
// waits on Attendee for up to its call bounds: in a call after the chat
// check the call mix is the Pi's keepalive, which it counts down after
// 250 ms with no message (spec, "Keepalive and a lost link").
type callMix struct {
	link  call.PiLink
	clock clock
	gate  atomic.Pointer[mixGate]

	// Only take's goroutine reads and writes these.
	pcm  [callMixSamples]int16 // the frame being filled
	n    int                   // its samples so far
	from mixGate               // the gate its samples passed
	seq  uint32                // the next frame's sequence
}

// run hands each of Attendee's audio messages from in to the call mix, and
// then on to out, the loop's, for its rate count, until ctx ends.
func (m *callMix) run(ctx context.Context, in <-chan audioIn, out chan<- audioIn) {
	for {
		select {
		case <-ctx.Done():
			return
		case a := <-in:
			m.take(&a)
			select {
			case out <- a:
			case <-ctx.Done():
				return
			}
		}
	}
}

// take adds a message of Attendee's mixed audio of the call's bot to the
// frame being filled, and sends each frame it fills: stream 1, the next
// sequence, and the bridge's clock at the message that filled it. A message
// the gate or the link does not let through drops the frame being filled
// too, so no frame holds audio of two bots, two link-ups or both sides of a
// time down. A message received before the loop gave the call mix the
// check's pass, or its answer to the link-up, is not carried, though the
// call mix takes it later, after a wait behind a busy loop: the office hears
// nothing of the call from before the chat check, or from a time down.
func (m *callMix) take(a *audioIn) {
	if !a.Mixed {
		return
	}
	at := a.At
	if at.IsZero() {
		at = m.clock.Now()
	}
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
		if m.link.SendAudio(f) != nil {
			return // the link went down since the check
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

// publishMix gives the call mix the loop's state it reads; runBridge calls
// it at the end of each turn of its loop. It stores a new gate only when the
// gate changed, so a turn allocates nothing.
func (b *bridge) publishMix() {
	if b.mix == nil {
		return
	}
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
	b.mix.gate.Store(&g)
}
