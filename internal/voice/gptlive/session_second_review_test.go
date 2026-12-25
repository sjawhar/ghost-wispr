package gptlive

import (
	"context"
	"errors"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

var errSecondReviewWrite = errors.New("controlled socket write failure")

// Only writes are faulted: the real WebSocket read side stays live. With
// late, a write waits until the installed deadline has passed and then ends
// with lateErr, as a socket whose deadline came first.
type secondReviewConn struct {
	net.Conn
	mu        sync.Mutex
	fail      bool
	late      bool
	lateErr   error
	gate      <-chan struct{}
	entered   chan struct{}
	deadline  time.Time
	closed    chan struct{}
	closeOnce sync.Once
}

func (c *secondReviewConn) SetWriteDeadline(at time.Time) error {
	c.mu.Lock()
	c.deadline = at
	c.mu.Unlock()
	return c.Conn.SetWriteDeadline(at)
}

func (c *secondReviewConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}
func (c *secondReviewConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	fail, gate, entered := c.fail, c.gate, c.entered
	late, lateErr, deadline := c.late, c.lateErr, c.deadline
	c.mu.Unlock()
	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if gate != nil {
		select {
		case <-gate:
		case <-c.closed:
			return 0, net.ErrClosed
		}
	}
	if late {
		select {
		case <-time.After(time.Until(deadline)):
		case <-c.closed:
			return 0, net.ErrClosed
		}
		return 0, lateErr
	}
	if fail {
		return 0, errSecondReviewWrite
	}
	return c.Conn.Write(p)
}

func openSecondReviewSocket(t *testing.T) (*session, *gptlivetest.Conn, *secondReviewConn) {
	t.Helper()
	return openSecondReviewSocketOn(t, gptlivetest.NewServer(t))
}

// openSecondReviewSocketOn opens a session on server, a NewServer's or, in a
// testing/synctest bubble, a NewMemServer's, its socket a secondReviewConn,
// with a call of dispatch_read under way.
func openSecondReviewSocketOn(t *testing.T, server *gptlivetest.Server) (*session, *gptlivetest.Conn, *secondReviewConn) {
	t.Helper()
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return &startupStream{frames: make(chan struct{}, 32)}, SampleRate, nil
	}})
	t.Cleanup(func() { _ = out.Close() })
	dial := server.Dial()
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	var socket *secondReviewConn
	v, err := New(&Config{URL: server.URL(), BackendModel: "backend", OpenBound: gptlivetest.NoOpenBound,
		Token: func(context.Context) (string, error) { return "access-token", nil },
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := dial(ctx, network, address)
			if err != nil {
				return nil, err
			}
			socket = &secondReviewConn{Conn: conn, closed: make(chan struct{})}
			return socket, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	opened := make(chan voice.Conversation, 1)
	go func() {
		c, err := v.Open(context.Background(), &voice.Start{Out: out, Functions: []tools.Function{{Name: "dispatch_read"}}})
		if err != nil {
			t.Error(err)
		}
		opened <- c
	}()
	conn := server.Connection(t)
	conn.Start(t)
	var s *session
	select {
	case c := <-opened:
		s = c.(*session)
	case <-time.After(2 * time.Second):
		t.Fatal("Open did not return")
	}
	t.Cleanup(func() { _ = s.Close() })
	conn.DelegationCreated("delegation", "response")
	conn.ResponseCreated("delegation", "response")
	conn.FunctionCall("delegation", "call", "dispatch_read", []byte(`{"ref":"dispatch://INFRA-4592"}`))
	lifecycleEvent(t, s, voice.Call)
	return s, conn, socket
}

// TestFunctionResultWriteFailureRetiresOnlyBrokenSocket fails if a write the
// socket refuses by itself does not retire the session, or its Err event
// does not say the Live connection was lost (ErrDisconnected) and how: a
// lost connection the writer notices first is one too, and a run must tell
// it from any other end (in #285's CI run, a measure run's lost connection
// read "the session ended (write tcp ...: connection reset by peer)").
func TestFunctionResultWriteFailureRetiresOnlyBrokenSocket(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(answerSocketPhase(fail), func(t *testing.T) {
			s, conn, socket := openSecondReviewSocket(t)
			socket.mu.Lock()
			socket.fail = fail
			socket.mu.Unlock()
			err := s.Answer(context.Background(), "call", tools.Result{Output: `{"ok":true}`})
			if fail {
				if !errors.Is(err, errSecondReviewWrite) {
					t.Fatalf("Answer error = %v", err)
				}
				s.mu.Lock()
				closed := s.closed
				s.mu.Unlock()
				if !closed || s.Pending() != 0 {
					t.Errorf("broken socket closed=%v Pending=%d", closed, s.Pending())
				}
				if event := lifecycleEvent(t, s, voice.Err); !errors.Is(event.Err, ErrDisconnected) || !errors.Is(event.Err, errSecondReviewWrite) {
					t.Errorf("Err event = %v; want ErrDisconnected with the write's error", event.Err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if e := conn.Expect(t, "response.item.create"); e.Item.CallID != "call" {
					t.Fatalf("output = %+v", e)
				}
			}
		})
	}
}

// TestAWriteDeadlineIsNoLostConnection fails if a write that ended at the
// socket's deadline is reported as a lost connection (ErrDisconnected). The
// socket's deadline and the write context's timer fall due together, and the
// socket can report first, its context not yet ended: Sol's review of #295
// saw "gptlive: Live connection ended: write tcp: i/o timeout" so. Here the
// write's context has the deadline the socket is given, and its timer never
// runs (heldTimerContext); the socket waits until that deadline has passed,
// then reports the transport's timeout, or another error. gorilla/websocket
// hands a timeout on as an error of its own that says it is one (Timeout)
// and does not wrap the socket's. The control, a socket that refuses the
// write at once under the same context, is a lost connection.
func TestAWriteDeadlineIsNoLostConnection(t *testing.T) {
	timeout := &net.OpError{Op: "write", Net: "tcp", Err: os.ErrDeadlineExceeded}
	isTimeout := func(err error) bool {
		var ne net.Error
		return errors.As(err, &ne) && ne.Timeout()
	}
	isRefusal := func(err error) bool { return errors.Is(err, errSecondReviewWrite) }
	for _, tc := range []struct {
		name string
		late bool
		err  error
		is   func(error) bool
		lost bool
	}{
		{"the transport's timeout at the deadline", true, timeout, isTimeout, false},
		{"another error once the deadline passed", true, errSecondReviewWrite, isRefusal, false},
		{"control: a refusal before the deadline", false, errSecondReviewWrite, isRefusal, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, socket := openSecondReviewSocket(t)
			socket.mu.Lock()
			socket.late, socket.lateErr, socket.fail = tc.late, tc.err, !tc.late
			socket.mu.Unlock()
			ctx := heldTimerContext{Context: context.Background(), deadline: time.Now().Add(100 * time.Millisecond)}
			if err := s.Answer(ctx, "call", tools.Result{Output: `{"ok":true}`}); !tc.is(err) {
				t.Fatalf("Answer error = %v, want the socket's %v", err, tc.err)
			}
			event := lifecycleEvent(t, s, voice.Err)
			if lost := errors.Is(event.Err, ErrDisconnected); lost != tc.lost || !tc.is(event.Err) {
				t.Errorf("Err event = %v; want the socket's error, a lost connection: %v", event.Err, tc.lost)
			}
		})
	}
}

// heldTimerContext has a deadline but never ends by itself: a write's
// context derived from it (sendContext) has that deadline and gives the
// socket the same, and it has not ended when the socket reports, as when
// the socket's deadline comes before the context's timer runs.
type heldTimerContext struct {
	context.Context
	deadline time.Time
}

func (c heldTimerContext) Deadline() (time.Time, bool) { return c.deadline, true }

func answerSocketPhase(fail bool) string {
	if fail {
		return "write_failure"
	}
	return "successful_write_control"
}

func TestCallerCancellationWhileWaitingForWriterSendsNothing(t *testing.T) {
	s, conn, socket := openSecondReviewSocket(t)
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	entered := make(chan struct{}, 1)
	socket.mu.Lock()
	socket.gate, socket.entered = gate, entered
	socket.mu.Unlock()
	first := make(chan error, 1)
	go func() { first <- s.Context(context.Background(), "first") }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("writer did not block")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	answer := make(chan error, 1)
	go func() { answer <- s.Answer(ctx, "call", tools.Result{Output: `{}`}) }()
	select {
	case err := <-answer:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("waiting Answer = %v", err)
		}
	case <-time.After(200 * time.Millisecond):
		t.Error("Answer ignored caller deadline while waiting for writer")
	}
	release()
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	conn.Expect(t, "session.thinking.append")
	conn.RequireQuiet(t, 30*time.Millisecond)
	s.mu.Lock()
	closed, answering := s.closed, s.calls["call"].answering
	s.mu.Unlock()
	if closed || answering {
		t.Errorf("prewrite cancellation closed=%v answering=%v", closed, answering)
	}
	// The same call is still deliverable after a prewrite cancellation.
	if err := s.Answer(context.Background(), "call", tools.Result{Output: `{}`}); err != nil {
		t.Fatal(err)
	}
	conn.Expect(t, "response.item.create")
}

