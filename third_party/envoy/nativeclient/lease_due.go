package nativeclient

import (
	"slices"
	"time"

	"github.com/sjawhar/envoy/listenerwire/native"
)

var leaseVerbs = []string{native.RoleCallVerbClaim, native.RoleCallVerbRead, native.RoleCallVerbRelease}

func leaseVerb(verb string) int { return slices.Index(leaseVerbs, verb) }

func longer(d time.Duration, part uint32) time.Duration {
	quarter, share := d/4, time.Duration(min(part, leaseWhole))
	return d + quarter/leaseWhole*share + quarter%leaseWhole*share/leaseWhole
}

func leaseDoubled(least time.Duration, run int, most time.Duration, part uint32) time.Duration {
	return longer(min(least<<min(max(run-1, 0), 16), most), part)
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func (w leaseWait) until(least time.Duration) time.Time {
	if w.at.IsZero() {
		return time.Time{}
	}
	named := max(least, min(w.wait, maxWaitMs*time.Millisecond))
	return w.at.Add(namedWait(named, func(d time.Duration) time.Duration { return longer(d, w.part) }))
}

func (l *lease) waitUntil(verb string) time.Time {
	return l.waits[leaseVerb(verb)].until(l.times.PauseLeast)
}

func (l *lease) holdUntil(verb string) time.Time {
	u, named := l.unsents[leaseVerb(verb)], l.waitUntil(verb)
	if u.link != l.links || u.order <= max(l.word.order, l.gone.order, l.news.order, l.restored.order, l.beat.order) {
		return named
	}
	if l.ending.order != 0 {
		return later(named, u.at.Add(l.endPause()))
	}
	return later(named, u.at.Add(leaseDoubled(l.times.Repeat, u.run, l.times.RepeatMost*4/5, u.part)))
}

func (l *lease) endPause() time.Duration { return min(leaseEndRepeat, l.bound/4) }

func (l *lease) isTooLate(verb string) bool {
	if l.ending.order == 0 || l.endPause() > 0 {
		return false
	}
	t := l.latest(verb)
	return t != nil && t.order > l.ending.order || l.unsents[leaseVerb(verb)].order > l.ending.order
}

func (l *lease) canCall() bool { return l.isOnline && l.linkRights == l.changes }

func (l *lease) isPresent(t *leaseTry) bool { return t.link == l.links && t.rights == l.changes }

func (l *lease) pauseAfter(t *leaseTry, run int) time.Time {
	return t.at.Add(leaseDoubled(l.times.Repeat, run, l.times.RepeatMost*4/5, t.part))
}

func (l *lease) looksSince(order uint64) (n int) {
	for i := len(l.asked) - 1; i >= 0 && l.asked[i].went > max(order, l.link.order); i-- {
		n++
		if a := l.asked[i]; i > 0 && (l.asked[i-1].hasToWait || a.news > l.asked[i-1].went && a.cause >= a.news) {
			break
		}
	}
	return n
}

func (l *lease) looksBegan() moment {
	i := len(l.asked) - 1
	for i > 0 && l.asked[i].looked == l.asked[i-1].looked {
		i--
	}
	return moment{order: l.asked[i].went - 1}
}

func (l *lease) again(t *leaseTry) time.Time {
	switch {
	case !l.isPresent(t):
		return l.link.at
	case t.isOpen():
		return l.pauseAfter(t, t.run)
	}
	return t.answered.at
}

func (l *lease) placeUntil(order uint64) (at time.Time) {
	for _, verb := range leaseVerbs {
		if t := l.latest(verb); t != nil && l.isPresent(t) && (t.isOpen() || t.answered.order > order) {
			at = later(at, t.first.Add(l.times.Repeat))
		}
	}
	return at
}

func (l *lease) reason() moment {
	if l.gone.order <= l.claimed.order && l.isDoubted() {
		return l.lowered.moment
	}
	return l.gone
}

func (l *lease) paced() time.Time {
	run, reason := 0, l.reason().at
	from := reason
	for i := len(l.followed) - 1; i >= 0 && from.Sub(l.followed[i].went.at) < l.times.ClaimQuiet; i-- {
		run, from = run+1, l.followed[i].reason
	}
	if run == 0 {
		return reason
	}
	return reason.Add(leaseDoubled(l.times.Repeat, run, l.times.ClaimMost, l.followed[len(l.followed)-1].part))
}

func (l *lease) pendings() []moment {
	i := slices.IndexFunc(l.pended, func(m moment) bool { return m.order > max(l.word.order, l.pending.row) })
	if i < 0 {
		return nil
	}
	return l.pended[i:]
}

func (l *lease) lastPended() moment {
	if pendings := l.pendings(); len(pendings) != 0 {
		return pendings[len(pendings)-1].newest(l.pending.moment)
	}
	return l.pending.moment
}

type leaseTurn struct {
	call   leaseCall
	at     time.Time
	is     bool
	passes bool

	isForForce, isSettling bool
}

func (l *lease) releaseTurn(now time.Time, mail leaseMail) (turn leaseTurn) {
	live, isEnding := l.epoch(), l.ending.order != 0
	call := leaseCall{verb: native.RoleCallVerbRelease, mode: native.RoleReleaseModeRelease, epoch: live}
	if isKept := l.isAdrift() && l.isWanted() && !l.isDenied(); l.word.back && (!l.claims() || isKept) {
		call.mode = native.RoleReleaseModeHandBack
	}
	since, isAtOnce := l.word.order, l.isRefused()
	turn = leaseTurn{call: call, at: now, is: true, passes: isEnding}
	switch {
	case live != 0 && l.isWanted() && !l.isRefused():
		if turn.is = l.isAdrift() && !isEnding; !turn.is {
			return turn
		}
		if isAtOnce = true; mail.owed {
			turn.at = l.link.at.Add(l.times.Repeat)
		}
	case live == 0:
		if turn.is = l.isRestoredHeld(); !turn.is {
			return turn
		}
		turn.call.epoch, turn.at, since, isAtOnce = l.restored.epoch, l.restored.at, l.restored.order, true
	}
	t := l.latest(native.RoleCallVerbRelease)
	if t != nil && l.isPresent(t) && t.call.epoch == turn.call.epoch && (t.order > since || l.isOut(t)) {
		turn.at = l.again(t)
		return turn
	}
	if isAtOnce {
		return turn
	}
	var by time.Time
	if mail.of == live {
		by = mail.by
	}
	if by.IsZero() && l.known.order > l.word.order {
		by = later(l.known.at.Add(l.times.End), l.link.at.Add(l.times.Repeat))
	}
	if mail.owed || mail.open || isEnding && l.canStillWin() {
		turn.at, turn.is = by, !by.IsZero()
	}
	return turn
}

func (l *lease) isGoneSince(t *leaseTry) bool {
	return l.gone.order != 0 && (t == nil || l.gone.order > t.order)
}

func (l *lease) hasReason(t *leaseTry) bool {
	return l.isGoneSince(t) && (t == nil || t.answer.isDefinite() || l.lost.order > t.order || l.isReleaseAnswered(l.restored.epoch, 0, t.order))
}

func (l *lease) claimsAfter(turn leaseTurn, t *leaseTry, cause moment) leaseTurn {
	isNewer := cause.order != 0 && (t == nil || cause.order > t.order)
	turn.is, turn.call.cause = true, cause.order
	switch {
	case l.hasReason(t):
		turn.at, turn.call.cause = later(cause.at, l.paced()), l.gone.order
	case t != nil && !t.answer.isDefinite() && (!isNewer || t.call.word == turn.call.word):
		if turn.at = later(cause.at, l.again(t)); !isNewer {
			turn.call.cause = t.call.cause
		}
	default:
		if turn.at, turn.is = cause.at, isNewer; isNewer && cause == l.reason() {
			turn.at = l.paced()
		}
	}
	return turn
}

func (l *lease) claimTurn(now time.Time) (turn leaseTurn) {
	if !l.isWanted() || l.isBarred() || l.ending.order != 0 || l.isGivingUp(now) {
		return turn
	}
	turn.call = leaseCall{verb: native.RoleCallVerbClaim, mode: native.RoleClaimModeSoft}
	if !l.wasHeld {
		turn.call.previous = l.previous
	}
	if l.isWishOpen() {
		if wish := l.wishTurn(turn); wish.is || !l.isForcing() || !l.isRenewing() && !l.isDoubted() {
			if since, isUnsure := l.settlingLook(now); isUnsure {
				wish.at = later(wish.at, since.at)
			}
			return wish
		}
	}
	return l.ownTurn(turn)
}

func (l *lease) claimOfWord() *leaseTry {
	for i := len(l.tries) - 1; i >= 0; i-- {
		if t := &l.tries[i]; t.call.verb == native.RoleCallVerbClaim && t.call.word == l.word.number {
			return t
		}
	}
	return nil
}

func (l *lease) wishTurn(turn leaseTurn) leaseTurn {
	t, f, since := l.claimOfWord(), l.found(), l.word.moment
	if l.isForcing() {
		turn.call.mode, turn.call.seen = native.RoleClaimModeHard, f.epoch
		since = f.moment
	}
	turn.call.word = l.word.number
	if t == nil || t.order < since.order {
		if turn.at, turn.is = since.at, !l.isForcing() || f.epoch != 0 || l.isFoundFree(); t != nil && l.isGoneSince(t) {
			turn.at = later(turn.at, l.paced())
		}
		return turn
	}
	switch {
	case l.isForcing() && f.epoch == 0:
		return turn
	case l.isToldPending() && l.isPendingFor(t):
		return l.pendingTurn(turn, t)
	}
	var cause moment
	if t.answer.isDefinite() || t.isBlind() {
		cause = t.answered.newest(l.word.served)
	}
	if turn = l.claimsAfter(turn, t, cause); t.isBlind() && l.isGoneSince(t) {
		turn.at = later(turn.at, l.paced())
	}
	switch {
	case l.asksWho() && (t.answer.isDefinite() && !t.answer.isRefusal() || l.word.served.order != 0):
		turn.at = later(turn.at, l.known.at.Add(l.times.LossWithin))
	case l.isPendingFor(t) && t.answer.isDefinite() && !l.isForcing():
		turn.at = later(turn.at, l.pendingTurn(turn, t).at)
	}
	return turn
}

func (l *lease) isPendingFor(t *leaseTry) bool {
	return l.known.who.isPending() && l.isNow() ||
		l.isToldPending() && (!l.isGoneSince(t) || !l.known.isFreed && l.gone.at.Sub(l.claimed.at) < l.times.ClaimQuiet)
}

func (l *lease) isFoundFree() bool {
	f, u := l.found(), l.unsents[leaseVerb(native.RoleCallVerbClaim)]
	if f.link != l.links || u.order > f.order || l.waitUntil(native.RoleCallVerbClaim).After(f.at) || l.placeUntil(f.order).After(f.at) {
		return false
	}
	if t := l.claimOfWord(); t != nil && l.isGoneSince(t) && l.paced().After(f.at) {
		return false
	}
	return !slices.ContainsFunc(l.tries, func(t leaseTry) bool { return t.order > f.order })
}

func (l *lease) asksWho() bool { return l.known.who == leaseUnknown && l.isAsking() }

func (l *lease) isAsking() bool {
	o := l.ousted
	return o.order != 0 && o.epoch == l.known.epoch && l.looked.order < o.order && !l.barred.byRead
}

func (l *lease) isRenewing() bool {
	return l.epoch() != 0 && l.isWanted() && l.rights.order != 0 && l.renewed.at.Before(l.rights.at.Add(l.times.ClaimLate))
}

func (l *lease) isDoubted() bool {
	return l.epoch() != 0 && l.lowered.went == l.looked.order && l.lowered.went > max(l.known.order, l.renewed.order)
}

func (l *lease) ownTurn(turn leaseTurn) leaseTurn {
	t := l.latest(native.RoleCallVerbClaim)
	switch {
	case l.holds():
		cause := l.link.newest(l.adopted)
		if l.isDoubted() {
			cause = cause.newest(l.lowered.moment)
		}
		if l.isRenewing() && l.beat.order > l.known.order {
			cause = cause.newest(l.beat)
		}
		if l.renewed.order > cause.order {
			return turn
		}
		return l.claimsAfter(turn, t, cause)
	case l.isPendingFor(t):
		return l.pendingTurn(turn, t)
	}
	cause := l.link
	if t != nil && t.answer.isDefinite() {
		cause = cause.newest(t.answered)
	}
	if turn = l.claimsAfter(turn, t, cause); l.asksWho() {
		turn.at = later(turn.at, l.known.at.Add(l.times.LossWithin))
	}
	return turn
}

func (l *lease) isNow() bool { return !l.isDenied() || l.known.asked > l.since() }

func (l *lease) pendingTurn(turn leaseTurn, t *leaseTry) leaseTurn {
	last, part := l.lastPended(), uint32(0)
	since := last.at
	if t != nil {
		if t.order > last.order && !t.answer.isDefinite() {
			return l.claimsAfter(turn, t, moment{})
		}
		since, part = later(since, t.answered.at), t.part
	}
	turn.at, turn.is = since.Add(leaseDoubled(l.times.Repeat, 1+len(l.pendings()), l.times.ClaimMost, part)), true
	if l.link.order > last.order && (t == nil || t.order < l.link.order) {
		turn.at = l.link.at
	}
	if l.isGoneSince(t) {
		turn.at = later(turn.at, l.paced())
	}
	return turn
}

type leaseQuestion struct {
	at      time.Time
	isFirst bool
	cause   uint64
}

func (l *lease) asks(since moment) leaseQuestion {
	r := l.latest(native.RoleCallVerbRead)
	if r == nil || r.order < since.order {
		return leaseQuestion{at: since.at, isFirst: true, cause: since.order}
	}
	q := leaseQuestion{at: l.again(r), cause: r.call.cause}
	switch {
	case !l.isPresent(r), !r.isOpen() && !r.answer.isDefinite():
	case !r.isOpen() && l.news.order > r.order:
		q.at, q.cause = l.news.at, l.news.order
	default:
		q.at = l.pauseAfter(r, l.looksSince(since.order))
	}
	return q
}

func (l *lease) forceLook(now time.Time) (q leaseQuestion, is bool) {
	if !l.isForcing() || l.isGivingUp(now) {
		return q, false
	}
	t, f := l.claimOfWord(), l.found()
	since := f.moment
	switch {
	case f.order == 0:
		if q = l.asks(l.word.moment); t != nil && l.isGoneSince(t) {
			q.at = later(q.at, l.paced())
		}
		return q, true
	case f.epoch != 0:
		return q, false
	case t != nil && t.order > f.order:
		since = moment{order: t.order, at: l.again(t)}
		if r := l.latest(native.RoleCallVerbRead); t.answer.isRefusal() {
			since.at = later(l.paced(), l.pauseAfter(r, 1))
		}
	case l.isFoundFree():
		return q, false
	}
	since.at = later(since.at, l.holdUntil(native.RoleCallVerbClaim))
	return l.asks(since), true
}

func (l *lease) lastBeat() moment { return l.link.newest(l.beat) }

func (l *lease) isUnseen() bool {
	return l.claimed.order != 0 && !l.mayArrive() && !l.lastBeat().at.Before(l.looked.at.Add(l.times.LookAgain))
}

func (l *lease) mayArrive() bool {
	return l.claimed.order != 0 && l.looked.at.Before(l.claimed.at.Add(l.times.ClaimLate))
}

func (l *lease) goesAt(turn leaseTurn) time.Time {
	at := later(turn.at, l.holdUntil(turn.call.verb))
	if turn.passes {
		return at
	}
	return later(at, l.placeUntil(l.orders))
}

func (l *lease) isRenewedNow(now time.Time) bool {
	claim, t := l.claimTurn(now), l.latest(native.RoleCallVerbClaim)
	isOut := t != nil && l.claimed.order > l.beat.order && (t.isOpen() || t.answer.isDefinite())
	return isOut || claim.is && !l.goesAt(claim).After(now)
}

func (l *lease) lookTurn(now time.Time, mail leaseMail) (turn leaseTurn) {
	turn.call = leaseCall{verb: native.RoleCallVerbRead}
	asks := func(q leaseQuestion) {
		turn.call.cause = max(turn.call.cause, q.cause)
		if !turn.is || q.at.Before(turn.at) {
			turn.at, turn.is = q.at, true
		}
	}
	var force leaseQuestion
	needs := func(is bool, since moment) {
		if !is || l.looked.order >= since.order {
			return
		}
		if r := l.latest(native.RoleCallVerbRead); r != nil && l.isPresent(r) && !r.answer.isDefinite() && since != l.word.moment {
			if since = l.looksBegan(); turn.isForForce && !force.isFirst {
				return
			}
		}
		asks(l.asks(since))
	}
	if l.ending.order != 0 {
		isUnsure := l.known.who == leaseUnknown || l.canStillWin()
		if turn.is, turn.passes = isUnsure && (mail.owed || !l.isWanted()), true; turn.is {
			turn.at = l.ending.at
			if r := l.latest(native.RoleCallVerbRead); r != nil && r.order > l.ending.order && l.isPresent(r) {
				turn.at = r.at.Add(l.endPause())
			}
		}
		return turn
	}
	if force, turn.isForForce = l.forceLook(now); turn.isForForce {
		asks(force)
	}
	if l.isAsking() {
		q := l.asks(l.ousted.moment)
		if q.isFirst && !l.isDenied() {
			turn = leaseTurn{call: leaseCall{verb: native.RoleCallVerbRead}, passes: true}
		}
		asks(q)
	}
	if since, is := l.settlingLook(now); is {
		q := l.asks(l.word.newest(l.known.moment))
		if r := l.latest(native.RoleCallVerbRead); r != nil && l.isPresent(r) && r.isOpen() {
			q.at = later(q.at, l.again(r))
		}
		q.at, turn.isSettling = later(q.at, since.at), true
		asks(q)
	}
	isAway, live := !l.isWanted() || l.isBarred(), l.epoch() != 0
	if l.isBarred() && !l.barred.byRead && l.looked.order < l.barred.order {
		q := l.asks(l.barred.moment)
		turn.passes = q.isFirst
		asks(q)
	}
	needs(!l.claims() && !live && l.canStillWin(), l.word.moment)
	needs(live && l.known.against != 0, l.known.moment)
	isReleasing := l.isWanted() && l.isRestoredHeld()
	isWaiting := isReleasing || l.isWanted() && l.waitUntil(native.RoleCallVerbClaim).After(now)
	needs((isAway && l.mayArrive() || isReleasing) && l.link.at.Sub(l.said) >= l.times.Repeat, l.link)
	needs((live || isWaiting || l.mayArrive()) && !(l.isRenewing() && l.isRenewedNow(now)) && l.beat.at.Sub(l.said) >= l.times.Repeat, l.beat)
	if r := l.latest(native.RoleCallVerbRead); !turn.is && isAway && !live && l.isUnseen() && (r == nil || r.order < l.lastBeat().order) {
		turn.at, turn.is, turn.call.isSlow = l.lastBeat().at, true, true
	}
	return turn
}

func (l *lease) turns(now time.Time, mail leaseMail) []leaseTurn {
	look, release, claim := l.lookTurn(now, mail), l.releaseTurn(now, mail), l.claimTurn(now)
	switch {
	case look.passes && l.ending.order == 0 && !l.isBarred(), look.isForForce, look.isSettling:
		return []leaseTurn{look, release, claim}
	case l.isWishOpen() && !l.isToldPending():
		return []leaseTurn{release, claim, look}
	}
	return []leaseTurn{release, look, claim}
}

func (l *lease) next(now time.Time, mail leaseMail) (due leaseDue) {
	wake := func(at time.Time) {
		if at.After(now) && (due.at.IsZero() || at.Before(due.at)) {
			due.at = at
		}
	}
	for i := range l.tries {
		if t := &l.tries[i]; t.isOpen() && l.isPresent(t) {
			due.await = append(due.await, t.number)
		}
	}
	if l.known.who == leaseUnknown && l.isWanted() {
		wake(l.known.at.Add(l.times.LossWithin))
	}
	if !l.canCall() {
		return due
	}
	for _, turn := range l.turns(now, mail) {
		if !turn.is || l.isTooLate(turn.call.verb) {
			continue
		}
		at := l.goesAt(turn)
		if due.next.IsZero() || at.Before(due.next) {
			due.next = later(at, now)
		}
		if at.After(now) {
			wake(at)
		} else if due.call.verb == "" {
			due.call = turn.call
		}
	}
	return due
}
