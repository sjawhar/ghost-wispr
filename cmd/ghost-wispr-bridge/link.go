package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/call"
)

const (
	// linkReadLimit bounds one message of the Pi (C2): a frame is under
	// 1 KB, a hello a few.
	linkReadLimit = 64 << 10
	// linkSilence is how long the link may go with no message from the Pi
	// before the bridge counts it down (spec, "Keepalive and a lost link"):
	// the Pi pings every 250 ms. A write that cannot finish in that time
	// ends the link too: the Pi has read nothing for as long.
	linkSilence = 750 * time.Millisecond
	// linkRetry is the time from one dial to the next while the link is
	// down: the bridge dials at once when a link that lasted this long
	// drops, and then every 1 s (C2).
	linkRetry = time.Second
	// linkVersionRetry is the time to the next dial after a Pi that shares
	// no link version with the bridge: its release changes only by an
	// update (C2).
	linkVersionRetry = 60 * time.Second
	// linkDialTimeout bounds the ID token's request, and the dial: TCP, TLS
	// and the upgrade, about three round trips. The longest round trip
	// measured from us-west4 was 216 ms, and us-central1 adds an estimated
	// 24 to 40 ms (spec, Limits, "Keepalive"), so a dial takes under 1 s;
	// 3 s leaves room, and bounds the time between dials on a path that
	// drops packets.
	linkDialTimeout = 3 * time.Second
	// linkQueueFrames is how many audio frames may wait to be written:
	// 300 ms of the call mix, the most the Pi's jitter buffer holds before
	// it drops the oldest (spec, "The call input"). Older audio would only
	// be dropped there.
	linkQueueFrames = 15
	// linkRecvQueue is the room for the Pi's control messages before
	// runBridge's loop takes them; one waits for room. The Pi sends a few a
	// minute (state, post, cancel), so the loop's longest wait on Attendee
	// does not fill it.
	linkRecvQueue = 64
	// linkFrameQueue is the room for the Pi's audio frames before they are
	// taken: 1.28 s of a stream. A frame that finds no room is dropped and
	// counted; frames never wait, so they never hold up a control message,
	// nor the reader that answers the Pi's pings.
	linkFrameQueue = 64
	// The close of a Pi that shares no link version with the bridge (C2).
	linkVersionClose  = 4001
	linkVersionReason = "link_version"
	// tokenResponseLimit bounds the metadata server's answer: an ID token
	// is about 1 KB.
	tokenResponseLimit = 64 << 10
)

// errLinkDown is the error of Send and SendAudio while the link is down.
var errLinkDown = errors.New("the link to the Pi is down")

// linkRunner is a link that dials the Pi itself: runBridge runs its dial
// loop beside its own loop. The callfault build's fake Pi dials nothing, so
// a test run with fake_pi, or with a refused run spec, reaches no Pi.
type linkRunner interface {
	run(ctx context.Context)
	// dialed tells whether the first dial has ended, up or failed: before,
	// a bridge just started does not know whether the link is down.
	dialed() bool
}

// helloAnswerer is a link that answers the Pi's hello itself at each
// link-up, with the bridge's hello runBridge's loop gave it last, so a
// link-up never waits on the loop: the Pi closes a link whose bridge hello
// has not come within 750 ms, and the loop waits up to 5 s on Attendee. The
// loop's own answer to that link-up then finds it answered.
type helloAnswerer interface {
	// answerWith gives the hello to answer the next link-ups with; the link
	// keeps h and never changes it.
	answerWith(h *call.Hello)
	// answeredWith gives the hello the link answered link-up gen with
	// itself, and when that link-up came, if it did.
	answeredWith(gen uint64) (h call.Hello, upAt time.Time, ok bool)
}

// piTarget is where the bridge's link goes: the Pi's address with its port,
// the name its certificate must carry, the audience of the bridge's ID
// token, the metadata server that mints it, and the roots that check the
// certificate (nil: the system's). The link client and the callfault
// build's probe_network reach the Pi through it alike. Only a test sets
// netDial and metadata; unset, as in both builds, the dial is the network's
// and the token comes through metadataClient.
type piTarget struct {
	addr, name, audience, metadataURL string
	roots                             *x509.CertPool
	netDial                           func(ctx context.Context, network, address string) (net.Conn, error)
	metadata                          *http.Client
}

// tlsConfig checks the Pi's certificate for its tailnet name, so the bridge
// dials the Pi's address and makes no DNS lookup (spec, "The link").
func (p *piTarget) tlsConfig() *tls.Config {
	return &tls.Config{ServerName: p.name, RootCAs: p.roots, MinVersion: tls.VersionTLS12}
}

