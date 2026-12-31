package main

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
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

// liveEntry is one message of the bridge at the live Pi: when it came, its
// control type or "frame", and for a frame its stream and whether every
// sample is 0.
type liveEntry struct {
	at     time.Time
	typ    string
	stream uint8
	silent bool
}

// livePi is the Pi's side of one connection in the live tests: it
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

// memLink is the fake Pi and the metadata server on an in-memory network
// (memnet), the Pi behind a lagRelay.
type memLink struct {
	pi       *linkPi
	md       *linkMetadata
	relay    *lagRelay
	metadata *http.Client
}

// startMemLink starts a memLink. Call it inside a testing/synctest bubble.
// The times a test measures there are the bubble's. A wait of the bridge or
// the link on a timer, a channel or the network lasts its full length in it,
// and the time in which the host runs none of the process's goroutines does
// not count. On the wall clock it did: a loaded host that stopped the bridge,
// the relay and the Pi together for 250 ms read as the bridge's silence. The
// time a goroutine computes or is in a system call does not count either, so
// no test here sees a bridge that stalls that way.
func startMemLink(t *testing.T) *memLink {
	t.Helper()
	return startMemLinkAs(t, linkPiName, nil)
}

// startMemLinkAs is startMemLink with the Pi's certificate for certName, and
// auto as the hello it sends each connection (nil: the test sends it).
func startMemLinkAs(t *testing.T, certName string, auto *call.Hello) *memLink {
	t.Helper()
	piNet, mdNet := memnet.Listen(), memnet.Listen()
	transport := &http.Transport{DialContext: mdNet.Dial}
	m := &memLink{
		pi:       startLinkPiOn(t, memServer(piNet), newLinkCA(t), certName, auto),
		md:       startLinkMetadataOn(t, memServer(mdNet)),
		relay:    startLagRelay(t, piNet),
		metadata: &http.Client{Transport: transport},
	}
	t.Cleanup(transport.CloseIdleConnections)
	return m
}

// join makes l dial the Pi, through the relay, and the metadata server.
func (m *memLink) join(l *linkClient) {
	l.pi.netDial, l.pi.metadata = m.relay.ln.Dial, m.metadata
}

// joinDirect is join with no relay, which reads what the Pi does not.
func (m *memLink) joinDirect(l *linkClient) {
	l.pi.netDial, l.pi.metadata = m.relay.pi.Dial, m.metadata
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

func (r *lagRelay) lag() time.Duration { return time.Since(r.start) / 250 }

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

// liveAt is when the chat check came: the rig's own Pi has one link-up.
func (p *livePi) liveAt() time.Time { return p.firstOf(call.TypeChatCheck) }

// startLiveRig starts the rig on the in-memory network (startMemLink): call
// it inside a testing/synctest bubble.
func startLiveRig(t *testing.T) *liveRig {
	t.Helper()
	m := startMemLink(t)
	return startLiveRigOn(t, m.pi, m.md, m.join, io.Discard, nil)
}

// startLiveRigOn starts the rig to the Pi pi, with md as the metadata
// server, join to make the bridge's link dial them, and the bridge's log on
// logTo. side serves the Pi's links; with nil the rig serves the first one
// itself, as r.side. A rig on loopback sockets (callmix_socket_test.go)
// reads the log and runs on the wall clock, outside a bubble.
func startLiveRigOn(t *testing.T, pi *linkPi, md *linkMetadata, join func(*linkClient), logTo io.Writer, side piSide) *liveRig {
	t.Helper()
	clk := realClock{}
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
	synctest.Test(t, func(t *testing.T) {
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
	synctest.Test(t, func(t *testing.T) {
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
		select {
		case <-held:
		case <-time.After(noticeWindow + clockWaitLimit):
			t.Fatal("the join's consent notice was not posted")
		}

		downAt := time.Now()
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
		select {
		case <-released:
			t.Fatal("the hold ended before the audio reached the Pi: the test cannot show the link-up during it")
		default:
		}
	})
}
