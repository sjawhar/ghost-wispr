package nativeclient

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/sjawhar/envoy/listenerwire/native"
)

type call struct {
	verb  string
	key   string
	body  func() ([]byte, error)
	read  func(raw []byte) (verdict, error)
	react func(result string, now time.Time)

	link   *link
	epoch  uint64
	rights uint64
	went   time.Time
	at     time.Time
	stale  bool
	over   bool
	tries  int
	open   uint64

	cancel context.CancelFunc
}

func (c *call) stop() {
	if c.cancel != nil {
		c.cancel()
	}
	c.open, c.cancel = 0, nil
}

func (h *holder) calls() (all []*call) {
	for _, c := range []*call{h.reading, h.oldRead} {
		if c != nil {
			all = append(all, c)
		}
	}
	if h.lease.epoch() != 0 && !h.lease.isRefused() {
		for _, id := range slices.Sorted(maps.Keys(h.ends)) {
			all = append(all, h.ends[id])
		}
	}
	return all
}

func (h *holder) due(c *call) time.Time {
	at := c.at
	switch {
	case c.stale && c.open != 0:
		return c.went.Add(h.s.times.Repeat)
	case c.stale:
		return time.Time{}
	case c.link != h.link, c.epoch != h.lease.epoch():
		at = time.Time{}
	}
	return later(at, h.pauses[c.key])
}

func (h *holder) pause(key string, until, now time.Time) {
	maps.DeleteFunc(h.pauses, func(_ string, at time.Time) bool { return !at.After(now) })
	h.pauses[key] = later(h.pauses[key], until)
}

func (h *holder) send(c *call, now time.Time) {
	if h.due(c).After(now) {
		return
	}
	if c.open != 0 {
		h.noteNone(c.verb, c.key, now)
	}
	c.stop()
	if c.stale {
		h.forget(c)
		return
	}
	epoch := h.lease.epoch()
	if c.epoch != 0 && c.epoch != epoch {
		h.endSilence(c.key, now)
	}
	h.noteTry(c.key, now)
	c.went, c.link, c.epoch, c.rights = now, h.link, epoch, h.lease.rightsNumber()
	if c == h.reading {
		h.pushedNow, h.readAt = false, now
	}
	c.tries++
	wait := h.s.spread(doubled(h.s.times.Repeat, c.tries-1, h.s.times.RepeatMost*4/5))
	c.at = now.Add(wait)
	body, err := c.body()
	if err != nil {
		h.log().Error("a role call cannot be written", "call", c.verb, "error", err)
		return
	}
	pending, err := h.link.call(c.verb, body)
	if errors.Is(err, errOver) {
		return
	}
	if err != nil {
		h.log().Warn("a role call cannot be sent", "call", c.verb, "error", err)
		return
	}
	h.tries++
	c.open = h.tries
	number, over := c.open, h.link
	ctx, cancel := h.s.clock.WithTimeout(h.s.ctx, wait)
	c.cancel = cancel
	h.s.work.Go(func() {
		defer cancel()
		raw, err := pending.Answer(ctx)
		h.post(func() { h.answered(c, number, over, raw, err) })
	})
}

func (h *holder) forget(c *call) {
	switch c {
	case h.reading:
		h.reading = nil
	case h.oldRead:
		h.oldRead = nil
	}
	h.wake()
}

func (h *holder) answered(c *call, number uint64, over *link, raw []byte, err error) {
	now := h.now()
	switch {
	case c.open != number || over != h.link:
		return
	case over.replaced():
		if v, err := c.read(raw); err == nil && c.verb == native.RoleCallVerbCatchup {
			h.endsUnder(c, v.result, now)
		}
		return
	}
	c.open = 0
	h.noteNone(c.verb, c.key, now)
	if err != nil {
		return
	}
	v, err := c.read(raw)
	if err != nil {
		h.lastCall.answer = "unreadable"
		return
	}
	h.noteAnswer(c.key, v.result, now)
	if v.result == native.RoleEndResultUnavailable {
		if c.over {
			c.stop()
			h.forget(c)
			return
		}
		c.tries = 0
		c.at = now.Add(max(h.s.times.PauseLeast, namedWait(v.wait, h.s.spread)))
		h.pause(c.key, c.at, now)
		return
	}
	c.stop()
	c.tries = 0
	c.react(v.result, now)
}

