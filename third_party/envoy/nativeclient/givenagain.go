package nativeclient

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/sjawhar/envoy/listenerwire/native"
)

type stretchID struct {
	givenAt uint64
	session string
}

type stretchCopy struct {
	spot
	key       string
	isSettled bool
}

type givenItem struct {
	key    string
	copy   native.SessionGivenCopy
	state  entryState
	isGone bool
	goneBy uint64
	isOld  bool
	given  uint64
	until  time.Time
	event  *CIEvent
}

type givenMail struct {
	items     []*givenItem
	done      map[string]bool
	stretches map[stretchID][]stretchCopy
	pagedBy   uint64
	owesRead  bool
	owedAfter uint64
	confirmed map[stretchID]uint64
}

func newGivenMail() *givenMail {
	return &givenMail{done: map[string]bool{}, stretches: map[stretchID][]stretchCopy{}, confirmed: map[stretchID]uint64{}}
}

func givenKey(c native.SessionGivenCopy) string { return fmt.Sprintf("%s %d", c.MessageID, c.GivenAt) }

func isGivenKey(id string) bool { return strings.Contains(id, " ") }

func stretchOf(c native.SessionGivenCopy) stretchID { return stretchID{c.GivenAt, c.Session} }

func (g *givenMail) item(key string) *givenItem {
	if at := slices.IndexFunc(g.items, func(i *givenItem) bool { return i.key == key }); at >= 0 {
		return g.items[at]
	}
	return nil
}

func (g *givenMail) countOpen() (n int) {
	for _, i := range g.items {
		if i.state == open && !i.isGone {
			n++
		}
	}
	return n
}

func (g *givenMail) takes(call uint64, page []native.SessionGivenCopy) {
	if call <= g.pagedBy {
		return
	}
	g.pagedBy = call
	isFromBefore := g.owesRead && call <= g.owedAfter
	brought := map[stretchID][]stretchCopy{}
	for _, c := range page {
		name, key := stretchOf(c), givenKey(c)
		if isFromBefore && c.Seq <= g.confirmed[name] {
			continue
		}
		_, isDone := g.done[key]
		switch i := g.item(key); {
		case i != nil && !i.isGone:
			if i.isOld {
				i.isOld, i.copy, i.event = false, c, eventOf(c.SessionMailCopy)
			}
		case i != nil:
			*i = givenItem{key: key, copy: c, event: eventOf(c.SessionMailCopy)}
		case isDone:
			g.done[key] = false
		default:
			g.items = append(g.items, &givenItem{key: key, copy: c, event: eventOf(c.SessionMailCopy)})
		}
		brought[name] = append(brought[name], stretchCopy{spot: spot{Seq: c.Seq, LogID: c.LogID, LogSeq: c.LogSeq}, key: key})
	}
	for name, copies := range brought {
		highest := slices.MaxFunc(copies, bySeqOfStretch).Seq
		for _, had := range g.stretches[name] {
			i := g.item(had.key)
			hasEnded := had.Seq < highest && i != nil && i.isGone && i.goneBy < call
			isBrought := slices.ContainsFunc(copies, func(c stretchCopy) bool { return c.Seq == had.Seq })
			if !hasEnded && !isBrought {
				copies = append(copies, had)
			}
		}
		slices.SortFunc(copies, bySeqOfStretch)
		g.stretches[name] = copies
	}
	if !isFromBefore {
		g.owesRead = false
		clear(g.confirmed)
	}
	g.forgetsWhatNoStretchNames()
}

func bySeqOfStretch(a, b stretchCopy) int { return cmp.Compare(a.Seq, b.Seq) }

func (g *givenMail) forgetsWhatNoStretchNames() {
	g.items = slices.DeleteFunc(g.items, func(i *givenItem) bool {
		return i.isGone && !g.isNamed(i.key)
	})
}

func (g *givenMail) isNamed(key string) bool {
	for _, copies := range g.stretches {
		if slices.ContainsFunc(copies, func(c stretchCopy) bool { return c.key == key }) {
			return true
		}
	}
	return false
}

