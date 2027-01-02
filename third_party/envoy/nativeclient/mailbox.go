package nativeclient

import (
	"errors"
	"math"
	"slices"
	"time"

	"github.com/sjawhar/envoy/listenerwire/native"
)

type spot = native.SessionPlace

type reading int

const (
	noReading reading = iota
	readingStands
	readingAgain
)

type seenCopy struct {
	spot
	id string
}

type listNumber struct {
	logID string
	seq   uint64
}

type liveCopy struct {
	seenCopy
	store  string
	before uint64
	list   listNumber
	isGap  bool
}

type fate int

const (
	dropped fate = iota
	alreadyKnown
	nextInLine
)

var (
	errNoProgress = errors.New("the page says that there is more, and reaches no further than the one before it")
	errNoMailbox  = errors.New("the page does not name the session's mailbox, and names neither more nor a wait")
	errOtherStore = errors.New("the answer is of another mailbox than the read named, or names one for a read that named none")
)

type mailbox struct {
	*messages
	session string

	otherStore bool
	reading    reading
	number     spot
	shown      uint64
	stands     spot
	reach      uint64
	more       bool
	isBelow    bool
	until      time.Time
	pastGaps   bool
	sentMost   uint64

	came           [2]uint64
	nothingMissing time.Time
}

func newMailbox(session string) *mailbox {
	return &mailbox{messages: newMessages(), session: session}
}

func (m *mailbox) connected() {
	m.reach = max(m.reach, m.number.Seq)
	m.reading, m.number = noReading, spot{}
	m.sentMost = min(m.sentMost, m.stands.Seq)
}

func (m *mailbox) moved(store string) bool {
	if store == m.store {
		return false
	}
	m.enters(store)
	m.connected()
	m.stands, m.reach, m.sentMost = spot{}, 0, 0
	m.more, m.isBelow, m.until = false, false, time.Time{}
	return true
}

func (m *mailbox) hears(seq uint64) {
	if seq > m.number.Seq {
		m.reach = max(m.reach, seq)
	}
}

func (m *mailbox) again() {
	if m.reading == readingStands {
		m.reading, m.reach = readingAgain, max(m.reach, m.number.Seq)
	}
}

func (m *mailbox) rests() bool { return m.more || m.isBelow || !m.until.IsZero() }

func (m *mailbox) arrives(c liveCopy, first listNumber, free bool, read uint64, isHeld func(string) bool) fate {
	if m.store == "" {
		m.enters(c.store)
	}
	if c.store != m.store {
		m.otherStore = true
		m.hearsOf(c.id, c.store, c.spot, read)
		return dropped
	}
	fits := m.reading == readingStands && !m.more && m.until.IsZero() && !c.isGap && c.before == m.number.Seq && c.Seq > m.number.Seq &&
		c.list.logID == first.logID && c.list.seq >= first.seq
	if fits && free {
		isNew := m.isNew(c.id, isHeld)
		m.hearsOf(c.id, c.store, c.spot, read)
		m.shows(c.id, c.spot, read)
		m.number = c.spot
		if isNew {
			return nextInLine
		}
		return alreadyKnown
	}
	m.hears(c.Seq)
	m.hearsOf(c.id, c.store, c.spot, read)
	return dropped
}

func (m *mailbox) isShort(p native.SessionMailPage, asked uint64) bool {
	through, named := p.Through[m.session]
	return named && through.Seq < asked && !p.More && p.RetryAfterMs == 0
}

func pageFault(session string, p native.SessionMailPage, after *uint64, isFurther bool) error {
	through, named := p.Through[session]
	switch {
	case isFurther:
	case !named && !p.More && p.RetryAfterMs == 0:
		return errNoMailbox
	case p.More && (after == nil && !named || after != nil && through.Seq <= *after):
		return errNoProgress
	}
	return nil
}

