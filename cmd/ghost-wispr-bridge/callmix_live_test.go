package main

import (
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
	seq    uint32
	silent bool
	// live marks the messages that tell the Pi the call is live: the passed
	// chat check, and a hello with the bot in the call.
	live bool
}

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
				e.typ, e.stream, e.seq = "frame", f.Stream, f.Seq
				e.silent = !slices.ContainsFunc(f.PCM, func(s int16) bool { return s != 0 })
			} else {
				ctrl, err := call.ParseControl(data)
				if err != nil {
					continue
				}
				e.typ = ctrl.Type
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
	return slices.DeleteFunc(p.entries(), func(e liveEntry) bool { return e.typ != "frame" || e.stream != call.StreamCallMix })
}

// mixFrames counts the frames of the call mix so far.
func (p *livePi) mixFrames() (n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.got {
		if p.got[i].typ == "frame" && p.got[i].stream == call.StreamCallMix {
			n++
		}
	}
	return n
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
// and then the kernel is later than that, so a loss that no beat more than
// mixSure late made says nothing of one run (mixSays).
const (
	mixBeat   = 20 * time.Millisecond
	mixMadeUp = 100 * time.Millisecond
	mixSlack  = 2 * time.Millisecond
	mixSure   = 5 * time.Millisecond
)

// onAMachine gives the frames mix of the call mix, each with the time at which
// it would have come by a clock of the machine. In a bubble the bridge reads a
// clock that stands still while it computes or is in a system call. So it takes
// no beat for late that was held in that way, and drops no frame for it.
// A frame costs the loop of the call mix what it waited, on the bubble's clock,
// and what it had for itself (own, of an interval of the host's clock), the one
// after the other, and it begins a frame once it is through with the last. The
// first silence frame starts the beat, and one later than mixMadeUp and slack
// starts it again, as in the bridge: the silence frames after it are due that much
// later.
// Nothing at the Pi tells whether the bridge was held before it read its clock for
// that beat or after. After, it would still make the frames up; here they count as
// lost too.
func onAMachine(mix []liveEntry, slack time.Duration, own func(from, to time.Duration) time.Duration) []liveEntry {
	out := slices.Clone(mix)
	if len(mix) == 0 {
		return out
	}
	// When each frame was due on the bubble's clock. The bridge sends at once
	// what a late beat owes, so of several frames that came together the last
	// was due then, or up to half a beat later, and each before it a beat earlier.
	// The silence and Attendee's audio each keep a beat of their own. A wait that
	// is the same at each frame does not show here; hurried finds it.
	due := make([]time.Time, len(mix))
	for i := len(mix) - 1; i >= 0; i-- {
		due[i] = mix[i].at
		if i+1 < len(mix) && mix[i+1].silent == mix[i].silent && due[i+1].Add(-mixBeat).Before(due[i]) {
			due[i] = due[i+1].Add(-mixBeat)
		}
	}
	later := func(a, b time.Time) time.Time {
		if a.After(b) {
			return a
		}
		return b
	}
	var late time.Duration // by how much the beat started later than on the bubble's clock
	for i := 1; i < len(mix); i++ {
		last, e, from := mix[i-1], mix[i], due[i]
		if !e.silent {
			late = 0 // Attendee's audio has a clock of its own
		} else if next := due[i-1].Add(mixBeat); last.silent && next.Before(from) {
			from = next // the beat started again in the bubble too
		}
		spent := e.at.Sub(later(last.at, from)) + own(last.host, e.host)
		out[i].at = later(out[i-1].at, from.Add(late)).Add(spent)
		if e.silent && (!last.silent || out[i].at.Sub(from.Add(late)) > mixMadeUp+slack) {
			late = out[i].at.Sub(due[i])
		}
	}
	return out
}

// TestOnAMachineALateBeatLosesItsFrames holds how late the call mix comes by a
// clock of the machine when its loop is held at each tenth frame, for what it
// waits and then has for itself. Its frames come in the bubble as the bridge
// sends them there: a beat late by its wait alone makes them up at once. The
// 100th frame is held itself, so it comes after the 2 s in each row with a hold.
func TestOnAMachineALateBeatLosesItsFrames(t *testing.T) {
	const ms = time.Millisecond
	itself := func(from, to time.Duration) time.Duration { return to - from }
	for _, tc := range []struct {
		name      string
		wait, own time.Duration
		audio     bool // Attendee's audio, which the bridge drops none of
		want      int  // frames in 2 s, of 100
	}{
		{"nothing", 0, 0, false, 100},
		{"100 ms and a late waking, which it makes up", 0, 100*ms + 800*time.Microsecond, false, 99},
		{"102 ms and a late waking", 0, 102*ms + 100*time.Microsecond, false, 69},
		{"105 ms", 0, 105 * ms, false, 69},
		{"100 ms of waiting", 100 * ms, 0, false, 99},
		{"60 and 40 ms", 60 * ms, 40 * ms, false, 99},
		{"60 and 43 ms", 60 * ms, 43 * ms, false, 69},
		{"80 and 80 ms", 80 * ms, 80 * ms, false, 59},
		{"audio, 80 and 80 ms", 80 * ms, 80 * ms, true, 99},
		{"audio, 110 and 110 ms, which it does not keep up with", 110 * ms, 110 * ms, true, 89},
	} {
		start := time.Now()
		var mix []liveEntry
		var host time.Duration
		for i := range 200 {
			at := start.Add(time.Duration(i) * mixBeat)
			if last := len(mix) - 1; last >= 0 && mix[last].at.After(at) {
				at = mix[last].at // the bridge makes it up
			} else if i%10 == 9 {
				at = at.Add(tc.wait)
			}
			if i%10 == 9 {
				host += tc.own
			}
			mix = append(mix, liveEntry{moment: moment{at: at, host: host}, silent: !tc.audio})
		}
		n, _ := framesIn(onAMachine(mix, mixSlack, itself), start, start.Add(2*time.Second-1))
		if n != tc.want {
			t.Errorf("%s at each tenth frame: %d frames in 2 s, want %d", tc.name, n, tc.want)
		}
	}

	// A second of audio, a second of silence and audio again, each on a beat of
	// its own. The silence starts when the bridge sends its first frame, 50 ms
	// late here, and a hold of 100 ms in it loses no frame. At its 40th frame the
	// bridge waits 120 ms, and starts the beat again itself.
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
	out := onAMachine(mix, mixSlack, itself)
	for _, tc := range []struct {
		i    int
		want time.Duration
	}{{49, 980 * ms}, {50, 1117 * ms}, {74, 1597 * ms}, {75, 1717 * ms}, {79, 1717 * ms}, {80, 1717 * ms}, {81, 1737 * ms}, {89, 1897 * ms}, {90, 2037 * ms}, {99, 2217 * ms}, {100, 2217 * ms}, {103, 2233 * ms}} {
		if at := out[tc.i].at.Sub(start); at != tc.want {
			t.Errorf("frame %d of audio, silence and audio came %v after the first, want %v", tc.i, at, tc.want)
		}
	}
}

// TestALossByAHairSaysNothingOfOneRun holds which runs of the call mix judgeMix
// takes for sure. With holds of 100 ms, two that the kernel ends 2 ms late lose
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
		longer             time.Duration // two of them, in its place
		host               time.Duration // what the host took of each
		lost, unsure, near bool
	}{
		{"nothing", 0, 0, 0, false, false, false},
		{"100 ms", 100 * ms, 100 * ms, 0, false, false, false},
		{"100 ms, and two end 3 ms late", 100 * ms, 103 * ms, 0, true, true, true},
		{"102 ms and a late waking", 102*ms + 100*time.Microsecond, 102*ms + 100*time.Microsecond, 0, true, true, true},
		{"100 ms, and two of 106 ms", 100 * ms, 106 * ms, 0, true, false, false},
		{"105 ms and a late waking", 105*ms + 100*time.Microsecond, 105*ms + 100*time.Microsecond, 0, true, false, false},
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
				if i == 39 || i == 59 {
					hold = tc.longer
				}
				itself += hold
				host += hold + tc.host
			}
			own[host] = itself
			mix = append(mix, liveEntry{moment: moment{at: start.Add(time.Duration(i) * mixBeat), host: host}, silent: true})
		}
		why, unsure, near := mixSays(mix, func(from, to time.Duration) time.Duration { return own[to] - own[from] }, wrong)
		if lost := why != ""; lost != tc.lost || unsure != tc.unsure || near != tc.near {
			t.Errorf("%s: lost %v (%s), unsure %v, near %v; want %v, %v, %v", tc.name, lost, why, unsure, near, tc.lost, tc.unsure, tc.near)
		}
	}
}

