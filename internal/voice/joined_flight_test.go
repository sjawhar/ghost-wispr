package voice

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// errRefused is a refusal: the hub stored nothing.
var errRefused = errors.New("the listener refused the send")

// errUnreadable is a 200 the unit's own client could not read
// (internal/envoy/session.go:228-230, 954-955): the hub may hold the message
// and the unit cannot tell.
var errUnreadable = errors.New("read the listener's answer")

// storedThenLost is the hub holding the message under its key and the unit
// getting no usable answer for it: a 503 after the store.
func storedThenLost() *hubAnswer {
	return &hubAnswer{stores: true, err: errEnvoyDown}
}

// noFlightStore is the store with the write of the flight dropped: it reports
// the row still listening and writes nothing. It is the named control of
// every test here that rests on the row holding the pointer whose send is
// out, and each of those tests goes red under it (B3's first control, run
// and recorded in r14-r3voice-state.md).
//
// A control is run by hand: the run that proves the tests live sets this as
// the store of the rig, or of the test's own store where the test sets one,
// and the run is then reverted. It is kept here, rather than written out
// each time, so the control that is run is the control that is read. The
// line below says so to the compiler: the control must go on satisfying the
// store the roster takes, or the next session's control will not build.
type noFlightStore struct {
	JoinedStore
}

var _ JoinedStore = (*noFlightStore)(nil)

func (s *noFlightStore) StoreJoinedAgentFlight(int64, string, storage.PointerFlight) (bool, error) {
	return true, nil
}

// TestARestartResendsThePointerEnvoyStoredBeforeTheLandingWrite is B3's
// restart: the unit stops between the send Envoy stored and the write that
// lands it, and the unit that comes up sends that pointer again, under its
// own key, before anything newer. Envoy holds one copy, so the agent is told
// of the line once, and the join's cursor ends past it. Every landing write
// of the first unit fails, so the row holds the flight as such a stop leaves
// it: a landing write that failed once would be made good by the agent's
// check at once after its round, which sends the flight again under its key.
func TestARestartResendsThePointerEnvoyStoredBeforeTheLandingWrite(t *testing.T) {
	t.Parallel()
	rig := newJoinRig(t, "")
	rig.record("m1")
	rig.join("a1")
	first := rig.say("m1", "one")
	rig.roster.cfg.Store = &failingStep{JoinedStore: rig.rounds, call: "cursor", times: 1 << 20}
	rig.round()
	rig.roster.cfg.Store = rig.rounds
	stored := rig.envoy.to("a1")
	if len(stored) != 1 {
		t.Fatalf("the hub holds %d pointers for a1, want the one the unit could not record:\n%s", len(stored), pointersOf(stored))
	}
	if open := rig.openJoin("a1"); open.Flight == nil {
		t.Fatalf("control: before the restart a1's join is %+v; want it to hold the flight no landing write recorded", open)
	}

	after := rig.restart()
	after.envoy.lives("a1", "agent a1")
	after.round()
	sent := after.envoy.attempts("a1")
	if len(sent) == 0 {
		t.Fatal("the unit that came up sent a1 nothing, so the pointer Envoy holds is named by no cursor and its line can be named again")
	}
	if sent[0].key != stored[0].key {
		t.Fatalf("the unit that came up sent key %s first, want the pointer's own key %s:\n%s", sent[0].key, stored[0].key, sent[0].text)
	}
	if open := after.openJoin("a1"); open.SinceMs != first {
		t.Fatalf("a1's cursor is %d after the resend landed, want the line it named at %d", open.SinceMs, first)
	}
}

