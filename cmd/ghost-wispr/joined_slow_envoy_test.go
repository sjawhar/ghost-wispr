package main

import (
	"testing"
	"time"
)

// TestTheRoundDeadlineAndNotTheClientBoundCutsASlowEnvoy drives the unit's
// real Envoy HTTP client against a listener that answers slowly. Two bounds
// sit on that path: the client's own (newEnvoyHTTP, envoyCallBound, 35 s)
// and one agent's round deadline (internal/voice, agentRoundWait, 30 s, of
// which the registry read takes at most 15 s, registryReadWait). The round's
// deadline is the one that must cut, since the client's is longer:
//
//   - a read of 1 s and a store of 27 s fit in the round, so the pointer is
//     stored: a client bound under 28 s would cut it;
//   - a read of 1 s and a store of 33 s pass the round, so the send is cut
//     near 29 s, before the client's 35 s, and the next round sends it again
//     under the same key;
//   - a read of 20 s is cut at 15 s, which leaves a store of 14 s room.
//
// It runs on the wall clock through the real client over HTTP, as
// TestAStoreOfFourteenSecondsIsStoredThroughTheUnitsOwnEnvoyClient does; its
// subtests run beside each other and take about 35 s together.
func TestTheRoundDeadlineAndNotTheClientBoundCutsASlowEnvoy(t *testing.T) {
	runParallel(t)
	t.Run("read 1s, store 27s: stored in the round", func(t *testing.T) {
		t.Parallel()
		hub := newJoinedHub(t)
		u := startJoinedUnit(t, joinedUnitConfig{hub: hub, interval: "1s", recorder: &unitRecorder{}})
		u.record(t)
		u.tell(t, "agent-1", "JOIN")
		hub.delays(time.Second, 27*time.Second)
		u.say(t, "the moat is dry")
		s := u.waitSends(t, "agent-1", 1)[0]
		t.Logf("first send: took %s, accepted %v, cut %v", s.took.Round(time.Millisecond), s.accepted, s.cut)
		if s.took < 26*time.Second || !s.accepted || s.cut {
			t.Errorf("a store of 27 s after a read of 1 s was not stored: took %s, accepted %v, cut %v; the round's 30 s covers both", s.took.Round(time.Millisecond), s.accepted, s.cut)
		}
	})
	t.Run("read 1s, store 33s: cut at the round deadline, not the client bound, and resent under its key", func(t *testing.T) {
		t.Parallel()
		hub := newJoinedHub(t)
		u := startJoinedUnit(t, joinedUnitConfig{hub: hub, interval: "1s", recorder: &unitRecorder{}})
		u.record(t)
		u.tell(t, "agent-1", "JOIN")
		hub.delays(time.Second, 33*time.Second)
		u.say(t, "the moat is dry")
		first := u.waitSends(t, "agent-1", 1)[0]
		t.Logf("first send: took %s, accepted %v, cut %v", first.took.Round(time.Millisecond), first.accepted, first.cut)
		if !first.cut || first.accepted || first.took < 27*time.Second || first.took > 31*time.Second {
			t.Errorf("the first send took %s (cut %v, accepted %v); want it cut near 29 s, the round's 30 s less the 1 s read, before the client's 35 s", first.took.Round(time.Millisecond), first.cut, first.accepted)
		}
		hub.delays(0, 0)
		second := u.waitSends(t, "agent-1", 2)[1]
		t.Logf("second send: took %s, accepted %v, same key %v", second.took.Round(time.Millisecond), second.accepted, second.key == first.key)
		if second.key != first.key || !second.accepted || second.text != first.text {
			t.Errorf("the resend is key %s accepted %v, want the cut pointer's key %s and text", second.key, second.accepted, first.key)
		}
	})
	t.Run("read 20s, store 14s: the read is cut at 15s and the store fits", func(t *testing.T) {
		t.Parallel()
		hub := newJoinedHub(t)
		u := startJoinedUnit(t, joinedUnitConfig{hub: hub, interval: "1s", recorder: &unitRecorder{}})
		u.record(t)
		u.tell(t, "agent-1", "JOIN")
		hub.delays(20*time.Second, 14*time.Second)
		// The line is said once a round's read has been cut, so no round
		// whose read was quick before the delay began sends it.
		waitForRig(t, "a registry read the round cut", func() bool { return hub.longestRead() >= 14*time.Second })
		u.say(t, "the moat is dry")
		s := u.waitSends(t, "agent-1", 1)[0]
		read := hub.longestRead()
		t.Logf("longest read %s; first send: took %s, accepted %v, cut %v", read.Round(time.Millisecond), s.took.Round(time.Millisecond), s.accepted, s.cut)
		if read > 16*time.Second || read < 14*time.Second {
			t.Errorf("the registry read was held %s, want it cut near 15 s", read.Round(time.Millisecond))
		}
		if !s.accepted || s.cut || s.took < 13*time.Second {
			t.Errorf("the store of 14 s after a cut read was not stored: took %s, accepted %v, cut %v", s.took.Round(time.Millisecond), s.accepted, s.cut)
		}
	})
}
