package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/call"
	"github.com/sjawhar/ghost-wispr/internal/server"
)

// runHello runs the link's handshake on the rig's clock: the Pi's hello is
// queued at its start, the bridge's is due linkSilence later, and the
// bridge's hello, heard heardAfter the start, is already queued while the
// clock is already past the deadline. Both the hello and the deadline are
// ready when run first looks, as when the link's goroutine reached run late
// (Sol's review of #223; dispatch://INFRA-7110). It reports why run ended:
// "silent" once the hello was taken, as the bridge has said nothing since
// the start, and "no_hello" when the deadline won. Nothing else is ready, so
// nothing else can end it first.
func runHello(t *testing.T, heardAfter time.Duration) string {
	t.Helper()
	r := newLinkRigWith(t, linkRigOptions{})
	start := r.clock.Now()
	helloBy := start.Add(linkSilence)
	controls := make(chan heardControl, 1)
	controls <- heardControl{c: call.Control{Type: call.TypeHello, Hello: &call.Hello{Build: call.BuildRelease, LinkVersions: []int{1}}}, at: start.Add(heardAfter)}
	r.clock.Advance(linkSilence + time.Second)
	lc := &linkConn{bridge: server.CallBridge{Account: linkCallAccount, Preferred: true}}
	lc.heard.Store(start.UnixNano())
	_, _, why := r.link.run(t.Context(), lc, call.NewSendQueue(linkQueueFrames), controls, make(chan struct{}), make(chan struct{}), helloBy)
	return why
}

// TestABridgeHelloHeardInTimeIsTakenAfterItsDeadline fails if a bridge hello
// the reader heard before the deadline loses to the deadline because run
// first looked once both were ready. It runs 64 times: the two are ready
// together, and a select picks either.
func TestABridgeHelloHeardInTimeIsTakenAfterItsDeadline(t *testing.T) {
	for range 64 {
		if why := runHello(t, linkSilence/2); why != "silent" {
			t.Fatalf("a hello heard before its deadline ended the link with %q, want it taken", why)
		}
	}
}

// TestABridgeHelloHeardLateIsRefused fails if a bridge hello the reader heard
// after the deadline is taken because run happened to pick it over the
// deadline. It runs 64 times, as the one above.
func TestABridgeHelloHeardLateIsRefused(t *testing.T) {
	for range 64 {
		if why := runHello(t, linkSilence+time.Millisecond); why != "no_hello" {
			t.Fatalf("a hello heard after its deadline ended the link with %q, want no_hello", why)
		}
	}
}

// TestABridgeHelloHeardInTimeButNotYetQueuedIsTaken fails if a bridge hello
// the reader heard before the deadline, but had not yet queued when the
// deadline came, is refused: the reader takes the hello's arrival time, then
// parses it, then queues it, and the deadline can come in between (Sol's
// second review of #223; dispatch://INFRA-7110). The test plays that reader:
// it holds lc.first as the reader does from the arrival time to the queue,
// lets the deadline pass and run reach it, then queues the hello and lets go.
// The late case queues a hello heard at the deadline, which is refused. The
// control queues nothing, and the deadline ends the link.
func TestABridgeHelloHeardInTimeButNotYetQueuedIsTaken(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name       string
		heardAfter time.Duration // after the start; 0 is no hello
		want       string
	}{
		{"heard in time", linkSilence - 50*time.Millisecond, "silent"},
		{"heard at the deadline", linkSilence, "no_hello"},
		{"control: nothing heard", 0, "no_hello"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newLinkRigWith(t, linkRigOptions{})
			start := r.clock.Now()
			helloBy := start.Add(linkSilence)
			controls := make(chan heardControl, linkControlQueue)
			lc := &linkConn{bridge: server.CallBridge{Account: linkCallAccount, Preferred: true}}
			lc.heard.Store(start.UnixNano())
			if tc.heardAfter > 0 {
				lc.first.Lock() // the reader has heard a message and not yet queued it
			}
			done := make(chan string, 1)
			go func() {
				_, _, why := r.link.run(t.Context(), lc, call.NewSendQueue(linkQueueFrames), controls, make(chan struct{}), make(chan struct{}), helloBy)
				done <- why
			}()
			r.clock.Advance(linkSilence + 50*time.Millisecond)
			if tc.heardAfter > 0 {
				select {
				case why := <-done:
					t.Fatalf("the link ended with %q while the reader still held a hello it heard", why)
				case <-time.After(200 * time.Millisecond): // run has reached the deadline, and waits for the reader
				}
				controls <- heardControl{c: call.Control{Type: call.TypeHello, Hello: &call.Hello{Build: call.BuildRelease, LinkVersions: []int{1}}}, at: start.Add(tc.heardAfter)}
				lc.first.Unlock()
			}
			select {
			case why := <-done:
				if why != tc.want {
					t.Fatalf("the link ended with %q, want %q", why, tc.want)
				}
			case <-time.After(testWait):
				t.Fatal("the link did not end")
			}
		})
	}
}

