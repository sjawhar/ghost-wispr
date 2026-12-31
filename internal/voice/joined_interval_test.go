package voice

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/fakeclock"
)

// roundClock is the rig's clock as the roster's loop sees it, counting the
// round timers the loop sets and those that ran. The fake clock runs a timer
// on the goroutine that moves it, so once a step of the clock returns, ran
// tells the test whether the loop's own timer made a round due in that step.
type roundClock struct {
	*fakeclock.Clock
	set, ran atomic.Int64
}

func (c *roundClock) AfterFunc(d time.Duration, f func()) interface{ Stop() bool } {
	c.set.Add(1)
	return c.Clock.AfterFunc(d, func() { c.ran.Add(1); f() })
}

// TestTheRostersOwnTimerGivesOnePointerAnIntervalAndNamesALineWithin90s
// runs the roster's own loop, not rounds the test calls, and fails if its
// timer brings rounds closer than one interval (an agent would get more than
// one pointer in it), if the interval is not 60 s, or if it is measured from
// a round's end rather than its start. Each round's store takes 29.9 s of
// the 30 s round deadline, and a line is stored just after each round read
// its range: R3 lets that line wait longest, and it must be named in a
// pointer Envoy stores within 90 s of it, the 60 s interval and one 30 s
// deadline.
//
// The test moves the clock one millisecond at a time and stops at the step
// in which the loop's timer runs, so each round reads the clock at the
// instant its timer made it due, and nothing here waits on how loaded the
// box is.
func TestTheRostersOwnTimerGivesOnePointerAnIntervalAndNamesALineWithin90s(t *testing.T) {
	runParallel(t)
	const (
		interval = time.Minute // spec Design: "The interval is 60 s."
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
	// A test that stops early lets every held send go, so the loop can
	// return at the rig's cleanup, which runs after this one.
	var holds []chan struct{}
	hold := func() (started, release chan struct{}) {
		started, release = rig.envoy.holdNextSend()
		holds = append(holds, release)
		return started, release
	}
	started, release := hold()
	rig.run()
	t.Cleanup(func() {
		for _, r := range holds {
			select {
			case <-r:
			default:
				close(r)
			}
		}
	})
	for round := 1; round <= rounds; round++ {
		if round > 1 {
			// Step to the round the loop's own timer makes due, and no
			// further: three intervals is far past any due round.
			for step := time.Duration(0); clock.ran.Load() < int64(round-1); step += time.Millisecond {
				if step > 3*interval {
					t.Fatalf("no round came within %s of round %d's start", 3*interval, round-1)
				}
				rig.clock.Advance(time.Millisecond)
			}
		}
		rig.awaitSend(started, fmt.Sprintf("round %d's pointer", round))
		starts = append(starts, rig.clock.Now())
		// The round has read its range: a line stored now is just after it.
		at := rig.clock.Now()
		said := rig.say("sess-1", fmt.Sprintf("the beam %d rests", round))
		if round == 1 {
			lineAt, line = at, said
		}
		var next, let chan struct{}
		if round < rounds {
			next, let = hold()
		}
		rig.clock.Advance(store - time.Millisecond)
		close(release)
		eventually(t, fmt.Sprintf("round %d's pointer written down", round), func() bool { return rig.rounds.recorded(int64(round)) })
		eventually(t, fmt.Sprintf("the loop to set the timer after round %d", round), func() bool { return clock.set.Load() >= int64(round) })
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
	if span > 90*time.Second {
		t.Errorf("the line stored just after a round read its range was named in a pointer Envoy stored %s after it; R3 allows 90s", span)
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
