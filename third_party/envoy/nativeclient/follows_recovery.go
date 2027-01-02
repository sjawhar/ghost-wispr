package nativeclient

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"slices"
	"time"

	"github.com/sjawhar/envoy/listenerwire/native"
)

type listState int

const (
	listRests listState = iota
	listOwesSignIn
	listGoesWhole
	listWaitsForNotice
	listWaitsForSave
	listWaitsForHost
	listWaitsToEnd
	listEnds
)

func (s listState) isTheEnd() bool { return s == listWaitsToEnd || s == listEnds }

type followRecovery struct {
	stay         uint64
	stays        []uint64
	lastWrite    string
	noLists      followPause
	isWhole      bool
	topics       []string
	isRemembered bool
}

type followPause struct {
	times int
	until time.Time
}

type followPauses struct {
	times      int
	until      time.Time
	changes    []uint64
	parts      []uint64
	saved      []string
	savedParts []string
}

type followRights struct {
	context string
	isFresh bool
}

type followBaseline struct {
	followed
	isNone bool
	noneIn uint64
}

func (b *followBaseline) saves(n *followNews) {
	switch {
	case n.gone:
		b.topics, b.leaves, b.untold, b.isNone, b.noneIn = nil, nil, nil, true, n.stay
	case n.list != nil:
		b.followed, b.isNone = *n.list, b.isNone && !n.isAdopted
	}
}

func (b *followBaseline) compares(cameBy uint64) bool {
	if b.isNone {
		return b.noneIn == cameBy
	}
	return b.cameBy == cameBy && b.hasList()
}

func (b *followBaseline) hasList() bool { return b.at != nil || b.topics != nil }

func (b *followBaseline) had(topic string, cameBy uint64) bool {
	return b.compares(cameBy) && slices.Contains(b.topics, topic)
}

type followAdoption struct {
	result *native.SessionListResult
	news   followNews
	sent   followSent
	off    []string
	isLeft bool
}

type followContexts struct{ own, other string }

type followMail struct {
	listDue    bool
	signedIn   bool
	reads      bool
	sign       uint64
	isSigned   bool
	first      listNumber
	slept      bool
	answerGaps []string

	ownWaitsUntil time.Time

	isEnding, hasEnded, cannotRead, awaitsList bool
}

type ownWish struct{ follows, ends bool }

func (w ownWish) with(other ownWish) ownWish {
	return ownWish{follows: w.follows || other.follows, ends: w.ends || other.ends}
}

func (f *follows) wished(topic string) (own ownWish) {
	wishes := f.standing(topic)
	for i, c := range wishes {
		if c.tries > 0 || i == len(wishes)-1 {
			own = own.with(ownWish{follows: !c.ends, ends: c.ends})
		}
	}
	return own
}

func (f *follows) hasTried(topic string) bool {
	return slices.ContainsFunc(f.standing(topic), func(c followChange) bool { return !c.ends && c.tries > 0 })
}

func (f *follows) reconciled(number uint64, list native.SessionListBase) {
	f.reconcile.paidBy(number)
	f.reconcile.is = f.reconcile.is && list != f.differs
}

func (f *follows) state() listState {
	state := listRests
	switch {
	case f.closing:
		return listEnds
	case f.ending:
		return listWaitsToEnd
	case f.asksHost:
		return listWaitsForHost
	case f.recovery.isWhole:
		state = listGoesWhole
	case f.signs.is || f.owes.is:
		state = listOwesSignIn
	}
	for _, n := range f.news {
		switch {
		case n.listWasAsked || n.gone:
			return listWaitsForSave
		case len(n.restored) > 0:
			state = listWaitsForNotice
		}
	}
	return state
}

func (f *follows) hasDueChange(now time.Time) bool {
	return slices.ContainsFunc(f.changes, func(c *followChange) bool { return !now.Before(c.at) && !f.isHeld(c) })
}

func (f *follows) goes(now time.Time) bool {
	if f.awaitsIDs {
		return false
	}
	switch f.state() {
	case listEnds:
		return !f.ended
	case listGoesWhole, listOwesSignIn:
		return true
	case listRests:
		return f.call.number != 0 || f.restate.is || f.reconcile.is || f.names.isDue || f.foreignRights() || len(f.savedTopics()) > 0 && !now.Before(f.savedPause.until) ||
			f.hasDueChange(now)
	}
	return false
}

