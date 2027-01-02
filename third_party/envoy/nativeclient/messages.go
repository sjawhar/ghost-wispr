package nativeclient

import (
	"cmp"
	"maps"
	"math"
	"slices"

	"github.com/sjawhar/envoy/listenerwire/native"
)

type messageEnd int

const (
	endNone messageEnd = iota
	endRefusing
	endRefused
	endHandled
)

type messageCopy struct {
	spot
	store     string
	heardWith uint64
	isPassed  bool
	isShown   bool
	isDoubted bool
	isOthers  bool
}

type message struct {
	end          messageEnd
	isHad        bool
	isHandedOver bool
	awaitsOwn    bool
	copies       []messageCopy
}

const (
	ownPlaces = 256
	withoutID = ""
)

type messages struct {
	store   string
	log     string
	known   map[string]*message
	places  []spot
	began   uint64
	handled *native.SessionHandled
	hostHad uint64
}

func newMessages() *messages { return &messages{known: map[string]*message{}} }

func bySeq(have spot, seq uint64) int { return cmp.Compare(have.Seq, seq) }

func (m *messages) enters(store string) { m.store, m.places, m.hostHad = store, nil, 0 }

func (m *messages) isNew(id string, isHeld func(string) bool) bool {
	k := m.known[id]
	return (k == nil || k.end == endNone) && !isHeld(id)
}

func (m *messages) isTold(id, store string, at spot, read uint64) *messageCopy {
	k := m.known[id]
	if k == nil {
		k = &message{}
		m.known[id] = k
	}
	m.hostHad = max(m.hostHad, m.atHostAs(k))
	heard := messageCopy{spot: at, store: store, heardWith: read}
	if i := slices.IndexFunc(k.copies, func(c messageCopy) bool { return c.store == store && c.Seq == at.Seq }); i >= 0 {
		if was := k.copies[i]; was.isShown {
			heard.spot, heard.isShown, heard.isDoubted = was.spot, true, was.isDoubted
		}
		k.copies[i] = heard
		return &k.copies[i]
	}
	k.copies = append(k.copies, heard)
	return &k.copies[len(k.copies)-1]
}

func (m *messages) losesPlace(seq uint64) {
	if i, found := slices.BinarySearchFunc(m.places, seq, bySeq); found {
		m.places = slices.Delete(m.places, i, i+1)
	}
}

func (m *messages) shows(id string, at spot, read uint64) {
	m.losesPlace(at.Seq)
	c := m.isTold(id, m.store, at, read)
	c.spot, c.isShown, c.isDoubted = at, true, false
}

func (m *messages) othersAt(id, store string, seq uint64, take func(other string, old *messageCopy)) {
	for other, k := range m.known {
		for i := range k.copies {
			if c := &k.copies[i]; other != id && c.store == store && c.Seq == seq {
				take(other, c)
			}
		}
	}
}

func (m *messages) hearsOf(id, store string, at spot, read uint64) {
	if i, found := slices.BinarySearchFunc(m.places, at.Seq, bySeq); found && store == m.store && m.isNewer(at, m.places[i]) {
		m.losesPlace(at.Seq)
	}
	m.othersAt(id, store, at.Seq, func(_ string, old *messageCopy) {
		old.isDoubted = old.isDoubted || m.isNewer(at, old.spot)
	})
	m.isTold(id, store, at, read)
}

func (m *messages) isHad(id string) { m.known[id].isHad = true }

func (m *messages) keepsNumber(id string) { m.hostHad = max(m.hostHad, m.atHostAs(m.known[id])) }

func (m *messages) isRefusing(id string) {
	m.keepsNumber(id)
	k := m.known[id]
	k.isHad, k.end = false, endRefusing
}

func (m *messages) atHost() uint64 {
	highest := m.hostHad
	for _, k := range m.known {
		highest = max(highest, m.atHostAs(k))
	}
	return highest
}

