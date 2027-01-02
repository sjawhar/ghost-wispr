package cievidence

import "time"

type Order int

const (
	Equal Order = iota
	Older
	Newer
	Unresolved
)

func (o Order) String() string {
	switch o {
	case Equal:
		return "equal"
	case Older:
		return "older"
	case Newer:
		return "newer"
	default:
		return "unresolved"
	}
}

func CompareRun(held, incoming CheckRun) Order {
	if held.ID != incoming.ID {
		return byNumber(held.ID, incoming.ID)
	}
	if order := byNumber(held.Status.rank(), incoming.Status.rank()); order != Equal {
		return order
	}
	if held.Status.rank() < RunCompleted.rank() {
		switch {
		case sameObservation(held, incoming):
			return Equal
		case held.Read != nil || incoming.Read != nil:
			return Older
		case incoming.StartedAt.After(held.StartedAt):
			return Newer
		case held.StartedAt.After(incoming.StartedAt):
			return Older
		case incoming.Status > held.Status:
			return Newer
		default:
			return Older
		}
	}
	switch {
	case held.Unresolved && incoming.Read != nil:
		return settledByRead(held, *incoming.Read)
	case sameObservation(held, incoming):
		return Equal
	case held.Read != nil && incoming.Read != nil:
		switch {
		case incoming.Read.ReadAt.After(held.Read.ReadAt):
			return Newer
		case held.Read.ReadAt.After(incoming.Read.ReadAt):
			return Older
		default:
			return Unresolved
		}
	case incoming.Read != nil:
		return settledByRead(held, *incoming.Read)
	case held.Read != nil && incoming.Seq > 0 && atOrBefore(incoming.Epoch, incoming.Seq, *held.Read):
		return Older
	default:
		return Unresolved
	}
}

func settledByRead(held CheckRun, read ReadPoint) Order {
	if atOrBefore(held.Epoch, held.Seq, read) {
		return Newer
	}
	return Unresolved
}

func atOrBefore(epoch int64, seq uint64, read ReadPoint) bool {
	return epoch < read.BoundaryEpoch || epoch == read.BoundaryEpoch && seq <= read.Boundary
}

func sameObservation(a, b CheckRun) bool {
	return a.Status == b.Status && a.Conclusion == b.Conclusion &&
		sameTime(a.StartedAt, b.StartedAt, a.Held, b.Held) && sameTime(a.CompletedAt, b.CompletedAt, a.Held, b.Held)
}

func sameTime(at, bt time.Time, aHeld, bHeld bool) bool {
	return at.Equal(bt) || aHeld && at.IsZero() || bHeld && bt.IsZero()
}

func NewestRunOfName(runs []CheckRun, name string) (CheckRun, bool) {
	var newest CheckRun
	found := false
	for _, run := range runs {
		if run.Name == name && (!found || run.ID > newest.ID) {
			newest, found = run, true
		}
	}
	return newest, found
}

func CompareStatus(held, incoming Status) Order {
	switch {
	case incoming.CreatedAt.After(held.CreatedAt):
		return Newer
	case held.CreatedAt.After(incoming.CreatedAt):
		return Older
	case incoming.ID != held.ID:
		return byNumber(held.ID, incoming.ID)
	case incoming.State == held.State:
		return Equal
	case incoming.State > held.State:
		return Newer
	default:
		return Older
	}
}

func RevisionNewer(held, incoming Revision) bool {
	return held.Head() == incoming.Head() && incoming.Seq > held.Seq
}

func byNumber[N int | int64](held, incoming N) Order {
	switch {
	case incoming > held:
		return Newer
	case incoming < held:
		return Older
	default:
		return Equal
	}
}

// AttemptSetOrder describes how the check-run IDs in an incoming attempt set differ from held IDs.
type AttemptSetOrder string

const (
	AttemptSetNewer AttemptSetOrder = "newer"
	AttemptSetEqual AttemptSetOrder = "equal"
	AttemptSetOlder AttemptSetOrder = "older"
	AttemptSetMixed AttemptSetOrder = "mixed"
)

// CompareAttemptIDs compares the names an incoming settlement reports with the held IDs.
func CompareAttemptIDs[Run any](held map[string]int64, incoming []Run, identify func(Run) (string, int64)) AttemptSetOrder {
	var higher, lower bool
	for _, run := range incoming {
		name, id := identify(run)
		heldID, found := held[name]
		switch {
		case !found || id > heldID:
			higher = true
		case id < heldID:
			lower = true
		}
	}
	switch {
	case higher && lower:
		return AttemptSetMixed
	case higher:
		return AttemptSetNewer
	case lower:
		return AttemptSetOlder
	default:
		return AttemptSetEqual
	}
}