func TestCallerDeadlineReachesSocketWrite(t *testing.T) {
	s, _, socket := openSecondReviewSocket(t)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := s.Answer(ctx, "call", tools.Result{Output: `{}`}); err != nil {
		t.Fatal(err)
	}
	deadline, _ := ctx.Deadline()
	socket.mu.Lock()
	got := socket.deadline
	socket.mu.Unlock()
	if got.After(deadline) {
		t.Errorf("socket write deadline exceeds caller by %v", got.Sub(deadline))
	}
}

func TestCallerCancellationInterruptsSocketWrite(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		t.Run(answerSocketPhase(deadline), func(t *testing.T) {
			s, _, socket := openSecondReviewSocket(t)
			gate := make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			t.Cleanup(release)
			entered := make(chan struct{}, 1)
			socket.mu.Lock()
			socket.gate, socket.entered = gate, entered
			socket.mu.Unlock()
			ctx, cancel := context.WithCancel(context.Background())
			want := context.Canceled
			if deadline {
				cancel()
				ctx, cancel = context.WithTimeout(context.Background(), 30*time.Millisecond)
				want = context.DeadlineExceeded
			}
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- s.Answer(ctx, "call", tools.Result{Output: `{}`}) }()
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("write did not reach transport")
			}
			if !deadline {
				cancel()
			}
			select {
			case err := <-result:
				if !errors.Is(err, want) {
					t.Errorf("write returned %v, want %v", err, want)
				}
			case <-time.After(200 * time.Millisecond):
				t.Fatal("caller cancellation did not interrupt socket write")
			}
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if !closed || s.Pending() != 0 {
				t.Errorf("interrupted transport closed=%v Pending=%d", closed, s.Pending())
			}
		})
	}
}

