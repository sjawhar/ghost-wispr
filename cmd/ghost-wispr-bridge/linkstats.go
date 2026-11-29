package main

import (
	"strconv"
	"sync"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/call"
)

// linkStatsEvery is how often the bridge logs LINK-STATS while its bot is in
// a call (C9).
const linkStatsEvery = time.Minute

// linkDelayQuantiles are the per-mille quantiles of the office stream's delay
// change that LINK-STATS gives: the median, p99 and p99.9.
var linkDelayQuantiles = [...]int{500, 990, 999}

// linkCounter is a link that counts what it carries over a call for
// LINK-STATS: the release link client. A link that does not, as the callfault
// build's fake Pi, which logs its own counts, gets no LINK-STATS line.
type linkCounter interface {
	counts() *linkCounts
}

// linkCounts is what the link carries over one call, from the bot's admission
// (begin) to its end, for LINK-STATS (C9): the frames it wrote to the Pi and
// read from it, by stream; the office stream's delay change, each frame's
// receive time less its header's sender clock, kept as c-link reads it
// (call.DelayChange); and each link-down, from the moment the link went down
// to the next link-up. The link's reader and writer add to it, and the
// bridge's loop reads it; outside a call it counts nothing.
type linkCounts struct {
	mu     sync.Mutex
	active bool
	sent   [call.StreamWisprChime + 1]int
	recv   [call.StreamWisprChime + 1]int
	delay  call.DelayChange
	downs  []linkDown
}

// linkDown is one link-down of a call: its start, and the next link-up; zero
// while the link is still down.
type linkDown struct{ from, to time.Time }

// begin starts counting a call, from nothing: what the link carried before is
// not the call's, and neither is a link-down that began before.
func (c *linkCounts) begin() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.active = true
	clear(c.sent[:])
	clear(c.recv[:])
	c.delay.Reset()
	c.downs = c.downs[:0]
}

// end stops counting at the call's end.
func (c *linkCounts) end() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.active = false
}

// wrote counts a frame of stream the link wrote to the Pi.
func (c *linkCounts) wrote(stream uint8) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active && int(stream) < len(c.sent) {
		c.sent[stream]++
	}
}

// read counts a frame the link read from the Pi at at, and an office frame's
// raw difference: at less its sender clock. The two hosts' clocks differ by
// an offset, which the delay change cancels.
func (c *linkCounts) read(f *call.Frame, at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.active {
		return
	}
	c.recv[f.Stream]++
	if f.Stream == call.StreamOffice {
		c.delay.Add(at.Sub(time.UnixMicro(f.ClockUS)))
	}
}

// down counts a link-down at at.
func (c *linkCounts) down(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active {
		c.downs = append(c.downs, linkDown{from: at})
	}
}

// up ends the call's link-down, if any, at the link-up at at.
func (c *linkCounts) up(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n := len(c.downs); c.active && n > 0 && c.downs[n-1].to.IsZero() {
		c.downs[n-1].to = at
	}
}

// line is the LINK-STATS line of the call so far, at now: the office
// stream's delay change (p50, p99 and p99.9 in ms; none before its first
// frame) with the differences that fell outside its buckets; the frames
// written late to bot_output, late; the link-downs and each one's length in
// ms, in order (none for no link-down), one still down counted to now; the
// frames by stream each way; and whether it is the call's last line.
func (c *linkCounts) line(now time.Time, late int, final bool) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	b := make([]byte, 0, 256)
	b = append(b, "LINK-STATS delay_ms_office_to_call="...)
	if c.delay.Count() == 0 {
		b = append(b, "none,none,none"...)
	} else {
		for i, pm := range linkDelayQuantiles {
			if i > 0 {
				b = append(b, ',')
			}
			b = strconv.AppendInt(b, c.delay.QuantileMS(pm), 10)
		}
	}
	b = append(b, " delay_out_of_range="...)
	b = strconv.AppendUint(b, c.delay.OutOfRange(), 10)
	b = append(b, " late_frames_bot_output="...)
	b = strconv.AppendInt(b, int64(late), 10)
	b = append(b, " link_down_count="...)
	b = strconv.AppendInt(b, int64(len(c.downs)), 10)
	b = append(b, " link_down_gaps_ms="...)
	if len(c.downs) == 0 {
		b = append(b, "none"...)
	}
	for i, d := range c.downs {
		if i > 0 {
			b = append(b, ',')
		}
		to := d.to
		if to.IsZero() {
			to = now
		}
		b = strconv.AppendInt(b, to.Sub(d.from).Milliseconds(), 10)
	}
	b = appendStreams(append(b, " sent="...), &c.sent)
	b = appendStreams(append(b, " recv="...), &c.recv)
	b = append(b, " final="...)
	b = strconv.AppendBool(b, final)
	return string(b)
}

// appendStreams appends the frames of each stream, 1 to 5, every stream
// present: 1:<n>,2:<n>,3:<n>,4:<n>,5:<n>.
func appendStreams(b []byte, n *[call.StreamWisprChime + 1]int) []byte {
	for s := call.StreamCallMix; s <= call.StreamWisprChime; s++ {
		if s > call.StreamCallMix {
			b = append(b, ',')
		}
		b = strconv.AppendInt(b, int64(s), 10)
		b = append(b, ':')
		b = strconv.AppendInt(b, int64(n[s]), 10)
	}
	return b
}

// linkStats gives the link's counts; nil for a link that keeps none.
func (b *bridge) linkStats() *linkCounts {
	if lc, ok := b.link.(linkCounter); ok {
		return lc.counts()
	}
	return nil
}

// beginLinkStats starts the call's LINK-STATS at its bot's admission, now:
// the first line comes a minute later.
func (b *bridge) beginLinkStats(now time.Time) {
	c := b.linkStats()
	if c == nil {
		return
	}
	c.begin()
	b.lateBotOutput = 0
	b.statsNext = now.Add(linkStatsEvery)
}

// linkStatsTick logs LINK-STATS once each minute of the call; tick calls it
// once a second.
func (b *bridge) linkStatsTick(now time.Time) {
	if b.statsNext.IsZero() || now.Before(b.statsNext) {
		return
	}
	b.log.Info(b.linkStats().line(now, b.lateBotOutput, false))
	b.statsNext = b.statsNext.Add(linkStatsEvery)
	if !now.Before(b.statsNext) { // a loop held for over a minute
		b.statsNext = now.Add(linkStatsEvery)
	}
}

// endLinkStats logs the call's last LINK-STATS line, with final=true, at its
// bot's end, now, and stops counting.
func (b *bridge) endLinkStats(now time.Time) {
	if b.statsNext.IsZero() {
		return
	}
	c := b.linkStats()
	b.log.Info(c.line(now, b.lateBotOutput, true))
	c.end()
	b.statsNext = time.Time{}
}