// judgeMix fails the test for what wrong says of the frames mix of the call mix,
// each with the time at which it would have come by a clock of the machine, or
// notes that the run says nothing of the bridge (mixSays).
func judgeMix(t *testing.T, mix []liveEntry, wrong func(mix []liveEntry) string) {
	t.Helper()
	why, unsure, near := mixSays(mix, func(from, to time.Duration) time.Duration { return busyFor(t, from, to) }, wrong)
	if why != "" && !unsure {
		t.Fatal(why)
	}
	if why != "" {
		t.Logf("%s, by beats so little too late that it may be the kernel's: the run says nothing", why)
	}
	note(t, func() (bool, bool) { return unsure, near })
}

// mixSays gives what wrong says of the frames mix, and whether the run says
// nothing of the bridge: wrong has nothing to say only because of what the host
// took, or only if a beat may be mixSure too late. It is near a limit in the
// second case, and in the first if twice its own time (own) would break it.
func mixSays(mix []liveEntry, own func(from, to time.Duration) time.Duration, wrong func(mix []liveEntry) string) (why string, unsure, near bool) {
	if why = wrong(onAMachine(mix, mixSlack, own)); why != "" {
		unsure = wrong(onAMachine(mix, mixSure, own)) == ""
		return why, unsure, unsure
	}
	if wrong(onAMachine(mix, mixSlack, func(from, to time.Duration) time.Duration { return to - from })) == "" {
		return "", false, false
	}
	return "", true, wrong(onAMachine(mix, mixSlack, func(from, to time.Duration) time.Duration { return 2 * own(from, to) })) != ""
}