func (f *follows) willHave() followBaseline {
	b := f.known
	for _, n := range f.news {
		b.saves(n)
	}
	return b
}

func (f *follows) base() *native.SessionListBase {
	if f.log == "" {
		return nil
	}
	return f.willHave().at
}

func (f *follows) asks(a *followAdoption) {
	f.asksHost, f.asked, f.adoption = true, false, a
}

func (f *follows) isChanged(number uint64, r *native.SessionListResult, now time.Time) {
	n := followNews{answer: f.answers}
	f.reconciled(number, r.List.SessionListBase)
	b, saved := f.sent.base, f.willHave()
	lower := b != nil && b.LogID == r.List.LogID && r.List.ListSeq < b.ListSeq
	otherLog := b != nil && b.LogID != r.List.LogID
	restores := f.sent.isWhole || f.sent.start && f.listWasAsked
	addsBack := lower || restores && (b == nil || otherLog || saved.cameBy != r.List.CameBy && saved.hasList())
	isGiven := f.sent.isWhole && !f.recovery.isRemembered && f.recovery.stay == r.List.CameBy
	if f.sent.isWhole {
		f.recovery = followRecovery{}
	}
	switch {
	case f.sent.passive:
		f.restateAt = now.Add(f.pause(f.restateTries))
	case f.sent.isOwed:
		if f.pauses.times > 0 {
			f.pauses.until = now.Add(f.pause(f.pauses.times))
		}
		f.pauses.times++
		f.pauses.changes = joined(f.pauses.changes, f.sent.changes)
		f.pauses.saved = joined(f.pauses.saved, f.sent.request.Saved)
	}
	a := &followAdoption{result: r, news: n, sent: f.sent}
	if addsBack && !isGiven {
		f.asks(a)
		return
	}
	if addsBack {
		a.news.restored = f.restored(r.List)
	}
	f.takesIn(a)
}

func (f *follows) takesIn(a *followAdoption) {
	if a.result.ContextID == f.context && !f.unsettled {
		f.restate.is = false
	}
	if f.log != "" && f.log != a.result.List.LogID {
		f.signs = followNeed{true, f.calls}
		f.owesSignIn(true)
	}
	f.adopt(a.result, a.news, a.sent, a.off)
}

func (f *follows) restored(l *native.SessionList) []string {
	takenOff, saved := reasons(l.TakenOff), f.willHave()
	var restored []string
	for _, c := range f.changes {
		if c.ends || slices.Contains(l.Topics, c.topic) || takenOff[c.topic] != "" || f.removals[c.topic] != nil || f.isOwnName(c.topic) {
			continue
		}
		if c.provesFollow() || saved.had(c.topic, l.CameBy) {
			restored = append(restored, c.topic)
		}
	}
	return restored
}

func (f *follows) adopt(r *native.SessionListResult, n followNews, sent followSent, off []string) {
	has := f.listOf(r.List)
	if r.PathChangeSaved != "" {
		has.path = r.PathChangeSaved
	}
	context := r.ContextID
	if r.Status == native.SessionListStatusStored {
		context = sent.context
	} else {
		sent.request = native.SessionListRequest{}
	}
	if context != f.rights.context {
		f.rights = followRights{context: context}
	}
	f.takes(r.List)
	n.list, n.isAdopted, n.leavesOut = &has, true, f.names.leavesOut(r.List)
	f.hearsRemovals(&n, listNumber{r.List.LogID, r.List.ListSeq}, sent, off)
	f.judges(&n, r)
	if r.Gap != nil && !f.gapped[r.List.SessionListBase] {
		g := *r.Gap
		n.gap = &g
		n.recovery = f.recovering
		n.followsSlept, n.listAskIsOver = f.recovering != 0, f.recovering != 0
		f.gapped[r.List.SessionListBase] = true
	}
	f.tell(n)
	for _, c := range f.changes {
		c.setTries(0)
	}
}