// metadataClient asks the metadata server directly, never through a proxy;
// one client, so its connection is kept between the dials' tokens.
var metadataClient = &http.Client{Transport: &http.Transport{}}

// metadataStatusError is the metadata server's answer other than 200.
type metadataStatusError struct{ Status int }

func (e *metadataStatusError) Error() string {
	return "the metadata server answered " + strconv.Itoa(e.Status)
}

// idToken mints a Google ID token of the instance's account for audience
// from the metadata server (spec, "The bridge's identity"), with
// format=full: the Pi's authorization reads the token's email.
func (p *piTarget) idToken(ctx context.Context, audience string) (string, error) {
	u := p.metadataURL + "/computeMetadata/v1/instance/service-accounts/default/identity?" +
		url.Values{"audience": {audience}, "format": {"full"}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	client := p.metadata
	if client == nil {
		client = metadataClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, tokenResponseLimit))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", &metadataStatusError{Status: resp.StatusCode}
	}
	token := strings.TrimSpace(string(body))
	if token == "" {
		return "", errors.New("the metadata server gave an empty token")
	}
	return token, nil
}

// dial opens wss://<addr>/call, with token as its bearer token when it is
// not empty. No compression: the Pi's frames are PCM, which it barely
// shrinks, and the link's delay counts.
func (p *piTarget) dial(ctx context.Context, token string) (*websocket.Conn, *http.Response, error) {
	d := websocket.Dialer{
		NetDialContext:   p.netDial, // nil: a net.Dialer's
		TLSClientConfig:  p.tlsConfig(),
		HandshakeTimeout: linkDialTimeout,
	}
	header := http.Header{}
	if token != "" {
		header.Set("Authorization", "Bearer "+token)
	}
	return d.DialContext(ctx, "wss://"+p.addr+"/call", header)
}

// linkClient is the release bridge's link to the Pi (C2), a call.PiLink.
// Its dial loop, run, opens one link at a time with a fresh ID token. At
// each link-up it answers the Pi's hello with the bridge's (helloAnswerer)
// and puts the Pi's hello on Recv; it answers each of the Pi's pings itself
// with a pong that gives the pause state, so the keepalive does not wait on
// runBridge's loop; its reader puts the Pi's frames on their own channel,
// which never makes it wait; and it writes the bridge's messages through
// one call.SendQueue for each link-up. It counts what it carries over the
// bot's call for LINK-STATS (linkstats.go).
type linkClient struct {
	pi     piTarget
	clock  clock
	log    *slog.Logger
	recv   chan call.Message
	frames chan *call.Frame
	stats  linkCounts
	answer atomic.Pointer[call.Hello] // the bridge's hello the loop gave last; nil before
	ended  atomic.Bool                // the first dial ended: the link came up, or the dial failed

	mu sync.Mutex
	// pause gives the pause state each pong and each hello of the link
	// carries. Until the chat's pause work (slice 7) it is notPaused; that
	// work sets it.
	pause       func() (paused bool, chatTime string)
	hello       call.Hello      // the Pi's last hello
	up          bool            // the Pi's hello came on the connection open now
	common      bool            // the open link shares a link version with the bridge
	gen         uint64          // link-ups so far
	queue       *call.SendQueue // the open link's; nil while down
	bridgeHello bool            // the open link took the bridge's hello
	selfGen     uint64          // the last link-up the link answered itself; 0 for none
	selfHello   call.Hello      // the hello it answered that link-up with
	selfAt      time.Time       // when that link-up came, on the bridge's clock
}

// notPaused is the pause state before the chat's pause work (slice 7): not
// paused, with no chat time.
func notPaused() (bool, string) { return false, "" }

// newLinkClient makes the link to the Pi that s names: BRIDGE_PI_ADDRESS,
// on Serve's port 443 unless it names one, BRIDGE_PI_NAME and
// BRIDGE_PI_AUDIENCE, with ID tokens from s.MetadataURL. roots checks the
// Pi's certificate; nil, as the release gives, takes the system's.
func newLinkClient(s *settings, roots *x509.CertPool, clk clock, log *slog.Logger) *linkClient {
	return &linkClient{
		pi:    piTarget{addr: withPort(s.PiAddress, "443"), name: s.PiName, audience: s.PiAudience, metadataURL: s.MetadataURL, roots: roots},
		clock: clk, log: log, recv: make(chan call.Message, linkRecvQueue), frames: make(chan *call.Frame, linkFrameQueue),
		pause: notPaused,
	}
}

