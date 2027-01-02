package nativeclient

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/sjawhar/envoy/clock"
	"github.com/sjawhar/envoy/listenerwire"
	"github.com/sjawhar/envoy/listenerwire/native"
)

const (
	unreadableBody = "unreadable"
	hostRefused    = "host_refused"
)

type holder struct {
	s    *Session
	role Role
	row  *row

	mu     sync.Mutex
	inbox  []func()
	awake  chan struct{}
	status RoleStatus

	lease lease
	asked map[uint64]context.CancelFunc
	named *native.RoleLeaseHolder

	link    *link
	offline time.Time
	wished  time.Time

	owes      bool
	releaseBy time.Time
	releaseOf uint64
	endUntil  time.Time

	tries    uint64
	reading  *call
	oldRead  *call
	ends     map[string]*call
	pauses   map[string]time.Time
	silences map[string]silence

	readWanted bool
	fromStart  bool
	more       bool
	pushedOn   bool
	pushedNow  bool
	anewAsked  bool
	next       uint64
	startedAt  time.Time
	readAt     time.Time
	doneSince  map[string]bool
	newer      map[string]bool
	shownGaps  []uint64
	drops      int

	unheardAt time.Time
	isActive  bool
	anewAt    time.Time

	movedAt  time.Time
	lastCall lastCall
	still    stillness
}

type lastCall struct {
	verb, answer string
	at           time.Time
}

func newHolder(s *Session, role Role) *holder {
	h := &holder{
		s: s, role: role, awake: make(chan struct{}, 1), asked: map[uint64]context.CancelFunc{}, ends: map[string]*call{},
		pauses: map[string]time.Time{}, silences: map[string]silence{},
		doneSince: map[string]bool{}, newer: map[string]bool{},
		lease: newLease(s.cfg.Session, s.cfg.ClientInstanceID, s.cfg.PreviousSession, s.times),
	}
	h.row = newRow(s.cfg.Host, s.clock, s.times.PutOff, h.wake, func(gap time.Time) {
		h.post(func() {
			h.log().Error("the host refuses a gap, which comes again and holds back the mail behind it until the host has saved it", "gap", gap)
		})
	}, func(c *Copy) bool {
		if c.Repeat || mailModeAllowed(c.Envelope.Payload, s.capabilities()) {
			return true
		}
		h.post(func() {
			h.log().Warn("a message asks for a delivery mode that the session does not show, and is refused", "copy", c.ID)
		})
		return false
	})
	h.offline = h.now()
	h.status = RoleStatus{Role: role, Reason: ReasonNotHeld, Since: h.offline}
	return h
}

func (h *holder) now() time.Time { return h.s.clock.Now() }

func (h *holder) log() *slog.Logger {
	return h.s.log.With("role", h.role.String(), "epoch", h.lease.epoch())
}

func (h *holder) wake() {
	select {
	case h.awake <- struct{}{}:
	default:
	}
}

func (h *holder) post(do func()) {
	h.mu.Lock()
	h.inbox = append(h.inbox, do)
	h.mu.Unlock()
	h.wake()
}

func (h *holder) posted() []func() {
	h.mu.Lock()
	defer h.mu.Unlock()
	all := h.inbox
	h.inbox = nil
	return all
}

func (h *holder) run() {
	var timer clock.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
		h.stopCalls()
	}()
	for h.s.ctx.Err() == nil {
		for _, do := range h.posted() {
			do()
		}
		next := h.step()
		if timer != nil {
			timer.Stop()
		}
		var due <-chan time.Time
		if !next.IsZero() {
			timer = h.s.clock.NewTimerAt(next)
			due = timer.C()
		}
		select {
		case <-h.awake:
		case <-due:
		case <-h.s.ctx.Done():
		}
	}
}

