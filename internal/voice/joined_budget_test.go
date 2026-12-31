package voice

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/fakeclock"
)

// budgetCall is one Envoy call the roster made: the budget its own context
// left the call, how long the hub needed for it, and whether that bound cut
// it before the hub was done.
type budgetCall struct {
	agent  string
	key    string
	send   bool // a send; a registry read otherwise
	budget time.Duration
	took   time.Duration
	cut    bool
}

// budgetEnvoy is Envoy as a slow hub. Each call takes the span the test
// gives it, or ends where the context the roster gave that call ends, as the
// unit's own client gives up there; a cut call stores nothing. It runs in a
// testing/synctest bubble (inBubble): the roster's own deadlines
// (context.WithTimeout in roundOf and readAgent) and the hub's
// spans then run on the bubble's clock, so the hub meets whichever deadline
// the code gives each call, shared or fresh, and a 14 s store takes no
// wall-clock time. The roster's clock (the rig's fake clock) moves by what
// each call spent, so the roster's own spans (pointer_round) read as the
// hub's.
//
// B2 says ONE deadline covers one agent's round: the registry read takes at
// most 15 s of it, and that agent's sends share the rest. The hub counts
// nothing of that itself; it only waits, so a roster that gave the sends a
// deadline of their own would be measured as giving it.
type budgetEnvoy struct {
	*joinEnvoy
	clock *fakeclock.Clock

	mu    sync.Mutex
	store map[string]time.Duration
	read  map[string]time.Duration
	calls []budgetCall
}

func newBudgetEnvoy(rig *joinRig) *budgetEnvoy {
	return &budgetEnvoy{
		joinEnvoy: rig.envoy,
		clock:     rig.clock,
		store:     map[string]time.Duration{},
		read:      map[string]time.Duration{},
	}
}

// inBubble runs f, which drives roster over a budgetEnvoy, in a
// testing/synctest bubble. The rig is made outside it: a goroutine of its
// store's connection pool outlives the store's Close, and a bubble must end
// with every goroutine it started (as internal/session's R3 tests do).
//
// The roster's lifetime is read outside it too: its done channel is made at
// its first read, which a round's deadline makes, and the rig's cleanup
// closes it outside the bubble (shutdown), which a channel made in a bubble
// does not allow. And the bubble waits for the roster's goroutines before
// it ends (work): a WaitGroup a bubble added to stays tied to it until a
// Wait in it, and shutdown's Wait outside it would fault.
func inBubble(t *testing.T, roster *JoinedAgents, f func()) {
	t.Helper()
	_ = roster.life.Done()
	synctest.Test(t, func(*testing.T) {
		f()
		roster.work.Wait()
	})
}

// storeTakes makes the hub need took to store each pointer sent to agent.
func (e *budgetEnvoy) storeTakes(agent string, took time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.store[agent] = took
}

// readTakes makes the registry need took to answer about agent. A span no
// deadline covers is a registry that never answers.
func (e *budgetEnvoy) readTakes(agent string, took time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.read[agent] = took
}

// spend is one call: it waits what the hub needs, or until the call's own
// context ends, records what that context's deadline left the call, and
// reports the error the client gives back when the deadline cut it.
func (e *budgetEnvoy) spend(ctx context.Context, made budgetCall) error {
	began := time.Now()
	made.budget = made.took
	if deadline, bounded := ctx.Deadline(); bounded {
		made.budget = deadline.Sub(began)
	}
	needed := time.NewTimer(made.took)
	defer needed.Stop()
	select {
	case <-needed.C:
	case <-ctx.Done():
		made.cut = true
	}
	if spent := time.Since(began); spent > 0 {
		e.clock.Advance(spent)
	}
	e.mu.Lock()
	e.calls = append(e.calls, made)
	e.mu.Unlock()
	if made.cut {
		return ctx.Err()
	}
	return nil
}

