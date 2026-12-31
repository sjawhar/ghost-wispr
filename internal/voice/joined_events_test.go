package voice

import (
	"testing"
	"time"
)

// TestNoRoundRunsWhileNoAgentIsOwedAPointer fails if anything runs a round
// while no line is stored: a registry read or a send in five intervals of a
// test clock with joined agents and no new line. Events start each round
// (spec, #pointer-on-event), and with no line, no end, no delete, no JOIN and
// no open of the Envoy session, no agent is owed a pointer. The clock runs
// five intervals twice: while a meeting records, with two agents bound to it
// that have had a pointer to each of its lines, and while nothing records,
// with their joins ended and told, and one agent that waits for a meeting.
// A round once in each interval, as v27 ran, reads each joined agent's Envoy
// session in each one, and fails this test. The end is the control: one
// stored line of the next meeting starts the waiting agent's round, which
// reads its Envoy state and sends, so the counts can see a round.
func TestNoRoundRunsWhileNoAgentIsOwedAPointer(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	rig.run()
	rig.say("sess-1", "the bridge holds")
	rig.stored("sess-1")
	rig.onePointer("agent-1")
	rig.clock.Advance(time.Minute)
	// A JOIN during a recording is owed the lines from before it: its own
	// round sends them, before the window.
	rig.join("agent-2")
	rig.settled()
	rig.onePointer("agent-2")

	reads, sends := rig.envoy.readCount(), rig.envoy.allSends()
	window := func(what string) {
		t.Helper()
		for range 5 * 6 {
			rig.clock.Advance(10 * time.Second)
			rig.settled()
		}
		if n := rig.envoy.readCount() - reads; n != 0 {
			t.Errorf("five intervals %s read the Envoy state of an agent %d times, want none", what, n)
		}
		if n := rig.envoy.allSends() - sends; n != 0 {
			t.Errorf("five intervals %s made %d sends, want none", what, n)
		}
	}
	window("of a recording with no new line")

	rig.end("sess-1")
	for _, agent := range []string{"agent-1", "agent-2"} {
		if stored := rig.envoy.to(agent); len(stored) != 2 || stored[1].field("ended") != "true" {
			t.Fatalf("control: the end sent %s %d pointers, want its first and its last:\n%s", agent, len(stored), pointersOf(stored))
		}
	}
	rig.clock.Advance(time.Minute)
	rig.join("agent-3")
	rig.settled()
	if joins := rig.joins(); len(joins) != 1 || joins[0].Agent != "agent-3" || joins[0].SessionID != "" || !joins[0].LeftAt.IsZero() {
		t.Fatalf("control: the roster acts on %+v, want agent-3's join alone, open and waiting for a meeting", joins)
	}
	reads, sends = rig.envoy.readCount(), rig.envoy.allSends()
	window("while nothing records")

	// Control: a stored line of the next meeting starts agent-3's round,
	// which reads its Envoy state and sends.
	rig.record("sess-2")
	rig.say("sess-2", "the hinge is cut")
	rig.stored("sess-2")
	if n := rig.envoy.readCount() - reads; n == 0 {
		t.Errorf("control: a stored line read no Envoy state, so the count above cannot see a round")
	}
	if stored := rig.envoy.to("agent-3"); len(stored) != 1 || stored[0].field("session") != "sess-2" {
		t.Errorf("control: a stored line of sess-2 sent agent-3 %d pointers, want one of sess-2:\n%s", len(stored), pointersOf(stored))
	}
}
