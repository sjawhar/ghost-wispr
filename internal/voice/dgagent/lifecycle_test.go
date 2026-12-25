package dgagent

// The session's life from Welcome to Close, and what it logs on the way.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dvonthenen/websocket"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent/dgagenttest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// openAsync starts agent's Open for a start with an Output, and returns the
// wait for its result: the wait fails the test once testWait passes first.
func openAsync(t *testing.T, agent *Agent, ctx context.Context) func() error {
	t.Helper()
	out := newSpeaker(t).out
	done := make(chan error, 1)
	go func() {
		conv, err := agent.Open(ctx, &voice.Start{SessionID: "sess-1", Out: out, Audio: make(chan audio.Frame)})
		if conv != nil {
			_ = conv.Close()
		}
		done <- err
	}()
	return func() error {
		t.Helper()
		select {
		case err := <-done:
			return err
		case <-time.After(testWait):
			t.Fatal("Open did not return")
			return nil
		}
	}
}

// TestSettingsWaitForWelcome fails if the session sends anything before
// Deepgram's Welcome, which the docs forbid.
func TestSettingsWaitForWelcome(t *testing.T) {
	var early, welcomed atomic.Bool
	settingsIn := make(chan struct{}, 1)
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = ws.Close() }()
		readerDone := make(chan struct{})
		go func() {
			defer close(readerDone)
			for {
				_, data, err := ws.ReadMessage()
				if err != nil {
					return
				}
				if !welcomed.Load() {
					early.Store(true)
				}
				if strings.Contains(string(data), `"Settings"`) {
					select {
					case settingsIn <- struct{}{}:
					default:
					}
				}
			}
		}()
		time.Sleep(150 * time.Millisecond)
		welcomed.Store(true)
		_ = ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"Welcome","request_id":"x"}`))
		select {
		case <-settingsIn:
		case <-time.After(testWait):
			return
		}
		_ = ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"SettingsApplied"}`))
		<-readerDone
	}))
	t.Cleanup(srv.Close)
	agent, err := New(&Config{APIKey: "k", URL: "ws" + strings.TrimPrefix(srv.URL, "http"), OpenBound: dgagenttest.NoOpenBound})
	if err != nil {
		t.Fatal(err)
	}
	if err := openAsync(t, agent, context.Background())(); err != nil {
		t.Fatalf("Open: %v", err)
	}
	if early.Load() {
		t.Fatal("the session sent a message before Deepgram's Welcome")
	}
}

// TestOpenWaitsForSettingsApplied fails if Open returns before Deepgram has
// applied the Settings, if the session sends Deepgram anything but the
// Settings before SettingsApplied, the room's audio already queued for it
// included, or if it does not send that audio, sample for sample, first
// after SettingsApplied.
func TestOpenWaitsForSettingsApplied(t *testing.T) {
	server := dgagenttest.NewServer(t)
	agent, err := New(&Config{APIKey: "k", URL: server.URL(), OpenBound: dgagenttest.NoOpenBound})
	if err != nil {
		t.Fatal(err)
	}
	room := make(chan audio.Frame, 1)
	room <- audio.Frame{PCM: []int16{1, 2, 3}, Rate: InputRate, Channels: 1}
	type result struct {
		conv voice.Conversation
		err  error
	}
	done := make(chan result, 1)
	go func() {
		conv, err := agent.Open(context.Background(), &voice.Start{SessionID: "sess-1", Out: newSpeaker(t).out, Audio: room})
		done <- result{conv, err}
	}()
	c := server.Connection(t)
	// Every frame, audio and KeepAlive included: the first is the Settings.
	frame := func(what string) dgagenttest.Frame {
		t.Helper()
		select {
		case f := <-c.Frames():
			return f
		case <-time.After(testWait):
			t.Fatalf("the session sent no %s", what)
			return dgagenttest.Frame{}
		}
	}
	if f := frame("Settings"); f.Binary || f.Type != dgagenttest.Settings {
		t.Fatalf("the session's first frame is %q (binary %v), want the Settings", f.Type, f.Binary)
	}
	select {
	case r := <-done:
		t.Fatalf("Open returned %v before SettingsApplied", r.err)
	case f := <-c.Frames():
		t.Fatalf("the session sent %q (binary %v, %d bytes) before SettingsApplied", f.Type, f.Binary, len(f.Raw))
	case <-time.After(200 * time.Millisecond):
	}
	c.Send(map[string]any{"type": "SettingsApplied"})
	var r result
	select {
	case r = <-done:
	case <-time.After(testWait):
		t.Fatal("Open did not return after SettingsApplied")
	}
	if r.err != nil {
		t.Fatalf("Open: %v", r.err)
	}
	t.Cleanup(func() { _ = r.conv.Close() })
	if f := frame("room audio"); !f.Binary || !bytes.Equal(f.Raw, pcm16(1, 2, 3)) {
		t.Fatalf("after SettingsApplied the session sent %q (binary %v) %v, want the queued room audio %v", f.Type, f.Binary, f.Raw, pcm16(1, 2, 3))
	}
}

// TestOpenFailsOnASettingsError fails if Open succeeds when Deepgram refuses
// the Settings, or hides the code it gave.
func TestOpenFailsOnASettingsError(t *testing.T) {
	server := dgagenttest.NewServer(t)
	agent, err := New(&Config{APIKey: "k", URL: server.URL(), OpenBound: dgagenttest.NoOpenBound})
	if err != nil {
		t.Fatal(err)
	}
	done := openAsync(t, agent, context.Background())
	c := server.Connection(t)
	c.Expect(t, dgagenttest.Settings)
	c.Error("INVALID_SETTINGS", "the think provider is unknown")
	if err := done(); err == nil || !strings.Contains(err.Error(), "INVALID_SETTINGS") {
		t.Fatalf("Open = %v, want an error naming INVALID_SETTINGS", err)
	}
}