func (g *givenMail) leaves(calls uint64, isLeft func(session string) bool) {
	for _, i := range g.items {
		switch {
		case i.isGone || !isLeft(i.copy.Session):
		case i.state == open:
			i.isOld = true
		default:
			i.isGone, i.goneBy = true, calls
		}
	}
	g.forgetsWhatNoStretchNames()
}

func (g *givenMail) withholds(calls uint64, isGone func(project string) bool) {
	for _, i := range g.items {
		if !i.isGone && i.state != open && isGone(i.copy.OriginProject) {
			i.isGone, i.goneBy = true, calls
		}
	}
	g.forgetsWhatNoStretchNames()
}

func (g *givenMail) endsStretches(calls uint64, isOver func(session string) bool) {
	maps.DeleteFunc(g.stretches, func(name stretchID, _ []stretchCopy) bool { return isOver(name.session) })
	g.leaves(calls, isOver)
}

func (g *givenMail) next(now time.Time) *givenItem {
	at := slices.IndexFunc(g.items, func(i *givenItem) bool { return !i.isGone && i.state != open && !now.Before(i.until) })
	if at < 0 {
		return nil
	}
	return g.items[at]
}

func (g *givenMail) finishes(key string) {
	g.items = slices.DeleteFunc(g.items, func(i *givenItem) bool { return i.key == key })
	g.done[key] = false
}

func (g *givenMail) settles(name stretchID, key string, seq uint64) {
	for at, c := range g.stretches[name] {
		if c.key == key && c.Seq == seq {
			g.stretches[name][at].isSettled = true
		}
	}
}

func (g *givenMail) openItem(key string, given uint64) *givenItem {
	if i := g.item(key); i != nil && !i.isGone && i.state == open && i.given == given {
		return i
	}
	return nil
}

func (g *givenMail) said(i *givenItem, word boxWord, calls uint64, until time.Time) {
	switch {
	case word != boxNotNow:
		g.finishes(i.key)
	case i.isOld:
		i.isGone, i.goneBy = true, calls
		g.forgetsWhatNoStretchNames()
	default:
		i.state, i.until = putOff, until
	}
}

func (g *givenMail) finished() (all []native.SessionGivenID) {
	for name, copies := range g.stretches {
		first := slices.IndexFunc(copies, func(c stretchCopy) bool {
			_, isDone := g.done[c.key]
			return !isDone && !c.isSettled
		})
		if first < 0 {
			first = len(copies)
		}
		if first > 0 {
			all = append(all, native.SessionGivenID{GivenAt: name.givenAt, Session: name.session, Seq: copies[first-1].Seq})
		}
	}
	slices.SortFunc(all, func(a, b native.SessionGivenID) int {
		return cmp.Or(cmp.Compare(a.GivenAt, b.GivenAt), cmp.Compare(a.Session, b.Session))
	})
	return all
}

func (g *givenMail) confirms(named []native.SessionGivenID, calls uint64) {
	if len(named) == 0 {
		return
	}
	var covered []string
	for _, id := range named {
		name := stretchID{id.GivenAt, id.Session}
		g.confirmed[name] = max(g.confirmed[name], id.Seq)
		left := slices.DeleteFunc(slices.Clone(g.stretches[name]), func(c stretchCopy) bool {
			_, isDone := g.done[c.key]
			isCovered := (isDone || c.isSettled) && c.Seq <= id.Seq
			if isCovered && isDone {
				covered = append(covered, c.key)
			}
			return isCovered
		})
		if g.stretches[name] = left; len(left) == 0 {
			delete(g.stretches, name)
		}
	}
	for _, key := range covered {
		if !g.isNamed(key) {
			g.done[key] = true
		}
	}
	g.owesRead, g.owedAfter = true, calls
}

func (g *givenMail) hears(calls uint64) {
	isMissing := slices.ContainsFunc(g.items, func(i *givenItem) bool { return i.isGone })
	if g.owesRead || len(g.stretches) > 0 && !isMissing {
		return
	}
	g.owesRead, g.owedAfter = true, calls
}

func (g *givenMail) unconfirmed() (keys []string) {
	for key, isCovered := range g.done {
		if !isCovered {
			keys = append(keys, key)
		}
	}
	return keys
}

func (g *givenMail) knows(keys []string) {
	for _, key := range keys {
		g.done[key] = false
	}
}
