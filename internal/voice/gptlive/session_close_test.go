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
	"time"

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
// then runs Close is the scheduler's, not Close's budget: on the wall clock,
// a -race run at load ~1260 saw 614 ms (INFRA-7852). A write that slept
// first raced the 100 ms deadline Close gives the write: on a loaded host the
// bytes left after it, and the client sent no session.close (Sol's reviews of
// #285, round 3, with a 90 ms sleep, and of #292). Now session.close reaches
// the server however the host schedules the write, whose slowness still
// counts against Close's budget: 150 ms is longer than the write's own 100 ms.
func TestCloseSharesOneBudgetAcrossWriteAcknowledgementAndTeardown(t *testing.T) {
	const budget = 400 * time.Millisecond
	for _, delay := range []time.Duration{90 * time.Millisecond, 150 * time.Millisecond} {
		t.Run(delay.String(), func(t *testing.T) {
			server := gptlivetest.NewServer(t)
			v, err := New(&Config{URL: server.URL(), BackendModel: "backend", Token: func(context.Context) (string, error) { return "access-token", nil }})
			if err != nil {
				t.Fatal(err)
			}
			clock := newCloseClock()
			slow := &slowCloseWrite{clock: clock, delay: delay, wrote: make(chan struct{})}
			v.dialer.NetDialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
				conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
				if err != nil {
					return nil, err
				}
				return &delayedCloseWrite{Conn: conn, slow: slow}, nil
			}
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
			s.clock = clock
			returned := make(chan struct{})
			release := sync.OnceFunc(func() { close(returned) })
			defer release()
			remove := s.removeSpeech
			s.removeSpeech = func() {
				<-returned
				remove()
			}
			slow.on.Store(true)
			began := clock.Now()
			done := make(chan error, 1)
			go func() { done <- conversation.Close() }()
			conn.Expect(t, gptlivetest.SessionClose)
			select {
			case <-slow.wrote:
			case <-time.After(10 * time.Second):
				t.Fatal("the close write did not return")
			}
			clock.advance(began.Add(budget).Sub(clock.Now()))
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("Close did not return once its clock reached %v after it began; write, acknowledgement and teardown must fit within it in total", budget)
			}
			release()
			for range conversation.Events() {
			}
		})
	}
}

// slowCloseWrite is what a delayedCloseWrite does once on is set: it runs the
// socket's writes on clock, and each write that hands its bytes on takes
// delay of it. wrote is closed once the first such write has returned.
type slowCloseWrite struct {
	on    atomic.Bool
	clock *closeClock
	delay time.Duration
	once  sync.Once
	wrote chan struct{}
}

// delayedCloseWrite is a socket whose writes, once slow is on, keep their
// deadline on the test's clock, as a socket keeps it on the host's: a write
// at or past it is refused, and one before it hands its bytes on at once and
// returns delay later on that clock.
type delayedCloseWrite struct {
	net.Conn
	slow     *slowCloseWrite
	mu       sync.Mutex
	deadline time.Time
}

func (c *delayedCloseWrite) SetWriteDeadline(at time.Time) error {
	if !c.slow.on.Load() {
		return c.Conn.SetWriteDeadline(at)
	}
	c.mu.Lock()
	c.deadline = at
	c.mu.Unlock()
	return c.Conn.SetWriteDeadline(time.Time{})
}

func (c *delayedCloseWrite) Write(data []byte) (int, error) {
	if !c.slow.on.Load() {
		return c.Conn.Write(data)
	}
	c.mu.Lock()
	deadline := c.deadline
	c.mu.Unlock()
	if !deadline.IsZero() && !c.slow.clock.Now().Before(deadline) {
		return 0, os.ErrDeadlineExceeded
	}
	n, err := c.Conn.Write(data)
	c.slow.clock.advance(c.slow.delay)
	c.slow.once.Do(func() { close(c.slow.wrote) })
	return n, err
}

// closeClock is a session's clock in a test: Now moves only on advance, which
// runs each timer due by then, in order, on the caller's goroutine.
type closeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*closeTimer
}

type closeTimer struct {
	c    *closeClock
	at   time.Time
	f    func()
	done bool
}

func newCloseClock() *closeClock {
	return &closeClock{now: time.Date(2026, 12, 20, 5, 0, 0, 0, time.UTC)}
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
	c.timers = append(c.timers, t)
	return t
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
