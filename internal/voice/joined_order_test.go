package voice

import (
	"context"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// These tests send JOIN and LEAVE with their places in the Envoy stream. A
// frame the unit refuses comes again after frames sent later
// (internal/envoy, TestANakedFrameHoldsTheResumePointBelowIt), and the agent
// needs no rule for messages that arrive out of order: the roster applies
// them in the order the agent sent them.

// onStreamA is seq's place on the stream the order tests' messages come on.
func onStreamA(seq uint64) storage.MessageOrder {
	return storage.MessageOrder{StreamID: "stream-A", Seq: seq}
}

// refuse delivers command from agent at order with the store's call failing
// once, and fails the test unless that call failed and the roster refused
// the message, so that Envoy would bring it again.
func (r *joinRig) refuse(command, agent string, order storage.MessageOrder, call string) {
	r.t.Helper()
	r.envoy.lives(agent, "agent "+agent)
	step := &failingLeaveStep{JoinedStore: r.rounds, call: call}
	r.roster.cfg.Store = step
	err := r.roster.deliver(context.Background(), command, agent, order)
	r.roster.cfg.Store = r.rounds
	if step.call != "" {
		r.t.Fatalf("%s from %s at %d made no %s call to fail", command, agent, order.Seq, call)
	}
	if err == nil {
		r.t.Fatalf("%s from %s at %d whose %s call failed was taken as delivered", command, agent, order.Seq, call)
	}
}

// noOpenJoin fails the test if agent has a join that has not ended.
func (r *joinRig) noOpenJoin(agent string) {
	r.t.Helper()
	open, err := r.store.OpenJoinedAgents()
	if err != nil {
		r.t.Fatal(err)
	}
	for i := range open {
		if open[i].Agent == agent {
			r.t.Errorf("%s has the open join %+v, want none", agent, open[i])
		}
	}
}

// laterRound stores a line in id a minute on and runs a round, and returns
// the pointers agent got in it.
func (r *joinRig) laterRound(id, text, agent string) []sentPointer {
	r.t.Helper()
	before := len(r.envoy.to(agent))
	r.clock.Advance(time.Minute)
	r.say(id, text)
	r.round()
	return r.envoy.to(agent)[before:]
}

// TestALeaveSentBeforeAJoinThatAppliedChangesNothing fails if a LEAVE that
// Envoy brings again after the agent's later JOIN applied ends that join.
// The agent's newest word is the JOIN, and it hears the meeting.
func TestALeaveSentBeforeAJoinThatAppliedChangesNothing(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.joinAt("agent-1", onStreamA(1))
	rig.refuse(leaveText, "agent-1", onStreamA(2), "leave")
	rig.joinAt("agent-1", onStreamA(3))
	if got := rig.laterRound("sess-1", "the bridge holds", "agent-1"); len(got) != 1 {
		t.Errorf("agent-1's newest word is its JOIN, and it got %d pointers, want 1:\n%s", len(got), pointersOf(got))
	}

	rig.leaveAt("agent-1", onStreamA(2))
	rig.openJoin("agent-1")
	if got := rig.laterRound("sess-1", "the hinge is cut", "agent-1"); len(got) != 1 {
		t.Errorf("after the LEAVE sent before its JOIN came again agent-1 got %d pointers, want 1:\n%s", len(got), pointersOf(got))
	}
}

// TestAJoinSentBeforeALeaveThatAppliedAddsNoJoin fails if a JOIN that Envoy
// brings again after the agent's later LEAVE applied adds a join, so that
// the agent whose newest word is LEAVE gets a pointer (R5).
func TestAJoinSentBeforeALeaveThatAppliedAddsNoJoin(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.refuse(joinText, "agent-1", onStreamA(1), "join")
	rig.leaveAt("agent-1", onStreamA(2))

	rig.joinAt("agent-1", onStreamA(1))
	rig.noOpenJoin("agent-1")
	if got := rig.laterRound("sess-1", "the bridge holds", "agent-1"); len(got) != 0 {
		t.Errorf("agent-1's newest word is its LEAVE, and it got %d pointers, want none:\n%s", len(got), pointersOf(got))
	}
}

// TestAMessageSentBeforeTheNewestAppliedChangesNothingAfterARestart fails if
// the place of the newest JOIN or LEAVE is lost when the unit starts again,
// so that a message Envoy brings again to the new process applies.
func TestAMessageSentBeforeTheNewestAppliedChangesNothingAfterARestart(t *testing.T) {
	runParallel(t)
	t.Run("a LEAVE sent before a JOIN", func(t *testing.T) {
		rig := newJoinRig(t, "")
		rig.record("sess-1")
		rig.joinAt("agent-1", onStreamA(1))
		rig.refuse(leaveText, "agent-1", onStreamA(2), "leave")
		rig.joinAt("agent-1", onStreamA(3))
		rig.say("sess-1", "the bridge holds")

		// The restart ends the meeting, so agent-1's join owes its last
		// pointer; a LEAVE that applied would drop it.
		next := rig.restart()
		next.envoy.lives("agent-1", "agent agent-1")
		next.recoverStaleSessions()
		next.leaveAt("agent-1", onStreamA(2))
		next.clock.Advance(time.Minute)
		next.round()
		if got := next.envoy.to("agent-1"); len(got) != 1 || got[0].field("session") != "sess-1" || got[0].field("ended") != "true" {
			t.Errorf("agent-1's newest word is its JOIN, and after the restart it got %d pointers, want the last pointer of sess-1:\n%s", len(got), pointersOf(got))
		}
	})
	t.Run("a JOIN sent before a LEAVE", func(t *testing.T) {
		rig := newJoinRig(t, "")
		rig.record("sess-1")
		rig.refuse(joinText, "agent-1", onStreamA(1), "join")
		rig.leaveAt("agent-1", onStreamA(2))

		next := rig.restart()
		next.envoy.lives("agent-1", "agent agent-1")
		next.recoverStaleSessions()
		next.record("sess-2")
		next.joinAt("agent-1", onStreamA(1))
		next.noOpenJoin("agent-1")
		if got := next.laterRound("sess-2", "the bridge holds", "agent-1"); len(got) != 0 {
			t.Errorf("agent-1's newest word is its LEAVE, and after the restart it got %d pointers, want none:\n%s", len(got), pointersOf(got))
		}
	})
}

// TestAMessageOnAnotherStreamApplies fails if a message is passed over for a
// place on another stream. Places on two streams cannot be compared, so the
// message that arrives is taken as the newer one.
func TestAMessageOnAnotherStreamApplies(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.joinAt("agent-1", onStreamA(5))
	rig.leaveAt("agent-1", storage.MessageOrder{StreamID: "stream-B", Seq: 2})
	rig.noOpenJoin("agent-1")

	rig.joinAt("agent-1", onStreamA(3))
	rig.openJoin("agent-1")
}

// TestAJoinSentBeforeARefusedLeaveKeepsThePointersHeld fails if a JOIN the
// agent sent before its refused LEAVE ends the hold when Envoy brings it
// again: the LEAVE is still the agent's newest word, and no pointer may go
// before it applies.
func TestAJoinSentBeforeARefusedLeaveKeepsThePointersHeld(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.joinAt("agent-1", onStreamA(1))
	rig.refuse(joinText, "agent-1", onStreamA(2), "join")
	rig.refuse(leaveText, "agent-1", onStreamA(3), "leave")

	rig.joinAt("agent-1", onStreamA(2))
	if got := rig.laterRound("sess-1", "the bridge holds", "agent-1"); len(got) != 0 {
		t.Errorf("agent-1's LEAVE 3 has not applied, and after JOIN 2 came again it got %d pointers, want none:\n%s", len(got), pointersOf(got))
	}
	rig.leaveAt("agent-1", onStreamA(3))
	rig.noOpenJoin("agent-1")
	if got := rig.laterRound("sess-1", "the hinge is cut", "agent-1"); len(got) != 0 {
		t.Errorf("agent-1 left, and it got %d pointers, want none:\n%s", len(got), pointersOf(got))
	}
}

// TestTheHoldKeepsTheNewestRefusedLeave fails if a pointer goes before the
// newest refused LEAVE applies, in JOIN 1, LEAVE 2 refused, JOIN 3 refused,
// LEAVE 4 refused, then LEAVE 2 and JOIN 3 again. Where JOIN 3 was refused
// before it applied anything, LEAVE 2 applies when it comes again, and a
// hold that kept LEAVE 2's place, not raised to LEAVE 4's, would end there.
// Where JOIN 3 was refused at its own write, it had applied LEAVE 2 first,
// and LEAVE 2 then comes again stale.
func TestTheHoldKeepsTheNewestRefusedLeave(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct{ name, joinCall string }{
		{"JOIN 3 refused before it applied anything", "order"},
		{"JOIN 3 refused at its write, after it applied LEAVE 2", "join"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			rig.record("sess-1")
			rig.joinAt("agent-1", onStreamA(1))
			rig.refuse(leaveText, "agent-1", onStreamA(2), "leave")
			rig.refuse(joinText, "agent-1", onStreamA(3), tc.joinCall)
			rig.refuse(leaveText, "agent-1", onStreamA(4), "leave")

			rig.leaveAt("agent-1", onStreamA(2))
			rig.joinAt("agent-1", onStreamA(3))
			if got := rig.laterRound("sess-1", "the bridge holds", "agent-1"); len(got) != 0 {
				t.Errorf("agent-1's LEAVE 4 has not applied, and after LEAVE 2 and JOIN 3 came again it got %d pointers, want none:\n%s", len(got), pointersOf(got))
			}
			rig.leaveAt("agent-1", onStreamA(4))
			rig.noOpenJoin("agent-1")
			if got := rig.laterRound("sess-1", "the hinge is cut", "agent-1"); len(got) != 0 {
				t.Errorf("agent-1 left, and it got %d pointers, want none:\n%s", len(got), pointersOf(got))
			}
		})
	}
}

