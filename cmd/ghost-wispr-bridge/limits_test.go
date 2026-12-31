package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/calendar"
)

// silentCalendar answers no call: each ends with its context.
type silentCalendar struct{}

func (silentCalendar) Events(ctx context.Context, _, _ time.Time) ([]calendar.Event, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (silentCalendar) MarkDone(ctx context.Context, _ string) error {
	<-ctx.Done()
	return ctx.Err()
}

func (silentCalendar) AddJoin(ctx context.Context, _ string) (int, error) {
	<-ctx.Done()
	return 0, ctx.Err()
}

func (silentCalendar) SetPending(ctx context.Context, _ string, _ calendar.Pending) error {
	<-ctx.Done()
	return ctx.Err()
}

// TestEachCallOfTheBridgeEndsAtItsLimit holds that a call that Attendee or the
// calendar never answers ends after 10 s when it runs beside the loop or
// before a bot is in the call (callLimit), and after 5 s when the loop waits
// for it while a bot is in the call (loopCallLimit), no more and no less. The
// leave after a failed chat check has what is left of its 10 s (chatLeaveWithin).
func TestEachCallOfTheBridgeEndsAtItsLimit(t *testing.T) {
	const attendee, theCalendar = "Attendee", "the calendar"
	for _, tc := range []struct {
		name   string
		silent string
		limit  time.Duration
		do     func(ctx context.Context, b *bridge)
		line   string
	}{
		{"the list of bots at a start", attendee, 10 * time.Second,
			func(ctx context.Context, b *bridge) { b.restore(ctx) }, "RESTART-READ-FAILED"},
		{"the read of the calendar at a start", theCalendar, 10 * time.Second,
			func(ctx context.Context, b *bridge) { b.restore(ctx) }, "RESTART-READ-FAILED"},
		{"the read of the calendar in a pass", theCalendar, 10 * time.Second,
			func(ctx context.Context, b *bridge) { b.joinPass(ctx) }, "JOIN-READ-FAILED"},
		{"the count of a join", theCalendar, 10 * time.Second,
			func(ctx context.Context, b *bridge) { b.createBot(ctx, &b.bot.event, botTexts(), b.clock.Now()) }, "JOIN-COUNT-FAILED event=ev1"},
		{"the making of a bot", attendee, 10 * time.Second,
			func(ctx context.Context, b *bridge) { b.createBot(ctx, &b.bot.event, botTexts(), b.clock.Now()) }, "BOT-CREATE-FAILED event=ev1"},
		{"the list of bots after a bot that may have been made", attendee, 10 * time.Second,
			func(ctx context.Context, b *bridge) {
				b.attempt = &createAttempt{event: b.bot.event, nonce: "nonce-2", joins: 2, at: b.clock.Now()}
				b.resolveAttempt(ctx)
			}, "BOT-CREATE-UNRESOLVED event=ev1"},
		{"the read of a bot", attendee, 10 * time.Second,
			func(ctx context.Context, b *bridge) { b.poll(ctx, b.bot, b.clock.Now()) }, "BOT-READ-FAILED bot=bot_1"},
		{"the leave of a second bot", attendee, 10 * time.Second,
			func(ctx context.Context, b *bridge) {
				b.addExtra(ctx, newLiveBot("bot_2", "nonce-2", &b.bot.event, b.clock.Now()))
			}, "LEAVE-FAILED bot=bot_2"},
		{"the read of a found bot's roster", attendee, 10 * time.Second,
			func(ctx context.Context, b *bridge) { b.bot.needRoster = true; b.readAdopted(ctx, b.bot) }, "ROSTER-READ-FAILED bot=bot_1"},
		{"the read of a found bot's chat", attendee, 10 * time.Second,
			func(ctx context.Context, b *bridge) { b.bot.needChat = true; b.readAdopted(ctx, b.bot) }, "CHAT-READ-FAILED bot=bot_1"},
		{"the write of what an event owes", theCalendar, 10 * time.Second,
			func(ctx context.Context, b *bridge) { b.writePending(ctx, "ev1", calendar.Pending{Busy: true}) }, "PENDING-WRITE-FAILED event=ev1"},
		{"the write of an event's done mark", theCalendar, 10 * time.Second,
			func(ctx context.Context, b *bridge) { b.writeDone(ctx, "ev1") }, "MARK-DONE-FAILED event=ev1"},
		{"a post in the chat", attendee, 5 * time.Second,
			func(ctx context.Context, b *bridge) { b.post(ctx, b.bot, botTexts().Lost, "lost") }, "CHAT-POST-FAILED"},
		{"the leave of the call's bot", attendee, 5 * time.Second,
			func(ctx context.Context, b *bridge) { b.leave(ctx, calendar.EndLeaveRule) }, "LEAVE-FAILED bot=bot_1"},
		{"the leave 8 s after a chat check that failed", attendee, 2 * time.Second,
			func(ctx context.Context, b *bridge) {
				b.bot.admitted = b.clock.Now().Add(-38 * time.Second)
				b.leave(ctx, calendar.EndChatCheckFailed)
			}, "LEAVE-FAILED bot=bot_1"},
		{"the removal of a scheduled bot whose event is gone", attendee, 5 * time.Second,
			func(ctx context.Context, b *bridge) {
				b.bot.state, b.bot.admitted = stateScheduled, time.Time{}
				b.cancel(ctx, b.bot)
			}, "CANCEL-FAILED bot=bot_1"},
	} {
		runInBubble(t, tc.name, func(t *testing.T) {
			h, _ := joinOneBot(t)
			h.inCall()
			if tc.silent == attendee {
				c := newAttendeeClient("http://attendee.invalid", attendeeTestKey)
				c.http.Transport = watchRoundTrip(noAnswer)
				h.b.api = c
			} else {
				h.b.cal = silentCalendar{}
			}
			clockLimit(t, tc.limit, func(ctx context.Context) error {
				tc.do(ctx, h.b)
				h.settle()
				if n := botFailureLines(t, h, tc.line); n != 1 {
					t.Errorf("%s lines = %d, want 1; log %q", tc.line, n, h.logs.messages(t))
				}
				return errors.New(tc.silent + " did not answer")
			})
		})
	}
}

// TestALeaveWaits10sForItsReason holds that a leave whose reason the calendar
// does not take goes 10 s after the bridge first asked it, no sooner and no
// later (leaveRecordWait): until then each tick writes the reason again, so
// that a restarted bridge knows why the bot left.
func TestALeaveWaits10sForItsReason(t *testing.T) {
	bubble(t, func(t *testing.T) {
		h, _ := joinOneBot(t)
		h.inCall()
		h.b.cal = silentCalendar{}
		asked := h.clk.Now()
		h.b.leave(t.Context(), calendar.EndSocketFailed)
		h.advance(time.Minute)
		leaves := h.api.callsOf("Leave")
		if len(leaves) != 1 || leaves[0].At.Sub(asked) != 10*time.Second {
			t.Fatalf("Leave calls %+v, want one 10 s after %v", leaves, asked)
		}
		if n := botFailureLines(t, h, "LEAVE-UNRECORDED bot=bot_1"); n != 1 {
			t.Fatalf("LEAVE-UNRECORDED lines = %d, want 1", n)
		}
	})
}
