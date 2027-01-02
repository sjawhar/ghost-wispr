package nativeclient

import (
	"maps"
	"slices"
	"time"

	"github.com/sjawhar/envoy/listenerwire/native"
)

type followRemoval struct {
	topic, reason string
	list          listNumber
	heard         uint64
	isTold        bool
	saves         uint64
}

func (r *followRemoval) isOlderThan(list listNumber, try uint64) bool {
	return try > r.heard || list.logID == r.list.logID && list.seq > r.list.seq
}

func (f *follows) hearsRemovals(n *followNews, list listNumber, sent followSent, off []string) {
	has := n.list
	for t, r := range f.removals {
		holds := slices.Contains(has.topics, t)
		switch {
		case slices.Contains(sent.request.Add, t), slices.Contains(sent.request.Remove, t) && r.isOlderThan(list, sent.number):
			delete(f.removals, t)
		case has.takenOff[t] != "" && f.adds(t):
		case has.takenOff[t] != "":
			if list.logID != r.list.logID || r.isOlderThan(list, sent.number) {
				r.list = list
			}
			r.heard = f.calls
		case r.isTold && sent.saves >= r.saves, holds && r.isOlderThan(list, sent.number) && !slices.Contains(off, t):
			delete(f.removals, t)
		case holds:
			has.takenOff[t] = r.reason
		}
	}
	has.topics = slices.DeleteFunc(slices.Clone(has.topics), func(t string) bool { return has.takenOff[t] != "" })
	has.untold = slices.DeleteFunc(slices.Clone(has.untold), func(t string) bool { return has.takenOff[t] != "" })
	has.leaves = maps.Clone(has.leaves)
	maps.DeleteFunc(has.leaves, func(t string, _ []string) bool { return has.takenOff[t] != "" })
	for _, t := range slices.Sorted(maps.Keys(has.takenOff)) {
		r := f.removals[t]
		if r == nil && slices.Contains(off, t) {
			continue
		}
		if r == nil || r.reason != has.takenOff[t] {
			f.removals[t] = &followRemoval{topic: t, reason: has.takenOff[t], list: list, heard: f.calls}
			n.removals = append(n.removals, f.removals[t])
		}
	}
}

func (f *follows) pausesSaved(r *native.SessionListResult, now time.Time) {
	carried, isStored := f.sent.request.Saved, r.Status == native.SessionListStatusStored
	var named []string
	if isStored {
		named = append(slices.Collect(maps.Keys(reasons(r.List.TakenOff))), r.Added...)
	}
	isAnew := func(t string) bool { return slices.Contains(carried, t) || !f.isRemoved(t) }
	switch isSplit := f.oneByOne || f.most > 0; {
	case isStored && len(named) == 0 && r.List.LogID != f.log:
	case isStored && len(named) == 0:
		f.savedPause = followPause{}
	case len(carried) == 0, isStored && isSplit && !slices.ContainsFunc(named, isAnew):
	default:
		if isStored {
			f.savedPause.times = max(f.savedPause.times, 1)
		}
		if f.savedPause.times > 0 {
			f.savedPause.until = now.Add(f.pause(f.savedPause.times))
		}
		f.savedPause.times++
	}
}

func (f *follows) undecided(takenOff map[string]string) map[string]string {
	for t := range takenOff {
		if !f.adds(t) {
			continue
		}
		if r := f.removals[t]; r != nil {
			takenOff[t] = r.reason
		} else {
			delete(takenOff, t)
		}
	}
	return takenOff
}

func (f *follows) adds(topic string) bool {
	return slices.Contains(f.adding, topic) || slices.ContainsFunc(f.tries, func(s followSent) bool {
		return !s.stale && slices.Contains(s.request.Add, topic)
	})
}

func (f *follows) isRemoved(topic string) bool {
	r := f.removals[topic]
	return r != nil && r.isTold
}

func (f *follows) isBack(n *followNews) bool {
	return slices.ContainsFunc(n.removals, func(r *followRemoval) bool { return f.removals[r.topic] == nil })
}

func (f *follows) isBeingTold(topic string) bool {
	return slices.ContainsFunc(f.news, func(n *followNews) bool {
		return slices.ContainsFunc(n.removals, func(r *followRemoval) bool { return r.topic == topic })
	})
}

func (f *follows) isHeld(c *followChange) bool { return !c.ends && f.isBeingTold(c.topic) }

func (f *follows) standing(topic string) []followChange {
	c := f.pending(topic)
	if c == nil {
		return nil
	}
	wishes := append(slices.Clone(c.before), *c)
	if f.isBeingTold(topic) {
		wishes = slices.DeleteFunc(wishes, followChange.isMarked)
	}
	return wishes
}

func (c followChange) isMarked() bool { return !c.ends && c.wasFollowed }

func (f *follows) endedBy(removals []*followRemoval) (ended []followAnswer) {
	for _, r := range removals {
		for _, c := range f.changes {
			if c.topic != r.topic {
				continue
			}
			for _, wish := range append(slices.Clone(c.before), *c) {
				if wish.isMarked() {
					ended = append(ended, followAnswer{topic: wish.topic, number: wish.number, isRemoved: true})
				}
			}
		}
	}
	return ended
}

func (f *follows) dropsMarked(topic string) {
	f.changes = slices.DeleteFunc(f.changes, func(c *followChange) bool {
		if c.topic != topic {
			return false
		}
		left := slices.DeleteFunc(append(slices.Clone(c.before), *c), followChange.isMarked)
		if len(left) == 0 {
			return true
		}
		*c = left[len(left)-1]
		c.before = left[:len(left)-1]
		return false
	})
}
