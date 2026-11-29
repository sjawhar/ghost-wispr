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
// scheduled for its join_at would join a call the office cannot reach: it
// is removed at once, through cancel (DELETE /api/v1/bots/{id}, departBot),
// and its end decides nothing. After linkLostAfter with the link down, the
// call's bot gets the lost notice when it was admitted, then leaves for a
// lost link. In both cases the next bot comes from a pass once the link is
// back (R14).
func (b *bridge) watchLink(ctx context.Context, now time.Time) {
	if b.linkAlive() {
		b.linkDownAt = time.Time{}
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
