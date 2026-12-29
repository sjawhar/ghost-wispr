package voice

import (
	"testing"
	"time"
)

// TestARunWaitsOnlyForAnExchangeWhoseFlushWillWriteItsRow: a run whose
// words left a row held by a later exchange waits for that exchange's own
// flush, which writes the shortening and this run's row together
// (originFlushesLaterLocked, prepareSplitRestLocked). It must wait only for
// a flush that will write: a flush abandons the runs of an exchange that is
// not bound, is deleted, keeps no rows, or has no heard span
// (flushSaidLocked, abandonSaidLocked), and an abandoned flush never
// reaches the waiting run, which would then keep neither a row nor the
// status it was decided with. It must not wait for an exchange it has
// already passed either, since that flush is done.
//
// Each case is the one before it with a single reason to wait removed, so
// every clause of the rule is read by at least one case, and the first case
// is the control: with nothing removed, the run waits. Two of the cases
// build a state the loop itself does not reach, and they read the clause
// that keeps the rule's reading plain: a talk that keeps no rows is already
// abandoned by the caller's own flush before the loop, and hear() writes
// the heard span's two ends in one locked step, so an exchange never holds
// one of them alone.
func TestARunWaitsOnlyForAnExchangeWhoseFlushWillWriteItsRow(t *testing.T) {
	from, to := time.Now(), time.Now().Add(time.Second)
	// build makes a talk of two exchanges: the first holds a run whose words
	// left row, the second holds row itself. change prepares the second.
	build := func(change func(ex *loopExchange, run *loopSaid)) (*loopExchange, *loopRow) {
		row := &loopRow{}
		tk := &talk{}
		first := &loopExchange{talk: tk, n: 1, bound: true, heardFrom: from, heardTo: to}
		second := &loopExchange{talk: tk, n: 2, bound: true, heardFrom: from, heardTo: to}
		holder := &loopSaid{speech: 2, row: row, dirty: true}
		second.said = []*loopSaid{holder}
		first.said = []*loopSaid{{speech: 1, origin: row}}
		tk.exchanges = []*loopExchange{first, second}
		if change != nil {
			change(second, holder)
		}
		return first, row
	}
	l := &Loop{}
	for _, c := range []struct {
		what   string
		change func(ex *loopExchange, run *loopSaid)
		wait   bool
	}{
		{"control: the later exchange will write the row", nil, true},
		{"the later exchange has no session yet", func(ex *loopExchange, _ *loopSaid) { ex.bound = false }, false},
		{"the later exchange's session was deleted", func(ex *loopExchange, _ *loopSaid) { ex.deleted = true }, false},
		{"the talk keeps no rows", func(ex *loopExchange, _ *loopSaid) { ex.talk.noRows = true }, false},
		{"the later exchange heard nothing", func(ex *loopExchange, _ *loopSaid) { ex.heardFrom, ex.heardTo = time.Time{}, time.Time{} }, false},
		{"the later exchange's heard span has no end", func(ex *loopExchange, _ *loopSaid) { ex.heardTo = time.Time{} }, false},
		{"the later exchange's run has no write to make", func(_ *loopExchange, run *loopSaid) { run.dirty = false }, false},
		{"no exchange holds the row", func(_ *loopExchange, run *loopSaid) { run.row = &loopRow{} }, false},
	} {
		first, row := build(c.change)
		if got := l.originFlushesLaterLocked(first, row); got != c.wait {
			t.Errorf("%s: the run waits %v, want %v", c.what, got, c.wait)
		}
	}

	// An exchange the flush has already passed writes nothing more, so a run
	// of the later exchange never waits for the earlier one.
	first, row := build(nil)
	second := first.talk.exchanges[1]
	second.said[0].row, second.said[0].origin = nil, row
	first.said = []*loopSaid{{speech: 1, row: row, dirty: true}}
	if l.originFlushesLaterLocked(second, row) {
		t.Error("a run waits for an exchange the flush has already passed, whose flush is done")
	}
}
