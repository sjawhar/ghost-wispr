package main

import (
	"context"
	"math"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// replayTail is how long a replayed session goes on after its last
// segment's audio ends, on the recording's clock, so the answers in flight
// finish before it ends: the recording plays on, and silence past its end.
const replayTail = 90 * time.Second

// replayLead is how much of the recording before a window's first segment
// plays: the live transcription's socket connects, and the tap's ring fills
// (voice.Tap), before the window's first words.
const replayLead = 5 * time.Second

// clockJumpMin is how far the clock's base may rise between two segments
// before the replay lists the rise as a clock jump.
const clockJumpMin = 2 * time.Second

// The rules the report's header states.
const (
	replayInputRule = "the room's audio, as the recorder saved it, played in real time into the ALSA loopback's device 1 and captured from its device 0 by the unit's own capture code, in the replay's own process: the capture gate, the live transcription (Deepgram), the wake detector, the tap and the exchange loop, as on the unit"
	replayClockRule = "a segment's audio times go on the recording's wall clock by its base, the lowest stored lag (timestamp less end_time) of it and of every segment stored after it in its session; corpus times and reply arrivals are times on that clock, which the playback plays in real time; a rise of the base of more than 2 s is a clock jump, which a pause, a reconnect and a storing delay can each make"
)

// replayClock is the time a replay's playback runs on: the wall clock, or a
// test's. Sleep returns once d has passed, or at once with ctx's error when
// ctx ends first.
type replayClock interface {
	Now() time.Time
	Sleep(ctx context.Context, d time.Duration) error
}

// wallClock is the replay's clock outside a test, and measure gptlive-timeline's (timelineClock).
type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now() }

func (wallClock) Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// clockBases is each segment's base: the wall time its audio clock's zero
// stands for on the recording's clock.
//
// A segment's stored lag, its timestamp less its end_time, is at least the
// wall time at which its Deepgram stream's audio clock began: the unit stores
// a final no sooner than its audio ends. Within a session that wall time
// never moves earlier: a capture pause stops sending audio
// (transcribe.ResilientClient's Finalize), dropped audio is never sent, and a
// reconnect starts a later stream, and each only moves it later. A buffered
// flush stores every segment of an utterance at its end (session.Manager's
// flushBuffer), so its last segment has the lowest lag. So a segment's base
// is the lowest lag of it and of every segment stored after it, whatever its
// stream: no later segment's stream began earlier than its own. No stream is
// detected, and a reconnect whose first start comes after the old stream's
// last start maps as well as one whose start goes back. segments are in the
// order the unit stored them.
func clockBases(segments []transcribe.Segment) []time.Time {
	bases := make([]time.Time, len(segments))
	for i := len(segments) - 1; i >= 0; i-- {
		bases[i] = segments[i].Timestamp.Add(-seconds(segments[i].EndTime))
		if i+1 < len(segments) && bases[i+1].Before(bases[i]) {
			bases[i] = bases[i+1]
		}
	}
	return bases
}

// clockJump is a rise of the clock's base before a segment: the stored times
// cannot tell a pause or a reconnect from a storing delay there, so the
// segment's audio may lie up to Size off where the replay places it.
type clockJump struct {
	Segment int // the segment whose base rose
	Size    time.Duration
}

// clockJumps are the rises of bases of more than clockJumpMin.
func clockJumps(bases []time.Time) []clockJump {
	var jumps []clockJump
	for i := 1; i < len(bases); i++ {
		if rise := bases[i].Sub(bases[i-1]); rise > clockJumpMin {
			jumps = append(jumps, clockJump{Segment: i, Size: rise})
		}
	}
	return jumps
}

// replayPlan is one session's playback: the room's audio from first, a time
// of the recording's clock, for length, in real time from start, a time of
// the replay's clock. A time t of the recording's clock plays at start + (t
// - first). The segments, on the recording's clock by their bases, place the
// requests' spans; played counts the segments whose audio began by the time
// the playback stopped.
type replayPlan struct {
	segments []transcribe.Segment
	bases    []time.Time
	first    time.Time
	length   time.Duration
	jumps    []clockJump
	start    time.Time
	played   int
}

// newReplayPlan plans segments, placed by bases (clockBases, taken on the
// whole session), from first on the recording's clock until tail after the
// last segment's audio ends.
func newReplayPlan(segments []transcribe.Segment, bases []time.Time, first time.Time, tail time.Duration) *replayPlan {
	p := &replayPlan{segments: segments, bases: bases, first: first, length: tail, jumps: clockJumps(bases)}
	if n := len(segments); n > 0 {
		p.length = max(0, bases[n-1].Add(seconds(segments[n-1].EndTime)).Add(tail).Sub(first))
	}
	return p
}

// wall is time t of the recording's clock on the replay's clock.
func (p *replayPlan) wall(t time.Time) time.Time { return p.start.Add(t.Sub(p.first)) }

// saidAt is when segment i's audio began to play, on the replay's clock.
func (p *replayPlan) saidAt(i int) time.Time {
	return p.wall(p.bases[i].Add(seconds(p.segments[i].StartTime)))
}

// end is when the playback ends, after its start.
func (p *replayPlan) end() time.Duration { return p.length }

// stopped notes that the playback stopped after it played for played: the
// segments whose audio began by then played.
func (p *replayPlan) stopped(played time.Duration) {
	p.played = 0
	for i := range p.segments {
		if p.saidAt(i).Sub(p.start) < played {
			p.played = i + 1
		}
	}
}

// uncertain reports whether span, on the replay's clock, holds a clock jump:
// the gap the jump lies in, from the end of the segment before it to its own
// start, overlaps it.
func (p *replayPlan) uncertain(span [2]time.Time) bool {
	for _, j := range p.jumps {
		before := j.Segment - 1
		from := p.wall(p.bases[before].Add(seconds(p.segments[before].EndTime)))
		if p.saidAt(j.Segment).After(span[0]) && from.Before(span[1]) {
			return true
		}
	}
	return false
}

// seconds is s seconds, rounded to the nanosecond: 13.6 - 11.6 is
// 1.9999999999999996 in binary, and truncated would lose a nanosecond.
func seconds(s float64) time.Duration {
	return time.Duration(math.Round(s * float64(time.Second)))
}
