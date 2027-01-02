package nativeclient

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/sjawhar/envoy/listenerwire/native"
)

type boxWord int

const (
	boxHandled boxWord = iota
	boxNotNow
	boxNever
)

type boxItem struct {
	key        string
	copy       *native.SessionMailCopy
	gap        *native.SessionMailPageGap
	fault      *mailFault
	state      entryState
	old        bool
	given      uint64
	link       uint64
	page       bool
	slept      bool
	recordOnly bool
	store      string
	givenAt    uint64
	event      *CIEvent
}

type boxCall struct {
	number uint64
	tries  int
	at     time.Time
	beat   bool
	until  time.Time
	stale  bool
}

func (c *boxCall) goes(number uint64, now time.Time, least, most time.Duration, spread func(time.Duration) time.Duration) {
	c.number, c.until, c.stale = number, time.Time{}, false
	c.at = now.Add(spread(doubled(least, c.tries, most)))
	c.tries++
}

func (c *boxCall) connected(now time.Time) {
	c.number, c.tries, c.stale, c.beat = 0, 0, false, false
	c.at = c.earliest(now)
}

func (c *boxCall) earliest(at time.Time) time.Time {
	if c.until.After(at) {
		return c.until
	}
	return at
}

type callKind int

const (
	aRead callKind = iota
	aReceipt
	aRefusal
	aLookup
)

type callTo struct {
	kind  callKind
	store string
}

type boxRefusal struct {
	boxCall
	store   string
	session string
	left    uint64
	leftAs  callTo
	seq     uint64
	went    uint64
	reason  native.SessionRefuseReason
}

type boxLimits struct {
	open                       int
	putOff, repeat, repeatMost time.Duration
	spread                     func(time.Duration) time.Duration
	judge                      func(native.SessionMailCopy) *mailFault
}

type boxRemoval struct {
	copy     native.SessionMailCopy
	isInTurn bool
}

type boxGive struct {
	key   string
	given uint64
}

type boxDue struct {
	gives    []boxGive
	mail     *native.SessionMailRequest
	receipt  *native.SessionReceiptRequest
	refusals []native.SessionRefuseRequest
	lookup   *native.SessionReadOneRequest
	unsafe   bool
}

const (
	readFirst = iota
	readHigher
	readMore
	readGap
	readPutOff
	readGiven
	readAgain
)

type readCounts [readAgain + 1]uint64

type inbox struct {
	*mailbox
	others     map[string]*mailbox
	unpaged    map[string]boxCall
	words      uint64
	isReplaced func(session string) bool
	isGone     func(project string) bool
	ending     bool
	limits     boxLimits
	slept      bool
	answerGaps []string
	waitsUntil time.Time

	online    bool
	reads     bool
	listDue   bool
	sign      uint64
	signRead  bool
	first     listNumber
	items     []*boxItem
	run       uint64
	handing   *boxItem
	handingIn uint64
	given     uint64
	restUntil time.Time
	pauses    map[string]time.Time
	gapHeard  bool
	saved     []native.SessionGapID
	knownGaps map[string]bool
	refusals  map[string]*boxRefusal
	sentAway  map[callTo]boxCall

	calls        uint64
	read         boxCall
	readAfter    *uint64
	othersAfter  map[string]uint64
	readWords    uint64
	receiptWords uint64
	readStore    string
	readReach    uint64
	readWanted   bool
	readForOther bool
	receipt      boxCall
	placeFell    bool
	sent         native.SessionReceiptRequest
	toldHandled  *native.SessionHandled
	receipts     uint64
	beatAt       time.Time
	enteredAt    time.Time
	enteredWith  uint64
	pagedAt      time.Time
	pagedWith    uint64

	readsGone  readCounts
	oldsPutOff bool

	links   uint64
	kept    []*boxItem
	regiven *givenMail

	lookup ciLookup
	asks   *native.SessionReadOneRequest

	full        fullRecord
	wantsRoom   bool
	readForRoom bool
	isSignedIn  bool

	removals []boxRemoval
	removing map[string]bool
	withheld map[string]bool

	settled      uint64
	finished     bool
	sentFinished bool
}

func newInbox(session string, limits boxLimits) *inbox {
	return &inbox{
		mailbox: newMailbox(session), limits: limits, refusals: map[string]*boxRefusal{}, pauses: map[string]time.Time{}, knownGaps: map[string]bool{},
		sentAway: map[callTo]boxCall{}, others: map[string]*mailbox{}, unpaged: map[string]boxCall{}, regiven: newGivenMail(),
		removing: map[string]bool{}, withheld: map[string]bool{}, isGone: func(string) bool { return false },
	}
}

func (b *inbox) connected() {
	for m := range b.boxes() {
		m.connected()
	}
}

func (b *inbox) again() {
	for m := range b.boxes() {
		m.again()
	}
}

func (b *inbox) awaitsPage() bool { return b.anyBox((*mailbox).awaitsPage) }

func (b *inbox) knows(gapID string) bool { return slices.Contains(b.answerGaps, gapID) }

func gapKey(id string) string { return "gap " + id }

func callID(number uint64) string { return fmt.Sprintf("%032x", number) }

func (b *inbox) count(state entryState) (n int) {
	for _, i := range b.items {
		if i.state == state {
			n++
		}
	}
	if state == open {
		n += b.regiven.countOpen()
	}
	return n
}

func (b *inbox) connect(now time.Time) {
	b.run++
	b.links++
	clear(b.withheld)
	b.connected()
	b.online, b.signRead, b.restUntil = true, false, time.Time{}
	b.full, b.wantsRoom, b.readForRoom, b.isSignedIn = fullRecord{}, false, false, false
	b.restart(now, false)
}

func (b *inbox) triesAgain(now time.Time) {
	b.read.at, b.receipt.at = b.read.earliest(now), b.receipt.earliest(now)
	for _, r := range b.refusals {
		r.at = r.earliest(now)
	}
}

