package voice

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/fakeclock"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// pointerRoundLine is one pointer_round line as the roster hands it to its
// Timing hook, and the CLOCK_MONOTONIC read before and after the call that
// wrote it.
type pointerRoundLine struct {
	sessionID string
	at        monoclock.Stamp
	kv        map[string]any
	keys      []string
}

// timingLog records the timing lines the roster writes.
type timingLog struct {
	mu    sync.Mutex
	lines []pointerRoundLine
	other []string
}

func (l *timingLog) write(event, sessionID string, at monoclock.Stamp, kv ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if event != "pointer_round" {
		l.other = append(l.other, event)
		return
	}
	line := pointerRoundLine{sessionID: sessionID, at: at, kv: map[string]any{}}
	for i := 0; i+1 < len(kv); i += 2 {
		key := fmt.Sprint(kv[i])
		line.keys = append(line.keys, key)
		line.kv[key] = kv[i+1]
	}
	l.lines = append(l.lines, line)
}

func (l *timingLog) all(t *testing.T) []pointerRoundLine {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.other) != 0 {
		t.Errorf("the roster wrote the timing events %q, want pointer_round alone", l.other)
	}
	return slices.Clone(l.lines)
}

// only is the one line the roster wrote, and fails the test for any other
// count.
func (l *timingLog) only(t *testing.T) pointerRoundLine {
	t.Helper()
	lines := l.all(t)
	if len(lines) != 1 {
		t.Fatalf("the roster wrote %d pointer_round lines, want 1: %+v", len(lines), lines)
	}
	return lines[0]
}

// ms is the line's value of key, which must be an int64 count of
// milliseconds or an int count.
func (p *pointerRoundLine) number(t *testing.T, key string) int64 {
	t.Helper()
	switch v := p.kv[key].(type) {
	case int64:
		return v
	case int:
		return int64(v)
	}
	t.Fatalf("the pointer_round line's %s is %#v, want a number", key, p.kv[key])
	return 0
}

// pointerRoundKeys are the pairs the line carries after the three
// voiceTiming writes itself (event, session_id, at), in this order. The line
// is plain logging, which no acceptance step reads (spec v17): these are the
// names a reader of the journal finds.
var pointerRoundKeys = []string{"agent", "registry_ms", "sends_ms", "round_ms", "pointers"}

// slowFlightStore is the roster's store with the write that records a
// pointer's flight taking took on the roster's clock, as a busy database
// takes it: the store is no wait on Envoy.
type slowFlightStore struct {
	JoinedStore
	clock *fakeclock.Clock
	took  time.Duration
}

func (s *slowFlightStore) StoreJoinedAgentFlight(id int64, sessionID string, flight storage.PointerFlight) (bool, error) {
	s.clock.Advance(s.took)
	return s.JoinedStore.StoreJoinedAgentFlight(id, sessionID, flight)
}

// sleepyEnvoy is the rig's Envoy with each registry read and each send
// taking real time, as a slow hub does.
type sleepyEnvoy struct {
	JoinedEnvoy
	read, send time.Duration
}

func (e *sleepyEnvoy) Lookup(ctx context.Context, id string) (envoy.SessionInfo, error) {
	time.Sleep(e.read)
	return e.JoinedEnvoy.Lookup(ctx, id)
}

func (e *sleepyEnvoy) Send(ctx context.Context, request *envoy.SendRequest) (envoy.SendResult, error) {
	time.Sleep(e.send)
	return e.JoinedEnvoy.Send(ctx, request)
}

