package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/call"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/server"
)

const (
	// linkSilence is how long the link may go with no message from the
	// bridge before the Pi ends it (spec, "Keepalive and a lost link"): the
	// bridge answers each ping, every 250 ms. A write that cannot finish in
	// that time ends the link too: the bridge has read nothing for as long.
	linkSilence = 750 * time.Millisecond
	// liveLinkSilence is the same bound in a call after the chat check,
	// when the call mix comes every 20 ms: the Pi then counts the link down,
	// and holds the gate, after 250 ms. It keeps the connection until
	// linkSilence, so the bridge's next pong can end the hold.
	liveLinkSilence = 250 * time.Millisecond
	// pingEvery is the Pi's keepalive (C2).
	pingEvery = 250 * time.Millisecond
	// linkQueueFrames is how many of the Pi's frames may wait to be written:
	// 300 ms of its 24 kHz streams, the most the bridge's jitter buffer holds
	// before it drops the oldest. Older audio would only be dropped there.
	linkQueueFrames = 15
	// linkControlQueue is the room for the bridge's control messages before
	// the link's loop takes them; the bridge sends few.
	linkControlQueue = 16
	// linkFramesQueue is the room for participants' frames before Frames'
	// reader takes them: a second of one participant. A frame that finds
	// no room is dropped and counted.
	linkFramesQueue = 50
	// The close for a bridge that shares no link version with the Pi (C2).
	linkVersionClose  = 4001
	linkVersionReason = "link_version"
	// The close for a bridge without the call preference that dials while
	// another bridge's call goes on (callState.heldOut): 1013, try again
	// later, before the Pi's hello. The bridge dials again each second, and
	// links once the call is over.
	callHeldReason = "call_held"
)

// errLinkDown is the error of CallLink's Send while no link is up.
var errLinkDown = errors.New("the call link is down")

// CallLink is the Pi's call link, for the slices that use the call: its
// state for /api/status, the participants' frames, and the Pi's control
// messages to the bridge.
type CallLink interface {
	State() call.Status
	Frames() <-chan call.Frame // each participant's frame (stream 2) the bridge sends
	Send(c call.Control) error // errLinkDown while no link is up
}

var _ CallLink = (*piLink)(nil)

// callLinkConfig is what the call link is built from.
type callLinkConfig struct {
	Build     string      // the hello's build: call.BuildRelease, or the callfault build's
	Call      config.Call // the texts and the jitter target the hello carries
	DataDir   string      // where callLinkVersionsFile is kept
	Clock     linkClock
	Gate      linkHold
	GateState func() call.State // the gate's state, for the hello
	Speaker   callSpeaker       // nil on a unit with no speaker
	Log       *slog.Logger
	// Sync syncs a kept file, or its directory, to the disk: (*os.File).Sync
	// when nil; a test sees each sync.
	Sync func(*os.File) error
}

// piLink is the Pi's side of the call link (C2), behind /call: it serves
// one bridge's connection at a time (server.ControlHooks.ServeCall). It
// sends its hello first, takes the bridge's, and with a link version both
// accept it pings every 250 ms, plays the call mix (stream 1) on the
// speaker's call input while the call is live, and gives the participants'
// frames (stream 2) to Frames. The call's state is callState's.
type piLink struct {
	appCtx context.Context
	cfg    callLinkConfig
	state  *callState
	clock  linkClock
	log    *slog.Logger
	frames chan call.Frame

	mu      sync.Mutex
	queue   *call.SendQueue // the up link's; nil while none is up
	current *linkConn       // the connection Serve serves; nil while none
}

