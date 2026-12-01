package main

import (
	"testing"
	"time"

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
