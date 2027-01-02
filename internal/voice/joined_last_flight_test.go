package voice

import (
	"testing"
)

// TestAResentLastPointerGoesOnceAndThePointerBehindItInTheSameRound fails if
// the flight of a join's own last pointer is named beside that last pointer
// as a second obligation (obligationsOf). The answer to the last pointer's
// send was lost, so the join keeps both its flight and the last pointer it
// is owed, and they are one pointer. Named twice, the resend lands it, the
// second copy then meets a row that owes it no more and stops the pointers
// behind it (owesPointerLocked), and the next meeting's pointer waits for a
// second round with a registry read of its own.
//
// The agent joins the next meeting while its retry waits, and a line of that
// meeting is stored. At the retry one round, with one registry read, sends
// the last pointer again under its own key and then the next meeting's
// pointer. The control: nothing goes before the retry.
func TestAResentLastPointerGoesOnceAndThePointerBehindItInTheSameRound(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("m1")
	rig.join("a1")
	rig.envoy.answers(storedThenLost())
	rig.end("m1")
	rig.envoy.answers(nil)
	first := rig.envoy.attempts("a1")
	if len(first) != 1 || first[0].field("ended") != "true" {
		t.Fatalf("control: the end made %d sends to a1, want its last pointer, whose answer was lost", len(first))
	}
	retry := first[0].at.Add(rig.roster.cfg.Interval)

	rig.record("m2")
	rig.join("a1")
	rig.say("m2", "the next meeting's line")
	rig.stored("m2")
	if n := rig.envoy.tries("a1"); n != 1 {
		t.Fatalf("control: a1 got %d sends before its retry, want the one whose answer was lost: the resend goes before any newer pointer", n)
	}
	reads := rig.envoy.readCount()
	rig.clock.Advance(retry.Sub(rig.clock.Now()))
	rig.settled()

	sent := rig.envoy.attempts("a1")[1:]
	if len(sent) != 2 || sent[0].key != first[0].key || sent[1].field("session") != "m2" || sent[1].number(t, "lines") != 1 {
		t.Fatalf("the retry made %d sends to a1, want the last pointer of m1 again under its own key and then m2's pointer to its line:\n%s", len(sent), pointersOf(sent))
	}
	if got := rig.envoy.readCount() - reads; got != 1 {
		t.Errorf("the retry took %d registry reads of a1, want 1: the last pointer and its flight are one pointer, and the pointer behind it goes in the same round", got)
	}
	if got := rig.envoy.to("a1"); len(got) != 2 {
		t.Errorf("Envoy holds %d pointers for a1, want the last pointer of m1 once and m2's pointer:\n%s", len(got), pointersOf(got))
	}
}
