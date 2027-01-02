package main

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/call"
	"github.com/sjawhar/ghost-wispr/internal/memnet"
)

// The Pi's rule in a call after the chat check (spec, "Keepalive and a lost
// link"): it counts the link down after 250 ms with no message from the
// bridge, and it pings every 250 ms.
const (
	livePiSilence = 250 * time.Millisecond
	livePiPing    = 250 * time.Millisecond
)

// liveEntry is one message of the bridge at the live Pi: when it came, on the
// test's clock and on the host's, its control type or "frame", and for a frame
// its stream, its sequence and whether every sample is 0.
type liveEntry struct {
	moment
	typ    string
	stream uint8
	silent bool
	// leftOver marks audio that filled no frame in time: the beat sent it, with silence
	// for the rest.
	leftOver bool
	beat     bool // the bridge took a beat since the last frame (liveRig.mix)
	madeUp   bool // the bridge lost nothing by how late it was, so it counts where it was due (mixRun.onAMachine)
	// live marks the messages that tell the Pi the call is live: the passed
	// chat check, and a hello with the bot in the call.
	live bool
	seq  uint32
	nth  int32 // its place among what came to the Pi (lagRelay.account)
	// clockUS is the bridge's clock in a frame, and in an answer to a ping the Pi's as
	// it sent the ping.
	clockUS int64
	// What the tests know of the call mix beside that (lagRelay.account, liveRig.mix):
	// what the relay added to the message's way, when the frame's beat or message came
	// to the bridge, or the ping that it answers, how long the bridge waited on the
	// beats since the last frame before it read its clock, and what it cost the bridge.
	lag    time.Duration
	came   time.Time
	waited time.Duration
	spent  *spent
}

// of makes e the control message ctrl.
func (e *liveEntry) of(ctrl *call.Control) {
	e.typ = ctrl.Type
	if ctrl.Type == call.TypePong {
		e.clockUS = ctrl.Pong.PiClockUS
	}
}

// byBeat tells whether the beat made the frame e, and not a message of Attendee.
func (e *liveEntry) byBeat() bool { return e.silent || e.leftOver }

// ofMix tells whether e is a frame of the call mix.
func (e *liveEntry) ofMix() bool { return e.typ == "frame" && e.stream == call.StreamCallMix }

// livePi is the Pi's side of one connection in the live tests: it
// sends its hello, and from the bridge's hello on it pings every 250 ms, as
// the Pi does, and keeps each message of the bridge with its time.
type livePi struct {
	c    *linkConn
	quit chan struct{}
	once sync.Once

	mu  sync.Mutex
	got []liveEntry
}

func newLivePi(c *linkConn) *livePi { return &livePi{c: c, quit: make(chan struct{})} }

func serveLivePi(t *testing.T, c *linkConn) *livePi {
	t.Helper()
	p := newLivePi(c)
	t.Cleanup(p.stop)
	if err := p.serve(); err != nil {
		t.Fatalf("send the Pi's hello: %v", err)
	}
	return p
}

// serve sends the Pi's hello, and takes the bridge's messages until the link
// ends.
func (p *livePi) serve() error {
	pinging := false
	go func() {
		for {
			kind, data, err := p.c.ws.ReadMessage()
			if err != nil {
				return
			}
			e := liveEntry{moment: momentNow()}
			if kind == websocket.BinaryMessage {
				var f call.Frame
				if call.ParseFrame(data, &f) != nil {
					continue
				}
				e.typ, e.stream, e.seq, e.clockUS = "frame", f.Stream, f.Seq, f.ClockUS
				e.silent = !slices.ContainsFunc(f.PCM, func(s int16) bool { return s != 0 })
			} else {
				ctrl, err := call.ParseControl(data)
				if err != nil {
					continue
				}
				e.of(&ctrl)
				e.live = e.typ == call.TypeChatCheck || e.typ == call.TypeHello && ctrl.Hello.BotState == botInCall
			}
			p.mu.Lock()
			p.got = append(p.got, e)
			p.mu.Unlock()
			if e.typ == call.TypeHello && !pinging {
				pinging = true
				go p.c.pingEvery(livePiPing, p.quit)
			}
		}
	}()
	return p.c.sendControl(call.Control{Type: call.TypeHello, Hello: linkPiHello(call.BuildRelease, 1)})
}

func (p *livePi) stop() { p.once.Do(func() { close(p.quit) }) }

// entries gives the bridge's messages so far.
func (p *livePi) entries() []liveEntry {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.got)
}

// firstOf gives when the bridge's first message of typ came; zero for none.
func (p *livePi) firstOf(typ string) time.Time {
	for _, e := range p.entries() {
		if e.typ == typ {
			return e.at
		}
	}
	return time.Time{}
}

// mix gives the frames of the call mix so far.
func (p *livePi) mix() []liveEntry {
	return slices.DeleteFunc(p.entries(), func(e liveEntry) bool { return !e.ofMix() })
}

// longestSilence gives the longest time with no message of the bridge from
// its message at from until now, as the Pi would measure it (moment.after), and
// when it began.
func (p *livePi) longestSilence(t *testing.T, from time.Time) (time.Duration, time.Time) {
	t.Helper()
	got := append(p.entries(), liveEntry{moment: momentNow()})
	got = got[slices.IndexFunc(got, func(e liveEntry) bool { return !e.at.Before(from) }):]
	longest, at := time.Duration(0), from
	for i, e := range got[1:] {
		last := got[i]
		if d := e.after(t, last.moment, livePiSilence); d > longest {
			longest, at = d, last.at
		}
	}
	return longest, at
}

// The call mix's beat, and how late a beat may be whose frames the bridge still
// makes up: for a later one it starts the beat again and drops them. mixSlack is
// for the kernel, which wakes a thread late, and for what the tests compute. Now
// and then the kernel is later than that. So a loss made only by beats that were less
// than mixSure later than mixMadeUp says nothing of one run (mixSays).
const (
	mixBeat   = 20 * time.Millisecond
	mixMadeUp = 100 * time.Millisecond
	mixSlack  = 2 * time.Millisecond
	mixSure   = 10 * time.Millisecond
)

// mixRun is the call mix of one link-up as the tests know it: its frames in the order
// in which the loop gave them to the link, and what else the bridge wrote.
type mixRun struct{ frames, others []liveEntry }

// spent is what a message cost the bridge. Its loop is one server and its link, which
// writes one message after another, the next. Each time of the host's clock is what
// went by before the bridge did something, and since what it did before that.
type spent struct {
	queued moment        // when the loop gave the frame to the link
	loop   []span        // the host's clock, for the beats that the loop took for the frame and for the frame
	held   time.Duration // how long the link waited, by the bubble's clock, once it could write it
	link   span          // the host's clock, for its write
	lost   bool          // the link dropped it
}

