package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/gorilla/websocket"
	"google.golang.org/api/idtoken"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/call"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/server"
)

// The link tests' names, all neutral: the Pi's audience (public_url), the
// two call pools' accounts, the call pools' subnet the bridge comes from
// through Serve, and a call's event.
const (
	linkAudience    = "https://pi.example.com"
	linkCallAccount = "ghost-wispr-call@example-project.iam.gserviceaccount.com"
	linkTestAccount = "ghost-wispr-call-test@example-project.iam.gserviceaccount.com"
	linkBridgeAddr  = "10.126.0.70"
	linkEventID     = "event-1"
)

// linkT0 is the fake clock's start: each link test's bridge says hello then.
var linkT0 = time.Date(2026, 11, 28, 15, 0, 0, 0, time.UTC)

var linkEvent = call.Event{ID: linkEventID, Organizer: "organizer@example.com", Start: linkT0, End: linkT0.Add(time.Hour)}

// linkTable is the release's table with neutral names: the Pi on the API,
// and the two call pools' accounts on /call, the call pool's preferred.
func linkTable() config.Auth {
	return config.Auth{Rows: []config.AuthRow{
		{Kind: config.PrincipalPi, Routes: config.RoutesAPI},
		{Kind: config.PrincipalAccount, Email: linkCallAccount, Routes: config.RoutesCall, CallPreference: true},
		{Kind: config.PrincipalAccount, Email: linkTestAccount, Routes: config.RoutesCall},
	}}
}

// linkCallSettings are the Pi's call settings with every text, as the
// release's ghost-wispr.yaml holds them, in neutral words.
func linkCallSettings() config.Call {
	return config.Call{
		BotName:        "Test bot (recording)",
		JitterTargetMS: 80,
		Notices: config.Notices{
			Consent:      "The test bot records this meeting.",
			PausedOpen:   "The test bot is paused.",
			PausedClosed: "The test bot is paused, the room closed.",
			StartsPaused: "The room is paused.",
			StartsClosed: "The room is closed.",
			ResumeHint:   "Type resume to resume.",
			OfficeOnly:   "Only the room can open.",
			Resumed:      "The test bot records again.",
			Lost:         "The test bot lost the room.",
		},
	}
}

// linkToken is a stand-in for a Google ID token of account: an RS256 header,
// the account's email and a dummy signature. linkTokens checks it as Google's
// keys would check a real one; the authorizer's own tests check real
// signatures, and these tests need the bridge's account to reach /call.
func linkToken(account string) string {
	enc := base64.RawURLEncoding
	return enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc.EncodeToString([]byte(account)) + ".sig"
}

type linkTokens struct{}

func (linkTokens) Validate(_ context.Context, token, audience string) (*idtoken.Payload, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || audience != linkAudience {
		return nil, errors.New("not a test token for this audience")
	}
	email, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, err
	}
	return &idtoken.Payload{
		Issuer: "https://accounts.google.com", Audience: audience, Expires: time.Now().Add(time.Hour).Unix(),
		Claims: map[string]any{"email": string(email), "email_verified": true},
	}, nil
}

// fakeLinkClock is a clock that moves only when a test moves it. At
// registers a waiter, and AfterFunc a function; Advance moves the time,
// fires each waiter whose time came, and runs each such function before it
// returns, so a test that moved the clock past the call's end rule has seen
// the rule act, or not. The link reads every time bound off it, so a test
// decides when 250 ms, 750 ms or the call's 2 minutes have passed.
type fakeLinkClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []linkWaiter
}

// linkWaiter is a waiter of At (ch) or of AfterFunc (f).
type linkWaiter struct {
	at time.Time
	ch chan time.Time
	f  func()
}

func (c *fakeLinkClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeLinkClock) At(t time.Time) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	if !t.After(c.now) {
		ch <- c.now
		return ch
	}
	c.waiters = append(c.waiters, linkWaiter{at: t, ch: ch})
	return ch
}

// AfterFunc runs f when Advance moves the time to t or past it; at once, on
// its own goroutine, as time.AfterFunc does, when t has come already.
func (c *fakeLinkClock) AfterFunc(t time.Time, f func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !t.After(c.now) {
		go f()
		return
	}
	c.waiters = append(c.waiters, linkWaiter{at: t, f: f})
}

