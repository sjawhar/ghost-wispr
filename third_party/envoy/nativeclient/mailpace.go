package nativeclient

import (
	"errors"
	"time"
)

const (
	callsForNothing = 64
	nothingAgain    = time.Minute / 24
)

var errForNothing = errors.New("the answers to the calls before it settled nothing, so it waits")

type verbPace struct {
	until time.Time
	holds bool
}

type mailPace struct {
	verbs    map[string]verbPace
	settled  bool
	seen     map[string]bool
	furthest map[string]uint64
}

func newMailPace() mailPace {
	return mailPace{verbs: map[string]verbPace{}, seen: map[string]bool{}, furthest: map[string]uint64{}}
}

func (p *mailPace) takes(verb string, now time.Time) bool {
	v := p.verbs[verb]
	if v.until.Before(now) {
		v.until = now
	}
	if v.holds = v.until.Sub(now) > (callsForNothing-1)*nothingAgain; !v.holds {
		v.until = v.until.Add(nothingAgain)
	}
	p.verbs[verb] = v
	return !v.holds
}

func (p *mailPace) holds() bool {
	for _, v := range p.verbs {
		if v.holds {
			return true
		}
	}
	return false
}

func (p *mailPace) isFirst(what string) bool {
	if p.seen[what] {
		return false
	}
	p.seen[what] = true
	return true
}

func (p *mailPace) brings(what string) {
	if p.isFirst(what) {
		p.settled = true
	}
}

func (p *mailPace) reaches(what string, seq uint64) {
	if seq > p.furthest[what] {
		p.furthest[what], p.settled = seq, true
	}
}

func (p *mailPace) answered(verb string, settles bool) {
	if settles || p.settled {
		v := p.verbs[verb]
		v.until = v.until.Add(-nothingAgain)
		p.verbs[verb] = v
	}
	p.settled = false
}