// newPiLink is the call link of cfg. Its links end when appCtx does: the
// app's stop ends the socket, which the HTTP server's shutdown does not.
func newPiLink(appCtx context.Context, cfg *callLinkConfig) *piLink {
	c := *cfg
	if c.Clock == nil {
		c.Clock = realClock{}
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
	return &piLink{
		appCtx: appCtx, cfg: c, state: newCallState(appCtx, &c), clock: c.Clock, log: c.Log,
		frames: make(chan call.Frame, linkFramesQueue),
	}
}

// State is the call's state for GET /api/status.
func (l *piLink) State() call.Status { return l.state.status() }

// Silent reports whether the link serves no bridge, or has heard nothing
// from the one it serves for the bound that counts the link down in the
// call's state (server.ControlHooks.CallSilent): liveLinkSilence in a call
// after the chat check, where the call mix comes every 20 ms, else
// linkSilence, where the bridge sends only a pong each 250 ms and is silent
// for nearly that long before each. A dial of the same account then comes
// from a bridge whose own link is down, and takes /call; before that it is
// another instance of the pool, which must not end this one's link.
func (l *piLink) Silent() bool {
	l.mu.Lock()
	lc := l.current
	l.mu.Unlock()
	if lc == nil {
		return true
	}
	bound := linkSilence
	if l.state.live() {
		bound = liveLinkSilence
	}
	return l.clock.Now().Sub(time.Unix(0, lc.heard.Load())) >= bound
}

// Frames gives each participant's frame the bridge sends.
func (l *piLink) Frames() <-chan call.Frame { return l.frames }

// Send queues a control message on the up link, and fails while none is up.
//
//nolint:gocritic // hugeParam: CallLink passes the control by value, as call.PiLink does
func (l *piLink) Send(c call.Control) error {
	l.mu.Lock()
	q := l.queue
	l.mu.Unlock()
	if q == nil {
		return errLinkDown
	}
	return q.Send(&c)
}

// wireCallLink serves /call with the Pi's call link and gives GET
// /api/status its call: this build's name (piBuild), the hello's texts and
// jitter target from settings, the gate's hold and state from capture, and
// the call pool's link versions and the call the Pi is in, kept in dataDir.
// main calls it before the microphone starts, so that a restart in a call
// holds the gate from the start (callStateFile), and gives it the speaker
// later (playOn).
func wireCallLink(appCtx context.Context, hooks *server.ControlHooks, capture *captureGate, settings *config.Call, dataDir string, log *slog.Logger) *piLink {
	cfg := callLinkConfig{
		Build: piBuild, Call: *settings, DataDir: dataDir, Gate: capture,
		GateState: func() call.State { return gateCallState(capture) }, Log: log,
	}
	link := newPiLink(appCtx, &cfg)
	hooks.ServeCall, hooks.CallStatus, hooks.CallSilent = link.Serve, link.State, link.Silent
	return link
}

// playOn plays the call mix on output's call input. Until then, and on a
// unit with no speaker, the call mix goes nowhere.
func (l *piLink) playOn(output *audio.Output) {
	l.state.playOn(func(c audio.CallInputConfig) callInputSink { return output.CallInput(c) })
}

// hello is the Pi's first message on each connection: its build, its link
// versions, the call's texts (none when the settings withhold them, so the
// bridge makes no bot), the jitter target its call input plays at, and the
// gate's state.
func (l *piLink) hello() *call.Hello {
	st := l.cfg.GateState()
	return &call.Hello{
		Build: l.cfg.Build, LinkVersions: call.Accepted, Texts: callTexts(&l.cfg.Call),
		JitterTargetMS: int(l.state.target / time.Millisecond), State: &st,
	}
}

// callTexts are the hello's texts of c, or nil when c withholds them.
func callTexts(c *config.Call) *call.Texts {
	if !c.HasTexts() {
		return nil
	}
	n := &c.Notices
	return &call.Texts{
		BotName: c.BotName, Consent: n.Consent, PausedOpen: n.PausedOpen, PausedClosed: n.PausedClosed,
		StartsPaused: n.StartsPaused, StartsClosed: n.StartsClosed, ResumeHint: n.ResumeHint,
		OfficeOnly: n.OfficeOnly, Resumed: n.Resumed, Lost: n.Lost,
	}
}

// linkConn is one connection of the link.
type linkConn struct {
	conn   *websocket.Conn
	bridge server.CallBridge
	heard  atomic.Int64 // when the bridge's last message came, Unix nanoseconds on the link's clock
	// first is held by the reader from the moment it hears a text message
	// until it has queued or dropped it, as long as no control is queued
	// yet; the bridge's hello deadline takes it, so it sees a hello the
	// reader heard in time but had not yet queued (Sol's second review of
	// #223).
	first sync.Mutex
	// dropped counts the messages the reader did not take: an unreadable
	// one, a frame Frames had no room for, a later hello. Only the reader
	// writes it, and Serve reads it once the reader has ended.
	dropped int
}

// heardControl is a control message of the bridge, and when it came.
type heardControl struct {
	c  call.Control
	at time.Time
}

// Serve serves bridge's connection until ctx or the app's context ends, the
// bridge shares no link version, or the link is lost; then it closes conn.
// A bridge the call that goes on keeps out (callState.heldOut) gets a close
// 1013 call_held before the Pi's hello.
func (l *piLink) Serve(ctx context.Context, conn *websocket.Conn, bridge server.CallBridge) {
	if l.state.heldOut(bridge) {
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseTryAgainLater, callHeldReason), time.Now().Add(time.Second))
		_ = conn.Close()
		l.log.Info(fmt.Sprintf("CALL-LINK ended bridge=%s reason=call_held dropped=0 error=none", server.LogName(bridge.Account)))
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(l.appCtx, cancel)()

	lc := &linkConn{conn: conn, bridge: bridge}
	lc.heard.Store(l.clock.Now().UnixNano())
	l.mu.Lock()
	l.current = lc
	l.mu.Unlock()
	q := call.NewSendQueue(linkQueueFrames)
	wrote := make(chan struct{})       // the writer ended
	writeFailed := make(chan struct{}) // it ended on a failed write, before ctx
	go func() {
		defer close(wrote)
		// A write that failed ends the link; one the link's own end cut
		// short is not a failure. The line names the error's class, never
		// its text, which names the connection's addresses.
		if err := q.Serve(ctx, linkWriter{conn}); ctx.Err() == nil {
			l.log.Warn(fmt.Sprintf("CALL-LINK write_failed bridge=%s error=%s", server.LogName(bridge.Account), linkErrorClass(err)))
			close(writeFailed)
		}
		cancel()
	}()
	controls := make(chan heardControl, linkControlQueue)
	readDone := make(chan struct{})
	var readErr error
	go func() {
		defer close(readDone)
		readErr = l.read(ctx, lc, controls)
	}()

	// The bridge's hello is due linkSilence after the Pi's is queued, counted
	// from before the Pi's goes out: a bridge, or a clock, that answers at
	// once never finds the deadline not yet set (INFRA-7110).
	helloBy := l.clock.Now().Add(linkSilence)
	_ = q.Send(&call.Control{Type: call.TypeHello, Hello: l.hello()})
	code, text, why := l.run(ctx, lc, q, controls, readDone, writeFailed, helloBy)

	l.mu.Lock()
	if l.queue == q {
		l.queue = nil
	}
	if l.current == lc {
		l.current = nil
	}
	l.mu.Unlock()
	cancel()
	<-wrote
	_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, text), time.Now().Add(time.Second))
	_ = conn.Close()
	<-readDone
	if errors.Is(readErr, context.Canceled) {
		readErr = nil
	}
	l.log.Info(fmt.Sprintf("CALL-LINK ended bridge=%s reason=%s dropped=%d error=%s", server.LogName(bridge.Account), why, lc.dropped, linkErrorClass(readErr)))
	l.state.lost(why)
}