// TestOpenGivesUpWhenItsContextEnds fails if Open outlives its context while
// Deepgram never applies the Settings, or hides that the context ended.
func TestOpenGivesUpWhenItsContextEnds(t *testing.T) {
	server := dgagenttest.NewServer(t)
	agent, err := New(&Config{APIKey: "k", URL: server.URL(), OpenBound: dgagenttest.NoOpenBound})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := openAsync(t, agent, ctx)
	server.Connection(t).Expect(t, dgagenttest.Settings)
	cancel()
	if err := done(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Open = %v, want an error that is its context's", err)
	}
}

// TestOpenGivesUpAtItsHandshakeBound fails if Open does not take its
// handshake's context from OpenBound for handshakeTimeout, does not give up
// when that bound ends while Deepgram never applies the Settings, or hides
// that the bound ended it. The test ends the bound with a cause of its own
// (errBound), so a wall-clock bound in place of OpenBound, which ends Open
// as well 10 s later, does not pass.
func TestOpenGivesUpAtItsHandshakeBound(t *testing.T) {
	server := dgagenttest.NewServer(t)
	errBound := fmt.Errorf("the test's handshake bound: %w", context.DeadlineExceeded)
	ends := make(chan context.CancelCauseFunc, 1)
	bound := func(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
		if d != handshakeTimeout {
			t.Errorf("Open bounds its handshake by %v, want %v", d, handshakeTimeout)
		}
		opening, end := context.WithCancelCause(ctx)
		ends <- end
		return opening, func() { end(nil) }
	}
	agent, err := New(&Config{APIKey: "k", URL: server.URL(), OpenBound: bound})
	if err != nil {
		t.Fatal(err)
	}
	done := openAsync(t, agent, context.Background())
	server.Connection(t).Expect(t, dgagenttest.Settings)
	select {
	case end := <-ends:
		end(errBound)
	default:
		t.Fatal("Open did not take its handshake's context from OpenBound")
	}
	if err := done(); !errors.Is(err, errBound) {
		t.Fatalf("Open = %v, want an error that is its handshake bound's", err)
	}
}

