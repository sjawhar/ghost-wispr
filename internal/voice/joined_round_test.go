package voice

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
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
// joined. The join listens to the oldest meeting that had not ended when it
// was made, also when that meeting is already over, and ends with it.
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

// TestAWaitingJoinHearsAMeetingWhoseStartThePrerollDatedBack fails if a join
// made while nothing records passes over the meeting the unit claimed after
// it because that meeting's start is dated before the JOIN. The recorder's
// manager dates a session's start back by the audio it kept before the claim
// (session.Manager.recordingStart: 5 s, and up to 300 s while a hold keeps
// the first words), so the binding goes by the meeting's end, not its start.
// The meeting dated back by nothing is the control, with the unit's Envoy
// session open and closed. It breaks if the store's choice goes by
// started_at.
func TestAWaitingJoinHearsAMeetingWhoseStartThePrerollDatedBack(t *testing.T) {
	runParallel(t)
	for _, back := range []time.Duration{0, 5 * time.Second, 300 * time.Second} {
		for _, closed := range []bool{false, true} {
			t.Run(fmt.Sprintf("dated back %s, Envoy session closed %t", back, closed), func(t *testing.T) {
				rig := newJoinRig(t, "")
				rig.join("agent-1")
				rig.clock.Advance(time.Second)
				if closed {
					rig.closeEnvoy()
				}
				if err := rig.store.CreateSession("sess-1", rig.clock.Now().Add(-back)); err != nil {
					t.Fatal(err)
				}
				rig.mu.Lock()
				rig.meeting, rig.phase = "sess-1", PhaseRecording
				rig.mu.Unlock()
				line := rig.say("sess-1", "the bridge holds")
				if closed {
					rig.round()
				}
				rig.end("sess-1")
				rig.clock.Advance(time.Second)
				rig.record("sess-2")
				rig.say("sess-2", "another meeting")
				if closed {
					rig.openEnvoy()
				}
				rig.round()

				if listed := rig.listed("sess-1"); len(listed) != 1 || listed[0].Agent != "agent-1" {
					t.Errorf("sess-1 lists %+v; want agent-1, which joined before the meeting was claimed", listed)
				}
				stored := rig.envoy.to("agent-1")
				if len(stored) != 1 || stored[0].field("session") != "sess-1" || stored[0].field("ended") != "true" || stored[0].number(t, "to_ms") != line {
					t.Errorf("agent-1 got:\n%s\nwant the one last pointer of sess-1, to_ms %d", pointersOf(stored), line)
				}
			})
		}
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

// TestAJoinBindsItsOwnWaitingRowAndNoOther fails if a JOIN made while a
// meeting records leaves the agent's own waiting join unbound, or binds the
// waiting join of any other agent. The JOIN is the agent's own word that it
// is there, so its row listens to the meeting that records from its JOIN;
// another agent's waiting row is the round's to bind, by the registry answer
// that round reads for it. agent-1, which Envoy reports gone with no last
// registration, is what that answer decides: a meeting that began after it
// went away never lists it, and a JOIN of another agent must not bind it
// there. (N-e, and the architect's ruling of 2026-12-29.)
func TestAJoinBindsItsOwnWaitingRowAndNoOther(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.join("agent-1")
	rig.join("agent-2")
	// No round has read either agent. agent-1 has gone away since its JOIN,
	// and Envoy gives no last registration for it.
	rig.envoy.gone("agent-1", time.Time{})
	rig.clock.Advance(time.Second)
	rig.record("sess-1")
	line := rig.say("sess-1", "the bridge holds")

	rig.join("agent-2")

	if bound := rig.openJoin("agent-2"); bound.SessionID != "sess-1" {
		t.Fatalf("the JOIN made while sess-1 records listens to %q, want sess-1", bound.SessionID)
	}
	if other := rig.openJoin("agent-1"); other.SessionID != "" {
		t.Fatalf("the JOIN of agent-2 bound the waiting join of agent-1 to %q; that row waits for the round that reads its agent", other.SessionID)
	}
	rig.clock.Advance(time.Minute)
	rig.round()

	if one := rig.onePointer("agent-2"); one.field("session") != "sess-1" || one.number(t, "to_ms") != line {
		t.Errorf("the pointer of the agent that joined names %q to %d, want sess-1 to %d:\n%s", one.field("session"), one.number(t, "to_ms"), line, one.text)
	}
	for _, listed := range rig.listed("sess-1") { //nolint:gocritic // a short test list
		if listed.Agent == "agent-1" {
			t.Errorf("sess-1, which began after agent-1 went away, lists it (left %s for %q)", listed.LeftAt.Format(time.RFC3339), listed.LeaveReason)
		}
	}
}

// TestAJoinAfterACrashIsNotAbsorbedByTheJoinBeforeIt fails if a JOIN made
// while a meeting records reports success and adds nothing because the
// agent's earlier JOIN is still waiting for a meeting that has ended. A crash
// leaves such a row: the end was written and its hook never reached the
// roster, and no round ran while that meeting was on. The agent would believe
// it joined the meeting that records and hear nothing of it ever, since its
// every later JOIN finds the same waiting row. The JOIN binds that row to the
// meeting it waited for, which ends it, and adds the row of its own meeting.
// (N-e.)
func TestAJoinAfterACrashIsNotAbsorbedByTheJoinBeforeIt(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.join("agent-1")
	rig.clock.Advance(time.Millisecond)
	rig.record("sess-1")
	line := rig.say("sess-1", "the bridge holds")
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
	if stored[0].field("session") != "sess-1" || stored[0].field("ended") != "true" || stored[0].number(t, "to_ms") != line ||
		stored[1].field("session") != "sess-2" || stored[1].number(t, "to_ms") != next {
		t.Errorf("the agent got:\n%swant the last pointer of sess-1 to %d, then the live pointer of sess-2 to %d", pointersOf(stored), line, next)
	}
	for _, meeting := range []string{"sess-1", "sess-2"} {
		if listed := rig.listed(meeting); len(listed) != 1 || listed[0].Agent != "agent-1" {
			t.Errorf("%s lists %+v, want the agent that joined it", meeting, listed)
		}
	}
}

// failingBind is the store with the bind of one join failing, as a busy
// database makes it, and a record of whether that bind was tried at all.
type failingBind struct {
	JoinedStore
	id    int64
	tried atomic.Bool
}

func (s *failingBind) BindJoinedAgent(id int64, sessionID string) (bool, error) {
	if id != s.id {
		return s.JoinedStore.BindJoinedAgent(id, sessionID)
	}
	s.tried.Store(true)
	return false, errors.New("the join could not be bound to its meeting")
}

// TestAJoinWhoseOwnBindIsNotWrittenIsRefused fails if a JOIN reports success
// while the write that binds the agent's own waiting row failed. The row
// stays waiting, the JOIN adds none beside it, and the agent hears nothing of
// the meeting it joined; refused, the JOIN comes from Envoy again. The
// control is the same failure on another agent's waiting row: a JOIN binds no
// row but its own, so that write is never made and the JOIN goes through.
// (Note 2 of the plan review.)
func TestAJoinWhoseOwnBindIsNotWrittenIsRefused(t *testing.T) {
	runParallel(t)
	for _, own := range []bool{true, false} {
		name := "the bind of the joining agent's own waiting join fails"
		if !own {
			name = "control: the bind that fails is another agent's"
		}
		t.Run(name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			rig.join("agent-1")
			rig.join("agent-2")
			rig.clock.Advance(time.Second)
			rig.record("sess-1")
			rig.say("sess-1", "the bridge holds")
			failing := rig.openJoin("agent-1").ID
			if !own {
				failing = rig.openJoin("agent-2").ID
			}
			store := &failingBind{JoinedStore: rig.rounds, id: failing}
			rig.roster.cfg.Store = store

			err := rig.roster.Join(context.Background(), "agent-1", storage.MessageOrder{})
			rig.roster.cfg.Store = rig.rounds

			if own {
				if err == nil {
					t.Fatal("the JOIN reported success while the write that binds its own waiting join failed; Envoy sends a refused JOIN again")
				}
				if !store.tried.Load() {
					t.Fatal("control: the bind of the joining agent's own row was never written, so the failure hit another call")
				}
				return
			}
			if err != nil {
				t.Fatalf("the JOIN was refused by another agent's failed bind: %v", err)
			}
			if store.tried.Load() {
				t.Error("the JOIN wrote the bind of another agent's waiting join; only its own row is its to bind")
			}
			if bound := rig.openJoin("agent-1"); bound.SessionID != "sess-1" {
				t.Errorf("the JOIN listens to %q, want sess-1", bound.SessionID)
			}
		})
	}
}

// failingStep is the store with one of its calls failing, as a busy database
// does: the call it names fails the next times it is made, once when times
// is 0, and then goes through. A JOIN, a LEAVE, a round and a meeting's end
// each make some of these calls, so one fake serves every test that fails a
// step of them.
type failingStep struct {
	JoinedStore
	mu    sync.Mutex
	call  string
	times int
}

// failingCalls are the calls a failingStep can fail, with what it says.
var failingCalls = map[string]string{
	"lines":  "the lines could not be read",
	"forget": "the owed pointer could not be forgotten",
	"cursor": "the pointer Envoy holds could not be recorded",
	"flight": "the pointer could not be written before its send",
	"leave":  "the leave could not be recorded",
	"join":   "the join could not be recorded",
	"order":  "the order of the agent's joins could not be read",
	"read":   "the owed pointers could not be read",
	"open":   "the open joins could not be read",
	"bind":   "the join could not be bound to its meeting",
	"end":    "the end of the join could not be recorded",
}

// fails is the error call makes now, nil when it goes through.
func (s *failingStep) fails(call string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.call != call {
		return nil
	}
	if s.times > 1 {
		s.times--
	} else {
		s.call, s.times = "", 0
	}
	return errors.New(failingCalls[call])
}

// arm makes the next call of call fail, and only that one; with "", no
// call fails. A test that must fail a call while a round's sends run sets
// the step as the store before the round starts and arms it here, since
// those sends read the store field.
func (s *failingStep) arm(call string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.call, s.times = call, 0
}

// spent reports whether every failure it was set to make has been made.
func (s *failingStep) spent() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.call == ""
}

