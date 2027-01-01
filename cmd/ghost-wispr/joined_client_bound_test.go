package main

import (
	"testing"
	"time"
)

// This file measures the bound the unit's own Envoy HTTP client puts on the
// roster's calls (newEnvoyHTTP), against a listener that answers slowly. Two
// bounds sit on that path, the client's and the agent's own round deadline
// (internal/voice, agentRoundWait), and the shorter of them decides. A
// pointer the shorter bound cuts is late, never lost — the next round sends
// it again under the same key — but a client bound shorter than the round's
// deadline makes the round's deadline unreadable: it cuts every call at the
// same place whatever the round had left, so a slow Envoy loses the pointer
// the round would otherwise store.
//
// Everything here runs on the wall clock, through the real client, over
// HTTP: no fake clock reaches an http.Client's own Timeout. The probe costs
// about 15 s of wall clock by design (probeReadWait + probeStoreWait), which
// is what a measurement of a 10 s bound costs.

const (
	// probeReadWait and probeStoreWait are the architect's measured case: a
	// registry that answers in a second and a store that takes 14 s. Their
	// sum, 15 s, is the span the spec gives Envoy for a read and a store
	// together, and it is well inside the 30 s one agent's whole round has.
	probeReadWait  = time.Second
	probeStoreWait = 14 * time.Second

	// probeHeldLongEnough is the span that tells a held call from one the
	// listener answered at once. It sits between the two: far above the
	// milliseconds a listener with no delay takes, and far below both the
	// 10 s a cut call reached before R4 and the 14 s a stored one reaches
	// after it. A probe whose control used either bound could not tell the
	// two apart on a loaded machine.
	probeHeldLongEnough = 5 * time.Second
)

// TestAStoreOfFourteenSecondsIsStoredThroughTheUnitsOwnEnvoyClient drives the
// unit's real Envoy HTTP client against a listener that answers a registry
// read in 1 s and stores a pointer in 14 s. Both fit in the 30 s deadline one
// agent's whole round has, so the pointer must be stored.
//
// It was RED at 2a2032f8, before R4 lifted the client's bound: the client cut
// the store at its own 10 s and Envoy stored nothing, in a round that still
// had 29 s. It is red for each bound on its own, which is how it was checked:
// with the round raised to 60 s and the client left at 10 s the call was cut
// at 10 s, and with the client raised to 35 s and the round dropped to 10 s
// it was cut at 8.998 s, the round's 10 s less the registry read.
func TestAStoreOfFourteenSecondsIsStoredThroughTheUnitsOwnEnvoyClient(t *testing.T) {
	runParallel(t)
	hub := newJoinedHub(t)
	u := startJoinedUnit(t, joinedUnitConfig{hub: hub, interval: "1s", recorder: &unitRecorder{}})
	id := u.record(t)
	u.tell(t, "agent-1", "JOIN")
	hub.delays(probeReadWait, probeStoreWait)
	u.say(t, "the moat is dry")

	sends := u.waitSends(t, "agent-1", 1)

	// The controls run first: a probe that measures a bound is worth no more
	// than the delay it was supposed to meet. Each fails if the rig's delay
	// switch stopped injecting, whichever bound cut the call.
	if len(sends) == 0 {
		t.Fatalf("control: the listener took no send for agent-1 at all, so this probe measures no bound: the roster sent nothing")
	}
	if sends[0].took < probeHeldLongEnough {
		t.Fatalf("control: the listener held the first send to agent-1 for %s, want at least %s of the %s it was told to hold it: the rig's store delay injects nothing",
			sends[0].took.Round(time.Millisecond), probeHeldLongEnough, probeStoreWait)
	}
	if read := hub.longestRead(); read < probeReadWait {
		t.Fatalf("control: the longest registry read the listener held was %s, want at least %s: the rig's read delay injects nothing",
			read.Round(time.Millisecond), probeReadWait)
	}

	if sends[0].cut || !sends[0].accepted {
		t.Fatalf("the unit gave up on the pointer after %s and Envoy stored none. The listener answered the registry read in %s and would have answered the store in %s: %s together, inside the 30 s one agent's round has (internal/voice, agentRoundWait). A bound shorter than that cut the call. Two bounds are on this path, the unit's own Envoy HTTP client's (newEnvoyHTTP, envoyCallBound) and the agent's round deadline, and this probe does not say which of them cut it.",
			sends[0].took.Round(time.Millisecond), probeReadWait, probeStoreWait, probeReadWait+probeStoreWait)
	}
	if sends[0].field("session") != id || sends[0].num("lines") != 1 {
		t.Errorf("the pointer the listener stored names the meeting %q and %s lines, want %s and 1:\n%s",
			sends[0].field("session"), sends[0].field("lines"), id, sends[0].text)
	}
}