// TestNewBoundsTheHandshakeOnTheWallClock fails if New, given no OpenBound,
// leaves Open's handshake unbounded or bounds it by other than
// handshakeTimeout from Open's start: the other tests of Open each set a
// bound of their own.
func TestNewBoundsTheHandshakeOnTheWallClock(t *testing.T) {
	a, err := New(&Config{APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	ctx, cancel := a.cfg.OpenBound(context.Background(), handshakeTimeout)
	after := time.Now()
	defer cancel()
	if dl, ok := ctx.Deadline(); !ok || dl.Before(before.Add(handshakeTimeout)) || dl.After(after.Add(handshakeTimeout)) {
		t.Fatalf("New's OpenBound gives a deadline %v after it was called (set %v), want %v", dl.Sub(before), ok, handshakeTimeout)
	}
}

// TestOpenDialsUnderOpenBound fails if Open dials Deepgram outside
// OpenBound's context, or under one that the bound's end does not end, which
// in production leaves the dial with no bound. A bound of Open's own beside
// OpenBound fails TestOpenWaitsAsLongAsItsBoundLasts.
func TestOpenDialsUnderOpenBound(t *testing.T) {
	type boundKey struct{}
	bound := func(ctx context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
		return context.WithCancel(context.WithValue(ctx, boundKey{}, true))
	}
	var dialCtx context.Context
	netDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialCtx = ctx
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	dial(t, Config{OpenBound: bound, netDial: netDial}, voice.Start{SessionID: "sess-1"})
	if dialCtx.Value(boundKey{}) == nil {
		t.Error("Open dialed outside OpenBound's context")
	}
	if dialCtx.Err() == nil {
		t.Error("Open dialed under a context that its bound's end does not end")
	}
}

// TestOpenWaitsAsLongAsItsBoundLasts fails if Open bounds its handshake by
// time of its own beside OpenBound: a timer, a deadline or a context
// timeout, on the dial or on the Settings exchange. In a synctest bubble,
// Deepgram answers the upgrade and then SettingsApplied each an hour late on
// the bubble's clock, far past any such bound, at no cost in run time; under
// a bound that never ends (dgagenttest.NoOpenBound), Open must still open
// the session.
func TestOpenWaitsAsLongAsItsBoundLasts(t *testing.T) {
	out := newSpeaker(t).out
	synctest.Test(t, func(t *testing.T) {
		const late = time.Hour
		agent, server := pipeAgent(t)
		served := make(chan error, 1)
		go func() { served <- serveLateHandshake(server, late) }()
		conv, err := agent.Open(context.Background(), &voice.Start{SessionID: "sess-1", Out: out})
		if err == nil {
			_ = conv.Close()
		}
		// The server's end comes first either way, so no goroutine of the
		// bubble outlives the test.
		serveErr := <-served
		if err != nil {
			t.Fatalf("Open with Deepgram %v late at the upgrade and at SettingsApplied, under a bound that never ends: %v", late, err)
		}
		if serveErr != nil {
			t.Fatalf("the test's Deepgram: %v", serveErr)
		}
	})
}

// TestCloseResetsTheSocketBeforeAnyWait fails if Close lets time pass before
// the session's socket closes: a timer, a deadline or a context timeout ahead
// of the reset (K1 gives Close 500 ms, and the consent events close the
// voice at once). In a synctest bubble only a wait on a timer moves the
// clock, so the socket must close at the instant Close began, however late
// the host runs the session; package voice's c-tap row over Deepgram
// (deepgramClosesOnConsent) expects the close and compares no time. It times
// the socket's reset, the connection's end, not the close frame before it.
// It closes a loaded session, with the agent speaking, two calls pending and
// the events unread and full, as the wall-clock check it replaced did
// (INFRA-7852's found-rows-2 row 374), so that it is no quieter.
func TestCloseResetsTheSocketBeforeAnyWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var speechMu sync.Mutex
		var speeches []audio.SpeechEvent
		// The Output runs in the bubble, on a device that takes the agent's
		// first frame and then waits on a channel of the bubble's, so its
		// speech is still playing when Close comes and no timer of the
		// device moves the clock.
		device := &heldDevice{took: make(chan struct{}, 1), release: make(chan struct{})}
		out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
			return device, 48000, nil
		}})
		defer out.OnSpeech(func(e audio.SpeechEvent) {
			if e.Input == audio.InputVoice {
				speechMu.Lock()
				speeches = append(speeches, e)
				speechMu.Unlock()
			}
		})()
		release := sync.OnceFunc(func() { close(device.release) })
		defer func() {
			release()
			_ = out.Close()
		}()
		agent, server := pipeAgent(t)
		type served struct {
			at  time.Time
			err error
		}
		end := make(chan served, 1)
		opened := make(chan *websocket.Conn, 1)
		go func() {
			defer func() { _ = server.Close() }()
			ws, err := handshake(server, 0)
			if err != nil {
				end <- served{err: err}
				return
			}
			opened <- ws
			for {
				if _, _, err := ws.ReadMessage(); err != nil {
					break // the close frame, or the reset
				}
			}
			_, err = io.Copy(io.Discard, server) // until the reset
			end <- served{time.Now(), err}
		}()
		conv, err := agent.Open(context.Background(), &voice.Start{SessionID: "sess-1", Out: out,
			Functions: []tools.Function{{Name: "dispatch_read"}}})
		if err != nil {
			_ = server.Close()
			<-end
			t.Fatalf("Open: %v", err)
		}
		conv.HoldAudio(false)
		ws := <-opened
		send := func(message map[string]any) {
			t.Helper()
			if err := ws.WriteJSON(message); err != nil {
				t.Fatalf("the test's Deepgram sends %v: %v", message["type"], err)
			}
		}
		send(map[string]any{"type": "ConversationText", "role": "assistant", "content": "Here is a long answer."})
		if err := ws.WriteMessage(websocket.BinaryMessage, tone(3*time.Second, 3000)); err != nil {
			t.Fatalf("the test's Deepgram sends the agent's audio: %v", err)
		}
		<-device.took // the speaker began the agent's speech, and holds there
		send(map[string]any{"type": "FunctionCallRequest", "functions": []dgagenttest.Call{{ID: "fc_1", Name: "dispatch_read", Arguments: `{}`, ClientSide: true}}})
		for i := range 200 { // more events than anything buffers, unread
			send(map[string]any{"type": "ConversationText", "role": "user", "content": fmt.Sprintf("room words %d", i)})
		}
		unread := conv.Events()
		synctest.Wait()
		if len(unread) != cap(unread) {
			t.Fatalf("the unread events hold %d of %d: the session has not filled their channel", len(unread), cap(unread))
		}
		// The session reads on: a call that comes now is still taken.
		send(map[string]any{"type": "FunctionCallRequest", "functions": []dgagenttest.Call{{ID: "fc_2", Name: "dispatch_read", Arguments: `{}`, ClientSide: true}}})
		synctest.Wait()
		if n := conv.Pending(); n != 2 {
			t.Fatalf("Pending() = %d with two calls sent, want 2", n)
		}
		at := time.Now()
		closed := make(chan error, 1)
		go func() { closed <- conv.Close() }()
		e := <-end
		if e.err != nil {
			t.Fatalf("the test's Deepgram: %v", e.err)
		}
		if d := e.at.Sub(at); d != 0 {
			t.Errorf("the socket closed %v after Close began, on the bubble's clock; want at once", d)
		}
		if err := <-closed; err != nil {
			t.Errorf("Close: %v", err)
		}
		release() // the speaker plays on, and takes the cut Close made
		synctest.Wait()
		speechMu.Lock()
		cut := slices.ContainsFunc(speeches, func(e audio.SpeechEvent) bool { return !e.Started && e.Cancelled })
		played := slices.Clone(speeches)
		speechMu.Unlock()
		if !cut {
			t.Errorf("the speaker's speech events are %v, want the agent's speech cut", played)
		}
		if n := conv.Pending(); n != 0 {
			t.Errorf("Pending() = %d after Close, want 0", n)
		}
		var last voice.TalkEvent
		for e := range conv.Events() { // the session's events end with its Closed
			last = e
		}
		if last.Kind != voice.Closed {
			t.Errorf("the session's events ended with %v, want Closed last", last.Kind)
		}
	})
}

// heldDevice is a 48 kHz device that takes the first frame with sound,
// reports it on took, and then takes no frame until release closes: a test
// in a testing/synctest bubble holds a speech playing with it, and the
// device's wait, on a channel of the bubble's, keeps the clock still where
// a device that paces itself on a timer would move it.
type heldDevice struct {
	took    chan struct{}
	release chan struct{}
	sounded bool // the Output's writer, its one caller, took a frame with sound
}

func (d *heldDevice) Write(frame []int16) error {
	if d.sounded {
		<-d.release
		return nil
	}
	if slices.ContainsFunc(frame, func(v int16) bool { return v != 0 }) {
		d.sounded = true
		d.took <- struct{}{}
	}
	return nil
}

func (d *heldDevice) Drop() (int, error)            { return 0, nil }
func (d *heldDevice) Close() error                  { return nil }
func (d *heldDevice) Delay() (time.Duration, error) { return 0, nil }

