package nativeclient

import (
	"iter"
	"maps"
	"slices"
	"time"

	"github.com/sjawhar/envoy/listenerwire/native"
)

const mostOtherBoxes = native.SessionMaxMailboxes - 1

func boxStore(store, session string) string { return store + " " + session }

func (b *inbox) newOther(session string) *mailbox {
	m := newMailbox(session)
	m.store, m.log, m.known = boxStore(b.store, session), b.log, b.known
	return m
}

func (b *inbox) boxes() iter.Seq[*mailbox] {
	return func(yield func(*mailbox) bool) {
		if !yield(b.mailbox) || len(b.others) == 0 {
			return
		}
		for _, session := range slices.Sorted(maps.Keys(b.others)) {
			if !yield(b.others[session]) {
				return
			}
		}
	}
}

func (b *inbox) anyBox(is func(*mailbox) bool) bool {
	for m := range b.boxes() {
		if is(m) {
			return true
		}
	}
	return false
}

func (b *inbox) boxOf(session string) *mailbox {
	if session == b.session {
		return b.mailbox
	}
	return b.others[session]
}

func (i *boxItem) session() string {
	if i.gap != nil {
		return i.gap.Session
	}
	return i.copy.Session
}

func (b *inbox) isAnyRead() bool {
	return b.anyBox(func(m *mailbox) bool { return m.reading != noReading })
}

func (b *inbox) isBehind() bool {
	return b.reading != readingStands && b.anyBox(func(m *mailbox) bool { return m.reading == readingStands })
}

func (b *inbox) holdsOwn() {
	b.mailbox.again()
	b.drops(func(i *boxItem) bool { return i.state != open && i.copy != nil && i.session() == b.session })
}

func (b *inbox) awaitsOthers() {
	b.holdsOwn()
	b.read.stale = b.read.stale || b.read.number != 0
}

func (b *inbox) beginOthers() {
	for session := range b.others {
		b.others[session] = b.newOther(session)
	}
}

func (b *inbox) changesRead(sessions iter.Seq[string], words uint64, now time.Time) {
	named := func(yield func(string) bool) {
		for session := range sessions {
			isNew := session != b.session && b.others[session] == nil
			if isNew && now.Before(b.unpaged[session].at) {
				continue
			}
			if !yield(session) {
				return
			}
		}
	}
	before := b.others
	b.others = maps.Clone(before)
	if b.nowRead(named, words, true) {
		b.holdsOwn()
	}
	for session := range b.others {
		if before[session] == nil {
			c := b.unpaged[session]
			c.at, c.tries = now.Add(b.limits.spread(doubled(b.limits.repeat, c.tries, b.limits.repeatMost))), c.tries+1
			b.unpaged[session] = c
		}
	}
	b.readsWhatIsHeardOf(now)
}

func (b *inbox) lacksOneThatCame(p native.SessionMailPage) bool {
	if b.readWords == b.words || p.MoreMailboxes != 0 {
		return false
	}
	for session, m := range b.others {
		if _, named := p.Through[session]; !named && m.reading == noReading {
			return true
		}
	}
	return false
}

func (b *inbox) nowRead(sessions iter.Seq[string], words uint64, isWhole bool) (hasCome bool) {
	named := map[string]bool{}
	for session := range sessions {
		named[session] = session != b.session
	}
	delete(named, b.session)
	if words != b.words || len(named)+len(b.others) == 0 {
		return false
	}
	for session := range named {
		if b.others[session] == nil {
			b.others[session], hasCome = b.newOther(session), true
		}
	}
	moved := hasCome
	for session := range b.others {
		if isWhole && !named[session] {
			b.leaves(session)
			moved = true
		}
	}
	if moved {
		b.words++
		b.until = time.Time{}
	}
	return hasCome
}

func (b *inbox) leaves(session string) {
	delete(b.others, session)
	b.regiven.endsStretches(b.calls, func(of string) bool { return of == session })
	isIts := func(i *boxItem) bool { return i.state != open && i.copy != nil && i.session() == session }
	b.items, b.kept = slices.DeleteFunc(b.items, isIts), slices.DeleteFunc(b.kept, func(i *boxItem) bool { return i.session() == session })
}

func partOf(p native.SessionMailPage, m *mailbox) native.SessionMailPage {
	part := native.SessionMailPage{MailboxID: m.store, LogID: p.LogID, Through: map[string]native.SessionPlace{}}
	if through, named := p.Through[m.session]; named {
		part.Through[m.session] = through
	}
	for _, c := range p.Copies {
		if c.Session == m.session {
			part.Copies = append(part.Copies, c)
		}
	}
	for _, g := range p.Gaps {
		if g.Session == m.session && g.MailboxID == p.MailboxID {
			g.MailboxID = m.store
			part.Gaps = append(part.Gaps, g)
		}
	}
	return part
}

func (b *inbox) isFurtherElsewhere(p native.SessionMailPage) bool {
	for session, through := range p.Through {
		after, named := b.othersAfter[session]
		isKnown := b.others[session] != nil || b.isReplaced != nil && b.isReplaced(session) ||
			slices.ContainsFunc(p.Copies, func(c native.SessionMailCopy) bool { return c.Session == session })
		if session != b.session && isKnown && (!named || through.Seq > after) {
			return true
		}
	}
	return false
}

func (b *inbox) afterOf(m *mailbox) *uint64 {
	if seq, was := b.othersAfter[m.session]; was {
		return &seq
	}
	return nil
}

func (b *inbox) pagesOthers(p native.SessionMailPage, read uint64) (fresh []native.SessionMailCopy) {
	for _, m := range b.others {
		if _, named := p.Through[m.session]; !named {
			continue
		}
		delete(b.unpaged, m.session)
		some, _ := m.page(partOf(p, m), b.afterOf(m), time.Time{}, read, 0, true, b.isHeld)
		fresh = append(fresh, some...)
	}
	return fresh
}

func inOrderOf(p native.SessionMailPage, fresh []native.SessionMailCopy) (all []native.SessionMailCopy) {
	for _, c := range p.Copies {
		isFresh := slices.ContainsFunc(fresh, func(f native.SessionMailCopy) bool {
			return f.Session == c.Session && f.Seq == c.Seq && f.MessageID == c.MessageID
		})
		if isFresh && !slices.ContainsFunc(all, func(before native.SessionMailCopy) bool { return before.MessageID == c.MessageID }) {
			all = append(all, c)
		}
	}
	return all
}

func (b *inbox) slotsTaken() (n int) {
	for _, m := range b.others {
		first := uint64(0)
		for _, i := range b.items {
			if i.copy == nil || i.state == open {
				continue
			}
			if seq := m.numberOf(i.key); seq != 0 && (first == 0 || seq < first) {
				first = seq
			}
		}
		for _, k := range m.known {
			seq := k.numberIn(m.store)
			if k.end >= endRefused && seq > m.stands.Seq && seq <= m.number.Seq && (first == 0 || seq < first) {
				n++
			}
		}
	}
	return n
}

func (b *inbox) unconfirmed() (ids []string) {
	isOpen := func(c messageCopy) bool {
		return !b.anyBox(func(m *mailbox) bool { return m.store == c.store && c.Seq <= m.stands.Seq })
	}
	for id, k := range b.known {
		if !b.isOwnRead() && b.mayLieInTheOwn(k) || k.isHandedOver && len(k.copies) == 0 || (k.end == endHandled || k.isHandedOver) && slices.ContainsFunc(k.copies, isOpen) {
			ids = append(ids, id)
		}
	}
	ids = append(ids, b.regiven.unconfirmed()...)
	slices.Sort(ids)
	return ids
}
