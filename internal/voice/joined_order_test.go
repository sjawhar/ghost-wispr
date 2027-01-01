package voice

import (
	"context"
	"sync/atomic"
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
// the message, so that Envoy would bring it again. It then waits for each
// round the message started: a JOIN that applies a held LEAVE first ends
// that hold, which checks the agent, before its own write fails.
func (r *joinRig) refuse(command, agent string, order storage.MessageOrder, call string) {
	r.t.Helper()
	r.envoy.lives(agent, "agent "+agent)
	step := &failingStep{JoinedStore: r.rounds, call: call}
	r.useStore(step)
	err := r.roster.deliver(context.Background(), command, agent, order)
	r.useStore(r.rounds)
	r.settled()
	if !step.spent() {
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
	rig.settled()

	rig.noOpenJoin("agent-1")
	if got := rig.laterRound("sess-1", "the bridge holds", "agent-1"); len(got) != 0 {
		t.Errorf("agent-1's newest word is LEAVE 11, and after JOIN 10 came through the loop it got %d pointers, want none:\n%s", len(got), pointersOf(got))
	}
}

// TestALoopDeliveryOfNewerMessagesApplies fails if the loop hands the roster
// a place without its sequence (held.go): every message after an agent's
// first on a stream would then stand at the stored place, so its LEAVE would
// change nothing (R5), and nor would its JOIN after that (R1). A JOIN is an
// event that checks its agent (spec, "The pointer"), and the first pointer
// of a join begins at 0, so JOIN 12's own round names the line stored while
// agent-1 was away; the test waits for each delivery's round, as the rig's
// join does, before it counts.
func TestALoopDeliveryOfNewerMessagesApplies(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.envoy.lives("agent-1", "the bridge agent")
	loop, _, _ := joinLoop(t, rig)
	loop.startSession("sess-1")
	deliver := func(m *envoy.Message) {
		t.Helper()
		if err := loop.l.Deliver(context.Background(), m); err != nil {
			t.Fatalf("%s at stream-A %d: %v", m.Text, m.Seq, err)
		}
		rig.settled()
	}
	deliver(&envoy.Message{EventID: "join-10", SourceSession: "agent-1", Text: "JOIN", IssuedAt: loopBase, StreamID: "stream-A", Seq: 10})
	deliver(&envoy.Message{EventID: "leave-11", SourceSession: "agent-1", Text: "LEAVE", IssuedAt: loopBase, StreamID: "stream-A", Seq: 11})
	rig.noOpenJoin("agent-1")
	if got := rig.laterRound("sess-1", "the bridge holds", "agent-1"); len(got) != 0 {
		t.Errorf("agent-1 sent LEAVE 11 after JOIN 10 through the loop, and it got %d pointers, want none:\n%s", len(got), pointersOf(got))
	}

	deliver(&envoy.Message{EventID: "join-12", SourceSession: "agent-1", Text: "JOIN", IssuedAt: loopBase, StreamID: "stream-A", Seq: 12})
	rig.openJoin("agent-1")
	first := rig.onePointer("agent-1")
	if first.number(t, "since") != 0 || first.number(t, "lines") != 1 {
		t.Errorf("JOIN 12's own round sent agent-1:\n%s\nwant the new join's first pointer, since 0, with the 1 line stored while agent-1 was away", first.text)
	}
	got := rig.laterRound("sess-1", "the hinge is cut", "agent-1")
	if len(got) != 1 || got[0].number(t, "since") != first.number(t, "to_ms") || got[0].number(t, "lines") != 1 {
		t.Errorf("agent-1 sent JOIN 12 after LEAVE 11 through the loop, and the round after its first pointer sent it:\n%s\nwant one pointer, since %d, with the 1 new line", pointersOf(got), first.number(t, "to_ms"))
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

// onStreamB is seq's place on the stream Envoy takes up after stream-A, as a
// session does after its old stream is gone (internal/envoy/session.go).
func onStreamB(seq uint64) storage.MessageOrder {
	return storage.MessageOrder{StreamID: "stream-B", Seq: seq}
}

// TestEachAgentsOrderIsItsOwn fails if the place a message is checked against
// is another agent's. Every agent's frames come on the voice's one stream, so
// another agent's later message stands above this agent's message that Envoy
// brings again after a refusal; read as this agent's, it would make that
// message stale. (RosterTester2's probe, 3242e396.)
func TestEachAgentsOrderIsItsOwn(t *testing.T) {
	runParallel(t)
	t.Run("a JOIN brought again after another agent's later JOIN", func(t *testing.T) {
		rig := newJoinRig(t, "")
		rig.record("sess-1")
		rig.refuse(joinText, "agent-1", onStreamA(1), "join")
		rig.joinAt("agent-2", onStreamA(2))
		rig.joinAt("agent-1", onStreamA(1))
		if got := rig.laterRound("sess-1", "the bridge holds", "agent-1"); len(got) != 1 {
			t.Errorf("agent-1's JOIN 1 came again after agent-2's JOIN 2, and agent-1 got %d pointers, want 1:\n%s", len(got), pointersOf(got))
		}
	})
	t.Run("a LEAVE brought again after another agent's later JOIN", func(t *testing.T) {
		rig := newJoinRig(t, "")
		rig.record("sess-1")
		rig.joinAt("agent-1", onStreamA(1))
		rig.refuse(leaveText, "agent-1", onStreamA(2), "leave")
		rig.joinAt("agent-2", onStreamA(3))
		rig.leaveAt("agent-1", onStreamA(2))
		rig.noOpenJoin("agent-1")
		if got := rig.laterRound("sess-1", "the bridge holds", "agent-1"); len(got) != 0 {
			t.Errorf("agent-1's LEAVE 2 came again after agent-2's JOIN 3, and agent-1 got %d pointers, want none:\n%s", len(got), pointersOf(got))
		}
	})
}

// owedLastPointerAndRefusedLeave leaves agent-1 owed sess-1's last pointer,
// with its LEAVE 2 refused at the drop of that pointer, and sess-2 recording.
func (r *joinRig) owedLastPointerAndRefusedLeave() {
	r.t.Helper()
	r.record("sess-1")
	r.joinAt("agent-1", onStreamA(1))
	r.say("sess-1", "the bridge holds")
	r.envoy.fails(errEnvoyDown)
	r.end("sess-1")
	r.envoy.fails(nil)
	r.refuse(leaveText, "agent-1", onStreamA(2), "forget")
	r.clock.Advance(time.Second)
	r.record("sess-2")
}

// noPointerOfSess1 fails the test if agent-1, which sent LEAVE 2 for sess-1,
// gets a pointer of sess-1 in the next round.
func (r *joinRig) noPointerOfSess1(what string) {
	r.t.Helper()
	for _, p := range r.laterRound("sess-2", "the hinge is cut", "agent-1") {
		if p.field("session") == "sess-1" {
			r.t.Errorf("agent-1 sent LEAVE 2 for sess-1 and, after %s, got its last pointer:\n%s", what, p.text)
		}
	}
}

// TestAJoinWhoseHeldLeaveFailsIsRefused fails if a JOIN goes on when the held
// LEAVE it applies first cannot be applied: the JOIN would end the hold, and
// the agent would get the last pointer of the meeting it left (R5).
// (RosterTester2's probe, 3242e396.)
func TestAJoinWhoseHeldLeaveFailsIsRefused(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.owedLastPointerAndRefusedLeave()
	rig.refuse(joinText, "agent-1", onStreamA(3), "forget")
	rig.noPointerOfSess1("JOIN 3, whose held LEAVE 2 failed at its drop again, was refused")
}

// orderReads is the store counting the reads of an agent's order, with the
// read numbered fail (from 1) failing; fail 0 fails none.
type orderReads struct {
	JoinedStore
	fail, reads int
}

func (s *orderReads) JoinOrderOf(agent string) (storage.MessageOrder, error) {
	s.reads++
	if s.reads == s.fail {
		return storage.MessageOrder{}, errEnvoyDown
	}
	return s.JoinedStore.JoinOrderOf(agent)
}

// TestAJoinWhoseHeldLeavesOrderReadFailsIsRefused fails if a JOIN goes on
// when one of its reads of the agent's order fails: the JOIN would be taken
// as delivered and add no join, Envoy would not bring it again, and the
// agent would hear no meeting; or it would end the hold of the LEAVE it
// applies first, and the agent would get the last pointer of the meeting it
// left. A JOIN reads the order before it asks the registry for the title
// (joinApplies), again under the roster's lock (appliesLocked), and then for
// the held LEAVE. The reads are counted first with every read answered, so a
// JOIN that makes another read fails that control, and each case fails the
// read it names.
// (RosterTester2's probe, 3242e396; RosterReviewer3, round 13.)
func TestAJoinWhoseHeldLeavesOrderReadFailsIsRefused(t *testing.T) {
	runParallel(t)
	clean := newJoinRig(t, "")
	clean.owedLastPointerAndRefusedLeave()
	count := &orderReads{JoinedStore: clean.rounds}
	clean.useStore(count)
	err := clean.roster.deliver(context.Background(), joinText, "agent-1", onStreamA(3))
	clean.useStore(clean.rounds)
	if err != nil {
		t.Fatalf("control: JOIN 3 with every order read answered: %v", err)
	}
	if count.reads != 3 {
		t.Fatalf("control: JOIN 3 made %d order reads, want 3: its own two, then its held LEAVE's", count.reads)
	}

	for _, tc := range []struct {
		fail int
		read string
	}{
		{1, "first read, before the registry"},
		{2, "read under the lock"},
		{3, "held LEAVE 2's read"},
	} {
		fail, read := tc.fail, tc.read
		t.Run(read, func(t *testing.T) {
			rig := newJoinRig(t, "")
			rig.owedLastPointerAndRefusedLeave()
			step := &orderReads{JoinedStore: rig.rounds, fail: fail}
			rig.useStore(step)
			err := rig.roster.deliver(context.Background(), joinText, "agent-1", onStreamA(3))
			rig.useStore(rig.rounds)
			if step.reads != fail {
				t.Fatalf("JOIN 3 made %d order reads, want %d, the last, its %s, failing", step.reads, fail, read)
			}
			if err == nil {
				t.Errorf("JOIN 3, whose %s of the order failed, was taken as delivered", read)
			}
			rig.noOpenJoin("agent-1")
			rig.noPointerOfSess1("JOIN 3's " + read + " of the order failed")
		})
	}
}

// TestAJoinOnANewStreamAppliesTheLeaveRefusedOnTheOld fails if a JOIN on a
// new stream is taken for one sent before a LEAVE refused on the old stream.
// Places on two streams cannot be compared, so the JOIN is the agent's newer
// word: it applies the held LEAVE first and starts a new join.
// (RosterTester2's probe, 3242e396.)
func TestAJoinOnANewStreamAppliesTheLeaveRefusedOnTheOld(t *testing.T) {
	runParallel(t)
	t.Run("while the meeting records", func(t *testing.T) {
		rig := newJoinRig(t, "")
		rig.record("sess-1")
		rig.joinAt("agent-1", onStreamA(1))
		first := rig.openJoin("agent-1")
		rig.refuse(leaveText, "agent-1", onStreamA(40), "leave")
		rig.joinAt("agent-1", onStreamB(3))
		if open := rig.openJoin("agent-1"); open.ID == first.ID {
			t.Errorf("agent-1 left (LEAVE A 40) and joined (JOIN B 3), and its open join is still the first one, %d", first.ID)
		}
		if got := rig.laterRound("sess-1", "the bridge holds", "agent-1"); len(got) != 1 {
			t.Errorf("agent-1's newest word is JOIN B 3, and it got %d pointers, want 1:\n%s", len(got), pointersOf(got))
		}
	})
	t.Run("after the meeting it left ended", func(t *testing.T) {
		rig := newJoinRig(t, "")
		rig.record("sess-1")
		rig.joinAt("agent-1", onStreamA(1))
		rig.say("sess-1", "the bridge holds")
		rig.envoy.fails(errEnvoyDown)
		rig.end("sess-1")
		rig.envoy.fails(nil)
		rig.refuse(leaveText, "agent-1", onStreamA(40), "forget")
		rig.clock.Advance(time.Second)
		rig.record("sess-2")
		rig.joinAt("agent-1", onStreamB(3))
		got := rig.laterRound("sess-2", "the hinge is cut", "agent-1")
		if len(got) != 1 || got[0].field("session") != "sess-2" || got[0].field("ended") != "false" {
			t.Errorf("agent-1 left sess-1 (LEAVE A 40) and joined sess-2 (JOIN B 3), and got %d pointers, want one live pointer of sess-2:\n%s", len(got), pointersOf(got))
		}
	})
}

// TestALeaveRefusedOnANewStreamReplacesTheHold fails if a hold kept from the
// old stream stays when a LEAVE refused on the new stream comes: appliesLocked
// takes that LEAVE for the newer word, so the hold must be its.
// (RosterTester2's probe, 3242e396.)
func TestALeaveRefusedOnANewStreamReplacesTheHold(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.joinAt("agent-1", onStreamA(1))
	rig.refuse(leaveText, "agent-1", onStreamA(40), "leave")
	rig.refuse(leaveText, "agent-1", onStreamB(5), "leave")
	rig.joinAt("agent-1", onStreamB(3))
	if got := rig.laterRound("sess-1", "the bridge holds", "agent-1"); len(got) != 0 {
		t.Errorf("agent-1's newest word is LEAVE B 5, not yet applied, and after JOIN B 3 it got %d pointers, want none:\n%s", len(got), pointersOf(got))
	}
}

// TestAJoinBroughtAgainEndsAStaleHold fails if a JOIN that Envoy brings
// again (its done answer lost) leaves a hold below it in place. The LEAVE
// held was stale when it was refused, and the agent's newest word is the
// JOIN, so the JOIN changes nothing and ends the hold, though its place is
// not the held one. (RosterTester2's probe, 3242e396.)
func TestAJoinBroughtAgainEndsAStaleHold(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.joinAt("agent-1", onStreamA(1))
	rig.leaveAt("agent-1", onStreamA(2))
	rig.joinAt("agent-1", onStreamA(3))
	rig.refuse(leaveText, "agent-1", onStreamA(2), "order")
	rig.joinAt("agent-1", onStreamA(3))
	if got := rig.laterRound("sess-1", "the bridge holds", "agent-1"); len(got) != 1 {
		t.Errorf("agent-1's newest word is JOIN 3, which came again after the stale LEAVE 2 was refused at its order read, and it got %d pointers, want 1:\n%s", len(got), pointersOf(got))
	}
}

// TestAPlaceOnANewStreamIsStoredWithItsStream fails if a place that replaces
// one stored from another stream keeps the old stream. A LEAVE Envoy brings
// again on the new stream would then be compared with nothing, apply, and end
// the later JOIN the agent sent on that stream (R1, R5). (The reviewer's B21,
// 3242e396.)
func TestAPlaceOnANewStreamIsStoredWithItsStream(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.joinAt("agent-1", onStreamA(5))
	rig.leaveAt("agent-1", onStreamB(2))
	rig.joinAt("agent-1", onStreamB(3))
	rig.leaveAt("agent-1", onStreamB(2))
	rig.openJoin("agent-1")
	if got := rig.laterRound("sess-1", "the bridge holds", "agent-1"); len(got) != 1 {
		t.Errorf("agent-1's newest word is JOIN B 3, and after LEAVE B 2 came again it got %d pointers, want 1:\n%s", len(got), pointersOf(got))
	}
}

// countingRegistry is Envoy counting the registry reads made of it.
type countingRegistry struct {
	*joinEnvoy
	reads atomic.Int64
}

func (e *countingRegistry) Lookup(ctx context.Context, id string) (envoy.SessionInfo, error) {
	e.reads.Add(1)
	return e.joinEnvoy.Lookup(ctx, id)
}

// TestAJoinThatChangesNothingMakesNoRegistryRead fails if a JOIN that does
// not apply reads the registry for the agent's title. Envoy hands the unit
// one frame at a time, and the read waits up to five seconds in front of
// every frame behind it, for an answer the JOIN would not use: a copy whose
// done answer was lost, and one older than the agent's newest word, change
// nothing. The JOIN after a LEAVE is the control: it applies, and reads. It
// breaks if Join asks the registry before it reads the order.
func TestAJoinThatChangesNothingMakesNoRegistryRead(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	registry := &countingRegistry{joinEnvoy: rig.envoy}
	rig.useEnvoy(registry)
	rig.record("sess-1")
	rig.joinAt("agent-1", onStreamA(2))
	if reads := registry.reads.Load(); reads != 1 {
		t.Fatalf("control: the first JOIN made %d registry reads, want 1 for its title", reads)
	}

	rig.joinAt("agent-1", onStreamA(2))
	rig.joinAt("agent-1", onStreamA(1))
	if reads := registry.reads.Load(); reads != 1 {
		t.Errorf("a copy of the JOIN and an older JOIN made %d registry reads in all, want none beyond the first JOIN's", reads-1)
	}

	rig.leaveAt("agent-1", onStreamA(3))
	rig.joinAt("agent-1", onStreamA(4))
	if reads := registry.reads.Load(); reads != 2 {
		t.Errorf("control: the JOIN after the LEAVE made %d registry reads, want 1", reads-1)
	}
}