// TestALaterFinishReturnsWhenTheFirstPanics fails if a later call of a
// session's finish waits forever, or panics, once the first call has
// panicked: finish runs on a voice.Once, which lets a later caller go once
// the first call has returned, a panic included, as sync.Once.Do did.
func TestALaterFinishReturnsWhenTheFirstPanics(t *testing.T) {
	s := &session{finishOnce: voice.NewOnce(), cancel: func() { panic("first") }}
	got := func() (p any) {
		defer func() { p = recover() }()
		s.finish(nil)
		return nil
	}()
	if got != "first" {
		t.Fatalf("the first finish's panic = %v, want first (from the session's cancel)", got)
	}
	later := make(chan any, 1)
	go func() {
		defer func() { later <- recover() }()
		s.finish(errors.New("the connection was lost"))
	}()
	select {
	case p := <-later:
		if p != nil {
			t.Errorf("a later finish panicked with %v, want it to return", p)
		}
	case <-time.After(testWait):
		t.Fatal("a later finish still waits after the first panicked")
	}
}

// pipeAgent is an agent whose one dial returns the client end of an
// in-memory pipe, under a bound that never ends, and the pipe's server end.
func pipeAgent(t *testing.T) (*Agent, net.Conn) {
	t.Helper()
	client, server := net.Pipe()
	agent, err := New(&Config{APIKey: "k", URL: "ws://deepgram.test/v1/agent/converse", OpenBound: dgagenttest.NoOpenBound,
		netDial: func(context.Context, string, string) (net.Conn, error) { return client, nil }})
	if err != nil {
		t.Fatal(err)
	}
	return agent, server
}

// serveLateHandshake is Deepgram's side of one session over conn: it opens
// the session late (handshake), and reads until the session goes.
func serveLateHandshake(conn net.Conn, late time.Duration) error {
	defer func() { _ = conn.Close() }()
	ws, err := handshake(conn, late)
	if err != nil {
		return err
	}
	for {
		if _, _, err := ws.ReadMessage(); err != nil {
			return nil
		}
	}
}

// handshake is Deepgram's side of a session's opening over conn: it answers
// the upgrade late after the request, sends Welcome, reads the Settings, and
// sends SettingsApplied late after them.
func handshake(conn net.Conn, late time.Duration) (*websocket.Conn, error) {
	br := bufio.NewReader(conn)
	req, err := http.ReadRequest(br)
	if err != nil {
		return nil, fmt.Errorf("read the upgrade: %w", err)
	}
	time.Sleep(late)
	ws, err := (&websocket.Upgrader{}).Upgrade(&hijacked{conn: conn, br: br, header: http.Header{}}, req, nil)
	if err != nil {
		return nil, fmt.Errorf("upgrade: %w", err)
	}
	if err := ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"Welcome","request_id":"x"}`)); err != nil {
		return nil, fmt.Errorf("send Welcome: %w", err)
	}
	if _, _, err := ws.ReadMessage(); err != nil {
		return nil, fmt.Errorf("read the Settings: %w", err)
	}
	time.Sleep(late)
	if err := ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"SettingsApplied"}`)); err != nil {
		return nil, fmt.Errorf("send SettingsApplied: %w", err)
	}
	return ws, nil
}

// hijacked is the http.ResponseWriter of a request read off conn, which the
// upgrade takes over.
type hijacked struct {
	conn   net.Conn
	br     *bufio.Reader
	header http.Header
}

func (h *hijacked) Header() http.Header         { return h.header }
func (h *hijacked) Write(b []byte) (int, error) { return h.conn.Write(b) }
func (h *hijacked) WriteHeader(int)             {}

func (h *hijacked) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return h.conn, bufio.NewReadWriter(h.br, bufio.NewWriter(h.conn)), nil
}

// TestTheRigGivesOpenNoHandshakeDeadline fails if dial, which most tests of
// this package open through, gives Open a handshake bound with a deadline,
// as the production one has: a loaded host can carry the handshake past it.
func TestTheRigGivesOpenNoHandshakeDeadline(t *testing.T) {
	o := dial(t, Config{}, voice.Start{SessionID: "sess-1"})
	ctx, cancel := o.agent.cfg.OpenBound(context.Background(), handshakeTimeout)
	defer cancel()
	if dl, ok := ctx.Deadline(); ok {
		t.Fatalf("the rig's Open bound has a deadline %v away", time.Until(dl).Round(time.Second))
	}
}

// TestOpenNamesTheRefusal fails if Open hides the HTTP status Deepgram
// refused the connection with, so a bad key reads like any failure.
func TestOpenNamesTheRefusal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "INVALID_AUTH", http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	agent, err := New(&Config{APIKey: "k", URL: "ws" + strings.TrimPrefix(srv.URL, "http"), OpenBound: dgagenttest.NoOpenBound})
	if err != nil {
		t.Fatal(err)
	}
	if err := openAsync(t, agent, context.Background())(); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("Open = %v, want an error naming the 401", err)
	}
}

// TestNewRefusesNoKey fails if a voice without a Deepgram key can be built.
func TestNewRefusesNoKey(t *testing.T) {
	if _, err := New(&Config{}); err == nil {
		t.Fatal("New with no API key succeeded")
	}
}

// TestOpenRefusesAStartWithNoOutput fails if Open accepts a start with no
// Output to speak through, which would fail only once the agent spoke.
func TestOpenRefusesAStartWithNoOutput(t *testing.T) {
	server := dgagenttest.NewServer(t)
	agent, err := New(&Config{APIKey: "k", URL: server.URL()})
	if err != nil {
		t.Fatal(err)
	}
	if conv, err := agent.Open(context.Background(), &voice.Start{SessionID: "sess-1"}); err == nil {
		_ = conv.Close()
		t.Fatal("Open with no Output succeeded")
	}
	if conv, err := agent.Open(context.Background(), nil); err == nil {
		_ = conv.Close()
		t.Fatal("Open with no start succeeded")
	}
	server.RequireNoConnection(t, 100*time.Millisecond)
}

// TestCloseReportsNoError fails if Close is reported, or logged, as a
// connection that was lost.
func TestCloseReportsNoError(t *testing.T) {
	var logs lockedBuf
	o := openWith(t, Config{Logger: slog.New(slog.NewTextHandler(&logs, nil))}, voice.Start{SessionID: "sess-1"})
	_ = o.conv.Close()
	for _, e := range drain(t, o.conv) {
		if e.Kind == voice.Err {
			t.Errorf("Close reported Err %v", e.Err)
		}
	}
	if strings.Contains(logs.String(), "connection ended") {
		t.Errorf("Close logged a lost connection: %s", logs.String())
	}
}