// counts gives what the link carried over the bot's call (linkCounter).
func (l *linkClient) counts() *linkCounts { return &l.stats }

// linkAttempt is how one dial ended.
type linkAttempt struct {
	linked   bool   // the Pi's hello came
	mismatch bool   // the Pi shares no link version with the bridge, by its hello or its close
	step     string // where a dial that never linked failed: token, dial or hello
	status   int    // the HTTP status of a refused dial; 0 for none
	err      error
}

// run dials the Pi and keeps one link open until ctx ends: at once, then
// one dial every linkRetry while the link is down, and after a Pi that
// shares no link version, linkVersionRetry. The next dial is linkRetry after
// the last one began, a time it waits for (Until), so a dial that lasted
// longer than linkRetry is followed at once. It logs the first failed dial
// of a time down, and then every 60th, with the step and the status.
func (l *linkClient) run(ctx context.Context) {
	failed := 0
	for {
		started := l.clock.Now()
		a := l.attempt(ctx)
		l.ended.Store(true)
		if ctx.Err() != nil {
			return
		}
		if a.linked {
			failed = 0
		} else if failed++; failed == 1 || failed%60 == 0 {
			status := "none"
			if a.status != 0 {
				status = strconv.Itoa(a.status)
			}
			l.log.Warn(fmt.Sprintf("LINK-DIAL-FAILED step=%s attempts=%d status=%s", a.step, failed, status), "reason", errorReason(a.err))
		}
		var next <-chan time.Time
		if a.mismatch {
			next = l.clock.After(linkVersionRetry)
		} else {
			next = l.clock.Until(started.Add(linkRetry))
		}
		select {
		case <-ctx.Done():
			return
		case <-next:
		}
	}
}

// dialed tells whether the first dial has ended: the link came up, or the
// dial failed (linkRunner).
func (l *linkClient) dialed() bool { return l.ended.Load() }

// attempt mints a token, dials, and serves the link it opens until the
// link ends.
func (l *linkClient) attempt(ctx context.Context) linkAttempt {
	tctx, cancel := context.WithTimeout(ctx, linkDialTimeout)
	token, err := l.pi.idToken(tctx, l.pi.audience)
	cancel()
	if err != nil {
		a := linkAttempt{step: "token", err: err}
		var se *metadataStatusError
		if errors.As(err, &se) {
			a.status = se.Status
		}
		return a
	}
	conn, resp, err := l.pi.dial(ctx, token)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		a := linkAttempt{step: "dial", err: err}
		if resp != nil {
			a.status = resp.StatusCode
		}
		return a
	}
	return l.serve(ctx, conn)
}

// serve takes the Pi's hello on conn, counts the link up, and reads the
// Pi's messages until the link ends: a read or a write fails, the Pi is
// silent for linkSilence, or ctx ends, when the bridge closes it as going
// away.
func (l *linkClient) serve(ctx context.Context, conn *websocket.Conn) linkAttempt {
	conn.SetReadLimit(linkReadLimit)
	lctx, cancel := context.WithCancel(ctx)
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		<-lctx.Done()
		if ctx.Err() != nil {
			_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseGoingAway, ""), time.Now().Add(time.Second))
		}
		closeSocket(conn)
	}()
	defer func() {
		cancel()
		<-closed
	}()

	hello, err := readHello(conn)
	if err != nil {
		return linkAttempt{step: "hello", err: err}
	}
	q := call.NewSendQueue(linkQueueFrames)
	wrote := make(chan struct{})
	go func() {
		defer close(wrote)
		// A write that failed ends the link; one the link's own end cut
		// short is not a failure. The line names the error's class, never
		// its text.
		if err := q.Serve(lctx, linkWriter{conn: conn, counts: &l.stats}); lctx.Err() == nil {
			l.log.Warn("LINK-WRITE-FAILED", "error", errorClass(err))
		}
		cancel()
	}()
	version, common := call.Choose(call.Accepted, hello.LinkVersions)
	// The bridge's hello as the loop gave it last, with the link's pause
	// state, goes first on the new link-up: the Pi waits for it, and the
	// pongs wait behind it, at most 750 ms.
	answer := l.answer.Load()
	var reply call.Hello
	if answer != nil {
		reply = *answer
		reply.Paused, reply.PauseChatTime = l.pauseState()
	}
	upAt := l.clock.Now()
	l.mu.Lock()
	l.hello, l.up, l.common, l.queue, l.bridgeHello = *hello, true, common, q, false
	l.gen++
	if answer != nil && q.Send(&call.Control{Type: call.TypeHello, Hello: &reply}) == nil {
		l.bridgeHello, l.selfGen, l.selfHello, l.selfAt = true, l.gen, reply, upAt
	}
	l.mu.Unlock()
	l.ended.Store(true)
	l.stats.up(upAt)
	if common {
		l.log.Info("LINK up version=" + strconv.Itoa(version))
	} else {
		l.log.Warn("LINK version_mismatch pi_versions=" + joinInts(hello.LinkVersions) + " bridge_versions=" + joinInts(call.Accepted))
	}
	l.deliver(lctx, call.Message{Control: &call.Control{Type: call.TypeHello, Hello: hello}})

	dropped, err := l.read(lctx, conn, q)
	l.mu.Lock()
	l.up, l.queue = false, nil
	l.mu.Unlock()
	l.stats.down(l.clock.Now())
	cancel()
	<-wrote
	closeCode := "none"
	var ce *websocket.CloseError
	if errors.As(err, &ce) {
		closeCode = strconv.Itoa(ce.Code)
	}
	l.log.Warn(fmt.Sprintf("LINK down close=%s dropped=%d", closeCode, dropped), "reason", errorReason(err))
	return linkAttempt{linked: true, mismatch: !common || isVersionClose(ce), err: err}
}