func (b *inbox) disconnect() {
	b.run++
	b.connected()
	b.online = false
	b.restart(time.Time{}, false)
}

func (b *inbox) restart(now time.Time, sameConnection bool) {
	b.dropWaiting()
	b.kept = nil
	if sameConnection {
		b.regiven.endsStretches(b.calls, everySession)
	} else {
		b.regiven.leaves(b.calls, everySession)
	}
	for _, i := range b.items {
		i.old = true
	}
	if !sameConnection {
		b.lookup.connected(now)
		b.lookup.tries, b.asks = nil, nil
	}
	for _, c := range []*boxCall{&b.read, &b.receipt} {
		switch {
		case !sameConnection:
			c.connected(now)
		case c.number != 0:
			c.stale = true
		}
	}
	for _, r := range b.refusals {
		if sameConnection {
			if r.number != 0 {
				r.left, r.leftAs = r.number, callTo{aRefusal, r.store}
			}
			r.number = 0
		} else {
			r.connected(now)
		}
	}
}

func (b *inbox) opens(sign uint64, first listNumber) {
	if sign != b.sign {
		b.shuts()
		b.sign, b.signRead, b.restUntil = sign, true, time.Time{}
		b.wantsRoom = false
		b.read.tries, b.read.at = 0, b.read.until
	}
	b.reads, b.first, b.log = true, first, cmp.Or(first.logID, b.log)
}

func (b *inbox) shuts() {
	if b.reads {
		b.reads = false
		b.resets()
		b.kept = nil
		b.regiven.leaves(b.calls, everySession)
	}
}

func (b *inbox) resets() {
	b.again()
	b.dropWaiting()
	b.read.stale = true
}

func (b *inbox) readsAgain(at time.Time) {
	isOwed := b.reading != readingStands && (b.read.number == 0 || b.read.stale)
	b.resets()
	if !isOwed || at.Before(b.restUntil) {
		b.restUntil = at
	}
	if at.Before(b.read.at) {
		b.read.at = b.read.earliest(at)
	}
}

func (b *inbox) isFree(now time.Time) bool {
	return b.count(open) < b.limits.open && b.count(waiting) == 0 && b.count(putOff) == 0 && !now.Before(b.restUntil)
}

func (b *inbox) live(c liveCopy, whole native.SessionMailCopy, now time.Time) {
	if !b.online || b.ending {
		return
	}
	free := b.count(open)+b.count(waiting)+b.slotsTaken() < b.limits.open && b.count(putOff) == 0 && !now.Before(b.waitsUntil) &&
		!slices.ContainsFunc(b.items, func(i *boxItem) bool { return i.state == waiting && (i.page || now.Before(b.pauses[i.key])) })
	b.hearsRemovals(whole)
	if b.arrives(c, b.first, free, b.calls, b.isHeld) == nextInLine {
		b.put(whole, false, now)
	}
	b.readsWhatIsHeardOf(now)
}

func (b *inbox) readsWhatIsHeardOf(now time.Time) {
	if !b.anyBox(func(m *mailbox) bool { return m.reading == readingStands && m.isOwedARead(m.number.Seq, b.isHeld) }) {
		return
	}
	b.again()
	b.read.stale, b.restUntil = true, now
}

func (b *inbox) put(c native.SessionMailCopy, page bool, now time.Time) {
	if c.Kind == native.SessionMailCopyKindProjectRemoved && c.Session != b.session {
		b.isFinished(c.MessageID)
		return
	}
	if b.isOwnRemoval(c) {
		return
	}
	item := &boxItem{key: c.MessageID, copy: &c, page: page, event: eventOf(c)}
	if !b.refusesUnasked(item, now) {
		b.items = append(b.items, item)
	}
}

func (b *inbox) refusesUnasked(i *boxItem, now time.Time) bool {
	i.fault = b.limits.judge(*i.copy)
	i.recordOnly = i.fault != nil && i.fault.isMode && i.page
	if i.recordOnly {
		i.fault = nil
	}
	if i.fault == nil || !i.fault.silent {
		return false
	}
	b.refuse(i, i.fault.reason, now)
	return true
}

func (b *inbox) refuse(i *boxItem, reason native.SessionRefuseReason, now time.Time) {
	for m := range b.boxes() {
		m.keepsNumber(i.key)
	}
	b.isRefusing(i.key)
	b.refusals[i.key] = &boxRefusal{boxCall: boxCall{at: now}, store: b.store, session: i.copy.Session, reason: reason}
}

func (b *inbox) isHeld(id string) bool {
	return b.removing[id] || b.withheld[id] || slices.ContainsFunc(b.items, func(i *boxItem) bool { return i.copy != nil && i.key == id })
}

func (b *inbox) isSaved(i *boxItem) bool { return i.gap != nil && b.knownGaps[i.gap.GapID] }

func (b *inbox) call(c *boxCall, now time.Time) uint64 {
	b.calls++
	c.goes(b.calls, now, b.limits.repeat, b.limits.repeatMost, b.limits.spread)
	return c.number
}

func (c *boxCall) ends(number uint64) bool {
	if number == 0 || c.number != number {
		return false
	}
	c.number = 0
	return true
}

func (c *boxCall) isDue(now time.Time) bool { return !c.beat && !now.Before(c.at) }

func (c *boxCall) refused(r native.SessionCallRefusal, now time.Time, spread func(time.Duration) time.Duration) {
	c.tries = 0
	switch r.Code {
	case native.SessionCallRefusalUnavailable:
		c.until = c.earliest(now.Add(namedWait(waitOf(r.RetryAfterMs).wait, spread)))
		c.at = c.until
	case native.SessionCallRefusalNoList:
	default:
		c.beat = true
	}
}

