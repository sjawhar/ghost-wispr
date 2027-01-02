package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/call"
)

const (
	// smallBuffer is what the bridge's socket asks for as its send buffer, once
	// the Pi stops reading. Linux gives its own floor, a few KB, which the call
	// mix fills in a few beats. It would fill the default only after seconds.
	smallBuffer = 1 << 10
	// socketMixFrames is how many frames of the call mix the test takes of
	// the link-up after the failed write: a second of the call.
	socketMixFrames = 50
	// socketHang is how long the test looks for a blocked write that fails,
	// over as many links as stops of the host spoil, in time that the process
	// ran (clockRunning). Only a hang reaches it.
	socketHang = 30 * time.Second
	// The call mix has a frame each 20 ms, and a beat that comes late makes up at
	// most 5 of them. The send queue holds 15 (TestTheSendQueueKeepsTheNewest15Frames).
	socketBeat   = 20 * time.Millisecond
	socketMadeUp = 5
	socketQueue  = 300 * time.Millisecond
	// socketSilence is how long the bridge gives one write to the Pi.
	socketSilence = 750 * time.Millisecond
	// writerHeld is how long the bridge's writer must stand still, beyond the
	// one beat that it waits for each frame, before the send queue can drop a
	// frame: 8 of its 15 frames, since a late beat adds 5 at once and the next
	// can come early. One hold of 190 ms does it, and so do shorter ones in a
	// row.
	writerHeld = 160 * time.Millisecond
	// socketJudged is how many link-ups in a row the test judges, each after a
	// write that the Pi blocked: a fault can show on every other link-up alone.
	socketJudged = 2
	// socketSpoiled is how many link-ups the host may spoil before the test
	// gives up: it kept the writer from running so long that a frame was lost.
	socketSpoiled = 10
)

// piSocket is the Pi's end of one connection. After stopReading it takes
// nothing more off the socket, as a Pi whose reader hangs, and what the Pi
// writes still goes out, so the bridge keeps hearing from it.
type piSocket struct {
	net.Conn
	bridge *bridgeSocket // the other end
	opened time.Time
	resume chan struct{} // closed at the test's end

	mu      sync.Mutex
	stopped bool
	last    time.Time // when it stopped, or when a read under way then ended
}

func (c *piSocket) Read(b []byte) (int, error) {
	c.mu.Lock()
	stopped := c.stopped
	c.mu.Unlock()
	if stopped {
		<-c.resume
	}
	n, err := c.Conn.Read(b)
	c.mu.Lock()
	c.last = time.Now()
	c.mu.Unlock()
	return n, err
}

func (c *piSocket) stopReading() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopped, c.last = true, time.Now()
}

// stoppedAt gives when the Pi last took anything off the socket.
func (c *piSocket) stoppedAt() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.last
}

// socketNet is the network between the bridge and the Pi: each dial is a pair
// of connected sockets of the kernel (socketpair). A write waits there for the
// reader as on TCP, and the two ways are apart. On loopback TCP they are not.
// Once the buffer of a Pi that reads nothing is full, TCP there drops the
// bridge's next frame and says that its window is 0. From then on it can take
// each acknowledgement of the bridge for one beyond that window and drop it
// too (tcp_acceptable_seq: when the frame is smaller than one unit of the
// window's scale, which is 1 KB where the largest receive buffer is 32 MB, as
// on Linux from 6.16 on). Then the Pi's pings wait for a retransmit, and the
// link can end by the bridge's read before a write fails, at each link-up.
type socketNet struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once     // closes closed
	resume chan struct{} // closed at the test's end
}

// socketPiAddr is the address that the bridge dials for the URL of a server on
// a socketNet.
const socketPiAddr = "pi:443"

func newSocketNet(t *testing.T) *socketNet {
	n := &socketNet{conns: make(chan net.Conn), closed: make(chan struct{}), resume: make(chan struct{})}
	t.Cleanup(func() { close(n.resume) })
	return n
}

func (n *socketNet) Accept() (net.Conn, error) {
	select {
	case c := <-n.conns:
		return c, nil
	case <-n.closed:
		return nil, net.ErrClosed
	}
}

func (n *socketNet) Close() error {
	n.once.Do(func() { close(n.closed) })
	return nil
}

func (n *socketNet) Addr() net.Addr { return &net.UnixAddr{Name: "pi", Net: "unix"} }

