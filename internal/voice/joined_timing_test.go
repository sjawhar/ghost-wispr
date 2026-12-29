package voice

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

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
func (p pointerRoundLine) number(t *testing.T, key string) int64 {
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
// voiceTiming writes itself (event, session_id, at), in this order: the
// acceptance step parses them by these names.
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

// TestARoundWritesEachAgentsPointerRoundLine fails if one agent's round does
// not write its pointer_round line where that round ends, with the time it
// waited on Envoy split as the acceptance step reads it: registry_ms the
// registry read, sends_ms the sends, and nothing else in either, since the
// step adds the two and applies R3's 15 s exception to the sum. round_ms is
// the agent's whole round, the store's writes in it.
//
// The controls are the ones R3's exception turns on. A registry read that
// stalls 12 s shows as 12000 in registry_ms; a fast round shows under 15 s
// in all three. A 5 s flight write in the store shows in round_ms and in
// neither Envoy span: counted as a send, it would grant an exception Envoy
// never earned.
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
			rig.round()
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
			if got[0]+got[1] > 15000 {
				t.Errorf("registry_ms plus sends_ms is %d, over R3's 15 s exception, in a round whose Envoy waits were %s", got[0]+got[1], tc.read+tc.store)
			}
			if line.at.Mono < before || line.at.Mono > after {
				t.Errorf("the line's at_mono_ns %d is outside the round's own %d..%d", line.at.Mono, before, after)
			}
		})
	}
}

// TestTheLineIsStampedWhereTheAgentsRoundEnds fails if the pointer_round
// line's stamp is taken where the agent's round begins: the acceptance step
// places the line in the window it judges by that stamp. The send is held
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
// the agent it sends to: the acceptance step judges that last pointer by
// such a line, and with none it would fail a pointer that arrived in time.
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

	rig.roster.SessionEnded(context.Background(), "m1")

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