// TestAJoinAfterARefusedLeaveAppliesThatLeaveFirst fails if a JOIN that ends
// the hold of a LEAVE the agent sent before it does not apply that LEAVE
// first. The agent left and then joined: it gets no last pointer of the
// meeting it left, and its JOIN starts a new join, not the one it left.
func TestAJoinAfterARefusedLeaveAppliesThatLeaveFirst(t *testing.T) {
	runParallel(t)
	t.Run("after the meeting it left ended", func(t *testing.T) {
		rig := newJoinRig(t, "")
		rig.record("sess-1")
		rig.joinAt("agent-1", onStreamA(1))
		rig.say("sess-1", "the bridge holds")
		rig.envoy.fails(errEnvoyDown)
		rig.end("sess-1")
		rig.envoy.fails(nil)
		rig.refuse(leaveText, "agent-1", onStreamA(2), "forget")

		rig.clock.Advance(time.Second)
		rig.record("sess-2")
		rig.joinAt("agent-1", onStreamA(3))
		got := rig.laterRound("sess-2", "the hinge is cut", "agent-1")
		if len(got) != 1 || got[0].field("session") != "sess-2" || got[0].field("ended") != "false" {
			t.Errorf("agent-1 left sess-1 and then joined sess-2, and got %d pointers, want one live pointer of sess-2 and no last pointer of sess-1:\n%s", len(got), pointersOf(got))
		}

		rig.leaveAt("agent-1", onStreamA(2))
		if open := rig.openJoin("agent-1"); open.SessionID != "sess-2" {
			t.Errorf("after the LEAVE sent before its JOIN came again agent-1's open join is of %q, want sess-2", open.SessionID)
		}
	})
	t.Run("while the meeting it left records", func(t *testing.T) {
		rig := newJoinRig(t, "")
		rig.record("sess-1")
		rig.joinAt("agent-1", onStreamA(1))
		first := rig.openJoin("agent-1")
		rig.refuse(leaveText, "agent-1", onStreamA(2), "leave")

		rig.joinAt("agent-1", onStreamA(3))
		rows, err := rig.store.JoinedAgentsOf("sess-1")
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 2 || rows[0].ID != first.ID || rows[0].LeaveReason != storage.LeaveMessage || !rows[1].LeftAt.IsZero() {
			t.Errorf("the joins of sess-1 are %+v; want join %d left with %q and a new one open", rows, first.ID, storage.LeaveMessage)
		}
	})
}