func (s *failingStep) SegmentsInRange(sessionID string, sinceMs, untilMs int64) ([]transcribe.Segment, error) {
	if err := s.fails("lines"); err != nil {
		return nil, err
	}
	return s.JoinedStore.SegmentsInRange(sessionID, sinceMs, untilMs)
}

func (s *failingStep) ForgetOwedPointer(id int64) error {
	if err := s.fails("forget"); err != nil {
		return err
	}
	return s.JoinedStore.ForgetOwedPointer(id)
}

func (s *failingStep) LandJoinedAgentPointer(id int64, sessionID string, sinceMs, toMs int64) (bool, error) {
	if err := s.fails("cursor"); err != nil {
		return false, err
	}
	return s.JoinedStore.LandJoinedAgentPointer(id, sessionID, sinceMs, toMs)
}

func (s *failingStep) StoreJoinedAgentFlight(id int64, sessionID string, flight storage.PointerFlight) (bool, error) {
	if err := s.fails("flight"); err != nil {
		return false, err
	}
	return s.JoinedStore.StoreJoinedAgentFlight(id, sessionID, flight)
}

// agentWork is what a round would send to agent now, planned as planAgent
// plans it: the flight each of its joins still owes, and the pointer behind
// it.
func (r *joinRig) agentWork(agent string) []pointer {
	r.t.Helper()
	upTo := r.roster.rangeCap()
	r.roster.mu.Lock()
	defer r.roster.mu.Unlock()
	_, live := r.roster.meetingNowLocked()
	return r.roster.agentWorkLocked(agent, live, upTo)
}

