package voice

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// hookSend is one send as heldHub saw it: when it began, the deadline its
// context carried (zero when it carried none), and whether that deadline
// ended it before the hub stored the pointer.
type hookSend struct {
	agent    string
	began    time.Time
	deadline time.Time
	cut      bool
}

// heldHub is Envoy holding each send to an agent for a span before it
// stores the pointer, as a slow hub does, or until the send's own context
// ends, where the unit's client gives up and the hub stores nothing. It is
// meant for a testing/synctest bubble: the span and the roster's context
// deadlines then run on the bubble's clock, which moves only while every
// goroutine in it waits, so a hold of 29 s takes no wall-clock time and a
// host that runs the test late moves no deadline.
type heldHub struct {
	JoinedEnvoy

	mu    sync.Mutex
	holds map[string]time.Duration
	sends []hookSend
}

func (h *heldHub) Send(ctx context.Context, request *envoy.SendRequest) (envoy.SendResult, error) {
	sent := hookSend{agent: request.Target, began: time.Now()}
	sent.deadline, _ = ctx.Deadline()
	h.mu.Lock()
	hold := h.holds[request.Target]
	h.mu.Unlock()
	held := time.NewTimer(hold)
	defer held.Stop()
	select {
	case <-held.C:
	case <-ctx.Done():
		sent.cut = true
	}
	h.mu.Lock()
	h.sends = append(h.sends, sent)
	h.mu.Unlock()
	if sent.cut {
		return envoy.SendResult{}, ctx.Err()
	}
	return h.JoinedEnvoy.Send(ctx, request)
}

// sendsTo are the sends made to agent, in order.
func (h *heldHub) sendsTo(agent string) []hookSend {
	h.mu.Lock()
	defer h.mu.Unlock()
	var mine []hookSend
	for _, s := range h.sends {
		if s.agent == agent {
			mine = append(mine, s)
		}
	}
	return mine
}

// TestAnEndGivesEachAgentsRoundADeadlineOfItsOwn is B2's second half: the
// end of a meeting (SessionEnded) starts one round for each agent owed its
// last pointer, and each round runs on one deadline of that agent's own
// (agentRoundWait), so what one agent's sends take spends no other agent's
// bound. Two agents are owed the last pointer of m1, and Envoy holds a1's
// send 29 s and a2's 14 s: each fits a 30 s deadline of its own, so Envoy
// stores both.
//
// It fails under a bound of 10 s for each send (289728d5's envoyCallWait),
// which cuts both; under one 30 s deadline that the agents spend in turn,
// which leaves the second agent 1 s or 16 s, too little for its send; and
// under a round whose sends carry no deadline, which lets a hub that never
// answers hold the agent's round with nothing to end it. It runs in a
// testing/synctest bubble (heldHub), so no 29 s of wall-clock time pass.
func TestAnEndGivesEachAgentsRoundADeadlineOfItsOwn(t *testing.T) {
	runParallel(t)
	// The rig is made outside the bubble: a goroutine of its store's
	// connection pool outlives the store's Close, and a bubble must end with
	// every goroutine it started (as internal/session's R3 tests do).
	rig := newJoinRig(t, "")
	rig.record("m1")
	rig.join("a1")
	rig.join("a2")
	line := rig.say("m1", "one")
	rig.endWrite("m1")
	holds := map[string]time.Duration{"a1": 29 * time.Second, "a2": 14 * time.Second}
	hub := &heldHub{JoinedEnvoy: rig.envoy, holds: holds}
	rig.roster.cfg.Envoy = hub
	// Spec v17's one deadline of 30 s for one agent's round, written here
	// rather than read from agentRoundWait, so the test holds the code to
	// the spec's number.
	const agentDeadline = 30 * time.Second

	inBubble(t, rig.roster, func() {
		began := time.Now()
		// The end returns at once; the rounds it started run on, and the
		// test waits for them on the bubble's clock.
		rig.roster.SessionEnded("m1")
		rig.settled()

		for _, agent := range []string{"a1", "a2"} {
			sends := hub.sendsTo(agent)
			if len(sends) == 0 {
				t.Fatalf("control: the end started no round that sent to %s, want the last pointer of m1 it is owed", agent)
			}
			if stored := rig.envoy.to(agent); len(stored) != 1 || stored[0].field("ended") != "true" || stored[0].number(t, "to_ms") != line {
				t.Errorf("Envoy stored %d pointers for %s, whose send Envoy held %s, beside another agent's held %s; want its last pointer of m1 to %d: each agent's round has 30 s of its own:\n%s",
					len(stored), agent, holds[agent], holds[theOtherOf(agent)], line, pointersOf(stored))
			}
			for _, s := range sends {
				if s.cut {
					t.Errorf("the send to %s, begun %s after the end and held %s, was cut at %s after the end; want it stored inside a 30 s deadline of %s's own",
						agent, s.began.Sub(began), holds[agent], s.deadline.Sub(began), agent)
				}
				switch {
				case s.deadline.IsZero():
					t.Errorf("the send to %s carried no deadline; want one at most %s after the end: a hub that never answers must not hold the agent's round for ever",
						agent, agentDeadline)
				case s.deadline.Sub(began) > agentDeadline:
					t.Errorf("the send to %s carried a deadline %s after the end; want one at most %s after it",
						agent, s.deadline.Sub(began), agentDeadline)
				}
			}
		}
	})
}

// theOtherOf is the other agent of the two in
// TestAnEndGivesEachAgentsRoundADeadlineOfItsOwn.
func theOtherOf(agent string) string {
	if agent == "a1" {
		return "a2"
	}
	return "a1"
}