// TestCloseBeginsNoPlayback fails if speech queued before Close begins
// playing on the speaker after it.
func TestCloseBeginsNoPlayback(t *testing.T) {
	o := dial(t, Config{}, voice.Start{SessionID: "sess-1"})
	speak(o.conn, "Queued.", 200*time.Millisecond, 3000)
	waitEvent(t, o.conv, voice.Said)
	_ = o.conv.Close()
	o.conv.HoldAudio(false)
	time.Sleep(300 * time.Millisecond)
	if starts := o.speaker.starts(); len(starts) != 0 {
		t.Fatalf("speech began after Close: %v", starts)
	}
}

// TestDisconnectIsReported fails if a connection Deepgram ends is not an Err
// then a Closed event, or the events stay open.
func TestDisconnectIsReported(t *testing.T) {
	o := open(t, s1Set...)
	o.conn.Drop()
	events := drain(t, o.conv)
	errAt := slices.IndexFunc(events, func(e voice.TalkEvent) bool { return e.Kind == voice.Err && errors.Is(e.Err, ErrDisconnected) })
	if errAt < 0 || events[len(events)-1].Kind != voice.Closed {
		t.Fatalf("events %+v, want ErrDisconnected then Closed", events)
	}
}

// TestADisconnectKeepsNoCloseText fails if the Err event of a connection
// Deepgram closed carries the close frame's text, which the loop logs, or
// loses its close code.
func TestADisconnectKeepsNoCloseText(t *testing.T) {
	const words = "ROOM-WORDS-IN-CLOSE"
	o := open(t, s1Set...)
	o.conn.DropWith(websocket.CloseInternalServerErr, words)
	e := waitEvent(t, o.conv, voice.Err)
	if strings.Contains(e.Err.Error(), words) {
		t.Errorf("Err event = %q, want it without the close frame's text", e.Err)
	}
	var closeErr *websocket.CloseError
	if !errors.As(e.Err, &closeErr) || closeErr.Code != websocket.CloseInternalServerErr {
		t.Errorf("Err event = %v, want it to keep the close code %d", e.Err, websocket.CloseInternalServerErr)
	}
}

// TestAHandshakeRefusalKeepsNoCloseText fails if Open's error carries the
// text of the close frame Deepgram ended the handshake with: it may quote
// the Settings, whose prompt holds the room's words.
func TestAHandshakeRefusalKeepsNoCloseText(t *testing.T) {
	const words = "ROOM-WORDS-IN-SETTINGS"
	server := dgagenttest.NewServer(t)
	agent, err := New(&Config{APIKey: "k", URL: server.URL(), OpenBound: dgagenttest.NoOpenBound})
	if err != nil {
		t.Fatal(err)
	}
	done := openAsync(t, agent, context.Background())
	c := server.Connection(t)
	c.Expect(t, dgagenttest.Settings)
	c.DropWith(websocket.ClosePolicyViolation, words)
	err = done()
	if err == nil || strings.Contains(err.Error(), words) {
		t.Fatalf("Open = %v, want an error without the close frame's text", err)
	}
	var closeErr *websocket.CloseError
	if !errors.As(err, &closeErr) || closeErr.Code != websocket.ClosePolicyViolation {
		t.Errorf("Open = %v, want it to keep the close code", err)
	}
}

// TestARefusalKeepsNoDeepgramText fails if Open's error carries text
// Deepgram sent: a refused handshake's reason phrase, an answer net/http
// could not read, or an Error message's code that is no plain token.
func TestARefusalKeepsNoDeepgramText(t *testing.T) {
	const planted = "quokkaplantedroomword"
	for name, answer := range map[string]string{
		"reason phrase":    "HTTP/1.1 400 Rejected " + planted + "\r\nContent-Length: 0\r\n\r\n",
		"malformed answer": "HTTP/1.1 " + planted + "400 Bad\r\n\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			agent, err := New(&Config{APIKey: "k", URL: "ws://" + rawAnswerServer(t, answer), OpenBound: dgagenttest.NoOpenBound})
			if err != nil {
				t.Fatal(err)
			}
			err = openAsync(t, agent, context.Background())()
			if err == nil || strings.Contains(err.Error(), planted) {
				t.Fatalf("Open = %v, want a failure that quotes nothing Deepgram sent", err)
			}
			if name == "reason phrase" && !strings.Contains(err.Error(), "HTTP 400") {
				t.Errorf("Open = %v, want it to name HTTP 400", err)
			}
		})
	}
	t.Run("error code", func(t *testing.T) {
		server := dgagenttest.NewServer(t)
		agent, err := New(&Config{APIKey: "k", URL: server.URL(), OpenBound: dgagenttest.NoOpenBound})
		if err != nil {
			t.Fatal(err)
		}
		done := openAsync(t, agent, context.Background())
		c := server.Connection(t)
		c.Expect(t, dgagenttest.Settings)
		c.Error("bad "+planted, "Rejected "+planted)
		if err := done(); err == nil || strings.Contains(err.Error(), planted) {
			t.Fatalf("Open = %v, want a failure that quotes nothing Deepgram sent", err)
		}
	})
}

// rawAnswerServer answers every connection's request with answer, then
// closes it, and returns its address.
func rawAnswerServer(t *testing.T, answer string) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				_ = conn.SetDeadline(time.Now().Add(testWait))
				reader := bufio.NewReader(conn)
				for {
					line, err := reader.ReadString('\n')
					if err != nil || line == "\r\n" {
						break
					}
				}
				_, _ = io.WriteString(conn, answer)
			}()
		}
	}()
	return listener.Addr().String()
}