// TestALostAnswerResendsThePointerUnderItsOwnKey is B3's lost answer with no
// restart: the hub holds the pointer, the unit cannot tell, and the agent's
// next sender sends that pointer again under its own key before anything
// newer. No line is named twice and none is skipped.
func TestALostAnswerResendsThePointerUnderItsOwnKey(t *testing.T) {
	t.Parallel()
	rig := newJoinRig(t, "")
	rig.record("m1")
	rig.join("a1")
	first := rig.say("m1", "one")
	rig.envoy.answers(storedThenLost())
	rig.round()
	stored := rig.envoy.to("a1")
	if len(stored) != 1 {
		t.Fatalf("the hub holds %d pointers for a1, want the one whose answer was lost:\n%s", len(stored), pointersOf(stored))
	}
	lost := stored[0]
	if to := lost.number(t, "to_ms"); to != first {
		t.Fatalf("the lost pointer ends at %d, want the first line at %d", to, first)
	}
	rig.envoy.answers(nil)
	second := rig.say("m1", "two")
	rig.round()
	sends := rig.envoy.attempts("a1")
	if len(sends) < 2 {
		t.Fatalf("a1 got %d sends, want the lost pointer and its resend", len(sends))
	}
	if sends[1].key != lost.key {
		t.Fatalf("the next sender sent key %s first, want the lost pointer's own key %s:\n%s", sends[1].key, lost.key, sends[1].text)
	}
	live := rig.envoy.to("a1")
	if len(live) != 2 {
		t.Fatalf("the hub holds %d pointers for a1, want the lost one and the next:\n%s", len(live), pointersOf(live))
	}
	if since := live[1].number(t, "since"); since != first {
		t.Fatalf("the next pointer starts at %d, want the lost pointer's end %d, so no line is named twice", since, first)
	}
	if to := live[1].number(t, "to_ms"); to != second {
		t.Fatalf("the next pointer ends at %d, want the second line at %d", to, second)
	}
}

// TestTheHubsAnswerDecidesWhetherTheFlightLands walks the answer map, which
// the doc of JoinedAgents.send states:
// every answer that proves the hub holds the message under its key lands the
// flight, and no other does. A row mapped the other way fails this test: a
// row that proves the store would then be resent, and one that does not
// would be dropped and its lines named by nobody.
func TestTheHubsAnswerDecidesWhetherTheFlightLands(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name   string
		answer *hubAnswer
		proves bool
	}{
		{"200, fresh, connected", &hubAnswer{stores: true, result: envoy.SendResult{RecipientState: envoy.StateLive, State: "connected"}}, true},
		{"200, fresh, stopped", &hubAnswer{stores: true, result: envoy.SendResult{RecipientState: envoy.StateLive, State: "stopped"}}, true},
		{"200, fresh, no_receiver", &hubAnswer{stores: true, result: envoy.SendResult{RecipientState: envoy.StateLive, State: "no_receiver"}}, true},
		{"200, duplicate, any state", &hubAnswer{stores: true, result: envoy.SendResult{RecipientState: envoy.StateLive, State: "stopped", Duplicate: true}}, true},
		{"200, the Legion hand-off", &hubAnswer{stores: true, result: envoy.SendResult{RecipientState: envoy.StateGone}}, true},
		{"4xx, nothing stored", &hubAnswer{err: errRefused}, false},
		{"503 after the store", storedThenLost(), false},
		{"no answer at all", &hubAnswer{err: context.DeadlineExceeded}, false},
		{"a 200 the unit cannot read", &hubAnswer{stores: true, err: errUnreadable}, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			rig := newJoinRig(t, "")
			rig.record("m1")
			rig.join("a1")
			first := rig.say("m1", "one")
			rig.envoy.answers(row.answer)
			rig.round()
			sent := rig.envoy.attempts("a1")
			if len(sent) != 1 {
				t.Fatalf("a1 got %d sends in the first round, want one", len(sent))
			}
			rig.envoy.answers(nil)
			rig.say("m1", "two")
			rig.round()
			next := rig.envoy.attempts("a1")
			if len(next) < 2 {
				t.Fatalf("a1 got %d sends over two rounds, want a second", len(next))
			}
			resent := next[1].key == sent[0].key
			if row.proves && resent {
				t.Fatalf("the answer %q proves the hub holds the pointer, and the unit sent it again under %s", row.name, sent[0].key)
			}
			if !row.proves && !resent {
				t.Fatalf("the answer %q proves nothing, and the unit did not send the pointer again: it sent %s, the first was %s:\n%s", row.name, next[1].key, sent[0].key, next[1].text)
			}
			if row.proves {
				if since := next[1].number(t, "since"); since != first {
					t.Fatalf("the next pointer starts at %d, want the landed pointer's end %d", since, first)
				}
			}
		})
	}
}

