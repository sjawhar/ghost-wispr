package voice

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/fakeclock"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// TestAWaitingJoinHearsTheFirstMeetingThatBeganAfterIt fails if a join made
// while nothing records is bound to whatever is recording when a round next
// runs. A meeting shorter than one interval, or one that ran while the
// unit's Envoy session was closed, then passes the agent unheard and
// unnamed, and the next meeting's pointers reach it instead, which it never
// joined. The join listens to the first meeting that began after it, also
// when that meeting is already over, and ends with it.
func TestAWaitingJoinHearsTheFirstMeetingThatBeganAfterIt(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.join("agent-1")
	rig.clock.Advance(time.Millisecond)
	rig.record("sess-1")
	line := rig.say("sess-1", "the bridge holds")

	// The whole meeting runs between two rounds.
	rig.end("sess-1")
	rig.record("sess-2")
	rig.say("sess-2", "another meeting")
	rig.round()

	stored := rig.envoy.to("agent-1")
	if len(stored) != 1 {
		t.Fatalf("the agent got %d pointers, want the one last pointer of the meeting it waited for:\n%s", len(stored), pointersOf(stored))
	}
	last := stored[0]
	if last.field("session") != "sess-1" || last.field("ended") != "true" || last.number(t, "since") != 0 || last.number(t, "to_ms") != line || last.number(t, "lines") != 1 {
		t.Errorf("the pointer is %q, ended %q, since %d, to_ms %d, lines %d; want sess-1, true, 0, %d, 1:\n%s",
			last.field("session"), last.field("ended"), last.number(t, "since"), last.number(t, "to_ms"), last.number(t, "lines"), line, last.text)
	}
	if open, err := rig.store.OpenJoinedAgents(); err != nil || len(open) != 0 {
		t.Errorf("the join is still open (%+v, %v); the meeting it listened to has ended", open, err)
	}
	if listed := rig.listed("sess-1"); len(listed) != 1 || listed[0].Agent != "agent-1" {
		t.Errorf("the meeting lists %+v, want the agent that waited for it", listed)
	}
}

// TestAJoinDuringTheNextMeetingIsNotSwallowedByTheOldOne fails if a JOIN
// made while an older meeting's join is still open reports success and adds
// nothing. The agent believes it joined the meeting that records, and hears
// nothing of it ever: its every later JOIN finds the same open row and adds
// no new one.
func TestAJoinDuringTheNextMeetingIsNotSwallowedByTheOldOne(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	line := rig.say("sess-1", "the bridge holds")
	// The end is written and its hook has not reached the roster yet, as
	// after a stop, a crash or an end still on its way.
	rig.endWrite("sess-1")
	rig.record("sess-2")
	next := rig.say("sess-2", "another meeting")

	rig.join("agent-1")

	if bound := rig.openJoin("agent-1"); bound.SessionID != "sess-2" {
		t.Fatalf("the JOIN made during sess-2 listens to %q, want sess-2", bound.SessionID)
	}
	rig.round()
	rig.clock.Advance(time.Minute)
	rig.round()

	stored := rig.envoy.to("agent-1")
	if len(stored) != 2 {
		t.Fatalf("the agent got %d pointers, want the last of sess-1 and the first of sess-2:\n%s", len(stored), pointersOf(stored))
	}
	if stored[0].field("session") != "sess-1" || stored[0].field("ended") != "true" || stored[0].number(t, "to_ms") != line {
		t.Errorf("the first pointer is %q, ended %q, to_ms %d; want sess-1, true, %d:\n%s",
			stored[0].field("session"), stored[0].field("ended"), stored[0].number(t, "to_ms"), line, stored[0].text)
	}
	if stored[1].field("session") != "sess-2" || stored[1].number(t, "to_ms") != next {
		t.Errorf("the second pointer is %q to_ms %d; want sess-2 at %d:\n%s",
			stored[1].field("session"), stored[1].number(t, "to_ms"), next, stored[1].text)
	}
	if listed := rig.listed("sess-2"); len(listed) != 1 || listed[0].Agent != "agent-1" {
		t.Errorf("sess-2 lists %+v, want the agent that joined it", listed)
	}
}

// failingLastCount is the store with one read of a meeting's lines that
// fails, as a busy database does.
type failingLastCount struct {
	JoinedStore
	fail bool
}

func (s *failingLastCount) SegmentsInRange(sessionID string, sinceMs, untilMs int64) ([]transcribe.Segment, error) {
	if s.fail {
		s.fail = false
		return nil, errors.New("the lines could not be read")
	}
	return s.JoinedStore.SegmentsInRange(sessionID, sinceMs, untilMs)
}