// TestTheLinesSpanIsRealTimeUnderTheWallClock fails if, under the wall clock
// the unit gives its roster, the line's round does not lie inside the real
// round: a reader of the journal takes the round's start as at_mono_ns less
// round_ms, two readings of two clocks, so both must be real time there. Each
// rig test reads round_ms from its fake clock instead, where it is the fake
// time the test moved and no real span, and such a line never reaches the
// journal: only the unit's own hook writes there (main.go, voiceTiming).
// The Envoy waits here are real, 40 ms for the read and 30 ms for the send,
// and must lie inside the round as well.
func TestTheLinesSpanIsRealTimeUnderTheWallClock(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("m1")
	rig.join("a1")
	rig.say("m1", "one")
	rig.roster.cfg.Envoy = &sleepyEnvoy{JoinedEnvoy: rig.envoy, read: 40 * time.Millisecond, send: 30 * time.Millisecond}
	rig.roster.cfg.Clock = WallClock{}
	log := &timingLog{}
	rig.roster.cfg.Timing = log.write

	before := monoclock.Read()
	rig.round()
	after := monoclock.Read()

	line := log.only(t)
	if line.number(t, "pointers") != 1 {
		t.Fatalf("control: the round's line is %+v, want its 1 pointer", line)
	}
	registry, sends, round := line.number(t, "registry_ms"), line.number(t, "sends_ms"), line.number(t, "round_ms")
	if registry < 40 || sends < 30 {
		t.Errorf("registry_ms %d and sends_ms %d, want at least the 40 and 30 ms Envoy really took", registry, sends)
	}
	if registry+sends > round {
		t.Errorf("registry_ms plus sends_ms is %d, over round_ms %d", registry+sends, round)
	}
	if start := line.at.Mono - round*int64(time.Millisecond); start < before || line.at.Mono > after {
		t.Errorf("the line's round runs from %d to %d by CLOCK_MONOTONIC, want it inside the real round, %d to %d", start, line.at.Mono, before, after)
	}
}

// TestARoundWritesEachAgentsPointerRoundLine fails if one agent's round does
// not write its pointer_round line where that round ends, with the time it
// waited on Envoy split by what it waited for: registry_ms the registry
// read, sends_ms the sends, and nothing else in either. round_ms is the
// agent's whole round, the store's writes in it. The line is plain logging
// (spec v17). R3 has one bound, 90 s, with no exception, and the 15 s cap
// bounds the registry read alone (registryReadWait), so nothing weighs these
// spans against a bound; they must still say truly where the round's time
// went.
//
// The controls: a registry read that stalls 12 s shows as 12000 in
// registry_ms; a fast round shows 0 in all three. A 5 s flight write in the
// store shows in round_ms and in neither Envoy span: counted as a send, it
// would put on Envoy a wait that was the store's.
func TestARoundWritesEachAgentsPointerRoundLine(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name                     string
		read, store, flightWrite time.Duration
		registry, sends, round   int64
	}{
		{name: "control: a fast round", registry: 0, sends: 0, round: 0},
		{name: "a registry read that stalls 12 s", read: 12 * time.Second, registry: 12000, sends: 0, round: 12000},
		{name: "a send Envoy takes 9 s to store", store: 9 * time.Second, registry: 0, sends: 9000, round: 9000},
		{name: "a flight write the store takes 5 s for", flightWrite: 5 * time.Second, registry: 0, sends: 0, round: 5000},
		{name: "all three", read: 3 * time.Second, store: 4 * time.Second, flightWrite: 5 * time.Second, registry: 3000, sends: 4000, round: 12000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			rig.record("m1")
			rig.join("a1")
			rig.say("m1", "one")
			hub := newBudgetEnvoy(rig)
			hub.readTakes("a1", tc.read)
			hub.storeTakes("a1", tc.store)
			rig.roster.cfg.Envoy = hub
			rig.roster.cfg.Store = &slowFlightStore{JoinedStore: rig.rounds, clock: rig.clock, took: tc.flightWrite}
			log := &timingLog{}
			rig.roster.cfg.Timing = log.write

			before := monoclock.Read()
			inBubble(t, rig.round)
			after := monoclock.Read()

			if len(rig.envoy.to("a1")) != 1 {
				t.Fatalf("control: Envoy stored %d pointers for a1, want the one of this round", len(rig.envoy.to("a1")))
			}
			line := log.only(t)
			if !slices.Equal(line.keys, pointerRoundKeys) {
				t.Errorf("the pointer_round line carries %q, want %q", line.keys, pointerRoundKeys)
			}
			if line.sessionID != "m1" || line.kv["agent"] != "a1" || line.number(t, "pointers") != 1 {
				t.Errorf("the pointer_round line is %+v, want m1's round of a1 with its 1 pointer", line)
			}
			got := [3]int64{line.number(t, "registry_ms"), line.number(t, "sends_ms"), line.number(t, "round_ms")}
			if want := [3]int64{tc.registry, tc.sends, tc.round}; got != want {
				t.Errorf("registry_ms, sends_ms and round_ms are %v, want %v", got, want)
			}
			// No case here waits on Envoy for 15 s or more, so a sum over
			// 15 s counts a wait that was not Envoy's.
			if got[0]+got[1] > 15000 {
				t.Errorf("registry_ms plus sends_ms is %d, over 15 s, in a round whose Envoy waits were %s", got[0]+got[1], tc.read+tc.store)
			}
			// A line whose Envoy waits are longer than its whole round is
			// false: the read and the sends run one after the other inside
			// the round, never beside it (roundOf).
			if got[0]+got[1] > got[2] {
				t.Errorf("registry_ms plus sends_ms is %d, over round_ms %d: the Envoy waits of a round cannot be longer than the round", got[0]+got[1], got[2])
			}
			if line.at.Mono < before || line.at.Mono > after {
				t.Errorf("the line's at_mono_ns %d is outside the round's own %d..%d", line.at.Mono, before, after)
			}
		})
	}
}

