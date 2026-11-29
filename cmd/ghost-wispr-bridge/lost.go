package main

import (
	"context"
	"fmt"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/calendar"
	"github.com/sjawhar/ghost-wispr/internal/call"
)

// linkLostAfter is how long the call's bot stays with the link down (spec,
// Limits, "A lost Pi"): long enough for a Wi-Fi loss or a service restart,
// short enough that a bot named "recording", which can neither record nor
// carry the office, does not stay.
const linkLostAfter = 2 * time.Minute

// pendingRemoveLead is how long before its join_at a bot still scheduled
// is removed when the link is down. Attendee launches a signed-in bot 25 s
// before its join_at (spec, "The bot's settings"), so 60 s leaves 35 s for
// the removal. A link that is back before then keeps the bot, and the
// event's count of bots with it.
const pendingRemoveLead = 60 * time.Second

// linkAlive: a link is open, its hello came, and it shares a link version
// with the bridge. Unlike linkReady it does not wait for the bridge's
// answer to the hello, which may still wait on Recv: a link that is back
// is not down.
func (b *bridge) linkAlive() bool {
	if b.link == nil || !b.link.Up() {
		return false
	}
	_, ok := call.Choose(call.Accepted, b.link.Hello().LinkVersions)
	return ok
}

// watchLink acts, once a tick, on a link that is down. A bot still
// scheduled for its join_at would join a call the office cannot reach: when
// the link is down at a tick within pendingRemoveLead of its join_at, it is
// removed, through cancel (DELETE /api/v1/bots/{id}, departBot), and its
// end decides nothing; earlier, it is left as it is, and so is the event's
// count of bots. A scheduled bot with no join_at known is removed at once.
// After linkLostAfter with the link down, the call's bot, once launched,
// gets the lost notice when it was admitted, then leaves for a lost link.
// In both cases the next bot comes from a pass once the link is back (R14).
// A link that dials the Pi itself is not down before its first dial has
// ended: a bridge just started, which may find such a bot at Attendee,
// does not know yet.
func (b *bridge) watchLink(ctx context.Context, now time.Time) {
	if b.linkAlive() {
		b.linkDownAt = time.Time{}
		return
	}
	if r, ok := b.link.(linkRunner); ok && !r.dialed() {
		return
	}
	if b.linkDownAt.IsZero() {
		b.linkDownAt = now
	}
	lb := b.bot
	if lb == nil || lb.leaving || lb.cancelled || lb.leaveKind != 0 {
		return
	}
	if lb.state == stateScheduled && lb.admitted.IsZero() {
		if !lb.joinAt.IsZero() && now.Before(lb.joinAt.Add(-pendingRemoveLead)) {
			return
		}
		lb.cancelled = true
		b.log.Info(fmt.Sprintf("BOT-CANCEL bot=%s event=%s reason=link_down", lb.id, lb.event.ID))
		b.cancel(ctx, lb)
		return
	}
	if now.Sub(b.linkDownAt) < linkLostAfter {
		return
	}
	b.log.Warn("LINK-LOST bot=" + lb.id)
	if texts := b.texts(); texts != nil && !lb.admitted.IsZero() {
		b.post(ctx, lb, texts.Lost, "lost")
	}
	b.leave(ctx, calendar.EndLinkLost)
}