// TestAFailedCountOfTheLastLinesLeavesTheEndOwed fails if one failed read
// turns a last pointer into an empty range. The end would write that range
// and clear what the join is owed, and the lines the meeting stored after
// the pointer before it would then reach the agent in no pointer at all:
// nothing counts them again, since the range is fixed once.
func TestAFailedCountOfTheLastLinesLeavesTheEndOwed(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	rig.say("sess-1", "the bridge holds")
	rig.round()
	first := rig.onePointer("agent-1")
	rig.clock.Advance(time.Second)
	last := rig.say("sess-1", "the hinge is cut")
	rig.roster.cfg.Store = &failingLastCount{JoinedStore: rig.rounds, fail: true}

	rig.end("sess-1")
	rig.clock.Advance(time.Minute)
	rig.round()

	stored := rig.envoy.to("agent-1")
	if len(stored) != 2 {
		t.Fatalf("Envoy stored %d pointers, want the first and the last:\n%s", len(stored), pointersOf(stored))
	}
	end := stored[1]
	if end.field("ended") != "true" || end.number(t, "since") != first.number(t, "to_ms") || end.number(t, "to_ms") != last || end.number(t, "lines") != 1 {
		t.Errorf("after a failed read the last pointer is ended %q, since %d, to_ms %d, lines %d; want true, %d, %d, 1:\n%s",
			end.field("ended"), end.number(t, "since"), end.number(t, "to_ms"), end.number(t, "lines"), first.number(t, "to_ms"), last, end.text)
	}
	if owed, err := rig.store.JoinedAgentsOwedAPointer(); err != nil || len(owed) != 0 {
		t.Errorf("the roster still owes %+v (%v) once Envoy stored the last pointer", owed, err)
	}
}

// slowRegistry answers each read took after the round asked for it. The
// reads of one round that run together share that span: the last of them to
// arrive moves the clock once for the group. A roster that reads one after
// another waits alone for the others, finds none, and spends the whole span
// for each agent, which is what a unit with a slow registry measures.
type slowRegistry struct {
	*joinEnvoy
	clock *fakeclock.Clock
	reads int           // the reads one round makes
	took  time.Duration // how long one read takes
	alone time.Duration // how long a read waits for the others before it takes its span by itself

	mu       sync.Mutex
	waiting  int
	group    chan struct{}
	together bool // a group of reads ran at once
}

func (e *slowRegistry) Lookup(ctx context.Context, id string) (envoy.SessionInfo, error) {
	e.mu.Lock()
	if e.group == nil {
		e.group = make(chan struct{})
	}
	group := e.group
	e.waiting++
	whole := e.waiting == e.reads
	if whole {
		e.waiting, e.group, e.together = 0, nil, true
	}
	e.mu.Unlock()
	if whole {
		e.clock.Advance(e.took)
		close(group)
	} else {
		select {
		case <-group:
		case <-time.After(e.alone):
			e.mu.Lock()
			if e.group == group {
				e.waiting--
			}
			e.mu.Unlock()
			e.clock.Advance(e.took)
		}
	}
	return e.joinEnvoy.Lookup(ctx, id)
}

func (e *slowRegistry) ranTogether() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.together
}

// TestASlowRegistryCostsARoundOneReadNotOnePerAgent fails if a round
// reads the registry one agent at a time. R3 gives a stored line 75 s to
// reach an agent; nine agents and a registry that answers in nine seconds
// spend 81 s of that before the first pointer leaves, so a round that reads
// them one after another misses the window on its own.
func TestASlowRegistryCostsARoundOneReadNotOnePerAgent(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	agents := make([]string, 9)
	for i := range agents {
		agents[i] = fmt.Sprintf("agent-%d", i)
		rig.join(agents[i])
	}
	rig.say("sess-1", "the bridge holds")
	began := rig.clock.Now()
	registry := &slowRegistry{joinEnvoy: rig.envoy, clock: rig.clock, reads: len(agents), took: 9 * time.Second, alone: 2 * time.Second}
	rig.roster.cfg.Envoy = registry

	rig.round()

	var longest time.Duration
	for _, agent := range agents {
		if waited := rig.onePointer(agent).at.Sub(began); waited > longest {
			longest = waited
		}
	}
	t.Logf("nine joined agents and a registry that answers in %s: the reads ran together %t, and the longest wait for a pointer was %s",
		registry.took, registry.ranTogether(), longest)
	if !registry.ranTogether() {
		t.Errorf("the round read the registry one agent at a time")
	}
	if longest > 75*time.Second {
		t.Errorf("an agent waited %s for its pointer, want at most the 75 s R3 gives a stored line", longest)
	}
}

