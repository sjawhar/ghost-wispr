package main

import (
	"context"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/transcribe"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// replayTail is how long a replayed session goes on after its last final, on
// the recording's clock, so the answers in flight finish before it ends. It is
// a stretch of that clock like any other, so --max-gap shortens it too.
const replayTail = 90 * time.Second

// The replay's input. An export keeps only Deepgram's finals; while a segment
// is said, an interim of its words so far comes interimDelay after each word
// ends, its words spread evenly over the segment, and its final finalDelay
// after its end.
const (
	interimDelay = 0.25 // seconds after a word ends
	finalDelay   = 0.3  // seconds after a segment ends
	// speechFinalSilence is the silence after a segment, in seconds of the
	// recording's clock, that makes its final the speaker's end (SpeechFinal):
	// the export keeps no Deepgram endpoints.
	speechFinalSilence = 1.0
	// clockJumpMin is how far the clock's base may rise between two segments
	// before the replay lists the rise as a clock jump.
	clockJumpMin = 2 * time.Second
)

// The rules the report's header states.
const (
	replayInputRule = "an input simulation made from the finals' audio times, not the unit's recognition results: an interim of the words so far 0.25 s after each word ends, the words spread evenly over the segment, and the final 0.3 s after its end, with inferred endpoints"
	replayClockRule = "a live segment's audio times go on the recording's wall clock by its base, the lowest stored lag (timestamp less end_time) of it and of every live segment stored after it in its session; a refined segment's times are offsets into its recording, which begins at its recording session's start, taken back through each completed cut of that recording, as its audio is; corpus times and reply arrivals are times on that clock; a rise of the base of more than 2 s is a clock jump, which a pause, a reconnect, a storing delay and a merge's next recording can each make"
	speechFinalRule = "a final is the speaker's end (SpeechFinal) when 1.0 s or more of the recording's clock passes from its end to the next segment's start, and at a session's last segment: the export keeps no Deepgram endpoints"
)

// replayClock is the time a replay's playback runs on: the wall clock, or a
// test's. Sleep returns once d has passed, or at once with ctx's error when
// ctx ends first.
type replayClock interface {
	Now() time.Time
	Sleep(ctx context.Context, d time.Duration) error
}

// wallClock is the replay's clock outside a test.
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

// replayStage is what a session's playback drives: each result, interim or
// final, as the Supervisor reads it, with the segment it is of, and each
// recorded reply, as it arrived. started is told when the playback starts,
// on its clock, before its first result.
type replayStage interface {
	started(start time.Time)
	hear(seg *transcribe.Segment, t *voice.Transcript)
	reply(r *corpusReply)
}

// replayPlan is one session's playback. Every time in it is first a time on
// the recording's clock (the segments' results by their bases, and the corpus
// and reply times as they are), then a time after the first result, with
// every gap between results longer than --max-gap shortened to it. A time
// inside a shortened gap keeps its distance from the result before it, up to
// the gap's new length. The playback ends at the tail's end, a time on the
// recording's clock mapped the same way.
type replayPlan struct {
	segments []transcribe.Segment
	bases    []time.Time
	maxGap   time.Duration
	tail     time.Duration
	// finals are each segment's final on the recording's clock, and
	// speechFinal marks the speaker's ends.
	finals      []time.Time
	speechFinal []bool
	// marks are the results' times on the recording's clock, in order, and
	// offsets their times after the first, shortened. firsts and lasts are
	// the offsets of each segment's first result and of its final.
	marks   []time.Time
	offsets []time.Duration
	firsts  []time.Duration
	lasts   []time.Duration
	events  []planEvent
	// late are the replies that came after the tail ends: never delivered.
	late []*corpusReply
	// jumps are the rises of the base of more than clockJumpMin, and shifted
	// marks the segments that moved with their recording past a merge
	// overlap (replaySession.followAudio): both make a span's clock uncertain.
	jumps   []clockJump
	shifted []bool
	// start is when play began, on its clock, and played how many
	// segments' finals it handed over.
	start  time.Time
	played int
}

// clockJump is a rise of the clock's base before a segment: the stored times
// cannot tell a pause or a reconnect from a storing delay there, so the gap
// before the segment may be wrong by up to its Size.
type clockJump struct {
	Segment int // the segment whose base rose
	Size    time.Duration
	// from and to are the gap it lies in: the offsets of the final before
	// it and of the segment's first result.
	from, to time.Duration
}

// planEvent is an interim (words, the count of words it holds) or a final
// (words -1) of a segment, or a reply, at its time after the first result.
type planEvent struct {
	at      time.Duration
	clock   time.Time // on the recording's clock
	segment int
	words   int
	reply   *corpusReply
}

// newReplayPlan plans segments, the whole of a session, on their own bases.
func newReplayPlan(segments []transcribe.Segment, replies []corpusReply, maxGap, tail time.Duration) *replayPlan {
	return newReplayPlanOn(segments, clockBases(segments), replies, maxGap, tail)
}

// newReplayPlanOn plans segments on bases, the bases the whole session gave
// them (clockBases): the replay plays a window of a session.
func newReplayPlanOn(segments []transcribe.Segment, bases []time.Time, replies []corpusReply, maxGap, tail time.Duration) *replayPlan {
	p := &replayPlan{segments: segments, bases: bases, maxGap: maxGap, tail: tail}
	var floor time.Time // a segment's results come no sooner than the final before
	firstEvent, finalEvent := make([]int, len(segments)), make([]int, len(segments))
	for i := range segments {
		seg := &segments[i]
		n := len(strings.Fields(seg.Text))
		step := max(0, seg.EndTime-seg.StartTime) / float64(max(1, n))
		at := func(audio float64) time.Time {
			t := bases[i].Add(seconds(audio))
			if t.Before(floor) {
				return floor
			}
			return t
		}
		firstEvent[i] = len(p.events)
		for k := 1; k <= n; k++ {
			p.events = append(p.events, planEvent{clock: at(seg.StartTime + float64(k)*step + interimDelay), segment: i, words: k})
		}
		finalEvent[i] = len(p.events)
		final := at(seg.EndTime + finalDelay)
		p.events = append(p.events, planEvent{clock: final, segment: i, words: -1})
		p.finals = append(p.finals, final)
		floor = final
		end := bases[i].Add(seconds(seg.EndTime))
		last := i == len(segments)-1
		p.speechFinal = append(p.speechFinal, last || bases[i+1].Add(seconds(segments[i+1].StartTime)).Sub(end) >= seconds(speechFinalSilence))
	}
	for i, e := range p.events {
		offset := time.Duration(0)
		if i > 0 {
			offset = p.offsets[i-1] + p.shorten(e.clock.Sub(p.marks[i-1]))
		}
		p.marks, p.offsets = append(p.marks, e.clock), append(p.offsets, offset)
		p.events[i].at = offset
	}
	for i := range segments {
		p.firsts = append(p.firsts, p.offsets[firstEvent[i]])
		p.lasts = append(p.lasts, p.offsets[finalEvent[i]])
		if i > 0 {
			if rise := bases[i].Sub(bases[i-1]); rise > clockJumpMin {
				p.jumps = append(p.jumps, clockJump{Segment: i, Size: rise, from: p.lasts[i-1], to: p.firsts[i]})
			}
		}
	}
	var placed []planEvent
	for i := range replies {
		r := &replies[i]
		if len(p.finals) > 0 && r.At.After(p.finals[len(p.finals)-1].Add(tail)) {
			p.late = append(p.late, r) // late before it is mapped
			continue
		}
		placed = append(placed, planEvent{at: p.offsetOf(r.At), clock: r.At, segment: -1, reply: r})
	}
	// A reply goes before the first result that comes after it; replies keep
	// their recorded order.
	sort.SliceStable(placed, func(a, b int) bool { return placed[a].clock.Before(placed[b].clock) })
	merged := make([]planEvent, 0, len(p.events)+len(placed))
	next := 0
	for _, e := range p.events {
		for ; next < len(placed) && placed[next].clock.Before(e.clock); next++ {
			merged = append(merged, placed[next])
		}
		merged = append(merged, e)
	}
	merged = append(merged, placed[next:]...)
	p.events = merged
	return p
}

// shorten is gap as --max-gap plays it.
func (p *replayPlan) shorten(gap time.Duration) time.Duration {
	if p.maxGap > 0 && gap > p.maxGap {
		return p.maxGap
	}
	return gap
}

// offsetOf is time t of the recording's clock after the first result, as the
// playback plays it.
func (p *replayPlan) offsetOf(t time.Time) time.Duration {
	if len(p.marks) == 0 {
		return 0
	}
	if t.Before(p.marks[0]) {
		return -p.shorten(p.marks[0].Sub(t))
	}
	i := sort.Search(len(p.marks), func(i int) bool { return p.marks[i].After(t) }) - 1
	return p.offsets[i] + p.shorten(t.Sub(p.marks[i]))
}

// wall is time t of the recording's clock on the clock the playback ran on.
func (p *replayPlan) wall(t time.Time) time.Time { return p.start.Add(p.offsetOf(t)) }

// resultAt is when segment i's first result played, on the playback's clock.
func (p *replayPlan) resultAt(i int) time.Time { return p.start.Add(p.firsts[i]) }

// end is when the playback ends, after the first result: the tail's end.
func (p *replayPlan) end() time.Duration {
	if len(p.finals) == 0 {
		return p.tail
	}
	return p.offsetOf(p.finals[len(p.finals)-1].Add(p.tail))
}

// first is the recording-clock time of the playback's first result, which
// plays at its start; false when it has none.
func (p *replayPlan) first() (time.Time, bool) {
	if len(p.marks) == 0 {
		return time.Time{}, false
	}
	return p.marks[0], true
}

// uncertain reports whether span, on the playback's clock, holds a clock
// jump, the gap the jump lies in overlapping it, or a result of a segment
// that moved past a merge overlap.
func (p *replayPlan) uncertain(span [2]time.Time) bool {
	for _, j := range p.jumps {
		if p.start.Add(j.to).After(span[0]) && p.start.Add(j.from).Before(span[1]) {
			return true
		}
	}
	for i, moved := range p.shifted {
		if moved && !p.start.Add(p.firsts[i]).After(span[1]) && !p.start.Add(p.lasts[i]).Before(span[0]) {
			return true
		}
	}
	return false
}

// play hands each result and reply to stage at its time on clock, then waits
// out the tail. It returns ctx's error when ctx ends first.
func (p *replayPlan) play(ctx context.Context, clock replayClock, stage replayStage) error {
	p.start = clock.Now()
	stage.started(p.start)
	froms := map[int]time.Time{}
	for i := range p.events {
		e := &p.events[i]
		if err := clock.Sleep(ctx, p.start.Add(e.at).Sub(clock.Now())); err != nil {
			return err
		}
		if e.reply != nil {
			stage.reply(e.reply)
			continue
		}
		stage.hear(&p.segments[e.segment], p.result(e, clock.Now(), froms))
		if e.words < 0 {
			p.played = e.segment + 1
		}
	}
	return clock.Sleep(ctx, p.start.Add(p.end()).Sub(clock.Now()))
}

// result is e, an interim or the final of a segment, as one Deepgram result
// handed over at now, the gate open at closings 0: its words so far (all, for
// the final), spread evenly over the segment's audio, each with its speaker's
// label and when it was said. The segment's results share its start (From),
// set at its first; froms keeps it. From is exact on the replay's own clock:
// a result's start is where the replay played it.
func (p *replayPlan) result(e *planEvent, now time.Time, froms map[int]time.Time) *voice.Transcript {
	seg := &p.segments[e.segment]
	words := strings.Fields(seg.Text)
	step := max(0, seg.EndTime-seg.StartTime) / float64(max(1, len(words)))
	count, audio := e.words, seg.StartTime+float64(e.words)*step+interimDelay
	final := e.words < 0
	if final {
		count, audio = len(words), seg.EndTime+finalDelay
	}
	from, ok := froms[e.segment]
	if !ok {
		from = now.Add(-seconds(audio - seg.StartTime))
		froms[e.segment] = from
	}
	t := &voice.Transcript{
		Text:        strings.Join(words[:count], " "),
		Words:       make([]voice.Word, 0, count),
		IsFinal:     final,
		SpeechFinal: final && p.speechFinal[e.segment],
		GateOpen:    true,
		At:          now,
		From:        from,
		FromExact:   true,
	}
	if final {
		t.Text = seg.Text
	}
	for j := range count {
		start := seg.StartTime + float64(j)*step
		t.Words = append(t.Words, voice.Word{Text: words[j], Speaker: seg.Speaker, Start: start, End: start + step, At: from.Add(seconds(float64(j) * step))})
	}
	return t
}

// seconds is s seconds, rounded to the nanosecond: 13.6 - 11.6 is
// 1.9999999999999996 in binary, and truncated would lose a nanosecond.
func seconds(s float64) time.Duration {
	return time.Duration(math.Round(s * float64(time.Second)))
}
