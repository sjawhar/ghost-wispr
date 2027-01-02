package nativeclient

import (
	"maps"
	"slices"
	"time"

	"github.com/sjawhar/envoy/listenerwire/native"
)

const (
	ciFirstWait  = 30 * time.Second
	ciLaterWait  = 5 * time.Second
	ciLaterEvery = time.Minute
)

type ciTry struct {
	key  string
	copy native.SessionCopyPlace
}

type ciCopy struct {
	session string
	spot
}

type ciLookup struct {
	boxCall
	tries         map[uint64]ciTry
	key           string
	ended         []native.SessionCopyPlace
	silentSince   time.Time
	silenceIsOver time.Time
}

func eventOf(c native.SessionMailCopy) *CIEvent {
	if c.Kind != native.SessionMailCopyKindMessage || c.Fault != "" {
		return nil
	}
	reference, isReference, err := native.DecodeCIReference(c.OriginSubject, c.Body)
	if !isReference || err != nil {
		return nil
	}
	return &CIEvent{CIReference: reference}
}

func (e *CIEvent) lacksText() bool { return e != nil && e.Reason == "" }

func (e *CIEvent) without(reason CIEventReason) *CIEvent {
	return &CIEvent{CIReference: e.CIReference, Reason: reason}
}

func (b *inbox) asksForText(key string, c native.SessionMailCopy, now time.Time) (isAwaited bool) {
	l := &b.lookup
	mayAsk := b.online && !l.beat && !now.Before(l.until) && b.mayGo(aLookup, now)
	switch {
	case l.silenceIsOver.IsZero():
		l.silentSince, l.silenceIsOver = now, now.Add(ciFirstWait)
	case mayAsk && !now.Before(l.silentSince.Add(ciLaterEvery)):
		l.silentSince, l.silenceIsOver = now, now.Add(ciLaterWait)
	}
	if !now.Before(l.silenceIsOver) {
		return false
	}
	if l.key != key && !l.isDue(now) && b.isAsked(l.key) {
		return true
	}
	if l.key != key {
		l.key, l.ended, l.boxCall = key, nil, boxCall{at: l.earliest(now), until: l.until, beat: l.beat}
	}
	if mayAsk && l.isDue(now) {
		b.goesTo(callTo{aLookup, b.store}, now)
		number := b.call(&l.boxCall, now)
		if l.tries == nil {
			l.tries = map[uint64]ciTry{}
		}
		place := native.SessionCopyPlace{MailboxID: b.store, Session: c.Session, Seq: c.Seq}
		l.tries[number] = ciTry{key, place}
		b.asks = &native.SessionReadOneRequest{
			RequestID: callID(number), LogID: c.LogID, LogSeq: c.LogSeq, Copy: &place,
		}
	}
	return true
}

func (b *inbox) isAsked(key string) bool {
	i := b.itemAt(key)
	return i != nil && i.event.lacksText()
}

func (b *inbox) lookedUp(number uint64, a *native.SessionCallAnswer[native.SessionReadOneResult], now time.Time) {
	l := &b.lookup
	try, isOut := l.tries[number]
	if a == nil || !isOut {
		return
	}
	delete(l.tries, number)
	if r := a.Refusal; r != nil {
		if r.Code == native.SessionCallRefusalOtherMailbox {
			b.isElsewhere(&l.boxCall, callTo{aLookup, b.store}, number, r.MailboxID, now)
		} else {
			l.refused(*r, now, b.limits.spread)
		}
		return
	}
	delete(b.sentAway, callTo{aLookup, b.store})
	key, ended := try.key, l.ended
	if l.key != key {
		ended = nil
	}
	b.lookup = ciLookup{boxCall: boxCall{at: now}, tries: l.tries}
	if !b.isAsked(key) {
		return
	}
	switch r := a.Result; {
	case r.Message != nil:
		b.changesItem(key, func(c *native.SessionMailCopy, event **CIEvent) { c.Body, *event = r.Message.Body, nil })
	case r.Status == native.SessionReadOneStatusTooLarge:
		b.goesWithoutText(key, CIEventTooLarge)
	case try.copy.MailboxID == b.store:
		b.looksFurther(try, ended, r.Status == native.SessionReadOneStatusNotForYou)
	}
}

func (b *inbox) looksFurther(try ciTry, ended []native.SessionCopyPlace, isHidden bool) {
	if isHidden {
		b.settles(try)
	} else {
		ended = append(slices.Clone(ended), try.copy)
	}
	copies := b.copiesOf(try.key)
	if isHidden && len(copies) == 0 {
		b.leavesUnseen(try.key)
		return
	}
	isUnasked := func(c ciCopy) bool {
		return !slices.Contains(ended, native.SessionCopyPlace{MailboxID: b.store, Session: c.session, Seq: c.Seq})
	}
	at := slices.IndexFunc(copies, isUnasked)
	if len(copies) > 0 {
		next := copies[max(at, 0)]
		b.changesItem(try.key, func(c *native.SessionMailCopy, _ **CIEvent) {
			c.Session, c.Seq, c.LogID, c.LogSeq = next.session, next.Seq, next.LogID, next.LogSeq
		})
	}
	if at < 0 {
		b.goesWithoutText(try.key, CIEventEnded)
		return
	}
	b.lookup.key, b.lookup.ended = try.key, ended
}

func (b *inbox) copiesOf(key string) (all []ciCopy) {
	given := b.regiven.item(key)
	for m := range b.boxes() {
		if given != nil {
			for _, c := range b.regiven.stretches[stretchID{given.copy.GivenAt, m.session}] {
				if c.key == key && !c.isSettled {
					all = append(all, ciCopy{m.session, c.spot})
				}
			}
			continue
		}
		for _, c := range b.known[key].copies {
			if m.belongs(c) {
				all = append(all, ciCopy{m.session, c.spot})
			}
		}
	}
	return all
}

func (b *inbox) settles(try ciTry) {
	b.finished = true
	if i := b.regiven.item(try.key); i != nil {
		b.regiven.settles(stretchID{i.copy.GivenAt, try.copy.Session}, try.key, try.copy.Seq)
	} else if m := b.boxOf(try.copy.Session); m != nil {
		m.settles(try.key, try.copy.Seq)
	}
}

func (b *inbox) goesWithoutText(key string, reason CIEventReason) {
	b.changesItem(key, func(_ *native.SessionMailCopy, event **CIEvent) { *event = (*event).without(reason) })
}

func (b *inbox) changesItem(key string, change func(*native.SessionMailCopy, **CIEvent)) {
	if i := b.regiven.item(key); i != nil {
		change(&i.copy.SessionMailCopy, &i.event)
		return
	}
	i := b.itemAt(key)
	c := *i.copy
	change(&c, &i.event)
	i.copy = &c
}

func (b *inbox) leavesUnseen(key string) {
	isIts := func(i *boxItem) bool { return i.key == key }
	b.regiven.items = slices.DeleteFunc(b.regiven.items, func(i *givenItem) bool { return i.key == key })
	b.items, b.kept = slices.DeleteFunc(b.items, isIts), slices.DeleteFunc(b.kept, isIts)
}

func (l ciLookup) clone() ciLookup {
	l.tries = maps.Clone(l.tries)
	return l
}