// TestAJoinWhoseWriteFailsAfterItsHeldLeaveWasStoredIsHeardWhenItComesAgain
// fails if a JOIN refused after the LEAVE it ended the hold of was stored
// cannot apply when Envoy brings it again. The LEAVE is stored at its own
// place, below the JOIN's, so the JOIN is newer.
func TestAJoinWhoseWriteFailsAfterItsHeldLeaveWasStoredIsHeardWhenItComesAgain(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.joinAt("agent-1", onStreamA(1))
	rig.refuse(leaveText, "agent-1", onStreamA(2), "leave")
	rig.refuse(joinText, "agent-1", onStreamA(3), "join")
	rig.noOpenJoin("agent-1")

	rig.joinAt("agent-1", onStreamA(3))
	rig.openJoin("agent-1")
	if got := rig.laterRound("sess-1", "the bridge holds", "agent-1"); len(got) != 1 {
		t.Errorf("agent-1's JOIN came again, and it got %d pointers, want 1:\n%s", len(got), pointersOf(got))
	}
}

// TestAStaleLeaveWhoseOrderReadFailedHoldsOnlyUntilItComesAgain fails if a
// LEAVE refused because its order could not be read, which Envoy brought
// again after a newer message applied, holds the agent's pointers once it
// comes again, or if a JOIN in between applies it. That LEAVE is older than
// the agent's newest word, so it changes nothing.
func TestAStaleLeaveWhoseOrderReadFailedHoldsOnlyUntilItComesAgain(t *testing.T) {
	runParallel(t)
	t.Run("the LEAVE comes again", func(t *testing.T) {
		rig := newJoinRig(t, "")
		rig.record("sess-1")
		rig.joinAt("agent-1", onStreamA(1))
		rig.leaveAt("agent-1", onStreamA(2))
		rig.joinAt("agent-1", onStreamA(3))
		rig.refuse(leaveText, "agent-1", onStreamA(2), "order")

		rig.leaveAt("agent-1", onStreamA(2))
		if got := rig.laterRound("sess-1", "the bridge holds", "agent-1"); len(got) != 1 {
			t.Errorf("agent-1's newest word is JOIN 3, and after the stale LEAVE came again it got %d pointers, want 1:\n%s", len(got), pointersOf(got))
		}
	})
	t.Run("a JOIN comes first", func(t *testing.T) {
		rig := newJoinRig(t, "")
		rig.record("sess-1")
		rig.joinAt("agent-1", onStreamA(1))
		rig.leaveAt("agent-1", onStreamA(2))
		rig.joinAt("agent-1", onStreamA(3))
		joined := rig.openJoin("agent-1")
		rig.refuse(leaveText, "agent-1", onStreamA(2), "order")

		rig.joinAt("agent-1", onStreamA(4))
		if open := rig.openJoin("agent-1"); open.ID != joined.ID {
			t.Errorf("JOIN 4 ended agent-1's join %d for the stale LEAVE 2 and opened %d, want join %d kept", joined.ID, open.ID, joined.ID)
		}
		if got := rig.laterRound("sess-1", "the bridge holds", "agent-1"); len(got) != 1 {
			t.Errorf("agent-1's newest word is JOIN 4, and it got %d pointers, want 1:\n%s", len(got), pointersOf(got))
		}
	})
}