// TestAnOwedLastPointerComesBeforeTheNextMeetingsPointer fails if one round
// sends an agent two pointers, or sends them in the order they were made
// rather than the order the meetings ran. An agent has one queue: the last
// pointer of the meeting it listened to reaches it before the first pointer
// of the meeting after, which waits for the next round.
func TestAnOwedLastPointerComesBeforeTheNextMeetingsPointer(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	line := rig.say("sess-1", "the bridge holds")
	rig.envoy.fails(errEnvoyDown)
	rig.end("sess-1")
	rig.envoy.fails(nil)
	rig.record("sess-2")
	rig.join("agent-1")
	next := rig.say("sess-2", "another meeting")

	rig.round()

	stored := rig.envoy.to("agent-1")
	if len(stored) != 1 {
		t.Fatalf("one round stored %d pointers for one agent, want the last pointer of sess-1 alone:\n%s", len(stored), pointersOf(stored))
	}
	if stored[0].field("session") != "sess-1" || stored[0].field("ended") != "true" || stored[0].number(t, "to_ms") != line {
		t.Errorf("the pointer is %q, ended %q, to_ms %d; want sess-1, true, %d:\n%s",
			stored[0].field("session"), stored[0].field("ended"), stored[0].number(t, "to_ms"), line, stored[0].text)
	}

	rig.clock.Advance(time.Minute)
	rig.round()

	stored = rig.envoy.to("agent-1")
	if len(stored) != 2 {
		t.Fatalf("the next round stored %d pointers, want the first pointer of sess-2 too:\n%s", len(stored), pointersOf(stored))
	}
	if stored[1].field("session") != "sess-2" || stored[1].field("ended") != "false" || stored[1].number(t, "to_ms") != next {
		t.Errorf("the next pointer is %q, ended %q, to_ms %d; want sess-2, false, %d:\n%s",
			stored[1].field("session"), stored[1].field("ended"), stored[1].number(t, "to_ms"), next, stored[1].text)
	}
}

// TestALeaveDropsTheLastPointerItIsOwed fails if a meeting's end sends its
// last pointer to an agent that has left since. An agent that left asked to
// go, so it gets no pointer at all (R5), and a last pointer whose first send
// failed is the one pointer that outlives the end that made it.
func TestALeaveDropsTheLastPointerItIsOwed(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	rig.say("sess-1", "the bridge holds")
	rig.envoy.fails(errEnvoyDown)
	rig.end("sess-1")
	rig.envoy.fails(nil)

	rig.leave("agent-1")

	rig.clock.Advance(time.Minute)
	rig.round()

	if stored := rig.envoy.to("agent-1"); len(stored) != 0 {
		t.Errorf("an agent that left got %d pointers, want none:\n%s", len(stored), pointersOf(stored))
	}
	if owed, err := rig.store.JoinedAgentsOwedAPointer(); err != nil || len(owed) != 0 {
		t.Errorf("the roster still owes %+v (%v) after the agent left", owed, err)
	}
}

// failingForget is the store with one write that forgets an owed last
// pointer failing, as a busy database does.
type failingForget struct {
	JoinedStore
	fail bool
}

func (s *failingForget) ForgetOwedPointer(id int64) error {
	if s.fail {
		s.fail = false
		return errors.New("the owed pointer could not be forgotten")
	}
	return s.JoinedStore.ForgetOwedPointer(id)
}

// TestALeaveWhoseDropFailsIsRefusedSoEnvoyBringsItAgain fails if a LEAVE
// whose drop of the owed last pointer fails is reported as delivered. Envoy
// then never brings it again, the pointer stays owed, and the next round
// sends it to an agent that left (R5). Refused, the LEAVE comes again, and a
// LEAVE that comes again is safe: the join is already ended, and the drop
// runs once more.
func TestALeaveWhoseDropFailsIsRefusedSoEnvoyBringsItAgain(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	rig.say("sess-1", "the bridge holds")
	rig.envoy.fails(errEnvoyDown)
	rig.end("sess-1")
	rig.envoy.fails(nil)

	rig.roster.cfg.Store = &failingForget{JoinedStore: rig.rounds, fail: true}
	if err := rig.roster.Leave("agent-1"); err == nil {
		t.Fatal("a LEAVE whose owed pointer could not be forgotten was taken as delivered, so Envoy would never bring it again and the agent would get that pointer")
	}
	rig.roster.cfg.Store = rig.rounds

	// Envoy brings the refused LEAVE again.
	rig.leave("agent-1")
	rig.clock.Advance(time.Minute)
	rig.round()

	if stored := rig.envoy.to("agent-1"); len(stored) != 0 {
		t.Errorf("an agent whose LEAVE came again got %d pointers, want none:\n%s", len(stored), pointersOf(stored))
	}
	if owed, err := rig.store.JoinedAgentsOwedAPointer(); err != nil || len(owed) != 0 {
		t.Errorf("the roster still owes %+v (%v) after the LEAVE came again", owed, err)
	}
}

// failingLeaveStep is the store with one of the three calls a LEAVE makes
// failing once, as a busy database does.
type failingLeaveStep struct {
	JoinedStore
	call string
}

func (s *failingLeaveStep) failOnce(call string) bool {
	if s.call != call {
		return false
	}
	s.call = ""
	return true
}

