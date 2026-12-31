package voice

import (
	"testing"
	"time"
)

// sendLocks reports whether the roster holds a send lock for agent, and how
// many send locks it holds in all.
func sendLocks(r *JoinedAgents, agent string) (held bool, all int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, held = r.senders[agent]
	return held, len(r.senders)
}

// TestTheSendLockOfAnAgentThatLeftIsDropped fails if the roster keeps the
// send lock of an agent once nothing holds it: the agent has left, so it has
// no open join, no owed pointer and no flight, and its sender has returned.
// A lock kept for each agent ever seen grows the map for as long as the unit
// runs. The control is the same read while the agent's send is held, which
// must find the lock its sender holds.
func TestTheSendLockOfAnAgentThatLeftIsDropped(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("m1")
	rig.join("a1")
	rig.say("m1", "one")
	started, release := rig.envoy.holdNextSendTo("a1")
	done := make(chan struct{})
	go func() {
		defer close(done)
		rig.round()
	}()
	rig.awaitSend(started, "the round's pointer to a1")
	if held, _ := sendLocks(rig.roster, "a1"); !held {
		t.Fatal("control: while a1's send is held the roster holds no send lock for a1, so the read below cannot see one")
	}
	close(release)
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the round did not return within 30 s of its send's release")
	}
	rig.leave("a1")
	if open := rig.openJoinsOf("a1"); len(open) != 0 {
		t.Fatalf("setup: a1 still has open joins after its LEAVE: %+v", open)
	}
	owed, err := rig.store.JoinedAgentsOwedAPointer()
	if err != nil {
		t.Fatal(err)
	}
	listed := rig.listed("m1")
	for _, a := range append(owed, listed...) {
		if a.Agent == "a1" && (a.Owed != nil || a.Flight != nil) {
			t.Fatalf("setup: a1 is still owed a pointer or holds a flight after its LEAVE: %+v", a)
		}
	}
	if len(listed) != 1 || listed[0].Agent != "a1" {
		t.Fatalf("setup: m1 lists %+v; want a1's one join, so the checks above read its row", listed)
	}
	if held, all := sendLocks(rig.roster, "a1"); held || all != 0 {
		t.Errorf("after a1 left and its sender returned, the roster holds a send lock for a1: %t, and %d send locks in all; want none", held, all)
	}
}
