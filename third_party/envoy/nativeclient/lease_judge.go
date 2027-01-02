package nativeclient

import (
	"slices"
	"time"

	"github.com/sjawhar/envoy/listenerwire/native"
)

func (l *lease) closes(epoch uint64, now time.Time) {
	if epoch == 0 || slices.ContainsFunc(l.ends, func(e leaseEnd) bool { return e.epoch == epoch }) {
		return
	}
	l.ends = append(l.ends, leaseEnd{epoch: epoch, order: l.orders})
	l.news = l.now(now)
}

func (l *lease) learns(t *leaseTry, epoch uint64, who leaseWho, holder leaseHolder, now time.Time) {
	before := l.known
	if epoch > before.epoch {
		l.closes(before.epoch, now)
		l.known = leaseKnown{epoch: epoch}
		switch {
		case who != leaseOurs:
			l.elsewhere = l.now(now)
		case before.refusal > t.number:
			l.known.against = before.refusal
		}
	}
	if who != leaseOurs {
		l.closes(epoch, now)
	}
	isFreed := before.isFreed && who == leaseNobody && epoch == before.epoch
	l.known.who, l.known.holder, l.known.named = who, holder, epoch
	l.known.call, l.known.isFreed, l.known.isNewcomer, l.known.yields = max(t.number, l.known.call), isFreed, false, false
	l.known.asked, l.known.askedAt = t.order, t.at
	if epoch == before.epoch && who == before.who && holder == before.holder {
		if before.asked > t.order {
			l.known.asked, l.known.askedAt = before.asked, before.askedAt
		}
	} else {
		l.known.moment = l.now(now)
		if epoch > before.epoch || who.isTaken() || before.who.isTaken() {
			l.news = l.now(now)
		}
		if who == leaseOurs {
			l.gone, l.ousted = moment{}, leaseOusted{}
		}
	}
	if who != leaseOurs && before.who == leaseOurs {
		l.lost = l.now(now)
	}
	if who.isPending() && !before.who.isPending() {
		l.pends(now)
	}
}

func (l *lease) pends(now time.Time) {
	claim := l.latest(native.RoleCallVerbClaim)
	isLonger := claim != nil && l.countsForPending(claim)
	l.pending.moment = l.now(now)
	switch {
	case l.heard.kind != heardPending && (l.pending.until.order == 0 || now.Sub(l.pending.until.at) >= l.times.ClaimQuiet):
		l.pending.row = l.orders
	case isLonger:
		l.waitsLonger(now)
	}
}

func (l *lease) countsForPending(claim *leaseTry) bool {
	isHeard := l.pending.told != 0 && l.pending.told >= l.pending.row
	return isHeard && !claim.isFirst && claim.order > max(l.word.order, l.pending.told, l.lastPended().order)
}

func (l *lease) waitsLonger(now time.Time) {
	l.pended = append(l.pended[max(0, len(l.pended)-3):], l.now(now))
}

func (l *lease) loses(result string, now time.Time) {
	who := leaseUnknown
	if result == native.RoleEndResultClaimAgain {
		who = leaseAgain
		l.follows(now)
	} else {
		l.ousted = leaseOusted{moment: l.now(now), epoch: l.known.epoch}
	}
	l.closes(l.known.epoch, now)
	l.known.who, l.known.holder, l.known.moment = who, leaseHolder{}, l.now(now)
	l.lost = l.now(now)
}

func (l *lease) follows(now time.Time) {
	if l.gone = l.reason(); l.gone.order <= l.claimed.order {
		l.gone = l.now(now)
	}
}

func (l *lease) comesBack(t *leaseTry, now time.Time) {
	l.restored = leaseRestored{moment: l.now(now), epoch: t.answer.epoch, highest: l.known.epoch, since: l.orders}
	l.follows(now)
}

func (l *lease) isLater(t *leaseTry) bool {
	if l.known.isNewcomer {
		return t.order > l.known.order
	}
	return t.number >= l.known.call
}

