package main

// The #65 review's stalled-peer probe (B2) as a test. Everything is production
// code except the microphone, a fake that delivers audio like a device, and
// the light, the test blink(1): streamMicWithRetry -> captureGate.Writer ->
// Recorder.Writer -> the Deepgram send queue -> ResilientClient ->
// deepgramSocket, dialled by makeDeepgramClientFactory to a local websocket
// peer.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	interfaces "github.com/deepgram/deepgram-go-sdk/v3/pkg/client/interfaces"
	"github.com/dvonthenen/websocket"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/indicator"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// deliveringMic delivers chunk bytes every interval, like a capture device,
// until it is held, when it delivers nothing while staying open.
type deliveringMic struct {
	open      atomic.Bool
	held      atomic.Bool
	delivered atomic.Int64
	writing   atomic.Bool  // Stream is in a Write, where a wait holds the recording
	goroutine atomic.Int64 // the ID of the goroutine that called Stream last
	chunk     int
	interval  time.Duration
}

func (m *deliveringMic) IsOpen() bool  { return m.open.Load() }
func (m *deliveringMic) Start() error  { m.open.Store(true); return nil }
func (m *deliveringMic) Stop() error   { m.open.Store(false); return nil }
func (m *deliveringMic) Close() error  { m.open.Store(false); return nil }
func (m *deliveringMic) Open() error   { m.open.Store(true); return nil }
func (m *deliveringMic) Reopen() error { m.open.Store(true); return nil }
func (m *deliveringMic) Stream(w io.Writer) error {
	m.goroutine.Store(goroutineID())
	buf := make([]byte, m.chunk)
	for {
		if !m.open.Load() {
			return errors.New("stream closed")
		}
		if !m.held.Load() {
			m.writing.Store(true)
			_, err := w.Write(buf)
			m.writing.Store(false)
			if err != nil {
				return err
			}
			m.delivered.Add(1)
		}
		time.Sleep(m.interval)
	}
}

// loopWaits reports whether the goroutine that streams m waits for something
// (a socket, a lock, a channel, a timer), and whether it found that goroutine
// at all. One that has work but no CPU is runnable, and one that writes to a
// busy disk is in a system call: neither waits.
func (m *deliveringMic) loopWaits() (waits, found bool) {
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	for n == len(buf) {
		buf = make([]byte, 2*len(buf))
		n = runtime.Stack(buf, true)
	}
	_, after, found := strings.Cut("\n"+string(buf[:n]), fmt.Sprintf("\ngoroutine %d [", m.goroutine.Load()))
	if !found {
		return false, false
	}
	state, _, _ := strings.Cut(after, "]")
	state, _, _ = strings.Cut(state, ",") // "select, 2 minutes"
	switch state {
	case "running", "runnable", "syscall", "preempted":
		return false, true
	}
	return !strings.HasPrefix(state, "GC "), true
}

// goroutineID is the ID of the goroutine that calls it, as a stack names it.
func goroutineID() int64 {
	buf := make([]byte, 64)
	var id int64
	_, _ = fmt.Sscanf(string(buf[:runtime.Stack(buf, false)]), "goroutine %d ", &id)
	return id
}

// recordedBytes counts what reaches the recording. It is the voice's tap the
// rig gives the mic loop (startMicMonitoring), which writes it each buffer
// the recorder took, unless the gate closed during the write
// (captureGate.writeTapIfCurrent). With dark set, it also counts the writes
// that reach the recording while dark reports the light is not red.
type recordedBytes struct {
	bytes      atomic.Int64
	dark       func() bool
	darkWrites atomic.Int64
}

func (r *recordedBytes) Write(p []byte) (int, error) {
	if r.dark != nil && r.dark() {
		r.darkWrites.Add(1)
	}
	r.bytes.Add(int64(len(p)))
	return len(p), nil
}