// isVersionClose: the Pi closed the link for no common link version.
func isVersionClose(ce *websocket.CloseError) bool {
	return ce != nil && ce.Code == linkVersionClose && ce.Text == linkVersionReason
}

// readHello reads the Pi's first message, which must be its hello, within
// linkSilence.
func readHello(conn *websocket.Conn) (*call.Hello, error) {
	_ = conn.SetReadDeadline(time.Now().Add(linkSilence))
	kind, b, err := conn.ReadMessage()
	if err != nil {
		return nil, err
	}
	if kind != websocket.TextMessage {
		return nil, errors.New("the Pi's first message is not a control message")
	}
	c, err := call.ParseControl(b)
	if err != nil {
		return nil, err
	}
	if c.Type != call.TypeHello {
		return nil, fmt.Errorf("the Pi's first message is a %q, not its hello", c.Type)
	}
	return c.Hello, nil
}

// read takes the Pi's messages until one fails to come within linkSilence
// or the link fails, and gives how many it dropped: a message it cannot
// read, a second hello, or a frame Frames has no room for. A ping is the
// link's own, answered here. Each other control message waits for room on
// Recv, which holds no frame; the Pi sends few.
func (l *linkClient) read(ctx context.Context, conn *websocket.Conn, q *call.SendQueue) (int, error) {
	var buf bytes.Buffer
	dropped := 0
	for {
		_ = conn.SetReadDeadline(time.Now().Add(linkSilence))
		kind, r, err := conn.NextReader()
		if err != nil {
			return dropped, err
		}
		buf.Reset()
		if _, err := buf.ReadFrom(r); err != nil {
			return dropped, err
		}
		if kind == websocket.BinaryMessage {
			f := new(call.Frame)
			if call.ParseFrame(buf.Bytes(), f) != nil {
				dropped++
				continue
			}
			l.stats.read(f, l.clock.Now())
			select {
			case l.frames <- f:
			default:
				dropped++
			}
			continue
		}
		c, err := call.ParseControl(buf.Bytes())
		switch {
		case err != nil, c.Type == call.TypeHello:
			dropped++
		case c.Type == call.TypePing:
			l.pong(q, c.Ping)
		default:
			if !l.deliver(ctx, call.Message{Control: &c}) {
				return dropped, ctx.Err()
			}
		}
	}
}

// pong answers a ping on q: its seq and pi_clock_us, the bridge's clock,
// and the pause state. The queue holds it until the bridge's hello has gone.
func (l *linkClient) pong(q *call.SendQueue, p *call.Ping) {
	paused, chatTime := l.pauseState()
	_ = q.Send(&call.Control{Type: call.TypePong, Pong: &call.Pong{
		Seq: p.Seq, PiClockUS: p.PiClockUS, BridgeClockUS: l.clock.Now().UnixMicro(),
		Paused: paused, PauseChatTime: chatTime,
	}})
}

// pauseState is the pause state the link's pongs and hellos carry.
func (l *linkClient) pauseState() (paused bool, chatTime string) {
	l.mu.Lock()
	pause := l.pause
	l.mu.Unlock()
	return pause()
}

// answerWith gives the hello to answer the next link-ups with
// (helloAnswerer).
func (l *linkClient) answerWith(h *call.Hello) { l.answer.Store(h) }

