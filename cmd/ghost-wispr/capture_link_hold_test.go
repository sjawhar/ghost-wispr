package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/server"
)

// TestMicRowNamesTheLinkHold fails if the microphone's status row says the
// unit is paused while the call's lost link, not a person, holds capture.
func TestMicRowNamesTheLinkHold(t *testing.T) {
	hub := server.NewHub()
	events := hub.Subscribe()
	defer hub.Unsubscribe(events)
	capture := newCaptureGate(nil, nil, nil)
	capture.HoldForLink()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go holdMicWhilePaused(ctx, capture, &deliveringMic{}, func(string, ...any) {}, hub)
	select {
	case raw := <-events:
		if !strings.Contains(string(raw), captureLinkLost) || strings.Contains(string(raw), "paused") {
			t.Fatalf("microphone row during a link hold = %s, want %s", raw, captureLinkLost)
		}
	case <-time.After(time.Second):
		t.Fatal("no microphone row was broadcast")
	}
}

// TestALinkHoldShowsLinkLost fails if the capture gate held for a lost call
// link leaves the gate open or moves the switch; if its capture state reads
// other than link_lost, also past the stall limit, where stalled would add
// GET /api/status's warning that the paused session is still being saved;
// or if its release leaves the gate closed. A light hold beside it keeps the
// gate closed until both are released, in either order.
func TestALinkHoldShowsLinkLost(t *testing.T) {
	runParallel(t)
	capture := newCaptureGate(nil, nil, nil)
	capture.stallAfter = 10 * time.Millisecond
	capture.HoldForLink()
	if !capture.isClosed() || capture.IsPaused() || !capture.isLinkHeld() {
		t.Fatalf("after HoldForLink: closed %t, paused %t, held %t; want closed, not paused, held", capture.isClosed(), capture.IsPaused(), capture.isLinkHeld())
	}
	time.Sleep(3 * capture.stallAfter)
	if got := capture.captureState(fakeMicState(false)); got != captureLinkLost {
		t.Errorf("capture state past the stall limit with the link held = %q, want %q", got, captureLinkLost)
	}
	if got := capture.MicHold(); got != captureLinkLost {
		t.Errorf("mic hold with the link held = %q, want %q", got, captureLinkLost)
	}
	capture.ReleaseLinkHold()
	waitOpen(t, capture)

	for _, lightFirst := range []bool{true, false} {
		capture.HoldForLink()
		capture.HoldForLight()
		if got := capture.MicHold(); got != captureLightUnavailable {
			t.Errorf("mic hold with both holds = %q, want the light's %q", got, captureLightUnavailable)
		}
		first, second, left := capture.ReleaseLinkHold, capture.ReleaseLightHold, captureLightUnavailable
		if lightFirst {
			first, second, left = capture.ReleaseLightHold, capture.ReleaseLinkHold, captureLinkLost
		}
		first()
		time.Sleep(50 * time.Millisecond) // an opening would have run
		if !capture.isClosed() || capture.MicHold() != left {
			t.Fatalf("with one hold released (light first %t): closed %t, mic hold %q; want closed, %q", lightFirst, capture.isClosed(), capture.MicHold(), left)
		}
		second()
		waitOpen(t, capture)
	}
}