type micRig struct {
	mic      *deliveringMic
	capture  *captureGate
	device   *pluggableLight
	warnings *warningsRegistry
	dials    *atomic.Int64 // the connections that the peer took
	redials  *atomic.Int64 // the connections that the client began to replace one
	peerRead *atomic.Int64
	recorded *recordedBytes
	port     int // the local Deepgram peer's port
}

// rigStopTimeout bounds each step of the rig's cleanup, so a failed test
// reports its failure rather than hanging to go test's timeout.
const rigStopTimeout = 10 * time.Second

// stopWithin runs stop, and fails the test if it has not returned within
// rigStopTimeout; it then leaves it running.
func stopWithin(t *testing.T, what string, stop func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), rigStopTimeout)
	defer cancel()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		stop()
	}()
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Errorf("%s did not stop within %v of the test's end", what, rigStopTimeout)
	}
}

// startMicRig runs the production microphone chain against a local Deepgram
// peer that reads, or that stops reading every connection as a stalled
// network path does, with writeLimit as the Deepgram socket's write limit.
func startMicRig(t *testing.T, peerReads bool, writeLimit time.Duration) *micRig {
	return startMicRigAtInterval(t, peerReads, writeLimit, 2*time.Millisecond)
}

func startMicRigAtInterval(t *testing.T, peerReads bool, writeLimit, interval time.Duration) *micRig {
	t.Helper()
	var dials, redials atomic.Int64
	var peerRead atomic.Int64
	// A stalled peer keeps each connection open and unread, with no
	// goroutine of its own, so the test's goroutine count is the client's.
	var stalledMu sync.Mutex
	var stalled []*websocket.Conn
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		dials.Add(1)
		if peerReads {
			defer func() { _ = c.Close() }()
			for {
				kind, message, err := c.ReadMessage()
				if err != nil {
					return
				}
				if kind == websocket.BinaryMessage {
					peerRead.Add(int64(len(message)))
				}
			}
		}
		if tcp, ok := c.UnderlyingConn().(*net.TCPConn); ok {
			_ = tcp.SetReadBuffer(4096)
		}
		stalledMu.Lock()
		stalled = append(stalled, c)
		stalledMu.Unlock()
	}))
	ctx, cancel := context.WithCancel(context.Background())
	var loops sync.WaitGroup
	mic := &deliveringMic{chunk: 64 << 10, interval: interval}
	t.Cleanup(func() {
		cancel()
		// A held microphone writes nothing, so only closing it ends its
		// Stream, and with it the mic loop.
		_ = mic.Stop()
		stalledMu.Lock()
		for _, c := range stalled {
			_ = c.Close()
		}
		stalledMu.Unlock()
		srv.CloseClientConnections()
		stopWithin(t, "the rig's microphone loop and peer", func() {
			srv.Close()
			loops.Wait()
		})
	})

	cOptions := &interfaces.ClientOptions{Host: "ws://" + srv.Listener.Addr().String(), EnableKeepAlive: true}
	tOptions := &interfaces.LiveTranscriptionOptions{Model: "nova-3", Language: "en-US", Encoding: "linear16", SampleRate: 16000, Channels: 1}
	factory := makeDeepgramClientFactory(ctx, fixedKey("test-key"), cOptions, constOpts(tOptions), transcriptCallback{}, writeLimit)
	initial, err := factory(ctx)
	if err != nil {
		t.Fatalf("connect the Deepgram client to the local peer: %v", err)
	}
	// log.Printf, not t.Logf: the resilient client's reconnect and the send
	// queue can log after the test ends.
	resilient := transcribe.NewResilientClient(ctx, nil, transcribe.ResilientConfig{BufferSize: 1 << 20, InitialReconnectDelay: 50 * time.Millisecond, MaxReconnectBackoff: 200 * time.Millisecond}, log.Printf, nil)
	resilient.Factory = func(ctx context.Context) (io.WriteCloser, error) {
		redials.Add(1)
		return factory(ctx)
	}
	resilient.Client = initial
	t.Cleanup(func() { stopWithin(t, "the Deepgram client", func() { _ = resilient.Close() }) })

	rig := &micRig{
		mic:      mic,
		capture:  newCaptureGate(nil, nil, nil),
		device:   &pluggableLight{present: true},
		warnings: newWarningsRegistry(),
		dials:    &dials,
		redials:  &redials,
		peerRead: &peerRead,
		port:     srv.Listener.Addr().(*net.TCPAddr).Port,
	}
	rig.recorded = &recordedBytes{dark: func() bool { return !rig.device.isRed() }}
	startTestLight(t, rig.device, 100*time.Millisecond, rig.capture, rig.mic, rig.warnings)
	recorder := audio.NewRecorder(t.TempDir())
	if err := startMicIfUnpaused(rig.capture, rig.mic.Start); err != nil {
		t.Fatalf("start the microphone: %v", err)
	}
	startMicMonitoring(ctx, &loops, rig.capture, rig.mic, recorder, resilient, rig.recorded, func(d time.Duration) { time.Sleep(d) }, log.Printf, nil)
	// Cleanups run last first: this one, registered after startTestLight's,
	// stops the mic loop before the light's cleanup closes the light, which
	// the loop's writer reads back for each buffer.
	t.Cleanup(func() {
		cancel()
		_ = mic.Stop()
		stopWithin(t, "the rig's microphone loop", loops.Wait)
	})
	waitForHardware(t, "the light red while capturing", rig.device.isRed)
	return rig
}