// Advance moves the time forward by d, fires each waiter whose time is at or
// before the new time, and runs each function whose time came, in their
// order, before it returns.
func (c *fakeLinkClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	sort.SliceStable(c.waiters, func(i, j int) bool { return c.waiters[i].at.Before(c.waiters[j].at) })
	kept := c.waiters[:0]
	var due []func()
	for _, w := range c.waiters {
		switch {
		case w.at.After(c.now):
			kept = append(kept, w)
		case w.f != nil:
			due = append(due, w.f)
		default:
			w.ch <- c.now
		}
	}
	c.waiters = kept
	c.mu.Unlock()
	for _, f := range due {
		f()
	}
}

// fakeCallInput is the call's input of a fake speaker: it keeps each frame
// pushed into it and whether it was closed, and reports the late frames a
// test sets as its jitter buffer's.
type fakeCallInput struct {
	cfg    audio.CallInputConfig
	mu     sync.Mutex
	pushed []call.Frame
	closed bool
	late   uint64
}

func (in *fakeCallInput) Push(seq uint32, pcm []int16) {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.pushed = append(in.pushed, call.Frame{Seq: seq, PCM: slices.Clone(pcm)})
}

func (in *fakeCallInput) Close() {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.closed = true
}

func (in *fakeCallInput) Stats() call.JitterStats {
	in.mu.Lock()
	defer in.mu.Unlock()
	return call.JitterStats{Frames: uint64(len(in.pushed)), Late: in.late}
}

func (in *fakeCallInput) setLate(n uint64) {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.late = n
}

func (in *fakeCallInput) frames() []call.Frame {
	in.mu.Lock()
	defer in.mu.Unlock()
	return slices.Clone(in.pushed)
}

func (in *fakeCallInput) isClosed() bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.closed
}

// fakeSpeaker stands in for the speaker's audio.Output: each call input it
// makes is a fakeCallInput, kept in order.
type fakeSpeaker struct {
	mu     sync.Mutex
	inputs []*fakeCallInput
}

func (s *fakeSpeaker) callInput(cfg audio.CallInputConfig) callInputSink {
	s.mu.Lock()
	defer s.mu.Unlock()
	in := &fakeCallInput{cfg: cfg}
	s.inputs = append(s.inputs, in)
	return in
}

func (s *fakeSpeaker) made() []*fakeCallInput {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.inputs)
}

// linkRig is the Pi's call link behind the real server handler, with its
// authorizer, the real capture gate, a fake speaker and a fake clock.
type linkRig struct {
	t       *testing.T
	clock   *fakeLinkClock
	gate    *captureGate
	speaker *fakeSpeaker
	link    *piLink
	server  *httptest.Server
	stopApp func()

	mu      sync.Mutex
	serving int
}

type linkRigOptions struct {
	dir   string       // the data directory; t.TempDir() when empty
	call  *config.Call // linkCallSettings() when nil
	hooks func(*server.ControlHooks)
	log   *slog.Logger // the link's log; discarded when nil
	sync  func(*os.File) error
	build string // the Pi's build: call.BuildRelease when empty
	// wired builds the link as main does (wireCallLink): the wall clock and
	// no speaker.
	wired bool
}

func newLinkRig(t *testing.T) *linkRig { return newLinkRigWith(t, linkRigOptions{}) }

