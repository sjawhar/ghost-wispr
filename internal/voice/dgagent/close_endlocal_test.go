package dgagent

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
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

// Close beside another end of the same session: Close ends the session's own
// state itself (endLocal) and leaves what is left to one finish, behind a
// budget it arms at its entry. The session's end reaches pauseEnding once per
// teardown that runs endLocal, twice for a plain Close, so these tests name
// which arrival they hold. Each runs in a testing/synctest bubble, where only
// a wait on a timer moves the clock: a budget measured here is the session's
// own, whatever the host does.

// replyBase and otherBase start the sample patterns of the session's reply
// and of another conversation's playback: a pattern's samples are its base
// and the 250 above it (samplePattern), so neither is mistaken for the other
// or for the mixer's silence.
const (
	replyBase int16 = 0x4401
	otherBase int16 = 0x5501
)

// closeRig is a loaded session over a wss connection whose network takes no
// more data: the agent is speaking, a client-side call waits for its answer,
// the saved conversation holds the seed's turn, and the speaker has taken one
// frame of the reply and holds.
//
// Its stall is engaged with no ordinary write in flight or due: nothing is
// ever sent on the session's Audio channel, and the next keep-alive is 5 s
// away (agent.go's keepAlive), far past the 400 ms Close is given. A write
// the stall holds is one this end wrote for the close.
type closeRig struct {
	t        *testing.T
	s        *session
	raw      *stallConn
	ws       *websocket.Conn // the test's Deepgram
	device   *recordingDevice
	out      *audio.Output
	served   <-chan error
	reply    []int16          // the agent's audio
	words    string           // the agent's words, one fragment
	callID   string           // the client-side call that waits for its answer
	baseline []voice.SeedTurn // Saved() before any end: the seed's turns
	released sync.Once
}

// newCloseRig builds the rig inside a bubble, with serverTLS and roots from
// selfSigned outside it, and leaves the network stalled.
func newCloseRig(t *testing.T, serverTLS *tls.Config, roots *x509.CertPool) *closeRig {
	t.Helper()
	clientEnd, serverEnd := memConnPair()
	served := make(chan error, 1)
	opened := make(chan *websocket.Conn, 1)
	go func() { served <- serveTLSAgent(serverEnd, serverTLS, opened) }()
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
	device := &recordingDevice{took: make(chan struct{}, 1), release: make(chan struct{})}
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return device, OutputRate, nil
	}})
	r := &closeRig{
		t: t, raw: raw, device: device, out: out, served: served,
		reply:  samplePattern(replyBase, OutputRate/10),
		words:  "The reply the speaker has not finished.",
		callID: "fc_close",
	}
	r.s = start(context.Background(), &agent.cfg, conn, &voice.Start{
		SessionID: "close-endlocal", Out: out, Audio: make(chan audio.Frame),
		Functions: []tools.Function{{Name: "dispatch_read"}},
		Seed: voice.Seed{Turns: []voice.SeedTurn{
			{Role: "user", Text: "What did the last exchange leave?", At: time.Now()},
		}},
	}, 0)
	r.s.HoldAudio(false) // the player begins only once the loop has spoken
	select {
	case r.ws = <-opened:
	case <-time.After(testWait):
		t.Fatal("the test's Deepgram never upgraded the connection")
	}
	r.load()
	raw.stall()
	if n := raw.heldWrites(); n != 0 {
		t.Fatalf("fixture: the stall held %d writes before any close, so a later count would not be of this end's writes", n)
	}
	return r
}

