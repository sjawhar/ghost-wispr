package main

import (
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/calendar"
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

// R14: a bot made with a join_at still ahead would join a call the office
// cannot reach. When the link goes down before its join_at, the bridge
// removes it (DELETE /api/v1/bots/{id}, departBot's path), its end deciding
// nothing, and a new bot comes once the link is back. Control: a bot already
// in the call stays through the same loss.
func TestAPendingBotIsRemovedWhenTheLinkGoesDownBeforeItsJoinAt(t *testing.T) {
	t.Run("a bot scheduled for its join_at", func(t *testing.T) {
		start := botT0.Add(4 * time.Minute)
		h := newBotHarness(t, botCalEvent("ev1", start, start.Add(30*time.Minute)))
		h.start()
		h.linkUp(botPiHello(botTexts()))
		created := h.api.createdSettings()
		if len(created) != 1 || !created[0].JoinAt.Equal(start) {
			t.Fatalf("bots made = %+v, want one with its join_at at the start", created)
		}
		id := h.api.callsOf("CreateBot")[0].ID

		h.linkDown()
		h.advance(time.Second)
		if removes := h.api.callsOf("Remove"); len(removes) != 1 || removes[0].ID != id {
			t.Fatalf("removals after the link went down = %+v, want one of %s", removes, id)
		}
		if n := len(h.api.callsOf("Leave")); n != 0 {
			t.Fatalf("Leave calls = %d, want the removal alone", n)
		}
		h.advance(time.Minute)
		if n := len(h.api.callsOf("CreateBot")); n != 1 {
			t.Fatalf("bots made while the link is down = %d, want the removed one alone", n)
		}
		if h.cal.event("ev1").Done {
			t.Fatal("the event is done after its bot was removed for the link")
		}

		h.linkUp(botPiHello(botTexts()))
		created = h.api.createdSettings()
		if len(created) != 2 || !created[1].JoinAt.Equal(start) {
			t.Fatalf("bots made at the link's return = %+v, want a second with its join_at at the start", created)
		}
	})
	t.Run("a bot in the call (control)", func(t *testing.T) {
		h, id := joinOneBot(t)
		h.inCall()
		h.linkDown()
		h.advance(30 * time.Second)
		for _, op := range []string{"Remove", "RemoveRefused", "Leave"} {
			if calls := h.api.callsOf(op); len(calls) != 0 {
				t.Fatalf("%s calls for the bot in the call %s after the link went down = %+v, want none", op, id, calls)
			}
		}
	})
}