func (h *holder) step() (next time.Time) {
	now := h.now()
	h.takeAnswers(now)
	h.takes(h.lease.waited(now), now)
	due := h.asks(now)
	unpushed := h.unpushedAt()
	if !unpushed.IsZero() && !unpushed.After(now) {
		h.readOn(now, true)
		unpushed = time.Time{}
	}
	if h.link != nil {
		if h.reading == nil && h.mayRead() {
			h.stopOldRead()
			h.reading = h.newRead(now)
		}
		for _, c := range h.calls() {
			h.send(c, now)
		}
	}
	h.watch(now, due.next)
	if h.isDone(now) {
		h.s.roleEnded(h)
	}

	sooner := func(at time.Time) {
		if !at.IsZero() && (next.IsZero() || at.Before(next)) {
			next = at
		}
	}
	sooner(due.at)
	sooner(h.still.next)
	sooner(unpushed)
	if h.link != nil {
		for _, c := range h.calls() {
			sooner(h.due(c))
		}
	}
	return next
}

func (h *holder) asks(now time.Time) leaseDue {
	for {
		due := h.lease.next(now, h.mail())
		for number, stop := range h.asked {
			if !slices.Contains(due.await, number) {
				stop()
				delete(h.asked, number)
			}
		}
		if due.call.verb == "" || !h.ask(due.call, now) {
			return due
		}
	}
}

func (h *holder) mail() leaseMail {
	return leaseMail{owed: len(h.ends) > 0, open: h.row.busy(), by: h.releaseBy, of: h.releaseOf}
}

func (h *holder) isBusy(now time.Time, verbs ...string) bool {
	return slices.ContainsFunc(h.lease.turns(now, h.mail()), func(turn leaseTurn) bool {
		return turn.is && (len(verbs) == 0 || slices.Contains(verbs, turn.call.verb))
	})
}

func (h *holder) isEnding() bool { return h.lease.ending.order != 0 }

func (h *holder) isDone(now time.Time) bool {
	return h.isEnding() && !h.row.busy() && (len(h.ends) == 0 || h.lease.epoch() == 0) && !h.isBusy(now)
}

func (h *holder) ask(due leaseCall, now time.Time) (went bool) {
	body, err := h.write(due)
	var pending Pending
	if err == nil {
		pending, err = h.link.call(due.verb, body)
	}
	if errors.Is(err, errOver) {
		return false
	}
	if t := h.lease.latest(due.verb); t != nil && t.isOpen() {
		h.noteNone(due.verb, due.verb, now)
	}
	h.noteTry(due.verb, now)
	part := rand.Uint32N(leaseWhole + 1)
	if err != nil {
		h.log().Warn("a role call cannot be sent", "call", due.verb, "error", err)
		h.lease.unsent(due, part, now)
		return true
	}
	number, over := h.lease.sent(due, part, now), h.link
	ctx, cancel := context.WithCancel(h.s.ctx)
	h.asked[number] = cancel
	h.s.work.Go(func() {
		defer cancel()
		raw, err := pending.Answer(ctx)
		h.post(func() { h.hears(number, due.verb, over, raw, err) })
	})
	return true
}

func (h *holder) write(due leaseCall) ([]byte, error) {
	switch due.verb {
	case native.RoleCallVerbClaim:
		var seen *uint64
		if due.seen != 0 {
			seen = &due.seen
		}
		return native.EncodeRoleClaimRequest(native.RoleClaimRequest{
			Role: h.role.Name, Project: h.role.Project, ClientInstanceID: h.s.cfg.ClientInstanceID,
			Mode: due.mode, IfEpoch: seen, PreviousSessionID: due.previous,
		})
	case native.RoleCallVerbRelease:
		return native.EncodeRoleReleaseRequest(native.RoleReleaseRequest{HeldRole: h.under(due.epoch), Mode: due.mode})
	}
	return native.EncodeRoleLeaseReadRequest(native.RoleLeaseReadRequest{Role: h.role.Name, Project: h.role.Project})
}