// TestALeaveWhoseDropFailedDropsWhenItComesAgain fails if a LEAVE whose drop
// failed is stored at its place all the same: Envoy brings it again, it is
// then no newer than the stored place and changes nothing, and the last
// pointer it should have dropped goes to an agent that left.
func TestALeaveWhoseDropFailedDropsWhenItComesAgain(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.joinAt("agent-1", onStreamA(1))
	rig.say("sess-1", "the bridge holds")
	rig.envoy.fails(errEnvoyDown)
	rig.end("sess-1")
	rig.envoy.fails(nil)
	rig.refuse(leaveText, "agent-1", onStreamA(2), "forget")

	rig.leaveAt("agent-1", onStreamA(2))
	rig.clock.Advance(time.Minute)
	rig.round()
	if got := rig.envoy.to("agent-1"); len(got) != 0 {
		t.Errorf("agent-1 left, and it got %d pointers, want none:\n%s", len(got), pointersOf(got))
	}
}

// TestALoopDeliveryCarriesItsPlaceToTheRoster fails if the loop hands the
// roster a JOIN or LEAVE without the place its frame stood at in the stream
// (held.go). The JOIN below was sent before the LEAVE and comes after it, as
// a JOIN Envoy brings again after a refusal does: with no place it would
// apply, and the agent whose newest word is LEAVE would get a pointer (R5).
func TestALoopDeliveryCarriesItsPlaceToTheRoster(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.envoy.lives("agent-1", "the bridge agent")
	loop, _, _ := joinLoop(t, rig)
	loop.startSession("sess-1")
	for _, m := range []*envoy.Message{
		{EventID: "leave-11", SourceSession: "agent-1", Text: "LEAVE", IssuedAt: loopBase, StreamID: "stream-A", Seq: 11},
		{EventID: "join-10", SourceSession: "agent-1", Text: "JOIN", IssuedAt: loopBase, StreamID: "stream-A", Seq: 10},
	} {
		if err := loop.l.Deliver(context.Background(), m); err != nil {
			t.Fatalf("%s at stream-A %d: %v", m.Text, m.Seq, err)
		}
	}

	rig.noOpenJoin("agent-1")
	if got := rig.laterRound("sess-1", "the bridge holds", "agent-1"); len(got) != 0 {
		t.Errorf("agent-1's newest word is LEAVE 11, and after JOIN 10 came through the loop it got %d pointers, want none:\n%s", len(got), pointersOf(got))
	}
}