// TestDeepgramErrorIsReported fails if Deepgram's Error message is not an
// Err event naming its code, or names its description, which can quote what
// the session sent.
func TestDeepgramErrorIsReported(t *testing.T) {
	o := open(t, s1Set...)
	o.conn.Error("FAILED_TO_THINK", "every think provider failed on ROOM-WORDS")
	e := waitEvent(t, o.conv, voice.Err)
	if !strings.Contains(e.Err.Error(), "FAILED_TO_THINK") || strings.Contains(e.Err.Error(), "ROOM-WORDS") {
		t.Fatalf("Err = %v, want the code and no description", e.Err)
	}
}

// TestDeepgramsMessagesPutNoTextInTheLog fails if a log record holds text a
// Deepgram message carried: a Warning's or an Error's code that is no plain
// token, or a function call's name or id. Deepgram's text can quote what the
// session sent; a record keeps a code, a name or an id only when it is one
// plain word.
func TestDeepgramsMessagesPutNoTextInTheLog(t *testing.T) {
	const planted = "quokkaplantedroomword"
	var logs lockedBuf
	o := openWith(t, Config{Logger: slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}, voice.Start{SessionID: "sess-1"})
	for _, kind := range []string{"Warning", "Error"} {
		o.conn.Send(map[string]any{"type": kind, "code": "bad " + planted, "description": "Rejected " + planted})
	}
	if e := waitEvent(t, o.conv, voice.Err); strings.Contains(e.Err.Error(), planted) {
		t.Errorf("the error event holds Deepgram's text: %v", e.Err)
	}
	o.conn.FunctionCallRequest(dgagenttest.Call{ID: "call " + planted, Name: "unknown " + planted, Arguments: "{}", ClientSide: true})
	o.conn.Expect(t, dgagenttest.FunctionCallResponse)
	o.conn.Send(map[string]any{"type": "Warning", "code": "PLAIN_CODE", "description": "Rejected " + planted})

	want := []string{"Voice Agent warning", "Voice Agent error", "Deepgram called a function the session does not declare"}
	deadline := time.Now().Add(3 * time.Second)
	for {
		found := map[string]bool{}
		plainCode := false
		for line := range strings.Lines(logs.String()) {
			var record struct {
				Msg string `json:"msg"`
			}
			if err := json.Unmarshal([]byte(line), &record); err != nil {
				t.Fatalf("a log line is not a JSON record: %s", line)
			}
			found[record.Msg] = true
			if strings.Contains(line, planted) {
				t.Fatalf("record %q holds Deepgram's text: %s", record.Msg, line)
			}
			plainCode = plainCode || strings.Contains(line, `"code":"PLAIN_CODE"`)
		}
		missing := ""
		for _, message := range want {
			if !found[message] {
				missing = message
			}
		}
		if missing == "" && plainCode {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the log holds no record %q, or no plain code (%v), so the check read nothing of it", missing, plainCode)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestLatencyReportsLogOnlyNumbers fails if a latency report is logged as
// Deepgram sent it, so a field Deepgram adds with words in it would be
// logged too, in its value or its name: only the figures Deepgram documents
// (latencyFields) are logged, each under its own name.
func TestLatencyReportsLogOnlyNumbers(t *testing.T) {
	const planted = "quokkaplantedroomword"
	var logs lockedBuf
	o := openWith(t, Config{Logger: slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}, voice.Start{SessionID: "sess-1"})
	documented := map[string]any{
		"ttt_token_latency": 0.34, "ttt_text_latency": 0.36, "ttt_tool_latency": 0.41,
		"ttt_thinking_latency": 0.29, "tts_latency": 0.18, "total_latency": 0.64,
	}
	report := map[string]any{"type": "LatencyReport", "note": "ROOM-WORDS", "the room said " + planted: 7, planted + "_latency": 7}
	for name, value := range documented {
		report[name] = value
	}
	o.conn.Send(report)
	o.conn.ConversationText("user", "after")
	waitEvent(t, o.conv, voice.Heard)
	got := logs.String()
	if strings.Contains(got, "ROOM-WORDS") || strings.Contains(got, planted) {
		t.Fatalf("the latency log = %s, want only the documented figures", got)
	}
	for name, value := range documented {
		if !strings.Contains(got, fmt.Sprintf("%q:%v", name, value)) {
			t.Errorf("the latency log = %s, want %s=%v", got, name, value)
		}
	}
}

// TestRoomAudioAtAnotherRateIsDropped fails if room audio that is not 16 kHz
// mono reaches Deepgram, which was told to expect 16 kHz.
func TestRoomAudioAtAnotherRateIsDropped(t *testing.T) {
	o := open(t, s1Set...)
	o.audio <- audio.Frame{PCM: []int16{9, 9}, Rate: 48000, Channels: 1}
	o.audio <- audio.Frame{PCM: []int16{8, 8}, Rate: 16000, Channels: 2}
	o.audio <- audio.Frame{PCM: []int16{7, 7}, Rate: 16000, Channels: 1}
	if got := nextAudio(t, o.conn); !bytes.Equal(got, pcm16(7, 7)) {
		t.Fatalf("Deepgram got %v first, want only the 16 kHz mono audio", got)
	}
}

// stallConn is a client's TCP connection that, once stalled, takes no more
// data, as on a network whose buffers are full: a write waits for its
// deadline or for the connection to close.
type stallConn struct {
	net.Conn
	mu       sync.Mutex
	stalled  bool
	deadline time.Time // for writes
	held     int       // writes the stall took, so a test can prove it engaged
	closed   chan struct{}
	once     sync.Once
}

// heldWrites is how many writes the stall has taken so far.
func (c *stallConn) heldWrites() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.held
}

func (c *stallConn) stall() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stalled = true
}

func (c *stallConn) SetDeadline(t time.Time) error {
	c.setWriteDeadline(t)
	return c.Conn.SetDeadline(t)
}

func (c *stallConn) SetWriteDeadline(t time.Time) error {
	c.setWriteDeadline(t)
	return c.Conn.SetWriteDeadline(t)
}

func (c *stallConn) setWriteDeadline(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deadline = t
}

func (c *stallConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	stalled, deadline := c.stalled, c.deadline
	if stalled {
		c.held++
	}
	c.mu.Unlock()
	if !stalled {
		return c.Conn.Write(p)
	}
	var expired <-chan time.Time
	if !deadline.IsZero() {
		timer := time.NewTimer(time.Until(deadline))
		defer timer.Stop()
		expired = timer.C
	}
	select {
	case <-expired:
		return 0, os.ErrDeadlineExceeded
	case <-c.closed:
		return 0, net.ErrClosed
	}
}

func (c *stallConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// TestAStalledWriteWaitsForItsDeadline fails if a stalled write of the fixture
// below does not hold durably on the bubble's clock for exactly as long as its
// deadline: each write must return nothing a millisecond before it, and
// os.ErrDeadlineExceeded at it. A bound measured over a stall that spins,
// returns at once, waits past the deadline it was given, or holds only the
// first write means nothing, so this keeps both close tests honest by name:
// TestCloseCutsAStalledTLSConnectionOnABubbleClock below, whose instrument
// this is — memConnPair, the stall, and these deadlines on a bubble's clock —
// and TestCloseIsQuickOnAStalledTLSConnection after it, which shares stallConn
// over a real socket.
func TestAStalledWriteWaitsForItsDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clientEnd, serverEnd := memConnPair()
		defer func() { _ = serverEnd.Close() }()
		raw := &stallConn{Conn: clientEnd, closed: make(chan struct{})}
		defer func() { _ = raw.Close() }()
		raw.stall()
		held := func(which string, b byte, budget time.Duration) {
			t.Helper()
			_ = raw.SetWriteDeadline(time.Now().Add(budget))
			done := make(chan error, 1)
			go func() { _, err := raw.Write([]byte{b}); done <- err }()
			time.Sleep(budget - time.Millisecond)
			synctest.Wait()
			select {
			case err := <-done:
				t.Fatalf("the %s stalled write returned %v before its deadline", which, err)
			default:
			}
			time.Sleep(time.Millisecond)
			synctest.Wait()
			select {
			case err := <-done:
				if !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("the %s stalled write ended with %v at its deadline, want os.ErrDeadlineExceeded", which, err)
				}
			default:
				t.Fatalf("the %s stalled write had not returned at its deadline", which)
			}
		}
		// The two deadlines this guards are the session's own: writeTimeout
		// for a message, and the 20 ms of the close frame that Close writes
		// before TLS's close_notify (session.go:393-394). A stall that held
		// only the first write would leave that alert free to go.
		held("first", 'x', writeTimeout)
		held("second", 'y', 20*time.Millisecond)
	})
}