func newLinkRigWith(t *testing.T, opts linkRigOptions) *linkRig {
	t.Helper()
	if opts.dir == "" {
		opts.dir = t.TempDir()
	}
	settings := linkCallSettings()
	if opts.call != nil {
		settings = *opts.call
	}
	logger := discardLogger
	if opts.log != nil {
		logger = opts.log
	}
	r := &linkRig{t: t, clock: &fakeLinkClock{now: linkT0}, gate: newCaptureGate(nil, nil, nil), speaker: &fakeSpeaker{}}
	appCtx, stopApp := context.WithCancel(context.Background())
	r.stopApp = stopApp
	hooks := &server.ControlHooks{
		Authorizer: server.NewAuthorizer(linkTable(), linkAudience, linkTokens{}, discardLogger, time.Now),
	}
	if opts.wired {
		r.link = wireCallLink(appCtx, hooks, r.gate, &settings, opts.dir, logger)
	} else {
		build := opts.build
		if build == "" {
			build = call.BuildRelease
		}
		r.link = newPiLink(appCtx, &callLinkConfig{
			Build: build, Call: settings, DataDir: opts.dir, Clock: r.clock,
			Gate: r.gate, GateState: func() call.State { return gateCallState(r.gate) },
			Speaker: r.speaker.callInput, Log: logger, Sync: opts.sync,
		})
		hooks.ServeCall, hooks.CallStatus, hooks.CallSilent = r.link.Serve, r.link.State, r.link.Silent
	}
	if serve := hooks.ServeCall; serve != nil {
		hooks.ServeCall = func(ctx context.Context, conn *websocket.Conn, bridge server.CallBridge) {
			r.mu.Lock()
			r.serving++
			r.mu.Unlock()
			defer func() {
				r.mu.Lock()
				r.serving--
				r.mu.Unlock()
			}()
			serve(ctx, conn, bridge)
		}
	}
	if opts.hooks != nil {
		opts.hooks(hooks)
	}
	h, err := server.Handler(fstest.MapFS{"index.html": {Data: []byte("ok")}}, server.NewHub(), nil, hooks, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.server = httptest.NewServer(h)
	t.Cleanup(func() {
		r.server.Close()
		stopApp()
		r.waitFor("every link to end at the stop", func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.serving == 0
		})
		// The last asks of the gate and the data directory are carried out
		// before the directory is removed.
		r.link.state.waitKept()
	})
	return r
}

// waitFor fails the test unless cond holds within testWait.
func (r *linkRig) waitFor(what string, cond func() bool) {
	r.t.Helper()
	deadline := time.Now().Add(testWait)
	for !cond() {
		if time.Now().After(deadline) {
			r.t.Fatalf("waited %v for %s; the call is %+v", testWait, what, r.link.State())
		}
		time.Sleep(time.Millisecond)
	}
}

func (r *linkRig) waitState(state string) {
	r.t.Helper()
	r.waitFor("call state "+state, func() bool { return r.link.State().State == state })
}

func (r *linkRig) waitLink(link string) {
	r.t.Helper()
	r.waitFor("link "+link, func() bool { return r.link.State().Link == link })
}

// waitHeld waits until the gate is closed and held for the lost link.
func (r *linkRig) waitHeld() {
	r.t.Helper()
	r.waitFor("the gate held for the lost link", func() bool { return r.gate.isClosed() && r.gate.isLinkHeld() })
}

// waitCallInput waits until the speaker has made n call inputs, and gives
// the last of them; it fails at once if the speaker made more, or if the
// call state does not play the call mix on it once the change that made it
// is over. The state keeps a call input only once the speaker has made it,
// in the same change (settle), so a frame sent as soon as the speaker shows
// the input can come while the state keeps none, and play nowhere: a test
// that then waits for that frame waits in vain, however long it waits.
func (r *linkRig) waitCallInput(n int) *fakeCallInput {
	r.t.Helper()
	var in *fakeCallInput
	r.waitFor(fmt.Sprintf("call input %d", n), func() bool {
		r.t.Helper()
		made := r.speaker.made()
		if len(made) > n {
			r.t.Fatalf("call inputs = %d, want %d", len(made), n)
		}
		if len(made) < n {
			return false
		}
		in = made[n-1]
		return true
	})
	s := r.link.state
	s.change.Lock()
	count := len(r.speaker.made())
	s.mu.Lock()
	kept := s.input == in
	s.mu.Unlock()
	s.change.Unlock()
	if count != n {
		r.t.Fatalf("call inputs once the change that made call input %d is over = %d, want %d", n, count, n)
	}
	if !kept {
		r.t.Fatalf("once the change that made call input %d is over, the call state does not play the call mix on it; the call is %+v", n, r.link.State())
	}
	return in
}

// statusCall is GET /api/status's call object, as the Pi's own process reads
// it (update.sh): from the loopback, with no X-Forwarded-For.
func (r *linkRig) statusCall() map[string]any {
	r.t.Helper()
	resp, err := http.Get(r.server.URL + "/api/status")
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		r.t.Fatalf("GET /api/status answered %d", resp.StatusCode)
	}
	var body map[string]json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		r.t.Fatal(err)
	}
	raw, ok := body["call"]
	if !ok {
		r.t.Fatalf("GET /api/status has no call: %v", body)
	}
	var c map[string]any
	if err := json.Unmarshal(raw, &c); err != nil {
		r.t.Fatalf("GET /api/status's call is not an object: %s", raw)
	}
	return c
}