func (m *messages) atHostAs(k *message) (highest uint64) {
	for _, c := range k.copies {
		if k.isHad && c.store == m.store && c.isShown {
			highest = max(highest, c.Seq)
		}
	}
	return highest
}

func (m *messages) passes(from, through, read uint64, isHeld func(string) bool) {
	for id, k := range m.known {
		if k.end != endNone && k.end != endRefusing {
			continue
		}
		for i, c := range k.copies {
			if c.store != m.store || c.Seq <= from || c.Seq > through || c.heardWith >= read {
				continue
			}
			if isHeld(id) {
				k.copies[i].heardWith = 0
			} else {
				k.copies[i].isPassed = true
			}
		}
	}
}

func (m *messages) isShownHere(id string) bool {
	return slices.ContainsFunc(m.known[id].copies, func(c messageCopy) bool { return c.store == m.store && c.isShown && !c.isPassed })
}

func (m *messages) numberOf(id string) uint64 { return m.known[id].numberIn(m.store) }

func (k *message) lowest(counts func(messageCopy) bool) (lowest uint64) {
	for _, c := range k.copies {
		if (lowest == 0 || c.Seq < lowest) && counts(c) {
			lowest = c.Seq
		}
	}
	return lowest
}

func (k *message) numberIn(store string) uint64 {
	return k.lowest(func(c messageCopy) bool { return c.store == store && !c.isPassed })
}

func (m *messages) belongs(c messageCopy) bool {
	return c.store == m.store && c.heardWith != 0 && !c.isPassed
}

func (m *messages) isNamedNow(c messageCopy) bool { return m.belongs(c) && c.heardWith >= m.began }

func (m *messages) refusalNumber(id string, reached uint64) uint64 {
	return m.known[id].lowest(func(c messageCopy) bool {
		return m.isNamedNow(c) && c.isShown && !c.isDoubted && c.Seq <= reached && !m.isOthers(id, c.Seq)
	})
}

func (m *messages) isOthers(id string, seq uint64) bool {
	for other, k := range m.known {
		if other != id && slices.ContainsFunc(k.copies, func(c messageCopy) bool { return m.isNamedNow(c) && c.Seq == seq }) {
			return true
		}
	}
	return false
}

func (m *messages) holdOf(id string) uint64 {
	switch k := m.known[id]; k.end {
	case endNone:
		return k.numberIn(m.store)
	case endRefusing:
		return k.lowest(m.belongs)
	}
	return 0
}

func (m *messages) hold() (lowest uint64) {
	for id := range m.known {
		if seq := m.holdOf(id); seq != 0 && (lowest == 0 || seq < lowest) {
			lowest = seq
		}
	}
	return lowest
}

func (m *messages) ownEnd() uint64 {
	if hold := m.hold(); hold != 0 {
		return hold
	}
	return math.MaxUint64
}

func (m *messages) isOwedARead(number uint64, isHeld func(string) bool) bool {
	for id, k := range m.known {
		seq := m.holdOf(id)
		isInDoubt := k.end == endRefusing && m.refusalNumber(id, number) == 0
		if seq != 0 && seq <= number && (isInDoubt || m.isNew(id, isHeld)) {
			return true
		}
	}
	return false
}

func (m *messages) isNewer(at, than spot) bool {
	if at.LogID != than.LogID {
		return at.LogID == m.log
	}
	return at.LogSeq > than.LogSeq
}

func (m *messages) takesPlace(at spot) {
	if i, found := slices.BinarySearchFunc(m.places, at.Seq, bySeq); !found {
		m.places = slices.Insert(m.places, i, at)
	} else if m.isNewer(at, m.places[i]) {
		m.places[i] = at
	}
}

func (m *messages) placeWithin(number spot) spot {
	if hold := m.hold(); hold != 0 && hold <= number.Seq {
		return m.placeBelow(hold)
	}
	return number
}

func (m *messages) isPlace(k *message, c messageCopy) bool {
	return c.store == m.store && k.end >= endRefused && c.isShown && !c.isDoubted
}