func (b *inbox) goesTo(to callTo, now time.Time) {
	if _, waits := b.sentAway[to]; waits {
		b.waitsLonger(to, now)
	}
}

func (b *inbox) waitsLonger(to callTo, now time.Time) {
	again := b.sentAway[to]
	again.goes(0, now, b.limits.repeat, b.limits.repeatMost, b.limits.spread)
	b.sentAway[to] = again
}

func (b *inbox) mayGo(kind callKind, now time.Time) bool {
	return !now.Before(b.sentAway[callTo{kind, b.store}].at)
}

func (b *inbox) readNamesStore(now time.Time) bool {
	return b.anyBox(func(m *mailbox) bool { return m.reading == readingStands }) || b.reach != 0 && (b.reading != noReading && !b.signRead || b.mayGo(aRead, now))
}

func (b *inbox) readDue(now time.Time) bool {
	isForOther := b.otherStore || b.readForOther
	if !b.online || !b.mayRead() && !b.wantsRoom || !b.read.isDue(now) || now.Before(b.restUntil) && !isForOther && !b.ending || now.Before(b.until) ||
		b.readNamesStore(now) && !b.mayGo(aRead, now) {
		return false
	}
	if b.wantsRoom && !b.mayRead() {
		return !b.ending
	}
	if b.reading == noReading && !b.isBehind() {
		return !b.ending || b.owes() || b.awaitsPage()
	}
	if b.ending {
		return b.count(open) < b.limits.open && b.awaitsPage()
	}
	if b.handing != nil && b.handingIn == b.run {
		return false
	}
	if b.isBehind() {
		return b.isFree(now)
	}
	return (b.reading == readingAgain || isForOther) && b.count(waiting) < native.SessionMailPageMaxCopies || b.isFree(now) && (b.isMore() || b.regiven.owesRead)
}

func (b *inbox) owes() bool {
	for id := range b.refusals {
		if b.anyBox(func(m *mailbox) bool {
			return m.reading == noReading && m.numberOf(id) != 0 || m.reading != noReading && m.refusalNumber(id, m.number.Seq) != 0
		}) {
			return true
		}
	}
	_, owes := b.confirms()
	return owes || b.anyBox(func(m *mailbox) bool { return m.reading == noReading && m.ownPlace().Seq > m.stands.Seq })
}

func (b *inbox) isMore() bool {
	return b.readWanted || b.rests() || b.otherStore || b.gapHeard || b.anyBox(func(m *mailbox) bool { return m.reach > m.number.Seq })
}

func (b *inbox) next(now time.Time) (due boxDue) {
	b.givesBackWhatIsKept()
	b.withholds()
	if !b.ending {
		if due.gives = b.giveNext(now); len(due.gives) == 0 {
			due.gives = b.givesAgain(now)
		}
		due.lookup, b.asks = b.asks, nil
	}
	if b.readDue(now) {
		due.mail = b.nextRead(now)
	}
	if b.online && !b.isAnyRead() {
		due.receipt = b.makesRoom(now)
	}
	if !b.online || !b.isAnyRead() {
		return due
	}
	longest := func(x, y string) int {
		return cmp.Or(cmp.Compare(b.refusals[x].went, b.refusals[y].went), cmp.Compare(x, y))
	}
	for _, id := range slices.SortedFunc(maps.Keys(b.refusals), longest) {
		r, session, seq := b.refusals[id], "", uint64(0)
		for m := range b.boxes() {
			if at := m.refusalNumber(id, m.number.Seq); m.reading != noReading && at != 0 && (seq == 0 || m.session == r.session) {
				session, seq = m.session, at
			}
		}
		if seq != 0 && (r.store != b.store || r.session != session) {
			r.boxCall, r.store, r.session = boxCall{at: r.earliest(now), until: r.until}, b.store, session
		}
		if seq != 0 && r.isDue(now) && b.mayGo(aRefusal, now) {
			r.seq, r.went = seq, b.calls+1
			b.goesTo(callTo{aRefusal, b.store}, now)
			due.refusals = append(due.refusals, native.SessionRefuseRequest{
				RequestID: callID(b.call(&r.boxCall, now)), MailboxID: b.store, Session: session, Seq: seq, Reason: r.reason,
			})
		}
	}
	due.receipt, due.unsafe = b.nextReceipt(now)
	return due
}

func (b *inbox) countsRead() {
	why := readAgain
	switch {
	case b.reading == noReading:
		why = readFirst
	case b.reach > b.number.Seq:
		why = readHigher
	case b.rests():
		why = readMore
	case b.gapHeard:
		why = readGap
	case b.oldsPutOff:
		why = readPutOff
	case b.regiven.owesRead:
		why = readGiven
	}
	b.readsGone[why]++
	b.oldsPutOff = false
}

func (b *inbox) nextRead(now time.Time) *native.SessionMailRequest {
	b.countsRead()
	b.readAfter, b.othersAfter, b.readWords = nil, map[string]uint64{}, b.words
	request := native.SessionMailRequest{After: map[string]uint64{}}
	if b.reading == readingStands {
		after := b.number.Seq
		b.readAfter, request.After[b.session] = &after, after
	}
	for m := range b.boxes() {
		if m != b.mailbox && m.reading == readingStands && len(b.othersAfter) < mostOtherBoxes {
			b.othersAfter[m.session], request.After[m.session] = m.number.Seq, m.number.Seq
		}
	}
	if b.readNamesStore(now) {
		request.MailboxID, request.Reach = b.store, b.reach
		b.goesTo(callTo{aRead, b.store}, now)
	}
	b.readForOther = b.readForOther || b.otherStore
	b.gapHeard, b.otherStore = false, false
	b.readForRoom, b.wantsRoom = !b.mayRead(), false
	b.readWanted, b.readReach, b.readStore = true, request.Reach, b.store
	request.RequestID = callID(b.call(&b.read, now))
	return &request
}

