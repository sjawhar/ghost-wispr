package voice

import (
	"context"
	"runtime"
	"strings"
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
// second is closed as a second send to watch starts while one is out.
type overlapEnvoy struct {
	*joinEnvoy
	watch string

	mu     sync.Mutex
	under  map[string]int
	most   map[string]int
	second chan struct{}
	closed bool
}

func newOverlapEnvoy(inner *joinEnvoy, watch string) *overlapEnvoy {
	return &overlapEnvoy{joinEnvoy: inner, watch: watch, under: map[string]int{}, most: map[string]int{}, second: make(chan struct{})}
}

func (e *overlapEnvoy) Send(ctx context.Context, request *envoy.SendRequest) (envoy.SendResult, error) {
	e.mu.Lock()
	e.under[request.Target]++
	e.most[request.Target] = max(e.most[request.Target], e.under[request.Target])
	if request.Target == e.watch && e.under[request.Target] > 1 && !e.closed {
		close(e.second)
		e.closed = true
	}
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

// anEndHookSenderWaitsOnASendLock reports whether a sender the end hook
// started (SessionEnded) is parked on an agent's send lock (sendAgent). It
// reads every goroutine's stack, so the test that calls it runs alone.
func anEndHookSenderWaitsOnASendLock() bool {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	for g := range strings.SplitSeq(string(buf), "\n\n") {
		header, _, _ := strings.Cut(g, "\n")
		if strings.Contains(header, "[sync.Mutex.Lock") &&
			strings.Contains(g, "(*JoinedAgents).sendAgent") &&
			strings.Contains(g, "(*JoinedAgents).SessionEnded") {
			return true
		}
	}
	return false
}

// TestAnAgentHasOneSendUnderWayWhileARoundAndTheEndHookBothSendToIt is the
// send lock's rule (senders, sendAgent): a round and a meeting's end hook
// both send for one agent, and the row's flight is the one record of the
// pointer whose send is out, so one agent's sends go one at a time. A round's
// live send to a1 is held while the meeting's end is written and sealed, which
// leaves a1's ended join with that flight and its last range; the end hook
// then runs, and its sender for a1 must wait for the round's. Envoy counts
// the sends to a1 under way at once. It breaks if sendAgent takes no send
// lock: the hook sends the flight again while the round's send is out, two
// sends at once.
//
// The test does not run in parallel: it reads every goroutine's stack to see
// the hook's sender parked on a1's send lock, which is how it knows the hook
// got there while the round's send was out.
func TestAnAgentHasOneSendUnderWayWhileARoundAndTheEndHookBothSendToIt(t *testing.T) {
	rig := newJoinRig(t, "")
	rig.record("m1")
	rig.join("a1")
	first := rig.say("m1", "one")
	count := newOverlapEnvoy(rig.envoy, "a1")
	rig.roster.cfg.Envoy = count

	started, release := rig.envoy.holdNextSendTo("a1")
	letGo := sync.OnceFunc(func() { close(release) })
	defer letGo()
	round := make(chan struct{})
	go func() { defer close(round); rig.round() }()
	rig.awaitSend(started, "a1's live pointer")
	rig.clock.Advance(time.Second)
	rig.say("m1", "two")
	rig.endWrite("m1")
	rig.seal("m1")
	if owed, err := rig.store.JoinedAgentsOwedAPointer(); err != nil || len(owed) != 1 || owed[0].Flight == nil || owed[0].Owed == nil {
		t.Fatalf("control: after the seal the joins owed a pointer are %+v (%v), want a1's ended join with its flight and its last range", owed, err)
	}

	hook := make(chan struct{})
	go func() { defer close(hook); rig.roster.SessionEnded(context.Background(), "m1") }()
	how := ""
	for until := time.Now().Add(30 * time.Second); how == ""; {
		select {
		case <-count.second:
			how = "a second send to a1 began"
		default:
			switch {
			case anEndHookSenderWaitsOnASendLock():
				how = "the end hook's sender waits on a1's send lock"
			case time.Now().After(until):
				t.Fatal("control: within 30 s the end hook neither sent to a1 nor waited on its send lock, while the round's live send to a1 was held")
			default:
				time.Sleep(time.Millisecond)
			}
		}
	}
	t.Logf("while a1's live send was held: %s", how)

	letGo()
	rig.awaitSend(round, "the end of the round")
	rig.awaitSend(hook, "the end of the end hook")
	if most := count.mostTo("a1"); most != 1 {
		t.Errorf("a1 had %d sends under way at once, want 1: the end hook sent to a1 while the round's live send to it was out, and two senders write the one flight of a1's join", most)
	}

	rig.clock.Advance(time.Minute)
	rig.round()
	stored := rig.envoy.to("a1")
	if len(stored) != 2 || stored[0].field("ended") != "false" || stored[0].number(t, "to_ms") != first || stored[1].field("ended") != "true" {
		t.Errorf("after the next round Envoy stored for a1:\n%s\nwant the live pointer to %d, then the last pointer", pointersOf(stored), first)
	}
}