func (m *messages) placeBelow(seq uint64) (at spot) {
	if i, _ := slices.BinarySearchFunc(m.places, seq, bySeq); i > 0 {
		at = m.places[i-1]
	}
	for _, k := range m.known {
		for _, c := range k.copies {
			if m.isPlace(k, c) && c.Seq < seq && (at.Seq < c.Seq || at.Seq == c.Seq && m.isNewer(c.spot, at)) {
				at = c.spot
			}
		}
	}
	return at
}

func (m *messages) hasPlace(at spot) bool {
	if slices.Contains(m.places, at) {
		return true
	}
	for _, k := range m.known {
		if slices.ContainsFunc(k.copies, func(c messageCopy) bool { return m.isPlace(k, c) && c.spot == at }) {
			return true
		}
	}
	return false
}

func (m *messages) isRefused(id string, seq uint64) {
	k := m.known[id]
	k.end = endRefused
	for i, c := range k.copies {
		k.copies[i].isShown = c.isShown || c.store == m.store && c.Seq == seq
	}
}

func (m *messages) isFinished(id string) { m.known[id].end = endRefused }

func (m *messages) settles(id string, seq uint64) {
	for i, c := range m.known[id].copies {
		if c.store != m.store || c.Seq != seq {
			continue
		}
		m.known[id].copies[i].isPassed = true
		if c.isShown && !c.isDoubted {
			m.takesPlace(c.spot)
		}
	}
}

func (m *messages) isHandled(id string) {
	k := m.known[id]
	k.end = endHandled
	for _, c := range k.copies {
		if !c.isShown {
			continue
		}
		if h := m.handled; h == nil || h.LogID == c.LogID && c.LogSeq > h.LogSeq || h.LogID != c.LogID && c.LogID == m.log {
			m.handled = &native.SessionHandled{LogID: c.LogID, LogSeq: c.LogSeq, MessageID: id}
		}
	}
}

func (m *messages) forgets(settled map[*messages]uint64, isOwnRead bool, isHeld func(string) bool) {
	isSettled := func(c messageCopy) bool {
		for box, answered := range settled {
			if box.store == c.store {
				return c.Seq <= answered
			}
		}
		return false
	}
	isOpen := func(c messageCopy) bool { return !isSettled(c) }
	maps.DeleteFunc(m.known, func(id string, k *message) bool {
		awaitsOwn := !isOwnRead && m.mayLieInTheOwn(k)
		hasComeNowhere := len(k.copies) == 0 && !k.awaitsOwn
		k.isHandedOver = k.isHandedOver && (awaitsOwn || hasComeNowhere || slices.ContainsFunc(k.copies, isOpen))
		if id == withoutID {
			k.copies = slices.DeleteFunc(k.copies, isSettled)
			return len(k.copies) == 0
		}
		if slices.ContainsFunc(k.copies, isOpen) {
			return false
		}
		k.awaitsOwn = awaitsOwn
		if k.end != endHandled && !m.isNew(id, isHeld) && !(k.isHandedOver && awaitsOwn) {
			return false
		}
		for box := range settled {
			for _, c := range k.copies {
				if box.isPlace(k, c) {
					box.takesPlace(c.spot)
				}
			}
			box.hostHad = max(box.hostHad, box.atHostAs(k))
		}
		if k.awaitsOwn {
			k.copies = nil
		}
		return !k.awaitsOwn
	})
	for box, answered := range settled {
		below, _ := slices.BinarySearchFunc(box.places, answered+1, bySeq)
		box.places = slices.Delete(box.places, 0, max(0, below-ownPlaces))
	}
}

func (m *messages) mayLieInTheOwn(k *message) bool {
	return k.end >= endRefused && (k.awaitsOwn || slices.ContainsFunc(k.copies, func(c messageCopy) bool { return c.store != m.store }))
}

func (m *messages) takesOver(ids []string) {
	for _, id := range ids {
		if m.known[id] == nil {
			m.known[id] = &message{end: endRefused, isHandedOver: true}
		}
	}
}