func (b *inbox) receiptGoesTo(store, log string, gaps []native.SessionGapID, now time.Time) {
	for m := range b.boxes() {
		m.shown = 0
	}
	b.goesTo(callTo{aReceipt, store}, now)
	b.sent = native.SessionReceiptRequest{
		RequestID: callID(b.call(&b.receipt, now)), MailboxID: store, LogID: log, Places: map[string]native.SessionPlace{}, Gaps: gaps,
	}
	b.placeFell, b.receiptWords = false, b.words
	b.sentFinished, b.finished = b.sentFinished || b.finished, false
}

func (b *inbox) nextReceipt(now time.Time) (request *native.SessionReceiptRequest, unsafe bool) {
	_, wanted := b.confirms()
	isFurther := func(m *mailbox) bool {
		at, _ := m.place()
		return at.Seq > m.sentMost && (m == b.mailbox || m.sentMost != 0)
	}
	if b.placeFell && b.anyBox(isFurther) {
		b.receipt, b.placeFell = boxCall{at: now}, false
	}
	if !wanted || !b.receipt.isDue(now) || !b.mayGo(aReceipt, now) {
		return nil, false
	}
	if b.anyBox(func(m *mailbox) bool { at, _ := m.place(); return m.reading != noReading && !b.isSafe(m, at) }) {
		b.receipt.at = now.Add(b.limits.spread(doubled(b.limits.repeat, b.receipt.tries, b.limits.repeatMost)))
		b.receipt.tries++
		if b.anyBox(func(m *mailbox) bool { return m.reading == readingStands }) {
			b.readsAgain(b.receipt.at)
		}
		return nil, true
	}
	b.receiptGoesTo(b.store, b.log, b.owedGaps(), now)
	b.sent.GivenAgain = b.regiven.finished()
	for m := range b.boxes() {
		if at, _ := m.place(); m.reading != noReading && at.Seq != 0 {
			b.sent.Places[m.session] = at
			m.sentMost = max(m.sentMost, at.Seq)
		}
	}
	if !sameHandled(b.handled, b.toldHandled) {
		b.sent.Handled = b.handled
	}
	sent := b.sent
	return &sent, false
}

func sameHandled(a, b *native.SessionHandled) bool {
	return a == b || a != nil && b != nil && *a == *b
}

func (b *inbox) confirms() (at spot, wanted bool) {
	at, _ = b.place()
	moves := b.anyBox(func(m *mailbox) bool { _, moves := m.place(); return moves })
	return at, moves || len(b.owedGaps())+len(b.regiven.finished()) > 0 || !sameHandled(b.handled, b.toldHandled)
}

func (b *inbox) owedGaps() []native.SessionGapID {
	return slices.DeleteFunc(slices.Clone(b.saved), func(g native.SessionGapID) bool { return b.knows(g.GapID) })
}

func (b *inbox) isSafe(m *mailbox, at spot) bool {
	if at.Seq == 0 {
		return true
	}
	isUpToIt := func(seq uint64) bool { return seq != 0 && seq <= at.Seq }
	for _, i := range b.items {
		if i.copy != nil && isUpToIt(m.numberOf(i.key)) {
			return false
		}
	}
	for id := range b.refusals {
		if isUpToIt(m.known[id].lowest(m.belongs)) {
			return false
		}
	}
	return m.isWithin(at)
}

func (b *inbox) giveNext(now time.Time) (gives []boxGive) {
	if b.handing != nil {
		return nil
	}
	if at := slices.IndexFunc(b.items, func(i *boxItem) bool { return i.state == putOff }); at >= 0 && !b.isHeldBack(b.items[at], now) {
		for _, i := range b.items {
			if i.state == putOff {
				i.state = waiting
			}
		}
	}
	for b.count(open)+b.slotsTaken() < b.limits.open {
		at := slices.IndexFunc(b.items, func(i *boxItem) bool { return i.state != open })
		if at < 0 || b.items[at].state == putOff || b.isHeldBack(b.items[at], now) || b.items[at].session() == b.session && now.Before(b.waitsUntil) {
			return nil
		}
		i := b.items[at]
		if i.copy != nil && b.refusesUnasked(i, now) {
			b.items = slices.Delete(b.items, at, at+1)
			continue
		}
		if i.fault == nil && i.event.lacksText() {
			if b.asksForText(i.key, *i.copy, now) {
				return nil
			}
			i.event = i.event.without(CIEventUnavailable)
		}
		delete(b.pauses, i.key)
		i.state, i.store, i.link = open, b.store, b.links
		b.countsCopy(i)
		b.given++
		i.given = b.given
		b.handing, b.handingIn = i, b.run
		return []boxGive{{i.key, i.given}}
	}
	return nil
}

func everySession(string) bool { return true }

func (b *inbox) givesAgain(now time.Time) []boxGive {
	for b.handing == nil && b.count(open)+b.slotsTaken() < b.limits.open {
		i := b.regiven.next(now)
		if i == nil {
			return nil
		}
		if c := i.copy.SessionMailCopy; c.Kind == native.SessionMailCopyKindProjectRemoved || b.limits.judge(c) != nil {
			b.regiven.finishes(i.key)
			b.finished = true
			continue
		}
		if i.event.lacksText() {
			if b.asksForText(i.key, i.copy.SessionMailCopy, now) {
				return nil
			}
			i.event = i.event.without(CIEventUnavailable)
		}
		b.given++
		i.state, i.isOld, i.given = open, false, b.given
		b.handing, b.handingIn = b.givenItem(i), b.run
		return []boxGive{{i.key, i.given}}
	}
	return nil
}

func (b *inbox) givenItem(i *givenItem) *boxItem {
	return &boxItem{key: i.key, copy: &i.copy.SessionMailCopy, state: open, given: i.given, store: b.store, givenAt: i.copy.GivenAt, event: i.event}
}