// answeredWith gives the hello the link answered link-up gen with itself,
// and when that link-up came, if it did (helloAnswerer).
func (l *linkClient) answeredWith(gen uint64) (call.Hello, time.Time, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if gen == 0 || l.selfGen != gen {
		return call.Hello{}, time.Time{}, false
	}
	return l.selfHello, l.selfAt, true
}

// deliver puts m on Recv, and reports false when the link ended first.
func (l *linkClient) deliver(ctx context.Context, m call.Message) bool {
	select {
	case l.recv <- m:
		return true
	case <-ctx.Done():
		return false
	}
}

// closeSocket closes the socket under conn, a WebSocket's or a TLS
// connection, with no TLS goodbye. tls.Conn's Close sends one first and gives
// it 5 s: a peer that takes nothing leaves it no room, and what waits for the
// close would wait for all of them, as the link's next dial or the bridge's
// loop. The goodbye tells the peer nothing: with it or without, the peer reads
// a connection that broke off, or the close message of a bridge that stops. It
// sets no SetLinger(0), by which a peer that has read everything would get a
// reset instead.
func closeSocket(conn interface{ NetConn() net.Conn }) {
	sock := conn.NetConn()
	if c, ok := sock.(*tls.Conn); ok {
		sock = c.NetConn()
	}
	_ = sock.Close()
}

// linkWriter writes one message of the link's queue within linkSilence, and
// counts each frame it wrote.
type linkWriter struct {
	conn   *websocket.Conn
	counts *linkCounts
}

func (w linkWriter) WriteMessage(kind int, b []byte) error {
	_ = w.conn.SetWriteDeadline(time.Now().Add(linkSilence))
	if err := w.conn.WriteMessage(kind, b); err != nil {
		return err
	}
	if kind == websocket.BinaryMessage {
		w.counts.wrote(b[0])
	}
	return nil
}

// Hello gives the Pi's last hello: the zero Hello before the first link-up,
// and the last one's while the link is down.
func (l *linkClient) Hello() call.Hello {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.hello
}

// Send queues a control message on the open link, and fails while the link
// is down. A link-up takes one hello of the bridge: another on the same
// link-up is dropped with no error. Once the loop has given the link its
// hello, the link answers each link-up itself, and the loop's answer finds
// it answered. Before, the bridge answers the link-up it reads at the time
// of its send, so after a link-up that came while its loop was busy, its
// answer to the old hello opens the new link-up, and its answer to the new
// hello finds that link-up answered.
//
//nolint:gocritic // hugeParam: call.PiLink passes the control by value
func (l *linkClient) Send(c call.Control) error {
	l.mu.Lock()
	q := l.queue
	if q == nil {
		l.mu.Unlock()
		return errLinkDown
	}
	if c.Type != call.TypeHello {
		l.mu.Unlock()
		return q.Send(&c)
	}
	defer l.mu.Unlock()
	if l.bridgeHello {
		return nil
	}
	if err := q.Send(&c); err != nil {
		return err
	}
	l.bridgeHello = true
	return nil
}

// SendAudio queues a frame, encoded at once, on the open link when it is
// link-up gen and shares a link version with the bridge, and fails
// otherwise: the check and the queue are one hold of the lock, so a frame
// checked against one link-up never goes out on the next.
func (l *linkClient) SendAudio(gen uint64, f call.Frame) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.queue == nil || l.gen != gen || !l.common {
		return errLinkDown
	}
	return l.queue.SendAudio(f)
}

// Recv gives the Pi's control messages: at each link-up first its hello,
// then each control message but its pings.
func (l *linkClient) Recv() <-chan call.Message { return l.recv }

// Frames gives the Pi's audio frames. The office stream's pacer takes them
// from slice 5; in slice 4 the Pi sends none (C2).
func (l *linkClient) Frames() <-chan *call.Frame { return l.frames }

// Up tells whether a link is open and its hello came.
func (l *linkClient) Up() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.up
}

// Generation counts the link-ups: one more at each, before its hello is on
// Recv.
func (l *linkClient) Generation() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.gen
}

// joinInts writes a list of link versions for a log line: 1,2.
func joinInts(vs []int) string {
	parts := make([]string, len(vs))
	for i, v := range vs {
		parts[i] = strconv.Itoa(v)
	}
	return strings.Join(parts, ",")
}

// withPort is addr with port when addr names none.
func withPort(addr, port string) string {
	if _, _, err := net.SplitHostPort(addr); err == nil {
		return addr
	}
	return net.JoinHostPort(addr, port)
}
