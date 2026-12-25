package gptlive

import (
	"context"
	"errors"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/fakeclock"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// A slow successful close write and local teardown must share the same budget
// with the server acknowledgement wait, not add three independent waits. The
// server never acknowledges, so Close returns at its deadline. The budget
// runs on a clock the test moves (fakeclock), not on the host's: the slow
// write hands its bytes to the socket at once and then takes delay of that
// clock, and the teardown does not end until Close has returned. Close must
// return once the clock reaches 400 ms after Close began: K1's 500 ms less
// the 100 ms Close leaves for scheduling and return. How late a loaded host
// then runs Close is the scheduler's, not Close's budget. A write that slept
// first raced the 100 ms deadline Close gives the write: on a loaded host the
// bytes left after it, and the client sent no session.close. session.close
// reaches the server however the host schedules the write, whose slowness
// still counts against Close's budget: 150 ms is longer than the write's own
// 100 ms.
func TestCloseSharesOneBudgetAcrossWriteAcknowledgementAndTeardown(t *testing.T) {
	for _, delay := range []time.Duration{90 * time.Millisecond, 150 * time.Millisecond} {
		t.Run(delay.String(), func(t *testing.T) {
			server := gptlivetest.NewServer(t)
			v, err := New(&Config{URL: server.URL(), BackendModel: "backend", OpenBound: gptlivetest.NoOpenBound, Token: func(context.Context) (string, error) { return "access-token", nil }})
			if err != nil {
				t.Fatal(err)
			}
			v.dialer.NetDialContext = dialClockSocket
			output := discardOutput(t)
			opened := make(chan voice.Conversation, 1)
			go func() {
				conversation, openErr := v.Open(context.Background(), &voice.Start{SessionID: "recording", Out: output})
				if openErr != nil {
					t.Error(openErr)
				}
				opened <- conversation
			}()
			conn := server.Connection(t)
			conn.Start(t)
			conversation := <-opened
			if conversation == nil {
				t.Fatal("Open returned no conversation")
			}
			s := conversation.(*session)
			returned := make(chan struct{})
			release := sync.OnceFunc(func() { close(returned) })
			defer release()
			remove := s.removeSpeech
			s.removeSpeech = func() {
				<-returned
				remove()
			}
			clock, socket := closeOnClock(t, s, delay)
			began := clock.Now()
			done := make(chan error, 1)
			go func() { done <- conversation.Close() }()
			conn.Expect(t, gptlivetest.SessionClose)
			select {
			case <-socket.wrote:
			case <-time.After(10 * time.Second):
				t.Fatal("the close write did not return")
			}
			clock.Advance(began.Add(closeBudget).Sub(clock.Now()))
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("Close did not return once its clock reached %v after it began; write, acknowledgement and teardown must fit within it in total", closeBudget)
			}
			release()
			for range conversation.Events() {
			}
		})
	}
}

// closeBudget is how long Close may take on its clock: K1's 500 ms less the
// 100 ms Close leaves for scheduling and return.
const closeBudget = 400 * time.Millisecond

// dialClockSocket dials a session's socket as a clockSocket, so that a test
// can run the session's Close on a fake clock (closeOnClock).
func dialClockSocket(ctx context.Context, network, address string) (net.Conn, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	return &clockSocket{Conn: conn, wrote: make(chan struct{})}, nil
}

// clockSocket is a session's socket. Once closeOnClock puts it on a fake
// clock, it keeps its write deadline on that clock, as a socket keeps it
// on the host's: a write at or past it is refused, and one before it hands
// its bytes on at once and then takes delay of the clock. wrote is closed
// once the first such write has returned.
type clockSocket struct {
	net.Conn
	wrote chan struct{}
	once  sync.Once

	mu       sync.Mutex
	clock    *fakeclock.Clock
	delay    time.Duration
	deadline time.Time
}

func (c *clockSocket) SetWriteDeadline(at time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.clock == nil {
		return c.Conn.SetWriteDeadline(at)
	}
	c.deadline = at
	return c.Conn.SetWriteDeadline(time.Time{})
}

