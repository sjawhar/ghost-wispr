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

// The call mix's beat (spec, "Keepalive and a lost link"): in a call after
// the chat check the Pi counts the link down after 250 ms with no message,
// and the call mix every 20 ms is what keeps it up, so the call mix keeps
// that beat when Attendee's audio stops (a pause, its socket reconnecting).
// When Attendee's audio has filled no frame for mixLate past the next
// frame's time, the call mix sends silence, a frame each 20 ms, until
// Attendee's audio fills frames again. mixLate is above the jitter of
// Attendee's 10 ms messages, so ordinary jitter puts no silence in the
// call; the Pi then hears nothing for at most 20 + 60 ms plus one beat. A
// ticker drops the ticks a busy receiver does not take, so a late beat makes
// up the silence frames the beats it missed owed, up to mixCatchUp of them;
// after a longer stall it starts again from now, since a burst would only
// add delay at the Pi.
const (
	callMixBeat = 20 * time.Millisecond
	mixLate     = 60 * time.Millisecond
	mixCatchUp  = 5
)

// mixGate is what the call mix reads of runBridge's loop, which alone
// changes it: the nonce of the call's bot once its chat check passed (""
// before, and with no bot), the link-up whose hello the loop answered,
// and when the loop gave the call mix the latest of these two.
type mixGate struct {
	nonce    string
	answered uint64
	since    time.Time
}

// callMix carries the call's mixed audio from Attendee to the Pi as stream 1
// (spec, the table of streams): in a call, after the chat check, in every
// state of the Pi, and only while the link is up on a link-up the bridge
// answered with a link version both sides share, so the bridge sends the Pi
// nothing while the link is down. It keeps a frame every 20 ms on a clock
// that runs in real time, with silence for the time Attendee sent no audio
// (beat). It also counts the call's bot's audio for the rate count (R10),
// Attendee's samples alone. It runs beside runBridge's loop and never waits
// on it: the loop waits up to its call bounds on Attendee, and in a call
// after the chat check the call mix is the Pi's keepalive, which it counts
// down after 250 ms with no message (spec, "Keepalive and a lost link"),
// while the rate count must see every sample.
type callMix struct {
	link  call.PiLink
	clock clock
	log   *slog.Logger
	gate  atomic.Pointer[mixGate]

	// The rate count of the call's bot: the call mix adds each of its
	// messages as it takes it, and the loop names the bot.
	rateMu  sync.Mutex
	rateBot string // the nonce of the bot counted; "" with no bot
	rate    rateCount

	// Only run's goroutine reads and writes these.
	pcm     [callMixSamples]int16 // the frame being filled
	n       int                   // its samples so far
	from    mixGate               // the gate its samples passed
	fromGen uint64                // the link-up they are for
	seq     uint32                // the next frame's sequence
	due     time.Time             // when the next frame is due on the bridge's clock; zero until the beat starts on this gate and link-up
	quiet   bool                  // the last frame went as silence on the beat: Attendee's audio has stopped
}

// run takes each of Attendee's audio messages from in until ctx ends, and
// keeps the beat on a clock that runs in real time.
func (m *callMix) run(ctx context.Context, in <-chan audioIn) {
	var beat <-chan time.Time
	if rt, ok := m.clock.(realTimeClock); ok {
		c, stop := rt.ticker(callMixBeat)
		defer stop()
		beat = c
	}
	for {
		select {
		case <-ctx.Done():
			return
		case a := <-in:
			m.take(&a)
		case <-beat:
			m.beat()
		}
	}
}

// take counts a message of Attendee's mixed audio of the call's bot for the
// rate count, and adds it to the frame being filled, and sends each frame it
// fills: stream 1, the next sequence, and the bridge's clock at the message
// that filled it. A message the gate or the link does not let through drops
// the frame being filled too, so no frame holds audio of two bots, two
// link-ups or both sides of a time down. A message received before the gate
// opened, or before the link-up it goes on, is not carried: the office hears
// nothing of the call from before the chat check, or from a time down.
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
	gen, since, ok := m.open(g)
	if !ok || a.Nonce != g.nonce || at.Before(since) {
		m.n = 0
		return
	}
	m.follow(g, gen)
	for pcm := a.PCM; len(pcm) > 0; {
		k := copy(m.pcm[m.n:], pcm)
		m.n += k
		pcm = pcm[k:]
		if m.n < callMixSamples {
			return
		}
		if !m.send(gen, at, false) {
			return
		}
	}
}