// load sends the session its reply and its call, and fails the test by name
// unless the state they force is there: the reply is at the Output with more
// samples than the speaker has played, the call waits, and Saved() has
// something in it for an end to leave alone. The reply is left unsealed: no
// AgentAudioDone comes, so no end can confirm it.
func (r *closeRig) load() {
	t := r.t
	t.Helper()
	r.send(map[string]any{"type": "ConversationText", "role": "assistant", "content": r.words})
	if err := r.ws.WriteMessage(websocket.BinaryMessage, pcm16(r.reply...)); err != nil {
		t.Fatalf("the test's Deepgram sends the agent's audio: %v", err)
	}
	r.send(map[string]any{"type": "FunctionCallRequest", "functions": []dgagenttest.Call{
		{ID: r.callID, Name: "dispatch_read", Arguments: `{}`, ClientSide: true},
	}})
	select {
	case <-r.device.took:
	case <-time.After(testWait):
		t.Fatal("the speaker never took a frame of the agent's speech")
	}
	synctest.Wait()
	r.baseline = r.s.Saved()
	sp := r.speech()
	played := int64(countPatternSamples(r.device.played(), replyBase))
	switch {
	case len(r.baseline) == 0:
		t.Fatal("fixture: Saved() is empty, so an unchanged Saved() would prove nothing")
	case r.s.Pending() != 1:
		t.Fatalf("fixture: Pending() = %d, want the one client-side call", r.s.Pending())
	case sp == nil || sp.pb == nil:
		t.Fatal("fixture: the agent's reply has no Playback at the speaker")
	case sp.written.Load() != int64(len(r.reply)):
		t.Fatalf("fixture: the Output took %d of the reply's %d samples, and a write still in flight would hold its speech's writeMu",
			sp.written.Load(), len(r.reply))
	case played == 0 || played >= sp.written.Load():
		t.Fatalf("fixture: the speaker played %d of the %d samples the Output took, want some of them and not all", played, sp.written.Load())
	}
}

// send gives the session one of Deepgram's messages.
func (r *closeRig) send(message map[string]any) {
	r.t.Helper()
	if err := r.ws.WriteJSON(message); err != nil {
		r.t.Fatalf("the test's Deepgram sends %v: %v", message["type"], err)
	}
}

// speech is the session's one reply.
func (r *closeRig) speech() *speech {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	if len(r.s.speeches) == 0 {
		return nil
	}
	return r.s.speeches[0]
}

// playback is the reply's Playback at the Output.
func (r *closeRig) playback() *audio.Playback {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	return r.s.speeches[0].pb
}

// releaseDevice lets the speaker take frames again.
func (r *closeRig) releaseDevice() { r.released.Do(func() { close(r.device.release) }) }

// done lets the speaker, the socket and the test's Deepgram go, so that no
// goroutine of the bubble outlives the test.
func (r *closeRig) done() {
	r.releaseDevice()
	_ = r.raw.Close()
	_ = r.out.Close()
	select {
	case err := <-r.served:
		if err != nil {
			r.t.Errorf("the test's Deepgram: %v", err)
		}
	case <-time.After(testWait):
		r.t.Error("the test's Deepgram did not end")
	}
}

// serveTLSAgent is Deepgram's side of one wss session over conn for a test
// that sends on it as well as reads: it takes the TLS handshake and the
// WebSocket upgrade, hands the connection to the test, and then reads until
// the session goes. serveTLSWebSocket keeps its connection to itself.
func serveTLSAgent(conn net.Conn, cfg *tls.Config, opened chan<- *websocket.Conn) error {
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
	opened <- ws
	for {
		if _, _, err := ws.ReadMessage(); err != nil {
			return nil
		}
	}
}

// recordingDevice is a speaker at the voice's rate that takes the first frame
// with sound, reports it on took, and then takes no frame until release
// closes, keeping every frame it took. heldDevice keeps none, and
// sampleDevice waits a frame's length on each write, which moves a bubble's
// clock and would spend the budget these tests measure.
type recordingDevice struct {
	took    chan struct{}
	release chan struct{}
	sounded bool // the Output's writer, its one caller, took a frame with sound
	mu      sync.Mutex
	samples []int16
}

func (d *recordingDevice) Write(frame []int16) error {
	switch {
	case d.sounded:
		<-d.release
	case slices.ContainsFunc(frame, func(v int16) bool { return v != 0 }):
		d.sounded = true
		d.took <- struct{}{}
	}
	d.mu.Lock()
	d.samples = append(d.samples, frame...)
	d.mu.Unlock()
	return nil
}

func (d *recordingDevice) Drop() (int, error)            { return 0, nil }
func (d *recordingDevice) Close() error                  { return nil }
func (d *recordingDevice) Delay() (time.Duration, error) { return 0, nil }

