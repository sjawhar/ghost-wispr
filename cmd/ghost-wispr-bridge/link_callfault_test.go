//go:build callfault

package main

import (
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/call"
)

// The test pool's bridge links to the Pi's callfault build, which admits the
// test pool alone (spec, "The bridge's identity"): through its own client,
// it answers that Pi's hello, naming its own callfault build, and makes the
// event's bot, where the release bridge makes none
// (TestNoBotWhileThePiRunsAFaultBuild).
func TestTheTestBridgeMakesABotWithAFaultBuildPi(t *testing.T) {
	r := startLinkBridge(t, linkPiHello(call.BuildCallfault, 1), botCalEvent("ev1", botT0.Add(2*time.Minute), botT0.Add(32*time.Minute)))
	clockWaitFor(t, func() bool { return len(r.pi.controlsOf(t, call.TypeHello)) == 1 }, "the bridge's hello at the Pi")
	if h := r.pi.controlsOf(t, call.TypeHello)[0].Hello; h.Build != call.BuildCallfault {
		t.Fatalf("the test bridge's hello names the build %q, want callfault", h.Build)
	}
	clockWaitFor(t, func() bool { return len(r.api.createdSettings()) == 1 }, "the event's bot")
}

// A test bridge whose run spec's end time has passed makes no link: its
// client never dials the Pi. The control, an end time ahead without
// fake_pi, links through the same client to the Pi.
func TestAnExpiredRunSpecDialsNoPi(t *testing.T) {
	for _, tc := range []struct {
		name  string
		end   time.Time
		dials bool
	}{
		{"an end time ahead (control)", faultStart.Add(time.Hour), true},
		{"an end time that passed", faultStart.Add(-time.Minute), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ca := newLinkCA(t)
			pi := startLinkPi(t, ca, linkPiName, linkPiHello(call.BuildCallfault, 1))
			md := startLinkMetadata(t)
			clk := newFakeClock(faultStart)
			log := &faultLog{}
			ls := linkSettings(pi, md)
			link := newLinkClient(&ls, ca.roots, clk, log.logger())
			s := settings{RunSpecFile: faultWriteSpec(t, faultSpec(tc.end)), BridgeKey: []byte("bridge-key")}
			deps := bridgeDeps{API: newFakeAttendee(clk), Link: link, Clock: clk, Log: log.logger(), Sockets: &botSockets{}}

			b := faultStartBridge(t, &s, &deps)
			if tc.dials {
				clockWaitFor(t, link.Up, "the link to the Pi")
			} else {
				log.waitLines(t, "RUN-SPEC-REFUSED", 1)
				time.Sleep(200 * time.Millisecond) // a dial would have begun by now
			}
			b.stillRunning(t)
			if err := b.stop(t); err != nil {
				t.Fatalf("startBridge: %v", err)
			}
			if n := pi.handshakeCount(); !tc.dials && n != 0 {
				t.Fatalf("TLS handshakes with the Pi = %d after an expired run spec, want none", n)
			}
		})
	}
}
