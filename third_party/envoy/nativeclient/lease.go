package nativeclient

import (
	"slices"
	"time"

	"github.com/sjawhar/envoy/listenerwire/native"
)

const (
	leaseMargin    = 10 * time.Second
	leaseSettles   = 5 * time.Second
	leaseEndRepeat = time.Second
	leaseWhole     = 1_000_000
)

type leaseWho int

const (
	leaseNobody leaseWho = iota
	leaseOurs
	leaseTwin
	leaseLeaving
	leaseOther
	leaseHidden
	leaseUnknown
	leaseAgain
)

func (w leaseWho) isPending() bool { return w == leaseTwin || w == leaseLeaving }

func (w leaseWho) isTaken() bool { return w.isPending() || w == leaseOther || w == leaseHidden }

type leaseHolder struct {
	session, process string
}

type leaseAnswer struct {
	result     string
	reason     string
	epoch      uint64
	holder     leaseHolder
	handedBack bool
	isAway     bool
	wait       time.Duration
}

func holderOf(h *native.RoleLeaseHolder) leaseHolder {
	if h == nil {
		return leaseHolder{}
	}
	return leaseHolder{session: h.Session, process: h.ClientInstanceID}
}

func isAway(h *native.RoleLeaseHolder) bool { return h != nil && h.HolderState != native.HolderLive }

func claimAnswerOf(a native.RoleClaimAnswer) leaseAnswer {
	return leaseAnswer{
		result: a.Result, reason: a.Reason, epoch: a.HolderEpoch, holder: holderOf(a.Holder),
		handedBack: a.Holder != nil && a.Holder.HandedBack, isAway: isAway(a.Holder), wait: waitOf(a.RetryAfterMs).wait,
	}
}

func readAnswerOf(a native.RoleLeaseRead) leaseAnswer {
	return leaseAnswer{
		result: string(a.Result), epoch: a.HolderEpoch, holder: holderOf(a.Holder),
		handedBack: a.Holder != nil && a.Holder.HandedBack, isAway: isAway(a.Holder),
		wait: waitOf(a.RetryAfterMs).wait,
	}
}

func endAnswerOf(a native.RoleEndAnswer) leaseAnswer {
	return leaseAnswer{result: a.Result, wait: waitOf(a.RetryAfterMs).wait}
}

func (a leaseAnswer) isDefinite() bool {
	return a.result != "" && a.result != native.RoleClaimResultUnavailable
}

func (a leaseAnswer) isRefusal() bool { return a.reason == native.RoleClaimRefusalHeldByOther }

func (a leaseAnswer) isBarred() bool {
	return a.reason == native.RoleClaimRefusalNotAllowed || a.result == string(native.LeaseResultNotAllowed)
}

type moment struct {
	order uint64
	at    time.Time
}

func (m moment) newest(n moment) moment {
	if n.order > m.order {
		return n
	}
	return m
}

type leaseWordKind int

const (
	leaseSaidNothing leaseWordKind = iota
	leaseClaims
	leaseForces
	leaseReleases
	leaseHandsBack
)

type leaseWord struct {
	moment
	number uint64
	kind   leaseWordKind
	back   bool
	held   bool
	served moment
	found  leaseFound
	over   moment
	isLost bool
	lost   leaseLoss

	isGranted  bool
	foundNoOne bool
	returned   moment
}

type leaseLoss struct {
	moment
	holder leaseHolder
}

type leaseFound struct {
	moment
	link  uint64
	epoch uint64
}

type leaseHeard int

const (
	heardNothing leaseHeard = iota
	heardHeld
	heardPending
	heardLost
	heardNotAllowed
)

type leaseNotice struct {
	moment
	kind   leaseHeard
	holder leaseHolder
	word   uint64
}

type leaseKnown struct {
	moment
	asked      uint64
	askedAt    time.Time
	epoch      uint64
	isFreed    bool
	who        leaseWho
	holder     leaseHolder
	named      uint64
	call       uint64
	refusal    uint64
	refused    uint64
	isNewcomer bool
	yields     bool
	against    uint64
}

type leaseEnd struct {
	epoch, order uint64
}

type leaseCall struct {
	verb, mode, previous string
	epoch, seen          uint64
	word                 uint64
	cause                uint64
	isSlow               bool
}