// TestAStoredPointerWhoseRecipientIsGoneEndsNoJoin holds the one reading of
// a send's answer the roster must not make: a 200 whose recipient_state is
// "gone" is a store, so the flight lands, and it says nothing about whether
// the agent is there. The registry read is the only gone check.
func TestAStoredPointerWhoseRecipientIsGoneEndsNoJoin(t *testing.T) {
	t.Parallel()
	rig := newJoinRig(t, "")
	rig.record("m1")
	rig.join("a1")
	first := rig.say("m1", "one")
	rig.envoy.answers(&hubAnswer{stores: true, result: envoy.SendResult{RecipientState: envoy.StateGone}})
	rig.round()
	join := rig.openJoin("a1")
	if join.SinceMs != first {
		t.Fatalf("a1's cursor is %d, want the stored pointer's end %d: the hand-off answer is a store", join.SinceMs, first)
	}
	if join.Flight != nil {
		t.Fatalf("a1's join still holds a flight %+v, want none: the pointer landed", join.Flight)
	}
	if !join.LeftAt.IsZero() {
		t.Fatalf("a1's join ended at %s, want it open: the send's answer is no gone check", join.LeftAt)
	}
}

// TestAnEndedJoinWithAKeptFlightGetsTheResendThenTheLastPointer is the kept
// flight at a meeting's end: the end keeps the flight and fixes the last
// range from its to_ms, and the agent's next round resends the flight first
// and then the last pointer. That round is the lost send's retry, which the
// end's own check of the agent waits for
// (TestALastPointerBehindARetryGoesInThatRetrysRound); here the test ends
// the wait.
func TestAnEndedJoinWithAKeptFlightGetsTheResendThenTheLastPointer(t *testing.T) {
	t.Parallel()
	rig := newJoinRig(t, "")
	rig.record("m1")
	rig.join("a1")
	first := rig.say("m1", "one")
	rig.envoy.answers(storedThenLost())
	rig.round()
	kept := rig.envoy.attempts("a1")
	if len(kept) != 1 {
		t.Fatalf("a1 got %d sends in the round, want the one whose answer was lost", len(kept))
	}
	rig.envoy.answers(nil)
	second := rig.say("m1", "two")
	rig.end("m1")
	rig.round()
	sends := rig.envoy.attempts("a1")
	if len(sends) != 3 {
		t.Fatalf("a1 got %d sends, want the lost one, its resend and the last pointer:\n%s", len(sends), pointersOf(sends))
	}
	if sends[1].key != kept[0].key {
		t.Fatalf("the round after the end sent %s first, want the kept flight's own key %s", sends[1].key, kept[0].key)
	}
	last := sends[2]
	if last.field("ended") != "true" {
		t.Fatalf("the third send is no last pointer:\n%s", last.text)
	}
	if since := last.number(t, "since"); since != first {
		t.Fatalf("the last pointer starts at %d, want the kept flight's end %d", since, first)
	}
	if to := last.number(t, "to_ms"); to != second {
		t.Fatalf("the last pointer ends at %d, want the meeting's last line %d", to, second)
	}
	if lines := last.number(t, "lines"); lines != 1 {
		t.Fatalf("the last pointer names %d lines, want the one line after the kept flight", lines)
	}
}