func (c *clockSocket) Write(data []byte) (int, error) {
	c.mu.Lock()
	clock, delay, deadline := c.clock, c.delay, c.deadline
	c.mu.Unlock()
	if clock == nil {
		return c.Conn.Write(data)
	}
	if !deadline.IsZero() && !clock.Now().Before(deadline) {
		return 0, os.ErrDeadlineExceeded
	}
	n, err := c.Conn.Write(data)
	clock.Advance(delay)
	c.once.Do(func() { close(c.wrote) })
	return n, err
}

// closeOnClock puts s's Close, and the write deadline of its socket, which
// dialClockSocket dialed, on a new fake clock, each write to the socket
// taking delay of it.
func closeOnClock(t *testing.T, s *session, delay time.Duration) (*fakeclock.Clock, *clockSocket) {
	t.Helper()
	socket, ok := s.conn.NetConn().(*clockSocket)
	if !ok {
		t.Fatalf("control: the session's socket is a %T, want a clockSocket (dialClockSocket)", s.conn.NetConn())
	}
	clock := fakeclock.New(time.Date(2026, 12, 20, 5, 0, 0, 0, time.UTC))
	socket.mu.Lock()
	socket.clock, socket.delay = clock, delay
	socket.mu.Unlock()
	s.clock = clock
	// A Close still waiting when the test ends, as when it outlived its
	// bound, gets its budget then: nothing else moves the clock.
	t.Cleanup(func() { clock.Advance(time.Hour) })
	return clock, socket
}

// TestCloseWaitsForInFlightResponseWrite fails if Close sends session.close
// while a response.create write still holds the socket's writer slot, or
// returns before that write lets it go. The socket holds the write once its
// bytes reach the server. Close waits up to 100 ms for the writer. The test
// runs in a testing/synctest bubble on an in-memory server, so that wait runs
// on the bubble's clock, which a host that runs the test late does not move:
// on the wall clock the 100 ms could pass before the test let the write go,
// and the client then sent no session.close.
func TestCloseWaitsForInFlightResponseWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := gptlivetest.NewMemServer(t)
		dial := server.Dial()
		var socket *closeAfterWrite
		v, err := New(&Config{URL: server.URL(), BackendModel: "backend",
			Token: func(context.Context) (string, error) { return "access-token", nil },
			Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
				conn, err := dial(ctx, network, address)
				if err != nil {
					return nil, err
				}
				socket = &closeAfterWrite{Conn: conn, written: make(chan struct{}), release: make(chan struct{})}
				return socket, nil
			}})
		if err != nil {
			t.Fatal(err)
		}
		output := discardOutput(t)
		opened := make(chan voice.Conversation, 1)
		go func() {
			conversation, openErr := v.Open(context.Background(), &voice.Start{Out: output, Functions: []tools.Function{{Name: "dispatch_read"}}})
			if openErr != nil {
				t.Error(openErr)
			}
			opened <- conversation
		}()
		conn := server.Connection(t)
		conn.Start(t)
		conversation := <-opened
		if conversation == nil {
			t.Fatal("Open returned no conversation")
		}
		s := conversation.(*session)
		release := sync.OnceFunc(func() { close(socket.release) })
		t.Cleanup(release)
		conn.DelegationCreated("delegation", "response")
		conn.ResponseCreated("delegation", "response")
		conn.FunctionCall("delegation", "call", "dispatch_read", []byte(`{}`))
		lifecycleEvent(t, s, voice.Call)
		if err := s.Answer(context.Background(), "call", tools.Result{Output: "result"}); err != nil {
			t.Fatal(err)
		}
		conn.Expect(t, gptlivetest.ResponseItemCreate)
		socket.armed.Store(true)
		conn.ResponseCompleted("delegation")
		conn.Expect(t, gptlivetest.ResponseCreate)
		<-socket.written
		done := make(chan error, 1)
		go func() { done <- s.Close() }()
		<-s.ctx.Done()
		select {
		case err := <-done:
			t.Fatalf("Close returned while the response writer held the socket: %v", err)
		case <-time.After(30 * time.Millisecond):
		}
		release()
		conn.Expect(t, gptlivetest.SessionClose)
		conn.SessionClosed()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Close: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("Close did not finish after the response write and acknowledgement")
		}
	})
}