// onAMachine gives the frames of the call mix, each with the time at which it would
// have come by a clock of the machine. In a bubble the bridge reads a clock that
// stands still while it computes or is in a system call. So it takes no beat for late
// that was held in that way, and drops no frame for it. own gives what the bridge had
// for itself of an interval of the host's clock.
//
// A late frame by which the bridge lost nothing counts where it was due: a beat that
// is late at the end of a measure is no loss.
func (r *mixRun) onAMachine(slack time.Duration, own func(from, to time.Duration) time.Duration) []liveEntry {
	return r.written(r.queued(slack, own), slack, own)
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// longestGap gives the longest time in which no frame of mix came, between from and to.
func longestGap(mix []liveEntry, from, to time.Time) time.Duration {
	longest, last := time.Duration(0), from
	for _, e := range mix {
		if e.at.After(from) && e.at.Before(to) {
			longest, last = max(longest, e.at.Sub(last)), e.at
		}
	}
	return max(longest, to.Sub(last))
}

func TestTheLongestGapIsBetweenTwoFramesOrAtAnEnd(t *testing.T) {
	const ms = time.Millisecond
	start := time.Now()
	var mix []liveEntry
	for _, at := range []time.Duration{20, 40, 340, 360, 900} {
		mix = append(mix, liveEntry{moment: moment{at: start.Add(at * ms)}})
	}
	for _, tc := range []struct{ from, to, want time.Duration }{{0, 400, 300}, {-500, 100, 520}, {350, 800, 440}} {
		if got := longestGap(mix, start.Add(tc.from*ms), start.Add(tc.to*ms)); got != tc.want*ms {
			t.Errorf("from %d to %d ms the longest gap is %v, want %d ms", tc.from, tc.to, got, tc.want)
		}
	}
}

// heldSince gives the time from which what frame i waited counts: when its beat or
// message came. While a message of Attendee holds the loop, a beat comes and may go
// first. Then it is the message that waited longest: the one in a left-over, which came
// a beat after the frame before, or that of the next frame that no beat made.
func heldSince(frames []liveEntry, i int) time.Time {
	since := frames[i].came
	if i > 0 && frames[i].leftOver && !frames[i-1].byBeat() {
		since = earlier(since, frames[i-1].came.Add(mixBeat))
	}
	for k := i; k < len(frames); k++ {
		if !frames[k].byBeat() {
			return earlier(since, frames[k].came)
		}
	}
	return since
}

// queued gives the frames, each with when the loop would have given it to the link,
// and when it was due. A frame costs the loop what it waited since its beat or its
// message came, on the bubble's clock, and what it had for itself, the one after the
// other. The loop begins a frame when it is due and the last one is through. The
// first frame that the beat makes, a left-over of audio or silence, starts the beat, and
// one later than mixMadeUp and slack starts it again, as in the bridge: the next is due
// a beat later, on the first beat that is not more than half a beat before that. The
// bridge makes that first one only once the next frame of audio is mixLate behind, which
// it counts from when it sent the last: a loop that is late with the audio is as late
// with the silence. And once a hold is that long within the audio, a beat may come before
// the other half of the frame: then the audio goes on by halves, and the last one is a
// left-over, also where the bubble, whose clock shows less of the hold, has none.
//
// Three things go by chance, or do not show. A silence frame is late from its beat
// on; the bridge has it due up to half a beat before or after that, as its own start
// fell. A hold after the bridge read its clock for a beat counts as one before, though
// the bridge would still make those frames up. And a loop that is behind finds a beat
// waiting each time it is free, and takes that or a message by chance: here each of a
// frame's two messages costs it a beat.
func (r *mixRun) queued(slack time.Duration, own func(from, to time.Duration) time.Duration) []liveEntry {
	out := slices.Clone(r.frames)
	var last, through time.Time // when the loop gave the last frame to the link, in the bubble and on a machine
	quiet := false              // the beat made that one
	var next time.Time          // when the next silence frame is due
	var behind time.Duration    // what the loop has left to do as a frame of Attendee's audio comes
	behindFor := 0              // and by more than half a beat for so many of these
	split := false              // a beat came first after a hold, and took half a frame of the audio
	since, madeUp := 0, true    // the frames since the loop last had nothing to do, and whether the beat went on in them
	for i := range out {
		e := &out[i]
		e.madeUp = false
		due := e.came
		if e.byBeat() && quiet {
			due = later(due, next)
		}
		if !through.After(due) {
			for k := since; k < i && madeUp; k++ {
				out[k].madeUp = true
			}
			since, madeUp = i, true
		}
		var had time.Duration
		for _, s := range e.spent.loop {
			had += own(s.from, s.to)
		}
		free := through
		began, held := due, heldSince(out, i)
		if held.Before(e.came) {
			began = held
		}
		through = later(free, began).Add(e.spent.queued.at.Sub(later(last, held)) + had)
		next = due.Add(mixBeat)
		if e.byBeat() {
			behind, behindFor = 0, 0
			if !quiet && i > 0 {
				through = later(through, free.Add(mixBeat+mixLate))
				if split {
					e.silent, e.leftOver, split = false, true, false
				}
			}
			if !quiet || through.Sub(due) > mixMadeUp+slack {
				next = e.came.Add((through.Sub(e.came) + mixBeat/2 + mixBeat - 1) / mixBeat * mixBeat)
				madeUp = false
			}
		} else if i > 0 {
			split = split || !quiet && through.Sub(free) > mixBeat+mixLate
			busy := e.waited + had
			behind = max(0, behind+busy-mixBeat)
			if behindFor > int(mixMadeUp/mixBeat) && e.beat {
				busy *= 2
			}
			through = later(through, free.Add(busy))
			if behindFor++; behind <= mixBeat/2 {
				behindFor = 0
			}
		}
		e.at, e.came = through, due
		last, quiet = e.spent.queued.at, e.byBeat()
	}
	return out
}

// written gives those of the frames that the link would have written, given when it
// had each, and when they would have come to the Pi. As in the bridge (call.SendQueue)
// what else there is to write goes before each frame that waits, and at most
// linkQueueFrames of these wait: a new one drops the oldest. What its writes cost goes
// by their order, for a link that drops frames writes others in their place.
func (r *mixRun) written(frames []liveEntry, slack time.Duration, own func(from, to time.Duration) time.Duration) []liveEntry {
	cost := func(s *spent) time.Duration { return s.held + own(s.link.from, s.link.to) }
	var costs []time.Duration
	for i := range frames {
		if s := frames[i].spent; !s.lost {
			costs = append(costs, cost(s))
		}
	}
	out := make([]liveEntry, 0, len(frames))
	var at time.Time                 // when the link is through with its last message
	var waiting []int                // the frames that wait
	busy, whole := 0, true           // the frames written since the link last had nothing to write, and whether it dropped none since
	ends := func(nothingLeft bool) { // ends that time
		for i := len(out) - busy; i < len(out) && (!whole || !nothingLeft); i++ {
			out[i].madeUp = false
		}
		busy, whole = 0, true
	}
	for next, other := 0, 0; ; {
		for ; next < len(frames) && !frames[next].at.After(at); next++ {
			if waiting = append(waiting, next); len(waiting) > linkQueueFrames {
				waiting, whole = waiting[1:], false
			}
		}
		switch {
		case other < len(r.others) && !r.others[other].came.After(at):
			at = at.Add(cost(r.others[other].spent))
			other++
		case len(waiting) > 0:
			e := frames[waiting[0]]
			waiting = waiting[1:]
			if n := len(out); n < len(costs) {
				at = at.Add(costs[n])
			}
			e.madeUp = e.madeUp && at.Sub(e.came) <= mixMadeUp+slack
			e.at, e.came = at.Add(e.lag), e.came.Add(e.lag)
			out = append(out, e)
			busy++
		case next < len(frames) && (other == len(r.others) || frames[next].at.Before(r.others[other].came)):
			ends(true)
			at = frames[next].at
		case other < len(r.others):
			ends(true)
			at = r.others[other].came
		default:
			ends(false)
			return out
		}
	}
}

// asTheyCame makes each frame of mix one that the bridge waited for not at all.
func asTheyCame(mix []liveEntry) []liveEntry {
	for i := range mix {
		mix[i].came = mix[i].at
	}
	return mix
}

// byTheLoop gives the run whose frames are mix, in which the loop had all of the
// host's time, and the link wrote each frame as it had it.
func byTheLoop(mix []liveEntry) *mixRun {
	last := time.Duration(0)
	for i := range mix {
		e := &mix[i]
		e.spent = &spent{queued: e.moment, loop: []span{{last, e.host}}, link: span{e.host, e.host}}
		last = e.host
	}
	return &mixRun{frames: mix}
}

// The beat's first frame after Attendee's audio comes 80 ms after the last frame that a
// message filled, by the time at which a late loop sent that one. A left-over whose own
// message held the loop waited since that message came. After a hold that long in the
// audio the silence starts with a left-over on a machine.
func TestOnAMachineTheSilenceIsAsLateAsTheAudioBeforeIt(t *testing.T) {
	const ms = time.Millisecond
	start := time.Now()
	for _, tc := range []struct {
		name                 string
		leftOver             bool
		audio, at, own, want time.Duration // the loop's own time for the audio; when it gave the next, and its own for that
	}{
		{"silence", false, 100 * ms, 80 * ms, 0, 180 * ms},
		{"a left-over", true, 100 * ms, 80 * ms, 0, 180 * ms},
		{"a left-over, 70 and 40 ms after its message came", true, 50 * ms, 90 * ms, 40 * ms, 160 * ms},
	} {
		mix := byTheLoop([]liveEntry{
			{moment: moment{start, tc.audio}, came: start},
			{moment: moment{start.Add(tc.at), tc.audio + tc.own}, came: start.Add(80 * ms), silent: !tc.leftOver, leftOver: tc.leftOver},
		}).onAMachine(mixSlack, itsOwn)
		if got := mix[1].at.Sub(start); got != tc.want {
			t.Errorf("%s came %v after the start, want %v", tc.name, got, tc.want)
		}
	}
	for _, call := range []time.Duration{50 * ms, 100 * ms} {
		mix := byTheLoop([]liveEntry{
			{moment: moment{at: start}, came: start},
			{moment: moment{start.Add(20 * ms), call}, came: start.Add(20 * ms)},
			{moment: moment{start.Add(100 * ms), call}, came: start.Add(100 * ms), silent: true},
		}).onAMachine(mixSlack, itsOwn)
		if got, want := mix[2].leftOver, call == 100*ms; got != want || mix[2].silent == want {
			t.Errorf("after %v in the audio its end is a left-over: %v, want %v", call, got, want)
		}
	}
}

// While a message of Attendee holds the loop, a beat comes and may go first. What the
// loop waited before that beat came counts as well: 20 ms of audio come late by 50 ms,
// then 70 ms of waiting and 40 ms of the bridge's own.
func TestOnAMachineABeatWaitsSinceTheMessageThatHeldTheLoop(t *testing.T) {
	const ms = time.Millisecond
	start := time.Now()
	mix := byTheLoop([]liveEntry{
		{moment: moment{start, 50 * ms}, came: start},
		{moment: moment{start.Add(90 * ms), 90 * ms}, came: start.Add(37 * ms), silent: true},
		{moment: moment{start.Add(90 * ms), 90 * ms}, came: start.Add(20 * ms)},
	}).onAMachine(mixSlack, itsOwn)
	if got := mix[len(mix)-1].at.Sub(start); got != 160*ms {
		t.Errorf("the last frame came %v after the start, want 160ms", got)
	}
}

// A bridge that waits for each frame and is then in a system call falls behind
// when the two together outlast the frame, though on the bubble's clock the wait
// is over before the next frame is due. Attendee's audio starves before that, with
// beats that leave the loop no time: each of a frame's two messages waits for one.
func TestOnAMachineTheSameHoldAtEachFrameAddsUp(t *testing.T) {
	const ms = time.Millisecond
	start := time.Now()
	for _, tc := range []struct {
		name       string
		wait, call time.Duration
		audio      bool
		beat       bool // the loop took a beat for each frame, and it is that which was held
		want       int  // frames in 2 s, of 100
	}{
		{"nothing", 0, 0, false, false, 100},
		{"a silence frame, 9 and 9 ms", 9 * ms, 9 * ms, false, false, 99},
		{"a silence frame, 12 and 12 ms", 12 * ms, 12 * ms, false, false, 80},
		{"audio, 9 and 9 ms", 9 * ms, 9 * ms, true, false, 100},
		{"audio, 12 and 12 ms", 12 * ms, 12 * ms, true, false, 83},
		{"audio, and a beat of 19 ms", 0, 19 * ms, true, true, 100},
		{"audio, and a beat of 21 ms", 0, 21 * ms, true, true, 56},
		{"audio, and a beat of 11 and 10 ms", 11 * ms, 10 * ms, true, true, 56},
	} {
		var mix []liveEntry
		for i := range 120 {
			e := liveEntry{moment: moment{host: time.Duration(i+1) * tc.call}, came: start.Add(time.Duration(i) * mixBeat), silent: !tc.audio, beat: tc.beat}
			e.at = e.came
			if tc.beat {
				e.waited = tc.wait
			} else {
				e.at = e.at.Add(tc.wait)
			}
			mix = append(mix, e)
		}
		if n, _ := framesIn(byTheLoop(mix).onAMachine(mixSlack, itsOwn), start, start.Add(2*time.Second-1)); n != tc.want {
			t.Errorf("%s at each: %d frames in 2 s, want %d", tc.name, n, tc.want)
		}
	}
}

// A loop that is in a system call for 100 ms at each tenth message has no time left, and
// is not behind for that, though its thread wakes late each time. One whose beats take a
// little more than a beat each is.
func TestOnAMachineALoopThatJustKeepsUpIsNotBehind(t *testing.T) {
	start := time.Now()
	for _, tc := range []struct {
		call  time.Duration
		every int
		want  int // frames in 2 s, of 100
	}{
		{100300 * time.Microsecond, 5, 99},
		{20500 * time.Microsecond, 1, 62},
	} {
		var mix []liveEntry
		for i := range 120 {
			at := start.Add(time.Duration(i) * mixBeat)
			mix = append(mix, liveEntry{moment: moment{at, time.Duration((i+1)/tc.every) * tc.call}, came: at, beat: true})
		}
		if n, _ := framesIn(byTheLoop(mix).onAMachine(mixSlack, itsOwn), start, start.Add(2*time.Second-1)); n != tc.want {
			t.Errorf("%v at each %d: %d frames in 2 s, want %d", tc.call, tc.every, n, tc.want)
		}
	}
}

// The link writes one message after another, the answers to the Pi's pings before the
// frames, so a hold at its writes can lose frames that the loop gave it in time. Here
// the Pi pings each 100 ms, and there are 250 frames in the 5 s.
func TestOnAMachineTheLinkWritesOneAfterAnother(t *testing.T) {
	const ms = time.Millisecond
	start := time.Now()
	each := func(int, bool) bool { return true }
	for _, tc := range []struct {
		name       string
		wait, call time.Duration
		at         func(write int, answer bool) bool
		want       int
	}{
		{"nothing", 0, 0, each, 250},
		{"8 and 8 ms at each write", 8 * ms, 8 * ms, each, 250},
		{"11 and 10 ms at each", 11 * ms, 10 * ms, each, 188},
		{"60 and 60 ms at each tenth", 60 * ms, 60 * ms, func(write int, _ bool) bool { return write%10 == 9 }, 249},
		{"12 and 12 ms at each of the first 200, which drops frames", 12 * ms, 12 * ms, func(write int, _ bool) bool { return write < 200 }, 191},
		{"69 and 48 ms at each answer, so that no frame gets through", 69 * ms, 48 * ms, func(_ int, answer bool) bool { return answer }, 3},
	} {
		r := &mixRun{}
		through, host, writes := start, time.Duration(0), 0
		write := func(answer bool, came time.Time) liveEntry {
			e := liveEntry{came: came, spent: &spent{queued: moment{at: came, host: host}}}
			began := later(through, came)
			through = began
			if tc.at(writes, answer) {
				e.spent.held, e.spent.link = tc.wait, span{host, host + tc.call}
				through, host = began.Add(tc.wait), host+tc.call
			}
			writes++
			return e
		}
		for at := time.Duration(0); at < 6*time.Second; at += 10 * ms {
			if at%(100*ms) == 50*ms {
				r.others = append(r.others, write(true, start.Add(at)))
			}
			if at%mixBeat == 0 {
				r.frames = append(r.frames, write(false, start.Add(at)))
			}
		}
		if n, _ := framesIn(r.onAMachine(mixSlack, itsOwn), start, start.Add(5*time.Second-1)); n != tc.want {
			t.Errorf("%s: %d frames in 5 s, want %d", tc.name, n, tc.want)
		}
	}
}

// itsOwn is for a host that runs nothing but the bridge.
func itsOwn(from, to time.Duration) time.Duration { return to - from }

// heldMix gives the silence frames of a call mix in a bubble, whose loop is held at
// its beats for a wait and then in a system call, before it reads its clock. A
// ticker keeps one beat of those that come while the loop is busy.
func heldMix(start time.Time, beats int, hold func(beat int) (wait, call time.Duration)) (mix []liveEntry) {
	now, host, due := start, time.Duration(0), start
	for i, beat := 0, 0; i < beats; beat++ {
		came := start.Add(time.Duration(i) * mixBeat)
		if came.After(now) {
			now = came
		}
		i = int(now.Sub(start)/mixBeat) + 1
		wait, call := hold(beat)
		now, host = now.Add(wait), host+call
		if now.Sub(due) > mixMadeUp {
			due = now
		}
		for n := 0; n < 5 && !now.Before(due.Add(-mixBeat/2)); n++ {
			mix = append(mix, liveEntry{moment: moment{at: now, host: host}, came: came, silent: true})
			due = due.Add(mixBeat)
		}
	}
	return mix
}

// TestOnAMachineALateBeatLosesItsFrames holds how many frames the call mix sends in
// 2 s by a clock of the machine when its loop is held at some beats. It makes up
// what a beat up to 100 ms late owes, whatever part of that the bubble's clock shows,
// and with that it loses none. For a later one it loses the frames up to the beat
// after it.
func TestOnAMachineALateBeatLosesItsFrames(t *testing.T) {
	const ms = time.Millisecond
	tenth := func(beat int) bool { return beat%10 == 9 }
	one := func(beat int) bool { return beat == 40 }
	for _, tc := range []struct {
		name       string
		at         func(beat int) bool
		wait, call time.Duration
		want       int // frames in 2 s, of 100
	}{
		{"nothing", tenth, 0, 0, 100},
		{"100 ms and a late waking, at each tenth beat", tenth, 0, 100*ms + 800*time.Microsecond, 100},
		{"100 ms of waiting at each tenth", tenth, 100 * ms, 0, 100},
		{"90 ms of waiting at each tenth", tenth, 90 * ms, 0, 100},
		{"50 and 20 ms at each tenth", tenth, 50 * ms, 20 * ms, 100},
		{"50 and 45 ms at each tenth", tenth, 50 * ms, 45 * ms, 100},
		{"15 and 75 ms at each tenth", tenth, 15 * ms, 75 * ms, 100},
		{"102 ms and a late waking, at each tenth", tenth, 0, 102*ms + 100*time.Microsecond, 69},
		{"105 ms at each tenth", tenth, 0, 105 * ms, 69},
		{"60 and 43 ms at each tenth", tenth, 60 * ms, 43 * ms, 70},
		{"80 and 80 ms at each tenth", tenth, 80 * ms, 80 * ms, 61},
		{"120 ms of waiting at one, for which the bubble's own clock drops the frames", one, 120 * ms, 0, 94},
		{"95 and 100 ms at one", one, 95 * ms, 100 * ms, 90},
		{"195 ms at one", one, 0, 195 * ms, 90},
	} {
		start := time.Now()
		mix := heldMix(start, 130, func(beat int) (time.Duration, time.Duration) {
			if tc.at(beat) {
				return tc.wait, tc.call
			}
			return 0, 0
		})
		if n, _ := framesIn(byTheLoop(mix).onAMachine(mixSlack, itsOwn), start, start.Add(2*time.Second-1)); n != tc.want {
			t.Errorf("%s: %d frames in 2 s, want %d", tc.name, n, tc.want)
		}
	}

	// A second of audio, a second of silence and audio again. The silence starts when
	// the bridge sends its first frame, 50 ms late here, and a hold of 100 ms in it
	// loses no frame. At its 40th frame the bridge waits 120 ms, and starts the beat
	// again itself.
	start := time.Now()
	var mix []liveEntry
	for i := range 50 {
		mix = append(mix, liveEntry{moment: moment{at: start.Add(time.Duration(i) * mixBeat)}})
	}
	for i := range 50 {
		e := liveEntry{moment: moment{at: start.Add(1067*ms + time.Duration(i)*mixBeat), host: 50 * ms}, silent: true}
		if i >= 25 {
			e.host += 100 * ms
		}
		if i >= 40 {
			e.at = e.at.Add(120 * ms)
		}
		mix = append(mix, e)
	}
	for i := range 50 {
		mix = append(mix, liveEntry{moment: moment{at: start.Add(2173*ms + time.Duration(i)*mixBeat), host: 150 * ms}})
	}
	out := byTheLoop(asTheyCame(mix)).onAMachine(mixSlack, itsOwn)
	for _, tc := range []struct {
		i            int
		came, counts time.Duration
	}{{49, 980 * ms, 980 * ms}, {50, 1117 * ms, 1117 * ms}, {51, 1127 * ms, 1127 * ms}, {74, 1587 * ms, 1587 * ms}, {75, 1707 * ms, 1607 * ms}, {79, 1707 * ms, 1687 * ms}, {80, 1707 * ms, 1707 * ms}, {81, 1727 * ms, 1727 * ms}, {89, 1887 * ms, 1887 * ms}, {90, 1987 * ms, 1987 * ms}, {99, 2167 * ms, 2167 * ms}, {100, 2173 * ms, 2173 * ms}, {103, 2233 * ms, 2233 * ms}} {
		if at, counts := out[tc.i].at.Sub(start), out[tc.i].countsAt().Sub(start); at != tc.came || counts != tc.counts {
			t.Errorf("frame %d of audio, silence and audio came %v after the first and counts at %v, want %v and %v", tc.i, at, counts, tc.came, tc.counts)
		}
	}
}

// TestALossByAHairSaysNothingOfOneRun holds which runs of the call mix judgeMix
// takes for sure. With holds of 100 ms, three that the kernel ends 2 ms late lose
// more frames than a test allows, and the bridge made each of them up. A bridge
// that is 102 ms late each time is unsure and near in each run, so it fails
// (keepsLimits).
func TestALossByAHairSaysNothingOfOneRun(t *testing.T) {
	const ms = time.Millisecond
	start := time.Now()
	wrong := func(mix []liveEntry) string {
		if n, _ := framesIn(mix, start, start.Add(2*time.Second-1)); n < 90 {
			return fmt.Sprintf("%d frames", n)
		}
		return ""
	}
	for _, tc := range []struct {
		name               string
		hold               time.Duration // of each tenth beat
		longer             time.Duration // three of them, in its place
		host               time.Duration // what the host took of each
		lost, unsure, near bool
	}{
		{"nothing", 0, 0, 0, false, false, false},
		{"100 ms", 100 * ms, 100 * ms, 0, false, false, false},
		{"100 ms, and three end 3 ms late", 100 * ms, 103 * ms, 0, true, true, true},
		{"102 ms and a late waking", 102*ms + 100*time.Microsecond, 102*ms + 100*time.Microsecond, 0, true, true, true},
		{"100 ms, and three of 111 ms", 100 * ms, 111 * ms, 0, true, false, false},
		{"110 ms and a late waking", 110*ms + 100*time.Microsecond, 110*ms + 100*time.Microsecond, 0, true, false, false},
		{"60 ms, and the host took 60 ms", 60 * ms, 60 * ms, 60 * ms, false, true, true},
		{"20 ms, and the host took 100 ms", 20 * ms, 20 * ms, 100 * ms, false, true, false},
	} {
		var mix []liveEntry
		var host time.Duration
		own := map[time.Duration]time.Duration{} // the bridge's own time up to one of the host's
		var itself time.Duration
		for i := range 200 {
			if i%10 == 9 {
				hold := tc.hold
				if i == 39 || i == 59 || i == 79 {
					hold = tc.longer
				}
				itself += hold
				host += hold + tc.host
			}
			own[host] = itself
			mix = append(mix, liveEntry{moment: moment{at: start.Add(time.Duration(i) * mixBeat), host: host}, silent: true})
		}
		says := mixSays(byTheLoop(asTheyCame(mix)), func(from, to time.Duration) time.Duration { return own[to] - own[from] }, wrong)
		if lost := says.why != ""; lost != tc.lost || says.unsure != tc.unsure || says.near != tc.near {
			t.Errorf("%s: lost %v (%s), unsure %v, near %v; want %v, %v, %v", tc.name, lost, says.why, says.unsure, says.near, tc.lost, tc.unsure, tc.near)
		}
	}
}

// judgeMix fails the test for what wrong says of the frames of the call mix in the run
// r, each with the time at which it would have come by a clock of the machine, or notes that the run says nothing of the bridge (mixSays).
func judgeMix(t *testing.T, r *mixRun, wrong func(mix []liveEntry) string) {
	t.Helper()
	says := mixSays(r, func(from, to time.Duration) time.Duration { return busyFor(t, from, to) }, wrong)
	if says.why != "" && !says.unsure {
		t.Fatal(says.why)
	}
	if says.why != "" {
		t.Logf("%s, by beats so little too late that it may be the kernel's: the run says nothing", says.why)
	}
	note(t, func() (unsure, near, past bool) { return says.unsure, says.near, says.why != "" })
}

// mixSaid is what a run says of a limit of the call mix.
type mixSaid struct {
	why          string
	unsure, near bool
}

// mixSays gives what wrong says of the frames of r, and whether the run says nothing
// of the bridge: wrong has nothing to say only because of what the host took, or only
// if a beat may be mixSure too late. It is near a limit in the second case, and in
// the first if twice its own time (own) would break it.
func mixSays(r *mixRun, own func(from, to time.Duration) time.Duration, wrong func(mix []liveEntry) string) mixSaid {
	if why := wrong(r.onAMachine(mixSlack, own)); why != "" {
		unsure := wrong(r.onAMachine(mixSure, own)) == ""
		return mixSaid{why, unsure, unsure}
	}
	if wrong(r.onAMachine(mixSlack, itsOwn)) == "" {
		return mixSaid{}
	}
	twice := func(from, to time.Duration) time.Duration { return 2 * own(from, to) }
	return mixSaid{"", true, wrong(r.onAMachine(mixSlack, twice)) != ""}
}

// beatClock is the machine's clock, in a bubble the bubble's, and tells of each frame
// of the call mix which beat it went on. The bridge reads it for each beat, and puts
// what it read in the frames of that beat. In a bubble it may read the same time for
// two: the end of a wait on one beat is when it takes the next. So the first reading
// after the call mix took a beat is at least 1 µs after the last one, and each beat
// has a time of its own.
type beatClock struct {
	realClock
	mu      sync.Mutex
	last    time.Time      // the last reading
	waiting chan time.Time // the beat that the call mix has not taken yet, if any
	beats   []mixBeatAt    // all that it could take, in order
}

// mixBeatAt is a beat of the call mix: when it came, when the bridge first read its
// clock after it took it, zero until then, what the host's clock read then, and how
// long the bridge had waited until then, since the beat came or since it last read its
// clock.
type mixBeatAt struct {
	came, read   time.Time
	host, waited time.Duration
}

func (c *beatClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if now.Before(c.last) {
		now = c.last
	}
	if taken := len(c.beats) - len(c.waiting); taken > 0 && c.beats[taken-1].read.IsZero() {
		b := &c.beats[taken-1]
		if next := c.last.Add(time.Microsecond); now.Before(next) {
			now = next
		}
		b.read, b.host, b.waited = now, hostClock(), now.Sub(b.came)
		if c.last.After(b.came) {
			b.waited = now.Sub(c.last)
		}
	}
	c.last = now
	return now
}

// ticker gives the call mix its beats, as a ticker of the machine does: it keeps one
// while the call mix is busy, and drops those that come meanwhile.
func (c *beatClock) ticker(d time.Duration) (beats <-chan time.Time, stop func()) {
	ticks, stopTicks := c.realClock.ticker(d)
	out, quit := make(chan time.Time, 1), make(chan struct{})
	c.mu.Lock()
	c.waiting = out
	c.mu.Unlock()
	go func() {
		for {
			select {
			case <-quit:
				return
			case came := <-ticks:
				c.mu.Lock()
				select {
				case out <- came:
					c.beats = append(c.beats, mixBeatAt{came: came})
				default:
				}
				c.mu.Unlock()
			}
		}
	}()
	return out, sync.OnceFunc(func() {
		stopTicks()
		close(quit)
	})
}

// read gives the beats for which the bridge read its clock, in order.
func (c *beatClock) read() []mixBeatAt {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(c.beats), func(b mixBeatAt) bool { return b.read.IsZero() })
}