type leaseTry struct {
	moment
	number, link, rights uint64
	call                 leaseCall
	part                 uint32
	run                  int
	first                time.Time
	knew, named          uint64
	who                  leaseWho
	holder               leaseHolder
	could                []uint64
	answer               leaseAnswer
	answered             moment
	isFirst              bool
}

func (t *leaseTry) isOpen() bool { return t.answered.order == 0 }

func (t *leaseTry) isBlind() bool {
	return t.call.mode == native.RoleClaimModeHard && t.call.seen == 0
}

func (t *leaseTry) held() uint64 {
	if t.who == leaseOurs {
		return t.knew
	}
	return 0
}

type leaseFollowed struct {
	reason time.Time
	went   moment
	part   uint32
}

type leaseAsked struct {
	went, cause, news, looked uint64
	hasToWait                 bool
}

type leaseFind struct {
	epoch uint64
	could []uint64
}

type leaseWait struct {
	at   time.Time
	wait time.Duration
	part uint32
}

type leaseUnsent struct {
	moment
	link uint64
	run  int
	part uint32
}

type leaseMail struct {
	owed, open bool
	by         time.Time
	of         uint64
}

type leaseMailEnd struct {
	epoch, rights uint64
	result        string
	isPage        bool
}

type leaseStep int

const (
	leaseNoStep leaseStep = iota
	leaseHold
	leaseSuspend
	leaseLeave
	leaseDrop
)

type leaseStance struct {
	step        leaseStep
	epoch, link uint64
}

type leaseOut struct {
	mail  leaseStep
	epoch uint64
	words []leaseNotice
}

type leaseDue struct {
	call     leaseCall
	at, next time.Time
	await    []uint64
}

type lease struct {
	times    Times
	me       leaseHolder
	previous string
	wasHeld  bool

	word     leaseWord
	heard    leaseNotice
	given    leaseStance
	known    leaseKnown
	ends     []leaseEnd
	restored leaseRestored
	released []leaseEnd
	news     moment

	tries     []leaseTry
	numbers   uint64
	orders    uint64
	finds     []leaseFind
	settledBy time.Time
	waits     [3]leaseWait
	unsents   [3]leaseUnsent

	gone     moment
	followed []leaseFollowed
	pending  leasePending
	pended   []moment
	asked    []leaseAsked

	said                       time.Time
	claimed                    moment
	looked, renewed, adopted   moment
	elsewhere                  moment
	lowered                    leaseLowered
	lost                       moment
	ousted                     leaseOusted
	beat, link, rights, ending moment
	bound                      time.Duration
	links, changes, linkRights uint64
	isOnline                   bool
	barred                     leaseBarred
}

type leasePending struct {
	moment
	row   uint64
	told  uint64
	until moment
}

type leaseLowered struct {
	moment
	went uint64
}

type leaseOusted struct {
	moment
	epoch uint64
}

type leaseRestored struct {
	moment
	epoch, highest, since uint64
}

type leaseBarred struct {
	moment
	rights uint64
	byRead bool
}

func newLease(session, process, previous string, times Times) lease {
	return lease{times: times, me: leaseHolder{session: session, process: process}, previous: previous, changes: 1, given: leaseStance{step: leaseLeave}}
}

func (l *lease) clone() lease {
	c := *l
	c.ends, c.released = slices.Clone(l.ends), slices.Clone(l.released)
	c.tries = slices.Clone(l.tries)
	for i := range c.tries {
		c.tries[i].could = slices.Clone(c.tries[i].could)
	}
	c.finds = slices.Clone(l.finds)
	for i := range c.finds {
		c.finds[i].could = slices.Clone(c.finds[i].could)
	}
	c.followed, c.pended, c.asked = slices.Clone(l.followed), slices.Clone(l.pended), slices.Clone(l.asked)
	return c
}

func (l *lease) now(at time.Time) moment { return moment{order: l.orders, at: at} }

func (l *lease) latest(verb string) *leaseTry {
	for i := len(l.tries) - 1; i >= 0; i-- {
		if l.tries[i].call.verb == verb {
			return &l.tries[i]
		}
	}
	return nil
}

func (l *lease) tried(number uint64) *leaseTry {
	if i := slices.IndexFunc(l.tries, func(t leaseTry) bool { return t.number == number }); i >= 0 {
		return &l.tries[i]
	}
	return nil
}