// TestCloseReportsWriterThatDoesNotFinish fails if Close, while a write that
// never finishes holds the socket's writer slot, does not return the writer
// wait's deadline error, close the socket, or end the stuck write. Close gives
// the writer 100 ms of its 400 ms budget, and returns the error only if its
// teardown reports it before the budget ends. The test runs in a
// testing/synctest bubble on an in-memory server, so both run on the bubble's
// clock: on the wall clock a host that ran the teardown late let the budget
// end first, and Close returned nil.
func TestCloseReportsWriterThatDoesNotFinish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, conn, socket := openSecondReviewSocketOn(t, gptlivetest.NewMemServer(t))
		gate := make(chan struct{})
		release := sync.OnceFunc(func() { close(gate) })
		t.Cleanup(release)
		entered := make(chan struct{}, 1)
		socket.mu.Lock()
		socket.gate, socket.entered = gate, entered
		socket.mu.Unlock()
		written := make(chan error, 1)
		go func() { written <- s.Context(context.Background(), "in flight") }()
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("write did not reach the transport")
		}
		if err := s.Close(); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Close with a stuck writer = %v, want deadline exceeded", err)
		}
		select {
		case <-conn.Done():
		case <-time.After(time.Second):
			t.Fatal("Close did not close the stuck transport")
		}
		select {
		case err := <-written:
			if err == nil {
				t.Fatal("stuck write succeeded after the transport closed")
			}
		case <-time.After(time.Second):
			t.Fatal("stuck write did not end when the transport closed")
		}
	})
}

type closeAfterWrite struct {
	net.Conn
	armed   atomic.Bool
	written chan struct{}
	release chan struct{}
}

func (c *closeAfterWrite) Write(data []byte) (int, error) {
	n, err := c.Conn.Write(data)
	if c.armed.CompareAndSwap(true, false) {
		close(c.written)
		<-c.release
	}
	return n, err
}

// TestTwoClosesAtOnceBothReturnWithinTheBudget fails if a Close made while another is under way
// does not return within Close's budget, as a run's interrupt (the session's context.AfterFunc)
// and the run's own Close do at one instant. It runs in a testing/synctest bubble on an in-memory
// server that never acknowledges the close, so the first Close waits until its budget ends; the
// second waits for the first's teardown. A wait on a mutex (sync.Once's) is not durably blocked:
// the bubble's clock stood still, the first Close's budget never ended, and neither returned.
func TestTwoClosesAtOnceBothReturnWithinTheBudget(t *testing.T) {
	runParallel(t)
	synctest.Test(t, func(t *testing.T) {
		server := gptlivetest.NewMemServer(t)
		v, err := New(&Config{URL: server.URL(), BackendModel: "backend", Dial: server.Dial(),
			Token: func(context.Context) (string, error) { return "access-token", nil }})
		if err != nil {
			t.Fatal(err)
		}
		output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
			return lifecycleDiscardStream{}, SampleRate, nil
		}})
		t.Cleanup(func() { _ = output.Close() })
		opened := make(chan voice.Conversation, 1)
		go func() {
			c, err := v.Open(context.Background(), &voice.Start{Out: output})
			if err != nil {
				t.Error(err)
			}
			opened <- c
		}()
		server.Connection(t).Start(t)
		c := <-opened
		if c == nil {
			return
		}
		began := time.Now()
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() { _ = c.Close() })
		}
		wg.Wait()
		if took := time.Since(began); took > closeBudget {
			t.Fatalf("two Closes at once took %v, want each within %v", took, closeBudget)
		}
	})
}