func readLease(verb string, raw []byte) (leaseAnswer, *native.RoleLeaseHolder, error) {
	switch verb {
	case native.RoleCallVerbClaim:
		a, err := native.DecodeRoleClaimAnswer(raw)
		return claimAnswerOf(a), a.Holder, err
	case native.RoleCallVerbRead:
		a, err := native.DecodeRoleLeaseRead(raw)
		return readAnswerOf(a), a.Holder, err
	}
	a, err := native.DecodeRoleEndAnswer(raw)
	return endAnswerOf(a), nil, err
}

func (h *holder) hears(number uint64, verb string, over *link, raw []byte, err error) {
	if h.asked[number] == nil || over != h.link || over.replaced() {
		return
	}
	delete(h.asked, number)
	now := h.now()
	h.noteNone(verb, verb, now)
	if err != nil {
		return
	}
	answer, named, err := readLease(verb, raw)
	if err != nil {
		h.lastCall.answer = "unreadable"
		return
	}
	h.noteAnswer(verb, answer.result, now)
	out := h.lease.answered(number, answer, now)
	if answer.result == native.RoleClaimResultRefused && h.lease.epoch() == 0 {
		h.endSilence(native.RoleCallVerbCatchup, now)
	}
	if holderOf(named) == h.lease.known.holder {
		h.named = named
	}
	h.takes(out, now)
	if h.isUnheld() && (answer.isDefinite() && h.lease.isStillPending() || h.unheardAt.IsZero() && len(out.words) == 0) {
		h.unheardAt = now
	}
}

func (h *holder) takes(out leaseOut, now time.Time) {
	switch out.mail {
	case leaseHold:
		h.suspend(false)
		h.flow()
	case leaseSuspend:
		h.suspend(out.epoch != 0)
	case leaseLeave:
		h.leave(out.epoch != 0 && !h.lease.isRefused())
		if h.isEnding() && h.releaseOf != out.epoch {
			h.letsWait(now)
		}
	case leaseDrop:
		h.leave(false)
		for _, c := range h.ends {
			c.stop()
			delete(h.silences, c.key)
		}
		clear(h.ends)
	}
	if out.mail != leaseNoStep {
		h.owes = out.mail != leaseDrop && (h.owes || out.epoch != 0)
	}
	if len(out.words) > 0 || !h.isUnheld() {
		h.unheardAt = time.Time{}
	}
	isLost := slices.ContainsFunc(out.words, func(n leaseNotice) bool { return n.kind == heardLost })
	h.endSilences(isLost, now)
	if len(out.words) > 0 {
		due := h.lease.next(now, h.mail()).next
		h.report(now, h.longest(now, due), due, h.row.oldest())
	}
	for _, n := range out.words {
		h.tell(n)
	}
	h.endStill(isLost, now)
}

func (h *holder) tell(n leaseNotice) {
	w := Word{Role: h.role}
	switch n.kind {
	case heardHeld:
		w.Kind = WordHeld
	case heardPending:
		if w.Kind = WordPending; n.holder.session != h.lease.me.session && n.holder.session != "" {
			w.Holder = h.named
		}
	case heardNotAllowed:
		w.Kind, w.Reason = WordNotAllowed, "the session's rights do not reach the role's project"
	default:
		if w.Kind = WordLost; n.holder.session != "" {
			w.Holder = h.named
		}
	}
	h.row.say(w)
}

func (h *holder) isReading() bool { return h.lease.given.step == leaseHold }

func (h *holder) mayRead() bool { return h.readWanted && h.isReading() && !h.row.holds() }

func (h *holder) unpushedAt() time.Time {
	if !h.s.unpushed.Load() || !h.isReading() || h.reading != nil || h.readWanted || h.more {
		return time.Time{}
	}
	return h.readAt.Add(h.s.times.Heartbeat)
}

func (h *holder) flow() {
	h.next, h.anewAsked = 0, false
	h.readWanted, h.fromStart = true, true
	h.row.flow()
}