// TestCloseCutsAStalledTLSConnectionOnABubbleClock fails if Close, on a wss
// connection whose network takes no more data, waits for TLS's close_notify
// rather than closing the transport under it (session.abort unwraps the
// tls.Conn). It adds to TestCloseIsQuickOnAStalledTLSConnection below, which
// keeps that bound in real seconds over a real socket; this one runs in a
// testing/synctest bubble over an in-memory connection (memConnPair), so its
// 500 ms are the bubble's: a Close that waits on a stalled write either fails
// by name at what the wait's deadline costs, or, with no deadline, fails as
// `panic: test timed out`, and a host that runs the test late fails it never.
// The TLS handshake and the WebSocket upgrade both finish before the writes
// stall, as on the network this stands for; the stall's own wait is a channel
// of the bubble's. stallConn wraps that connection, as it wraps a TCP
// connection in the real-socket test, so abort's *net.TCPConn case and its
// SetLinger(0) are not exercised here.
func TestCloseCutsAStalledTLSConnectionOnABubbleClock(t *testing.T) {
	serverTLS, roots := selfSigned(t, "deepgram.test")
	synctest.Test(t, func(t *testing.T) {
		clientEnd, serverEnd := memConnPair()
		served := make(chan error, 1)
		go func() { served <- serveTLSWebSocket(serverEnd, serverTLS) }()
		raw := &stallConn{Conn: clientEnd, closed: make(chan struct{})}
		dialer := websocket.Dialer{
			TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
			NetDialContext:  func(context.Context, string, string) (net.Conn, error) { return raw, nil },
		}
		conn, resp, err := dialer.DialContext(context.Background(), "wss://deepgram.test/v1/agent/converse", nil)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if err != nil {
			_ = clientEnd.Close()
			t.Fatalf("dial the TLS server: %v, and its Deepgram: %v", err, <-served)
		}
		if _, ok := conn.NetConn().(*tls.Conn); !ok {
			t.Fatalf("control: the session's connection is %T, want a tls.Conn over the stalled pipe", conn.NetConn())
		}
		agent, err := New(&Config{APIKey: testKey})
		if err != nil {
			t.Fatal(err)
		}
		device := &heldDevice{took: make(chan struct{}, 1), release: make(chan struct{})}
		out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
			return device, 48000, nil
		}})
		defer func() { _ = out.Close() }()
		sess := start(context.Background(), &agent.cfg, conn, &voice.Start{SessionID: "sess-1", Out: out, Audio: make(chan audio.Frame)}, 0)
		raw.stall()
		began := time.Now()
		_ = sess.Close()
		if took := time.Since(began); took > 500*time.Millisecond {
			t.Fatalf("Close took %v on a stalled TLS connection, want at most 500 ms", took)
		}
		// Correct code holds exactly one write here, the 20 ms close frame:
		// abort closes the transport under the TLS connection, so the
		// close_notify alert is never written at all. A second held write is
		// the fault itself, which is why the control takes 5.02 s.
		// TestAStalledWriteWaitsForItsDeadline proves the stall holds a write
		// durably, so this count means writes held, not writes waved through.
		if n := raw.heldWrites(); n != 1 {
			t.Fatalf("the stall held %d writes, want exactly 1, the close frame; a second is Close writing close_notify over a transport that takes no data", n)
		}
		if err := <-served; err != nil {
			t.Errorf("the test's Deepgram: %v", err)
		}
	})
}