// keepsRecording fails t unless audio reaches the recording while t looks 200
// times, 10 ms apart, so for 2 s or longer, and then more does, with the light
// red and capture_state capturing. It also fails t if something holds the
// microphone's Write for 100 looks in a row, 1 s or longer, with no new audio,
// even if the recording goes on later. It counts looks, not time: a machine
// that holds the whole process for 2 s (audioStallAfter) holds the looks too,
// and capture_state is then no_audio until the loop runs again. A Write that
// only lacks the CPU or the disk is not held (loopWaits). Nor is the loop
// between two Writes: after such a stop of the process it closes the microphone,
// and waits 1 s or longer before it opens it again. But t must see the loop wait
// at least once, as it does between two buffers: if it cannot read the loop's
// state, no look could ever count, so it fails.
func (r *micRig) keepsRecording(t *testing.T) {
	t.Helper()
	const heldLooks = 100
	before := r.recorded.bytes.Load()
	last, held, foundLooks, waitLooks := before, 0, 0, 0
	look := func() {
		t.Helper()
		time.Sleep(10 * time.Millisecond)
		writing := r.mic.writing.Load()
		waits, found := r.mic.loopWaits()
		if found {
			foundLooks++
		}
		if waits {
			waitLooks++
		}
		now := r.recorded.bytes.Load()
		if now == last && waits && writing {
			held++
		} else {
			held = 0
		}
		last = now
		if held == heldLooks {
			t.Fatalf("something held the microphone loop for %d looks, 1 s or longer, and no audio reached the recording (%d bytes); light red=%t, capture_state=%q", held, now, r.device.isRed(), r.capture.captureState(r.mic))
		}
	}
	for range 200 {
		look()
	}
	if waitLooks == 0 {
		t.Fatalf("could not see the microphone loop's state: of 200 looks %d found its goroutine, and none saw it wait, as it does between two buffers", foundLooks)
	}
	watched := last
	if watched == before {
		t.Fatalf("no audio reached the recording for 2 s (%d bytes); light red=%t, capture_state=%q", watched, r.device.isRed(), r.capture.captureState(r.mic))
	}
	for range 1000 {
		if r.recorded.bytes.Load() > watched && r.device.isRed() && r.capture.captureState(r.mic) == captureCapturing {
			return
		}
		look()
	}
	t.Fatalf("after 10 s more, %d bytes reached the recording since; light red=%t, capture_state=%q, want audio, red and capturing", r.recorded.bytes.Load()-watched, r.device.isRed(), r.capture.captureState(r.mic))
}

