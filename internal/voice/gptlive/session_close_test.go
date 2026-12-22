package gptlive

import (
	"context"
	"errors"
	"net"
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
// slow write hands its bytes to the socket at once and returns delay later.
// A write that slept first raced the 100 ms deadline Close gives the write:
// on a loaded host the bytes left after it, and the client sent no
// session.close (Sol's reviews of #285, round 3, with a 90 ms sleep, and of
// #292). Now session.close reaches the server however the host schedules
// the write, whose slowness still counts against Close's budget: 150 ms is
// longer than the write's own 100 ms.
func TestCloseSharesOneBudgetAcrossWriteAcknowledgementAndTeardown(t *testing.T) {
	for _, delay := range []time.Duration{90 * time.Millisecond, 150 * time.Millisecond} {
		t.Run(delay.String(), func(t *testing.T) {
			server := gptlivetest.NewServer(t)
			v, err := New(&Config{URL: server.URL(), BackendModel: "backend", Token: func(context.Context) (string, error) { return "access-token", nil }})
			if err != nil {
				t.Fatal(err)
			}
			var slowWrite atomic.Bool
			v.dialer.NetDialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
				conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
				if err != nil {
					return nil, err
				}
				return &delayedCloseWrite{Conn: conn, slow: &slowWrite, delay: delay}, nil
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
			remove := s.removeSpeech
			s.removeSpeech = func() {
				time.Sleep(80 * time.Millisecond)
				remove()
			}
			slowWrite.Store(true)
			started := time.Now()
			done := make(chan error, 1)
			go func() { done <- conversation.Close() }()
			conn.Expect(t, gptlivetest.SessionClose)
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
				if took := time.Since(started); took > 500*time.Millisecond {
					t.Fatalf("Close took %v; write, acknowledgement and teardown must fit within 500ms total", took)
				}
			case <-time.After(time.Second):
				t.Fatal("Close exceeded its total 500ms budget")
			}
			for range conversation.Events() {
			}
		})
	}
}

// delayedCloseWrite is a socket whose writes, once slow is set, hand their
// bytes on at once and return delay later.
type delayedCloseWrite struct {
	net.Conn
	slow  *atomic.Bool
	delay time.Duration
}

func (c *delayedCloseWrite) Write(data []byte) (int, error) {
	n, err := c.Conn.Write(data)
	if c.slow.Load() {
		time.Sleep(c.delay)
	}
	return n, err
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