// TestTheClockTellsEachBeat holds that each beat has a reading of its own, also when
// the call mix takes the next at the instant at which its wait on the last one ends.
func TestTheClockTellsEachBeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const ms = time.Millisecond
		c := &beatClock{}
		start := c.Now()
		beats, stop := c.ticker(mixBeat)
		defer stop()
		holds := []time.Duration{0, 95 * ms, 0, 97 * ms, 0, 0, 12 * ms, 20 * ms, 0}
		var got []time.Time
		for _, hold := range holds {
			<-beats
			time.Sleep(hold)
			got = append(got, c.Now())
			if again := c.Now(); !again.Equal(got[len(got)-1]) {
				t.Errorf("the clock read %v, and then %v for the same beat", got[len(got)-1].Sub(start), again.Sub(start))
			}
		}
		want := []struct{ came, read, waited time.Duration }{
			{20 * ms, 20 * ms, 0},
			{40 * ms, 135 * ms, 95 * ms},
			{60 * ms, 135*ms + time.Microsecond, time.Microsecond}, // kept while the loop waited
			{140 * ms, 237 * ms, 97 * ms},
			{160 * ms, 237*ms + time.Microsecond, time.Microsecond},
			{240 * ms, 240 * ms, 0},
			{260 * ms, 272 * ms, 12 * ms},
			{280 * ms, 300 * ms, 20 * ms},
			{300 * ms, 300*ms + time.Microsecond, time.Microsecond},
		}
		read := c.read()
		if len(read) != len(want) {
			t.Fatalf("the clock was read for %d beats, want %d", len(read), len(want))
		}
		for i, b := range read {
			if b.came.Sub(start) != want[i].came || b.read.Sub(start) != want[i].read || b.waited != want[i].waited || !b.read.Equal(got[i]) {
				t.Errorf("beat %d came at %v, the clock read %v for it (the bridge %v) and it had waited %v; want %v", i, b.came.Sub(start), b.read.Sub(start), got[i].Sub(start), b.waited, want[i])
			}
		}
	})
}