func (s *failingLeaveStep) LeaveJoinedAgent(agent string, at time.Time) (bool, error) {
	if s.failOnce("leave") {
		return false, errors.New("the leave could not be recorded")
	}
	return s.JoinedStore.LeaveJoinedAgent(agent, at)
}

func (s *failingLeaveStep) JoinedAgentsOwedAPointer() ([]storage.JoinedAgent, error) {
	if s.failOnce("read") {
		return nil, errors.New("the owed pointers could not be read")
	}
	return s.JoinedStore.JoinedAgentsOwedAPointer()
}

func (s *failingLeaveStep) ForgetOwedPointer(id int64) error {
	if s.failOnce("forget") {
		return errors.New("the owed pointer could not be forgotten")
	}
	return s.JoinedStore.ForgetOwedPointer(id)
}

// TestNoPointerReachesAnAgentWhoseLeaveWasRefused fails if a round that runs
// between a refused LEAVE and the time Envoy brings it again sends the agent
// a pointer. The unit refuses a LEAVE when a write of it fails, so that Envoy
// brings it again; the agent has asked to go all the same, and an agent that
// left gets no pointer (R5), live or last. Whichever of the LEAVE's three
// store calls fails, the agent hears nothing, while the agent beside it that
// did not leave still gets its pointer.
func TestNoPointerReachesAnAgentWhoseLeaveWasRefused(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name, call string
		ended      bool
	}{
		{"the leave's write, while the meeting records", "leave", false},
		{"the drop's read, after the meeting ended", "read", true},
		{"the drop's write, after the meeting ended", "forget", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			rig.record("sess-1")
			rig.join("agent-1")
			rig.join("agent-2")
			rig.say("sess-1", "the bridge holds")
			if tc.ended {
				rig.envoy.fails(errEnvoyDown)
				rig.end("sess-1")
				rig.envoy.fails(nil)
			}

			rig.roster.cfg.Store = &failingLeaveStep{JoinedStore: rig.rounds, call: tc.call}
			if err := rig.roster.Leave("agent-1"); err == nil {
				t.Fatalf("a LEAVE whose %s call failed was taken as delivered", tc.call)
			}
			rig.roster.cfg.Store = rig.rounds

			// A round before Envoy brings the LEAVE again.
			rig.clock.Advance(time.Minute)
			if !tc.ended {
				rig.say("sess-1", "the hinge is cut")
			}
			rig.round()
			if stored := rig.envoy.to("agent-1"); len(stored) != 0 {
				t.Errorf("agent-1 asked to leave and got %d pointers before its refused LEAVE came again, want none:\n%s", len(stored), pointersOf(stored))
			}
			if stored := rig.envoy.to("agent-2"); len(stored) == 0 {
				t.Error("agent-2, which never left, got no pointer: the round stopped every agent, not the one that asked to go")
			}

			// Envoy brings it again, and it holds.
			before := len(rig.envoy.to("agent-1"))
			rig.leave("agent-1")
			rig.clock.Advance(time.Minute)
			if !tc.ended {
				rig.say("sess-1", "the gate swings")
			}
			rig.round()
			if stored := rig.envoy.to("agent-1")[before:]; len(stored) != 0 {
				t.Errorf("agent-1 got %d pointers after its LEAVE came again, want none:\n%s", len(stored), pointersOf(stored))
			}
			if owed, err := rig.store.JoinedAgentsOwedAPointer(); err != nil {
				t.Fatal(err)
			} else {
				for _, a := range owed {
					if a.Agent == "agent-1" {
						t.Errorf("the roster still owes agent-1 %+v after its LEAVE came again", a.Owed)
					}
				}
			}
		})
	}
}