func (b *inbox) itemAt(key string) *boxItem {
	if at := slices.IndexFunc(b.items, func(i *boxItem) bool { return i.key == key }); at >= 0 {
		return b.items[at]
	}
	if i := b.regiven.item(key); i != nil && !i.isGone {
		return b.givenItem(i)
	}
	return nil
}

func (b *inbox) isHeldBack(i *boxItem, now time.Time) bool {
	until, wasPutOff := b.pauses[i.key]
	return now.Before(until) || wasPutOff && slices.ContainsFunc(b.items, func(o *boxItem) bool {
		return o.state == open && o.store == b.store && o.session() == i.session() && b.isLater(o, i)
	})
}

func (b *inbox) isLater(i, than *boxItem) bool {
	if i.gap != nil || than.gap != nil {
		return slices.Index(b.items, i) > slices.Index(b.items, than)
	}
	m := b.boxOf(i.session())
	return m != nil && cmp.Or(m.numberOf(i.key), i.copy.Seq) > cmp.Or(m.numberOf(than.key), than.copy.Seq)
}

func (b *inbox) forgetsPauses(now time.Time) {
	if b.reading != readingStands || b.isMore() {
		return
	}
	maps.DeleteFunc(b.pauses, func(key string, until time.Time) bool {
		return !now.Before(until) && b.known[key] == nil && !slices.ContainsFunc(b.items, func(i *boxItem) bool { return i.key == key })
	})
}

func (b *inbox) countsCopy(i *boxItem) {
	m := b.boxOf(i.session())
	switch {
	case i.copy == nil || i.given != 0 || m == nil:
	case i.page:
		m.came[0]++
	default:
		m.came[1]++
	}
}

func (b *inbox) gave(key string, given uint64, failed bool, now time.Time) {
	if b.handing == nil || b.handing.key != key || b.handing.given != given {
		return
	}
	b.handing = nil
	if g := b.regiven.openItem(key, given); g != nil && failed {
		b.regiven.said(g, boxNotNow, b.calls, now.Add(b.limits.putOff))
	}
	switch i := b.openItem(key, given); {
	case i == nil:
	case failed:
		b.answers(i, boxNotNow, native.SessionRefuseReason{}, now)
	case i.copy != nil:
		b.isHad(key)
	}
}

func (b *inbox) openItem(key string, given uint64) *boxItem {
	at := slices.IndexFunc(b.items, func(i *boxItem) bool { return i.key == key && i.state == open && i.given == given })
	if at < 0 {
		return nil
	}
	return b.items[at]
}

func (b *inbox) said(key string, given uint64, word boxWord, reason native.SessionRefuseReason, now time.Time) {
	if g := b.regiven.openItem(key, given); g != nil {
		b.finished = b.finished || word != boxNotNow
		b.regiven.said(g, word, b.calls, now.Add(b.limits.putOff))
		return
	}
	i := b.openItem(key, given)
	if i == nil {
		return
	}
	if i.copy != nil {
		b.isHad(key)
	}
	b.answers(i, word, reason, now)
}

func (b *inbox) answers(i *boxItem, word boxWord, reason native.SessionRefuseReason, now time.Time) {
	if word == boxNever && (i.gap != nil || i.fault != nil) {
		word = boxNotNow
	}
	if word == boxNotNow && !b.isSaved(i) {
		b.putsOff(i, now)
		return
	}
	b.items = slices.DeleteFunc(b.items, func(old *boxItem) bool { return old == i })
	switch {
	case i.gap != nil:
		if !b.isSaved(i) {
			b.savesGap(native.SessionGapID{Session: i.gap.Session, GapID: i.gap.GapID})
			b.finished = true
		}
	case i.fault != nil:
		b.refuse(i, i.fault.reason, now)
		b.readsWhatIsHeardOf(now)
	case word == boxNever:
		b.refuse(i, reason, now)
		b.readsWhatIsHeardOf(now)
	default:
		b.isHandled(i.key)
		b.finished = true
	}
}

func (b *inbox) savesGap(id native.SessionGapID) {
	b.knownGaps[id.GapID] = true
	if !slices.Contains(b.saved, id) {
		b.saved = append(b.saved, id)
	}
}

func (b *inbox) answerGapIsSaved(id native.SessionGapID) {
	b.savesGap(id)
	b.sent.Gaps = slices.DeleteFunc(slices.Clone(b.sent.Gaps), func(sent native.SessionGapID) bool { return sent == id })
	b.items = slices.DeleteFunc(b.items, func(i *boxItem) bool { return b.isSaved(i) && i.state != open })
}

func (b *inbox) putsOff(i *boxItem, now time.Time) {
	forgets := func() {
		b.items = slices.DeleteFunc(b.items, func(old *boxItem) bool { return old == i })
	}
	m := b.boxOf(i.session())
	if i.copy != nil && m == nil {
		forgets()
		b.readsWhatIsHeardOf(now)
		return
	}
	b.pauses[i.key] = now.Add(b.limits.putOff)
	if i.copy != nil {
		seq := m.numberOf(i.key)
		if !m.isShownHere(i.key) {
			forgets()
			b.keeps(i)
			b.readsWhatIsHeardOf(now)
			return
		}
		m.hears(seq)
		if m == b.mailbox && b.isBehind() {
			forgets()
			b.keeps(i)
			return
		}
	}
	i.state = putOff
	isAgain := b.reading == readingAgain
	if m != nil {
		isAgain = m.reading == readingAgain
	}
	if i.old || isAgain {
		b.oldsPutOff = true
		if isAgain && b.signRead {
			forgets()
			return
		}
		b.readsAgain(b.pauses[i.key])
	}
}

func (b *inbox) dropWaiting() {
	b.drops(func(i *boxItem) bool { return i.state != open })
}