// TestModelAudioBacklogHasFiniteNonblockingFailure fails if the socket reader
// waits while a speech's queue fills with play blocked, below the 120 s limit
// or past it, or if past it the conversation does not retire with an audio
// error. It tells a blocked reader from a slow one by progress: the reader is
// blocked once it has handed in no delta for readerStall. The test used to
// give all the deltas one second, and on a loaded two-CPU host under the race
// detector 119 deltas took 1.42 s, though none of them waited. The control
// holds the session's lock, which outputAudio takes, and must be found
// blocked.
func TestModelAudioBacklogHasFiniteNonblockingFailure(t *testing.T) {
	frame := encodePCM(loudSecond())
	for _, seconds := range []int{119, 121} {
		t.Run((time.Duration(seconds) * time.Second).String(), func(t *testing.T) {
			out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return nil, 0, os.ErrClosed }})
			t.Cleanup(func() { _ = out.Close() })
			s, _ := openGatedReviewSession(t, out)
			// Startup deliberately leaves play blocked; this is the same queue
			// the socket reader fills while Output.WriteAll waits on a device.
			// Loud throughout, the audio is one speech (D1) whose every delta
			// is queued.
			if n, stalled, _ := feedAudio(s, frame, seconds, readerStall); stalled {
				t.Fatalf("audio reader blocked on backlog after %d of %d deltas", n, seconds)
			}
			if seconds < 120 {
				s.mu.Lock()
				active, closed := s.current, s.closed
				s.mu.Unlock()
				if active == nil || closed {
					t.Fatal("in-limit audio was rejected")
				}
				return
			}
			// The session retires on a goroutine of its own (backlogLocked).
			deadline := time.Now().Add(readerStall)
			for {
				s.mu.Lock()
				closed := s.closed
				s.mu.Unlock()
				if closed || time.Now().After(deadline) {
					break
				}
				time.Sleep(time.Millisecond)
			}
			s.mu.Lock()
			active, closed := s.current, s.closed
			s.mu.Unlock()
			if !closed || active != nil {
				t.Fatal("121 seconds of model audio retained without retiring conversation")
			}
			if event := lifecycleEvent(t, s, voice.Err); !strings.Contains(event.Err.Error(), "audio") {
				t.Fatalf("overflow error = %v", event.Err)
			}
		})
	}
	t.Run("control: a reader held on the session's lock", func(t *testing.T) {
		out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return nil, 0, os.ErrClosed }})
		t.Cleanup(func() { _ = out.Close() })
		s, _ := openGatedReviewSession(t, out)
		s.mu.Lock()
		n, stalled, finished := feedAudio(s, frame, 3, 200*time.Millisecond)
		s.mu.Unlock()
		<-finished
		if !stalled || n != 0 {
			t.Fatalf("control: a reader held on the session's lock was found stalled=%v after %d deltas, want stalled after 0", stalled, n)
		}
	})
}