// callsOf are the calls made about agent, sends or registry reads, in order.
func (e *budgetEnvoy) callsOf(agent string, sends bool) []budgetCall {
	e.mu.Lock()
	defer e.mu.Unlock()
	var mine []budgetCall
	for _, c := range e.calls {
		if c.agent == agent && c.send == sends {
			mine = append(mine, c)
		}
	}
	return mine
}

// sendsTo and readsOf are one agent's sends and its registry reads.
func (e *budgetEnvoy) sendsTo(agent string) []budgetCall { return e.callsOf(agent, true) }
func (e *budgetEnvoy) readsOf(agent string) []budgetCall { return e.callsOf(agent, false) }

func (e *budgetEnvoy) Lookup(ctx context.Context, id string) (envoy.SessionInfo, error) {
	e.mu.Lock()
	took := e.read[id]
	e.mu.Unlock()
	if err := e.spend(ctx, budgetCall{agent: id, took: took}); err != nil {
		return envoy.SessionInfo{}, err
	}
	return e.joinEnvoy.Lookup(ctx, id)
}

func (e *budgetEnvoy) Send(ctx context.Context, request *envoy.SendRequest) (envoy.SendResult, error) {
	e.mu.Lock()
	took := e.store[request.Target]
	e.mu.Unlock()
	if err := e.spend(ctx, budgetCall{agent: request.Target, key: request.IdempotencyKey, send: true, took: took}); err != nil {
		return envoy.SendResult{}, err
	}
	return e.joinEnvoy.Send(ctx, request)
}

// TestAFourteenSecondStoreIsStoredAndCostsAnotherAgentNothing is B2's
// measured case: Envoy takes 14 s to store one agent's pointer, which that
// agent's own round deadline covers, and the other agent of the round is
// stored in the same round on a deadline of its own. A bound of 10 s cuts
// the first pointer, and a budget the agents of a round share lets one slow
// store spend what the others need.
func TestAFourteenSecondStoreIsStoredAndCostsAnotherAgentNothing(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("m1")
	rig.join("a1")
	rig.join("a2")
	line := rig.say("m1", "one")
	hub := newBudgetEnvoy(rig)
	hub.storeTakes("a1", 14*time.Second)
	rig.roster.cfg.Envoy = hub

	inBubble(t, rig.roster, rig.round)

	if sends := hub.sendsTo("a1"); len(sends) != 1 || sends[0].took != 14*time.Second {
		t.Fatalf("control: a1's sends were %+v, want the one store of 14 s this test makes", sends)
	}
	if stored := rig.envoy.to("a1"); len(stored) != 1 || stored[0].number(t, "to_ms") != line {
		t.Errorf("Envoy stored %d pointers for a1, whose store took 14 s; want the one line it was sent, which the agent's round deadline covers:\n%s", len(stored), pointersOf(stored))
	}
	if stored := rig.envoy.to("a2"); len(stored) != 1 || stored[0].number(t, "to_ms") != line {
		t.Errorf("Envoy stored %d pointers for a2 in the round whose store for a1 took 14 s, want its own one in that round:\n%s", len(stored), pointersOf(stored))
	}
	for _, agent := range []string{"a1", "a2"} {
		sends := hub.sendsTo(agent)
		if len(sends) != 1 || sends[0].cut || sends[0].budget < 14*time.Second {
			t.Errorf("%s's sends were %+v; want one send of at least 14 s and no cut: each agent's round has a deadline of its own, and no agent's deadline is spent by another agent's send", agent, sends)
		}
	}
}