func (b *inbox) drops(is func(*boxItem) bool) {
	b.items = slices.DeleteFunc(b.items, func(i *boxItem) bool {
		if !is(i) {
			return false
		}
		if i.given != 0 {
			b.keeps(i)
		}
		return true
	})
}

func (b *inbox) keeps(i *boxItem) {
	if i.copy != nil && i.link == b.links && i.store == b.store {
		b.kept = append(slices.DeleteFunc(b.kept, func(k *boxItem) bool { return k.key == i.key }), i)
	}
}

func (b *inbox) keepsPage(p native.SessionMailPage) {
	if p.MailboxID != b.store || !b.mayRead() || b.readForRoom {
		return
	}
	for _, c := range p.Copies {
		isKept := slices.ContainsFunc(b.kept, func(i *boxItem) bool { return i.key == c.MessageID })
		if isKept || len(b.kept) >= native.SessionMailPageMaxCopies || c.Kind == native.SessionMailCopyKindProjectRemoved || b.boxOf(c.Session) == nil || !b.isNew(c.MessageID, b.isHeld) {
			continue
		}
		b.kept = append(b.kept, &boxItem{key: c.MessageID, copy: &c, state: waiting, page: true, link: b.links, store: b.store, event: eventOf(c)})
	}
}

func (b *inbox) givesBackWhatIsKept() {
	b.kept = slices.DeleteFunc(b.kept, func(i *boxItem) bool {
		at := slices.IndexFunc(b.items, func(o *boxItem) bool { return o.copy != nil && o.key == i.key })
		if at >= 0 && b.items[at].given == 0 {
			b.items[at].given, b.items[at].link, b.items[at].store = i.given, i.link, i.store
		}
		return at >= 0
	})
	if !b.until.IsZero() {
		return
	}
	var back []*boxItem
	b.kept = slices.DeleteFunc(b.kept, func(i *boxItem) bool {
		m := b.boxOf(i.session())
		if m != nil && (m.reading != readingStands || b.more) {
			return false
		}
		hasPassed := i.given == 0 && m != nil && i.copy.Seq <= m.number.Seq && !m.isOthers(i.key, i.copy.Seq)
		if m != nil && !hasPassed && b.isNew(i.key, b.isHeld) {
			back = append(back, i)
		}
		return true
	})
	for _, i := range back {
		if b.known[i.key] == nil {
			b.known[i.key] = &message{}
		}
		i.old, i.state = false, waiting
		if i.given != 0 {
			i.state = putOff
		}
		at := slices.IndexFunc(b.items, func(o *boxItem) bool { return o.state != open && o.copy != nil && b.goesBefore(i, o) })
		if at < 0 {
			at = len(b.items)
		}
		b.items = slices.Insert(b.items, at, i)
	}
}

func (b *inbox) goesBefore(i, other *boxItem) bool {
	if i.session() == other.session() {
		return i.copy.Seq < other.copy.Seq || i.copy.Seq == other.copy.Seq && i.given != 0
	}
	return i.session() != b.session && other.session() == b.session
}

func (b *inbox) paged(number uint64, a *native.SessionCallAnswer[native.SessionMailPage], now time.Time) (counts bool, err error) {
	if a == nil || !b.read.ends(number) {
		return false, nil
	}
	learned, named := b.store != b.readStore, b.readAfter != nil || len(b.othersAfter) > 0 || b.readReach != 0
	stale := b.read.stale || a.Result != nil && (learned && a.Result.MailboxID != b.store || b.lacksOneThatCame(*a.Result) || b.readForRoom && !a.Result.GapsFull)
	isElsewhere := a.Result != nil && named && a.Result.MailboxID != b.readStore ||
		a.Refusal != nil && !named && a.Refusal.Code == native.SessionCallRefusalOtherMailbox
	if isElsewhere {
		if stale {
			b.read.at = now
		}
		return false, errOtherStore
	}
	if a.Result != nil {
		b.hearsRemovals(a.Result.Copies...)
		b.pagedAt, b.pagedWith = now, b.calls
		if named && pageFault(b.session, *a.Result, b.readAfter, b.isFurtherElsewhere(*a.Result)) == nil {
			delete(b.sentAway, callTo{aRead, b.readStore})
		}
	}
	switch r := a.Refusal; {
	case r != nil && r.Code == native.SessionCallRefusalOtherMailbox:
		if b.isElsewhere(&b.read, callTo{aRead, b.readStore}, number, r.MailboxID, now) || stale {
			b.read.at = now
		}
		return false, nil
	case r != nil:
		b.read.refused(*r, now, b.limits.spread)
		return !stale, nil
	case a.Result.GapsFull:
		b.read.refused(native.SessionCallRefusal{Code: native.SessionCallRefusalUnavailable, RetryAfterMs: a.Result.RetryAfterMs}, now, b.limits.spread)
		b.gapsStand(a.Result.Gaps)
		if stale {
			b.gapsAreDropped(*a.Result, b.calls)
		} else {
			b.takesFullRecord(*a.Result)
			b.takesGaps(a.Result.Gaps, b.slept || !b.isSignedIn)
		}
		return false, nil
	case stale:
		if b.store == "" {
			b.enters(a.Result.MailboxID)
		}
		b.pageIsDropped(*a.Result, b.readAfter, b.calls)
		if b.store == a.Result.MailboxID {
			for _, m := range b.others {
				m.pageIsDropped(partOf(*a.Result, m), b.afterOf(m), b.calls)
			}
		}
		b.keepsPage(*a.Result)
		b.gapsStand(a.Result.Gaps)
		b.read = boxCall{at: now}
		if b.store == a.Result.MailboxID {
			b.until = b.waitUntil(a.Result.RetryAfterMs, now)
		}
		return false, nil
	}
	store, isFurther := b.store, b.isFurtherElsewhere(*a.Result)
	if err := pageFault(b.session, *a.Result, b.readAfter, isFurther); err != nil {
		return false, err
	}
	words := b.readWords
	if b.moved(a.Result.MailboxID) {
		b.beginOthers()
		words = b.words
	}
	b.nowRead(maps.Keys(a.Result.Through), words, a.Result.MoreMailboxes == 0)
	fresh, err := b.page(*a.Result, b.readAfter, b.waitUntil(a.Result.RetryAfterMs, now), number, b.readReach, isFurther, b.isHeld)
	if err != nil {
		return false, err
	}
	if b.reading == readingStands {
		b.restUntil, b.signRead = time.Time{}, false
	}
	if store != "" && store != b.store {
		b.entersStore(now)
	}
	fresh = inOrderOf(*a.Result, append(fresh, b.pagesOthers(*a.Result, number)...))
	if _, named := a.Result.Through[b.session]; !named && len(b.others) > 0 {
		b.holdsOwn()
	}
	if len(a.Result.Gaps) > 0 {
		b.gapHeard = false
	}
	if at := a.Result.Through[b.session].Seq; b.readAfter == nil || isFurther || at > *b.readAfter || !b.isShort(*a.Result, b.readReach) {
		b.read, b.readWanted, b.readForOther = boxCall{at: now}, false, false
	}
	if i := b.handing; i != nil && (slices.ContainsFunc(a.Result.Copies, func(c native.SessionMailCopy) bool { return c.MessageID == i.key }) ||
		slices.ContainsFunc(a.Result.Gaps, func(g native.SessionMailPageGap) bool { return gapKey(g.GapID) == i.key })) {
		b.handingIn = b.run
	}
	b.gapsStand(a.Result.Gaps)
	b.takesGaps(a.Result.Gaps, b.slept)
	b.regiven.takes(number, slices.DeleteFunc(slices.Clone(a.Result.GivenAgain), func(c native.SessionGivenCopy) bool { return b.boxOf(c.Session) == nil }))
	for _, c := range fresh {
		b.put(c, true, now)
	}
	b.forgetsPauses(now)
	b.readsWhatIsHeardOf(now)
	b.forget()
	return true, nil
}