func (s *failingStep) LeaveJoinedAgent(agent string, at time.Time, order storage.MessageOrder) (bool, error) {
	if err := s.fails("leave"); err != nil {
		return false, err
	}
	return s.JoinedStore.LeaveJoinedAgent(agent, at, order)
}

func (s *failingStep) AddJoinedAgent(agent, title, sessionID string, at time.Time, order storage.MessageOrder) (bool, error) {
	if err := s.fails("join"); err != nil {
		return false, err
	}
	return s.JoinedStore.AddJoinedAgent(agent, title, sessionID, at, order)
}

// AddJoinedAgentBeside is the JOIN's write past a meeting's end, so it fails
// at the same step as AddJoinedAgent; the embedded store would serve it
// otherwise, and such a JOIN would never fail here.
func (s *failingStep) AddJoinedAgentBeside(agent, title, beside string, at time.Time, order storage.MessageOrder) (bool, error) {
	if err := s.fails("join"); err != nil {
		return false, err
	}
	return s.JoinedStore.AddJoinedAgentBeside(agent, title, beside, at, order)
}

func (s *failingStep) JoinOrderOf(agent string) (storage.MessageOrder, error) {
	if err := s.fails("order"); err != nil {
		return storage.MessageOrder{}, err
	}
	return s.JoinedStore.JoinOrderOf(agent)
}

func (s *failingStep) JoinedAgentsOwedAPointer() ([]storage.JoinedAgent, error) {
	if err := s.fails("read"); err != nil {
		return nil, err
	}
	return s.JoinedStore.JoinedAgentsOwedAPointer()
}

func (s *failingStep) OpenJoinedAgents() ([]storage.JoinedAgent, error) {
	if err := s.fails("open"); err != nil {
		return nil, err
	}
	return s.JoinedStore.OpenJoinedAgents()
}

func (s *failingStep) BindJoinedAgent(id int64, sessionID string) (bool, error) {
	if err := s.fails("bind"); err != nil {
		return false, err
	}
	return s.JoinedStore.BindJoinedAgent(id, sessionID)
}