func (l *lease) judges(t *leaseTry, isLast bool, now time.Time) {
	a := t.answer
	if t.call.verb == native.RoleCallVerbClaim && isLast && l.known.who.isPending() && l.countsForPending(t) {
		l.waitsLonger(now)
	}
	switch {
	case !a.isDefinite():
		l.findsEpoch(t, now)
		return
	case a.isBarred():
		if !l.isBarred() {
			l.barred = leaseBarred{moment: l.now(now), rights: l.changes}
			if l.isWanted() {
				l.word = leaseWord{moment: l.word.moment, number: l.word.number, kind: leaseClaims, back: l.word.back}
			}
		}
		if t.call.verb == native.RoleCallVerbRead {
			l.barred.byRead = true
			l.hasNoLease(t, now)
		}
		return
	case t.call.verb == native.RoleCallVerbRelease:
		l.judgesRelease(t, now)
	case a.isRefusal():
		l.judgesRefusal(t, isLast, now)
	case a.result == native.RoleClaimResultHeld:
		l.judgesHeld(t, now)
	default:
		l.judgesLook(t, isLast, now)
	}
	if t.call.verb == native.RoleCallVerbClaim && isLast && l.epoch() == 0 && !l.holdsAgainstUs() {
		l.follows(now)
	}
}

func (l *lease) hasNoLease(t *leaseTry, now time.Time) {
	if epoch := l.epoch(); epoch != 0 && t.knew == epoch {
		l.loses(native.RoleEndResultSuperseded, now)
		l.restored = leaseRestored{moment: l.now(now), epoch: epoch, highest: epoch}
	}
}

func (l *lease) judgesRelease(t *leaseTry, now time.Time) {
	epoch, live := t.call.epoch, l.epoch()
	if live == 0 && epoch == l.restored.epoch {
		l.follows(now)
	}
	switch {
	case t.answer.result != native.RoleEndResultDone:
		if live == epoch {
			l.loses(t.answer.result, now)
		}
	case live == epoch, l.isEnded(epoch) && l.endedBefore(epoch, t) && t.knew == l.known.epoch && t.number >= l.known.call:
		asked, news := max(l.known.call, t.number), l.news
		if live == epoch {
			asked = l.known.call
		}
		l.learns(t, l.known.epoch, leaseNobody, leaseHolder{}, now)
		l.known.isFreed, l.known.call = true, asked
		if live != epoch {
			l.news = news
		}
	}
}

func (l *lease) doubts(t *leaseTry, now time.Time) {
	if t.order <= l.lowered.went {
		return
	}
	if l.lowered.order <= l.claimed.order || l.lowered.went < l.known.order {
		l.lowered.moment = l.now(now)
	}
	l.lowered.went = t.order
}

func (l *lease) judgesRefusal(t *leaseTry, isLast bool, now time.Time) {
	who, isMine := l.whoIs(t.answer.holder), l.isMe(t.answer.holder)
	if isMine {
		if isLast {
			l.follows(now)
		}
		return
	}
	isSoft, isWish := t.call.mode != native.RoleClaimModeHard, t.call.word == l.word.number && l.isWishOpen()
	if l.isWishOpen() && (t.answer.handedBack || who == leaseTwin) {
		l.word.returned = l.now(now)
	}
	l.word.foundNoOne = l.word.foundNoOne && !(isWish && who != leaseNobody)
	switch {
	case who == leaseNobody:
		who = leaseHidden
	case who == leaseOther && isSoft && l.isWishOpen() && !l.isForcing() && t.answer.handedBack:
		who = leaseLeaving
	}
	isNew := who != t.who || t.answer.holder != t.holder
	if isLast && t.knew == l.known.epoch {
		l.known.refused = l.orders
	}
	isLower := l.known.named != 0 && l.known.named < l.known.epoch
	isFreedSince := slices.ContainsFunc(l.released, func(e leaseEnd) bool { return e.epoch == t.named && t.order < e.order })
	if isLast && t.knew == l.known.epoch && (isNew || !isFreedSince && (isLower || l.isLater(t))) {
		l.learns(t, l.known.epoch, who, t.answer.holder, now)
		l.known.refusal, l.known.call, l.known.isNewcomer = t.number, t.number, isNew
		l.known.moment, l.known.named, l.known.yields = l.now(now), 0, !isSoft && (who == leaseHidden || l.mayWinFrom(t.answer))
		if !isNew {
			l.known.named = t.named
		}
	} else if held := t.held(); held != 0 && l.epoch() == held {
		l.loses(t.answer.result, now)
	}
	isKept := !who.isPending() && !l.mayWinFrom(t.answer) && (isSoft || who != leaseHidden)
	switch {
	case !isLast:
	case isWish && isSoft && l.word.foundNoOne && t.knew == l.known.epoch && l.known.who == leaseHidden:
		l.word.kind, l.word.served, l.word.found = leaseForces, moment{}, leaseFound{moment: l.now(now), link: l.links}
	case isWish && t.knew < l.known.epoch && (l.epoch() != 0 || l.known.who == leaseUnknown || l.isKept() && !isKept):
		l.word.kind, l.word.served = leaseClaims, moment{}
		l.follows(now)
	default:
		if l.serves(t, now); isWish && !who.isPending() {
			l.follows(now)
		}
	}
}