// TestAJoinAfterARefusedLeaveHoldsOnlyTheLastPointerItLeft fails if a JOIN
// that comes between a refused LEAVE and the time Envoy brings it again either
// lets the last pointer of the meeting the agent asked to leave go to it, or
// keeps from it the live pointers of the join it asked for. The JOIN is the
// agent's later word for the meeting that records; it says nothing of the
// meeting it left, whose last pointer waits for the LEAVE to hold.
func TestAJoinAfterARefusedLeaveHoldsOnlyTheLastPointerItLeft(t *testing.T) {
	runParallel(t)
	t.Run("the last pointer of the meeting it left stays held", func(t *testing.T) {
		rig := newJoinRig(t, "")
		rig.record("sess-1")
		rig.join("agent-1")
		rig.say("sess-1", "the bridge holds")
		rig.envoy.fails(errEnvoyDown)
		rig.end("sess-1")
		rig.envoy.fails(nil)
		rig.roster.cfg.Store = &failingLeaveStep{JoinedStore: rig.rounds, call: "forget"}
		if err := rig.roster.Leave("agent-1"); err == nil {
			t.Fatal("a LEAVE whose drop failed was taken as delivered")
		}
		rig.roster.cfg.Store = rig.rounds

		rig.clock.Advance(time.Second)
		rig.record("sess-2")
		rig.join("agent-1")
		rig.say("sess-2", "the hinge is cut")
		rig.clock.Advance(time.Minute)
		rig.round()
		var live int
		for _, p := range rig.envoy.to("agent-1") {
			switch {
			case p.field("session") == "sess-1":
				t.Errorf("agent-1 asked to leave sess-1 and, joined again to sess-2, got its pointer:\n%s", p.text)
			case p.field("ended") == "false":
				live++
			}
		}
		if live != 1 {
			t.Errorf("agent-1 got %d live pointers of sess-2, the meeting it joined after the refused LEAVE, want 1:\n%s", live, pointersOf(rig.envoy.to("agent-1")))
		}
	})
	t.Run("the live pointers of the meeting it joined again go", func(t *testing.T) {
		rig := newJoinRig(t, "")
		rig.record("sess-1")
		rig.join("agent-1")
		rig.say("sess-1", "the bridge holds")
		rig.roster.cfg.Store = &failingLeaveStep{JoinedStore: rig.rounds, call: "leave"}
		if err := rig.roster.Leave("agent-1"); err == nil {
			t.Fatal("a LEAVE whose write failed was taken as delivered")
		}
		rig.roster.cfg.Store = rig.rounds

		rig.join("agent-1")
		rig.clock.Advance(time.Minute)
		rig.say("sess-1", "the hinge is cut")
		rig.round()
		if stored := rig.envoy.to("agent-1"); len(stored) != 1 || stored[0].field("session") != "sess-1" {
			t.Errorf("agent-1 joined sess-1 again after its refused LEAVE and got %d pointers, want 1 of sess-1:\n%s", len(stored), pointersOf(stored))
		}
	})
}

// TestARejoinAfterALeaveGetsItsOwnPointerKey fails if the pointer of a join
// made after a leave carries the key of the join before it. Envoy stores one
// message for each idempotency key, so the agent's first pointer of the new
// join would be dropped as a repeat of a pointer it got before it left: same
// agent, same meeting, same newest line, and a range that begins somewhere
// else.
func TestARejoinAfterALeaveGetsItsOwnPointerKey(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	rig.say("sess-1", "the bridge holds")
	rig.clock.Advance(time.Second)
	line := rig.say("sess-1", "the hinge is cut")
	rig.round()
	first := rig.onePointer("agent-1")

	rig.leave("agent-1")
	rig.join("agent-1")
	rig.clock.Advance(time.Minute)
	rig.round()

	stored := rig.envoy.to("agent-1")
	if len(stored) != 2 {
		t.Fatalf("Envoy stored %d pointers, want the one before the leave and the one of the join after it:\n%s", len(stored), pointersOf(stored))
	}
	rejoin := stored[1]
	if rejoin.key == first.key {
		t.Errorf("the pointer of the join after the leave carries the key %q of the join before it", first.key)
	}
	if rejoin.number(t, "since") != 0 || rejoin.number(t, "to_ms") != line {
		t.Errorf("the pointer of the join after the leave is since %d to_ms %d; want 0, %d, the whole meeting so far:\n%s",
			rejoin.number(t, "since"), rejoin.number(t, "to_ms"), line, rejoin.text)
	}
}

// failingCursor is the store with one write of a join's cursor that fails.
type failingCursor struct {
	JoinedStore
	fail bool
}

func (s *failingCursor) NoteJoinedAgentPointer(id, toMs int64) error {
	if s.fail {
		s.fail = false
		return errors.New("the row could not be written")
	}
	return s.JoinedStore.NoteJoinedAgentPointer(id, toMs)
}

// TestAFailedCursorWriteNamesNoLineTwice fails if a pointer Envoy stored is
// forgotten because the write of its cursor failed. The next range would
// start where the one before it did and name its lines again, and an agent
// that reads from the range it is given reads them twice.
func TestAFailedCursorWriteNamesNoLineTwice(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	first := rig.say("sess-1", "the bridge holds")
	rig.roster.cfg.Store = &failingCursor{JoinedStore: rig.rounds, fail: true}

	rig.round()
	rig.clock.Advance(time.Second)
	next := rig.say("sess-1", "the hinge is cut")
	rig.round()

	stored := rig.envoy.to("agent-1")
	if len(stored) != 2 {
		t.Fatalf("Envoy stored %d pointers, want one for each line:\n%s", len(stored), pointersOf(stored))
	}
	if stored[1].number(t, "since") != first || stored[1].number(t, "to_ms") != next || stored[1].number(t, "lines") != 1 {
		t.Errorf("the pointer after the failed write is since %d, to_ms %d, lines %d; want %d, %d, 1: the line the stored pointer named is named again:\n%s",
			stored[1].number(t, "since"), stored[1].number(t, "to_ms"), stored[1].number(t, "lines"), first, next, stored[1].text)
	}
	if open := rig.openJoin("agent-1"); open.SinceMs != next {
		t.Errorf("the row's cursor is %d, want %d: the write that failed was never made again", open.SinceMs, next)
	}
}

