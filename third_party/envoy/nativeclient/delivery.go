package nativeclient

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/sjawhar/envoy/clock"
)

const mostOpen = 16

type entryState int

const (
	waiting entryState = iota
	open
	putOff
)

type place struct{ numbering, seq, gap uint64 }

func (p place) compare(q place) int {
	return cmp.Or(cmp.Compare(p.numbering, q.numbering), cmp.Compare(p.seq, q.seq), cmp.Compare(p.gap, q.gap))
}

type entry struct {
	item  Item
	id    string
	place place
	run   uint64
	state entryState
	given uint64
	never bool
	turn  uint64
}

type answered struct {
	entry  *entry
	answer Answer
}

type row struct {
	host    Host
	clock   clock.Clock
	putOff  time.Duration
	changed func()
	refused func(time.Time)
	takes   func(*Copy) bool
	kick    chan struct{}

	mu         sync.Mutex
	entries    []*entry
	asked      map[string]time.Time
	mine       bool
	words      []Word
	hushed     int
	answers    []answered
	putOffs    uint64
	flows      bool
	unread     bool
	numbering  uint64
	reached    uint64
	gaps       uint64
	run        uint64
	giving     *entry
	givingIn   uint64
	rests      bool
	restFrom   uint64
	turns      uint64
	lastAnswer time.Time
	called     time.Time
	anew       bool
}

func newRow(host Host, c clock.Clock, putOff time.Duration, changed func(), refused func(time.Time), takes func(*Copy) bool) *row {
	return &row{host: host, clock: c, putOff: putOff, changed: changed, refused: refused, takes: takes, kick: make(chan struct{}, 1), asked: map[string]time.Time{}}
}

func (r *row) wake() {
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

func (r *row) serve(ctx context.Context) {
	for ctx.Err() == nil {
		word, next, given, rest := r.next()
		switch {
		case word != nil:
			r.host.Tell(*word)
			r.returned()
			continue
		case next != nil:
			err := r.host.Give(ctx, next.item, func(a Answer) uint64 { return r.answer(next, given, a) })
			r.gave(next, given, err)
			continue
		}
		if rest <= 0 {
			select {
			case <-r.kick:
			case <-ctx.Done():
			}
			continue
		}
		timer := r.clock.NewTimer(rest)
		select {
		case <-r.kick:
		case <-timer.C():
		case <-ctx.Done():
		}
		timer.Stop()
	}
}

func (r *row) next() (word *Word, started *entry, given uint64, rest time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.words) > 0 {
		first := r.words[0]
		r.words = r.words[1:]
		r.calls()
		return &first, nil, 0, 0
	}
	if r.rests {
		if slices.ContainsFunc(r.entries, func(e *entry) bool { return e.state == open && e.turn > r.restFrom }) {
			return nil, nil, 0, 0
		}
		if rest = r.lastAnswer.Add(r.putOff).Sub(r.clock.Now()); rest > 0 {
			return nil, nil, 0, rest
		}
		r.rests = false
		for _, e := range r.entries {
			if e.state == putOff {
				e.state = waiting
			}
		}
	}
	if !r.flows || r.unread || r.anew || r.hushed > 0 {
		return nil, nil, 0, 0
	}
	calls := 0
	for _, e := range r.entries {
		if e.state == open {
			calls++
		}
	}
	if calls >= mostOpen {
		return nil, nil, 0, 0
	}
	e := r.nextLocked()
	if e == nil {
		return nil, nil, 0, 0
	}
	r.turns++
	e.state, e.turn = open, r.turns
	e.given++
	r.giving, r.givingIn = e, r.run
	if _, before := r.asked[e.id]; !before {
		r.asked[e.id] = r.clock.Now()
	}
	e.item.PutOffs = r.putOffs
	r.calls()
	return nil, e, e.given, 0
}

func (r *row) nextLocked() *entry {
	for {
		at := slices.IndexFunc(r.entries, func(e *entry) bool { return e.state == waiting })
		if at < 0 || r.entries[at].place.numbering == r.numbering && r.entries[at].place.seq > r.reached {
			return nil
		}
		e := r.entries[at]
		if e.item.Copy == nil || r.takes(e.item.Copy) {
			return e
		}
		r.entries = slices.Delete(r.entries, at, at+1)
		delete(r.asked, e.id)
		r.answers = append(r.answers, answered{e, Never})
		r.changed()
	}
}

func (r *row) answer(e *entry, given uint64, a Answer) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.answerLocked(e, given, a)
}

func (r *row) gave(e *entry, given uint64, err error) {
	r.mu.Lock()
	r.giving, r.called = nil, time.Time{}
	if err != nil {
		r.answerLocked(e, given, NotNow)
	}
	r.mu.Unlock()
	r.changed()
}

