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
	// mixed audio every 10 ms, also in silence, so a longer gap is a pause
	// or its audio socket reconnecting, which a window must not read as a
	// sample rate.
	rateGap = 200 * time.Millisecond
	// rateLabel is the call mix's labelled rate; R10 holds it within 1 %.
	rateLabel = 24000
	rateSlack = rateLabel / 100
)

// rateCount counts the call's mixed audio samples against the bridge's clock,
// in back-to-back 10 s windows of continuous audio. A PulseAudio at 44.1 kHz
// under a 48 kHz label reads about 22,050 (research-attendee-md section 1.6),
// and its audio flows with no gap. A window that holds a gap of more than
// rateGap gives no verdict, and the next window starts at the audio after the
// gap: ± 1 % of a window is 100 ms of audio, so a rule that judged every
// window would read each gap as a fault. A window gives its verdict at the
// first sample at or after its end.
type rateCount struct {
	start   time.Time // the open window's start; zero before the first sample
	last    time.Time // the last sample's receive time
	samples int
	closed  []int // the closed windows' rates, reused
}

// add counts n samples received at at, and gives the rate a second of each
// window that at closed. Samples after a gap start a new window, and the
// window the gap cut gives none.
func (r *rateCount) add(at time.Time, n int) []int {
	r.closed = r.closed[:0]
	if r.start.IsZero() || at.Sub(r.last) > rateGap {
		r.start, r.samples = at, 0
	}
	for end := r.start.Add(rateWindow); !at.Before(end); end = r.start.Add(rateWindow) {
		r.closed = append(r.closed, int(math.Round(float64(r.samples)/rateWindow.Seconds())))
		r.start, r.samples = end, 0
	}
	r.samples += n
	r.last = at
	return r.closed
}

// rateFault: outside 24,000 a second, ± 1 %.
func rateFault(samplesPerSecond int) bool {
	return samplesPerSecond < rateLabel-rateSlack || samplesPerSecond > rateLabel+rateSlack
}