// TestAJoinBroughtAgainAfterItsDoneAnswerWasLostChangesNothing fails if a
// message at the stored place applies again. Envoy brings a frame again when
// its done answer was lost, so a JOIN whose join a meeting's end has ended
// since can come again at the place stored with it: applied, it would start
// a join the agent never sent, and the next meeting's pointers would reach it.
func TestAJoinBroughtAgainAfterItsDoneAnswerWasLostChangesNothing(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.joinAt("agent-1", onStreamA(5))
	rig.say("sess-1", "the bridge holds")
	rig.end("sess-1")

	rig.joinAt("agent-1", onStreamA(5))
	rig.noOpenJoin("agent-1")
	rig.clock.Advance(time.Second)
	rig.record("sess-2")
	for _, p := range rig.laterRound("sess-2", "the hinge is cut", "agent-1") {
		if p.field("session") == "sess-2" {
			t.Errorf("agent-1's join ended with sess-1, and after its JOIN came again it got a pointer of sess-2:\n%s", p.text)
		}
	}
}

// TestALeaveWhoseOrderReadFailedHoldsThePointers fails if a round that runs
// between a LEAVE refused at the read of its agent's order and the time Envoy
// brings it again sends the agent a pointer. The LEAVE is newer than the
// agent's JOIN, so the agent has asked to go (R5); the agent beside it still
// gets its pointer.
func TestALeaveWhoseOrderReadFailedHoldsThePointers(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.joinAt("agent-1", onStreamA(1))
	rig.join("agent-2")
	rig.refuse(leaveText, "agent-1", onStreamA(2), "order")

	before := len(rig.envoy.to("agent-2"))
	if got := rig.laterRound("sess-1", "the bridge holds", "agent-1"); len(got) != 0 {
		t.Errorf("agent-1 asked to leave and got %d pointers before its LEAVE, refused at its order read, came again, want none:\n%s", len(got), pointersOf(got))
	}
	if len(rig.envoy.to("agent-2")) == before {
		t.Error("agent-2, which never left, got no pointer: the round stopped every agent, not the one that asked to go")
	}

	rig.leaveAt("agent-1", onStreamA(2))
	rig.noOpenJoin("agent-1")
	if got := rig.laterRound("sess-1", "the hinge is cut", "agent-1"); len(got) != 0 {
		t.Errorf("agent-1 got %d pointers after its LEAVE came again, want none:\n%s", len(got), pointersOf(got))
	}
}

// TestALowerRefusedLeaveAfterAHigherOneKeepsTheHold fails if a refused LEAVE
// that the agent sent before the LEAVE the roster holds moves the hold down
// to it. The agent's newest word is the higher LEAVE, not yet applied, so a
// JOIN sent between the two must not end the hold, and the agent hears
// nothing (R5).
func TestALowerRefusedLeaveAfterAHigherOneKeepsTheHold(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.joinAt("agent-1", onStreamA(1))
	rig.refuse(leaveText, "agent-1", onStreamA(2), "leave")
	rig.refuse(joinText, "agent-1", onStreamA(3), "order")
	rig.refuse(leaveText, "agent-1", onStreamA(4), "leave")
	rig.refuse(leaveText, "agent-1", onStreamA(2), "leave")
	rig.joinAt("agent-1", onStreamA(3))
	if got := rig.laterRound("sess-1", "the bridge holds", "agent-1"); len(got) != 0 {
		t.Errorf("agent-1's newest word is LEAVE 4, not yet applied, and after LEAVE 2 was refused again and JOIN 3 came again it got %d pointers, want none:\n%s", len(got), pointersOf(got))
	}
}