func (f *follows) noList(r *native.SessionListResult, now time.Time) {
	f.signs = followNeed{true, f.calls}
	f.owesSignIn(false)
	var lists followPause
	var stays []uint64
	if f.sent.isWhole {
		lists, stays = f.recovery.noLists, append(slices.Clone(f.recovery.stays), f.recovery.stay)
		if slices.Contains(stays, r.CameBy) {
			if lists.times > 0 {
				lists.until = now.Add(f.pause(lists.times))
			}
			lists.times++
		}
		if f.recovery.stay == r.CameBy {
			f.recovery.noLists, f.recovery.lastWrite = lists, r.LastWrite
			return
		}
	}
	saved := f.willHave()
	if !f.sent.isWhole && len(f.sent.changes)+len(f.sent.request.Saved) > 0 {
		f.unlisted = followPause{times: f.unlisted.times + 1}
	}
	f.recovery, f.noMail.until = followRecovery{stay: r.CameBy, stays: stays, lastWrite: r.LastWrite, noLists: lists}, time.Time{}
	if f.sent.isWhole || f.fresh {
		f.asks(nil)
		return
	}
	if f.log != "" && saved.cameBy == r.CameBy {
		f.recovery.topics, f.recovery.isRemembered = slices.Clone(saved.topics), true
	}
	f.recoveries++
	f.recovering = f.recoveries
	f.dropsOldEnds(now)
	f.tell(followNews{listWasAsked: true})
}

func (f *follows) isThrough(now time.Time) bool {
	return f.state() == listRests && !f.goes(now) && len(f.savedTopics()) == 0 && !slices.ContainsFunc(f.changes, f.isHeld)
}

func (f *follows) pausesEndWith(stored followSent) {
	p := &f.pauses
	if overlap(p.parts, p.changes) || overlap(p.savedParts, p.saved) {
		p.changes = joined(p.changes, p.parts)
	}
	isOver := func(number uint64) bool {
		return slices.Contains(stored.changes, number) || !slices.ContainsFunc(f.changes, func(c *followChange) bool { return c.number == number })
	}
	p.changes, p.parts = slices.DeleteFunc(p.changes, isOver), slices.DeleteFunc(p.parts, isOver)
	saved := f.savedTopics()
	isSaved := func(t string) bool { return slices.Contains(stored.request.Saved, t) || !slices.Contains(saved, t) }
	p.saved, p.savedParts = slices.DeleteFunc(p.saved, isSaved), slices.DeleteFunc(p.savedParts, isSaved)
	if len(p.changes)+len(p.saved) == 0 {
		*p = followPauses{parts: p.parts, savedParts: p.savedParts}
	}
}

func overlap[T comparable](some, others []T) bool {
	return slices.ContainsFunc(some, func(one T) bool { return slices.Contains(others, one) })
}

func joined[T comparable](all, more []T) []T {
	for _, one := range more {
		if !slices.Contains(all, one) {
			all = append(all, one)
		}
	}
	return all
}

func (f *follows) pause(times int) time.Duration {
	return f.limits.spread(doubled(f.limits.repeat, times-1, f.limits.repeatMost))
}

func (f *follows) recovers(now time.Time) {
	if !f.recovery.isRemembered {
		f.asks(nil)
		return
	}
	f.sendsWhole(f.recovery.topics, now)
}

func (c *followChange) mayHaveFollowed() bool {
	return slices.ContainsFunc(append(slices.Clone(c.before), *c), func(wish followChange) bool {
		return !wish.ends && (wish.wasFollowed || wish.wasPutOff)
	})
}

func (f *follows) sendsWhole(topics []string, now time.Time) {
	for _, c := range f.changes {
		if !c.ends && !slices.Contains(topics, c.topic) && !f.isHeld(c) && c.mayHaveFollowed() {
			topics = append(topics, c.topic)
		}
	}
	f.recovery.isWhole, f.recovery.topics = true, topics
	f.call.at = f.call.earliest(now)
}

func (f *follows) dropsOldEnds(now time.Time) {
	if f.dropsEnds(func(n *followNews) bool { return n.recovery != f.recovering }) {
		f.newsAt = now
	}
}

func (f *follows) dropsEnds(isOld func(*followNews) bool) (wasNext bool) {
	at := 0
	if f.given {
		at = 1
	}
	kept := slices.DeleteFunc(slices.Clone(f.news[at:]), func(n *followNews) bool { return n.listAskIsOver && n.gap == nil && isOld(n) })
	wasNext = at < len(f.news) && (len(kept) == 0 || kept[0] != f.news[at])
	f.news = append(slices.Clone(f.news[:at]), kept...)
	return wasNext
}