// dial is the bridge link's dial (piTarget.netDial).
func (n *socketNet) dial(ctx context.Context, network, address string) (net.Conn, error) {
	if network != "tcp" || address != socketPiAddr {
		return nil, fmt.Errorf("dial %s %s: only tcp %s is served", network, address, socketPiAddr)
	}
	ours, theirs, err := socketPair()
	if err != nil {
		return nil, err
	}
	bridge := &bridgeSocket{Conn: ours}
	pi := &piSocket{Conn: theirs, bridge: bridge, opened: time.Now(), resume: n.resume}
	select {
	case n.conns <- pi:
		return bridge, nil
	case <-n.closed:
		err = net.ErrClosed
	case <-ctx.Done():
		err = ctx.Err()
	}
	return nil, errors.Join(err, ours.Close(), theirs.Close())
}

func socketPair() (a, b net.Conn, err error) {
	syscall.ForkLock.RLock() // no process that a test starts gets them
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, nil, os.NewSyscallError("socketpair", err)
	}
	var ends [2]net.Conn
	for i, fd := range fds {
		f := os.NewFile(uintptr(fd), "socketpair")
		c, cerr := net.FileConn(f) // a copy of its own
		ends[i], err = c, errors.Join(err, cerr, f.Close())
	}
	if err != nil {
		for _, c := range ends {
			if c != nil {
				_ = c.Close()
			}
		}
		return nil, nil, err
	}
	return ends[0], ends[1], nil
}

// failedWrite is a write of the bridge that failed: when the write before it
// ended, the deadline this one was given, and when it began and ended.
type failedWrite struct {
	after    time.Time
	deadline time.Time
	began    time.Time
	ended    time.Time
	err      error
}

// bridgeSocket is the bridge's end of one connection, and keeps the first
// write on it that failed. Go gives up a write whose deadline has passed
// before it tries the socket at all, so a host that stops the process can
// fail a write that the Pi never blocked: these times tell the two apart.
type bridgeSocket struct {
	net.Conn

	mu       sync.Mutex
	deadline time.Time
	limit    time.Duration // the most time a deadline gave, up to the write that failed
	ends     []time.Time   // when each write that succeeded ended
	failed   *failedWrite
}

func (c *bridgeSocket) SetWriteDeadline(at time.Time) error {
	c.mu.Lock()
	c.deadline = at
	if c.failed == nil {
		c.limit = max(c.limit, time.Until(at))
	}
	c.mu.Unlock()
	return c.Conn.SetWriteDeadline(at)
}

func (c *bridgeSocket) Write(b []byte) (int, error) {
	c.mu.Lock()
	w := failedWrite{deadline: c.deadline, began: time.Now()}
	if n := len(c.ends); n > 0 {
		w.after = c.ends[n-1]
	}
	c.mu.Unlock()
	n, err := c.Conn.Write(b)
	w.ended, w.err = time.Now(), err
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case err == nil:
		c.ends = append(c.ends, w.ended)
	case c.failed == nil:
		c.failed = &w
	}
	return n, err
}

// writeLimit gives how long the bridge lets a write take: the most time that a
// deadline of the link's writes gave, up to the one that failed. A stop of the
// host before a deadline is set can only make that one give less, and it is
// one of the link's many.
func (c *bridgeSocket) writeLimit() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.limit
}

// heldBefore gives how long the bridge's writer stood still just before at, in
// all, and how much of that the host took: the time between the ends of two
// writes, less a beat, for each such time that ended in the last
// socketQueue, which is what the queue holds. Of a time that ends
// after at, only the part before it counts: a later hold drops no earlier
// frame.
func (c *bridgeSocket) heldBefore(t *testing.T, at time.Time) (held, byHost time.Duration) {
	t.Helper()
	c.mu.Lock()
	ends := slices.Clone(c.ends)
	c.mu.Unlock()
	from := at.Add(-socketQueue)
	for i := 1; i < len(ends) && ends[i-1].Before(at); i++ {
		end := ends[i]
		if end.After(at) {
			end = at
		}
		still := end.Sub(ends[i-1]) - socketBeat
		if still <= 0 || !end.After(from) {
			continue
		}
		held += still
		byHost += min(still, hostTook(t, hostClockAt(ends[i-1]), hostClockAt(end)))
	}
	return held, byHost
}

func (c *bridgeSocket) failure() *failedWrite {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.failed
}

// socketLink is the Pi's side of one connection on the sockets, with both
// ends of it.
type socketLink struct {
	*livePi
	pi     *piSocket
	bridge *bridgeSocket
}