// mix gives the call mix at the Pi as onAMachine needs it. The bridge's clock in a
// frame of Attendee's audio is that of the message that filled it, and in one that the
// beat made its own for the beat.
func (r *liveRig) mix() *mixRun {
	beats := r.clk.read()
	run := r.relay.account(r.told.mix(), r.side.entries(), beats)
	taken, on := 0, 0
	for i := range run.frames {
		e := &run.frames[i]
		for ; taken < len(beats) && !beats[taken].read.After(e.spent.queued.at); taken++ {
			e.beat, e.waited = true, e.waited+beats[taken].waited
		}
		if !e.byBeat() {
			e.came = time.UnixMicro(e.clockUS)
			continue
		}
		for on+1 < len(beats) && beats[on+1].read.UnixMicro() <= e.clockUS {
			on++
		}
		e.came = beats[on].came
	}
	return run
}

// countsAt gives where a count of frames has e: at its time by a clock of the machine,
// and where it was due if the bridge made it up.
func (e *liveEntry) countsAt() time.Time {
	if e.madeUp {
		return e.came
	}
	return e.at
}

// framesIn gives how many of the frames mix count within [from, to], and how many of
// these are silence.
func framesIn(mix []liveEntry, from, to time.Time) (n, silent int) {
	for _, e := range mix {
		if at := e.countsAt(); !at.Before(from) && !at.After(to) {
			n++
			if e.silent {
				silent++
			}
		}
	}
	return n, silent
}