// run takes the bridge's hello, due before helloBy, then keeps the link
// until it ends, and gives the close to send and why the link ended. A hello
// is on time when the reader heard it before helloBy, whether run takes it
// before or after the deadline comes (Sol's reviews of #223): run can reach
// its select late, with the hello and the deadline both ready, and a select
// picks either; and the reader can have heard the hello and not yet queued
// it, so at the deadline run takes lc.first, which the reader holds from a
// message's arrival until it is queued or dropped. A message the reader
// hears after that is heard at or after helloBy, and is late.
func (l *piLink) run(ctx context.Context, lc *linkConn, q *call.SendQueue, controls <-chan heardControl, readDone, writeFailed <-chan struct{}, helloBy time.Time) (code int, text, why string) {
	var hello heardControl
	take := func(hc heardControl) (code int, why string, ok bool) {
		switch {
		case hc.c.Type != call.TypeHello:
			return websocket.CloseProtocolError, "no_hello_first", false
		case !hc.at.Before(helloBy):
			return websocket.CloseGoingAway, "no_hello", false
		}
		hello = hc
		return 0, "", true
	}
	for hello.c.Hello == nil {
		select {
		case hc := <-controls:
			if code, why, ok := take(hc); !ok {
				return code, "", why
			}
		case <-readDone:
			return websocket.CloseGoingAway, "", "ended"
		case <-writeFailed:
			return websocket.CloseGoingAway, "", "write_failed"
		case <-ctx.Done():
			return websocket.CloseGoingAway, "", "stopped"
		case <-l.clock.At(helloBy):
			if l.clock.Now().Before(helloBy) {
				continue
			}
			lc.first.Lock() // a message heard before now is queued by now
			var hc heardControl
			queued := false
			select {
			case hc = <-controls:
				queued = true
			default:
			}
			lc.first.Unlock()
			if !queued {
				return websocket.CloseGoingAway, "", "no_hello"
			}
			if code, why, ok := take(hc); !ok {
				return code, "", why
			}
		}
	}
	// The link's queue takes CallLink's messages from the moment the link
	// counts up, and never on a link that shares no version.
	if _, common := call.Choose(call.Accepted, hello.c.Hello.LinkVersions); common {
		l.mu.Lock()
		l.queue = q
		l.mu.Unlock()
	}
	if !l.state.helloFrom(lc.bridge, hello.c.Hello) {
		return linkVersionClose, linkVersionReason, "version_mismatch"
	}

	// Each bound is a time, not a wait: a turn of the loop that runs late
	// acts at once on a bound that has passed.
	nextPing := hello.at.Add(pingEvery)
	var seq uint64
	down := false // counted down in a call, the connection kept for a pong
	for {
		now := l.clock.Now()
		heard := time.Unix(0, lc.heard.Load())
		silence := now.Sub(heard)
		if silence >= linkSilence {
			return websocket.CloseGoingAway, "", "silent"
		}
		if !down && silence >= liveLinkSilence && l.state.live() {
			down = true
			l.state.lost("silent_in_call")
		}
		if !now.Before(nextPing) {
			seq++
			_ = q.Send(&call.Control{Type: call.TypePing, Ping: &call.Ping{Seq: seq, PiClockUS: now.UnixMicro()}})
			nextPing = nextPing.Add(pingEvery)
			if !nextPing.After(now) {
				nextPing = now.Add(pingEvery)
			}
		}
		next := earlier(nextPing, heard.Add(linkSilence))
		if !down && l.state.live() {
			next = earlier(next, heard.Add(liveLinkSilence))
		}
		select {
		case hc := <-controls:
			switch {
			case hc.c.Type != call.TypePong:
				l.state.apply(&hc.c, hc.at)
			case down:
				down = false
				l.state.linkBack(lc.bridge)
			}
		case <-readDone:
			return websocket.CloseGoingAway, "", "ended"
		case <-writeFailed:
			return websocket.CloseGoingAway, "", "write_failed"
		case <-ctx.Done():
			return websocket.CloseGoingAway, "", "stopped"
		case <-l.clock.At(next):
		}
	}
}