// TestStalledDeepgramKeepsRecording fails if a Deepgram peer that stops
// reading stops the recording, while the control, a peer that reads, keeps it
// going; or if the client begins too late to replace the stalled socket, or
// never does replace it. It runs in a process of its own (runInOwnProcess):
// loopWaits stops every goroutine of the process, 100 times a second, which
// would hold the tests beside it.
func TestStalledDeepgramKeepsRecording(t *testing.T) {
	if runInOwnProcess(t) {
		return
	}
	// The test sleeps 10 ms at a time until the client begins to replace the
	// stalled socket. A right client began after 86 sleeps at most, with 16
	// busy processes on 2 CPUs, and one that begins 5 s late after 185 or more
	// (2026-12-29).
	const maxSleeps = 150
	for _, peerReads := range []bool{true, false} {
		name := "control: the peer reads"
		if !peerReads {
			name = "the peer stops reading"
		}
		t.Run(name, func(t *testing.T) {
			rig := startMicRig(t, peerReads, 300*time.Millisecond)
			// It counts sleeps, not time: a machine that holds the whole process
			// holds the sleep too, so a stop of any length counts as one.
			var sleeps atomic.Int64
			if !peerReads {
				go func() {
					for rig.redials.Load() == 0 && t.Context().Err() == nil {
						time.Sleep(10 * time.Millisecond)
						sleeps.Add(1)
					}
				}()
			}
			time.Sleep(time.Second) // fill the socket buffers
			rig.keepsRecording(t)
			if !peerReads {
				if n := sleeps.Load(); rig.redials.Load() == 0 || n > maxSleeps {
					t.Fatalf("the client had not begun to replace the stalled Deepgram socket after %d sleeps of 10 ms, want at most %d", n, maxSleeps)
				}
				// When the new socket is connected is the machine's work too: once
				// no process on it could open a connection for 5 s (2026-12-29).
				waitForHardwareWithin(t, 30*time.Second, "a new socket in place of the stalled one", func() bool { return rig.dials.Load() >= 2 })
			}
		})
	}
}

// TestSendQueueKeepsRecordingUnderALongWriteLimit fails if the microphone
// loop writes to Deepgram directly rather than through the send queue: with
// the write limit longer than the window watched, a stalled socket then holds
// the loop, and the recording, for the whole limit. It runs in a process of its
// own, as TestStalledDeepgramKeepsRecording does.
func TestSendQueueKeepsRecordingUnderALongWriteLimit(t *testing.T) {
	if runInOwnProcess(t) {
		return
	}
	rig := startMicRig(t, false, 30*time.Second)
	time.Sleep(time.Second) // fill the socket buffers
	rig.keepsRecording(t)
}