func (h *holder) suspend(goesOn bool) {
	h.row.stop()
	h.stopOldRead()
	if c := h.reading; c != nil {
		if h.reading = nil; goesOn {
			c.stale, c.over, h.oldRead = true, true, c
		} else {
			c.stop()
		}
	}
	h.readWanted, h.fromStart, h.more, h.pushedOn = false, false, false, false
}

func (h *holder) leave(goesOn bool) {
	h.suspend(goesOn)
	h.row.giveUp()
	clear(h.newer)
}

func (h *holder) stopOldRead() {
	if h.oldRead != nil {
		h.oldRead.stop()
		h.oldRead = nil
	}
}

func (h *holder) letsWait(now time.Time) {
	h.releaseBy, h.releaseOf = h.within(now.Add(h.s.times.End), now), h.lease.epoch()
}

func (h *holder) within(by, from time.Time) time.Time {
	if !h.isEnding() {
		return by
	}
	last := h.endUntil.Add(-h.endUntil.Sub(later(h.lease.ending.at, h.lease.link.at)) / 5)
	if half := from.Add(h.endUntil.Sub(from) / 2); half.After(last) {
		last = half
	}
	if by.Before(last) {
		return by
	}
	return last
}

func (h *holder) takeAnswers(now time.Time) {
	answers, anew := h.row.taken()
	for _, a := range answers {
		item := a.entry.item
		switch {
		case item.isGap(), !h.owes:
		case item.Unreadable != nil:
			h.log().Error("a message cannot be read and is refused", "copy", a.entry.id)
			h.end(a.entry.id, a.entry.place.seq, &native.DeadLetterReason{Kind: unreadableBody})
		case a.answer.handled:
			h.end(a.entry.id, a.entry.place.seq, nil)
		default:
			h.end(a.entry.id, a.entry.place.seq, &a.answer.reason)
		}
	}
	if anew && !h.anewAsked && h.isReading() {
		h.anewAsked, h.readWanted, h.fromStart = true, true, true
		if h.reading != nil {
			h.reading.stale = true
		}
	}
}

func (h *holder) end(id string, seq uint64, reason *native.DeadLetterReason) {
	if h.ends[id] == nil {
		h.ends[id] = h.newEnd(id, seq, reason)
	}
}

func (h *holder) dropsPage(now time.Time) {
	h.readWanted, h.fromStart = true, true
	if h.drops++; h.drops > 1 {
		pause := h.s.spread(doubled(h.s.times.Repeat, h.drops-2, h.s.times.RepeatMost*4/5))
		h.pause(native.RoleCallVerbCatchup, now.Add(pause), now)
	}
}

func (h *holder) page(a native.RoleCatchupAnswer, after uint64, anew bool) {
	now := h.now()
	h.takeAnswers(now)
	if h.anewAsked && !anew {
		return
	}
	h.anewAsked = false
	h.next, h.more = max(a.Next, after), a.More
	h.readWanted = h.readWanted || a.More
	if h.pushedOn && !a.More {
		h.pushedOn = false
		h.readOn(now, h.pushedNow)
	}
	var copies []*entry
	for _, c := range a.Copies {
		if h.ends[c.Copy] != nil || h.doneSince[c.Copy] || h.newer[c.Copy] {
			continue
		}
		mailbox, _ := native.RoleMailboxSubject(h.role.Project, h.role.Name)
		var refused *native.AgentInputRefusal
		if _, err := native.ReadOrigin(mailbox, c.OriginSubject, c.OriginProject, h.s.cfg.Session); errors.As(err, &refused) {
			h.end(c.Copy, c.Seq, &native.DeadLetterReason{Kind: native.AgentInputRefused, Case: refused.Case})
			continue
		}
		envelope, err := listenerwire.DecodeEnvelope([]byte(c.Body))
		var newer *listenerwire.UnsupportedEnvelopeFormatError
		switch {
		case errors.As(err, &newer):
			h.newer[c.Copy] = true
			h.log().Warn("a message waits for a newer release", "copy", c.Copy, "format", newer.Format)
			h.row.say(Word{Kind: WordNewerFormat, Role: h.role})
			continue
		case err != nil:
			copies = append(copies, &entry{id: c.Copy, place: place{seq: c.Seq}, item: Item{Role: h.role, Unreadable: &UnreadableMessage{MessageID: c.Copy}}})
			continue
		}
		copies = append(copies, &entry{id: c.Copy, place: place{seq: c.Seq}, item: Item{Role: h.role, Copy: &Copy{
			ID: c.Copy, StoredAt: time.UnixMilli(int64(c.FirstAt)), Repeat: c.Repeat, Digest: c.PublicationDigest,
			OriginSubject: c.OriginSubject, OriginProject: c.OriginProject, Body: c.Body, Envelope: envelope,
		}}})
	}
	reached := h.next
	if !a.More {
		reached = math.MaxUint64
	}
	h.row.add(copies, reached, anew)
	if !a.More {
		h.drops = 0
		h.row.readToTheEnd()
	}
}