// earlier is the earlier of two times.
func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// read takes the bridge's messages until the connection fails or ctx ends.
// Each message, readable or not, counts as heard. The call mix goes to the
// call input here, so it never waits on the loop; a participant's frame goes
// to Frames, and each control message to the loop, but a hello after the
// first: the hello comes once on a connection, so a later one is dropped. A
// pong's round trip is counted here too, in the connection's order, so a
// frame read after it finds it counted. Until a control is queued, it holds
// lc.first from a text message's arrival until it is queued or dropped, so
// the hello deadline sees a hello heard in time (run); the queue is empty
// then, so queuing the first control never waits.
func (l *piLink) read(ctx context.Context, lc *linkConn, controls chan<- heardControl) error {
	var buf bytes.Buffer
	var f call.Frame // reused: the call input copies what it takes
	helloSeen, queuedOne := false, false
	for {
		kind, r, err := lc.conn.NextReader()
		if err != nil {
			return err
		}
		buf.Reset()
		if _, err := buf.ReadFrom(r); err != nil {
			return err
		}
		first := kind != websocket.BinaryMessage && !queuedOne
		if first {
			lc.first.Lock()
		}
		queued, err := l.heard(ctx, lc, kind, buf.Bytes(), &f, controls, &helloSeen)
		if first {
			lc.first.Unlock()
			queuedOne = queued
		}
		if err != nil {
			return err
		}
	}
}

