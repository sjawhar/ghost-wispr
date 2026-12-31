//go:build !callfault

package main

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/call"
)

// The spec, "The bridge's identity": the call pool's bridge creates no bot
// while the Pi runs a callfault build, which its hello names. The release
// bridge, linked through its own client to a Pi whose hello names callfault,
// answers the hello and makes no bot through a pass; the control, the same
// Pi naming its release build, gets the event's bot.
func TestNoBotWhileThePiRunsAFaultBuild(t *testing.T) {
	for _, tc := range []struct {
		name, build string
		bot         bool
	}{
		{"the Pi runs its callfault build", call.BuildCallfault, false},
		{"the Pi runs its release build (control)", call.BuildRelease, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := startLinkBridge(t, linkPiHello(tc.build, 1), botCalEvent("ev1", botT0.Add(2*time.Minute), botT0.Add(32*time.Minute)))
				clockWaitFor(t, func() bool { return len(r.pi.controlsOf(t, call.TypeHello)) == 1 }, "the bridge's hello at the Pi")
				if h := r.pi.controlsOf(t, call.TypeHello)[0].Hello; h.Build != call.BuildRelease {
					t.Fatalf("the bridge's hello names the build %q, want release", h.Build)
				}
				for range 31 { // past the pass every 30 s
					r.clk.BlockUntil(t, 1)
					r.clk.Advance(time.Second)
				}
				if tc.bot {
					clockWaitFor(t, func() bool { return len(r.api.createdSettings()) == 1 }, "the event's bot")
					return
				}
				clockWaitFor(t, func() bool { return len(r.cal.callsOf("Events")) >= 3 }, "the passes' reads of the calendar")
				time.Sleep(200 * time.Millisecond) // the last pass's result reaches the loop
				if n := len(r.api.callsOf("CreateBot")); n != 0 {
					t.Fatalf("bots made while the Pi runs its callfault build = %d, want 0", n)
				}
				if n := len(r.cal.callsOf("AddJoin")); n != 0 {
					t.Fatalf("joins counted while the Pi runs its callfault build = %d, want 0", n)
				}
			})
		})
	}
}
