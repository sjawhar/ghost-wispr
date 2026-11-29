package main

import (
	"math"
	"time"
)

const (
	// rateWindow is the rate count's window (spec, "Failures and restarts").
	rateWindow = 10 * time.Second
	// rateGap is the longest time between two of Attendee's messages that
	// still makes continuous audio: ten 20 ms frames. Attendee sends its
	// mixed audio every 10 ms, also in silence, so a longer gap is a pause,
	// its audio socket reconnecting, or a stall that delayed the audio.
	rateGap = 200 * time.Millisecond
	// rateLabel is the call mix's labelled rate; R10 holds it within 1 %.
	rateLabel = 24000
	rateSlack = rateLabel / 100
)

// rateCount counts the call's mixed audio samples against the bridge's clock,
// in back-to-back 10 s windows of continuous audio. A PulseAudio at 44.1 kHz
// under a 48 kHz label reads about 22,050 (research-attendee-md section 1.6),
// and its audio flows with no gap. A window gives its verdict at the first
// sample at or after its end.
//
// When two messages are more than rateGap apart, the window gives no verdict:
// ± 1 % of a window is 100 ms of audio, so a pause or a reconnect would read
// as a fault. A stall of the bridge, or of Attendee's sender, loses no audio
// but comes as the same gap, followed by its backlog in a burst; counted, that
// backlog makes the next window read high by the stall. So after a gap the
// count drains: messages that come faster than three quarters of the audio
// they carry are a backlog and are not counted, and the next window starts at
// the first message that comes at the audio's pace. After a pause or a
// reconnect that is the second message; after a stall, the first after its
// backlog.
type rateCount struct {
	start    time.Time // the open window's start; zero while none is open
	last     time.Time // the last message's receive time; zero before the first
	samples  int
	draining bool  // after a gap, until a message comes at the audio's pace
	closed   []int // the closed windows' rates, reused
}

// add counts n samples received at at, and gives the rate a second of each
// window that at closed.
func (r *rateCount) add(at time.Time, n int) []int {
	r.closed = r.closed[:0]
	since, first := at.Sub(r.last), r.last.IsZero()
	r.last = at
	switch {
	case first:
		r.start, r.samples = at, 0
	case since > rateGap:
		r.start, r.draining = time.Time{}, true // the window the gap cut gives no verdict
		return r.closed
	case r.draining && since < time.Duration(n)*time.Second/rateLabel*3/4:
		return r.closed // the backlog of a stall
	case r.draining:
		r.start, r.samples, r.draining = at, 0, false
	}
	for end := r.start.Add(rateWindow); !at.Before(end); end = r.start.Add(rateWindow) {
		r.closed = append(r.closed, int(math.Round(float64(r.samples)/rateWindow.Seconds())))
		r.start, r.samples = end, 0
	}
	r.samples += n
	return r.closed
}

// rateFault: outside 24,000 a second, ± 1 %.
func rateFault(samplesPerSecond int) bool {
	return samplesPerSecond < rateLabel-rateSlack || samplesPerSecond > rateLabel+rateSlack
}