func (b *inbox) isReadToTheEnd() bool {
	return b.reading == readingStands && b.pastGaps && len(b.answerGaps) == 0 &&
		!slices.ContainsFunc(b.items, func(i *boxItem) bool { return i.gap != nil && i.gap.Session == b.session && !b.isSaved(i) })
}

func (b *inbox) isOwnRead() bool {
	return b.reading == readingStands && !b.rests() && b.reach <= b.number.Seq
}

func (b *inbox) forget() {
	if b.read.number == 0 && b.reading == readingStands {
		settled := map[*messages]uint64{}
		for m := range b.boxes() {
			if m.reading == readingStands {
				settled[m.messages] = m.answered()
			}
		}
		b.forgets(settled, b.isOwnRead(), b.isHeld)
	}
}

func (b *inbox) gapsStand(gaps []native.SessionMailPageGap) {
	for _, g := range gaps {
		if !b.knownGaps[g.GapID] {
			continue
		}
		b.savesGap(native.SessionGapID{Session: g.Session, GapID: g.GapID})
		b.sent.Gaps = slices.DeleteFunc(slices.Clone(b.sent.Gaps), func(told native.SessionGapID) bool { return told.GapID == g.GapID })
	}
}

func (b *inbox) takesGaps(gaps []native.SessionMailPageGap, areAsleep bool) {
	for _, g := range gaps {
		if b.knows(g.GapID) || b.knownGaps[g.GapID] ||
			slices.ContainsFunc(b.items, func(i *boxItem) bool { return i.key == gapKey(g.GapID) }) {
			continue
		}
		slept := areAsleep && g.Session == b.session && g.Kind == native.SessionMailGapKindLost
		b.items = append(b.items, &boxItem{key: gapKey(g.GapID), gap: &g, page: true, slept: slept})
	}
}

func (b *inbox) waitUntil(wait uint64, now time.Time) time.Time {
	if wait == 0 {
		return time.Time{}
	}
	return now.Add(namedWait(waitOf(wait).wait, b.limits.spread))
}

func (b *inbox) moves(store string, now time.Time) (moved bool) {
	if !b.moved(store) {
		return false
	}
	b.otherStore = false
	b.entersStore(now)
	b.beginOthers()
	return true
}

func (b *inbox) isOutdated(asked time.Time) bool {
	return asked.Before(b.enteredAt) || !b.until.IsZero() && asked.Before(b.pagedAt)
}

func (b *inbox) isOlder(call uint64) bool {
	return call <= b.enteredWith || !b.until.IsZero() && call <= b.pagedWith
}

func (b *inbox) isElsewhere(c *boxCall, to callTo, call uint64, store string, now time.Time) (goesAgain bool) {
	if store == to.store {
		return false
	}
	if _, waits := b.sentAway[to]; !waits {
		b.waitsLonger(to, now)
	}
	c.tries = 0
	if !b.isOlder(call) {
		return b.moves(store, now)
	}
	b.otherStore = b.otherStore || store != b.store
	return true
}

func (b *inbox) entersStore(now time.Time) {
	b.run++
	b.enteredAt, b.enteredWith, b.restUntil = now, b.calls, time.Time{}
	b.readForOther = false
	if b.placeFell {
		b.receipt, b.placeFell = boxCall{at: now}, false
	}
	b.restart(now, true)
}

