package gptlive

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
)

// A slow successful close write and local teardown must share the same budget
// with the server acknowledgement wait, not add three independent waits.
func TestCloseSharesOneBudgetAcrossWriteAcknowledgementAndTeardown(t *testing.T) {
	server := gptlivetest.NewServer(t)
	v, err := New(Config{URL: server.URL(), BackendModel: "backend", Token: func(context.Context) (string, error) { return "access-token", nil }})
	if err != nil {
		t.Fatal(err)
	}
	var slowWrite atomic.Bool
	v.dialer.NetDialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return &delayedCloseWrite{Conn: conn, slow: &slowWrite}, nil
	}
	output := audio.NewOutput(audio.OutputConfig{})
	t.Cleanup(func() { _ = output.Close() })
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
}

type delayedCloseWrite struct {
	net.Conn
	slow *atomic.Bool
}

func (c *delayedCloseWrite) Write(data []byte) (int, error) {
	if c.slow.Load() {
		time.Sleep(90 * time.Millisecond)
	}
	return c.Conn.Write(data)
}
