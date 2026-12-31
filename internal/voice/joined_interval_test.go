package voice

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/fakeclock"
)

// roundClock is the rig's clock as the roster sees it, counting the timers
// the roster arms and those that ran. The fake clock runs a timer on the
// goroutine that moves it, so once a step of the clock returns, ran tells
// the test whether an agent's interval ended in that step.
type roundClock struct {
	*fakeclock.Clock
	set, ran atomic.Int64
}

func (c *roundClock) AfterFunc(d time.Duration, f func()) interface{ Stop() bool } {
	c.set.Add(1)
	return c.Clock.AfterFunc(d, func() { c.ran.Add(1); f() })
}

// TestTheRostersOwnTimerGivesOnePointerAnIntervalAndNamesALineWithin90s
// runs rounds on the roster's own events and timers, not rounds the test
// calls, and fails if they give an agent more than one round for new lines
// in one interval, if the interval is not 60 s, or if it is measured from a
// round's end rather than its start. The event of a stored line
// (LinesStored) starts the first round; a line stored while a round runs
// waits, and the next round starts when the agent's interval ends, one
// interval after the start of the round before, on the timer the roster
// arms for that end. Each round's store takes 29.9 s of the 30 s round
// deadline, and a line is stored just after each round read its range: R3
// lets that line wait longest, and it must be named in a pointer Envoy
// stores within the 60 s interval and one 30 s round deadline of it, 90 s.
//
// The test moves the clock one millisecond at a time and stops at the step
// in which the roster's timer runs, so each round reads the clock at the
// instant its timer made it due, and nothing here waits on how loaded the
// box is.
func TestTheRostersOwnTimerGivesOnePointerAnIntervalAndNamesALineWithin90s(t *testing.T) {
	runParallel(t)
	const (
		interval = time.Minute // spec Design: "The interval is 60 s."
		// Spec v17's one deadline of 30 s for one agent's round.
		deadline = 30 * time.Second
		rounds   = 3
		// The store of each pointer takes 29.9 s; say takes the clock's
		// first millisecond of it.
		store = 29*time.Second + 900*time.Millisecond
	)
	rig := newJoinRig(t, "")
	clock := &roundClock{Clock: rig.clock}
	rig.roster.cfg.Clock = clock
	rig.record("sess-1")
	rig.join("agent-1")
	rig.say("sess-1", "the granite is cut")

	var starts []time.Time
	var lineAt time.Time
	var line int64
	// A test that stops early lets every held send go, so the rounds can
	// end at the rig's cleanup, which runs after this one.
	var holds []chan struct{}
	hold := func() (started, release chan struct{}) {
		started, release = rig.envoy.holdNextSend()
		holds = append(holds, release)
		return started, release
	}
	t.Cleanup(func() {
		for _, r := range holds {
			select {
			case <-r:
			default:
				close(r)
			}
		}
	})
	started, release := hold()
	// The flush's event returns at once, and the round it starts holds in
	// its send, so the test waits for that send, not for the roster to
	// settle.
	rig.roster.LinesStored("sess-1")
	for round := 1; round <= rounds; round++ {
		if round > 1 {
			// Step to the end of the agent's interval, which the roster's
			// own timer marks, and no further: three intervals is far past
			// any due round.
			for step := time.Duration(0); clock.ran.Load() < int64(round-1); step += time.Millisecond {
				if step > 3*interval {
					t.Fatalf("no round came within %s of round %d's start", 3*interval, round-1)
				}
				rig.clock.Advance(time.Millisecond)
			}
		}
		rig.awaitSend(started, fmt.Sprintf("round %d's pointer", round))
		starts = append(starts, rig.clock.Now())
		// The round has read its range: a line stored now is just after it,
		// and its flush's event comes while the round runs.
		at := rig.clock.Now()
		said := rig.say("sess-1", fmt.Sprintf("the beam %d rests", round))
		rig.roster.LinesStored("sess-1")
		if round == 1 {
			lineAt, line = at, said
		}
		var next, let chan struct{}
		if round < rounds {
			next, let = hold()
		}
		rig.clock.Advance(store - time.Millisecond)
		close(release)
		rig.settled()
		if !rig.rounds.recorded(int64(round)) {
			t.Fatalf("round %d's pointer was not written down once the roster settled", round)
		}
		if clock.set.Load() < int64(round) {
			t.Fatalf("the roster armed %d timers by the end of round %d, want one for the end of each round's interval", clock.set.Load(), round)
		}
		started, release = next, let
	}

	for i := 1; i < len(starts); i++ {
		if gap := starts[i].Sub(starts[i-1]); gap != interval {
			t.Errorf("round %d started %s after round %d; want one interval, %s, from the start of the round before", i+1, gap, i, interval)
		}
	}
	stored := rig.envoy.to("agent-1")
	if len(stored) != rounds {
		t.Fatalf("Envoy stored %d pointers for agent-1 in %d rounds, want one a round:\n%s", len(stored), rounds, pointersOf(stored))
	}
	for i := 1; i < len(stored); i++ {
		if gap := stored[i].at.Sub(stored[i-1].at); gap < interval {
			t.Errorf("agent-1's pointers %d and %d were stored %s apart; want at most one in each interval of %s", i, i+1, gap, interval)
		}
	}
	p, ok := pointerOf(t, stored, "sess-1", line)
	if !ok {
		t.Fatalf("no pointer named the line stored just after the first round read its range:\n%s", pointersOf(stored))
	}
	span := p.at.Sub(lineAt)
	t.Logf("rounds started at %v after the first; the line was named in a pointer Envoy stored %s after it", sinceTheFirst(starts), span)
	if span > interval+deadline {
		t.Errorf("the line stored just after a round read its range was named in a pointer Envoy stored %s after it; want within the interval and one round deadline, %s", span, interval+deadline)
	}
}

// sinceTheFirst gives the times in at as spans after the first of them.
func sinceTheFirst(at []time.Time) []time.Duration {
	out := make([]time.Duration, len(at))
	for i := range at {
		out[i] = at[i].Sub(at[0])
	}
	return out
}
