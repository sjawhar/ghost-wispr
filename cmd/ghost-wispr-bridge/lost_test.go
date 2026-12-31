package main

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/calendar"
	"github.com/sjawhar/ghost-wispr/internal/call"
)

// The spec, "Keepalive and a lost link", step 4: after 2 minutes with the
// link down, the bridge posts the lost notice, then the bot leaves, its
// reason on the event's record, and a new bot joins once the link is back
// (R14). A link back within the 2 minutes keeps the bot.
func TestTheBotLeavesAfter2MinutesWithoutTheLink(t *testing.T) {
	h, id := joinOneBot(t)
	h.inCall()

	h.linkDown()
	h.advance(110 * time.Second)
	h.linkUp(botPiHello(botTexts()))
	h.advance(time.Minute)
	if calls := append(h.api.callsOf("Leave"), h.api.callsOf("Chat")[1:]...); len(calls) != 0 {
		t.Fatalf("calls after a link down 110 s = %+v, want no lost notice and no leave", calls)
	}

	h.linkDown()
	downAt := h.clk.Now()
	h.advance(2*time.Minute - time.Second)
	if n := len(h.api.callsOf("Leave")); n != 0 {
		t.Fatalf("the bot left %d times within 2 minutes of the link's loss", n)
	}
	h.advance(3 * time.Second)
	calls := h.api.allCalls()
	lost, leave := -1, -1
	for i, c := range calls {
		if c.Op == "Chat" && c.Text == botTexts().Lost {
			lost = i
		}
		if c.Op == "Leave" && c.ID == id {
			leave = i
		}
	}
	if lost < 0 || leave < 0 || lost > leave {
		t.Fatalf("calls = %+v, want the lost notice, then the bot's Leave", calls)
	}
	if d := calls[leave].At.Sub(downAt); d < 2*time.Minute || d > 2*time.Minute+2*time.Second {
		t.Fatalf("the bot left %v after the link's loss, want 2 minutes", d)
	}
	if p := h.cal.event("ev1").Pending; p.Leave != calendar.EndLinkLost || p.Bot != id {
		t.Fatalf("the event's record = %+v, want the leave for a lost link of %s", p, id)
	}

	h.end(id, "ended", botRecord(h.clk.Now(), "leave_requested/user_requested", "left_meeting", "post_processing_completed")...)
	h.advance(time.Minute)
	if n := len(h.api.callsOf("CreateBot")); n != 1 {
		t.Fatalf("bots made while the link is down = %d, want the first alone", n)
	}
	if h.cal.event("ev1").Done {
		t.Fatal("the event is done after a leave for a lost link")
	}
	h.linkUp(botPiHello(botTexts()))
	if n := len(h.api.callsOf("CreateBot")); n != 2 {
		t.Fatalf("bots made at the link's return = %d, want a new one", n)
	}
}

// A link that is back, even for less than one of the watchdog's ticks, ends
// the loss: the next loss counts its 2 minutes from its own start. A link
// back 119.1 s into a loss and down again 100 ms later, before the next tick
// saw it up, must not leave 2 s into the new loss with the old loss's start.
// Control: the same link back through a tick, which the watchdog saw.
func TestALinkBackBetweenTicksStartsTheLossAgain(t *testing.T) {
	for _, throughATick := range []bool{false, true} {
		name := "back between two ticks"
		if throughATick {
			name = "control: back through a tick"
		}
		t.Run(name, func(t *testing.T) {
			h, _ := joinOneBot(t)
			h.inCall()
			h.linkDown()
			h.advance(119 * time.Second)
			h.clk.Advance(100 * time.Millisecond)
			h.linkUp(botPiHello(botTexts()))
			if !h.b.linkAlive() {
				t.Fatal("the link that came back shares no link version")
			}
			if throughATick {
				h.advance(time.Second)
			}
			h.clk.Advance(100 * time.Millisecond)
			h.linkDown()
			secondDownAt := h.clk.Now()
			h.advance(3 * time.Second)
			if leaves := h.api.callsOf("Leave"); len(leaves) != 0 {
				t.Fatalf("the bot left %v into a new loss after the link came back, want 2 minutes", leaves[0].At.Sub(secondDownAt))
			}
			h.advance(2 * time.Minute)
			leaves := h.api.callsOf("Leave")
			if len(leaves) != 1 {
				t.Fatalf("leaves 2 minutes into the new loss = %d, want 1", len(leaves))
			}
			if d := leaves[0].At.Sub(secondDownAt); d < 2*time.Minute || d > 2*time.Minute+2*time.Second {
				t.Fatalf("the bot left %v into the new loss, want 2 minutes", d)
			}
		})
	}
}

// lostPendingBot starts a bridge whose event starts 4 minutes after it, puts
// the link up, and gives the bot it made, scheduled for its join_at at the
// event's start, and that join_at.
func lostPendingBot(t *testing.T) (*botHarness, string, time.Time) {
	t.Helper()
	start := botT0.Add(4 * time.Minute)
	h := newBotHarness(t, botCalEvent("ev1", start, start.Add(30*time.Minute)))
	h.start()
	h.linkUp(botPiHello(botTexts()))
	created := h.api.createdSettings()
	if len(created) != 1 || !created[0].JoinAt.Equal(start) {
		t.Fatalf("bots made = %+v, want one with its join_at at the start", created)
	}
	return h, h.api.callsOf("CreateBot")[0].ID, start
}