// TestStalledDeepgramSocketsDoNotPileUp is the #65 round 2 review's
// leaking-peer probe: a peer that accepts every connection and stops reading
// each one. It fails if a stalled socket outlives its replacement, so that
// sockets and goroutines grow with every reconnect; the control, a peer that
// reads, keeps one socket. It runs in a process of its own (runInOwnProcess):
// it counts the process's goroutines, which another test's would change.
func TestStalledDeepgramSocketsDoNotPileUp(t *testing.T) {
	if runInOwnProcess(t) {
		return
	}
	for _, peerReads := range []bool{true, false} {
		name := "control: the peer reads"
		if !peerReads {
			name = "the peer stops reading every connection"
		}
		t.Run(name, func(t *testing.T) {
			interval := 2 * time.Millisecond
			if peerReads {
				interval = 100 * time.Microsecond
			}
			rig := startMicRigAtInterval(t, peerReads, 300*time.Millisecond, interval)
			waitForHardwareWithin(t, 10*time.Second, "audio reaching the recording", func() bool {
				return rig.recorded.bytes.Load() > 0
			})
			goroutinesBefore := runtime.NumGoroutine()
			dialsBefore := rig.dials.Load()
			if peerReads {
				// Exercise the reading control with at least as much audio as
				// 4 s of 64 KiB buffers delivered every 2 ms.
				before := rig.peerRead.Load()
				// A bound, not a measure: with -race on two busy CPUs the 125 MiB took over 30 s
				// (2026-12-15).
				waitForHardwareWithin(t, 90*time.Second, "the reading peer to receive 125 MiB of audio", func() bool {
					return rig.peerRead.Load()-before >= 2000*(64<<10)
				})
			} else {
				waitForHardwareWithin(t, 30*time.Second, "four stalled-socket replacements", func() bool {
					return rig.dials.Load()-dialsBefore >= 4
				})
			}
			sockets := establishedTo(t, rig.port)
			grown := runtime.NumGoroutine() - goroutinesBefore
			reconnects := rig.dials.Load() - dialsBefore
			t.Logf("%d reconnects, %d established sockets to the peer, goroutines %+d", reconnects, sockets, grown)
			if peerReads && sockets != 1 {
				t.Fatalf("the reading peer has %d established sockets, want 1", sockets)
			}
			if !peerReads && reconnects < 4 {
				t.Fatalf("only %d reconnects; the stall did not replace the socket", reconnects)
			}
			if sockets > 2 || grown > 4 {
				t.Fatalf("after %d reconnects: %d established sockets to the peer and goroutines %+d, want at most 2 and a flat count", reconnects, sockets, grown)
			}
		})
	}
}

// establishedTo counts this host's established TCP connections to the
// loopback peer at 127.0.0.1:port, from the client side, read from
// /proc/net/tcp. Only that address counts: a connection of another process
// on the host to the same port of another address is not the rig's. Each
// socket counts once, by its local address: a read of /proc/net/tcp while
// other sockets open and close can list one socket's line two or more times.
func establishedTo(t *testing.T, port int) int {
	t.Helper()
	data, err := os.ReadFile("/proc/net/tcp")
	if err != nil {
		t.Skipf("no /proc/net/tcp to count sockets: %v", err)
	}
	want := fmt.Sprintf("0100007F:%04X", port) // 127.0.0.1, as /proc/net/tcp writes it
	sockets := map[string]bool{}
	for _, line := range strings.Split(string(data), "\n")[1:] {
		fields := strings.Fields(line)
		// fields: sl local_address rem_address st ...; 01 is ESTABLISHED.
		if len(fields) > 3 && fields[2] == want && fields[3] == "01" {
			sockets[fields[1]] = true
		}
	}
	return len(sockets)
}

// TestEstablishedToCountsOnlyTheLoopbackPeer fails if establishedTo counts a
// connection to the peer's port on another address, as another process on a
// shared host can hold: the stall test then reads more sockets to its peer
// than it has. A peer on 127.0.0.2, the same port, stands in for it.
func TestEstablishedToCountsOnlyTheLoopbackPeer(t *testing.T) {
	peer, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Close() })
	port := peer.Addr().(*net.TCPAddr).Port
	other, err := net.Listen("tcp", fmt.Sprintf("127.0.0.2:%d", port))
	if err != nil {
		t.Skipf("no second loopback address to hold the same port: %v", err)
	}
	t.Cleanup(func() { _ = other.Close() })
	for _, addr := range []string{peer.Addr().String(), other.Addr().String()} {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
	}
	waitForHardwareWithin(t, time.Second, "the connection to the peer", func() bool { return establishedTo(t, port) >= 1 })
	if n := establishedTo(t, port); n != 1 {
		t.Errorf("establishedTo(%d) = %d, want 1: only the connection to 127.0.0.1", port, n)
	}
}

