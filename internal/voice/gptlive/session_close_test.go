package gptlive

import (
	"context"
	"errors"
	"net"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// A slow successful close write and local teardown must share the same budget
// with the server acknowledgement wait, not add three independent waits. The
// server never acknowledges, so Close returns at its deadline. The budget
// runs on a clock the test moves (closeClock), not on the host's: the slow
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
			v, err := New(&Config{URL: server.URL(), BackendModel: "backend", Token: func(context.Context) (string, error) { return "access-token", nil }})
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
			clock.advance(began.Add(closeBudget).Sub(clock.Now()))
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
// can run the session's Close on a closeClock (closeOnClock).
func dialClockSocket(ctx context.Context, network, address string) (net.Conn, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	return &clockSocket{Conn: conn, wrote: make(chan struct{})}, nil
}

// clockSocket is a session's socket. Once closeOnClock puts it on a
// closeClock, it keeps its write deadline on that clock, as a socket keeps it
// on the host's: a write at or past it is refused, and one before it hands
// its bytes on at once and then takes delay of the clock. wrote is closed
// once the first such write has returned.
type clockSocket struct {
	net.Conn
	wrote chan struct{}
	once  sync.Once

	mu       sync.Mutex
	clock    *closeClock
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
	clock.advance(delay)
	c.once.Do(func() { close(c.wrote) })
	return n, err
}

// closeOnClock puts s's Close, and the write deadline of its socket, which
// dialClockSocket dialed, on a new closeClock, each write to the socket
// taking delay of it.
func closeOnClock(t *testing.T, s *session, delay time.Duration) (*closeClock, *clockSocket) {
	t.Helper()
	socket, ok := s.conn.NetConn().(*clockSocket)
	if !ok {
		t.Fatalf("control: the session's socket is a %T, want a clockSocket (dialClockSocket)", s.conn.NetConn())
	}
	clock := newCloseClock()
	socket.mu.Lock()
	socket.clock, socket.delay = clock, delay
	socket.mu.Unlock()
	s.clock = clock
	// A Close still waiting when the test ends, as when it outlived its
	// bound, gets its budget then, and a Close begun after it, as the
	// session's cleanup's, gets its budget at once: nothing else moves the
	// clock.
	t.Cleanup(func() {
		clock.mu.Lock()
		clock.released = true
		clock.mu.Unlock()
		clock.advance(time.Hour)
	})
	return clock, socket
}

// closeClock is a session's clock in a test: Now moves only on advance, which
// runs each timer due by then, in order, on the caller's goroutine.
type closeClock struct {
	mu       sync.Mutex
	now      time.Time
	timers   []*closeTimer
	set      chan struct{} // signalled as a timer is set
	released bool          // the test has ended: a timer set from now on fires at once
}

type closeTimer struct {
	c    *closeClock
	at   time.Time
	f    func()
	done bool
}

func newCloseClock() *closeClock {
	return &closeClock{now: time.Date(2026, 12, 20, 5, 0, 0, 0, time.UTC), set: make(chan struct{}, 1)}
}

func (c *closeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *closeClock) AfterFunc(d time.Duration, f func()) interface{ Stop() bool } {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &closeTimer{c: c, at: c.now.Add(d), f: f}
	if c.released {
		t.done = true
		go f()
		return t
	}
	c.timers = append(c.timers, t)
	select {
	case c.set <- struct{}{}:
	default:
	}
	return t
}

// waitForTimer waits until a timer is set on c. Close sets its budget's
// timer before any other.
func (c *closeClock) waitForTimer(t *testing.T) {
	t.Helper()
	select {
	case <-c.set:
	case <-time.After(10 * time.Second):
		t.Fatal("control: Close set no timer on its clock")
	}
}

func (t *closeTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	active := !t.done
	t.done = true
	return active
}

// advance moves the clock by d, running each timer due by then at its time.
func (c *closeClock) advance(d time.Duration) {
	c.mu.Lock()
	target := c.now.Add(d)
	for {
		var next *closeTimer
		for _, t := range c.timers {
			if !t.done && !t.at.After(target) && (next == nil || t.at.Before(next.at)) {
				next = t
			}
		}
		if next == nil {
			break
		}
		next.done = true
		if next.at.After(c.now) {
			c.now = next.at
		}
		c.mu.Unlock()
		next.f()
		c.mu.Lock()
	}
	c.now = target
	c.timers = slices.DeleteFunc(c.timers, func(t *closeTimer) bool { return t.done })
	c.mu.Unlock()
}

// Hold response.create after the bytes reach the server but before the
// writer releases its slot. Close must serialize session.close after it.
func TestCloseWaitsForInFlightResponseWrite(t *testing.T) {
	server := gptlivetest.NewServer(t)
	v, err := New(&Config{URL: server.URL(), BackendModel: "backend", Token: func(context.Context) (string, error) { return "access-token", nil }})
	if err != nil {
		t.Fatal(err)
	}
	var socket *closeAfterWrite
	v.dialer.NetDialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		socket = &closeAfterWrite{Conn: conn, written: make(chan struct{}), release: make(chan struct{})}
		return socket, nil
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
}

func TestCloseReportsWriterThatDoesNotFinish(t *testing.T) {
	s, conn, socket := openSecondReviewSocket(t)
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