// TestTheLineIsStampedWhereTheAgentsRoundEnds fails if the pointer_round
// line's stamp is taken where the agent's round begins: a reader of the
// journal places the line in time by that stamp. The send is held
// open, and the CLOCK_MONOTONIC read while it is held must come before the
// line's at_mono_ns.
func TestTheLineIsStampedWhereTheAgentsRoundEnds(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("m1")
	rig.join("a1")
	rig.say("m1", "one")
	log := &timingLog{}
	rig.roster.cfg.Timing = log.write
	started, release := rig.envoy.holdNextSendTo("a1")
	done := make(chan struct{})
	go func() { defer close(done); rig.round() }()
	<-started
	during := monoclock.Read()
	close(release)
	<-done

	line := log.only(t)
	if line.at.Mono <= during {
		t.Errorf("the line's at_mono_ns %d is not after %d, read while the round's send was held: it is stamped where the round began", line.at.Mono, during)
	}
}

// TestEveryAgentsRoundWritesALine fails if an agent's round that sent
// nothing writes no line: one line per agent per round, pointers 0 when
// none went. The agents here are one with nothing new to hear, one Envoy
// reports gone, and one that gets its pointer, which is the control.
func TestEveryAgentsRoundWritesALine(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("m1")
	rig.join("quiet")
	rig.join("gone")
	rig.say("m1", "one")
	rig.round()
	rig.join("heard")
	stopped := rig.clock.Now()
	rig.clock.Advance(2 * time.Hour)
	rig.envoy.gone("gone", stopped)
	log := &timingLog{}
	rig.roster.cfg.Timing = log.write

	rig.round()

	pointers := map[string]int64{}
	for _, line := range log.all(t) {
		agent := fmt.Sprint(line.kv["agent"])
		if _, twice := pointers[agent]; twice {
			t.Errorf("the round wrote two lines for %s", agent)
		}
		pointers[agent] = line.number(t, "pointers")
		if line.sessionID != "m1" {
			t.Errorf("the line of %s names the meeting %q, want m1, which the round read as recording", agent, line.sessionID)
		}
	}
	if want := map[string]int64{"quiet": 0, "gone": 0, "heard": 1}; fmt.Sprint(pointers) != fmt.Sprint(want) {
		t.Errorf("the round's lines count the pointers %v, want %v", pointers, want)
	}
}

// TestTheEndHooksSenderWritesALine fails if the end hook's sender, which can
// be what sends a meeting's last pointer, writes no pointer_round line for
// the agent it sends to: with none, the journal would not show the sender
// of that last pointer or what it waited on.
// The hook reads no registry, so registry_ms is 0, and the line names the
// meeting whose end ran it.
func TestTheEndHooksSenderWritesALine(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("m1")
	rig.join("a1")
	rig.say("m1", "one")
	rig.round()
	rig.say("m1", "two")
	rig.endWrite("m1")
	hub := newBudgetEnvoy(rig)
	hub.storeTakes("a1", 2*time.Second)
	rig.roster.cfg.Envoy = hub
	log := &timingLog{}
	rig.roster.cfg.Timing = log.write

	inBubble(t, func() { rig.roster.SessionEnded(context.Background(), "m1") })

	stored := rig.envoy.to("a1")
	if len(stored) != 2 || stored[1].field("ended") != "true" {
		t.Fatalf("control: Envoy stored %d pointers for a1, want the live one and the hook's last pointer:\n%s", len(stored), pointersOf(stored))
	}
	line := log.only(t)
	if line.sessionID != "m1" || line.kv["agent"] != "a1" || line.number(t, "pointers") != 1 {
		t.Errorf("the hook's line is %+v, want m1's last pointer to a1", line)
	}
	got := [3]int64{line.number(t, "registry_ms"), line.number(t, "sends_ms"), line.number(t, "round_ms")}
	if want := [3]int64{0, 2000, 2000}; got != want {
		t.Errorf("the hook's registry_ms, sends_ms and round_ms are %v, want %v", got, want)
	}
}

