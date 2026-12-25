package gptlive

import (
	"context"
	"errors"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
)

// TestOpenWaitsForASlowServerAsLongAsItsBoundAllows fails if Open bounds the
// connection's handshake or its wait for session.started by anything but
// Config.OpenBound: a fixed bound on the wall clock let a loaded host that
// carried the handshake past 15 s, or session.started past 10 s, end the Open
// of a test that set no bound. It runs in a testing/synctest bubble on an
// in-memory server, with no bound (gptlivetest.NoOpenBound), and holds the
// connection 15.5 s, or session.started 10.5 s, of the bubble's clock.
func TestOpenWaitsForASlowServerAsLongAsItsBoundAllows(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name               string
		handshake, started time.Duration
	}{
		{"the handshake held 15.5s", 15500 * time.Millisecond, 0},
		{"session.started held 10.5s", 0, 10500 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := gptlivetest.NewMemServer(t)
				dial := server.Dial()
				v, err := New(&Config{URL: server.URL(), BackendModel: "backend", OpenBound: gptlivetest.NoOpenBound,
					Token: func(context.Context) (string, error) { return "access-token", nil },
					Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
						select {
						case <-time.After(tc.handshake):
						case <-ctx.Done():
							return nil, ctx.Err()
						}
						return dial(ctx, network, address)
					}})
				if err != nil {
					t.Fatal(err)
				}
				output := discardOutput(t)
				opened := make(chan voice.Conversation, 1)
				go func() {
					c, err := v.Open(context.Background(), &voice.Start{Out: output})
					if err != nil {
						t.Error(err)
					}
					opened <- c
				}()
				conn := server.ConnectionBefore(t, nil, time.Minute)
				time.Sleep(tc.started)
				conn.Start(t)
				select {
				case c := <-opened:
					if c == nil {
						t.Fatal("Open returned no conversation")
					}
					_ = c.Close()
				case <-time.After(time.Minute):
					t.Fatal("Open did not return after session.started")
				}
			})
		})
	}
}

// TestOpenGivesUpAtItsBoundsByDefault fails if Open, given no OpenBound, does
// not give up on a handshake that never ends once handshakeTimeout has passed,
// or on a session.started that never comes once startTimeout has passed, gives
// up at another time, or hides that its bound ended it: the other tests of
// Open set a bound of their own (gptlivetest.NoOpenBound), so only this one
// reaches the unit's. It runs in a testing/synctest bubble on an in-memory
// server, so the bounds run on the bubble's clock.
func TestOpenGivesUpAtItsBoundsByDefault(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name      string
		handshake bool // the handshake never ends; otherwise session.started never comes
		want      time.Duration
	}{
		{"a handshake that never ends", true, handshakeTimeout},
		{"no session.started", false, startTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := gptlivetest.NewMemServer(t)
				dial := server.Dial()
				v, err := New(&Config{URL: server.URL(), BackendModel: "backend",
					Token: func(context.Context) (string, error) { return "access-token", nil },
					Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
						if tc.handshake {
							<-ctx.Done()
							return nil, ctx.Err()
						}
						return dial(ctx, network, address)
					}})
				if err != nil {
					t.Fatal(err)
				}
				output := discardOutput(t)
				began := time.Now()
				opened := make(chan error, 1)
				go func() {
					c, err := v.Open(context.Background(), &voice.Start{Out: output})
					if c != nil {
						_ = c.Close()
					}
					opened <- err
				}()
				if !tc.handshake {
					server.Connection(t)
				}
				select {
				case err := <-opened:
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("Open = %v, want an error that is its bound's (context.DeadlineExceeded)", err)
					}
					if took := time.Since(began); took != tc.want {
						t.Fatalf("Open gave up after %v, want %v", took, tc.want)
					}
				case <-time.After(time.Minute):
					t.Fatal("Open did not give up")
				}
			})
		})
	}
}