// readerStall is how long the socket reader may hand in no delta before the
// backlog test calls it blocked: far longer than one delta takes on a loaded
// host, and still a failure a run reports, where a blocked reader waits for
// good.
const readerStall = 5 * time.Second

// feedAudio hands s n deltas of frame from a goroutine of its own, as the
// socket reader does, and waits until it has handed in all of them, or none
// for stall. It reports how many it had handed in, whether it stalled, and a
// channel closed once the goroutine is done, which a stalled one is not until
// what holds it lets go.
func feedAudio(s *session, frame string, n int, stall time.Duration) (handed int, stalled bool, finished <-chan struct{}) {
	var count atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range n {
			s.outputAudio(frame)
			count.Add(1)
		}
	}()
	last, since := int32(-1), time.Now()
	for {
		select {
		case <-done:
			return n, false, done
		case <-time.After(10 * time.Millisecond):
		}
		if c := count.Load(); c != last {
			last, since = c, time.Now()
		} else if time.Since(since) >= stall {
			return int(c), true, done
		}
	}
}

type secondReviewBlockedStream struct {
	entered chan struct{}
	release <-chan struct{}
	once    sync.Once
}

func (s *secondReviewBlockedStream) Write([]int16) error {
	s.once.Do(func() { close(s.entered) })
	<-s.release
	return nil
}
func (*secondReviewBlockedStream) Drop() (int, error) { return 0, nil }
func (*secondReviewBlockedStream) Close() error       { return nil }

func TestAudioBacklogDropsWhileSpeakerWriteBlocks(t *testing.T) {
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	stream := &secondReviewBlockedStream{entered: make(chan struct{}), release: gate}
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return stream, SampleRate, nil }})
	t.Cleanup(func() { _ = out.Close() })
	s, _ := openGatedReviewSession(t, out)
	t.Cleanup(release)
	s.HoldAudio(false)
	frame := encodePCM(loudSecond())
	s.outputAudio(frame)
	select {
	case <-stream.entered:
	case <-time.After(time.Second):
		t.Fatal("speaker did not block")
	}
	// The player holds one frame inside WriteAll; these deltas stay in the
	// reader's backlog instead of the Output's bounded queue.
	for range 119 {
		s.outputAudio(frame)
	}
	s.mu.Lock()
	active, closed := s.current, s.closed
	s.mu.Unlock()
	if active == nil || closed {
		t.Fatal("control: in-limit backlog was rejected")
	}
	done := make(chan struct{})
	go func() { s.outputAudio(frame); s.outputAudio(frame); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("reader blocked behind speaker on overflow")
	}
	deadline := time.Now().Add(time.Second)
	for {
		s.mu.Lock()
		closed = s.closed
		s.mu.Unlock()
		if closed || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if !closed {
		t.Fatal("overflow did not retire blocked playback")
	}
	active.mu.Lock()
	retained := len(active.frames)
	active.mu.Unlock()
	if retained != 0 {
		t.Errorf("dropped playback retains %d frames", retained)
	}
	release()
	lifecycleEvent(t, s, voice.Err)
}

// loudSecond is a second of audio every 20 ms frame of which is loud (D1).
func loudSecond() []int16 {
	pcm := make([]int16, SampleRate)
	for i := range pcm {
		pcm[i] = loudPeak
	}
	return pcm
}