func (s *failingStep) EndJoinedAgent(id int64, at time.Time, reason string, owed *storage.OwedPointer) error {
	if err := s.fails("end"); err != nil {
		return err
	}
	return s.JoinedStore.EndJoinedAgent(id, at, reason, owed)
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
	rig.roster.cfg.Store = &failingStep{JoinedStore: rig.rounds, call: "lines"}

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
// reads the registry one agent at a time. R3 gives a stored line 90 s to
// reach an agent; ten agents and a registry that answers in ten seconds
// spend 100 s before the last agent's pointer leaves, so a round that reads
// them one after another misses the window on its own.
func TestASlowRegistryCostsARoundOneReadNotOnePerAgent(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	agents := make([]string, 10)
	for i := range agents {
		agents[i] = fmt.Sprintf("agent-%d", i)
		rig.join(agents[i])
	}
	rig.say("sess-1", "the bridge holds")
	began := rig.clock.Now()
	registry := &slowRegistry{joinEnvoy: rig.envoy, clock: rig.clock, reads: len(agents), took: 10 * time.Second, alone: 2 * time.Second}
	rig.roster.cfg.Envoy = registry

	rig.round()

	var longest time.Duration
	for _, agent := range agents {
		if waited := rig.onePointer(agent).at.Sub(began); waited > longest {
			longest = waited
		}
	}
	t.Logf("%d joined agents and a registry that answers in %s: the reads ran together %t, and the longest wait for a pointer was %s",
		len(agents), registry.took, registry.ranTogether(), longest)
	if !registry.ranTogether() {
		t.Errorf("the round read the registry one agent at a time")
	}
	if longest > 90*time.Second {
		t.Errorf("an agent waited %s for its pointer, want at most the 90 s R3 gives a stored line", longest)
	}
}

// TestAnOwedLastPointerAndTheNextMeetingsPointerGoInOneRound fails if a
// round that sends an agent the last pointer it is owed holds back the
// first pointer of the meeting it listens to now, or sends the two in the
// order they were made rather than the order the meetings ran. The agent
// hears the end of the meeting it listened to first; a line of the next
// meeting that waited a round behind it would be named up to two intervals
// after it was stored, past the 90 s R3 gives it. It breaks if Round skips
// an agent that is owed a last pointer (joinedAgentsLocked), and if
// agentWorkLocked puts the live pointer first.
func TestAnOwedLastPointerAndTheNextMeetingsPointerGoInOneRound(t *testing.T) {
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
	if len(stored) != 2 {
		t.Fatalf("one round stored %d pointers for agent-1, want the last pointer of sess-1 and then the first of sess-2:\n%s", len(stored), pointersOf(stored))
	}
	if stored[0].field("session") != "sess-1" || stored[0].field("ended") != "true" || stored[0].number(t, "to_ms") != line {
		t.Errorf("the first pointer is %q, ended %q, to_ms %d; want sess-1, true, %d:\n%s",
			stored[0].field("session"), stored[0].field("ended"), stored[0].number(t, "to_ms"), line, stored[0].text)
	}
	if stored[1].field("session") != "sess-2" || stored[1].field("ended") != "false" || stored[1].number(t, "to_ms") != next {
		t.Errorf("the second pointer is %q, ended %q, to_ms %d; want sess-2, false, %d:\n%s",
			stored[1].field("session"), stored[1].field("ended"), stored[1].number(t, "to_ms"), next, stored[1].text)
	}
}

// refusingEnded is Envoy refusing every last pointer while refusing is set,
// and storing every other pointer.
type refusingEnded struct {
	*joinEnvoy
	refusing atomic.Bool
}

func (e *refusingEnded) Send(ctx context.Context, request *envoy.SendRequest) (envoy.SendResult, error) {
	if e.refusing.Load() && strings.Contains(request.Message, "\nended: true\n") {
		e.mu.Lock()
		e.sends = append(e.sends, sentPointer{to: request.Target, key: request.IdempotencyKey, text: request.Message})
		e.mu.Unlock()
		return envoy.SendResult{}, errEnvoyDown
	}
	return e.joinEnvoy.Send(ctx, request)
}

// TestAnAgentsNextPointerWaitsForTheLastPointerBeforeIt fails if a round
// sends an agent the first pointer of a meeting while the last pointer of
// the meeting before it did not reach Envoy, or if that failure holds back
// another agent's pointer. An agent must not hear the next meeting before
// the end of the one it listened to; the two go in the next round, in that
// order. agent-2, which is owed nothing, is the control. It breaks if
// sendAgent goes on past a failed send.
func TestAnAgentsNextPointerWaitsForTheLastPointerBeforeIt(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	refusing := &refusingEnded{joinEnvoy: rig.envoy}
	refusing.refusing.Store(true)
	rig.roster.cfg.Envoy = refusing
	rig.record("sess-1")
	rig.join("agent-1")
	rig.say("sess-1", "the bridge holds")
	rig.end("sess-1")
	rig.record("sess-2")
	rig.join("agent-1")
	rig.join("agent-2")
	rig.say("sess-2", "another meeting")
	before := rig.envoy.tries("agent-1")

	rig.round()

	if tries := rig.envoy.tries("agent-1") - before; tries != 1 {
		t.Errorf("the round tried %d sends to agent-1, want its last pointer alone, which Envoy refused", tries)
	}
	if stored := rig.envoy.to("agent-1"); len(stored) != 0 {
		t.Errorf("Envoy stored %d pointers for agent-1 while its last pointer was refused, want none:\n%s", len(stored), pointersOf(stored))
	}
	if stored := rig.envoy.to("agent-2"); len(stored) != 1 || stored[0].field("session") != "sess-2" {
		t.Errorf("control: agent-2, owed nothing, got %d pointers; want the one of sess-2:\n%s", len(stored), pointersOf(stored))
	}

	refusing.refusing.Store(false)
	rig.clock.Advance(time.Minute)
	rig.round()

	stored := rig.envoy.to("agent-1")
	if len(stored) != 2 || stored[0].field("session") != "sess-1" || stored[0].field("ended") != "true" || stored[1].field("session") != "sess-2" {
		t.Errorf("once Envoy took the last pointer agent-1 got:\n%s\nwant the last pointer of sess-1, then the pointer of sess-2", pointersOf(stored))
	}
}

// TestALastPointerSentMeanwhileHoldsBackNoPointerBehindIt fails if an
// agent's queue in a round stops at a last pointer the end hook's own send
// placed after the round planned it: the agent's live pointer of the next
// meeting then waits a whole round, and its line can pass the 90 s R3 gives
// it. The end hook's send lands between a round's plan and its sends only
// in the moment Round leaves between them, so the test calls the two apart
// and lands the send there. The run where nothing is sent meanwhile is the
// control, where the round sends both pointers. It breaks if sendAgent stops
// at a last pointer its join is no longer owed (flyPointer's skip).
func TestALastPointerSentMeanwhileHoldsBackNoPointerBehindIt(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name      string
		meanwhile bool
	}{
		{"control: nothing is sent meanwhile", false},
		{"the end hook sends the last pointer meanwhile", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			rig.record("sess-1")
			rig.join("agent-1")
			last := rig.say("sess-1", "the bridge holds")
			rig.clock.Advance(time.Second)
			rig.endWrite("sess-1")
			rig.seal("sess-1")
			rig.clock.Advance(time.Second)
			rig.record("sess-2")
			rig.join("agent-1")
			next := rig.say("sess-2", "another meeting")
			rig.clock.Advance(time.Second)

			items := rig.agentWork("agent-1")
			if len(items) != 2 {
				t.Fatalf("control: the round planned %d pointers, want the last pointer of sess-1 and the live one of sess-2", len(items))
			}
			if tc.meanwhile {
				rig.roster.SessionEnded(context.Background(), "sess-1")
			}
			before := len(rig.envoy.to("agent-1"))
			rig.roster.sendAgent(context.Background(), "agent-1", items, nil)

			stored := rig.envoy.to("agent-1")
			want := 2
			if tc.meanwhile {
				want = 1
			}
			if sent := len(stored) - before; sent != want {
				t.Errorf("the round sent %d pointers to agent-1, want %d: the live pointer of sess-2 must not wait a round behind a last pointer already sent", sent, want)
			}
			// In both runs, whoever sent them, agent-1 hears the end of sess-1
			// and then sess-2.
			if len(stored) != 2 || stored[0].field("session") != "sess-1" || stored[0].field("ended") != "true" || stored[0].number(t, "to_ms") != last ||
				stored[1].field("session") != "sess-2" || stored[1].field("ended") != "false" || stored[1].number(t, "to_ms") != next {
				t.Errorf("agent-1 got:\n%s\nwant the last pointer of sess-1 to %d, then the live pointer of sess-2 to %d", pointersOf(stored), last, next)
			}
		})
	}
}