// lostRemoved fails the test unless the bridge removed id alone, once, and
// made it leave never.
func lostRemoved(t *testing.T, h *botHarness, id string) botCall {
	t.Helper()
	removes := h.api.callsOf("Remove")
	if len(removes) != 1 || removes[0].ID != id {
		t.Fatalf("removals = %+v, want one of %s", removes, id)
	}
	if leaves := h.api.callsOf("Leave"); len(leaves) != 0 {
		t.Fatalf("Leave calls = %+v, want the removal alone", leaves)
	}
	return removes[0]
}

// lostNotRemoved fails the test when the bridge removed a bot or made one
// leave.
func lostNotRemoved(t *testing.T, h *botHarness, when string) {
	t.Helper()
	for _, op := range []string{"Remove", "RemoveRefused", "Leave"} {
		if calls := h.api.callsOf(op); len(calls) != 0 {
			t.Fatalf("%s calls %s = %+v, want none", op, when, calls)
		}
	}
}

// R14: a bot made with a join_at still ahead would join a call the office
// cannot reach. When the link is down at a tick from 60 s before the bot's
// join_at on (Attendee launches a signed-in bot 25 s before it, so 35 s are
// left for the call), the bridge removes it (DELETE /api/v1/bots/{id},
// departBot's path), its end deciding nothing, and a new bot comes once the
// link is back. The window is the bot's own join_at, from its creation or
// Attendee's record, not the event's start, which can move after the bot
// was made. Control: a bot already in the call stays through the same loss.
func TestAPendingBotIsRemovedWhenTheLinkGoesDownBeforeItsJoinAt(t *testing.T) {
	t.Run("the link down inside the last 60 s before its join_at", func(t *testing.T) {
		h, id, joinAt := lostPendingBot(t)
		h.advanceTo(joinAt.Add(-50 * time.Second))
		lostNotRemoved(t, h, "while the link was up")
		h.linkDown()
		h.advance(time.Second)
		lostRemoved(t, h, id)
		h.advance(5 * time.Second)
		if n := len(h.api.callsOf("CreateBot")); n != 1 {
			t.Fatalf("bots made while the link is down = %d, want the removed one alone", n)
		}
		if h.cal.event("ev1").Done {
			t.Fatal("the event is done after its bot was removed for the link")
		}
		h.linkUp(botPiHello(botTexts()))
		created := h.api.createdSettings()
		if len(created) != 2 || !created[1].JoinAt.IsZero() {
			t.Fatalf("bots made at the link's return = %+v, want a second with no join_at, 44 s before the start", created)
		}
	})
	t.Run("the link down since 4 minutes before its join_at", func(t *testing.T) {
		h, id, joinAt := lostPendingBot(t)
		h.linkDown()
		h.advanceTo(joinAt.Add(-61 * time.Second))
		lostNotRemoved(t, h, "with the link down until 61 s before the join_at")
		h.advance(2 * time.Second)
		if at := lostRemoved(t, h, id).At; at.Before(joinAt.Add(-60*time.Second)) || at.After(joinAt.Add(-59*time.Second)) {
			t.Fatalf("the bot was removed %v before its join_at, want 60 s", joinAt.Sub(at))
		}
	})
	t.Run("the event moved a minute later after its bot was made: the window follows the bot's join_at", func(t *testing.T) {
		h, id, joinAt := lostPendingBot(t)
		h.advanceTo(joinAt.Add(-3 * time.Minute))
		h.cal.change("ev1", func(e *calendar.Event) { e.Start = joinAt.Add(time.Minute) })
		h.advanceTo(joinAt.Add(-50 * time.Second)) // the passes take the move: 4 minutes away, the bot stays
		lostNotRemoved(t, h, "after the event moved within 5 minutes")
		h.linkDown()
		h.advance(time.Second)
		lostRemoved(t, h, id)
	})
	t.Run("a bot a restarted bridge adopted: the window follows Attendee's join_at", func(t *testing.T) {
		joinAt := botT0.Add(4 * time.Minute)
		ev := botCalEvent("ev1", joinAt.Add(time.Minute), joinAt.Add(31*time.Minute)) // moved a minute later after its bot was made
		ev.Joins = 1
		h := newBotHarness(t, ev)
		h.api.bots = append(h.api.bots, &bot{ID: "bot_1", State: stateScheduled, EventID: "ev1", Nonce: "nonce-1", JoinAt: joinAt,
			Events: []botEvent{{Type: "join_requested", At: botT0.Add(-time.Minute)}}})
		h.start()
		h.linkUp(botPiHello(botTexts()))
		// A loss 3 minutes before Attendee's join_at is outside the window.
		h.advanceTo(joinAt.Add(-3 * time.Minute))
		h.linkDown()
		h.advance(30 * time.Second)
		lostNotRemoved(t, h, "with the link down from 3 minutes to 2 minutes 30 s before the join_at")
		h.linkUp(botPiHello(botTexts()))
		h.advanceTo(joinAt.Add(-50 * time.Second))
		lostNotRemoved(t, h, "while the link was up")
		h.linkDown()
		h.advance(time.Second)
		lostRemoved(t, h, "bot_1")
		if n := len(h.api.callsOf("CreateBot")); n != 0 {
			t.Fatalf("bots made beside the adopted one = %d, want none", n)
		}
	})
	t.Run("a bot in the call (control)", func(t *testing.T) {
		h, id := joinOneBot(t)
		h.inCall()
		h.linkDown()
		h.advance(30 * time.Second)
		lostNotRemoved(t, h, "for the bot in the call "+id+" after the link went down")
	})
}