// beatClock is the machine's clock, in a bubble the bubble's, with the call mix's
// beat in the test's hand. The beats come as they do in production until the test
// gives one (give). From then on they come only so, and the bridge's clock goes on
// by a beat with each, and not in between: one frame is due for each.
type beatClock struct {
	realClock
	now   atomic.Pointer[time.Time] // nil until the test gives a beat
	given chan struct{}
}

func newBeatClock() *beatClock { return &beatClock{given: make(chan struct{})} }

func (c *beatClock) Now() time.Time {
	if now := c.now.Load(); now != nil {
		return *now
	}
	return time.Now()
}

func (c *beatClock) ticker(d time.Duration) (beats <-chan time.Time, stop func()) {
	t, out, quit := time.NewTicker(d), make(chan time.Time), make(chan struct{})
	go func() {
		for {
			var at time.Time
			select {
			case <-quit:
				return
			case at = <-t.C:
			case <-c.given:
				t.Stop()
				at = c.Now()
			}
			select {
			case <-quit:
				return
			case out <- at:
			}
		}
	}()
	return out, sync.OnceFunc(func() {
		t.Stop()
		close(quit)
	})
}

// give gives the call mix a beat, once it has taken the last.
func (c *beatClock) give() {
	now := c.Now().Add(mixBeat)
	c.now.Store(&now)
	c.given <- struct{}{}
}

// hurried asks for mixHurried frames, hurriedTries times at most.
const (
	mixHurried   = 50
	hurriedTries = 5
)