func (r *row) answerLocked(e *entry, given uint64, a Answer) uint64 {
	at := slices.Index(r.entries, e)
	if at < 0 || e.state != open || e.given != given {
		return r.putOffs
	}
	if e.item.Copy == nil && !a.handled && a != NotNow {
		a = NotNow
		if e.item.isGap() && !e.never {
			e.never = true
			r.refused(e.item.Gap)
		}
	}
	r.lastAnswer = r.clock.Now()
	switch {
	case a != NotNow:
		r.entries = slices.Delete(r.entries, at, at+1)
		delete(r.asked, e.id)
		r.answers = append(r.answers, answered{e, a})
	default:
		r.putOffs++
		if !r.rests || e.turn < r.restFrom {
			r.rests, r.restFrom = true, e.turn
		}
		if (e.run == r.run || e.item.isGap()) && r.flows {
			e.state = putOff
			break
		}
		if e.item.isGap() {
			e.state = waiting
		} else {
			r.entries = slices.Delete(r.entries, at, at+1)
		}
		if !r.mine {
			delete(r.asked, e.id)
		}
		if r.flows {
			r.keepOpenLocked()
			r.run++
			r.anew = true
		}
	}
	r.wake()
	r.changed()
	return r.putOffs
}

func (r *row) keepOpenLocked() {
	r.reached = 0
	r.entries = slices.DeleteFunc(r.entries, func(e *entry) bool { return e.state != open && !e.item.isGap() })
	r.numbering = 0
	slices.SortFunc(r.entries, func(a, b *entry) int { return cmp.Compare(a.place.gap, b.place.gap) })
	behind := uint64(0)
	for _, e := range r.entries {
		if e.place.numbering = 0; e.item.isGap() {
			behind = max(behind, e.place.seq)
			e.place.seq = behind
		}
	}
	slices.SortStableFunc(r.entries, func(a, b *entry) int { return a.place.compare(b.place) })
}

func (r *row) say(w Word) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.hushed > 0 && w.ofTheHold() {
		return
	}
	r.words = append(r.words, w)
	r.wake()
}

func (r *row) hush() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hushed++
	r.words = slices.DeleteFunc(r.words, Word.ofTheHold)
}

func (r *row) listen() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hushed--
}

func (w Word) ofTheHold() bool {
	switch w.Kind {
	case WordHeld, WordLost, WordPending, WordNotAllowed:
		return true
	}
	return false
}

func (r *row) stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.flows, r.anew = false, false
	r.run++
	r.keepOpenLocked()
}

func (r *row) giveUp() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.mine = false
	maps.DeleteFunc(r.asked, func(id string, _ time.Time) bool {
		return !slices.ContainsFunc(r.entries, func(e *entry) bool { return e.id == id && e.state == open })
	})
}

func (r *row) readToTheEnd() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.anew {
		r.forgetLocked()
	}
}

func (r *row) forgetLocked() {
	maps.DeleteFunc(r.asked, func(id string, _ time.Time) bool {
		return !slices.ContainsFunc(r.entries, func(e *entry) bool { return e.id == id })
	})
}

func (r *row) flow() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.flows, r.mine, r.unread = true, true, true
	r.wake()
}

func (r *row) knowsLocked(like func(*entry) bool) bool {
	return slices.ContainsFunc(r.entries, like) || slices.ContainsFunc(r.answers, func(a answered) bool { return like(a.entry) })
}

func (r *row) numbersAnew() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.unread && !r.anew {
		r.numbering, r.reached = r.numbering+1, 0
		r.wake()
	}
}

func (r *row) owes(gap Item, after uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.knowsLocked(func(e *entry) bool { return e.item.isGap() && e.item.Gap.Equal(gap.Gap) }) {
		return
	}
	r.gaps++
	at := place{r.numbering, after, r.gaps}
	if n := len(r.entries); n > 0 && r.entries[n-1].place.numbering == r.numbering {
		at.seq = max(at.seq, r.entries[n-1].place.seq)
	}
	r.entries = append(r.entries, &entry{id: gap.Gap.String(), item: gap, place: at, run: r.run})
}

func (r *row) add(copies []*entry, reached uint64, anew bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.anew && !anew {
		return
	}
	r.unread, r.reached = false, max(r.reached, reached)
	for _, c := range copies {
		if r.knowsLocked(func(e *entry) bool { return e.id == c.id }) {
			if r.giving != nil && r.giving.id == c.id {
				r.givingIn = r.run
			}
			continue
		}
		c.run, c.place.numbering = r.run, r.numbering
		at, _ := slices.BinarySearchFunc(r.entries, c.place, func(e *entry, p place) int { return e.place.compare(p) })
		r.entries = slices.Insert(r.entries, at, c)
	}
	if anew {
		r.anew = false
	}
	r.wake()
}

func (r *row) taken() (answers []answered, anew bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	answers, r.answers = r.answers, nil
	return answers, r.anew
}

func (r *row) holds() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.holdsLocked()
}

func (r *row) holdsLocked() bool {
	return r.giving != nil && r.givingIn == r.run ||
		slices.ContainsFunc(r.entries, func(e *entry) bool { return e.state != open && !e.item.isGap() })
}

func (r *row) busy() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.answers) > 0 || slices.ContainsFunc(r.entries, func(e *entry) bool { return e.state == open })
}

func (r *row) opened() (n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.entries {
		if e.state == open {
			n++
		}
	}
	return n
}

func (r *row) calls() {
	r.called = r.clock.Now()
	r.changed()
}

func (r *row) returned() {
	r.mu.Lock()
	r.called = time.Time{}
	r.mu.Unlock()
	r.changed()
}

func (r *row) refusesAGap() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.ContainsFunc(r.entries, func(e *entry) bool {
		_, waits := r.asked[e.id]
		return e.never && waits
	})
}

func (r *row) oldest() (since time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	since = r.called
	for _, at := range r.asked {
		if since.IsZero() || at.Before(since) {
			since = at
		}
	}
	return since
}