// TestASendLockWaitShowsInRoundMsAlone fails if the wait for the agent's
// send lock counts as a wait on Envoy. The end hook's sender holds the lock
// while Envoy holds its last pointer for 20 s; the round for the same agent
// waits on that lock, and when it gets it the pointer has landed, so the
// round sends nothing. Its line shows the 20 s in round_ms and none of it in
// sends_ms, and the hook's line shows the 20 s in its own sends_ms, where
// Envoy spent it.
func TestASendLockWaitShowsInRoundMsAlone(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("m1")
	rig.join("a1")
	rig.say("m1", "one")
	rig.round()
	rig.say("m1", "two")
	rig.endWrite("m1")
	log := &timingLog{}
	rig.roster.cfg.Timing = log.write

	hookSend, hookRelease := rig.envoy.holdNextSendTo("a1")
	hookDone := make(chan struct{})
	go func() { defer close(hookDone); rig.roster.SessionEnded(context.Background(), "m1") }()
	<-hookSend
	read, readRelease := rig.envoy.holdNextLookupOf("a1")
	roundDone := make(chan struct{})
	go func() { defer close(roundDone); rig.round() }()
	<-read
	close(readRelease)
	// The round goes on to the send lock the hook holds; nothing it does
	// before it waits on the network. The hook's send cannot return before
	// it is let go, so the round cannot get the lock before then either.
	time.Sleep(100 * time.Millisecond)
	rig.clock.Advance(20 * time.Second)
	close(hookRelease)
	<-hookDone
	<-roundDone

	lines := map[string]pointerRoundLine{}
	for _, line := range log.all(t) {
		if line.sessionID == "m1" && line.kv["agent"] == "a1" && line.number(t, "pointers") == 1 {
			lines["hook"] = line
		} else {
			lines["round"] = line
		}
	}
	if len(lines) != 2 || len(log.all(t)) != 2 {
		t.Fatalf("control: the roster wrote %+v, want the hook's line with its last pointer and the round's line", log.all(t))
	}
	if hook := lines["hook"]; hook.number(t, "sends_ms") != 20000 {
		t.Errorf("the hook's sends_ms is %d, want 20000: Envoy held its send 20 s", hook.number(t, "sends_ms"))
	}
	round := lines["round"]
	if round.number(t, "pointers") != 0 || round.number(t, "round_ms") < 20000 {
		t.Fatalf("control: the round's line is %+v, want no pointer and the 20 s it waited for the lock in round_ms", round)
	}
	if got := round.number(t, "sends_ms"); got != 0 {
		t.Errorf("the round's sends_ms is %d, want 0: it waited on the hook's send lock, not on Envoy, and sent nothing", got)
	}
}

// TestARefusedSendCountsNoPointer fails if a send Envoy refused counts in
// pointers: pointers counts the pointers Envoy took.
// The time the refused send waited counts in sends_ms all the same.
func TestARefusedSendCountsNoPointer(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("m1")
	rig.join("a1")
	rig.say("m1", "one")
	hub := newBudgetEnvoy(rig)
	hub.storeTakes("a1", 3*time.Second)
	rig.roster.cfg.Envoy = hub
	rig.envoy.fails(errEnvoyDown)
	log := &timingLog{}
	rig.roster.cfg.Timing = log.write

	inBubble(t, rig.round)

	if sends := hub.sendsTo("a1"); len(sends) != 1 {
		t.Fatalf("control: a1 got %d sends, want the one Envoy refuses", len(sends))
	}
	line := log.only(t)
	if line.number(t, "pointers") != 0 || line.number(t, "sends_ms") != 3000 {
		t.Errorf("the line of a round whose one send Envoy refused is %+v, want pointers 0 and the 3000 ms it waited", line)
	}
}

// TestARosterWithNoTimingHookMeasuresNothing fails if a roster with no
// Timing hook starts a pointer_round at all: nil must write nothing and
// cost nothing, so no clock is read for a line no one writes.
func TestARosterWithNoTimingHookMeasuresNothing(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	if rig.roster.cfg.Timing != nil {
		t.Fatal("control: the rig's roster has a Timing hook")
	}
	if timing := rig.roster.startPointerRound(); timing != nil {
		t.Errorf("a roster with no Timing hook started the line %+v, want none", timing)
	}
	log := &timingLog{}
	rig.roster.cfg.Timing = log.write
	if rig.roster.startPointerRound() == nil {
		t.Error("control: a roster with a Timing hook started no line")
	}
}
