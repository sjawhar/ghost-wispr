package voice

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// TestASendLockStaysWhileAnotherSenderHoldsIt fails if an agent's send lock
// is dropped while a second sender of that agent still holds it or waits for
// it, or if two senders of one agent get two locks. A lock dropped too soon
// lets a third sender make a lock of its own and send beside the second, and
// two senders of one agent write one flight over the other (sendAgent). The
// control is the same lock dropped once the last of its senders is done.
func TestASendLockStaysWhileAnotherSenderHoldsIt(t *testing.T) {
	runParallel(t)
	r := NewJoinedAgents(&JoinedAgentsConfig{Logf: t.Logf})
	first := r.senderOf("a1")
	second := r.senderOf("a1")
	if first != second {
		t.Fatal("two senders of a1 got two send locks")
	}
	// The first sender has held the lock, sent and given it back, which
	// the second waited for all that time (sendAgent gives the lock back
	// before it releases its count).
	r.releaseSender("a1", first)
	if held, _ := sendLocks(r, "a1"); !held {
		t.Fatal("the send lock of a1 was dropped when its first sender gave it up, while a second sender waited for it")
	}
	third := r.senderOf("a1")
	if third != second {
		t.Fatal("a third sender of a1 got a lock of its own while the second still held one")
	}
	r.releaseSender("a1", second)
	r.releaseSender("a1", third)
	if held, all := sendLocks(r, "a1"); held || all != 0 {
		t.Errorf("control: once every sender of a1 is done the roster holds a send lock for a1: %t, and %d in all; want none", held, all)
	}
}

// overlapEnvoy counts, for each agent, the sends to it under way at once.
type overlapEnvoy struct {
	*joinEnvoy

	mu    sync.Mutex
	under map[string]int
	most  map[string]int
}

func newOverlapEnvoy(inner *joinEnvoy) *overlapEnvoy {
	return &overlapEnvoy{joinEnvoy: inner, under: map[string]int{}, most: map[string]int{}}
}

func (e *overlapEnvoy) Send(ctx context.Context, request *envoy.SendRequest) (envoy.SendResult, error) {
	e.mu.Lock()
	e.under[request.Target]++
	e.most[request.Target] = max(e.most[request.Target], e.under[request.Target])
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		e.under[request.Target]--
		e.mu.Unlock()
	}()
	return e.joinEnvoy.Send(ctx, request)
}

func (e *overlapEnvoy) mostTo(agent string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.most[agent]
}

// wakeOf reports whether a round of agent runs, whether the agent is to be
// checked again once that round is over, and how many goroutines of the
// roster run or are about to.
func wakeOf(r *JoinedAgents, agent string) (running, again bool, pending int) {
	r.wmu.Lock()
	defer r.wmu.Unlock()
	if w, ok := r.wakes[agent]; ok {
		running, again = w.running, w.again
	}
	return running, again, r.pending
}

// TestAnEndDuringAnAgentsRoundStartsNoSecondRoundForIt is the rule of one
// round per agent at a time (wake, runRounds): the row's flight is the one
// record of the pointer whose send is out, so one agent's sends go one at a
// time. A round's live send to a1 is held while the meeting's end is
// written and sealed, which leaves a1's ended join with that flight and its
// last range; the end's event (SessionEnded) then comes, and must start no
// round of a1 beside the one that runs: it marks a1 to be checked again,
// and the round that runs sends the last pointer once its live send is
// over. Envoy counts the sends to a1 under way at once. It breaks if
// wakeLocked starts a round for an agent whose round runs: that round sends
// the flight again while the first send is out, two sends at once.
func TestAnEndDuringAnAgentsRoundStartsNoSecondRoundForIt(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("m1")
	rig.join("a1")
	first := rig.say("m1", "one")
	count := newOverlapEnvoy(rig.envoy)
	rig.roster.cfg.Envoy = count

	started, release := rig.envoy.holdNextSendTo("a1")
	letGo := sync.OnceFunc(func() { close(release) })
	defer letGo()
	round := make(chan struct{})
	go func() { defer close(round); rig.round() }()
	rig.awaitSend(started, "a1's live pointer")
	if running, again, pending := wakeOf(rig.roster, "a1"); !running || again || pending != 1 {
		t.Fatalf("control: while a1's live send is held, a1's round runs %t, a1 is to be checked again %t, and the roster runs %d goroutines; want true, false, 1", running, again, pending)
	}
	rig.clock.Advance(time.Second)
	rig.say("m1", "two")
	rig.endWrite("m1")
	rig.seal("m1")
	if owed, err := rig.store.JoinedAgentsOwedAPointer(); err != nil || len(owed) != 1 || owed[0].Flight == nil || owed[0].Owed == nil {
		t.Fatalf("control: after the seal the joins owed a pointer are %+v (%v), want a1's ended join with its flight and its last range", owed, err)
	}

	// The end's event sweeps and checks each agent before it returns.
	rig.roster.SessionEnded("m1")
	running, again, pending := wakeOf(rig.roster, "a1")
	if !running || !again {
		t.Errorf("after the end a1's round runs %t and a1 is to be checked again %t; want both: the end checks a1 once its round is over", running, again)
	}
	if pending != 1 {
		t.Errorf("after the end the roster runs %d goroutines while a1's live send is held, want 1: the end started a second round beside a1's", pending)
	}

	letGo()
	rig.awaitSend(round, "the end of the round")
	if most := count.mostTo("a1"); most != 1 {
		t.Errorf("a1 had %d sends under way at once, want 1: two rounds of a1 ran at once, and two senders write the one flight of a1's join", most)
	}
	stored := rig.envoy.to("a1")
	if len(stored) != 2 || stored[0].field("ended") != "false" || stored[0].number(t, "to_ms") != first || stored[1].field("ended") != "true" {
		t.Errorf("once a1's round was over Envoy stored for a1:\n%s\nwant the live pointer to %d, then the last pointer", pointersOf(stored), first)
	}
}