// TestCloseIsQuickOnAStalledTLSConnection fails if Close, on a wss
// connection whose network takes no more data, waits for TLS's close_notify,
// up to 5 s, rather than resetting the connection.
func TestCloseIsQuickOnAStalledTLSConnection(t *testing.T) {
	upgrader := websocket.Upgrader{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = ws.Close() }()
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	var raw *stallConn
	dialer := websocket.Dialer{
		TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		NetDialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			raw = &stallConn{Conn: conn, closed: make(chan struct{})}
			return raw, nil
		},
	}
	conn, resp, err := dialer.DialContext(context.Background(), "wss"+strings.TrimPrefix(srv.URL, "https"), nil)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		t.Fatalf("dial the TLS server: %v", err)
	}
	agent, err := New(&Config{APIKey: testKey})
	if err != nil {
		t.Fatal(err)
	}
	sess := start(context.Background(), &agent.cfg, conn, &voice.Start{SessionID: "sess-1", Out: newSpeaker(t).out, Audio: make(chan audio.Frame)}, 0)
	t.Cleanup(func() { _ = sess.Close() })
	raw.stall()
	began := time.Now()
	_ = sess.Close()
	if took := time.Since(began); took > 500*time.Millisecond {
		t.Fatalf("Close took %v on a stalled TLS connection, want at most 500 ms", took)
	}
}

// serveTLSWebSocket is Deepgram's side of one wss session over conn: it
// takes the TLS handshake and the WebSocket upgrade, and then reads until
// the session goes.
func serveTLSWebSocket(conn net.Conn, cfg *tls.Config) error {
	defer func() { _ = conn.Close() }()
	server := tls.Server(conn, cfg)
	br := bufio.NewReader(server)
	req, err := http.ReadRequest(br)
	if err != nil {
		return fmt.Errorf("read the upgrade: %w", err)
	}
	ws, err := (&websocket.Upgrader{}).Upgrade(&hijacked{conn: server, br: br, header: http.Header{}}, req, nil)
	if err != nil {
		return fmt.Errorf("upgrade: %w", err)
	}
	for {
		if _, _, err := ws.ReadMessage(); err != nil {
			return nil
		}
	}
}

// selfSigned is a TLS configuration for a server of name, and the roots a
// client checks it against.
func selfSigned(t *testing.T, name string) (*tls.Config, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: name},
		DNSNames:     []string{name},
		// A bubble's clock starts at 2000-01-01, so the certificate is valid
		// from before that until long after any clock a test moves.
		NotBefore:   time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:    time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC),
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}}, MinVersion: tls.VersionTLS12}, roots
}

// memConnPair is two ends of an in-memory connection that holds what is
// written until the other end reads it, as a network's buffers do: a
// net.Pipe takes a write only while the other end reads, which deadlocks
// TLS's handshake, whose two sides write at once.
func memConnPair() (*memConn, *memConn) {
	toServer, toClient := make(chan []byte, 64), make(chan []byte, 64)
	client := &memConn{in: toClient, out: toServer, closed: make(chan struct{})}
	server := &memConn{in: toServer, out: toClient, closed: make(chan struct{})}
	client.peer, server.peer = server.closed, client.closed
	return client, server
}

// memConn is one end of memConnPair's connection. It keeps no deadline of
// its own: a read or a write waits for the other end, or for either end's
// close.
type memConn struct {
	in     <-chan []byte
	out    chan<- []byte
	peer   <-chan struct{} // the other end's closed
	closed chan struct{}
	once   sync.Once
	rest   []byte // read from in, not yet taken
}

func (c *memConn) Read(p []byte) (int, error) {
	for len(c.rest) == 0 {
		select {
		case b := <-c.in:
			c.rest = b
		case <-c.closed:
			return 0, net.ErrClosed
		case <-c.peer:
			select { // what the other end wrote before it closed
			case b := <-c.in:
				c.rest = b
			default:
				return 0, io.EOF
			}
		}
	}
	n := copy(p, c.rest)
	c.rest = c.rest[n:]
	return n, nil
}

func (c *memConn) Write(p []byte) (int, error) {
	select {
	case c.out <- bytes.Clone(p):
		return len(p), nil
	case <-c.closed:
		return 0, net.ErrClosed
	case <-c.peer:
		return 0, net.ErrClosed
	}
}

func (c *memConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

func (c *memConn) LocalAddr() net.Addr              { return memAddr{} }
func (c *memConn) RemoteAddr() net.Addr             { return memAddr{} }
func (c *memConn) SetDeadline(time.Time) error      { return nil }
func (c *memConn) SetReadDeadline(time.Time) error  { return nil }
func (c *memConn) SetWriteDeadline(time.Time) error { return nil }

// memAddr is a memConn's address.
type memAddr struct{}

func (memAddr) Network() string { return "mem" }
func (memAddr) String() string  { return "mem" }

// TestAnAnswerAfterCloseIsRefused fails if Answer sends anything once the
// session is closed.
func TestAnAnswerAfterCloseIsRefused(t *testing.T) {
	o := open(t, s1Set...)
	o.conn.FunctionCallRequest(dgagenttest.Call{ID: "fc_1", Name: "dispatch_read", Arguments: `{}`, ClientSide: true})
	waitEvent(t, o.conv, voice.Call)
	_ = o.conv.Close()
	if err := o.conv.Answer(t.Context(), "fc_1", tools.Result{Output: `{}`}); !errors.Is(err, ErrClosed) {
		t.Fatalf("Answer after Close = %v, want ErrClosed", err)
	}
}
