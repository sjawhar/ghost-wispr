package main

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/call"
)

// dropSide closes the Pi's open connection, as a Pi that lost the link, and
// waits for the bridge to count the link down.
func (r *statsRig) dropSide() {
	r.t.Helper()
	r.side.stop()
	r.side.c.close(websocket.CloseNormalClosure, "")
	clockWaitFor(r.t, func() bool { return !r.link.Up() }, "the link down")
}

// The spec, "Keepalive and a lost link": the Pi closes a link whose bridge
// hello has not come within 750 ms, and a pong waits for that hello. In a
// call the loop waits up to 5 s on each chat post, leave or removal, so a
// link-up must not wait on the loop. With the loop held 5 s on a consent
// post, a link-up gets the bridge's hello, with the call as the loop last
// gave it (in the call, the event's), and its pongs, within 750 ms; once
// the loop takes the link-up, it sends no second hello and, the call
// unchanged, no call message.
func TestALinkUpWhileTheLoopIsHeldGetsTheBridgesHelloAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newStatsRig(t)
		r.admit(nil)
		// 11 s after the admission's consent notice, a join posts the next one at
		// once; the link has been up 11 s, so the bridge dials again at once.
		r.stepTo(r.clk.Now().Add(noticeWindow + time.Second))
		held, released := make(chan struct{}, 1), make(chan struct{})
		r.api.fail(func(a *fakeAttendee) {
			a.chatHold = func(ctx context.Context) {
				held <- struct{}{}
				<-ctx.Done()
				close(released)
			}
		})
		r.participant("spaces/s/devices/p1", "Person One")
		select {
		case <-held:
		case <-time.After(clockWaitLimit):
			t.Fatal("the join's consent notice was not posted")
		}

		r.dropSide()
		r.side = serveStatsPi(t, r.pi.next(t))
		clockWaitFor(t, func() bool {
			_, helloAt, pongAt := r.side.bridgeHellos()
			return !helloAt.IsZero() && !pongAt.IsZero()
		}, "the bridge's hello and a pong")
		hellos, helloAt, pongAt := r.side.bridgeHellos()
		select {
		case <-released:
			t.Fatalf("the bridge's hello came %v after the Pi's, after the loop's 5 s wait ended; want within 750 ms, during it", helloAt.Sub(r.side.sentAt))
		default:
		}
		if d := helloAt.Sub(r.side.sentAt); d > linkSilence {
			t.Fatalf("the bridge's hello came %v after the Pi's, want within 750 ms", d)
		}
		if d := pongAt.Sub(r.side.sentAt); d > linkSilence {
			t.Fatalf("the first pong came %v after the Pi's hello, want within 750 ms", d)
		}
		if h := hellos[0]; h.BotState != botInCall || h.Event == nil || h.Event.ID != "ev1" || h.Build != bridgeBuild {
			t.Fatalf("the bridge's hello = %+v, want build %s, bot state in_call, event ev1", h, bridgeBuild)
		}

		select {
		case <-released:
		case <-time.After(clockWaitLimit):
			t.Fatal("the held consent post did not end with its 5 s")
		}
		// The loop takes the link-up's hello from Recv once it is free, and ends
		// that turn before it takes the next webhook; one for a bot it does not
		// know changes nothing. Then all the loop sent has reached the Pi.
		clockWaitFor(t, func() bool { return len(r.link.Recv()) == 0 }, "the loop to take the link-up's hello")
		r.webhooks <- webhookEvent{Trigger: "bot.state_change", BotID: "bot-of-another-bridge", State: &stateChange{New: "joining", Old: "ready"}}
		r.sync()
		if hellos, _, _ := r.side.bridgeHellos(); len(hellos) != 1 {
			t.Fatalf("the bridge's hellos on the link-up = %d, want 1", len(hellos))
		}
		if states := r.side.callStates(); len(states) != 0 {
			t.Fatalf("call messages after the link-up = %q, want none: the call did not change", states)
		}
	})
}

// The link answers a link-up with the call as the loop gave it at the end of
// its last turn. A link-up during the turn that changes the call (the
// admission, which then waits on its consent notice) gets the call from
// before; once the loop takes the link-up, it tells the Pi the call as it is
// now with a call message, which the Pi's call state follows.
func TestALinkUpDuringATurnThatChangesTheCallGetsTheCallAfterIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newStatsRig(t)
		r.dropSide()
		release, held := make(chan struct{}), make(chan struct{}, 1)
		r.api.fail(func(a *fakeAttendee) {
			a.chatHold = func(ctx context.Context) {
				held <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
		})
		r.api.setBot(r.id, "joined_recording", botEvent{Type: "joined_meeting", At: r.clk.Now()})
		r.webhooks <- webhookEvent{Trigger: "bot.state_change", BotID: r.id, State: &stateChange{New: "joined_recording", Old: "joining", EventType: "joined_meeting"}}
		select {
		case <-held:
		case <-time.After(clockWaitLimit):
			t.Fatal("the admission's consent notice was not posted")
		}

		r.clk.BlockUntil(t, 2) // the loop's next tick and the link's next dial
		r.clk.Advance(time.Second)
		r.side = serveStatsPi(t, r.pi.next(t))
		clockWaitFor(t, func() bool {
			hellos, _, _ := r.side.bridgeHellos()
			return len(hellos) == 1
		}, "the bridge's hello")
		if hellos, _, _ := r.side.bridgeHellos(); hellos[0].BotState != botJoining {
			t.Fatalf("the bridge's hello during the admission's turn = %+v, want the call before it: joining", hellos[0])
		}

		close(release)
		clockWaitFor(t, func() bool {
			states := r.side.callStates()
			return len(states) > 0
		}, "a call message after the loop took the link-up")
		if states := r.side.callStates(); len(states) != 1 || states[0] != botAdmitted {
			t.Fatalf("call messages after the link-up = %q, want one: admitted", states)
		}
		if hellos, _, _ := r.side.bridgeHellos(); len(hellos) != 1 {
			t.Fatalf("the bridge's hellos on the link-up = %d, want 1", len(hellos))
		}
		if r.side.controlsOf(call.TypeCall) != 1 {
			t.Fatalf("call messages = %d, want 1", r.side.controlsOf(call.TypeCall))
		}
	})
}