// TestTheReaderHoldsTheFirstControlUntilItIsQueued fails if the link's
// reader, having heard the bridge's first control, lets go of lc.first
// before it has queued it: the hello deadline would then miss a hello heard
// in time (Sol's second review of #223). The test gives the reader a control
// queue with no room, so it waits to queue the hello it heard; lc.first must
// be held then, and free once the hello is taken. A later control, with the
// first queued, does not take lc.first.
func TestTheReaderHoldsTheFirstControlUntilItIsQueued(t *testing.T) {
	runParallel(t)
	r := newLinkRigWith(t, linkRigOptions{})
	bridgeSide := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		c, err := (&websocket.Upgrader{}).Upgrade(w, req, nil)
		if err != nil {
			return
		}
		bridgeSide <- c
		<-req.Context().Done()
	}))
	t.Cleanup(srv.Close)
	piSide, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = piSide.Close() })
	bridge := <-bridgeSide
	t.Cleanup(func() { _ = bridge.Close() })

	lc := &linkConn{conn: piSide, bridge: server.CallBridge{Account: linkCallAccount, Preferred: true}}
	controls := make(chan heardControl) // no room: the reader waits to queue
	go func() { _ = r.link.read(t.Context(), lc, controls) }()
	for _, c := range []call.Control{
		{Type: call.TypeHello, Hello: &call.Hello{Build: call.BuildRelease, LinkVersions: []int{1}}},
		{Type: call.TypePong, Pong: &call.Pong{Seq: 1}},
	} {
		typ := c.Type
		msg, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		before := lc.heard.Load()
		r.clock.Advance(time.Millisecond) // each message is heard at a new time
		if err := bridge.WriteMessage(websocket.TextMessage, msg); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(testWait)
		for lc.heard.Load() == before {
			if time.Now().After(deadline) {
				t.Fatalf("the reader never heard the %s", typ)
			}
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(100 * time.Millisecond) // the reader waits to queue it
		held := !lc.first.TryLock()
		if !held {
			lc.first.Unlock()
		}
		if want := typ == call.TypeHello; held != want {
			t.Fatalf("lc.first held=%t while the reader waits to queue the %s, want %t", held, typ, want)
		}
		select {
		case hc := <-controls:
			if hc.c.Type != typ {
				t.Fatalf("the reader queued a %s, want the %s", hc.c.Type, typ)
			}
		case <-time.After(testWait):
			t.Fatalf("the reader never queued the %s", typ)
		}
		if typ == call.TypeHello {
			deadline := time.Now().Add(testWait)
			for !lc.first.TryLock() {
				if time.Now().After(deadline) {
					t.Fatal("lc.first stayed held once the hello was queued")
				}
				time.Sleep(5 * time.Millisecond)
			}
			lc.first.Unlock()
		}
	}
}
