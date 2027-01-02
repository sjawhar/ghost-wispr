package voice

import (
	"testing"
	"time"
)

// TestNoRoundRunsWhileNoAgentIsOwedAPointer fails if anything runs a round
// while no agent is owed a pointer: a registry read or a send in five
// intervals of a test clock with joined agents and no new line. Events start
// each round (spec, #pointer-on-event), and with no line, no end, no delete,
// no JOIN and no open of the Envoy session, no agent is owed a pointer.
//
// The steps are verification's own. The voice's Envoy session is open, and
// agent-1 joins while nothing records: five intervals. A recorder session
// starts and agent-2 joins it, with no line stored: five intervals. Each
// window begins once the JOIN's title read has returned, which is a registry
// read of its own. A stored line then gives each agent one pointer before
// the clock moves, agent-1's waiting join bound to the meeting in that round:
// five intervals. A second stored line then gives each agent one more
// pointer before the clock moves; the window before it has run out the
// interval of each agent's first pointer. In each window the unit reads no
// agent's Envoy state and sends nothing.
//
// Two more steps follow: the end, which sends each agent its last pointer,
// and agent-3's join, which waits for a meeting while nothing records, and
// five intervals once more. A round once in each interval, as v27 ran, reads
// each joined agent's Envoy state in each window, and fails this test; so
// does a round that each round's own timer starts one interval later, also
// for an agent owed nothing, in the window after the first pointers. The
// line steps are the in-test controls: a round there reads Envoy state and
// sends, so the counts can see one, and the last, a stored line of the next
// meeting, starts the waiting agent-3's round.
func TestNoRoundRunsWhileNoAgentIsOwedAPointer(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.run()
	var reads, sends int
	mark := func() { reads, sends = rig.envoy.readCount(), rig.envoy.allSends() }
	window := func(what string) {
		t.Helper()
		mark()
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
	// told is the step where each agent gets one more pointer before the
	// clock moves: since the previous pointer's to_ms, with the 1 line
	// stored at line. Its reads and sends are the control that the
	// counts see a round.
	told := func(what string, line int64, agents ...string) {
		t.Helper()
		if rig.envoy.readCount() == reads || rig.envoy.allSends() == sends {
			t.Errorf("control: %s read no Envoy state or sent nothing, so the counts cannot see a round", what)
		}
		for _, agent := range agents {
			stored := rig.envoy.to(agent)
			if len(stored) == 0 {
				t.Fatalf("%s sent %s no pointer, want one", what, agent)
			}
			var since int64
			if n := len(stored); n > 1 {
				since = stored[n-2].number(t, "to_ms")
			}
			p := stored[len(stored)-1]
			if p.field("ended") != "false" || p.number(t, "since") != since || p.number(t, "to_ms") != line || p.number(t, "lines") != 1 {
				t.Errorf("%s sent %s:\n%s\nwant one pointer since %d, to %d, with its 1 line", what, agent, p.text, since, line)
			}
		}
	}

	rig.join("agent-1")
	window("after a JOIN while nothing records")

	rig.record("sess-1")
	rig.join("agent-2")
	window("after a recorder start and a JOIN, with no line")
	if n := len(rig.envoy.to("agent-1")) + len(rig.envoy.to("agent-2")); n != 0 {
		t.Fatalf("Envoy stored %d pointers before any line was stored, want none", n)
	}

	mark()
	line := rig.say("sess-1", "the bridge holds")
	rig.stored("sess-1")
	told("the first stored line", line, "agent-1", "agent-2")
	for _, agent := range []string{"agent-1", "agent-2"} {
		rig.onePointer(agent)
	}
	window("after the first pointers, with no new line")

	mark()
	line = rig.say("sess-1", "the hinge is cut")
	rig.stored("sess-1")
	told("the second stored line", line, "agent-1", "agent-2")
	for _, agent := range []string{"agent-1", "agent-2"} {
		if stored := rig.envoy.to(agent); len(stored) != 2 {
			t.Fatalf("after two stored lines Envoy stored %d pointers for %s, want 2:\n%s", len(stored), agent, pointersOf(stored))
		}
	}

	rig.end("sess-1")
	for _, agent := range []string{"agent-1", "agent-2"} {
		if stored := rig.envoy.to(agent); len(stored) != 3 || stored[2].field("ended") != "true" {
			t.Fatalf("control: the end sent %s %d pointers, want two live ones and its last:\n%s", agent, len(stored), pointersOf(stored))
		}
	}
	rig.clock.Advance(time.Minute)
	rig.join("agent-3")
	if joins := rig.joins(); len(joins) != 1 || joins[0].Agent != "agent-3" || joins[0].SessionID != "" || !joins[0].LeftAt.IsZero() {
		t.Fatalf("control: the roster acts on %+v, want agent-3's join alone, open and waiting for a meeting", joins)
	}
	window("after the end, with a join that waits for a meeting")

	// Control: a stored line of the next meeting starts agent-3's round,
	// which reads its Envoy state and sends.
	mark()
	rig.record("sess-2")
	line = rig.say("sess-2", "the gate is shut")
	rig.stored("sess-2")
	told("a stored line of sess-2", line, "agent-3")
	if stored := rig.envoy.to("agent-3"); len(stored) != 1 || stored[0].field("session") != "sess-2" {
		t.Errorf("control: a stored line of sess-2 sent agent-3 %d pointers, want one of sess-2:\n%s", len(stored), pointersOf(stored))
	}
}
