package main

import (
	"context"
	"io"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/call"
)

// The Pi's rule in a call after the chat check (spec, "Keepalive and a lost
// link"): it counts the link down after 250 ms with no message from the
// bridge, and it pings every 250 ms.
const (
	livePiSilence = 250 * time.Millisecond
	livePiPing    = 250 * time.Millisecond
)

// liveEntry is one message of the bridge at the live Pi: when it came, its
// control type or "frame", and for a frame its stream and whether every
// sample is 0.
type liveEntry struct {
	at     time.Time
	typ    string
	stream uint8
	silent bool
}

// livePi is the Pi's side of one connection in the real-time tests: it
// sends its hello, and from the bridge's hello on it pings every 250 ms, as
// the Pi does, and keeps each message of the bridge with its time.
type livePi struct {
	c    *linkConn
	quit chan struct{}
	once sync.Once

	mu      sync.Mutex
	got     []liveEntry
	helloAt time.Time
}

func serveLivePi(t *testing.T, c *linkConn) *livePi {
	t.Helper()
	p := &livePi{c: c, quit: make(chan struct{})}
	c.send(t, call.Control{Type: call.TypeHello, Hello: linkPiHello(call.BuildRelease, 1)})
	t.Cleanup(p.stop)
	go func() {
		for {
			kind, data, err := c.ws.ReadMessage()
			if err != nil {
				return
			}
			e := liveEntry{at: time.Now()}
			if kind == websocket.BinaryMessage {
				var f call.Frame
				if call.ParseFrame(data, &f) != nil {
					continue
				}
				e.typ, e.stream = "frame", f.Stream
				e.silent = !slices.ContainsFunc(f.PCM, func(s int16) bool { return s != 0 })
			} else {
				ctrl, err := call.ParseControl(data)
				if err != nil {
					continue
				}
				e.typ = ctrl.Type
			}
			p.mu.Lock()
			p.got = append(p.got, e)
			first := e.typ == call.TypeHello && p.helloAt.IsZero()
			if first {
				p.helloAt = e.at
			}
			p.mu.Unlock()
			if first {
				go p.ping()
			}
		}
	}()
	return p
}

// ping pings every 250 ms from the bridge's hello, until stop or a failed
// write.
func (p *livePi) ping() {
	tick := time.NewTicker(livePiPing)
	defer tick.Stop()
	for seq := uint64(1); ; seq++ {
		select {
		case <-p.quit:
			return
		case <-tick.C:
		}
		if p.c.sendControl(call.Control{Type: call.TypePing, Ping: &call.Ping{Seq: seq, PiClockUS: time.Now().UnixMicro()}}) != nil {
			return
		}
	}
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

// longestSilence gives the longest time with no message of the bridge
// within [from, to], as the Pi measures it, and when it began.
func (p *livePi) longestSilence(from, to time.Time) (time.Duration, time.Time) {
	last, longest, at := from, time.Duration(0), from
	for _, e := range p.entries() {
		if e.at.Before(from) || e.at.After(to) {
			continue
		}
		if d := e.at.Sub(last); d > longest {
			longest, at = d, last
		}
		last = e.at
	}
	if d := to.Sub(last); d > longest {
		longest, at = d, last
	}
	return longest, at
}

// mixFrames gives the call mix's frames that came within [from, to], and how
// many of them are silence.
func (p *livePi) mixFrames(from, to time.Time) (n, silent int) {
	for _, e := range p.entries() {
		if e.typ == "frame" && e.stream == call.StreamCallMix && !e.at.Before(from) && !e.at.After(to) {
			n++
			if e.silent {
				silent++
			}
		}
	}
	return n, silent
}

// lagRelay is a TCP relay between the bridge and the Pi that delays what the
// bridge sends by a lag that grows by 1 ms every 250 ms, so each pong's
// round trip is longer than the last; what the Pi sends passes at once.
type lagRelay struct {
	ln     net.Listener
	target string
	start  time.Time
	done   chan struct{}

	mu    sync.Mutex
	conns []net.Conn
}

func startLagRelay(t *testing.T, target string) *lagRelay {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &lagRelay{ln: ln, target: target, start: time.Now(), done: make(chan struct{})}
	go r.accept()
	t.Cleanup(func() {
		close(r.done)
		_ = ln.Close()
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, c := range r.conns {
			_ = c.Close()
		}
	})
	return r
}

func (r *lagRelay) addr() string { return r.ln.Addr().String() }

func (r *lagRelay) lag() time.Duration { return time.Since(r.start) / 250 }

func (r *lagRelay) accept() {
	for {
		bridge, err := r.ln.Accept()
		if err != nil {
			return
		}
		pi, err := net.Dial("tcp", r.target)
		if err != nil {
			_ = bridge.Close()
			continue
		}
		r.mu.Lock()
		r.conns = append(r.conns, bridge, pi)
		r.mu.Unlock()
		go func() {
			_, _ = io.Copy(bridge, pi)
			_ = bridge.Close()
			_ = pi.Close()
		}()
		go r.delay(pi, bridge)
	}
}

// delay copies src to dst, each chunk held until its lag has passed, in
// order.
func (r *lagRelay) delay(dst, src net.Conn) {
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
			case line <- chunk{data: slices.Clone(buf[:n]), due: time.Now().Add(r.lag())}:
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
		time.Sleep(time.Until(c.due))
		if _, err := dst.Write(c.data); err != nil {
			return
		}
	}
}