func (h *holder) endsUnder(c *call, result string, now time.Time) {
	if result == native.RoleEndResultSuperseded || result == native.RoleEndResultClaimAgain {
		h.takes(h.lease.mailEnds(leaseMailEnd{
			epoch: c.epoch, rights: c.rights, result: result, isPage: c.verb == native.RoleCallVerbCatchup,
		}, now), now)
	}
}

func doubled(least time.Duration, n int, most time.Duration) time.Duration {
	return min(least<<min(n, 16), most)
}

func (h *holder) under(epoch uint64) native.HeldRole {
	return native.HeldRole{Role: h.role.Name, Project: h.role.Project, HolderEpoch: epoch}
}

func (h *holder) newRead(now time.Time) *call {
	after, anew := h.next, false
	if h.fromStart {
		after, anew = 0, h.anewAsked
		h.startedAt = now
	}
	h.readWanted, h.fromStart = false, false
	clear(h.doneSince)
	var page native.RoleCatchupAnswer
	c := &call{
		verb: native.RoleCallVerbCatchup, key: native.RoleCallVerbCatchup,
		body: func() ([]byte, error) {
			return native.EncodeRoleCatchupRequest(native.RoleCatchupRequest{HeldRole: h.under(h.lease.epoch()), After: after})
		},
		read: func(raw []byte) (v verdict, err error) {
			v, page, err = afterCatchup(raw, after)
			return v, err
		},
	}
	c.react = func(result string, now time.Time) {
		h.forget(c)
		switch result {
		case native.RoleCatchupResultPage:
			isNew := page.GapAt != 0 && !c.over && h.showsGap(page.GapAt)
			if isNew {
				h.row.owes(Item{Role: h.role, Gap: time.UnixMilli(int64(page.GapAt))}, after)
			}
			if isNew && !c.stale {
				h.row.numbersAnew()
				if after != 0 {
					h.dropsPage(now)
					return
				}
			}
			if !c.stale {
				h.page(page, after, anew)
			}
		case native.RoleCatchupResultNotAllowed:
			h.takes(h.lease.isNotAllowed(c.rights, now), now)
		default:
			h.endsUnder(c, result, now)
		}
	}
	return c
}

const mostShownGaps = 8

func (h *holder) showsGap(at uint64) (isNew bool) {
	i := slices.Index(h.shownGaps, at)
	if isNew = i < 0; !isNew {
		h.shownGaps = slices.Delete(h.shownGaps, i, i+1)
	}
	h.shownGaps = append(h.shownGaps[max(0, len(h.shownGaps)+1-mostShownGaps):], at)
	return isNew
}

func (h *holder) newEnd(id string, seq uint64, reason *native.DeadLetterReason) *call {
	receipt := func() native.RoleReceiptRequest {
		return native.RoleReceiptRequest{HeldRole: h.under(h.lease.epoch()), Copy: id, Seq: seq}
	}
	c := &call{
		verb: native.RoleCallVerbReceipt,
		body: func() ([]byte, error) { return native.EncodeRoleReceiptRequest(receipt()) },
		read: afterEnd,
	}
	if reason != nil {
		c.verb = native.RoleCallVerbRefuse
		c.body = func() ([]byte, error) {
			return native.EncodeRoleRefuseRequest(native.RoleRefuseRequest{RoleReceiptRequest: receipt(), Reason: *reason})
		}
	}
	c.key = c.verb + id
	c.react = func(result string, now time.Time) {
		if result != native.RoleEndResultDone {
			h.endsUnder(c, result, now)
			return
		}
		delete(h.ends, id)
		if h.reading != nil {
			h.doneSince[id] = true
		}
	}
	return c
}