func (m *mailbox) page(p native.SessionMailPage, after *uint64, until time.Time, read, asked uint64, isFurther bool, isHeld func(string) bool) (fresh []native.SessionMailCopy, err error) {
	if err := pageFault(m.session, p, after, isFurther); err != nil {
		return nil, err
	}
	through, named := p.Through[m.session]
	more := p.More || m.isShort(p, asked)
	isNext := func(c native.SessionMailCopy) bool { return c.Session == m.session && (after == nil || c.Seq > *after) }
	m.moved(p.MailboxID)
	m.log = p.LogID
	if named && after == nil {
		m.reading, m.number, m.began = readingStands, through, read
		m.standsBelow(p)
	}
	if through.Seq > m.number.Seq || through.Seq == m.number.Seq && m.isNewer(through, m.number) {
		m.number = through
	}
	if named {
		from := uint64(0)
		if after != nil {
			from = *after
		}
		m.passes(from, through.Seq, read, isHeld)
		m.pastGaps = after != nil && (m.pastGaps || through.Seq > *after) || !more && p.RetryAfterMs == 0 ||
			slices.ContainsFunc(p.Copies, isNext)
	}
	if through.Seq != 0 {
		m.takesPlace(through)
	}
	for _, c := range p.Copies {
		if !isNext(c) {
			continue
		}
		if m.isNew(c.MessageID, isHeld) && !slices.ContainsFunc(fresh, func(f native.SessionMailCopy) bool { return f.MessageID == c.MessageID }) {
			fresh = append(fresh, c)
		}
		m.othersAt(c.MessageID, m.store, c.Seq, func(other string, old *messageCopy) {
			isTaken := old.heardWith < read
			old.isDoubted = old.isDoubted || isTaken
			old.isOthers = old.isOthers || isTaken && !isHeld(other)
		})
		m.shows(c.MessageID, spot{Seq: c.Seq, LogID: c.LogID, LogSeq: c.LogSeq}, read)
	}
	m.more, m.isBelow, m.until = p.More, more && !p.More, until
	if named && m.reach <= m.number.Seq {
		m.reach = 0
	}
	return fresh, nil
}

func (m *mailbox) pageIsDropped(p native.SessionMailPage, after *uint64, read uint64) {
	isPresent := p.MailboxID == m.store
	if _, named := p.Through[m.session]; named && after == nil && isPresent {
		m.standsBelow(p)
	}
	for _, c := range p.Copies {
		if c.Session != m.session {
			continue
		}
		at := spot{Seq: c.Seq, LogID: c.LogID, LogSeq: c.LogSeq}
		if isPresent {
			m.hears(c.Seq)
		}
		m.hearsOf(c.MessageID, p.MailboxID, at, read)
	}
	m.gapsAreDropped(p, read)
}

func (m *mailbox) gapsAreDropped(p native.SessionMailPage, read uint64) {
	for _, g := range p.Gaps {
		if g.Session == m.session && g.MailboxID == p.MailboxID && g.LastLost != 0 {
			m.hearsOf(withoutID, p.MailboxID, spot{Seq: g.LastLost}, read)
		}
	}
}

func (m *mailbox) standsBelow(p native.SessionMailPage) {
	low := p.Through[m.session].Seq + 1
	if i := slices.IndexFunc(p.Copies, func(c native.SessionMailCopy) bool { return c.Session == m.session }); i >= 0 {
		low = min(low, p.Copies[i].Seq)
	}
	if m.shown == 0 || low < m.shown {
		m.shown = low
	}
	if low <= m.stands.Seq {
		m.stands = m.placeBelow(low)
	}
}

func (m *mailbox) takesStand(place spot) {
	if m.shown != 0 && m.shown <= place.Seq {
		place = m.placeBelow(m.shown)
	}
	m.stands = place
}

func (m *mailbox) place() (at spot, moves bool) {
	at = m.placeWithin(m.number)
	return at, at.Seq > m.stands.Seq
}

func (m *mailbox) isWithin(at spot) bool {
	return m.reading != noReading && at.Seq <= m.number.Seq && (at == m.number || m.hasPlace(at))
}

func (m *mailbox) awaitsPage() bool {
	if isMore := m.reading != readingStands || m.rests() || m.reach > m.number.Seq; !isMore {
		return false
	}
	unread := uint64(math.MaxUint64)
	for id, k := range m.known {
		if seq := k.numberIn(m.store); id != withoutID && k.end == endNone && seq != 0 {
			unread = min(unread, seq)
		}
	}
	for _, k := range m.known {
		isOpen := k.lowest(func(c messageCopy) bool { return c.store == m.store && c.Seq > m.stands.Seq }) != 0
		if k.end == endNone || k.isHandedOver || k.end != endRefusing && !isOpen && k.numberIn(m.store) != 0 {
			continue
		}
		next := k.lowest(func(c messageCopy) bool { return c.store == m.store && c.Seq > m.number.Seq })
		if next == 0 && k.lowest(func(c messageCopy) bool { return c.store == m.store && !c.isOthers }) == 0 {
			next = m.number.Seq + 1
		}
		if m.reading == readingAgain || next != 0 && (k.end == endRefusing || next < unread) {
			return true
		}
	}
	return false
}

func (m *mailbox) ownPlace() spot {
	if m.reading == noReading {
		return m.placeBelow(m.ownEnd())
	}
	return m.placeWithin(m.number)
}

func (m *mailbox) answered() uint64 { return min(m.stands.Seq, m.ownPlace().Seq) }