// jumpClock is the real clock, which a test can move forward at once: the
// bridge's time bounds of seconds (the consent notice's 10 s window) pass
// without waiting, while the call mix's beat and the link run in real time.
type jumpClock struct{ off atomic.Int64 }

func (c *jumpClock) Now() time.Time                         { return time.Now().Add(time.Duration(c.off.Load())) }
func (c *jumpClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// ticker ticks in real time, as realClock's does (realTimeClock).
func (c *jumpClock) ticker(d time.Duration) (<-chan time.Time, func()) {
	t := time.NewTicker(d)
	return t.C, t.Stop
}

// jump moves the clock d forward.
func (c *jumpClock) jump(d time.Duration) { c.off.Add(int64(d)) }

// liveRig is runBridge on a real clock with the release link client, to a
// Pi the test serves through a lagRelay, with a fake Attendee and a
// calendar whose one event is in progress. The bot is admitted and its chat
// check passed.
type liveRig struct {
	t        *testing.T
	clk      *jumpClock
	pi       *linkPi
	link     *linkClient
	api      *fakeAttendee
	webhooks chan webhookEvent
	audio    chan audioIn
	side     *livePi
	id       string
	nonce    string
	checkAt  time.Time // when the passed chat check came at the Pi
	logs     *botLogs
}

func startLiveRig(t *testing.T) *liveRig {
	t.Helper()
	clk := &jumpClock{}
	now := time.Now()
	ca := newLinkCA(t)
	r := &liveRig{
		t: t, clk: clk, pi: startLinkPi(t, ca, linkPiName, nil), api: newFakeAttendee(clk),
		webhooks: make(chan webhookEvent), audio: make(chan audioIn, audioQueue),
	}
	md := startLinkMetadata(t)
	relay := startLagRelay(t, r.pi.addr())
	s := linkSettings(r.pi, md)
	s.PiAddress = relay.addr()
	s.AudioPort, s.WebhookPort, s.BridgeKey = 9443, 9081, []byte("bridge-key")
	r.logs = &botLogs{}
	log := newLogger(r.logs, "bridge", slog.LevelDebug)
	r.link = newLinkClient(&s, ca.roots, clk, log)
	deps := bridgeDeps{
		API: r.api, Link: r.link, Clock: clk, Log: log, Webhooks: r.webhooks, Audio: r.audio, Sockets: &botSockets{},
		Calendar: newFakeCalendar(clk, botCalEvent("ev1", now.Add(-time.Minute), now.Add(30*time.Minute))),
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- runBridge(ctx, s, deps) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("runBridge: %v", err)
			}
		case <-time.After(clockWaitLimit):
			t.Error("runBridge did not return after its context ended")
		}
	})

	r.side = serveLivePi(t, r.pi.next(t))
	clockWaitFor(t, func() bool { return len(r.api.createdSettings()) == 1 }, "the event's bot")
	r.id, r.nonce = r.api.callsOf("CreateBot")[0].ID, r.api.createdSettings()[0].Nonce
	r.api.setBot(r.id, "joined_recording", botEvent{Type: "joined_meeting", At: clk.Now()})
	r.webhooks <- webhookEvent{Trigger: "bot.state_change", BotID: r.id, State: &stateChange{New: "joined_recording", Old: "joining", EventType: "joined_meeting"}}
	r.chat("bot-device", botTexts().Consent)
	clockWaitFor(t, func() bool { return !r.side.firstOf(call.TypeChatCheck).IsZero() }, "the chat check at the Pi")
	r.checkAt = r.side.firstOf(call.TypeChatCheck)
	return r
}

// chat writes a line in the call's chat, through Attendee's webhook.
func (r *liveRig) chat(sender, text string) {
	r.api.mu.Lock()
	m := chatMessage{ID: "chat-" + strconv.Itoa(len(r.api.chats[r.id])+1), SenderID: sender, Text: text, At: r.clk.Now()}
	r.api.chats[r.id] = append(r.api.chats[r.id], m)
	r.api.mu.Unlock()
	r.webhooks <- webhookEvent{Trigger: "chat_messages.update", BotID: r.id, Chat: &m}
}

// feed sends Attendee's mixed audio, 10 ms messages of 1s, for d in real
// time.
func (r *liveRig) feed(d time.Duration) {
	start := time.Now()
	for i := 0; ; i++ {
		at := start.Add(time.Duration(i) * 10 * time.Millisecond)
		if !at.Before(start.Add(d)) {
			return
		}
		time.Sleep(time.Until(at))
		r.audio <- *mixChunk(r.nonce, 1, callMixSamples/2, r.clk.Now())
	}
}

