package gptlive

import (
	"context"
	"errors"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

var errSecondReviewWrite = errors.New("controlled socket write failure")

// Only writes are faulted: the real WebSocket read side stays live.
type secondReviewConn struct {
	net.Conn
	mu        sync.Mutex
	fail      bool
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
	if fail {
		return 0, errSecondReviewWrite
	}
	return c.Conn.Write(p)
}

func openSecondReviewSocket(t *testing.T) (*session, *gptlivetest.Conn, *secondReviewConn) {
	t.Helper()
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return &startupStream{frames: make(chan struct{}, 32)}, SampleRate, nil
	}})
	t.Cleanup(func() { _ = out.Close() })
	server := gptlivetest.NewServer(t)
	v, err := New(Config{URL: server.URL(), BackendModel: "backend", Token: func(context.Context) (string, error) { return "access-token", nil }})
	if err != nil {
		t.Fatal(err)
	}
	var socket *secondReviewConn
	v.dialer.NetDialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		socket = &secondReviewConn{Conn: conn, closed: make(chan struct{})}
		return socket, nil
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

func TestModelAudioBacklogHasFiniteNonblockingFailure(t *testing.T) {
	for _, seconds := range []int{119, 121} {
		t.Run((time.Duration(seconds) * time.Second).String(), func(t *testing.T) {
			out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return nil, 0, os.ErrClosed }})
			t.Cleanup(func() { _ = out.Close() })
			s, _ := openGatedReviewSession(t, out)
			// Startup deliberately leaves play blocked; this is the same queue
			// the socket reader fills while Output.WriteAll waits on a device.
			// Loud throughout, the audio is one speech (D1) whose every delta
			// is queued.
			frame := encodePCM(loudSecond())
			done := make(chan struct{})
			go func() {
				for range seconds {
					s.outputAudio(frame)
				}
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("audio reader blocked on backlog")
			}
			if seconds < 120 {
				s.mu.Lock()
				active, closed := s.current, s.closed
				s.mu.Unlock()
				if active == nil || closed {
					t.Fatal("in-limit audio was rejected")
				}
			} else {
				deadline := time.Now().Add(time.Second)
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
			}
		})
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