func (b *inbox) receipted(number uint64, a *native.SessionCallAnswer[native.SessionPlaces], now time.Time) {
	if a == nil || !b.receipt.ends(number) {
		return
	}
	to, stale := callTo{aReceipt, b.sent.MailboxID}, b.receipt.stale
	if a.Result != nil && a.Result.MailboxID != b.sent.MailboxID {
		if stale {
			b.receipt.at = now
		}
		return
	}
	if a.Refusal == nil {
		delete(b.sentAway, to)
	}
	switch r := a.Refusal; {
	case r != nil && r.Code == native.SessionCallRefusalOtherMailbox:
		if b.isElsewhere(&b.receipt, to, number, r.MailboxID, now) || stale {
			b.receipt.at = now
		}
	case r != nil:
		b.receipt.refused(*r, now, b.limits.spread)
	case stale:
		b.receipt = boxCall{at: now}
	default:
		b.isReceived(*a.Result, now)
	}
}

func (b *inbox) isReceived(p native.SessionPlaces, now time.Time) {
	b.receipts++
	if b.sentFinished {
		b.settled++
		b.sentFinished = false
	}
	b.gapHeard = b.gapHeard && len(b.sent.Gaps) == 0
	if b.sent.Handled != nil {
		b.toldHandled = b.sent.Handled
	}
	b.saved = slices.DeleteFunc(b.saved, func(g native.SessionGapID) bool { return slices.Contains(b.sent.Gaps, g) })
	b.regiven.confirms(b.sent.GivenAgain, b.calls)
	isLower := false
	for m := range b.boxes() {
		place, isRead := p.Places[m.session]
		if isRead {
			m.takesStand(place)
		}
		at, _ := m.place()
		stands := uint64(0)
		if isRead {
			stands = m.stands.Seq
		}
		isLower = isLower || (isRead || m == b.mailbox) && stands < max(min(at.Seq, m.sentMost), b.sent.Places[m.session].Seq)
	}
	b.forget()
	b.changesRead(maps.Keys(p.Places), b.receiptWords, now)
	if isLower {
		b.placeFell = true
	} else {
		b.receipt = boxCall{at: now}
	}
}

func (b *inbox) refusalAnswered(id string, number uint64, a *native.SessionCallAnswer[native.SessionRefuseResult], now time.Time) {
	r := b.refusals[id]
	if r != nil && a != nil && number == r.left && a.Refusal == nil {
		delete(b.sentAway, r.leftAs)
		if r.number == 0 {
			r.boxCall = boxCall{at: r.earliest(now), until: r.until}
		}
	}
	if r == nil || a == nil || !r.ends(number) {
		return
	}
	switch refusal := a.Refusal; {
	case refusal != nil && refusal.Code == native.SessionCallRefusalOtherMailbox:
		if b.isElsewhere(&r.boxCall, callTo{aRefusal, r.store}, number, refusal.MailboxID, now) {
			r.at = r.earliest(now)
		}
	case refusal != nil:
		r.refused(*refusal, now, b.limits.spread)
	default:
		delete(b.sentAway, callTo{aRefusal, r.store})
		delete(b.refusals, id)
		if m := b.boxOf(r.session); m != nil {
			m.isRefused(id, r.seq)
		} else {
			b.isFinished(id)
		}
		b.settled++
		b.finished = true
	}
}

type boxBeat struct {
	at       time.Time
	unknown  bool
	store    string
	newest   uint64
	others   map[string]uint64
	words    uint64
	gaps     bool
	again    bool
	receipts uint64
	confirms bool
}

func (b *inbox) freed(now time.Time) {
	release := func(c *boxCall) {
		if c.beat {
			c.beat, c.at = false, now
		}
	}
	release(&b.read)
	release(&b.receipt)
	release(&b.lookup.boxCall)
	for _, r := range b.refusals {
		release(&r.boxCall)
	}
}

func (b *inbox) beats(h boxBeat, now time.Time) {
	if !h.at.After(b.beatAt) {
		return
	}
	b.beatAt = h.at
	if !b.online || h.unknown {
		return
	}
	switch {
	case h.store == b.store:
	case b.store == "":
		b.enters(h.store)
	case b.isOutdated(h.at):
		b.otherStore = true
		return
	default:
		b.moves(h.store, now)
	}
	b.changesRead(maps.Keys(h.others), h.words, now)
	b.hears(h.newest)
	for session, m := range b.others {
		m.hears(h.others[session])
	}
	hasGap := len(b.answerGaps) > 0 || slices.ContainsFunc(b.items, func(i *boxItem) bool { return i.gap != nil })
	if h.again && h.receipts == b.receipts {
		b.regiven.hears(b.calls)
	}
	if h.gaps && !hasGap && len(b.saved) == 0 && h.receipts == b.receipts {
		b.gapHeard = true
	}
	if h.confirms && !h.gaps && !hasGap && b.hostHasAll(h.newest) {
		for m := range b.boxes() {
			if m == b.mailbox || m.reading == readingStands {
				m.nothingMissing = h.at
			}
		}
	}
}

func (b *inbox) hostHasAll(newest uint64) bool {
	return b.reading == readingStands && newest <= b.number.Seq && !b.isMore() &&
		b.handing == nil && b.count(waiting) == 0 && b.count(putOff) == 0 && len(b.withheld) == 0
}

func (b *inbox) wake(now time.Time) (at time.Time) {
	soon := func(t time.Time) {
		if t.After(now) && (at.IsZero() || t.Before(at)) {
			at = t
		}
	}
	soon(b.restUntil)
	soon(b.waitsUntil)
	for _, i := range b.items {
		soon(b.pauses[i.key])
	}
	for _, i := range b.regiven.items {
		if !i.isGone && i.state != open {
			soon(i.until)
		}
	}
	soon(b.until)
	if b.isAsked(b.lookup.key) {
		soon(b.lookup.silenceIsOver)
		soon(b.lookup.at)
		soon(b.lookup.until)
	}
	if b.online {
		soon(b.read.at)
		soon(b.receipt.at)
		for to, again := range b.sentAway {
			if to.store == b.store {
				soon(again.at)
			}
		}
		for _, r := range b.refusals {
			soon(r.at)
		}
	}
	return at
}