// The spec, "Keepalive and a lost link": in a call after the chat check the
// Pi counts the link down after 250 ms with no message of the bridge, and
// the call mix every 20 ms is what keeps it up. Attendee's audio can stop
// for a while (a pause, its socket reconnecting): the call mix then goes on
// at 20 ms with silence frames, so the Pi never sees 250 ms with no message.
// Here Attendee sends 1 s of audio, nothing for 2 s, then 1 s again.
func TestTheCallMixKeepsItsCadenceThroughAGapInAttendeesAudio(t *testing.T) {
	r := startLiveRig(t)
	r.feed(time.Second)
	gapFrom := time.Now()
	time.Sleep(2 * time.Second)
	gapTo := time.Now()
	r.feed(time.Second)
	end := time.Now()

	if d, at := r.side.longestSilence(r.checkAt, end); d >= livePiSilence {
		t.Fatalf("after the chat check the Pi went %v with no message of the bridge, from %v after the check; want less than 250 ms",
			d, at.Sub(r.checkAt))
	}
	// The gap less a margin each side for the audio and the frames in flight.
	from, to := gapFrom.Add(200*time.Millisecond), gapTo.Add(-100*time.Millisecond)
	n, silent := r.side.mixFrames(from, to)
	t.Logf("frames of the call mix during %v of Attendee's silence: %d, %d of them silence", to.Sub(from), n, silent)
	if want := int(to.Sub(from)/(20*time.Millisecond)) * 9 / 10; n < want || silent != n {
		t.Fatalf("frames of the call mix during %v of Attendee's silence = %d, %d of them silence; want at least %d, all silence",
			to.Sub(from), n, silent, want)
	}
	if n, silent := r.side.mixFrames(gapTo.Add(200*time.Millisecond), end); n == 0 || silent == n {
		t.Fatalf("frames after Attendee's audio came back = %d, %d of them silence; want its audio", n, silent)
	}

	// The rate count counts Attendee's samples alone: its first 10 s window
	// holds 2 s at 24,000 a second, though the Pi got about 4 s of frames.
	r.clk.jump(rateWindow)
	var rates []string
	clockWaitFor(t, func() bool {
		rates = rates[:0]
		for _, m := range r.logs.messages(t) {
			if strings.HasPrefix(m, "RATE samples_per_second=") {
				rates = append(rates, m)
			}
		}
		return len(rates) > 0
	}, "the rate count's first window")
	if want := "RATE samples_per_second=4800"; rates[0] != want {
		t.Fatalf("the rate count's first window = %q, want %q: Attendee's 2 s of audio, and no silence frame", rates[0], want)
	}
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
	r := startLiveRig(t)
	held, released := make(chan struct{}, 1), make(chan struct{})
	r.api.fail(func(a *fakeAttendee) {
		a.chatHold = func(ctx context.Context) {
			held <- struct{}{}
			<-ctx.Done()
			close(released)
		}
	})
	// The admission posted the consent notice; a join posts the next one at
	// the end of its 10 s window, which the jump brings now.
	p := participantEvent{ID: "spaces/s/devices/p1", Name: "Person One", Join: true, At: r.clk.Now()}
	r.webhooks <- webhookEvent{Trigger: "participant_events.join_leave", BotID: r.id, Participant: &p}
	r.clk.jump(noticeWindow + time.Second)
	select {
	case <-held:
	case <-time.After(clockWaitLimit):
		t.Fatal("the join's consent notice was not posted")
	}

	downAt := r.clk.Now()
	r.side.stop()
	r.side.c.close(websocket.CloseNormalClosure, "")
	r.side = serveLivePi(t, r.pi.next(t))
	clockWaitFor(t, func() bool { return !r.side.firstOf(call.TypeHello).IsZero() }, "the bridge's hello on the next link-up")
	helloAt := r.side.firstOf(call.TypeHello)
	select {
	case <-released:
		t.Fatal("the hold ended before the next link-up: the test cannot show the link-up during it")
	case <-time.After(2 * time.Second):
	}
	until := time.Now()
	select {
	case <-released:
		t.Fatal("the hold ended during the measure")
	default:
	}

	if d, at := r.side.longestSilence(helloAt, until); d >= livePiSilence {
		t.Fatalf("on the link-up during the loop's hold the Pi went %v with no message of the bridge, from %v after its hello; want less than 250 ms",
			d, at.Sub(helloAt))
	}
	n, _ := r.side.mixFrames(helloAt, until)
	t.Logf("frames of the call mix in the %v after the link-up during the hold: %d", until.Sub(helloAt), n)
	if want := int(until.Sub(helloAt)/(20*time.Millisecond)) * 9 / 10; n < want {
		t.Fatalf("frames of the call mix in the %v after the link-up during the hold = %d, want at least %d: one every 20 ms", until.Sub(helloAt), n, want)
	}

	r.audio <- *mixChunk(r.nonce, 1, callMixSamples, downAt)
	r.audio <- *mixChunk(r.nonce, 1, callMixSamples, r.clk.Now())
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
	select {
	case <-released:
		t.Fatal("the hold ended before the audio reached the Pi: the test cannot show the link-up during it")
	default:
	}
}