// A link that drops 4 minutes before a pending bot's join_at and is back 2
// minutes before it never reached the bot's window: the bridge removes
// nothing, the event's count of bots stays, and the same bot joins.
func TestALinkBlipBeforeThePendingBotsWindowKeepsTheBot(t *testing.T) {
	h, id, joinAt := lostPendingBot(t)
	h.linkDown()
	h.advanceTo(joinAt.Add(-2 * time.Minute))
	h.linkUp(botPiHello(botTexts()))
	h.advanceTo(joinAt.Add(10 * time.Second))
	lostNotRemoved(t, h, "after a link down from 4 to 2 minutes before the join_at")
	if joins := h.cal.event("ev1").Joins; joins != 1 {
		t.Fatalf("the event's bots = %d, want the first alone", joins)
	}
	if got := h.inCall(); got != id {
		t.Fatalf("the bot in the call = %s, want the scheduled one, %s", got, id)
	}
	if n := len(h.api.callsOf("CreateBot")); n != 1 {
		t.Fatalf("bots made = %d, want the first alone", n)
	}
}

// A restarted bridge does not know the link is down before its first dial
// has ended: the dial's ID token, TLS handshake and the Pi's hello take a few
// round trips, and longer at a cold start. A tick before then counts no link
// down, so it removes no bot Attendee holds for a join_at within 60 s, and
// the link that comes up keeps the bot. Control: once a first dial the Pi
// refused has ended, the next tick removes the bot.
func TestARestartedBridgeCountsNoLinkDownBeforeItsFirstDialEnds(t *testing.T) {
	joinAt := botT0.Add(30 * time.Second)
	restarted := func(t *testing.T) *linkBridge {
		t.Helper()
		ev := botCalEvent("ev1", joinAt, joinAt.Add(30*time.Minute))
		ev.Joins = 1
		r := newLinkBridge(t, linkPiHello(call.BuildRelease, 1), ev)
		r.api.bots = append(r.api.bots, &bot{ID: "bot_1", State: stateScheduled, EventID: "ev1", Nonce: "nonce-1", JoinAt: joinAt,
			Events: []botEvent{{Type: "join_requested", At: botT0.Add(-time.Minute)}}})
		return r
	}
	cancelled := func(r *linkBridge) bool {
		return slices.ContainsFunc(r.logs.messages(t), func(m string) bool { return strings.HasPrefix(m, "BOT-CANCEL") })
	}
	t.Run("the first dial waits on a slow metadata server", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := restarted(t)
			release := r.md.hold(t)
			r.run(t)
			clockWaitFor(t, func() bool { return len(r.md.requests()) == 1 }, "the first dial's token request")
			for range 3 {
				r.clk.BlockUntil(t, 1)
				r.clk.Advance(time.Second)
			}
			r.clk.BlockUntil(t, 1) // the third tick ran
			if removed := r.api.callsOf("Remove"); len(removed) != 0 || cancelled(r) {
				t.Fatalf("3 ticks after the restart, its first dial not ended: Remove calls %+v, BOT-CANCEL %v; want none: the link is not known down",
					removed, cancelled(r))
			}
			release()
			clockWaitFor(t, r.link.Up, "the link up")
			for range 3 {
				r.clk.BlockUntil(t, 1)
				r.clk.Advance(time.Second)
			}
			r.clk.BlockUntil(t, 1)
			if removed := r.api.callsOf("Remove"); len(removed) != 0 || cancelled(r) {
				t.Fatalf("with the link up: Remove calls %+v, BOT-CANCEL %v; want none", removed, cancelled(r))
			}
		})
	})
	t.Run("the first dial refused (control)", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := restarted(t)
			r.pi.setRefuse(http.StatusServiceUnavailable)
			r.run(t)
			clockWaitFor(t, func() bool {
				return slices.ContainsFunc(r.logs.messages(t), func(m string) bool { return strings.HasPrefix(m, "LINK-DIAL-FAILED") })
			}, "the first dial's failure")
			r.clk.BlockUntil(t, 2) // the loop's tick and the next dial
			r.clk.Advance(time.Second)
			clockWaitFor(t, func() bool { return len(r.api.callsOf("Remove")) == 1 }, "the bot's removal")
			if !cancelled(r) {
				t.Fatal("no BOT-CANCEL line for the removal")
			}
		})
	})
}