// TestALiveSendHeldAcrossTheEndAndTheSealLandsAndTheLastPointerGoesOnce is
// note 9's order (V1): a live pointer's send is out while the meeting's end
// is written, the sealed hook fixes its last range and the end's event
// (SessionEnded) checks the agent, and Envoy stores the pointer once it is
// let go. The landing write matches the flight and not an open join, so the
// pointer lands on the join the seal ended; the agent's round, which the end
// found running, checks it again at once and sends the last pointer from the
// live pointer's to_ms once, and the next round sends nothing. A landing
// that needs the join open (`left_at IS NULL`) leaves the flight on the row,
// and every round after it sends again what Envoy already holds.
func TestALiveSendHeldAcrossTheEndAndTheSealLandsAndTheLastPointerGoesOnce(t *testing.T) {
	t.Parallel()
	rig := newJoinRig(t, "")
	rig.record("m1")
	rig.join("a1")
	first := rig.say("m1", "one")
	started, release := rig.envoy.holdNextSendTo("a1")
	round := make(chan struct{})
	go func() { defer close(round); rig.round() }()
	rig.awaitSend(started, "a1's live pointer")
	rig.clock.Advance(time.Second)
	tail := rig.say("m1", "two")
	rig.endWrite("m1")
	rig.seal("m1")
	if owed, err := rig.store.JoinedAgentsOwedAPointer(); err != nil || len(owed) != 1 || owed[0].Flight == nil || owed[0].Owed == nil {
		t.Fatalf("control: after the seal the joins owed a pointer are %+v (%v), want a1's ended join with its flight and its last range", owed, err)
	}
	rig.roster.SessionEnded("m1")

	close(release)
	<-round
	rig.settled()

	sent := rig.envoy.attempts("a1")
	if len(sent) == 0 || sent[0].field("ended") != "false" || sent[0].number(t, "to_ms") != first {
		t.Fatalf("control: a1's first send is not the live pointer to %d that was held:\n%s", first, pointersOf(sent))
	}
	if len(sent) != 2 || sent[1].field("ended") != "true" || sent[1].number(t, "since") != first || sent[1].number(t, "to_ms") != tail || sent[1].number(t, "lines") != 1 {
		t.Fatalf("once the live send was let go, a1 got %d sends:\n%s\nwant the live pointer to %d and then the last pointer once, since %d, to %d, 1 line",
			len(sent), pointersOf(sent), first, first, tail)
	}
	if join := rig.listed("m1"); len(join) != 1 || join[0].Flight != nil || join[0].Owed != nil {
		t.Fatalf("after the last pointer the join of a1 is %+v, want no flight and nothing owed", join)
	}

	rig.clock.Advance(time.Minute)
	rig.round()
	if again := rig.envoy.attempts("a1")[len(sent):]; len(again) != 0 {
		t.Errorf("the next round sent a1 %d pointers after its last pointer went:\n%s\nwant none: Envoy holds both, and a pointer sent again spends a turn of the agent's", len(again), pointersOf(again))
	}
}

// TestAPointerWhoseFlightWriteFailedIsNotSent is B3's write before the
// send: a pointer whose flight could not be written on the join's row is not
// sent, since the unit could then tell neither that it went nor that it did
// not. Envoy is sent nothing in that round, and the next round sends the
// pointer, from where the join's cursor stands, so its line is named once.
// It breaks if beginFlight sends on a failed write.
func TestAPointerWhoseFlightWriteFailedIsNotSent(t *testing.T) {
	t.Parallel()
	rig := newJoinRig(t, "")
	rig.record("m1")
	rig.join("a1")
	line := rig.say("m1", "one")
	step := &failingStep{JoinedStore: rig.rounds, call: "flight"}
	rig.roster.cfg.Store = step

	rig.round()

	rig.roster.cfg.Store = rig.rounds
	if !step.spent() {
		t.Fatal("control: the write of a1's flight never failed, so the round never met the case")
	}
	if sent := rig.envoy.attempts("a1"); len(sent) != 0 {
		t.Fatalf("a1 got %d sends in the round whose flight write failed; want none: the row holds no record of that send, so a lost answer to it would name its lines again:\n%s", len(sent), pointersOf(sent))
	}
	if open := rig.openJoin("a1"); open.Flight != nil || open.SinceMs != 0 {
		t.Fatalf("control: after the failed write the join of a1 is %+v, want no flight and its cursor at 0", open)
	}

	rig.clock.Advance(time.Minute)
	rig.round()

	stored := rig.envoy.to("a1")
	if len(stored) != 1 || stored[0].number(t, "since") != 0 || stored[0].number(t, "to_ms") != line || stored[0].number(t, "lines") != 1 {
		t.Fatalf("after the round whose flight write failed, Envoy stored for a1:\n%s\nwant one pointer from 0 to the line at %d, sent by the next round", pointersOf(stored), line)
	}
	if open := rig.openJoin("a1"); open.Flight != nil || open.SinceMs != line {
		t.Errorf("after the next round's pointer landed the join of a1 is %+v, want no flight and its cursor at %d", open, line)
	}
}