// hurried fails the test when the call mix needs limit or more for mixHurried
// frames that come as fast as it takes them: give gives it what one frame needs,
// once the last frame is at the Pi, and frames counts those at the Pi. On the
// machine a bridge that needs longer for a frame than the frame lasts falls
// behind for good. In a bubble it may not: if it waits 12 ms for each frame and
// then has 12 ms for itself, the wait is over before the next frame is due, and
// the clock does not show the rest. Here no time passes between two frames but
// what the bridge needs, so both show. A bridge that needs too long for a frame
// does so each time, so when only what the host took keeps the limit (unsureOf),
// hurried asks again. It is the last of its test: the bubble's clock hardly goes
// on here, so the watch over how far the bridge is behind it ends (watchEnds),
// and so does the lag of the relay to the Pi.
func hurried(t *testing.T, what string, limit time.Duration, relay *lagRelay, frames func() int, give func()) {
	t.Helper()
	relay.noLag.Store(true)
	time.Sleep(200 * time.Millisecond) // the frames on their way come
	watchEnds(t)
	one := func() {
		want, began := frames()+1, time.Now()
		give()
		// Nothing sleeps here for a bridge that waits for nothing.
		for synctest.Wait(); frames() < want; synctest.Wait() {
			if time.Since(began) > clockWaitLimit {
				t.Fatalf("%s: no frame came in %v", what, clockWaitLimit)
			}
			time.Sleep(50 * time.Microsecond)
		}
	}
	one()
	for try := 1; ; try++ {
		from := momentNow()
		for range mixHurried {
			one()
		}
		now := momentNow()
		waited, own, host := now.at.Sub(from.at), busyFor(t, from.host, now.host), now.host-from.host
		if unsure, _ := unsureOf(waited, own, host, limit); unsure && try < hurriedTries {
			continue
		}
		judge(t, waited, own, host, limit)
		if took := waited + own; took >= limit {
			t.Fatalf("%s: the call mix needed %v for %d frames that came as fast as it took them, want less than %v: it falls behind a frame every 20 ms",
				what, took, mixHurried, limit)
		}
		return
	}
}

// giveFrame gives the call mix Attendee's audio of one frame, two messages of 10 ms
// received at at.
func giveFrame(audio chan<- audioIn, nonce string, at time.Time) {
	for range 2 {
		audio <- *mixChunk(nonce, 1, callMixSamples/2, at)
	}
}

// hurriedSilence is hurried for the silence that the call mix sends on its beat.
func (r *liveRig) hurriedSilence(t *testing.T) {
	t.Helper()
	for range mixCatchUp { // after Attendee's audio the silence starts some beats later
		r.clk.give()
	}
	hurried(t, "silence", mixHurried*mixBeat, r.relay, r.side.mixFrames, r.clk.give)
}

// hurriedAudio is hurried for Attendee's audio, with the beat beside it.
func (r *liveRig) hurriedAudio(t *testing.T) {
	t.Helper()
	r.clk.give()
	hurried(t, "Attendee's audio", mixHurried*mixBeat, r.relay, r.side.mixFrames, func() {
		giveFrame(r.audio, r.nonce, r.clk.Now())
		r.clk.give()
	})
}

// framesIn gives how many of the frames mix came within [from, to], and how many
// of these are silence.
func framesIn(mix []liveEntry, from, to time.Time) (n, silent int) {
	for _, e := range mix {
		if !e.at.Before(from) && !e.at.After(to) {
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
	noLag  atomic.Bool // what comes from now on passes at once
	done   chan struct{}

	mu    sync.Mutex
	conns []net.Conn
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

func (r *lagRelay) lag() time.Duration {
	if r.noLag.Load() {
		return 0
	}
	return time.Since(r.start) / 250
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
		go r.pass(bridge, pi, func() time.Duration { return 0 })
		go r.pass(pi, bridge, r.lag)
	}
}

// pass copies src to dst until either fails, each chunk held until its lag
// has passed, in order. Frozen, it drops what it holds and what it reads.
func (r *lagRelay) pass(dst, src net.Conn, lag func() time.Duration) {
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
			case line <- chunk{data: slices.Clone(buf[:n]), due: time.Now().Add(lag())}:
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
	clk := newBeatClock()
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
	deps := bridgeDeps{
		API: r.api, Link: r.link, Clock: clk, Log: log, Webhooks: r.webhooks, Audio: r.audio, Sockets: &botSockets{},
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

// feed sends Attendee's mixed audio, 10 ms messages of 1s, one each 10 ms
// for d.
func (r *liveRig) feed(d time.Duration) {
	start := time.Now()
	for i := 0; ; i++ {
		at := start.Add(time.Duration(i) * 10 * time.Millisecond)
		if !at.Before(start.Add(d)) {
			return
		}
		time.Sleep(time.Until(at))
		r.audio <- *mixChunk(r.nonce, 1, callMixSamples/2, time.Now())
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
		judgeMix(t, r.side.mix(), func(mix []liveEntry) string {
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

		r.hurriedAudio(t)
		r.hurriedSilence(t)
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
		judgeMix(t, r.side.mix(), func(mix []liveEntry) string {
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
		r.hurriedSilence(t)
	})
}
