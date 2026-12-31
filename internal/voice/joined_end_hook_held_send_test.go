package voice

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// firstOwedRead is the store with its first read of the joins owed a
// pointer told on read. The end hook makes that read under the roster's
// lock (endMeeting), which a sender's landing write takes too, so once read
// is closed the hook has planned its queue from the row as it stood before
// any landing that comes after.
type firstOwedRead struct {
	JoinedStore
	once sync.Once
	read chan struct{}
}

func (s *firstOwedRead) JoinedAgentsOwedAPointer() ([]storage.JoinedAgent, error) {
	s.once.Do(func() { close(s.read) })
	return s.JoinedStore.JoinedAgentsOwedAPointer()
}

// TestTheEndHookSendsTheLastPointerBehindALiveSendThatLandedMeanwhile fails
// if the end hook, which the manager runs in the background once the sealed
// hook returns, plans its queue while a round's live send to the agent is
// still held, and then holds the last pointer back when that live send lands
// before the hook's sender reaches it. The hook plans the flight on the row
// (the live pointer, as a resend) and then the last pointer; the live
// pointer that landed is owed no more, so it holds nothing behind it, and
// the last pointer goes from the hook itself and once, not a round late.
// The control is the hook run once the live send has landed, which plans
// the last pointer alone.
func TestTheEndHookSendsTheLastPointerBehindALiveSendThatLandedMeanwhile(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name       string
		hookOnHold bool
	}{
		{"control: the end hook runs once the live send landed", false},
		{"the end hook plans while the live send is held", true},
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
			rig.endWrite("m1")
			rig.seal("m1")

			hook := make(chan struct{})
			runHook := func() {
				go func() { defer close(hook); rig.roster.SessionEnded(context.Background(), "m1") }()
			}
			if tc.hookOnHold {
				read := &firstOwedRead{JoinedStore: rig.rounds, read: make(chan struct{})}
				rig.roster.cfg.Store = read
				runHook()
				rig.awaitSend(read.read, "the end hook's read of the joins owed a pointer")
				close(release)
				<-round
			} else {
				close(release)
				<-round
				runHook()
			}
			<-hook
			rig.roster.cfg.Store = rig.rounds

			sent := rig.envoy.attempts("a1")
			if len(sent) == 0 || sent[0].field("ended") != "false" || sent[0].number(t, "to_ms") != first {
				t.Fatalf("setup: a1's first send is not the live pointer to %d that was held:\n%s", first, pointersOf(sent))
			}
			if len(sent) != 2 || sent[1].field("ended") != "true" || sent[1].number(t, "since") != first || sent[1].number(t, "to_ms") != tail || sent[1].number(t, "lines") != 1 {
				t.Fatalf("once the live send was let go and the end hook returned, a1 got %d sends:\n%s\nwant the live pointer to %d and then the last pointer, from the end hook, since %d, to %d, 1 line",
					len(sent), pointersOf(sent), first, first, tail)
			}
			if join := rig.listed("m1"); len(join) != 1 || join[0].Flight != nil || join[0].Owed != nil {
				t.Fatalf("after the end hook the join of a1 is %+v; want no flight and nothing owed", join)
			}

			rig.clock.Advance(time.Minute)
			rig.round()
			if again := rig.envoy.attempts("a1")[len(sent):]; len(again) != 0 {
				t.Errorf("the next round sent a1 %d pointers after the end hook:\n%s\nwant none", len(again), pointersOf(again))
			}
		})
	}
}
