package voice

import (
	"testing"
	"time"
)

// TestAnEndDuringALiveSendSendsTheLastPointerRightAfterIt fails if a
// meeting's end that comes while a round's live send to the agent is held
// leaves the agent's last pointer for a later round, or sends it twice. The
// end (SessionEnded) starts no second round beside the one that runs; it
// marks the agent to be checked again, and the round, once its live send
// has landed, checks it at once and sends the last pointer, whose range
// begins where the live pointer ended. Nothing waits for an interval: a
// last pointer's first send does not. The control is the end once the round
// is over, whose own event starts the round that sends the last pointer.
func TestAnEndDuringALiveSendSendsTheLastPointerRightAfterIt(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name   string
		onHold bool
	}{
		{"control: the meeting ends once the round is over", false},
		{"the meeting ends while the round's live send is held", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runParallel(t)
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
			end := func() {
				rig.endWrite("m1")
				rig.seal("m1")
				rig.roster.SessionEnded("m1")
			}
			if tc.onHold {
				end()
				close(release)
				<-round
			} else {
				close(release)
				<-round
				if sent := rig.envoy.attempts("a1"); len(sent) != 1 {
					t.Fatalf("control: before the end a1 got %d sends, want its live pointer alone:\n%s", len(sent), pointersOf(sent))
				}
				end()
			}
			rig.settled()
			ended := rig.clock.Now()

			sent := rig.envoy.attempts("a1")
			if len(sent) == 0 || sent[0].field("ended") != "false" || sent[0].number(t, "to_ms") != first {
				t.Fatalf("setup: a1's first send is not the live pointer to %d that was held:\n%s", first, pointersOf(sent))
			}
			if len(sent) != 2 || sent[1].field("ended") != "true" || sent[1].number(t, "since") != first || sent[1].number(t, "to_ms") != tail || sent[1].number(t, "lines") != 1 {
				t.Fatalf("once the live send was let go and the end was handled, a1 got %d sends:\n%s\nwant the live pointer to %d and then the last pointer since %d, to %d, 1 line, with no clock step between",
					len(sent), pointersOf(sent), first, first, tail)
			}
			if !sent[1].at.Equal(ended) {
				t.Errorf("a1's last pointer went at %s, want at once, %s: a last pointer waits for no interval", sent[1].at, ended)
			}
			if join := rig.listed("m1"); len(join) != 1 || join[0].Flight != nil || join[0].Owed != nil {
				t.Fatalf("after the end the join of a1 is %+v; want no flight and nothing owed", join)
			}

			rig.clock.Advance(time.Minute)
			rig.round()
			if again := rig.envoy.attempts("a1")[len(sent):]; len(again) != 0 {
				t.Errorf("the next round sent a1 %d pointers after its last pointer:\n%s\nwant none", len(again), pointersOf(again))
			}
		})
	}
}