// TestLightGoesOffWhenNoAudioIsRecorded fails if the light stays red, or the
// status says capturing, while no audio reaches the recording, or if both do
// not come back when audio does.
func TestLightGoesOffWhenNoAudioIsRecorded(t *testing.T) {
	runParallel(t)
	rig := startMicRig(t, true, 300*time.Millisecond)
	rig.mic.held.Store(true)
	waitForHardwareWithin(t, 5*time.Second, "the light off while no audio is recorded", func() bool {
		return !rig.device.isRed() && rig.capture.captureState(rig.mic) == captureNoAudio
	})
	rig.mic.held.Store(false)
	waitForHardwareWithin(t, 5*time.Second, "the light red again once audio is recorded", func() bool {
		return rig.device.isRed() && rig.capture.captureState(rig.mic) == captureCapturing
	})
}

// TestFailedLightConfirmAfterAStallHoldsCaptureForTheLight fails if audio
// that comes back after a stall, with a light that cannot be confirmed red,
// leaves capture_state no_audio, a microphone fault, rather than
// light_unavailable with the light's warning. The light reads back off, as
// the controller wants while nothing is recorded, so only the red
// confirmation finds it broken. Nothing may be recorded meanwhile, and
// capture comes back once the light reads back red.
func TestFailedLightConfirmAfterAStallHoldsCaptureForTheLight(t *testing.T) {
	runParallel(t)
	rig := startMicRig(t, true, 300*time.Millisecond)
	rig.mic.held.Store(true)
	waitForHardwareWithin(t, 5*time.Second, "the light off while no audio is recorded", func() bool {
		return !rig.device.isRed() && rig.capture.captureState(rig.mic) == captureNoAudio
	})
	rig.device.setReadsOff(true)
	before := rig.recorded.bytes.Load()
	rig.mic.held.Store(false)
	waitForHardwareWithin(t, 5*time.Second, "capture held for the light after the stall", func() bool {
		return rig.capture.captureState(rig.mic) == captureLightUnavailable
	})
	if !warningAbout(rig.warnings, "Recording light", "does not record") {
		t.Errorf("warnings with the light unconfirmed = %v, want one naming the light", rig.warnings.List())
	}
	if got := rig.recorded.bytes.Load(); got != before {
		t.Fatalf("%d bytes were recorded after the stall with the light unconfirmed", got-before)
	}
	rig.device.setReadsOff(false)
	waitForHardwareWithin(t, 5*time.Second, "capture again once the light reads back red", func() bool {
		return rig.device.isRed() && rig.capture.captureState(rig.mic) == captureCapturing
	})
}

// TestAudioAfterAStallIsRecordedOnlyWithTheLightRed fails if audio that
// comes back after a stall turned the light off reaches the recording before
// the light is red again: up to a light check's interval of it was recorded
// with the light off.
func TestAudioAfterAStallIsRecordedOnlyWithTheLightRed(t *testing.T) {
	runParallel(t)
	rig := startMicRig(t, true, 300*time.Millisecond)
	rig.mic.held.Store(true)
	waitForHardwareWithin(t, 5*time.Second, "the light off while no audio is recorded", func() bool {
		return !rig.device.isRed() && rig.capture.captureState(rig.mic) == captureNoAudio
	})
	rig.recorded.darkWrites.Store(0)
	before := rig.recorded.bytes.Load()
	rig.mic.held.Store(false)
	waitForHardwareWithin(t, 5*time.Second, "audio recorded again", func() bool {
		return rig.recorded.bytes.Load() > before && rig.capture.captureState(rig.mic) == captureCapturing
	})
	if dark := rig.recorded.darkWrites.Load(); dark != 0 {
		t.Fatalf("%d buffers of audio reached the recording with the light off after the stall ended", dark)
	}
}

func waitForHardwareWithin(t *testing.T, within time.Duration, description string, predicate func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if predicate() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", within, description)
}

var _ = indicator.ErrNoBlink1
var _ = config.IndicatorLightBlink1