// heard takes one message of kind, b, heard now on the link's clock, and
// reports whether it queued a control.
func (l *piLink) heard(ctx context.Context, lc *linkConn, kind int, b []byte, f *call.Frame, controls chan<- heardControl, helloSeen *bool) (bool, error) {
	at := l.clock.Now()
	lc.heard.Store(at.UnixNano())
	if kind == websocket.BinaryMessage {
		if !l.frame(b, f, at) {
			lc.dropped++
		}
		return false, nil
	}
	c, err := call.ParseControl(b)
	if err != nil || (c.Type == call.TypeHello && *helloSeen) {
		lc.dropped++
		return false, nil
	}
	*helloSeen = *helloSeen || c.Type == call.TypeHello
	if c.Pong != nil {
		// The pong echoes the ping's send time on the Pi's clock, so the
		// round trip needs no offset. One that echoes a later time is not a
		// ping's.
		if rtt := at.Sub(time.UnixMicro(c.Pong.PiClockUS)); rtt >= 0 {
			l.state.pinged(rtt)
		}
	}
	select {
	case controls <- heardControl{c: c, at: at}:
		return true, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// frame takes one of the bridge's frames, received at at, and reports false
// for one it drops: unreadable, of a stream the bridge does not send, or a
// participant's that finds Frames full. The call mix's frame goes to the
// call state with its raw difference, at less its header's sender clock.
func (l *piLink) frame(b []byte, f *call.Frame, at time.Time) bool {
	if call.ParseFrame(b, f) != nil {
		return false
	}
	switch f.Stream {
	case call.StreamCallMix:
		l.state.callMix(f.Seq, f.PCM, at.Sub(time.UnixMicro(f.ClockUS)))
		return true
	case call.StreamParticipant:
		out := *f
		out.PCM = slices.Clone(f.PCM)
		select {
		case l.frames <- out:
			return true
		default:
			return false
		}
	}
	return false
}

// linkWriter writes one message of the link's queue within linkSilence.
type linkWriter struct{ conn *websocket.Conn }

func (w linkWriter) WriteMessage(kind int, b []byte) error {
	_ = w.conn.SetWriteDeadline(time.Now().Add(linkSilence))
	return w.conn.WriteMessage(kind, b)
}

// linkErrorClass names a failed write or read of the link by its class, for
// a log line, never by its text, which names the connection's addresses:
// none (no error, as at the link's own end), close_<code> (the bridge's close
// message, or 1006 for a connection that ended with none), timeout (the
// bridge took nothing for linkSilence), closed (the connection was closed,
// as the Pi does at the link's end), network (it failed, as at a reset), or
// other.
func linkErrorClass(err error) string {
	var closeErr *websocket.CloseError
	var netErr net.Error
	switch {
	case err == nil:
		return "none"
	case errors.As(err, &closeErr):
		return "close_" + strconv.Itoa(closeErr.Code)
	case errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	case errors.Is(err, net.ErrClosed), errors.Is(err, websocket.ErrCloseSent):
		return "closed"
	case errors.As(err, &netErr):
		return "network"
	default:
		return "other"
	}
}