// TestNoLivePointerGoesOutAfterTheMeetingEnded fails if a round that began
// while a meeting recorded starts a live pointer of it after a pause or an
// end has stopped it, or if the end's last pointer to an agent whose live
// pointer was on its way names the lines that live pointer named, in its
// range or in its count. The send already under way when the end came cannot
// be called back; the one after it must not start, and the last pointer must
// begin where the live one ended, as every last pointer begins at the to_ms
// of the pointer before it, and count only the lines after it.
func TestNoLivePointerGoesOutAfterTheMeetingEnded(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	rig.join("agent-2")
	rig.say("sess-1", "the bridge holds")
	started, release := rig.envoy.holdNextSend()
	round := make(chan struct{})
	go func() { defer close(round); rig.round() }()

	// The end runs whole while agent-1's live pointer is on its way: no lock
	// is held across that send, so nothing makes the end wait for it.
	rig.awaitSend(started, "the round's first pointer")
	rig.clock.Advance(time.Second)
	rig.say("sess-1", "the hinge is cut")
	rig.endWrite("sess-1")
	rig.roster.SessionEnded(context.Background(), "sess-1")
	close(release)
	<-round
	rig.clock.Advance(time.Minute)
	rig.round()

	for _, p := range rig.envoy.to("agent-2") {
		if p.field("ended") == "false" {
			t.Errorf("agent-2's pointer was sent after the meeting ended, and is a live one:\n%s", p.text)
		}
	}
	for _, agent := range []string{"agent-1", "agent-2"} {
		stored := rig.envoy.to(agent)
		if len(stored) == 0 || stored[len(stored)-1].field("ended") != "true" {
			t.Errorf("%s got %d pointers, the last of them not the meeting's end:\n%s", agent, len(stored), pointersOf(stored))
			continue
		}
		var before int64
		if n := len(stored); n > 1 {
			before = stored[n-2].number(t, "to_ms")
		}
		if since := stored[len(stored)-1].number(t, "since"); since != before {
			t.Errorf("%s's last pointer begins at %d, want %d, the to_ms of the pointer before it: it names lines already named:\n%s", agent, since, before, pointersOf(stored))
		}
		var counted int64
		for _, p := range stored {
			counted += p.number(t, "lines")
		}
		if counted != 2 {
			t.Errorf("%s's pointers count %d lines between them, want 2, the lines the meeting stored: a count names a line twice or misses one:\n%s", agent, counted, pointersOf(stored))
		}
	}
}

// TestALeaveBeforeTheSendStopsThePointer fails if an agent that left after a
// round planned its pointer still gets it. A round plans its pointers, lets
// go of the roster, and sends them one by one; a LEAVE that lands in that
// time ends the row, and an agent that left gets no pointer (R5), live or
// last. The send already on its way when the LEAVE lands cannot be called
// back; the ones after it must not start.
func TestALeaveBeforeTheSendStopsThePointer(t *testing.T) {
	runParallel(t)
	for name, last := range map[string]bool{"a live pointer": false, "a last pointer": true} {
		t.Run(name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			rig.record("sess-1")
			rig.join("agent-1")
			rig.join("agent-2")
			rig.say("sess-1", "the bridge holds")
			if last {
				rig.envoy.fails(errEnvoyDown)
				rig.end("sess-1")
				rig.envoy.fails(nil)
			}
			started, release := rig.envoy.holdNextSend()
			round := make(chan struct{})
			go func() { defer close(round); rig.round() }()

			rig.awaitSend(started, "the round's first pointer, to agent-1")
			rig.leave("agent-2")
			close(release)
			<-round

			if stored := rig.envoy.to("agent-2"); len(stored) != 0 {
				t.Errorf("agent-2 left before its pointer was sent and got %d:\n%s", len(stored), pointersOf(stored))
			}
			if stored := rig.envoy.to("agent-1"); len(stored) != 1 {
				t.Errorf("agent-1 got %d pointers, want the one on its way when agent-2 left:\n%s", len(stored), pointersOf(stored))
			}
		})
	}
}

