package voice

import (
	"fmt"
	"testing"
	"time"
)

// wakeCount is how many agents the roster keeps round state for (wakes).
func (r *JoinedAgents) wakeCount() int {
	r.wmu.Lock()
	defer r.wmu.Unlock()
	return len(r.wakes)
}

// TestAnAgentsRoundStateGoesOnceItsIntervalHasPassed fails if the roster
// keeps the round state of an agent it owes nothing once the agent's
// interval has passed. A JOIN may name any session id, so each id that ever
// joined would then hold memory for the life of the process. Twenty agents
// each join, get a pointer and leave, and no event comes after: one interval
// after their rounds began, the roster keeps none of them.
//
// Two controls. One millisecond before the interval ends each agent is still
// kept, since its interval holds back its next round for new lines: state
// dropped sooner would let a JOIN, a LEAVE and a JOIN again give an agent two
// such rounds in one interval. And a check of each agent after the interval
// leaves none kept, so the count can reach zero.
func TestAnAgentsRoundStateGoesOnceItsIntervalHasPassed(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("m1")
	rig.say("m1", "one")
	const agents = 20
	for i := range agents {
		agent := fmt.Sprintf("a%d", i)
		rig.join(agent)
		if n := len(rig.envoy.to(agent)); n != 1 {
			t.Fatalf("control: the JOIN of %s gave %d pointers, want the one of the line stored before it", agent, n)
		}
		rig.leave(agent)
	}
	if rows := rig.joins(); len(rows) != 0 {
		t.Fatalf("control: every agent left, and the store still acts on %+v", rows)
	}

	rig.clock.Advance(rig.roster.cfg.Interval - time.Millisecond)
	rig.settled()
	if n := rig.roster.wakeCount(); n != agents {
		t.Fatalf("control: one millisecond before the agents' interval ends the roster keeps the round state of %d agents, want all %d: their interval still runs", n, agents)
	}
	rig.clock.Advance(time.Millisecond)
	rig.settled()
	if n := rig.roster.wakeCount(); n != 0 {
		t.Errorf("one interval after their rounds began, the roster keeps the round state of %d agents that are owed nothing, want none", n)
	}

	for i := range agents {
		rig.roster.wake(fmt.Sprintf("a%d", i))
	}
	rig.settled()
	if n := rig.roster.wakeCount(); n != 0 {
		t.Errorf("control: a check of each agent after its interval left the round state of %d agents, want none", n)
	}
}