// dialRaw opens /call as account's bridge: from the call pools' subnet
// through Serve, with the account's token.
func (r *linkRig) dialRaw(account string) (*websocket.Conn, *http.Response, error) {
	header := http.Header{}
	header.Set("X-Forwarded-For", linkBridgeAddr)
	header.Set("Authorization", "Bearer "+linkToken(account))
	return websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(r.server.URL, "http")+"/call", header)
}

// apiStatusAs is the status GET /api/status answers account's token from
// source, through Serve.
func (r *linkRig) apiStatusAs(account, source string) int {
	r.t.Helper()
	req, err := http.NewRequest(http.MethodGet, r.server.URL+"/api/status", nil)
	if err != nil {
		r.t.Fatal(err)
	}
	req.Header.Set("X-Forwarded-For", source)
	req.Header.Set("Authorization", "Bearer "+linkToken(account))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// dialConn opens /call as account's bridge, and reads nothing. It dials
// again while the Pi answers 409: the bridge before it holds /call for the
// moment its link takes to end, and a real bridge dials again each second.
func (r *linkRig) dialConn(account string) *linkBridge {
	r.t.Helper()
	deadline := time.Now().Add(testWait)
	for {
		conn, resp, err := r.dialRaw(account)
		if err == nil {
			r.t.Cleanup(func() { _ = conn.Close() })
			return &linkBridge{t: r.t, conn: conn}
		}
		if resp == nil || resp.StatusCode != http.StatusConflict || time.Now().After(deadline) {
			status := 0
			if resp != nil {
				status = resp.StatusCode
			}
			r.t.Fatalf("dial /call as %s: %v (status %d)", account, err, status)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// dial opens /call as account's bridge (dialConn) and reads the Pi's hello,
// its first message.
func (r *linkRig) dial(account string) (*linkBridge, *call.Hello) {
	r.t.Helper()
	b := r.dialConn(account)
	m := b.read()
	if m.Control == nil || m.Control.Type != call.TypeHello {
		r.t.Fatalf("the Pi's first message = %+v, want its hello", m)
	}
	return b, m.Control.Hello
}

// linkUp dials /call as account's bridge and answers the Pi's hello with
// versions and the bot's state in the call of linkEvent ("" for no bot).
func (r *linkRig) linkUp(account string, versions []int, botState string) *linkBridge {
	r.t.Helper()
	b, _ := r.dial(account)
	b.hello(versions, botState)
	return b
}

// liveCall links the call pool's bridge with a bot admitted to linkEvent's
// call, and passes its chat check: the call is live.
func (r *linkRig) liveCall() *linkBridge {
	r.t.Helper()
	b := r.linkUp(linkCallAccount, []int{1}, "admitted")
	b.send(chatCheck("passed", linkEventID))
	r.waitState(call.CallLive)
	// The call state makes the call input just after it reads live, and
	// keeps it just after that.
	r.waitCallInput(1)
	return b
}

// linkBridge is the bridge's end of one link.
type linkBridge struct {
	t    *testing.T
	conn *websocket.Conn
}

func (b *linkBridge) send(c *call.Control) {
	b.t.Helper()
	data, err := json.Marshal(c)
	if err != nil {
		b.t.Fatal(err)
	}
	if err := b.conn.WriteMessage(websocket.TextMessage, data); err != nil {
		b.t.Fatal(err)
	}
}

// hello sends the bridge's hello: its versions, not paused, and the bot's
// state in linkEvent's call, with no event when botState is "".
func (b *linkBridge) hello(versions []int, botState string) {
	b.t.Helper()
	h := call.Hello{Build: call.BuildRelease, LinkVersions: versions, BotState: botState}
	if botState != "" {
		ev := linkEvent
		h.Event = &ev
	}
	b.send(&call.Control{Type: call.TypeHello, Hello: &h})
}

func (b *linkBridge) frame(stream, index uint8, seq uint32, pcm []int16) {
	b.t.Helper()
	b.frameSent(stream, index, seq, linkT0.UnixMicro(), pcm)
}

// frameSent sends a frame whose header gives clockUS as its sender's clock.
func (b *linkBridge) frameSent(stream, index uint8, seq uint32, clockUS int64, pcm []int16) {
	b.t.Helper()
	data := call.AppendFrame(nil, call.Frame{Stream: stream, Index: index, Seq: seq, ClockUS: clockUS, PCM: pcm})
	if err := b.conn.WriteMessage(websocket.BinaryMessage, data); err != nil {
		b.t.Fatal(err)
	}
}

// readRaw reads the Pi's next message as it came.
func (b *linkBridge) readRaw() (int, []byte, error) {
	_ = b.conn.SetReadDeadline(time.Now().Add(testWait))
	return b.conn.ReadMessage()
}

// read reads the Pi's next message, decoded.
func (b *linkBridge) read() call.Message {
	b.t.Helper()
	kind, data, err := b.readRaw()
	if err != nil {
		b.t.Fatalf("reading the Pi's next message: %v", err)
	}
	if kind == websocket.BinaryMessage {
		f := new(call.Frame)
		if err := call.ParseFrame(data, f); err != nil {
			b.t.Fatal(err)
		}
		return call.Message{Frame: f}
	}
	c, err := call.ParseControl(data)
	if err != nil {
		b.t.Fatalf("the Pi's message %s: %v", data, err)
	}
	return call.Message{Control: &c}
}

// ping reads the Pi's next message, which must be a ping.
func (b *linkBridge) ping() *call.Ping {
	b.t.Helper()
	m := b.read()
	if m.Control == nil || m.Control.Type != call.TypePing {
		b.t.Fatalf("the Pi's next message = %+v, want a ping", m)
	}
	return m.Control.Ping
}

// pong answers p as the bridge does, not paused.
func (b *linkBridge) pong(p *call.Ping) {
	b.t.Helper()
	b.send(&call.Control{Type: call.TypePong, Pong: &call.Pong{Seq: p.Seq, PiClockUS: p.PiClockUS, BridgeClockUS: linkT0.UnixMicro()}})
}

// closed reads until the link ends, and gives the close the Pi sent, or nil
// when the connection ended without one.
func (b *linkBridge) closed() *websocket.CloseError {
	b.t.Helper()
	kind, data, err := b.readRaw()
	if err == nil {
		b.t.Fatalf("the Pi sent a %d message %q, want the link to end", kind, data)
	}
	var ce *websocket.CloseError
	if errors.As(err, &ce) {
		return ce
	}
	var ne interface{ Timeout() bool }
	if errors.As(err, &ne) && ne.Timeout() {
		b.t.Fatalf("the link did not end within %v", testWait)
	}
	return nil
}

// drop ends the link as a reset does: the connection closes with no close
// message.
func (b *linkBridge) drop() { _ = b.conn.Close() }

func callControl(botState string) *call.Control {
	return &call.Control{Type: call.TypeCall, Call: &call.Call{Event: linkEvent, BotState: botState}}
}

func chatCheck(result, event string) *call.Control {
	return &call.Control{Type: call.TypeChatCheck, ChatCheck: &call.ChatCheck{Result: result, Event: event}}
}

// nextEvent is the event of the call after linkEvent's.
var nextEvent = call.Event{ID: "event-2", Organizer: "organizer@example.com", Start: linkT0.Add(2 * time.Hour), End: linkT0.Add(3 * time.Hour)}

// nextCallControl is the bridge's call message of nextEvent's call.
func nextCallControl(botState string) *call.Control {
	return &call.Control{Type: call.TypeCall, Call: &call.Call{Event: nextEvent, BotState: botState}}
}

func rateFaultControl(samplesPerSecond int) *call.Control {
	return &call.Control{Type: call.TypeRateFault, RateFault: &call.RateFault{SamplesPerSecond: samplesPerSecond}}
}

// statusStats is GET /api/status's call.stats.
func (r *linkRig) statusStats() map[string]any {
	r.t.Helper()
	stats, ok := r.statusCall()["stats"].(map[string]any)
	if !ok {
		r.t.Fatalf("GET /api/status's call has no stats object: %v", r.statusCall())
	}
	return stats
}

// mixPCM is one 20 ms frame of the call mix whose samples start at base.
func mixPCM(base int16) []int16 {
	pcm := make([]int16, call.FrameSamples(call.StreamCallMix))
	for i := range pcm {
		pcm[i] = base + int16(i)
	}
	return pcm
}

// linkLog keeps the JSON lines of a link's log, which the link's goroutines
// write while a test reads them.
type linkLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *linkLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *linkLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// logger is a logger that writes to l.
func (l *linkLog) logger() *slog.Logger { return slog.New(slog.NewJSONHandler(l, nil)) }