// lastAudio gives when the last of the frames mix that is not silence came
// within [from, to]; from itself for none.
func lastAudio(mix []liveEntry, from, to time.Time) time.Time {
	last := from
	for _, e := range mix {
		if !e.silent && !e.at.Before(from) && !e.at.After(to) {
			last = e.at
		}
	}
	return last
}

// toldLink is the bridge's link. It keeps each frame of the call mix that the loop
// gave it, and when.
type toldLink struct {
	*linkClient
	mu     sync.Mutex
	frames []liveEntry
}

func (l *toldLink) SendAudio(gen uint64, f call.Frame) error {
	queued := momentNow() // before the link can write it
	err := l.linkClient.SendAudio(gen, f)
	if err == nil && f.Stream == call.StreamCallMix {
		l.mu.Lock()
		defer l.mu.Unlock()
		silent := !slices.ContainsFunc(f.PCM, func(s int16) bool { return s != 0 })
		l.frames = append(l.frames, liveEntry{
			typ: "frame", stream: f.Stream, seq: f.Seq, clockUS: f.ClockUS,
			silent: silent, leftOver: !silent && f.PCM[len(f.PCM)-1] == 0, spent: &spent{queued: queued},
		})
	}
	return err
}

// mix gives the frames of the call mix so far, each with a spent of its own.
func (l *toldLink) mix() []liveEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	mix := slices.Clone(l.frames)
	for i := range mix {
		mix[i].spent = &spent{queued: mix[i].spent.queued}
	}
	return mix
}