func (f *follows) foreignRights() bool {
	return !f.state().isTheEnd() && f.rights.context != "" && f.rights.context != f.context
}

func (f *follows) owesNothing() bool {
	return f.state() == listRests && len(f.savedTopics()) == 0 && !f.names.isDue &&
		!slices.ContainsFunc(f.changes, func(c *followChange) bool { return len(f.standing(c.topic)) > 0 })
}

func (f *follows) isPassive() bool { return f.foreignRights() && f.owesNothing() }

func (f *follows) pausedUntil() time.Time {
	at := f.restated[followContexts{f.context, f.rights.context}]
	switch {
	case !f.isPassive():
		until := []time.Time{f.pauses.until, f.noMail.until, f.recovery.noLists.until}
		if f.state() == listRests {
			until = append(until, f.unlisted.until)
		}
		return slices.MaxFunc(until, time.Time.Compare)
	case f.rights.isFresh:
		return f.restateAt
	case at.IsZero(), f.reconcile.is && f.differs.ListSeq == 0:
		return time.Time{}
	}
	return at.Add(10 * time.Minute)
}

func (f *follows) renewed(context string, now time.Time) {
	if f.state().isTheEnd() {
		return
	}
	f.context, f.tokenAsked, f.rights.isFresh = context, false, true
	f.restate = followNeed{true, f.calls}
	f.call.at = f.call.earliest(now)
}

const madeHere = 1 << 63

func (f *follows) deferred(n *followNews, listID, topic string, again, now time.Time) {
	digest := sha256.Sum256([]byte(listID + "\x00" + topic))
	number := binary.BigEndian.Uint64(digest[:8]) | madeHere
	c := followChange{topic: topic, number: number, id: fmt.Sprintf("%x", digest[:]), since: now, at: again, wasPutOff: true}
	n.changes = append(n.changes, c)
	f.changes = append([]*followChange{&c}, f.changes...)
}

func (f *follows) mail() followMail {
	state := f.state()
	isHeld := f.owes.is && !(state.isTheEnd() && f.isForLog)
	m := followMail{
		signedIn: f.online && !isHeld,
		listDue:  f.signs.is && !state.isTheEnd(),
		sign:     f.sign, first: f.first, isSigned: f.isSigned,
		slept:         f.recovering != 0,
		ownWaitsUntil: f.names.ownWaitsUntil(),
		isEnding:      state.isTheEnd(), hasEnded: state == listEnds,
		cannotRead: state.isTheEnd() && isHeld && (state == listEnds || !slices.ContainsFunc(f.tries, f.maySignIn)),
		awaitsList: state == listWaitsToEnd && f.isASignInOut(),
	}
	m.reads = m.signedIn && !m.listDue && !m.isEnding
	for _, n := range f.news {
		if n.gap != nil && !slices.Contains(m.answerGaps, n.gap.GapID) {
			m.answerGaps = append(m.answerGaps, n.gap.GapID)
		}
	}
	if a := f.adoption; a != nil && a.result.Gap != nil && !slices.Contains(m.answerGaps, a.result.Gap.GapID) {
		m.answerGaps = append(m.answerGaps, a.result.Gap.GapID)
	}
	return m
}

func (f *follows) pendingGap() bool {
	return slices.ContainsFunc(f.news, func(n *followNews) bool { return n.gap != nil }) || f.adoption != nil && f.adoption.result.Gap != nil
}

func (f *follows) recordIsRead(isRead bool) {
	if !isRead {
		f.dropsEnds(func(*followNews) bool { return true })
		return
	}
	if f.recovering != 0 && f.mail().reads && !f.pendingGap() && !slices.ContainsFunc(f.news, func(n *followNews) bool { return n.listAskIsOver }) {
		f.tell(followNews{listAskIsOver: true, recovery: f.recovering})
	}
}

func (f *follows) confirms(h followBeat) bool {
	if !f.online || !h.listRead || h.gaps || h.answers != f.answers || slices.ContainsFunc(f.news, func(n *followNews) bool { return n.list != nil }) {
		return false
	}
	switch f.state() {
	case listWaitsForNotice, listWaitsForSave, listWaitsForHost:
		return false
	}
	return f.known.at != nil && *f.known.at == native.SessionListBase{LogID: h.list.logID, ListSeq: h.list.seq, Write: h.write}
}

func (f *follows) confirmedAt() time.Time { return f.confirmed }