// TestARefusedLeaveBeforeTheSendStopsThePointer fails if an agent whose LEAVE
// was refused after a round planned its pointer still gets it. The refusal
// leaves the row as the round read it, so the pre-send read of the row lets
// the pointer through; the agent has asked to go all the same, and the hold
// the refusal sets is read again before each send.
func TestARefusedLeaveBeforeTheSendStopsThePointer(t *testing.T) {
	runParallel(t)
	for name, last := range map[string]bool{"a live pointer": false, "a last pointer": true} {
		t.Run(name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			rig.record("sess-1")
			rig.join("agent-1")
			rig.join("agent-2")
			rig.say("sess-1", "the bridge holds")
			call := "leave"
			if last {
				rig.envoy.fails(errEnvoyDown)
				rig.end("sess-1")
				rig.envoy.fails(nil)
				call = "forget"
			}
			started, release := rig.envoy.holdNextSend()
			round := make(chan struct{})
			go func() { defer close(round); rig.round() }()

			rig.awaitSend(started, "the round's first pointer, to agent-1")
			rig.roster.cfg.Store = &failingLeaveStep{JoinedStore: rig.rounds, call: call}
			if err := rig.roster.Leave("agent-2"); err == nil {
				t.Errorf("a LEAVE whose %s call failed was taken as delivered", call)
			}
			rig.roster.cfg.Store = rig.rounds
			close(release)
			<-round

			if stored := rig.envoy.to("agent-2"); len(stored) != 0 {
				t.Errorf("agent-2's LEAVE was refused before its pointer was sent, and it got %d:\n%s", len(stored), pointersOf(stored))
			}
			if stored := rig.envoy.to("agent-1"); len(stored) != 1 {
				t.Errorf("agent-1 got %d pointers, want the one on its way when agent-2's LEAVE was refused:\n%s", len(stored), pointersOf(stored))
			}
		})
	}
}

// unreadableMeeting is the store with one meeting whose row cannot be read.
type unreadableMeeting struct {
	JoinedStore
	sessionID string
}

func (s *unreadableMeeting) GetSession(id string) (storage.Session, error) {
	if id == s.sessionID {
		return storage.Session{}, errors.New("the meeting could not be read")
	}
	return s.JoinedStore.GetSession(id)
}

// TestAJoinBoundToAnotherMeetingGetsNoPointerOfTheOneThatRecords fails if a
// round sends an agent lines of a meeting it never joined. A sweep whose
// read of the old meeting failed leaves the join open and bound to it, and a
// failed end write or a failed bind leave the same row; the pointer would
// then name the meeting that records now and a range that begins at the
// agent's cursor in the old one (R5).
func TestAJoinBoundToAnotherMeetingGetsNoPointerOfTheOneThatRecords(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	rig.say("sess-1", "the bridge holds")
	rig.round()
	rig.onePointer("agent-1")
	rig.clock.Advance(time.Second)
	rig.endWrite("sess-1")
	rig.record("sess-2")
	rig.say("sess-2", "another meeting")
	rig.roster.cfg.Store = &unreadableMeeting{JoinedStore: rig.rounds, sessionID: "sess-1"}

	rig.round()

	if bound := rig.openJoin("agent-1"); bound.SessionID != "sess-1" {
		t.Fatalf("the join is bound to %q, want sess-1: the sweep's failed read must leave the stale row this test is about", bound.SessionID)
	}
	stored := rig.envoy.to("agent-1")
	if len(stored) != 1 {
		t.Fatalf("the agent got %d pointers, want the one of the meeting it joined:\n%s", len(stored), pointersOf(stored))
	}
	if stored[0].field("session") != "sess-1" {
		t.Errorf("the pointer names %q, want sess-1:\n%s", stored[0].field("session"), stored[0].text)
	}
}

// TestAnEndedMeetingLeavesNoOpenJoinBoundToIt fails if a join of a meeting
// that has ended is still open once the end has run. The recorder's manager
// writes the end row before it runs either hook (session.Manager.endSession,
// SetSessionSealedHook), so the sweep reads the meeting ended and needs no
// step of its own for the meeting that is ending: this is the invariant
// behind the roster having no end path for one named meeting.
func TestAnEndedMeetingLeavesNoOpenJoinBoundToIt(t *testing.T) {
	runParallel(t)
	ends := map[string]func(*joinRig, string){
		"the sealed hook, which sends nothing": func(rig *joinRig, id string) { rig.roster.SessionSealed(id) },
		"the end hook, which sends":            func(rig *joinRig, id string) { rig.roster.SessionEnded(context.Background(), id) },
	}
	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			rig.record("sess-1")
			rig.join("agent-1")
			rig.join("agent-2")
			line := rig.say("sess-1", "the bridge holds")
			rig.endWrite("sess-1")
			ended := rig.clock.Now()

			end(rig, "sess-1")

			open, err := rig.store.OpenJoinedAgents()
			if err != nil {
				t.Fatal(err)
			}
			for i := range open {
				if open[i].SessionID == "sess-1" {
					t.Errorf("the join of %s is still open and bound to the meeting that ended", open[i].Agent)
				}
			}
			listed := rig.listed("sess-1")
			if len(listed) != 2 {
				t.Fatalf("the meeting lists %+v, want both agents ended with it", listed)
			}
			for i := range listed {
				if listed[i].LeaveReason != storage.LeaveMeetingEnded || !listed[i].LeftAt.Equal(ended) {
					t.Errorf("%s left at %s for %q; want %s for %q", listed[i].Agent, listed[i].LeftAt, listed[i].LeaveReason, ended, storage.LeaveMeetingEnded)
				}
			}
			for _, agent := range []string{"agent-1", "agent-2"} {
				last := lastPointerFor(t, rig, agent)
				if last.number(t, "to_ms") != line || last.number(t, "lines") != 1 {
					t.Errorf("%s is owed to_ms %d of %d lines; want %d of 1", agent, last.number(t, "to_ms"), last.number(t, "lines"), line)
				}
			}
		})
	}
}