// TestAnAgentWhoseRegistryReadNeverAnswersStillGetsItsPointer is B2's other
// half: a registry that never answers about one agent delays that agent's
// pointer, and loses it neither in that round nor to another agent. The read
// takes registryReadWait of the agent's round and no more, and the sends
// take what it left.
func TestAnAgentWhoseRegistryReadNeverAnswersStillGetsItsPointer(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("m1")
	rig.join("a1")
	line := rig.say("m1", "one")
	hub := newBudgetEnvoy(rig)
	// No deadline covers an hour, so the read never answers.
	hub.readTakes("a1", time.Hour)
	rig.roster.cfg.Envoy = hub

	inBubble(t, rig.roster, rig.round)

	reads := hub.readsOf("a1")
	if len(reads) != 1 || !reads[0].cut {
		t.Fatalf("control: the registry reads of a1 were %+v, want the one read this test leaves unanswered", reads)
	}
	if reads[0].budget > 15*time.Second {
		t.Errorf("the registry read of a1 had %s of its round, want 15 s at most: a read that never answers must leave the sends their own room", reads[0].budget)
	}
	if stored := rig.envoy.to("a1"); len(stored) != 1 || stored[0].number(t, "to_ms") != line {
		t.Errorf("Envoy stored %d pointers for a1, whose registry read never answered; want the one line of that round: its pointer is late, never lost:\n%s", len(stored), pointersOf(stored))
	}
	sends := hub.sendsTo("a1")
	if len(sends) != 1 || sends[0].budget < 14*time.Second {
		t.Errorf("a1's sends were %+v after its registry read spent all it may; want one send of what the round's deadline left, which a 14 s store fits in", sends)
	}
	// The read was cut, so it spent its whole budget. Spec v17's 30 s for one
	// agent's round is written here rather than read from agentRoundWait,
	// so the test holds the code to the spec's number.
	if left := 30*time.Second - reads[0].budget; len(sends) == 1 && sends[0].budget > left {
		t.Errorf("a1's send had %s, more than the %s the round's 30 s deadline left after its registry read: the read and the sends share one deadline", sends[0].budget, left)
	}
}

// TestAnAgentOwedTwoPointersGetsBoth is the shape of B2's one deadline for
// one agent's round: the agent is owed the last pointer of the meeting it
// listened to and the live pointer of the next one, and the read and both
// sends spend that one deadline in turn.
//
// A read of a second leaves both stores of 14 s inside the round, and the
// agent gets both pointers, the end of the first meeting before the first
// pointer of the second. A read that never answers leaves room for one of
// them: the second send is cut at the deadline, and the next round sends it
// under the key it had, so Envoy holds one copy and no line is named twice.
func TestAnAgentOwedTwoPointersGetsBoth(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name string
		read time.Duration
		both bool
	}{
		{"a read of a second leaves both stores inside the round", time.Second, true},
		{"a read that never answers leaves room for one store", time.Hour, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			rig.record("m1")
			rig.join("a1")
			last := rig.say("m1", "one")
			rig.clock.Advance(time.Second)
			rig.endWrite("m1")
			rig.seal("m1")
			rig.clock.Advance(time.Second)
			rig.record("m2")
			// The JOIN checks a1, whose round sends it the last pointer of
			// m1 it is owed: Envoy refuses that send, so the pointer stays
			// owed, as its flight, for the round this test measures.
			rig.envoy.fails(errEnvoyDown)
			rig.join("a1")
			rig.envoy.fails(nil)
			if owed, err := rig.store.JoinedAgentsOwedAPointer(); err != nil || len(owed) != 1 || owed[0].Flight == nil {
				t.Fatalf("setup: the joins owed a pointer are %+v (%v), want a1's join of m1 with the flight of its refused last pointer", owed, err)
			}
			live := rig.say("m2", "two")
			rig.clock.Advance(time.Second)
			hub := newBudgetEnvoy(rig)
			hub.readTakes("a1", tc.read)
			hub.storeTakes("a1", 14*time.Second)
			rig.roster.cfg.Envoy = hub

			// The round starts at once, so its start is the clock now.
			began := rig.clock.Now()
			inBubble(t, rig.roster, rig.round)

			sends := hub.sendsTo("a1")
			if len(sends) != 2 {
				t.Fatalf("the round made %d sends to a1, want the last pointer of m1 and then the live pointer of m2:\n%+v", len(sends), sends)
			}
			if sends[0].cut {
				t.Fatalf("control: a1's first send of the round was cut (%+v), want the 14 s store inside the deadline either way", sends[0])
			}
			stored := rig.envoy.to("a1")
			if tc.both {
				if sends[1].cut {
					t.Fatalf("a1's second send was cut (%+v) after a read of a second and a first store of 14 s; want both stores inside the one deadline of its round", sends[1])
				}
				if len(stored) != 2 || stored[0].field("session") != "m1" || stored[0].field("ended") != "true" || stored[0].number(t, "to_ms") != last ||
					stored[1].field("session") != "m2" || stored[1].number(t, "to_ms") != live {
					t.Fatalf("a1 got:\n%s\nwant both pointers in one round: the last pointer of m1 to %d, and then the live pointer of m2 to %d", pointersOf(stored), last, live)
				}
				return
			}
			if !sends[1].cut {
				t.Fatalf("a1's second send had %+v after a read that never answered and a first store of 14 s; want it cut at the round's deadline", sends[1])
			}
			if len(stored) != 1 || stored[0].field("session") != "m1" {
				t.Fatalf("Envoy stored %d pointers for a1 in that round:\n%s\nwant the last pointer of m1 alone, the one the deadline covered", len(stored), pointersOf(stored))
			}

			// The cut send goes again in a1's next round, which its retry
			// timer starts one interval after the start of the round that
			// sent it, and not before. That round reads and stores at once:
			// a hub with no spans, over the same Envoy, which holds what the
			// cut round stored.
			next := newBudgetEnvoy(rig)
			rig.roster.cfg.Envoy = next
			retry := began.Add(time.Minute)
			rig.clock.Advance(retry.Add(-time.Millisecond).Sub(rig.clock.Now()))
			rig.settled()
			if early := next.sendsTo("a1"); len(early) != 0 {
				t.Fatalf("a1 got %d sends a millisecond before one interval from the start of the cut round, want none: %+v", len(early), early)
			}
			rig.clock.Advance(time.Millisecond)
			rig.settled()

			stored = rig.envoy.to("a1")
			if len(stored) != 2 || stored[1].field("session") != "m2" || stored[1].number(t, "to_ms") != live {
				t.Fatalf("a1 got:\n%s\nwant the round after the cut to send the live pointer of m2 to %d", pointersOf(stored), live)
			}
			if stored[1].key != sends[1].key {
				t.Errorf("the pointer the next round stored has the key %s, want %s, the key of the send the deadline cut: a pointer sent again under another key is a line named twice", stored[1].key, sends[1].key)
			}
		})
	}
}