// lagRelay is a relay between the bridge and the Pi, on the in-memory
// network, that delays what the bridge sends by a lag that grows by 1 ms
// every 250 ms, so each pong's round trip is longer than the last; what the
// Pi sends passes at once. It takes what either side writes at once, as a
// socket's buffer does and an in-memory connection does not: the end of a
// TLS connection writes to a peer that may read no more.
type lagRelay struct {
	ln     *memnet.Listener // the bridge dials it
	pi     *memnet.Listener
	start  time.Time
	frozen atomic.Bool
	done   chan struct{}

	mu    sync.Mutex
	conns []net.Conn
	sent  []relayed // what the bridge wrote, in order
}

// relayed is something that the bridge wrote: when, and when it comes to the Pi.
type relayed struct {
	sent  moment
	comes time.Time
}

func startLagRelay(t *testing.T, pi *memnet.Listener) *lagRelay {
	t.Helper()
	r := &lagRelay{ln: memnet.Listen(), pi: pi, start: time.Now(), done: make(chan struct{})}
	go r.accept()
	t.Cleanup(func() {
		close(r.done)
		_ = r.ln.Close()
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, c := range r.conns {
			_ = c.Close()
		}
	})
	return r
}

// freeze stops the relay in both directions and closes nothing, as when the
// Pi's Wi-Fi or process stops mid-call: nothing more arrives at either side,
// and what the bridge writes is still taken, as its socket's buffer takes it
// for a while.
func (r *lagRelay) freeze() { r.frozen.Store(true) }

// bridgeWrote keeps that the relay took something from the bridge now, and gives when
// it comes to the Pi.
func (r *lagRelay) bridgeWrote() (comes time.Time) {
	sent := momentNow()
	comes = sent.at.Add(sent.at.Sub(r.start) / 250)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = append(r.sent, relayed{sent: sent, comes: comes})
	return comes
}

// sentBy gives when the bridge wrote what came to the Pi at at, the last of it. The
// host's clock there has nothing in it that the bridge did later. At the Pi it would:
// the bridge can be in a system call while the relay holds a frame back. A bubble's
// clock goes on only once all goroutines wait, so when a wait of the bridge ends, the
// relay has read all that it wrote before.
func (r *lagRelay) sentBy(at time.Time) moment {
	r.mu.Lock()
	defer r.mu.Unlock()
	n, _ := slices.BinarySearchFunc(r.sent, at, func(e relayed, at time.Time) int {
		if e.comes.After(at) {
			return 1
		}
		return -1
	})
	return r.sent[max(0, n-1)].sent
}

// account gives what each message of a run cost the bridge: told is what the loop gave
// to the link, got what came to the Pi on one link-up, and beats what the loop took.
// What the relay and the two clocks do not show is when a frame came to the bridge.
func (r *lagRelay) account(told, got []liveEntry, beats []mixBeatAt) *mixRun {
	run := &mixRun{}
	var from time.Time              // when the bridge wrote the message before the first frame
	came := map[uint32]*liveEntry{} // the frames at the Pi
	var first, last uint32
	for i := range got {
		e := &got[i]
		sent := r.sentBy(e.at)
		e.nth, e.lag, e.host = int32(i), e.at.Sub(sent.at), sent.host
		switch {
		case e.ofMix():
			if len(came) == 0 {
				first = e.seq
			}
			came[e.seq], last = e, e.seq
		default:
			if len(came) == 0 {
				from = sent.at
			}
			o := *e
			o.came, o.spent = sent.at, &spent{}
			if o.typ == call.TypePong && o.clockUS > 0 {
				o.came = time.UnixMicro(o.clockUS)
			}
			run.others = append(run.others, o)
		}
	}
	lag := time.Duration(0)
	for _, e := range told {
		if len(came) == 0 || e.seq < first || e.seq > last {
			continue
		}
		if at, ok := came[e.seq]; ok {
			e.moment, e.nth, lag = at.moment, at.nth, at.lag
		} else {
			e.spent.lost = true
		}
		e.lag = lag
		run.frames = append(run.frames, e)
	}

	// What the bridge did, in order: each time goes to the next of these. The relay has one
	// reading for what the bridge wrote at one instant, and that goes as it came.
	type done struct {
		host time.Duration
		loop bool       // by the loop, for a frame
		e    *liveEntry // the message; nil for a beat
		nth  int32      // liveEntry.nth; -1 for what the loop did
	}
	var all []done
	for i := range run.frames {
		e := &run.frames[i]
		all = append(all, done{e.spent.queued.host, true, e, -1})
		if !e.spent.lost {
			all = append(all, done{e.host, false, e, e.nth})
		}
	}
	for i := range run.others {
		all = append(all, done{run.others[i].host, false, &run.others[i], run.others[i].nth})
	}
	for _, b := range beats {
		all = append(all, done{b.host, !b.read.Before(from), nil, -1}) // the loop took those before for no frame
	}
	slices.SortStableFunc(all, func(a, b done) int { return cmp.Or(cmp.Compare(a.host, b.host), cmp.Compare(a.nth, b.nth)) })
	var wrote time.Time
	var onBeats []span // for the beats since the last frame
	for i, d := range all {
		s := span{all[max(0, i-1)].host, d.host}
		switch {
		case d.e == nil && !d.loop:
		case d.e == nil:
			onBeats = append(onBeats, s)
		case d.loop:
			onBeats = append(onBeats, s)
			d.e.spent.loop, onBeats = onBeats, nil
		default:
			had := d.e.came
			if d.e.ofMix() {
				had = d.e.spent.queued.at
			}
			sent := d.e.at.Add(-d.e.lag)
			d.e.spent.held, d.e.spent.link = max(0, sent.Sub(later(had, wrote))), s
			wrote = sent
		}
	}
	return run
}

// TestTheAccountGivesEachTimeToWhatTheBridgeDidNext holds that each time of the host's
// clock counts once, for the loop or for the link, and what the link waited.
// An answer to a ping and the frame that waited behind it are written at one instant of
// the bubble. The first of the two cost the bridge the time before.
func TestTheAccountTakesWhatWasWrittenAtOneInstantAsItCame(t *testing.T) {
	const ms = time.Millisecond
	start := time.Now().Truncate(time.Microsecond)
	for _, answerFirst := range []bool{true, false} {
		r := &lagRelay{}
		for _, host := range []time.Duration{110 * ms, 111 * ms} {
			r.sent = append(r.sent, relayed{sent: moment{start.Add(97 * ms), host}, comes: start.Add(102 * ms)})
		}
		came := moment{at: start.Add(102 * ms)}
		frame := liveEntry{moment: came, typ: "frame", stream: call.StreamCallMix, seq: 7}
		answer := liveEntry{moment: came, typ: call.TypePong, clockUS: start.Add(77 * ms).UnixMicro()}
		told := frame
		told.spent = &spent{queued: moment{at: start.Add(80 * ms)}}
		got := []liveEntry{answer, frame}
		if !answerFirst {
			slices.Reverse(got)
		}
		run := r.account([]liveEntry{told}, got, nil)
		first, then, held := run.others[0].spent, run.frames[0].spent, 20*ms
		if !answerFirst {
			first, then, held = then, first, 17*ms
		}
		if first.held != held || first.link != (span{0, 111 * ms}) || then.held != 0 || then.link.from != then.link.to {
			t.Errorf("the answer first: %v. The first waited %v and had %v, the other %v and %v; want %v and 0s to 111ms, and nothing", answerFirst, first.held, first.link, then.held, then.link, held)
		}
	}
}

