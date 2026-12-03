package voice

import (
	"testing"
	"time"
)

// HoldHeldWaits makes each of heldCompleted's waits for a held reply's end
// last until the test ends, so a stop always lands while it waits; waiting
// receives once for each wait that began. It restores the real wait when the
// test ends.
func HoldHeldWaits(t testing.TB) (waiting <-chan time.Duration) {
	began := make(chan time.Duration, 16)
	never := make(chan time.Time)
	was := heldWait
	heldWait = func(d time.Duration) (<-chan time.Time, func() bool) {
		select {
		case began <- d:
		default:
		}
		return never, func() bool { return true }
	}
	t.Cleanup(func() { heldWait = was })
	return began
}
