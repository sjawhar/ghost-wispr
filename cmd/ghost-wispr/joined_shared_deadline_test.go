package main

import (
	"testing"
	"time"
)

// TestAnAgentsSendsShareItsRoundDeadlineWithItsRegistryRead drives the unit's
// real Envoy HTTP client against a listener that answers a registry read in
// 10 s and would store a pointer in 25 s. Spec v17 gives one agent's round
// one deadline of 30 s: "the registry read takes at most 15 s of it, and that
// agent's sends share the rest". The read leaves the send about 20 s, so the
// unit must give the send up near 20 s, and Envoy stores nothing in that
// round. A send given a fresh 30 s after the read would be stored at 25 s
// instead.
//
// It runs on the wall clock through the real client over HTTP, as
// TestAStoreOfFourteenSecondsIsStoredThroughTheUnitsOwnEnvoyClient does, and
// costs about 30 to 40 s of it.
func TestAnAgentsSendsShareItsRoundDeadlineWithItsRegistryRead(t *testing.T) {
	runParallel(t)
	const (
		readWait  = 10 * time.Second
		storeWait = 25 * time.Second
		// The send has the round's 30 s less the 10 s read; the window
		// leaves 2 s each side for a loaded pod, and excludes both the 25 s
		// a stored send takes and the 30 s a fresh deadline would give.
		cutFrom, cutBy = 18 * time.Second, 22 * time.Second
	)
	hub := newJoinedHub(t)
	u := startJoinedUnit(t, joinedUnitConfig{hub: hub, interval: "1s", recorder: &unitRecorder{}})
	u.record(t)
	u.tell(t, "agent-1", "JOIN")
	hub.delays(readWait, storeWait)
	// The line is said once a round has read the registry slowly, so no
	// round whose read was quick before the delay began sends it: every
	// round from then on reads for 10 s first.
	waitForRig(t, "a registry read the listener held 10 s", func() bool { return hub.longestRead() >= readWait })
	u.say(t, "the moat is dry")

	first := u.waitSends(t, "agent-1", 1)[0]
	read := hub.longestRead()
	t.Logf("longest read %s; first send: took %s, accepted %v, cut %v", read.Round(time.Millisecond), first.took.Round(time.Millisecond), first.accepted, first.cut)
	if first.took < probeHeldLongEnough {
		t.Fatalf("control: the listener held the first send to agent-1 for %s, want at least %s: the rig's store delay injects nothing", first.took.Round(time.Millisecond), probeHeldLongEnough)
	}
	if !first.cut || first.accepted || first.took < cutFrom || first.took > cutBy {
		t.Errorf("the first send took %s (cut %v, accepted %v); want it cut between %s and %s, near the round's 30 s less the %s read: the read and the sends share one deadline",
			first.took.Round(time.Millisecond), first.cut, first.accepted, cutFrom, cutBy, read.Round(time.Millisecond))
	}
}