func (l *lease) isMe(h leaseHolder) bool {
	return h.session == l.me.session && h.process == l.me.process
}

func (l *lease) whoIs(h leaseHolder) leaseWho {
	switch {
	case h.session == "":
		return leaseNobody
	case l.isMe(h):
		return leaseOurs
	case h.session == l.me.session:
		return leaseTwin
	}
	return leaseOther
}

func (l *lease) epoch() uint64 {
	if l.known.who == leaseOurs {
		return l.known.epoch
	}
	return 0
}

func (l *lease) mayWinFrom(a leaseAnswer) bool {
	return a.handedBack || a.isAway || !l.wasHeld && l.previous != "" && a.holder.session == l.previous
}

func (l *lease) isStillPending() bool {
	var last *leaseTry
	for i := range l.tries {
		t := &l.tries[i]
		if t.call.verb != native.RoleCallVerbRelease && t.answer.isDefinite() && (last == nil || t.answered.order > last.answered.order) {
			last = t
		}
	}
	return l.known.who.isPending() && last != nil && last.answer.holder == l.known.holder
}

func (l *lease) isKept() bool {
	return l.known.who.isTaken() && !l.known.who.isPending() && !l.known.yields
}

func (l *lease) holdsAgainstUs() bool { return l.known.who.isPending() || l.isKept() }

func (l *lease) isEnded(epoch uint64) bool {
	return epoch < l.known.epoch || epoch == l.known.epoch && l.known.who != leaseOurs
}

func (l *lease) endedBefore(epoch uint64, t *leaseTry) bool {
	return epoch < t.knew || slices.ContainsFunc(l.ends, func(e leaseEnd) bool { return e.epoch == epoch && e.order < t.order })
}

func (l *lease) claims() bool { return l.word.kind == leaseClaims || l.word.kind == leaseForces }

func (l *lease) isWishOpen() bool { return l.claims() && l.word.over.order == 0 }

func (l *lease) isToldPending() bool {
	return l.heard.kind == heardPending && l.heard.word == l.word.number
}

func (l *lease) isForcing() bool {
	return l.isWishOpen() && l.word.kind == leaseForces && l.word.served.order == 0
}

func (l *lease) found() leaseFound {
	if l.restored.order > l.word.found.order {
		return leaseFound{}
	}
	return l.word.found
}

func (l *lease) hasLost() bool {
	lost := l.word.lost.order
	return lost != 0 && (l.word.isLost || l.word.over.order <= lost)
}

func (l *lease) isWanted() bool { return l.claims() && (l.isWishOpen() || !l.hasLost()) }

func (l *lease) isUnknownTooLong(now time.Time) bool {
	return l.known.who == leaseUnknown && !now.Before(l.known.at.Add(l.times.LossWithin))
}

func (l *lease) holds() bool {
	return l.epoch() != 0 && l.isWanted() && !l.isDenied() && !l.isAdrift()
}

func (l *lease) isDenied() bool { return l.barred.order != 0 }

func (l *lease) since() uint64 {
	if l.isDenied() {
		return max(l.word.order, l.barred.order, l.rights.order)
	}
	return l.word.order
}

func (l *lease) rightsNumber() uint64 { return l.changes }

func (l *lease) isRefused() bool { return l.barred.rights == l.changes }

func (l *lease) isBarred() bool {
	return l.isRefused() && (!l.claims() || l.barred.order > l.word.order)
}

func (l *lease) isReleaseAnswered(epoch, went, since uint64) bool {
	return slices.ContainsFunc(l.tries, func(t leaseTry) bool {
		return t.call.verb == native.RoleCallVerbRelease && t.call.epoch == epoch && t.order > went && t.answer.isDefinite() && t.answered.order > since
	})
}

func (l *lease) isOut(release *leaseTry) bool {
	went := uint64(0)
	if release.call.epoch == l.restored.epoch && release.order > l.restored.since {
		went = l.restored.since
	}
	return release.isOpen() && !l.isReleaseAnswered(release.call.epoch, went, release.order)
}