// meetingEnvoy is Envoy holding each send until all the round's sends are
// under way at once, and counting how many are under way at once, in all
// and for one agent. sends is the round's true count, an agent owed two
// pointers counted twice, so a round that sends one agent's pointers
// together releases the hold only with both of them under way, and the
// overlap is counted. A round that sends them one after another never gets
// there: the first send to wait out bound lets every send go, and the ones
// after it do not wait. A round that sends one agent after another never
// has two under way.
type meetingEnvoy struct {
	*joinEnvoy
	sends int
	bound time.Duration

	mu       sync.Mutex
	under    int
	most     int
	perAgent map[string]int
	mostOne  int
	met      chan struct{}
	wasMet   bool
}

func (e *meetingEnvoy) Send(ctx context.Context, request *envoy.SendRequest) (envoy.SendResult, error) {
	e.mu.Lock()
	e.under++
	e.perAgent[request.Target]++
	e.most = max(e.most, e.under)
	e.mostOne = max(e.mostOne, e.perAgent[request.Target])
	if e.under == e.sends {
		e.letGoLocked()
	}
	met := e.met
	e.mu.Unlock()
	select {
	case <-met:
	case <-time.After(e.bound):
		e.mu.Lock()
		e.letGoLocked()
		e.mu.Unlock()
	}
	result, err := e.joinEnvoy.Send(ctx, request)
	e.mu.Lock()
	e.under--
	e.perAgent[request.Target]--
	e.mu.Unlock()
	return result, err
}

// letGoLocked lets every held send go, once.
func (e *meetingEnvoy) letGoLocked() {
	if !e.wasMet {
		close(e.met)
		e.wasMet = true
	}
}