func (l *lease) judgesHeld(t *leaseTry, now time.Time) {
	epoch := t.answer.epoch
	l.wasHeld = true
	if t.order > l.barred.order {
		l.barred = leaseBarred{}
	}
	switch {
	case !l.isEnded(epoch):
		l.learns(t, epoch, leaseOurs, l.me, now)
		l.word.held = l.word.held || t.call.word == l.word.number && !l.isBarred()
	case l.endedBefore(epoch, t):
		if l.epoch() != 0 && t.knew == l.known.epoch {
			l.loses(native.RoleEndResultClaimAgain, now)
		}
		if l.epoch() == 0 {
			l.comesBack(t, now)
		}
		l.follows(now)
	default:
		l.word.isGranted = l.word.isGranted || t.call.word == l.word.number
		l.serves(t, now)
	}
}

func (l *lease) judgesLook(t *leaseTry, isLast bool, now time.Time) {
	a := t.answer
	who, holder, epoch := l.whoIs(a.holder), a.holder, a.epoch
	if who == leaseOurs && a.handedBack {
		who, holder = leaseNobody, leaseHolder{}
	}
	if l.known.who == leaseLeaving && l.isToldPending() && holder == l.known.holder && (a.handedBack || a.isAway) {
		who = leaseLeaving
	}
	isNoLease := a.result == string(native.LeaseResultNoLease)
	if isNoLease {
		epoch = l.known.epoch
	}
	if who == leaseNobody && !isNoLease {
		l.frees(epoch)
	}
	isOurs := l.epoch() != 0
	if who == leaseNobody && epoch <= l.known.epoch && (isOurs || l.known.who == leaseAgain) {
		who = leaseAgain
	}
	counts := false
	switch {
	case isNoLease:
		counts = t.knew == l.known.epoch && (isOurs || l.isLater(t))
	case epoch < l.known.epoch && isOurs:
		l.doubts(t, now)
	case who == leaseOurs:
		if counts = !l.isEnded(epoch); !counts && l.endedBefore(epoch, t) {
			l.comesBack(t, now)
		}
	case epoch > l.known.epoch:
		counts = true
	case who.isTaken() && slices.ContainsFunc(l.released, func(e leaseEnd) bool { return e.epoch == epoch && t.order < e.order }):
	case epoch == l.known.epoch:
		counts = isOurs || l.isLater(t) || a.holder.session == "" && l.known.named == epoch
	default:
		counts = t.knew == l.known.epoch && l.isLater(t) && t.order > l.known.refused
	}
	if !counts {
		return
	}
	if isNoLease || who == leaseAgain {
		l.follows(now)
	}
	if who == leaseOurs && !l.isRefused() {
		l.barred = leaseBarred{}
	}
	isAdopted := who == leaseOurs && l.epoch() != epoch
	l.wasHeld = l.wasHeld || who == leaseOurs
	l.learns(t, max(epoch, l.known.epoch), who, holder, now)
	l.known.named, l.known.yields = epoch, l.mayWinFrom(a)
	if isAdopted {
		l.adopted = l.now(now)
	}
	isAfter := t.order > l.word.order && l.isWishOpen()
	l.word.foundNoOne = l.word.foundNoOne && !(isAfter && a.epoch != 0)
	switch {
	case isAfter && who == leaseOurs && !l.isRefused():
		l.word.held = l.word.held || l.holds()
	case isAfter && l.word.kind == leaseForces:
		l.answersForce(t, isLast, now)
	}
}

func (l *lease) frees(epoch uint64) {
	others := slices.DeleteFunc(l.released, func(e leaseEnd) bool { return e.epoch == epoch })
	l.released = append(others[max(0, len(others)-3):], leaseEnd{epoch: epoch, order: l.orders})
}

func (l *lease) answersForce(t *leaseTry, isLast bool, now time.Time) {
	f, last := l.found(), l.claimOfWord()
	switch isBlind := last != nil && last.isBlind(); {
	case isBlind && t.order > last.order && !l.isUnsettled(last, t.moment):
		l.word.served = l.now(now)
	case isBlind, !l.isForcing(), t.answer.epoch == 0 && !isLast, f.epoch != 0, f.order != 0 && l.known.who.isTaken():
	case t.answer.epoch == 0:
		l.word.kind, l.word.foundNoOne = leaseClaims, true
	default:
		l.word.found = leaseFound{moment: l.now(now), link: l.links, epoch: t.answer.epoch}
	}
}