func (l *lease) isReleaseOut(epoch uint64) bool {
	return slices.ContainsFunc(l.tries, func(t leaseTry) bool {
		return t.call.verb == native.RoleCallVerbRelease && t.call.epoch == epoch && l.isOut(&t)
	})
}

func (l *lease) isAdrift() bool { return l.epoch() != 0 && l.isReleaseOut(l.epoch()) }

func (l *lease) isRestoredHeld() bool {
	r := l.restored
	if r.epoch == 0 || r.highest != l.known.epoch || l.known.asked > r.order || l.epoch() != 0 {
		return false
	}
	return !l.isReleaseAnswered(r.epoch, r.since, r.order)
}

func (l *lease) isGivingUp(now time.Time) bool {
	return l.isAdrift() || l.isRestoredHeld() && l.restored.epoch == l.known.epoch &&
		(l.isReleaseOut(l.restored.epoch) || !l.waitUntil(native.RoleCallVerbRelease).After(now))
}

func (l *lease) canWin(t *leaseTry) bool {
	if t.call.verb != native.RoleCallVerbClaim || t.answer.isDefinite() || !l.looked.at.Before(t.at.Add(leaseMargin)) {
		return false
	}
	return !slices.ContainsFunc(l.finds, func(f leaseFind) bool {
		return slices.Contains(f.could, t.number) && !slices.ContainsFunc(f.could, func(number uint64) bool {
			other := l.tried(number)
			return number != t.number && (other == nil || !other.answer.isDefinite() || other.answer.epoch == f.epoch)
		})
	})
}

func (l *lease) canStillWin() bool {
	return slices.ContainsFunc(l.tries, func(t leaseTry) bool { return l.canWin(&t) })
}

func (l *lease) forgets(now time.Time) {
	named := map[uint64]bool{}
	l.finds = slices.DeleteFunc(l.finds, func(f leaseFind) bool {
		return !slices.ContainsFunc(f.could, func(number uint64) bool {
			t := l.tried(number)
			return t != nil && !t.answer.isDefinite() && l.looked.at.Before(t.at.Add(leaseMargin))
		})
	})
	for _, f := range l.finds {
		for _, number := range f.could {
			named[number] = true
		}
	}
	last := map[string]uint64{}
	var ofWord, old, newest, released uint64
	isOld := func(t *leaseTry) bool { return now.Sub(t.at) >= l.times.ClaimLate }
	for i := range l.tries {
		t := &l.tries[i]
		last[t.call.verb] = t.number
		switch {
		case t.call.verb == native.RoleCallVerbRead && t.isOpen():
			for _, number := range t.could {
				named[number] = true
			}
		case t.call.verb == native.RoleCallVerbClaim:
			if t.call.word == l.word.number {
				ofWord = t.number
			}
			if isOld(t) && l.canWin(t) {
				old = t.number
			}
		case t.call.verb == native.RoleCallVerbRelease:
			if released = t.call.epoch; t.isOpen() {
				newest = t.number
			}
		}
	}
	isDone := func(t *leaseTry) bool {
		switch {
		case last[t.call.verb] == t.number, t.number == ofWord, t.number == old, t.number == newest:
			return false
		case named[t.number]:
			return isOld(t) && !t.answer.isDefinite()
		case t.call.verb == native.RoleCallVerbClaim:
			return isOld(t) || t.answer.isDefinite() || !t.isOpen() && !l.canWin(t)
		case t.call.verb == native.RoleCallVerbRelease:
			return isOld(t) || !t.isOpen() && (!t.answer.isDefinite() || t.call.epoch != l.epoch() && t.call.epoch != l.restored.epoch && t.call.epoch != released)
		}
		return !t.isOpen() || t.link != l.links || isOld(t)
	}
	for i := range l.tries {
		if t := &l.tries[i]; isDone(t) && t.call.verb == native.RoleCallVerbClaim && !t.answer.isDefinite() {
			l.settledBy = later(l.settledBy, t.at.Add(leaseSettles))
		}
	}
	l.tries = slices.DeleteFunc(l.tries, func(t leaseTry) bool { return isDone(&t) })
	l.ends = slices.DeleteFunc(l.ends, func(e leaseEnd) bool {
		return e.epoch < l.known.epoch && !slices.ContainsFunc(l.tries, func(t leaseTry) bool { return t.isOpen() && t.knew == e.epoch })
	})
}