func TestTheAccountGivesEachTimeToWhatTheBridgeDidNext(t *testing.T) {
	const ms = time.Millisecond
	start := time.Now().Truncate(time.Microsecond) // as a clock in a message
	r := &lagRelay{}
	wrote := func(at, host time.Duration) time.Time {
		comes := start.Add(at + 5*ms)
		r.sent = append(r.sent, relayed{sent: moment{at: start.Add(at), host: host}, comes: comes})
		return comes
	}
	frame := func(seq uint32) liveEntry {
		return liveEntry{typ: "frame", stream: call.StreamCallMix, seq: seq}
	}
	told := []liveEntry{frame(6), frame(7), frame(8), frame(9)}
	for i, q := range []moment{{start, 0}, {start.Add(20 * ms), 13 * ms}, {start.Add(40 * ms), 19 * ms}, {start.Add(60 * ms), 70 * ms}} {
		told[i].spent = &spent{queued: q}
	}
	hello := liveEntry{moment: moment{at: wrote(10*ms, 5*ms)}, typ: call.TypeHello}
	one, answer, two := frame(7), liveEntry{typ: call.TypePong, clockUS: start.Add(25 * ms).UnixMicro()}, frame(9)
	one.at, answer.at, two.at = wrote(21*ms, 15*ms), wrote(33*ms, 18*ms), wrote(68*ms, 73*ms)
	run := r.account(told, []liveEntry{hello, one, answer, two}, []mixBeatAt{{read: start.Add(9 * ms), host: 3 * ms}, {read: start.Add(20 * ms), host: 9 * ms}, {read: start.Add(60 * ms), host: 40 * ms}})
	if len(run.frames) != 3 || len(run.others) != 2 {
		t.Fatalf("the run has %d frames and %d other messages, want 3 and 2", len(run.frames), len(run.others))
	}
	for _, tc := range []struct {
		name string
		got  *spent
		loop []span
		held time.Duration
		link span
		lost bool
	}{
		{"the first frame, with a beat before it", run.frames[0].spent, []span{{5 * ms, 9 * ms}, {9 * ms, 13 * ms}}, ms, span{13 * ms, 15 * ms}, false},
		{"the hello, after a beat for no frame", run.others[0].spent, nil, 0, span{3 * ms, 5 * ms}, false},
		{"the answer", run.others[1].spent, nil, 8 * ms, span{15 * ms, 18 * ms}, false},
		{"the frame that the link dropped", run.frames[1].spent, []span{{18 * ms, 19 * ms}}, 0, span{}, true},
		{"the last frame, with a beat before it", run.frames[2].spent, []span{{19 * ms, 40 * ms}, {40 * ms, 70 * ms}}, 8 * ms, span{70 * ms, 73 * ms}, false},
	} {
		if s := tc.got; !slices.Equal(s.loop, tc.loop) || s.held != tc.held || s.link != tc.link || s.lost != tc.lost {
			t.Errorf("%s: the loop had %v, the link waited %v and had %v, lost %v; want %v, %v, %v, %v", tc.name, s.loop, s.held, s.link, s.lost, tc.loop, tc.held, tc.link, tc.lost)
		}
	}
}

// TestTheRelayTellsWhenTheBridgeWrote holds that the relay gives each message the
// clocks as the bridge wrote it: not as it came to the Pi, after a system call of the
// bridge, and not those of the message before.
func TestTheRelayTellsWhenTheBridgeWrote(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const ms = time.Millisecond
		r := &lagRelay{start: time.Now()}
		time.Sleep(time.Second) // for a lag of 4 ms
		var before, after []moment
		var comes []time.Time
		for range 3 {
			before = append(before, momentNow())
			comes = append(comes, r.bridgeWrote())
			after = append(after, momentNow())
			for from := hostClock(); hostClock()-from < ms; {
			}
			time.Sleep(ms)
		}
		for i, at := range comes {
			if got := r.sentBy(at); !got.at.Equal(before[i].at) || got.host < before[i].host || got.host > after[i].host {
				t.Errorf("message %d: the bridge wrote it at %v, %v; want %v, and from %v to %v", i, got.at, got.host, before[i].at, before[i].host, after[i].host)
			}
		}
	})
}

func (r *lagRelay) accept() {
	for {
		bridge, err := r.ln.Accept()
		if err != nil {
			return
		}
		pi, err := r.pi.Dial(context.Background(), "", "")
		if err != nil {
			_ = bridge.Close()
			continue
		}
		r.mu.Lock()
		r.conns = append(r.conns, bridge, pi)
		r.mu.Unlock()
		go r.pass(bridge, pi, time.Now)
		go r.pass(pi, bridge, r.bridgeWrote)
	}
}

// pass copies src to dst until either fails, each chunk held until comes, asked as it
// is read, in order. Frozen, it drops what it holds and what it reads.
func (r *lagRelay) pass(dst, src net.Conn, comes func() time.Time) {
	type chunk struct {
		data []byte
		due  time.Time
	}
	line := make(chan chunk, 4096)
	go func() {
		defer close(line)
		buf := make([]byte, 32<<10)
		for {
			n, err := src.Read(buf)
			if err != nil {
				return
			}
			select {
			case line <- chunk{data: slices.Clone(buf[:n]), due: comes()}:
			case <-r.done:
				return
			}
		}
	}()
	defer func() {
		_ = dst.Close()
		_ = src.Close()
	}()
	for c := range line {
		select {
		case <-time.After(time.Until(c.due)):
		case <-r.done:
			return
		}
		if r.frozen.Load() {
			continue
		}
		if _, err := dst.Write(c.data); err != nil {
			return
		}
	}
}

// liveRig is runBridge on the release's clock with the release link client,
// to a Pi the test serves, with a fake Attendee and a calendar whose one
// event is in progress. The bot is admitted and its chat check passed.
type liveRig struct {
	pi       *linkPi
	link     *linkClient
	told     *toldLink // the same link, as the bridge has it
	api      *fakeAttendee
	webhooks chan webhookEvent
	audio    chan audioIn
	clk      *beatClock // this and relay, the relay to the Pi, are nil on the kernel's sockets
	relay    *lagRelay
	side     *livePi
	id       string
	nonce    string
	checkAt  time.Time // when the passed chat check came at the Pi
}

// piSide is the Pi's side of its links, as the rig reads it: the test may
// serve them itself, over several link-ups.
type piSide interface {
	// liveAt gives when the bridge first told the Pi that the call is live;
	// zero when it has not.
	liveAt() time.Time
}

func (p *livePi) liveAt() time.Time {
	for _, e := range p.entries() {
		if e.live {
			return e.at
		}
	}
	return time.Time{}
}

// startLiveRig starts the rig on the in-memory network (startMemLink): call
// it inside a testing/synctest bubble.
func startLiveRig(t *testing.T) *liveRig {
	t.Helper()
	m := startMemLink(t)
	clk := &beatClock{}
	r := startLiveRigOn(t, clk, m.pi, m.md, m.join, io.Discard, nil)
	r.clk, r.relay = clk, m.relay
	return r
}

// startLiveRigOn starts the rig on clk to the Pi pi, with md as the metadata
// server, join to make the bridge's link dial them, and the bridge's log on
// logTo. side serves the Pi's links; with nil the rig serves the first one
// itself, as r.side. A rig on the kernel's sockets (callmix_socket_test.go)
// reads the log and runs on the wall clock, outside a bubble.
func startLiveRigOn(t *testing.T, clk clock, pi *linkPi, md *linkMetadata, join func(*linkClient), logTo io.Writer, side piSide) *liveRig {
	t.Helper()
	now := time.Now()
	r := &liveRig{
		pi: pi, api: newFakeAttendee(clk),
		webhooks: make(chan webhookEvent), audio: make(chan audioIn, audioQueue),
	}
	s := linkSettings(pi, md)
	s.AudioPort, s.WebhookPort, s.BridgeKey = 9443, 9081, []byte("bridge-key")
	log := newLogger(logTo, "bridge", slog.LevelDebug)
	r.link = newLinkClient(&s, pi.ca.roots, clk, log)
	join(r.link)
	r.told = &toldLink{linkClient: r.link}
	deps := bridgeDeps{
		API: r.api, Link: r.told, Clock: clk, Log: log, Webhooks: r.webhooks, Audio: r.audio, Sockets: &botSockets{},
		Calendar: newFakeCalendar(clk, botCalEvent("ev1", now.Add(-time.Minute), now.Add(30*time.Minute))),
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- runBridge(ctx, s, deps) }()
	t.Cleanup(func() {
		cancel()
		if err := clockRecv(t, done, clockWaitLimit, "runBridge to return after its context ended"); err != nil {
			t.Errorf("runBridge: %v", err)
		}
	})

	if side == nil {
		r.side = serveLivePi(t, r.pi.next(t))
		side = r.side
	}
	clockWaitFor(t, func() bool { return len(r.api.createdSettings()) == 1 }, "the event's bot")
	r.id, r.nonce = r.api.callsOf("CreateBot")[0].ID, r.api.createdSettings()[0].Nonce
	r.api.setBot(r.id, "joined_recording", botEvent{Type: "joined_meeting", At: time.Now()})
	r.webhooks <- webhookEvent{Trigger: "bot.state_change", BotID: r.id, State: &stateChange{New: "joined_recording", Old: "joining", EventType: "joined_meeting"}}
	r.chat("bot-device", botTexts().Consent)
	clockWaitFor(t, func() bool { return !side.liveAt().IsZero() }, "the passed chat check at the Pi")
	r.checkAt = side.liveAt()
	return r
}