// played is what the speaker took, without the mixer's silence.
func (d *recordingDevice) played() []int16 {
	d.mu.Lock()
	defer d.mu.Unlock()
	got := make([]int16, 0, len(d.samples))
	for _, sample := range d.samples {
		if sample != 0 {
			got = append(got, sample)
		}
	}
	return got
}

// heardOf is what the speaker took of the pattern based at base, in order:
// another conversation's audio on the same input is none of it.
func heardOf(samples []int16, base int16) []int16 {
	got := make([]int16, 0, len(samples))
	for _, sample := range samples {
		if sample >= base && sample <= base+250 {
			got = append(got, sample)
		}
	}
	return got
}

// holdAt holds one arrival at a pausePoint: the nth, counted from 1, says it
// is there and waits for release, while every other arrival, at that point or
// another, passes at once. pauseOnce cannot stand at pauseEnding: the end
// passes no speech, whose id it reads, and its sync.Once would park the
// second end behind the first, which no release of its own could free.
type holdAt struct {
	point    pausePoint
	nth      int32
	arrivals atomic.Int32
	reached  chan struct{}
	resume   chan struct{}
	passed   atomic.Bool // the arrival this holds has been let go
	once     sync.Once
}

func holdArrival(s *session, point pausePoint, nth int32) *holdAt {
	h := &holdAt{point: point, nth: nth, reached: make(chan struct{}), resume: make(chan struct{})}
	fn := pauseFunc(func(at pausePoint, _ *speech) {
		if at != h.point || h.arrivals.Add(1) != h.nth {
			return
		}
		close(h.reached)
		<-h.resume
		h.passed.Store(true)
	})
	s.pause.Store(&fn)
	return h
}

// wait returns once the arrival this holds is there.
func (h *holdAt) wait(t *testing.T, what string) {
	t.Helper()
	select {
	case <-h.reached:
	case <-time.After(testWait):
		t.Fatalf("the session never held %s", what)
	}
}

// held reports whether the arrival this holds is standing here now.
func (h *holdAt) held() bool {
	select {
	case <-h.reached:
		return !h.passed.Load()
	default:
		return false
	}
}

func (h *holdAt) release() { h.once.Do(func() { close(h.resume) }) }

// TestCloseFirstSendsOneCloseFrameAndReturnsOnItsEntryBudget fails if Close,
// with the end that runs behind it held past the budget, returns later than
// closeWait after it began, or leaves the stalled transport with any count of
// writes but the close frame's one, or ends the session's events with
// anything but Closed and no error.
//
// The budget is armed at Close's entry, and the close frame spends 20 ms of
// it against the stalled network: a Close that armed a fresh closeWait once
// its own endLocal had returned would return at 420 ms and fail here. The
// writes are counted after the held end has run, so a write of that end's
// would be in the count: it owes none, and neither does abort, which closes
// the transport under the TLS connection rather than sending close_notify.
// The count is of writes that reached the transport, not of calls: the
// WebSocket keeps the first control write's error and refuses the next
// without writing it (the fork's Conn.WriteControl), so no second close
// frame can reach the stall from this connection. The guard that keeps the
// frame to the end that made the transition is the other test's, where a
// frame on a lost connection's end is a write this stall must not see.
func TestCloseFirstSendsOneCloseFrameAndReturnsOnItsEntryBudget(t *testing.T) {
	serverTLS, roots := selfSigned(t, "deepgram.test")
	synctest.Test(t, func(t *testing.T) {
		rig := newCloseRig(t, serverTLS, roots)
		defer rig.done()
		// The first arrival is Close's own end. The second belongs to
		// whichever end runs behind it and claims the session's one finish:
		// the finish Close defers, or the reader's, once the socket Close
		// closed has ended its read. Either is a tail held past the budget.
		hold := holdArrival(rig.s, pauseEnding, 2)
		defer hold.release()

		began := time.Now()
		if err := rig.s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		took := time.Since(began)
		if !hold.held() {
			t.Fatal("no second end was held at the session's end (pauseEnding): Close waited on nothing, and its budget was not measured")
		}
		if took > closeWait {
			t.Fatalf("Close returned %v after its entry with the end behind it held, want at most %v", took, closeWait)
		}
		hold.release()
		rig.releaseDevice()
		events := drain(t, rig.s)
		if n := rig.raw.heldWrites(); n != 1 {
			t.Fatalf("the stall held %d writes, want exactly 1, the close frame of the end that made the transition", n)
		}
		if len(events) == 0 {
			t.Fatal("the session reported no events at all")
		}
		if last := events[len(events)-1]; last.Kind != voice.Closed || last.Err != nil {
			t.Fatalf("the session's events ended with %+v, want Closed carrying no error", last)
		}
	})
}