// TestASlowRegistryReadOfOneAgentHoldsNoOther is B2: each agent runs its own
// read, bind and sends on its own deadline, so an agent whose registry read
// hangs costs another agent's pointer nothing in that round.
func TestASlowRegistryReadOfOneAgentHoldsNoOther(t *testing.T) {
	t.Parallel()
	rig := newJoinRig(t, "")
	rig.record("m1")
	rig.join("a1")
	rig.join("a2")
	rig.say("m1", "one")
	started, release := rig.envoy.holdNextLookupOf("a1")
	done := make(chan struct{})
	go func() { defer close(done); rig.round() }()
	rig.awaitSend(started, "the registry read of a1")
	deadline := time.After(5 * time.Second)
	for len(rig.envoy.to("a2")) == 0 {
		select {
		case <-deadline:
			close(release)
			<-done
			t.Fatal("a2 got no pointer while the registry read of a1 was out: the round waits for another agent's read")
		case <-time.After(time.Millisecond):
		}
	}
	close(release)
	<-done
	if got := len(rig.envoy.to("a1")); got != 1 {
		t.Fatalf("a1 got %d pointers once its read answered, want one in the same round", got)
	}
}

// TestALeaveDuringAFlightNamesItsLinesToNobody is B3's third red test: an
// agent that leaves while a send is out gets that pointer from nobody. The
// leave clears the flight in its own write, so no later round finds it and
// resends it, and the row keeps none (R5: an agent that left gets no
// pointer, live or last).
func TestALeaveDuringAFlightNamesItsLinesToNobody(t *testing.T) {
	t.Parallel()
	rig := newJoinRig(t, "")
	rig.record("m1")
	rig.join("a1")
	rig.say("m1", "one")
	rig.envoy.answers(storedThenLost())
	rig.round()
	rig.envoy.answers(nil)
	if sent := rig.envoy.attempts("a1"); len(sent) != 1 {
		t.Fatalf("a1 got %d sends in the round, want the one whose answer was lost", len(sent))
	}

	rig.leave("a1")
	rig.say("m1", "two")
	rig.round()

	if sent := rig.envoy.attempts("a1"); len(sent) != 1 {
		t.Fatalf("a1 got %d sends once it left, want no pointer after the one whose answer was lost:\n%s", len(sent), pointersOf(sent))
	}
	for _, row := range rig.listed("m1") {
		if row.Agent == "a1" && row.Flight != nil {
			t.Fatalf("the join of a1 keeps the flight %+v after its LEAVE, so a later round names its lines to an agent that left", row.Flight)
		}
	}
}

// TestASealWithEnvoyDownDoesNotHoldTheRefinement is B3's fourth red test: the
// sealed hook fixes the last ranges and reports them fixed while a send is
// out and Envoy answers nothing, so the manager starts the meeting's batch
// refinement. The seal takes no send lock and waits for no Envoy: the last
// range is fixed from the flight's to_ms (B3, V1).
func TestASealWithEnvoyDownDoesNotHoldTheRefinement(t *testing.T) {
	t.Parallel()
	rig := newJoinRig(t, "")
	rig.record("m1")
	rig.join("a1")
	line := rig.say("m1", "one")
	rig.envoy.answers(storedThenLost())
	rig.round()
	if open := rig.openJoin("a1"); open.Flight == nil {
		t.Fatal("control: the round left no flight on a1's join, so this seal has no send out to wait for")
	}

	rig.envoy.fails(errEnvoyDown)
	rig.endWrite("m1")
	if err := rig.roster.SessionSealed("m1"); err != nil {
		t.Fatalf("the sealed hook held the refinement of m1 while a send was out and Envoy was down: %v", err)
	}
	owed, err := rig.store.JoinedAgentsOwedAPointer()
	if err != nil {
		t.Fatal(err)
	}
	if len(owed) != 1 || owed[0].Owed == nil || owed[0].Owed.SinceMs != line {
		t.Fatalf("the seal fixed %+v, want one last range beginning at the flight's end %d", owed, line)
	}
}