// socketPi serves each connection the bridge opens, so a link that a host's
// stop ended is followed by the next.
type socketPi struct {
	mu    sync.Mutex
	links []*socketLink // in the order the bridge opened them
}

func serveSocketPi(t *testing.T, pi *linkPi) *socketPi {
	t.Helper()
	s := &socketPi{}
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case c := <-pi.conns:
				s.add(c)
			case <-quit:
				return
			}
		}
	}()
	t.Cleanup(func() {
		close(quit)
		<-done
		for _, l := range s.all() {
			l.stop()
		}
	})
	return s
}

// add takes a connection of the bridge, with both its ends, and serves it. A
// dial that a stop of the host ended can reach the Pi's handler after the dial
// that followed it, so its place on the list is by when its socket opened.
// The link is on the list before its hello goes, since the bridge writes
// nothing before that hello: so a LINK-WRITE-FAILED line that came before the
// next link opened is of the link the test stopped.
func (s *socketPi) add(c *linkConn) {
	pi := c.ws.NetConn().(*tls.Conn).NetConn().(*piSocket) // socketNet's
	l := &socketLink{livePi: newLivePi(c), pi: pi, bridge: pi.bridge}
	s.mu.Lock()
	at := len(s.links)
	for at > 0 && s.links[at-1].pi.opened.After(pi.opened) {
		at--
	}
	s.links = slices.Insert(s.links, at, l)
	s.mu.Unlock()
	_ = l.serve() // a stop of the host can have ended the link
}

func (s *socketPi) all() []*socketLink {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.links)
}

// liveAt gives when the bridge first told the Pi that the call is live, on
// whichever link-up. A chat check whose link ends under it is not sent again:
// the hello of the next link-up says that the bot is in the call.
func (s *socketPi) liveAt() time.Time {
	for _, l := range s.all() {
		if at := l.liveAt(); !at.IsZero() {
			return at
		}
	}
	return time.Time{}
}

// since gives the links the bridge opened after l; every link when l is nil.
func (s *socketPi) since(l *socketLink) []*socketLink {
	links := s.all()
	if l == nil {
		return links
	}
	return links[slices.Index(links, l)+1:]
}

// ready gives the newest of links once it has carried n frames of the call
// mix, and nil before that.
func ready(links []*socketLink, n int) *socketLink {
	if len(links) == 0 {
		return nil
	}
	l := links[len(links)-1]
	if len(l.mix()) < n {
		return nil
	}
	return l
}

// linkLog keeps the bridge's LINK lines with the time each was written, on
// the clock the rest of the test reads.
type linkLog struct {
	mu    sync.Mutex
	lines []logLine
}

type logLine struct {
	at   time.Time
	text string
}

func (g *linkLog) Write(p []byte) (int, error) {
	if strings.Contains(string(p), `"message":"LINK`) {
		g.mu.Lock()
		g.lines = append(g.lines, logLine{at: time.Now(), text: string(p)})
		g.mu.Unlock()
	}
	return len(p), nil
}

func (g *linkLog) all() []logLine {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.lines)
}

// writeFailed gives the first LINK-WRITE-FAILED line written from from on.
func (g *linkLog) writeFailed(from time.Time) (logLine, bool) {
	for _, line := range g.all() {
		if !line.at.Before(from) && strings.Contains(line.text, `"message":"LINK-WRITE-FAILED"`) {
			return line, true
		}
	}
	return logLine{}, false
}

func (g *linkLog) String() string {
	var b strings.Builder
	for _, line := range g.all() {
		b.WriteString(line.text)
	}
	return b.String()
}