// lastPointerFor is the last pointer agent is owed, whether it waits in the
// store or Envoy has stored it.
func lastPointerFor(t *testing.T, rig *joinRig, agent string) sentPointer {
	t.Helper()
	for _, p := range rig.envoy.to(agent) {
		if p.field("ended") == "true" {
			return p
		}
	}
	owed, err := rig.store.JoinedAgentsOwedAPointer()
	if err != nil {
		t.Fatal(err)
	}
	for i := range owed {
		a := &owed[i]
		if a.Agent != agent || a.Owed == nil {
			continue
		}
		return sentPointer{to: agent, text: fmt.Sprintf("session: %s\nsince: %d\nto_ms: %d\nlines: %d\nended: true\n", a.SessionID, a.Owed.SinceMs, a.Owed.ToMs, a.Owed.Lines)}
	}
	t.Fatalf("%s is owed no last pointer and Envoy stored none for it", agent)
	return sentPointer{}
}

// TestALoopsEndOfAMeetingReachesTheRoster fails if the exchange loop's end
// of a meeting does not reach the roster. The unit's end hook runs
// (*Loop).SessionEnded, and only that call sends a meeting's last pointers
// at its end: every other test of the end calls the roster's SessionEnded
// itself, which would pass with the loop never calling it, and the agents
// would then wait for the next round to hear that the meeting is over.
func TestALoopsEndOfAMeetingReachesTheRoster(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	loop, _, _ := joinLoop(t, rig)
	rig.record("sess-1")
	rig.join("agent-1")
	line := rig.say("sess-1", "the bridge holds")
	rig.endWrite("sess-1")

	loop.l.SessionEnded("sess-1")

	if open, err := rig.store.OpenJoinedAgents(); err != nil || len(open) != 0 {
		t.Errorf("after the loop ended the meeting the store holds %+v open (%v): the loop's end did not reach the roster", open, err)
	}
	stored := rig.envoy.to("agent-1")
	if len(stored) != 1 || stored[0].field("ended") != "true" || stored[0].number(t, "to_ms") != line {
		t.Errorf("after the loop ended the meeting Envoy stored %d pointers, want the meeting's last pointer to %d:\n%s", len(stored), line, pointersOf(stored))
	}
}

// TestALastPointerAfterAFailedEndCountBeginsAtTheCursor fails if a join whose
// meeting has ended is bound again, from 0, after the count of its last
// lines failed once. The failed count leaves the join open and bound, the
// same round's binding step reaches it, and the store refuses to bind a row
// that is bound already; a roster that took the binding as made anyway
// would set the join's cursor to 0 and end it at once, owing a last pointer
// that names the meeting's lines from the start — lines the agent was
// already told of (R3, c-pointer).
func TestALastPointerAfterAFailedEndCountBeginsAtTheCursor(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	// The join waits for a meeting, and binds to the first that begins after
	// it: the binding step finds that same meeting again for it later.
	rig.join("agent-1")
	rig.clock.Advance(time.Millisecond)
	rig.record("sess-1")
	rig.say("sess-1", "the bridge holds")
	rig.round()
	first := rig.onePointer("agent-1")
	rig.clock.Advance(time.Second)
	last := rig.say("sess-1", "the hinge is cut")
	rig.endWrite("sess-1")

	rig.roster.cfg.Store = &failingLastCount{JoinedStore: rig.rounds, fail: true}
	rig.round()
	rig.roster.cfg.Store = rig.rounds
	rig.clock.Advance(time.Minute)
	rig.round()

	stored := rig.envoy.to("agent-1")
	if len(stored) != 2 {
		t.Fatalf("Envoy stored %d pointers, want the first and the meeting's last:\n%s", len(stored), pointersOf(stored))
	}
	end := stored[1]
	if end.field("ended") != "true" || end.field("session") != "sess-1" || end.number(t, "since") != first.number(t, "to_ms") || end.number(t, "to_ms") != last || end.number(t, "lines") != 1 {
		t.Errorf("the last pointer is %q, ended %q, since %d, to_ms %d, lines %d; want sess-1, true, %d, %d, 1: the join was bound again from 0:\n%s",
			end.field("session"), end.field("ended"), end.number(t, "since"), end.number(t, "to_ms"), end.number(t, "lines"), first.number(t, "to_ms"), last, end.text)
	}
}