func (l *lease) findsEpoch(t *leaseTry, now time.Time) {
	f, epoch := l.found(), t.answer.epoch
	isNew := t.order > max(l.word.order, f.order) && (epoch >= l.known.epoch || t.knew == l.known.epoch)
	if epoch != 0 && isNew && f.epoch == 0 && l.isForcing() {
		l.word.found, l.word.foundNoOne = leaseFound{moment: l.now(now), link: l.links, epoch: epoch}, false
	}
}

func (l *lease) serves(t *leaseTry, now time.Time) {
	if t.call.word == l.word.number && l.isWishOpen() && !l.isBarred() {
		l.word.served = l.now(now)
	}
}

func (l *lease) givesWay() bool {
	f, last := l.found(), l.claimOfWord()
	return l.isForcing() && f.order != 0 && f.epoch == 0 && l.known.order > f.order && l.known.asked > l.since() &&
		(last == nil || !last.isOpen() || l.known.call > last.number)
}

func (l *lease) isBeaten(now time.Time) bool {
	epoch, named := l.known.epoch, uint64(0)
	if l.isForcing() {
		if epoch, named = l.known.named, l.found().epoch; named == 0 {
			return false
		}
	}
	return l.waitUntil(native.RoleCallVerbClaim).After(now) &&
		l.known.asked > l.since() && epoch > named
}

func (l *lease) countsForWish() bool {
	return l.known.asked > l.since() || l.known.order <= l.word.served.order
}

func (l *lease) isServed() bool {
	served, last := l.word.served.order, l.claimOfWord()
	return served != 0 && (last == nil || last.order < served || last.answer.isDefinite())
}

func (l *lease) saysKept(t *leaseTry) bool {
	isSoft, a := t.call.mode != native.RoleClaimModeHard, t.answer
	return a.isRefusal() && t.knew == l.known.epoch && !l.whoIs(a.holder).isPending() && !a.handedBack && (isSoft || !l.mayWinFrom(a))
}

func (l *lease) isUnsettled(t *leaseTry, by moment) bool {
	return t.call.verb == native.RoleCallVerbClaim && !t.answer.isDefinite() &&
		by.at.Before(t.at.Add(leaseSettles)) && (t.isOpen() || by.order < t.answered.order)
}

func (l *lease) outlasts(by moment) bool {
	return by.at.Before(l.settledBy) || slices.ContainsFunc(l.tries, func(t leaseTry) bool { return l.isUnsettled(&t, by) })
}

func (l *lease) deciding() moment {
	return moment{order: l.known.asked, at: l.known.askedAt}
}

func (l *lease) isLostBut(now time.Time) bool {
	isServed, isKept := l.isServed(), l.isKept()
	return isKept && (isServed && l.countsForWish() || l.givesWay() || l.isBeaten(now)) || isServed && l.asksWho() && l.isUnknownTooLong(now)
}

func (l *lease) endsWithLost(now time.Time) bool {
	if !l.isLostBut(now) {
		return false
	}
	last, isShown := l.claimOfWord(), l.word.returned.order <= l.known.asked
	switch {
	case isShown && (l.word.isGranted || !l.outlasts(l.deciding())):
	case l.word.served.order == l.orders && last != nil && l.saysKept(last) && (l.word.isGranted || !l.outlasts(last.moment)):
	default:
		return false
	}
	return true
}

func (l *lease) settlingLook(now time.Time) (since moment, is bool) {
	if !l.isWishOpen() || l.isBarred() || l.word.isGranted || l.word.returned.order > l.known.asked || !l.isLostBut(now) || !l.outlasts(l.deciding()) {
		return since, false
	}
	since.at = l.settledBy
	for i := range l.tries {
		t := &l.tries[i]
		if !l.isUnsettled(t, l.deciding()) {
			continue
		}
		by := t.answered.at
		if t.isOpen() {
			by = t.at.Add(leaseSettles)
		}
		since = moment{order: max(since.order, t.order, t.answered.order), at: later(since.at, by)}
	}
	return since, true
}

func (l *lease) decides(now time.Time) {
	if !l.isWishOpen() || l.isBarred() {
		return
	}
	served := l.word.served.order
	switch {
	case l.word.held, l.isServed() && served == l.orders && l.epoch() != 0:
	case l.endsWithLost(now):
		l.word.isLost = true
	default:
		isWaiting := l.known.who.isPending() && served == 0 || l.isForcing()
		if isWaiting && l.known.who.isTaken() && (l.givesWay() || l.isBeaten(now)) {
			l.word.served = l.now(now)
		}
		return
	}
	l.word.over = l.now(now)
}