// stopAndWaitForTheWrite stops the Pi reading on l and waits for the bridge
// to give up a write there. It gives that write and its log line, or says why
// this link shows neither: a host's stop can end a link another way, and can
// leave a write whose time was over before it began.
func stopAndWaitForTheWrite(t *testing.T, s *socketPi, l *socketLink, logs *linkLog, ran *clockRunning) (*failedWrite, logLine, string) {
	t.Helper()
	if err := l.bridge.Conn.(*net.UnixConn).SetWriteBuffer(smallBuffer); err != nil {
		return nil, logLine{}, "the link had ended: " + err.Error()
	}
	from := time.Now()
	l.pi.stopReading()
	for {
		later := s.since(l)
		line, logged := logs.writeFailed(from)
		switch {
		case logged && (len(later) == 0 || line.at.Before(later[0].pi.opened)):
			w := l.bridge.failure()
			switch {
			case w == nil:
				t.Fatalf("the bridge logged a failed write and no write of its socket failed: %s", line.text)
			case w.after.Before(l.pi.stoppedAt()):
				return nil, line, "the write that failed may have begun before the Pi stopped reading"
			case !w.began.Before(w.deadline):
				return nil, line, "the write had no time left when it began"
			}
			return w, line, ""
		case len(later) > 0:
			return nil, line, "the link ended with no failed write"
		case ran.time() > socketHang:
			t.Fatalf("the bridge logged no LINK-WRITE-FAILED in %v, with the Pi reading nothing of its socket for %v; its LINK lines:\n%s",
				socketHang, time.Since(l.pi.stoppedAt()), logs)
		}
		time.Sleep(time.Millisecond)
	}
}

// blockAWrite stops the Pi reading on a link-up after the link last, any when
// last is nil, until the bridge gives up a write that the Pi blocked, and
// checks how it gave it up. It gives the link and the write.
func blockAWrite(t *testing.T, s *socketPi, last *socketLink, logs *linkLog) (*socketLink, *failedWrite) {
	t.Helper()
	stopped := last
	var w *failedWrite
	var line logLine
	for ran := (clockRunning{last: time.Now()}); w == nil; {
		var l *socketLink
		clockWaitFor(t, func() bool { ran.time(); l = ready(s.since(stopped), 1); return l != nil }, "the call mix on a link-up at the Pi")
		stopped = l
		var spoiled string
		if w, line, spoiled = stopAndWaitForTheWrite(t, s, stopped, logs, &ran); w == nil {
			if ran.time() > socketHang {
				t.Fatalf("in %v no write the Pi blocked failed: %s; the bridge's LINK lines:\n%s", socketHang, spoiled, logs)
			}
			t.Logf("link %d: %s; the test stops the Pi of the next link-up", len(s.all()), spoiled)
		}
	}
	var got struct{ Severity, Error string }
	if err := json.Unmarshal([]byte(line.text), &got); err != nil {
		t.Fatalf("the LINK-WRITE-FAILED line is not one JSON object: %s", line.text)
	}
	if got.Error != "status=none reason=timeout" || got.Severity != "WARNING" || !errors.Is(w.err, os.ErrDeadlineExceeded) {
		t.Fatalf("the LINK-WRITE-FAILED line = %s, and the socket's own error %v; want severity WARNING, error status=none reason=timeout, and a timeout",
			line.text, w.err)
	}
	// The bridge gives a write its deadline after the write before it ended, so
	// a host that stops the process can make both of these only longer.
	if waited := w.ended.Sub(w.after); waited < socketSilence || w.ended.Before(w.deadline) {
		t.Fatalf("the bridge gave the write up %v after the write before it ended, and %v after its deadline; a write has %v",
			waited, w.ended.Sub(w.deadline), socketSilence)
	}
	if limit := stopped.bridge.writeLimit(); limit > socketSilence || limit < socketSilence-5*time.Millisecond {
		t.Fatalf("the bridge gives a write to the Pi at most %v; want %v", limit, socketSilence)
	}
	return stopped, w
}