// beat runs every 20 ms. When the gate and the link are open and Attendee's
// audio has filled no frame for mixLate past the next frame's time, or the
// call mix is quiet already, it sends the frame being filled with silence
// for the rest, and the silence frames the beats it missed owed, so the Pi
// keeps a frame each 20 ms whatever Attendee sends.
func (m *callMix) beat() {
	g := m.gate.Load()
	gen, _, ok := m.open(g)
	if !ok {
		m.n = 0
		return
	}
	m.follow(g, gen)
	now := m.clock.Now()
	switch {
	case m.due.IsZero():
		m.due = now // the beat starts on this gate and link-up: a frame is due now
		return
	case !m.quiet && now.Before(m.due.Add(mixLate)):
		return // Attendee's audio may still come
	case !m.quiet || now.Sub(m.due) > mixCatchUp*callMixBeat:
		m.due = now // the silence starts from now
	}
	// Each frame due by now, within a half beat of jitter.
	for range mixCatchUp {
		if now.Before(m.due.Add(-callMixBeat/2)) || !m.send(gen, now, true) {
			return
		}
	}
}

// open tells whether the call mix may send, on which link-up, and from when
// the audio it carries must have come. The gate is open (the call's bot
// passed its chat check); the link is up with a link version both sides
// share; and the bridge answered the link-up it is on, by the loop (the
// gate's answered) or by the link itself with the call in_call
// (helloAnswerer): a loop held on Attendee then delays no frame. On a
// link-up the link answered, audio must have come after that link-up too.
// Owed controls still wait for the loop's answer (bridge.linkReady).
func (m *callMix) open(g *mixGate) (gen uint64, since time.Time, ok bool) {
	if g == nil || g.nonce == "" || !m.link.Up() {
		return 0, time.Time{}, false
	}
	gen = m.link.Generation()
	if _, common := call.Choose(call.Accepted, m.link.Hello().LinkVersions); !common {
		return 0, time.Time{}, false
	}
	if gen == g.answered {
		return gen, g.since, true
	}
	if ha, isAnswerer := m.link.(helloAnswerer); isAnswerer {
		if h, upAt, answered := ha.answeredWith(gen); answered && h.BotState == botInCall {
			if upAt.After(g.since) {
				return gen, upAt, true
			}
			return gen, g.since, true
		}
	}
	return 0, time.Time{}, false
}

// follow starts a new frame, and a new beat, when the gate or the link-up
// changed since the frame being filled.
func (m *callMix) follow(g *mixGate, gen uint64) {
	if *g != m.from || gen != m.fromGen {
		m.n, m.from, m.fromGen, m.due, m.quiet = 0, *g, gen, time.Time{}, false
	}
}

// send sends the frame being filled, silence past its samples, as the next
// frame of stream 1 on link-up gen, stamped at. quiet says it went on the
// beat: the next silence frame is due 20 ms after this one's due time.
// Otherwise it is Attendee's audio, and the next frame is due 20 ms after
// now.
func (m *callMix) send(gen uint64, at time.Time, quiet bool) bool {
	clear(m.pcm[m.n:])
	m.n = 0
	if quiet {
		m.due = m.due.Add(callMixBeat)
	} else {
		m.due = m.clock.Now().Add(callMixBeat)
	}
	m.quiet = quiet
	f := call.Frame{Stream: call.StreamCallMix, Seq: m.seq, ClockUS: at.UnixMicro(), PCM: m.pcm[:]}
	m.seq++
	return m.link.SendAudio(gen, f) == nil // false: the link went down, or came back, since the check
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
		m.rate = rateCount{closed: m.rate.closed} // the next sample starts a new count
	}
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
// of its loop (publish), and release as it frees the call. It builds the
// gate as a value and stores a new one only when the gate changed, so a
// turn that changes nothing allocates nothing.
func (b *bridge) publishMix() {
	if b.mix == nil {
		return
	}
	bot := ""
	if b.bot != nil {
		bot = b.bot.nonce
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