// chat writes a line in the call's chat, through Attendee's webhook.
func (r *liveRig) chat(sender, text string) {
	r.api.mu.Lock()
	m := chatMessage{ID: "chat-" + strconv.Itoa(len(r.api.chats[r.id])+1), SenderID: sender, Text: text, At: time.Now()}
	r.api.chats[r.id] = append(r.api.chats[r.id], m)
	r.api.mu.Unlock()
	r.webhooks <- webhookEvent{Trigger: "chat_messages.update", BotID: r.id, Chat: &m}
}

// feed sends Attendee's mixed audio for d, 10 ms messages of 1s, the two of a
// frame together: of a first one that came earlier, the Pi could not tell how long
// the bridge waited on it.
func (r *liveRig) feed(d time.Duration) {
	start := time.Now()
	for i := 0; ; i++ {
		at := start.Add(time.Duration(i)*mixBeat + mixBeat/2)
		if !at.Before(start.Add(d)) {
			return
		}
		time.Sleep(time.Until(at))
		for range 2 {
			r.audio <- *mixChunk(r.nonce, 1, callMixSamples/2, time.Now())
		}
	}
}

// The spec, "Keepalive and a lost link": in a call after the chat check the
// Pi counts the link down after 250 ms with no message of the bridge, and
// the call mix every 20 ms is what keeps it up. Attendee's audio can stop
// for a while (a pause, its socket reconnecting): the call mix then goes on
// at 20 ms with silence frames, so the Pi never sees 250 ms with no message.
// Here Attendee sends 1 s of audio, nothing for 2 s, then 1 s again.
func TestTheCallMixKeepsItsCadenceThroughAGapInAttendeesAudio(t *testing.T) {
	bubbleWithin(t, beatLate, func(t *testing.T) {
		r := startLiveRig(t)
		r.feed(time.Second)
		gapFrom := momentNow()
		time.Sleep(2 * time.Second)
		gapTo := momentNow()
		r.feed(time.Second)
		end := time.Now()

		if d, at := r.side.longestSilence(t, r.checkAt); d >= livePiSilence {
			t.Fatalf("after the chat check the Pi went %v with no message of the bridge, from %v after the check; want less than 250 ms",
				d, at.Sub(r.checkAt))
		}
		// The gap less a margin each side for the audio and the frames in flight.
		from, to := gapFrom.at.Add(200*time.Millisecond), gapTo.at.Add(-100*time.Millisecond)
		judgeMix(t, r.mix(), func(mix []liveEntry) string {
			n, silent := framesIn(mix, from, to)
			if want := int(to.Sub(from)/mixBeat) * 9 / 10; n < want || silent != n {
				return fmt.Sprintf("frames of the call mix during %v of Attendee's silence = %d, %d of them silence; want at least %d, all silence",
					to.Sub(from), n, silent, want)
			}
			if n, silent := framesIn(mix, gapTo.at.Add(200*time.Millisecond), end); n == 0 || silent == n {
				return fmt.Sprintf("frames after Attendee's audio came back = %d, %d of them silence; want its audio", n, silent)
			}
			if d := lastAudio(mix, gapFrom.at, gapTo.at).Sub(gapFrom.at); d >= 200*time.Millisecond {
				return fmt.Sprintf("the last of Attendee's audio came %v after it stopped, want less than 200ms", d)
			}
			return ""
		})
	})
}

// Review N1: the link answers a link-up itself with the call as the loop
// last gave it, so in a live call its hello says in_call and the Pi makes the
// call live and applies its 250 ms rule at once. While the loop is held 5 s
// on a chat post, the call mix must carry that link-up from its own start,
// not wait for the loop's answer: here the Pi drops the link during the
// hold, and through a relay whose lag grows each ping, the next link-up gets
// a message of the bridge at least every 250 ms, frames of the call mix
// among them, until the hold ends. It carries Attendee's audio from that
// link-up's time: a message received before it, which waited in the audio
// queue, does not go on it, and one received after it does.
func TestALinkUpWhileTheLoopIsHeldKeepsTheCallMixCadence(t *testing.T) {
	bubbleWithin(t, beatLate, func(t *testing.T) {
		r := startLiveRig(t)
		held, released := make(chan struct{}, 1), make(chan struct{})
		r.api.fail(func(a *fakeAttendee) {
			a.chatHold = func(ctx context.Context) {
				held <- struct{}{}
				<-ctx.Done()
				close(released)
			}
		})
		// The admission posted the consent notice; a join after it posts the
		// next one at the end of its 10 s window. The bubble's clock may not have
		// moved since that notice, and a join at the notice's own time needs none.
		time.Sleep(time.Millisecond)
		p := participantEvent{ID: "spaces/s/devices/p1", Name: "Person One", Join: true, At: time.Now()}
		r.webhooks <- webhookEvent{Trigger: "participant_events.join_leave", BotID: r.id, Participant: &p}
		clockRecv(t, held, noticeWindow+clockWaitLimit, "the join's consent notice")
		heldAt := momentNow()
		// holds fails the test when the hold has ended, or when its 5 s would have
		// passed on the machine's own clock.
		holds := func(what string) {
			t.Helper()
			select {
			case <-released:
				t.Fatalf("the hold ended before %s: the test cannot show the link-up during it", what)
			default:
			}
			if d := momentNow().after(t, heldAt, 5*time.Second); d >= 5*time.Second {
				t.Fatalf("%s came %v into the hold of 5s: the test cannot show the link-up during it", what, d)
			}
		}

		downAt := time.Now()
		r.side.stop()
		r.side.c.close(websocket.CloseNormalClosure, "")
		r.side = serveLivePi(t, r.pi.next(t))
		clockWaitFor(t, func() bool { return !r.side.firstOf(call.TypeHello).IsZero() }, "the bridge's hello on the next link-up")
		helloAt := r.side.firstOf(call.TypeHello)
		time.Sleep(2 * time.Second)
		until := time.Now()
		holds("the end of the 2 s measure")

		if d, at := r.side.longestSilence(t, helloAt); d >= livePiSilence {
			t.Fatalf("on the link-up during the loop's hold the Pi went %v with no message of the bridge, from %v after its hello; want less than 250 ms",
				d, at.Sub(helloAt))
		}
		time.Sleep(200 * time.Millisecond) // the frames that a beat late at the end owes
		judgeMix(t, r.mix(), func(mix []liveEntry) string {
			n, _ := framesIn(mix, helloAt, until)
			if want := int(until.Sub(helloAt)/mixBeat) * 9 / 10; n < want {
				return fmt.Sprintf("frames of the call mix in the %v after the link-up during the hold = %d, want at least %d: one every 20 ms", until.Sub(helloAt), n, want)
			}
			return ""
		})

		r.audio <- *mixChunk(r.nonce, 1, callMixSamples, downAt)
		r.audio <- *mixChunk(r.nonce, 1, callMixSamples, time.Now())
		// loud gives the frames of Attendee's audio at the Pi, and whether a
		// frame came after the last of them, so none is still on its way.
		loud := func() (n int, settled bool) {
			for _, e := range r.side.entries() {
				switch {
				case e.typ != "frame":
				case !e.silent:
					n, settled = n+1, false
				default:
					settled = n > 0
				}
			}
			return n, settled
		}
		clockWaitFor(t, func() bool { _, settled := loud(); return settled }, "a frame of Attendee's audio, then a frame after it")
		if n, _ := loud(); n != 1 {
			t.Fatalf("frames of Attendee's audio on the link-up = %d, want 1: the message received before the link-up does not go on it", n)
		}
		holds("the audio at the Pi")
	})
}