// TestCloseEndsTheSessionWhileALostTeardownIsHeld fails if Close waits on a
// lost connection's teardown, or leaves the session's own state unended while
// that teardown is held: the calls, the saved conversation, the socket and
// what the Output holds of the session's speech must all be settled when
// Close returns, though the loss still holds the one finish. It fails too if
// the cut reaches another conversation's playback on the same input, if a
// close frame goes where the loss has a cause, or if the end the loss owns
// loses its cause or its order once it is let go.
func TestCloseEndsTheSessionWhileALostTeardownIsHeld(t *testing.T) {
	serverTLS, roots := selfSigned(t, "deepgram.test")
	synctest.Test(t, func(t *testing.T) {
		rig := newCloseRig(t, serverTLS, roots)
		defer rig.done()
		hold := holdArrival(rig.s, pauseEnding, 1)
		defer hold.release()
		ctx, cancel := context.WithTimeout(context.Background(), testWait)
		defer cancel()

		other := rig.out.Begin(audio.InputVoice, "another conversation")
		if err := other.Write(ctx, pcm16(samplePattern(otherBase, OutputRate/50)...), speechFormat); err != nil {
			t.Fatalf("another conversation's playback: %v", err)
		}
		// The loss comes the way the session meets it: Deepgram ends the
		// connection, the session's read fails, and lost begins the teardown.
		if err := rig.ws.Close(); err != nil {
			t.Fatalf("the test's Deepgram closes its end: %v", err)
		}
		hold.wait(t, "the lost connection's teardown at the session's end (pauseEnding)")

		began := time.Now()
		if err := rig.s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		// Nothing here can report a Close that waited for the loss: at a
		// tree where it waits, this test never reaches these lines, because
		// the bubble deadlocks on the once the loss holds. The bound below
		// is an upper bound on a return that already happened, and Close
		// can only have taken its budget, since the finish it defers blocks
		// on that same once.
		if took := time.Since(began); took > closeWait {
			t.Fatalf("Close returned %v after its entry with the loss's teardown held, want at most %v", took, closeWait)
		}
		if n := rig.raw.heldWrites(); n != 0 {
			t.Errorf("the stall held %d writes, want none: a loss sends no close frame, and the close behind it made no transition", n)
		}
		select {
		case <-rig.raw.closed:
		default:
			t.Error("the session's socket is still open after Close returned")
		}
		if n := rig.s.Pending(); n != 0 {
			t.Errorf("Pending() = %d after Close, want 0", n)
		}
		if saved := rig.s.Saved(); !slices.Equal(saved, rig.baseline) {
			t.Errorf("Saved() = %+v after Close, want the baseline %+v: nothing of the unsettled reply belongs in it", saved, rig.baseline)
		}
		if err := rig.s.Answer(ctx, rig.callID, tools.Result{Output: `{}`}); !errors.Is(err, ErrClosed) {
			t.Errorf("Answer on the call that was pending = %v, want ErrClosed", err)
		}
		if _, gone := other.Settled(); gone {
			t.Error("another conversation's playback on the voice input ended: the session's cut took the input, not its own playbacks")
		}
		// The speaker is let go here, which the held teardown is not: the
		// take-back the cut asks for is the mixer's work, not that end's.
		before := len(heardOf(rig.device.played(), replyBase))
		rig.releaseDevice()
		pb := rig.playback()
		if err := pb.Drain(ctx); !errors.Is(err, audio.ErrCancelled) {
			t.Errorf("the reply's Playback drained with %v, want audio.ErrCancelled: Close cut none of the session's speech", err)
		}
		synctest.Wait()
		got := heardOf(rig.device.played(), replyBase)
		if len(got) > before+OutputRate/100 || !slices.Equal(got, rig.reply[:min(len(got), len(rig.reply))]) {
			t.Errorf("the speaker took %d samples of the reply, want at most %d: what it had taken and the frame in flight",
				len(got), before+OutputRate/100)
		}

		hold.release()
		events := drain(t, rig.s)
		var key string
		errAt, closedAt := -1, -1
		for i := range events {
			switch e := &events[i]; e.Kind {
			case voice.Said:
				if e.Text == rig.words {
					key = e.Fragment
				}
			case voice.Err:
				if errAt < 0 {
					errAt = i
				}
			case voice.Closed:
				if closedAt < 0 {
					closedAt = i
				}
			}
		}
		if key == "" {
			t.Fatalf("no Said event carries the reply's words: %+v", events)
		}
		if errAt < 0 || closedAt < errAt {
			t.Fatalf("the session's events are %+v, want its Err and then its Closed", events)
		}
		if !errors.Is(events[errAt].Err, ErrDisconnected) {
			t.Errorf("the session's Err carries %v, want ErrDisconnected: the loss began before the close", events[errAt].Err)
		}
		if events[closedAt].Err != events[errAt].Err {
			t.Errorf("the session's Closed carries %v, want the loss's own cause %v", events[closedAt].Err, events[errAt].Err)
		}
		fragments, delivered := 0, 0
		for i := range events {
			if events[i].Kind != voice.Delivered {
				continue
			}
			delivered++
			if i > errAt {
				t.Errorf("a Delivered came after the session's first terminal event: %+v", events[i])
			}
			for _, f := range events[i].Fragments {
				if f != key {
					continue
				}
				fragments++
				if events[i].Outcome != voice.OutcomeUnknown || !events[i].AtClose {
					t.Errorf("the reply's fragment is %v, by the close: %v, want unknown by the close: no AgentAudioDone sealed it", events[i].Outcome, events[i].AtClose)
				}
			}
		}
		if fragments != 1 {
			t.Fatalf("the reply's fragment %s is in %d of the %d Delivered events, want exactly 1", key, fragments, delivered)
		}
		// The control for the playback that survived: a Cancel of the voice
		// input ends it, so the check above is one that can fail.
		rig.out.Cancel(audio.InputVoice)
		if _, gone := other.Settled(); !gone {
			t.Error("control: a Cancel of the voice input left another conversation's playback running, so its survival proves nothing")
		}
	})
}