// The spec, "Keepalive and a lost link": a write the link cannot finish ends
// the link, and the bridge dials again. The live rig runs here on sockets of
// the kernel (socketNet) and the wall clock, which the in-memory network of
// the other tests has not: a socket's buffers, and a write that waits for the
// Pi to read.
// The Pi stops reading its socket and still pings, so the bridge's read side
// stays alive; the call mix fills the socket, and the next write blocks. The
// bridge gives that write up after linkSilence and logs its class, and the
// call mix goes on at its 20 ms beat on the link-up that follows, carrying on
// the sequence.
//
// The time a write has is read off the deadlines the bridge sets. Every other
// bound but socketHang and the limit of a wait is a lower bound, which a host
// that stops the process can only make longer. Such a stop can end a link by
// itself, by the bridge's read deadline as well as by the deadline of a write
// the Pi never blocked: the test takes the next link and stops the Pi of that
// one. The two ends of the socket say which happened, from the write before
// the one that failed and from the deadline it was given. Nor does a gap in the
// sequence count when the host kept the bridge's writer from running before it,
// as the witness saw (heldBefore).
func TestTheBridgeRecoversFromAPiThatStopsReadingItsSocket(t *testing.T) {
	sockets := newSocketNet(t)
	pi := startLinkPiOn(t, memServer(sockets), newLinkCA(t), linkPiName, nil)
	md := startLinkMetadata(t)
	logs := &linkLog{}
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	// The test serves every link-up, the one the chat check comes on and
	// each one after a link ends, so the bridge always has a Pi.
	s := serveSocketPi(t, pi)
	startLiveRigOn(t, realClock{}, pi, md, func(l *linkClient) {
		l.pi.netDial, l.pi.metadata = sockets.dial, &http.Client{Transport: transport}
	}, logs, s)

	var stopped *socketLink
	for judged, spoiled := 0, 0; judged < socketJudged; {
		var next, back *socketLink
		var w *failedWrite
		stopped, w = blockAWrite(t, s, stopped, logs)
		clockWaitFor(t, func() bool { next = ready(s.since(stopped), 0); return next != nil }, "the bridge to dial again after the failed write")
		// The bridge dials at once, or linkRetry after its last dial when the link
		// was shorter than that. A second of its own after the write is late: the
		// TLS goodbye of a close (closeSocket) would take 5.
		from, to := hostClockAt(w.ended), hostClockAt(next.pi.opened)
		if own := to - from - hostTook(t, from, to); own >= time.Second {
			t.Fatalf("the bridge dialed again %v after the failed write, %v of that its own; want it at once", next.pi.opened.Sub(w.ended), own)
		}
		clockWaitFor(t, func() bool { back = ready(s.since(stopped), socketMixFrames); return back != nil },
			"the call mix's frames on a link-up after the failed write")
		if first := back.entries()[0]; first.typ != call.TypeHello {
			t.Fatalf("the bridge's first message on the link-up after the failed write is a %s, want its hello", first.typ)
		}
		frames := back.mix()[:socketMixFrames]
		before := stopped.mix()
		if last := before[len(before)-1].seq; frames[0].seq <= last {
			t.Fatalf("the call mix starts the link-up after the failed write at sequence %d, and the link before it ended at %d; a link-up starts no new sequence",
				frames[0].seq, last)
		}
		if gap := gapByHost(t, back.bridge, frames); gap != "" {
			if spoiled++; spoiled > socketSpoiled {
				t.Fatalf("the host spoiled %d link-ups; the last: %s", spoiled, gap)
			}
			t.Logf("link %d: %s; the test stops the Pi of this link-up", len(s.all()), gap)
			judged = 0
			continue
		}
		judged++
		// The socket opened before the link-up, and the beat starts on the
		// link-up, so no frame of it was due before. One beat may make up at
		// most 5 frames, and the rest are 20 ms apart.
		took := frames[socketMixFrames-1].at.Sub(back.pi.opened)
		if want := (socketMixFrames - 1 - socketMadeUp) * socketBeat; took < want {
			t.Fatalf("%d frames of the call mix came within %v of the new link; the 20 ms beat takes at least %v, with at most %d of them made up",
				socketMixFrames, took, want, socketMadeUp)
		}
		t.Logf("the socket filled in %v, the write failed %v later, the bridge dialed again %v after that, and %d frames of the call mix came in %v",
			w.began.Sub(stopped.pi.stoppedAt()), w.ended.Sub(w.began), next.pi.opened.Sub(w.ended), socketMixFrames, took)
	}
}

// gapByHost fails the test at a gap in the sequence of frames, unless the host
// kept the bridge's writer from running long enough before it to drop as many
// frames as were lost: then it says so.
func gapByHost(t *testing.T, bridge *bridgeSocket, frames []liveEntry) string {
	t.Helper()
	for i, f := range frames[1:] {
		if f.seq == frames[i].seq+1 {
			continue
		}
		held, byHost := bridge.heldBefore(t, f.at)
		gap := fmt.Sprintf("frames %d and %d of the call mix on the new link-up have sequences %d and %d; want each one more than the last; the bridge's writer stood still for %v before it, %v of that by the host",
			i, i+1, frames[i].seq, f.seq, held, byHost)
		// The queue keeps what comes in the first writerHeld of a hold, and
		// only the rest is dropped. Half of writerHeld is room for a beat that
		// comes early.
		lost := time.Duration(f.seq-frames[i].seq-1) * socketBeat
		if byHost < writerHeld || lost > byHost-writerHeld/2 || f.seq <= frames[i].seq {
			t.Fatal(gap)
		}
		return gap
	}
	return ""
}