// TestARoundSendsToItsAgentsTogether fails if a round sends to its agents
// one after another, or sends one agent two pointers at once. No agent
// waits for the sends of another (agentRoundWait), and sends made one after
// another share one agent's wait among every agent of the round: nine sends
// Envoy takes eleven seconds each to store put the ninth pointer 99 s after
// its line, past the 90 s R3 gives it. One agent's pointers go one after
// another, the last pointer it is owed first. It breaks if Round runs its
// agents' rounds in turn (roundOf), and if sendAgent runs one agent's sends
// together.
func TestARoundSendsToItsAgentsTogether(t *testing.T) {
	runParallel(t)
	const agents = 9
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-0")
	rig.say("sess-1", "the bridge holds")
	rig.envoy.fails(errEnvoyDown)
	rig.end("sess-1")
	rig.envoy.fails(nil)
	rig.record("sess-2")
	for i := range agents {
		rig.join(fmt.Sprintf("agent-%d", i))
	}
	rig.say("sess-2", "another meeting")
	// agent-0 is owed the last pointer of sess-1 beside its pointer of
	// sess-2: the round makes one send more than it has agents.
	together := &meetingEnvoy{joinEnvoy: rig.envoy, sends: agents + 1, bound: 5 * time.Second, perAgent: map[string]int{}, met: make(chan struct{})}
	rig.roster.cfg.Envoy = together

	rig.round()

	together.mu.Lock()
	most, mostOne := together.most, together.mostOne
	together.mu.Unlock()
	if most != agents {
		t.Errorf("at most %d sends were under way at once, want %d, one for each agent of the round", most, agents)
	}
	if mostOne != 1 {
		t.Errorf("one agent had %d sends under way at once, want 1: its pointers go one after another", mostOne)
	}
	for i := range agents {
		agent := fmt.Sprintf("agent-%d", i)
		stored := rig.envoy.to(agent)
		want := 1
		if i == 0 {
			want = 2
		}
		if len(stored) != want {
			t.Errorf("%s got %d pointers, want %d:\n%s", agent, len(stored), want, pointersOf(stored))
			continue
		}
		if i == 0 && (stored[0].field("ended") != "true" || stored[1].field("session") != "sess-2") {
			t.Errorf("agent-0 got:\n%s\nwant the last pointer of sess-1, then the pointer of sess-2", pointersOf(stored))
		}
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

	rig.roster.cfg.Store = &failingStep{JoinedStore: rig.rounds, call: "forget"}
	if err := rig.roster.Leave("agent-1", storage.MessageOrder{}); err == nil {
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

			rig.roster.cfg.Store = &failingStep{JoinedStore: rig.rounds, call: tc.call}
			if err := rig.roster.Leave("agent-1", storage.MessageOrder{}); err == nil {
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
	rig.roster.cfg.Store = &failingStep{JoinedStore: rig.rounds, call: "cursor"}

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

// oweLastPointer leaves agent owed the last pointer of meeting id, so a
// round's first pointer to it is that one and its live pointer comes after:
// it joins the meeting, a line is stored, and the meeting ends while Envoy
// refuses the send.
func (r *joinRig) oweLastPointer(agent, id string) {
	r.t.Helper()
	r.record(id)
	r.join(agent)
	r.say(id, "an earlier meeting")
	r.envoy.fails(errEnvoyDown)
	r.end(id)
	r.envoy.fails(nil)
}

// TestNoLivePointerGoesOutAfterTheMeetingEnded fails if a round that began
// while a meeting recorded starts a live pointer of it after a pause or an
// end has stopped it, or if the end's last pointer to an agent whose live
// pointer was on its way names the lines that live pointer named, in its
// range or in its count. A round sends to its agents together and to one
// agent in turn, so agent-2's live pointer waits behind the last pointer it
// is owed of an earlier meeting, and both agents' first sends are held. The
// send already under way when the end came cannot be called back; the one
// after it must not start, and the last pointer must begin where the live
// one ended, as every last pointer begins at the to_ms of the pointer before
// it, and count only the lines after it. Each agent's last pointer goes from
// the end hook itself: a live pointer that landed before the hook's sender
// reached it holds nothing behind it, so the round after the end sends
// nothing of the meeting.
func TestNoLivePointerGoesOutAfterTheMeetingEnded(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.oweLastPointer("agent-2", "sess-0")
	rig.record("sess-1")
	rig.join("agent-1")
	rig.join("agent-2")
	rig.say("sess-1", "the bridge holds")
	first, letFirst := rig.envoy.holdNextSendTo("agent-1")
	second, letSecond := rig.envoy.holdNextSendTo("agent-2")
	round := make(chan struct{})
	go func() { defer close(round); rig.round() }()

	// The end's writes run whole while agent-1's live pointer and agent-2's
	// last pointer of sess-0 are on their way: no lock is held across a
	// send, so nothing makes them wait. The end's own sends do wait, since
	// an agent has one sender at a time and the flight on its row is the one
	// record of the pointer out (B3), so the hook runs here as the unit runs
	// it: background work of the recorder's manager
	// (session.Manager.SetSessionEndedHook).
	rig.awaitSend(first, "agent-1's live pointer")
	rig.awaitSend(second, "agent-2's last pointer of sess-0")
	rig.clock.Advance(time.Second)
	rig.say("sess-1", "the hinge is cut")
	rig.endWrite("sess-1")
	ended := make(chan struct{})
	go func() { defer close(ended); rig.roster.SessionEnded(context.Background(), "sess-1") }()
	rig.awaitOwed("agent-1")
	close(letFirst)
	close(letSecond)
	<-round
	<-ended
	agents := []string{"agent-1", "agent-2"}
	tried, stored := map[string]int{}, map[string]int{}
	for _, agent := range agents {
		tried[agent], stored[agent] = len(rig.envoy.attempts(agent)), len(rig.envoy.to(agent))
	}
	rig.clock.Advance(time.Minute)
	rig.round()

	for _, agent := range agents {
		for _, p := range rig.envoy.attempts(agent)[tried[agent]:] {
			if p.field("session") == "sess-1" {
				t.Errorf("the round after the end sent %s a pointer of sess-1; want its last pointer from the end hook and nothing of sess-1 after it:\n%s", agent, p.text)
			}
		}
		sent := rig.envoy.to(agent)
		var all, byHook []sentPointer
		for i, p := range sent {
			if p.field("session") != "sess-1" {
				continue
			}
			all = append(all, p)
			if i < stored[agent] {
				byHook = append(byHook, p)
			}
		}
		if agent == "agent-2" {
			for _, p := range all {
				if p.field("ended") == "false" {
					t.Errorf("agent-2's live pointer was sent after the meeting ended:\n%s", p.text)
				}
			}
		}
		if len(byHook) == 0 || byHook[len(byHook)-1].field("ended") != "true" {
			t.Errorf("once the end hook returned, %s had %d pointers of sess-1, the last of them not the meeting's end; want its last pointer sent by the end hook:\n%s", agent, len(byHook), pointersOf(all))
			continue
		}
		var before int64
		if n := len(byHook); n > 1 {
			before = byHook[n-2].number(t, "to_ms")
		}
		if since := byHook[len(byHook)-1].number(t, "since"); since != before {
			t.Errorf("%s's last pointer begins at %d, want %d, the to_ms of the pointer before it: it names lines already named:\n%s", agent, since, before, pointersOf(byHook))
		}
		var counted int64
		for _, p := range all {
			counted += p.number(t, "lines")
		}
		if counted != 2 {
			t.Errorf("%s's pointers of sess-1 count %d lines between them, want 2, the lines the meeting stored: a count names a line twice or misses one:\n%s", agent, counted, pointersOf(all))
		}
	}
	if live := rig.envoy.to("agent-1"); len(live) == 0 || live[0].field("ended") != "false" {
		t.Errorf("control: agent-1's first pointer is not the live one that was on its way:\n%s", pointersOf(live))
	}
}

// heldSecondPointer is a round whose sends to agent-2 begin with a last
// pointer of sess-0 that is held on its way, with agent-2's pointer of
// sess-1 behind it: live, or, with last, the last pointer of sess-1, whose
// end Envoy refused. agent-1 is joined to sess-1 and owed nothing of
// sess-0. A round sends to its agents together, so agent-1's first send is
// held too, and nothing of the round runs while the test acts. It returns
// once both sends are held, with what lets both go and what ends when the
// round does.
func (r *joinRig) heldSecondPointer(last bool) (release, round chan struct{}) {
	r.t.Helper()
	r.oweLastPointer("agent-2", "sess-0")
	r.record("sess-1")
	r.join("agent-1")
	r.join("agent-2")
	r.say("sess-1", "the bridge holds")
	if last {
		r.envoy.fails(errEnvoyDown)
		r.end("sess-1")
		r.envoy.fails(nil)
	}
	started, second := r.envoy.holdNextSendTo("agent-2")
	startedFirst, first := r.envoy.holdNextSendTo("agent-1")
	round = make(chan struct{})
	go func() { defer close(round); r.round() }()
	r.awaitSend(started, "agent-2's last pointer of sess-0")
	r.awaitSend(startedFirst, "agent-1's pointer of sess-1")
	release = make(chan struct{})
	go func() { <-release; close(first); close(second) }()
	return release, round
}

// secondPointerStopped fails the test unless agent-2 got only the pointer
// that was on its way, the last pointer of sess-0, and agent-1, the
// control, got its pointer of sess-1.
func (r *joinRig) secondPointerStopped(why string) {
	r.t.Helper()
	if stored := r.envoy.to("agent-2"); len(stored) != 1 || stored[0].field("session") != "sess-0" {
		r.t.Errorf("%s before its pointer of sess-1 was sent; agent-2 got:\n%s\nwant only the last pointer of sess-0, which was on its way", why, pointersOf(stored))
	}
	if stored := r.envoy.to("agent-1"); len(stored) != 1 || stored[0].field("session") != "sess-1" {
		r.t.Errorf("control: agent-1 got:\n%s\nwant its one pointer of sess-1", pointersOf(stored))
	}
}

// TestALeaveBeforeTheSendStopsThePointer fails if an agent that left after a
// round planned its pointer still gets it. A round plans its pointers, lets
// go of the roster, and sends each agent's in turn; a LEAVE that lands in
// that time ends the row, and an agent that left gets no pointer (R5), live
// or last. The send already on its way when the LEAVE lands cannot be called
// back; the ones after it must not start.
func TestALeaveBeforeTheSendStopsThePointer(t *testing.T) {
	runParallel(t)
	for name, last := range map[string]bool{"a live pointer": false, "a last pointer": true} {
		t.Run(name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			release, round := rig.heldSecondPointer(last)
			rig.leave("agent-2")
			close(release)
			<-round

			rig.secondPointerStopped("agent-2 left")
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
			// agent-1's sends run while agent-2's first send is held, and
			// they read the store, so the failing store is set first.
			step := &failingStep{JoinedStore: rig.rounds}
			rig.roster.cfg.Store = step
			release, round := rig.heldSecondPointer(last)
			call := "leave"
			if last {
				call = "forget"
			}
			step.arm(call)
			if err := rig.roster.Leave("agent-2", storage.MessageOrder{}); err == nil {
				t.Errorf("a LEAVE whose %s call failed was taken as delivered", call)
			}
			step.arm("")
			close(release)
			<-round

			rig.secondPointerStopped("agent-2's LEAVE was refused")
		})
	}
}

// leaveAtMeetingRead is the store that, once armed, lands agent's LEAVE at
// the first read of meeting the roster makes with its lock free. A sender
// reads the meeting for a last pointer's text (meetingDeleted). The store
// also tells whether the pointer's flight was written before the LEAVE.
type leaveAtMeetingRead struct {
	JoinedStore
	roster         *JoinedAgents
	meeting, agent string
	armed          atomic.Bool
	flight         atomic.Bool // the last pointer's flight is written
	landed         atomic.Bool // the LEAVE landed
	afterFlight    atomic.Bool // it landed after that flight was written
	err            error
}

func (s *leaveAtMeetingRead) StoreJoinedAgentFlight(id int64, sessionID string, f storage.PointerFlight) (bool, error) {
	stored, err := s.JoinedStore.StoreJoinedAgentFlight(id, sessionID, f)
	if stored && err == nil && f.Ended && sessionID == s.meeting {
		s.flight.Store(true)
	}
	return stored, err
}

func (s *leaveAtMeetingRead) GetSession(id string) (storage.Session, error) {
	if id == s.meeting && s.armed.Load() && s.roster.mu.TryLock() {
		s.roster.mu.Unlock()
		if s.armed.CompareAndSwap(true, false) {
			s.err = s.roster.Leave(s.agent, storage.MessageOrder{})
			s.landed.Store(true)
			s.afterFlight.Store(s.flight.Load())
		}
	}
	return s.JoinedStore.GetSession(id)
}

// TestALeaveDuringTheMeetingReadOfALastPointerStopsIt fails if a sender
// reads the meeting for a last pointer's text (meetingDeleted) after it
// writes the pointer's flight. A flight written before a LEAVE is on its
// way, and the LEAVE cannot call it back; so nothing that can wait may
// stand between the write and the send, and a store read can wait (on the
// unit, up to the store's busy timeout). With the read first, a LEAVE that
// lands during it finds no pointer on its way and drops it (R5). The run
// with no LEAVE is the control: the agent gets its last pointer.
func TestALeaveDuringTheMeetingReadOfALastPointerStopsIt(t *testing.T) {
	runParallel(t)
	for _, leave := range []bool{true, false} {
		name := "the LEAVE lands at the read"
		if !leave {
			name = "control: no LEAVE"
		}
		t.Run(name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			rig.record("sess-1")
			rig.join("agent-1")
			rig.say("sess-1", "the bridge holds")
			store := &leaveAtMeetingRead{JoinedStore: rig.rounds, roster: rig.roster, meeting: "sess-1", agent: "agent-1"}
			rig.roster.cfg.Store = store
			store.armed.Store(leave)

			rig.end("sess-1")

			if store.err != nil {
				t.Fatalf("the LEAVE was refused: %v", store.err)
			}
			stored := rig.envoy.to("agent-1")
			if !leave {
				if len(stored) != 1 || stored[0].field("ended") != "true" {
					t.Fatalf("agent-1 got:\n%s\nwant its last pointer of sess-1", pointersOf(stored))
				}
				return
			}
			if !store.landed.Load() {
				t.Fatal("the end read sess-1 with its lock free at no point, so the LEAVE never landed and the test proves nothing")
			}
			if store.afterFlight.Load() {
				t.Errorf("the sender read sess-1 after it wrote agent-1's last pointer's flight, so the LEAVE that landed in that read could not stop it")
			}
			if len(stored) != 0 {
				t.Errorf("agent-1 left during the read of sess-1, and got:\n%s\nwant nothing (R5)", pointersOf(stored))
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
		"the sealed hook, which sends nothing": func(rig *joinRig, id string) {
			if err := rig.roster.SessionSealed(id); err != nil {
				t.Errorf("the sealed hook: %v", err)
			}
		},
		"the end hook, which sends": func(rig *joinRig, id string) { rig.roster.SessionEnded(context.Background(), id) },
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

	rig.roster.cfg.Store = &failingStep{JoinedStore: rig.rounds, call: "lines"}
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