// TestAnAgentReadAsGoneGetsNoSendEvenWhenItsEndIsNotWritten holds what B2
// keeps from today: an agent Envoy reports gone stopped listening an hour
// ago, so the round sends it nothing, whether or not the write that ends its
// join went through. A round that sent it a pointer would hand it one it
// cannot read, and the page of the meeting would list it as told.
func TestAnAgentReadAsGoneGetsNoSendEvenWhenItsEndIsNotWritten(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("m1")
	rig.join("a1")
	rig.say("m1", "one")
	// The agent was last seen as the meeting began, and Envoy reports it
	// gone two hours later, so it stopped listening while the meeting ran.
	stopped := rig.clock.Now()
	rig.clock.Advance(2 * time.Hour)
	rig.envoy.gone("a1", stopped)
	step := &failingStep{JoinedStore: rig.rounds, call: "end"}
	rig.roster.cfg.Store = step

	rig.round()

	rig.roster.cfg.Store = rig.rounds
	if !step.spent() {
		t.Fatal("control: the write that ends the join of a1 never failed, so this round never met the case")
	}
	if sent := rig.envoy.attempts("a1"); len(sent) != 0 {
		t.Errorf("a1, which Envoy reports gone, got %d sends in the round whose end write failed; want none: it stopped listening an hour ago either way:\n%s", len(sent), pointersOf(sent))
	}
	if open := rig.openJoin("a1"); open.SessionID != "m1" || !open.LeftAt.IsZero() {
		t.Errorf("control: the join of a1 is %+v, want the open join of m1 the failed end left", open)
	}
}
