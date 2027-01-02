package nativeclient

import (
	"slices"
	"time"

	"github.com/sjawhar/envoy/listenerwire/native"
)

func (b *inbox) isOwnRemoval(c native.SessionMailCopy) bool {
	return c.Kind == native.SessionMailCopyKindProjectRemoved && c.Session == b.session && c.Fault == ""
}

func (b *inbox) hearsRemovals(copies ...native.SessionMailCopy) {
	for _, c := range copies {
		if b.isOwnRemoval(c) {
			if b.reads {
				b.removing[c.MessageID] = true
			}
			b.removals = append(b.removals, boxRemoval{c, b.reads})
		}
	}
}

func (b *inbox) removalIsSaved(id string) {
	delete(b.removing, id)
	if k := b.known[id]; k != nil && k.end == endNone {
		b.isFinished(id)
	}
}

func (b *inbox) withholds() {
	isGone := func(i *boxItem) bool {
		if i.state == open || i.copy == nil || !b.isGone(i.copy.OriginProject) {
			return false
		}
		b.withheld[i.key] = true
		return true
	}
	b.items, b.kept = slices.DeleteFunc(b.items, isGone), slices.DeleteFunc(b.kept, isGone)
	b.regiven.withholds(b.calls, b.isGone)
}

func (b *inbox) projectIsBack(now time.Time) {
	clear(b.withheld)
	b.readsAgain(now)
}