func (h *holder) claimed(byForce bool) {
	now := h.now()
	if !h.lease.isWanted() {
		h.wished = now
	}
	h.unheardAt = time.Time{}
	h.takes(h.lease.claim(byForce, now), now)
}

func (h *holder) released(handsBack bool) {
	now := h.now()
	h.letsWait(now)
	h.takes(h.lease.letsGo(handsBack, now), now)
}

func (h *holder) pushed(epoch uint64) {
	switch {
	case !h.isReading() || h.lease.epoch() != epoch:
	case h.reading != nil || h.more:
		h.pushedOn, h.pushedNow = true, true
	default:
		h.readOn(h.now(), true)
	}
}

func (h *holder) readOn(now time.Time, isNew bool) {
	h.fromStart = h.fromStart || now.Sub(h.startedAt) >= h.s.times.ReadAnew
	h.readWanted = h.readWanted || h.fromStart || isNew
}

func (h *holder) beat() {
	now := h.now()
	h.takes(h.lease.beats(now), now)
}

func (h *holder) given(rights bool) {
	if !rights {
		h.offline = time.Time{}
	} else if h.offline.IsZero() {
		h.offline = h.now()
	}
}

func (h *holder) changesRights() {
	now := h.now()
	h.takes(h.lease.changesRights(now), now)
}

func (h *holder) stopCalls() {
	for _, stop := range h.asked {
		stop()
	}
	clear(h.asked)
	for _, c := range slices.Concat([]*call{h.reading, h.oldRead}, slices.Collect(maps.Values(h.ends))) {
		if c != nil {
			c.stop()
		}
	}
}

func (h *holder) disconnected(lasted bool) {
	now := h.now()
	h.link = nil
	if lasted || h.movedAt.After(h.offline) {
		h.offline = now
	}
	h.stopCalls()
	h.suspend(false)
	h.takes(h.lease.disconnects(now), now)
}

func (h *holder) connected(l *link, endsLater time.Time) {
	if l.replaced() {
		return
	}
	now := h.now()
	h.link = l
	h.takeAnswers(now)
	h.takes(h.lease.connects(now), now)
	if !endsLater.IsZero() {
		h.endUntil = endsLater
		h.letsWait(now)
	}
	if h.releaseBy.IsZero() {
		return
	}
	for _, c := range h.ends {
		if !h.due(c).After(now) {
			h.releaseBy = later(h.releaseBy, h.within(now.Add(h.s.times.Repeat), now))
		}
	}
}

func (h *holder) finish(until time.Time, bound time.Duration) {
	now := h.now()
	h.endUntil = until
	out := h.lease.finishes(bound, now)
	if h.releaseBy.IsZero() || h.releaseOf != h.lease.epoch() {
		h.letsWait(now)
	}
	h.releaseBy = h.within(h.releaseBy, now)
	h.takes(out, now)
}