// TestCloseLeavesAPlainHoldsCutToTheHold fails if Close cuts a speech a plain
// hold has dropped, between that hold judging its speeches and issuing its own
// cut: the Playback must still be running when Close returns, and the hold's
// own CancelPlaybacks must end it and be reported as its end (heldCut).
//
// This is about which end owns the cut. It says nothing about what the reply
// is worth: a hold that owns its cut may still be unknown for a loss of its
// own, and nothing here claims otherwise.
func TestCloseLeavesAPlainHoldsCutToTheHold(t *testing.T) {
	serverTLS, roots := selfSigned(t, "deepgram.test")
	synctest.Test(t, func(t *testing.T) {
		rig := newCloseRig(t, serverTLS, roots)
		defer rig.done()
		hold := holdArrival(rig.s, pauseCutting, 1)
		defer hold.release()

		plain := make(chan struct{})
		go func() { rig.s.HoldAudio(true); close(plain) }()
		hold.wait(t, "the plain hold between judging its speeches and its own cut")
		pb := rig.playback()
		if err := rig.s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if _, gone := pb.Settled(); gone {
			t.Fatal("Close ended the Playback of a speech a plain hold had dropped; that hold's own cut alone may end it")
		}
		hold.release()
		select {
		case <-plain:
		case <-time.After(testWait):
			t.Fatal("the plain hold did not return")
		}
		if _, gone := pb.Settled(); !gone {
			t.Fatal("the plain hold's own CancelPlaybacks left its Playback running")
		}
		sp := rig.speech()
		rig.s.mu.Lock()
		heldCut := sp.heldCut
		rig.s.mu.Unlock()
		if !heldCut {
			t.Fatal("the Output did not report the plain hold's own cut as the end of that Playback (heldCut)")
		}
	})
}
