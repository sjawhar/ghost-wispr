package voice

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"math"
	"math/rand/v2"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// The random worlds run the roster over the real store through 160 random
// steps each: meetings that start, talk, end and are refined; starts and
// ends that fail; agents that join, leave, stop and come back; JOINs and
// LEAVEs that Envoy brings again when they are refused; restarts; an Envoy
// session that closes; a registry that does not answer; sends that fail or
// whose answer is lost; store calls that fail; page reads; and a send that
// Envoy holds open while the world stores lines, ends the meeting, seals and
// refines it, refuses the store calls of the send's landing, moves the clock
// or restarts the unit. The world keeps its own record of what the room said
// and who was there.
//
// The world gives the roster the unit's events and nothing else: each line it
// stores is followed by LinesStored, as the manager's flush hook does; each
// meeting's end by SessionEnded; each open of the unit's Envoy session by
// EnvoyOpened; each start of the unit by the start's sweep (Serve); and a
// page read calls Listed. Time passes on the test clock alone, and the
// roster's own timers, at the end of an agent's interval or of its retry
// wait, run the rounds that fall due in it. Every round runs on a goroutine
// of the roster's own; the world waits until none runs (quiet) before its
// next action, except for the one whose send Envoy holds.
//
// After every step it checks the pointers Envoy has stored against that
// record: no line is named twice to one join; once a join's last pointer is
// stored, every line of the meeting is named to it, unless it left or its
// agent went away while it listened (R5); no pointer of a join follows its
// last pointer; no pointer names a session whose recording never started;
// no pointer carries the room's words; every line stored while everything
// answered, or while the store failed one single call (armSingle), is
// named to each join that listens within one interval and the round's 30 s
// deadline, R3's 90 s (checkNamed); no round reads an agent's
// Envoy session or sends to it while time passes and the store owes that
// agent no pointer (checkIdle); and no join of a meeting is open once its
// refinement has started. After the last step every fault stops, everything
// answers for four intervals, and the world checks what must have arrived by
// then (checkEnd).
//
// Each problem's kind names the rule, and in brackets the injected fault
// that explains it, by the name the review of #348 gives that finding (S-B1,
// R-B1, N-a, N-b, N-e), read from the store and the record (joinCause,
// whyTwice). The bracket is a label, not an excuse: every problem fails the
// world.
//
// The world plays the recorder's manager as the unit wires it to the roster
// (cmd/ghost-wispr, joinedMeeting over session.Manager.MeetingPhase): the
// meeting it names carries its phase, so an end under way (PhaseEnding)
// binds no new join, and an end that failed once it stored when the
// recording closed (PhaseEndFailedRecording) binds no new join either and
// still owes its lines to the agents already on it, since the manager goes
// on storing them. A start the recorder refuses ends the row it made at
// once, or leaves it active when that end's own write fails too
// (session.Manager.startSession). What the world expects is the spec's, not
// the roster's: a meeting whose end failed still records, so its joined
// agents are owed its new lines within 90 s; a session whose recording
// never started is no meeting.
//
// GW_RANDOM_WORLDS sets how many worlds run (50 by default, the gates run
// 600), from seed GW_RANDOM_WORLDS_FROM (1). GW_RANDOM_WORLDS_LOG=1 prints the
// whole record of each world that fails.

// worldStepBound is how long one step of a world may take on the wall clock.
// A step takes milliseconds; the bound decides only how a hang is reported:
// a step that does not return fails the run here, naming its seed and step
// and dumping every goroutine, not in go test's own timeout, whose dump names
// neither.
const worldStepBound = 30 * time.Second

// watchStep panics with every goroutine's stack unless the done it returns is
// called within bound. A hung step cannot fail its test from its own
// goroutine, and no other goroutine may call t.FailNow, so the panic ends the
// test binary, and its message names the step.
func watchStep(name string, bound time.Duration) (done func()) {
	timer := time.AfterFunc(bound, func() {
		panic(fmt.Sprintf("%s did not return within %s on the wall clock; every goroutine:\n%s", name, bound, everyStack()))
	})
	return func() { timer.Stop() }
}

// everyStack is the stack of every goroutine.
func everyStack() []byte {
	for size := 1 << 16; ; size *= 2 {
		buf := make([]byte, size)
		if n := runtime.Stack(buf, true); n < size {
			return buf[:n]
		}
	}
}

// errStoreRefused is the store's refusal the world injects. errUnitGone is
// what each call of a roster gets once the world has restarted its unit: that
// process has stopped, so nothing it does reaches the store or Envoy.
var (
	errStoreRefused = errors.New("the store refused the call")
	errUnitGone     = errors.New("the unit that made this call has stopped")
)

// worldFaults decides which calls of a world fail. A decision is a hash of
// the seed, the call and how many times that call was made before, not a
// draw from one shared generator: the roster reads the registry and sends to
// each agent on a goroutine of its own, and a shared draw would hand each run
// of one seed a different world. Calls that two goroutines make at once with
// the same arguments still race for their decisions, so a world whose rounds
// send to two agents together is not always the same world.
type worldFaults struct {
	mu   sync.Mutex
	seed uint64
	made map[string]uint64
	// The chance that a store call, a registry read or a send fails, and
	// that Envoy stores a send whose answer is then lost.
	store, lookup, send, lost float64
	// landing are the store calls refused while a held send lands: from its
	// release until no round of the roster that made it runs any more. ""
	// refuses every call.
	landing map[string]bool
	// once is the one store call refused next, a call of that method; the
	// refusal clears it. It is a single fault of a store that is otherwise
	// well, so the lines it may hold up stay due (checkNamed).
	once string
}

// drawLocked reports whether call fails at chance.
func (f *worldFaults) drawLocked(chance float64, call string) bool {
	if chance <= 0 {
		return false
	}
	n := f.made[call]
	f.made[call] = n + 1
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "%d\x00%s\x00%d", f.seed, call, n)
	x := h.Sum64()
	// splitmix64's finalizer: FNV's high bits alone are not uniform.
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	x ^= x >> 31
	return float64(x>>11)/(1<<53) < chance
}

// storeRefuses reports whether the store refuses call, a call of method name,
// and whether that refusal is the single fault armed (once).
func (f *worldFaults) storeRefuses(name, call string) (refused, single bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.landing[""] || f.landing[name] {
		return true, false
	}
	if f.once != "" && f.once == name {
		f.once = ""
		return true, true
	}
	return f.drawLocked(f.store, call), false
}

func (f *worldFaults) lookupFails(agent string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.drawLocked(f.lookup, "lookup "+agent)
}

func (f *worldFaults) sendFails(key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.drawLocked(f.send, "send "+key)
}

func (f *worldFaults) answerLost(key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.drawLocked(f.lost, "lost "+key)
}

// any reports whether any chance of failure is set.
func (f *worldFaults) any() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.store+f.lookup+f.send+f.lost > 0
}

// set sets the four chances of failure.
func (f *worldFaults) set(store, lookup, send, lost float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.store, f.lookup, f.send, f.lost = store, lookup, send, lost
}

// refuseLanding refuses the store calls named while a held send lands; nil
// refuses none.
func (f *worldFaults) refuseLanding(names map[string]bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.landing = names
}

// worldRecord is what happened in a world, in order: its log, and the faults
// it injected, numbered by one counter with the pointers Envoy stored, so a
// check can say which came between two pointers.
type worldRecord struct {
	mu       sync.Mutex
	now      func() time.Time
	log      []string
	order    int
	refused  []worldRefusal
	restarts []int
	// singles are the times a single store fault fired (worldFaults.once).
	singles []time.Time
}

// worldRefusal is one store call the world refused, at its place in the
// record.
type worldRefusal struct {
	order int
	name  string
}

func (r *worldRecord) say(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.log = append(r.log, r.now().Format("15:04:05.000 ")+fmt.Sprintf(format, args...))
}

// logf is the rosters' log, indented under the world's own lines.
func (r *worldRecord) logf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.log = append(r.log, r.now().Format("15:04:05.000 ")+"    "+fmt.Sprintf(format, args...))
}

// next is the next place in the record.
func (r *worldRecord) next() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.order++
	return r.order
}

// refusedSingle records the single store fault, a call of name, at its time.
func (r *worldRecord) refusedSingle(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	r.singles = append(r.singles, now)
	r.log = append(r.log, now.Format("15:04:05.000 ")+"the single store fault: a call of "+name+" refused")
}

// singleWithin reports whether a single store fault fired in [from, to].
func (r *worldRecord) singleWithin(from, to time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.ContainsFunc(r.singles, func(at time.Time) bool { return !at.Before(from) && !at.After(to) })
}

func (r *worldRecord) refusedCall(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.order++
	r.refused = append(r.refused, worldRefusal{order: r.order, name: name})
}

func (r *worldRecord) restarted() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.order++
	r.restarts = append(r.restarts, r.order)
}

// between are the names of the store calls refused, and whether the unit
// restarted, after place from and before place to.
func (r *worldRecord) between(from, to int) (refused []string, restarted bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, f := range r.refused {
		if f.order > from && f.order < to && !slices.Contains(refused, f.name) {
			refused = append(refused, f.name)
		}
	}
	for _, o := range r.restarts {
		restarted = restarted || (o > from && o < to)
	}
	slices.Sort(refused)
	return refused, restarted
}

func (r *worldRecord) lines() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.log)
}

// worldStore is the unit's store as one roster of a world reaches it: each
// call may be refused, and every call fails once the world has restarted the
// unit that roster ran in.
type worldStore struct {
	JoinedStore
	f    *worldFaults
	rec  *worldRecord
	e    *worldEnvoy // told of each flight, LEAVE and JOIN the roster writes (send)
	gone *atomic.Bool
}

// refuse reports whether the store refuses a call of method name with args.
func (s *worldStore) refuse(name string, args ...any) error {
	if s.gone.Load() {
		return errUnitGone
	}
	if refused, single := s.f.storeRefuses(name, fmt.Sprint(append([]any{name}, args...)...)); refused {
		if single {
			s.rec.refusedSingle(name)
		}
		s.rec.refusedCall(name)
		return errStoreRefused
	}
	return nil
}

// AddJoinedAgent tells Envoy of a join it added (joinWritten): an agent that
// had left has joined again from this write on.
func (s *worldStore) AddJoinedAgent(agent, title, id string, at time.Time, o storage.MessageOrder) (bool, error) {
	if err := s.refuse("AddJoinedAgent", agent, id); err != nil {
		return false, err
	}
	added, err := s.JoinedStore.AddJoinedAgent(agent, title, id, at, o)
	if added && err == nil {
		s.e.joinWritten(agent)
	}
	return added, err
}

// AddJoinedAgentBeside is refused as AddJoinedAgent is. Without its own
// method here the embedded store would serve it, and a JOIN past a
// meeting's end would be the one write of the roster no world refuses.
func (s *worldStore) AddJoinedAgentBeside(agent, title, beside string, at time.Time, o storage.MessageOrder) (bool, error) {
	if err := s.refuse("AddJoinedAgentBeside", agent, beside); err != nil {
		return false, err
	}
	added, err := s.JoinedStore.AddJoinedAgentBeside(agent, title, beside, at, o)
	if added && err == nil {
		s.e.joinWritten(agent)
	}
	return added, err
}

// LeaveJoinedAgent tells Envoy of each LEAVE the roster writes
// (leaveWritten), whether or not it found an open join to end: a LEAVE of an
// agent whose join had already ended still dropped the last pointer that
// join was owed (leaveLocked, dropOwedOfLocked), and from this write on no
// pointer may go to it. A refused write is no LEAVE: the roster holds it.
func (s *worldStore) LeaveJoinedAgent(agent string, at time.Time, o storage.MessageOrder) (bool, error) {
	if err := s.refuse("LeaveJoinedAgent", agent); err != nil {
		return false, err
	}
	left, err := s.JoinedStore.LeaveJoinedAgent(agent, at, o)
	if err == nil {
		s.e.leaveWritten(agent)
	}
	return left, err
}

func (s *worldStore) JoinOrderOf(agent string) (storage.MessageOrder, error) {
	if err := s.refuse("JoinOrderOf", agent); err != nil {
		return storage.MessageOrder{}, err
	}
	return s.JoinedStore.JoinOrderOf(agent)
}

func (s *worldStore) OpenJoinedAgents() ([]storage.JoinedAgent, error) {
	if err := s.refuse("OpenJoinedAgents"); err != nil {
		return nil, err
	}
	return s.JoinedStore.OpenJoinedAgents()
}

func (s *worldStore) JoinedAgentsOwedAPointer() ([]storage.JoinedAgent, error) {
	if err := s.refuse("JoinedAgentsOwedAPointer"); err != nil {
		return nil, err
	}
	return s.JoinedStore.JoinedAgentsOwedAPointer()
}

func (s *worldStore) BindJoinedAgent(id int64, m string) (bool, error) {
	if err := s.refuse("BindJoinedAgent", id, m); err != nil {
		return false, err
	}
	return s.JoinedStore.BindJoinedAgent(id, m)
}

func (s *worldStore) SetJoinedAgentTitle(id int64, title string) error {
	if err := s.refuse("SetJoinedAgentTitle", id); err != nil {
		return err
	}
	return s.JoinedStore.SetJoinedAgentTitle(id, title)
}

func (s *worldStore) StoreJoinedAgentFlight(id int64, m string, flight storage.PointerFlight) (bool, error) {
	if err := s.refuse("StoreJoinedAgentFlight", id, m, flight); err != nil {
		return false, err
	}
	stored, err := s.JoinedStore.StoreJoinedAgentFlight(id, m, flight)
	if stored && err == nil {
		s.e.flightWritten(worldFlight{id, m, flight.SinceMs, flight.ToMs, flight.Ended})
	}
	return stored, err
}

func (s *worldStore) LandJoinedAgentPointer(id int64, m string, since, to int64) (bool, error) {
	if err := s.refuse("LandJoinedAgentPointer", id, m, since, to); err != nil {
		return false, err
	}
	return s.JoinedStore.LandJoinedAgentPointer(id, m, since, to)
}

func (s *worldStore) ClearJoinedAgentFlight(id int64) error {
	if err := s.refuse("ClearJoinedAgentFlight", id); err != nil {
		return err
	}
	return s.JoinedStore.ClearJoinedAgentFlight(id)
}

func (s *worldStore) EndJoinedAgent(id int64, at time.Time, reason string, owed *storage.OwedPointer) error {
	if err := s.refuse("EndJoinedAgent", id, reason); err != nil {
		return err
	}
	return s.JoinedStore.EndJoinedAgent(id, at, reason, owed)
}

func (s *worldStore) ForgetOwedPointer(id int64) error {
	if err := s.refuse("ForgetOwedPointer", id); err != nil {
		return err
	}
	return s.JoinedStore.ForgetOwedPointer(id)
}

func (s *worldStore) GetSession(id string) (storage.Session, error) {
	if err := s.refuse("GetSession", id); err != nil {
		return storage.Session{}, err
	}
	return s.JoinedStore.GetSession(id)
}

func (s *worldStore) FirstSessionNotEndedBy(at time.Time, live string) (storage.Session, bool, error) {
	if err := s.refuse("FirstSessionNotEndedBy", at.UnixMilli()); err != nil {
		return storage.Session{}, false, err
	}
	return s.JoinedStore.FirstSessionNotEndedBy(at, live)
}

func (s *worldStore) UnbindJoinedAgent(id int64, m string, at time.Time) (bool, error) {
	if err := s.refuse("UnbindJoinedAgent", id, m); err != nil {
		return false, err
	}
	return s.JoinedStore.UnbindJoinedAgent(id, m, at)
}

func (s *worldStore) UncheckedJoinedAgents() ([]storage.JoinedAgent, error) {
	if err := s.refuse("UncheckedJoinedAgents"); err != nil {
		return nil, err
	}
	return s.JoinedStore.UncheckedJoinedAgents()
}

func (s *worldStore) CheckJoinedAgent(id int64, m string) error {
	if err := s.refuse("CheckJoinedAgent", id, m); err != nil {
		return err
	}
	return s.JoinedStore.CheckJoinedAgent(id, m)
}

func (s *worldStore) SegmentsInRange(id string, since, until int64) ([]transcribe.Segment, error) {
	if err := s.refuse("SegmentsInRange", id, since, until); err != nil {
		return nil, err
	}
	return s.JoinedStore.SegmentsInRange(id, since, until)
}

// joinedStoreCalls are the store calls a held send's landing may have refused.
var joinedStoreCalls = []string{
	"AddJoinedAgent", "LeaveJoinedAgent", "JoinOrderOf", "OpenJoinedAgents", "JoinedAgentsOwedAPointer",
	"BindJoinedAgent", "SetJoinedAgentTitle", "StoreJoinedAgentFlight", "LandJoinedAgentPointer",
	"ClearJoinedAgentFlight", "EndJoinedAgent", "ForgetOwedPointer", "GetSession", "FirstSessionNotEndedBy",
	"UnbindJoinedAgent", "UncheckedJoinedAgents", "CheckJoinedAgent", "SegmentsInRange",
}

// awaySpan is one time an agent's Envoy session stopped; back is zero while
// it has not come back.
type awaySpan struct{ stopped, back time.Time }

// storedPointer is one pointer Envoy stored, read apart from its text.
type storedPointer struct {
	key              string
	agent, session   string
	join             int64 // the joined_agents row its key names; 0 for none
	since, to, lines int64
	ended            bool
	at               time.Time
	order            int
	// answered is whether the roster got Envoy's success answer for this key
	// at least once, so it could know the pointer landed.
	answered bool
	// held is whether Envoy held this send open. whileHeld is what the world
	// did meanwhile, and refusedLanding the store calls refused as the send
	// landed.
	held           bool
	whileHeld      []string
	refusedLanding []string
}

// worldEnvoy is Envoy as a world runs it: the registry's answer for each
// agent, the pointers stored, one under each idempotency key, and at most one
// send held open. Each roster reaches it through an envoyLink.
type worldEnvoy struct {
	f   *worldFaults
	rec *worldRecord
	now func() time.Time

	mu   sync.Mutex
	live map[string]bool
	away map[string][]awaySpan
	// beats numbers, in the roster's own order, the flights the roster
	// writes and the LEAVE and JOIN writes that end and begin an agent's
	// joins. The roster makes all three under its lock (beginFlight,
	// leaveLocked, Join), so no write can come between one and its beat.
	// flights holds the beats of each pointer's flight writes since that
	// pointer's last send, and words each agent's LEAVE and JOIN writes
	// (send).
	beats   uint64
	flights map[worldFlight][]uint64
	words   map[string][]worldWord
	stored  []*storedPointer
	byKey   map[string]*storedPointer
	hold    *heldSend
	bad     []string // what the roster did that no roster may do, seen at a send
	// goneRead is, for each agent, the number of the read (answers) that
	// last answered it gone and last seen an hour or more before: the
	// answer by which a round ends that agent's join (goneAt,
	// applyAnswerLocked). No such read, no end. A refused end write is
	// written by the next round, which reads the same answer. A number,
	// not a time, since the agent may come back and JOIN at the very
	// instant of the read.
	answers  uint64
	goneRead map[string]uint64
	// calls counts, for each agent, the registry reads of it and the sends
	// to it that reached Envoy, failed or not (checkIdle).
	calls map[string]int
	// joinAnswers is answers when the roster last added a join of each
	// agent (joinWritten).
	joinAnswers map[string]uint64
}

// heldSend is the next send to agent, which Envoy holds open: started is
// closed when it arrives, and release says what Envoy then does.
type heldSend struct {
	agent string
	// storeFirst makes Envoy store the send as it arrives, so only its
	// answer waits; else the send waits before Envoy stores it.
	storeFirst bool
	taken      bool
	key        string
	started    chan struct{}
	release    chan heldOutcome
}

// heldOutcome is what Envoy does with a held send once it is let go.
type heldOutcome struct {
	store bool  // store it now, unless it was stored as it arrived
	err   error // the answer the roster gets; nil is Envoy's success answer
}

// holdNext holds the next send to agent.
func (e *worldEnvoy) holdNext(agent string, storeFirst bool) *heldSend {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.hold = &heldSend{agent: agent, storeFirst: storeFirst, started: make(chan struct{}), release: make(chan heldOutcome, 1)}
	return e.hold
}

// dropHold holds nothing any more.
func (e *worldEnvoy) dropHold() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.hold = nil
}

func (e *worldEnvoy) lookup(id string) (envoy.SessionInfo, error) {
	e.mu.Lock()
	e.calls[id]++
	e.mu.Unlock()
	if e.f.lookupFails(id) {
		return envoy.SessionInfo{}, errors.New("the registry did not answer")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.live[id] {
		return envoy.SessionInfo{SessionID: id, State: envoy.StateLive, Title: "agent " + id, LastSeen: e.now()}, nil
	}
	a := e.away[id]
	info := envoy.SessionInfo{SessionID: id, State: envoy.StateGone, LastSeen: a[len(a)-1].stopped}
	if now := e.now(); !info.LastSeen.Add(time.Hour).After(now) {
		e.answers++
		e.goneRead[id] = e.answers
	}
	return info, nil
}

// goneReadOf is the number of the read that last answered id gone an hour
// or more after it was last seen (goneRead), 0 when none has.
func (e *worldEnvoy) goneReadOf(id string) uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.goneRead[id]
}

// callsOf is a copy of the count of each agent's registry reads and sends
// (calls).
func (e *worldEnvoy) callsOf() map[string]int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return maps.Clone(e.calls)
}

// goneAnswers is the number of the last read that answered an agent gone.
func (e *worldEnvoy) goneAnswers() uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.answers
}

// worldFlight is one pointer as the roster writes its flight: the row, the
// meeting, the range and whether the join is over.
type worldFlight struct {
	join      int64
	session   string
	since, to int64
	ended     bool
}

// flightWritten notes a flight the roster wrote, under its lock: the moment
// the send of that pointer began.
func (e *worldEnvoy) flightWritten(f worldFlight) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.beats++
	e.flights[f] = append(e.flights[f], e.beats)
}

// worldWord is a LEAVE or a JOIN of an agent as the roster wrote it, at its
// beat: the write that ended the agent's joins (left), or the first join it
// added after that.
type worldWord struct {
	beat uint64
	left bool
}

// leaveWritten notes a LEAVE the roster wrote, under its lock: from this
// beat no pointer may go to agent. A LEAVE of an agent that has left already
// keeps the first one's beat.
func (e *worldEnvoy) leaveWritten(agent string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.leftNowLocked(agent) {
		e.beats++
		e.words[agent] = append(e.words[agent], worldWord{beat: e.beats, left: true})
	}
}

// joinWritten notes a join the roster added, under its lock: from this beat
// an agent that had left has joined again. It keeps the number of gone
// answers read by then (answersAtJoin).
func (e *worldEnvoy) joinWritten(agent string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.joinAnswers[agent] = e.answers
	if e.leftNowLocked(agent) {
		e.beats++
		e.words[agent] = append(e.words[agent], worldWord{beat: e.beats})
	}
}

// answersAtJoin is the number of gone answers read when the roster last
// added a join of agent: only a later answer ends that join. With no join
// written yet it is the number read so far.
func (e *worldEnvoy) answersAtJoin(agent string) uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	if n, ok := e.joinAnswers[agent]; ok {
		return n
	}
	return e.answers
}

// leftNowLocked reports whether agent's newest LEAVE or JOIN write is a
// LEAVE.
func (e *worldEnvoy) leftNowLocked(agent string) bool {
	words := e.words[agent]
	return len(words) > 0 && words[len(words)-1].left
}

// leftAtLocked reports whether agent had left at beat: its newest LEAVE or
// JOIN write before that beat is a LEAVE.
func (e *worldEnvoy) leftAtLocked(agent string, beat uint64) bool {
	words := e.words[agent]
	for i := len(words) - 1; i >= 0; i-- {
		if words[i].beat < beat {
			return words[i].left
		}
	}
	return false
}

func (e *worldEnvoy) send(r *envoy.SendRequest) (envoy.SendResult, error) {
	text := sentPointer{text: r.Message}
	num := func(f string) int64 { n, _ := strconv.ParseInt(text.field(f), 10, 64); return n }
	sent := storedPointer{key: r.IdempotencyKey, agent: r.Target, session: text.field("session"), since: num("since"), to: num("to_ms"), ended: text.field("ended") == "true"}
	flight := worldFlight{joinOfKey(&sent), sent.session, sent.since, sent.to, sent.ended}
	e.mu.Lock()
	// R5 is judged by the agent's word when the send began: a pointer on its
	// way when a LEAVE applies cannot be called back. The send begins when
	// the roster writes its flight under the roster's lock (beginFlight),
	// not when this call takes Envoy's lock: the sender can wait between the
	// two while a whole LEAVE applies (seed 435). The LEAVE is the roster's
	// own write too (leaveWritten), made under the same lock, so a flight
	// written before it and one written after it are told apart with no
	// window between them. So the send breaks R5 when its agent had left at
	// the newest flight write of this pointer since its last send, or, with
	// none, has left now. Each send takes every such beat, so a flight write
	// excuses one send: a later send of the same pointer with no flight
	// written again is judged by the agent's word as it is sent. A send that
	// Envoy stored already under its key reaches no one again (store), so it
	// breaks nothing whatever its beat.
	//
	// One leniency stays. A flight written before a LEAVE whose own send
	// never came, because its unit stopped between the write and the send
	// (envoyLink), excuses one later send of that same pointer after the
	// LEAVE with no flight written for it. The LEAVE cannot take such beats
	// back: the beat of a send still on its way looks the same, and seed
	// 435's send is one.
	beats := e.flights[flight]
	delete(e.flights, flight)
	e.calls[r.Target]++
	if strings.Contains(r.Message, worldWords) {
		e.bad = append(e.bad, fmt.Sprintf("WORDS: a pointer of %s to %s carries the room's words", sent.session, r.Target))
	}
	left := e.leftNowLocked(r.Target)
	if len(beats) > 0 {
		left = e.leftAtLocked(r.Target, beats[len(beats)-1])
	}
	h := e.hold
	held := h != nil && !h.taken && h.agent == r.Target
	if held {
		h.taken, h.key = true, r.IdempotencyKey
	}
	e.mu.Unlock()
	var err error
	if held {
		if h.storeFirst {
			e.store(r, left)
		}
		close(h.started)
		outcome := <-h.release
		if outcome.store && !h.storeFirst {
			e.store(r, left)
		}
		err = outcome.err
	} else {
		if e.f.sendFails(r.IdempotencyKey) {
			return envoy.SendResult{}, errors.New("the send was refused")
		}
		e.store(r, left)
		if e.f.answerLost(r.IdempotencyKey) {
			err = errors.New("the answer was lost")
		}
	}
	if err != nil {
		return envoy.SendResult{}, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if p := e.byKey[r.IdempotencyKey]; p != nil {
		p.answered = true
	}
	return envoy.SendResult{RecipientState: envoy.StateLive, State: "connected"}, nil
}

// store keeps a send, once under its key, as Envoy does.
func (e *worldEnvoy) store(r *envoy.SendRequest, left bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.byKey[r.IdempotencyKey] != nil {
		return
	}
	text := sentPointer{text: r.Message}
	num := func(f string) int64 { n, _ := strconv.ParseInt(text.field(f), 10, 64); return n }
	p := &storedPointer{
		key: r.IdempotencyKey, agent: r.Target, session: text.field("session"),
		since: num("since"), to: num("to_ms"), lines: num("lines"), ended: text.field("ended") == "true",
		at: e.now(), order: e.rec.next(),
	}
	p.join = joinOfKey(p)
	e.stored = append(e.stored, p)
	e.byKey[p.key] = p
	if left {
		e.bad = append(e.bad, fmt.Sprintf("R5: %s left and then a pointer of %s was sent to it", r.Target, p.session))
	}
}

// worldKeyNamespace is the namespace of the pointers' idempotency keys,
// written here as the key's own name and not read from the code under test
// (pointerNamespace), for the reason worldPointerKey gives.
var worldKeyNamespace = uuid.NewSHA1(uuid.NameSpaceURL, []byte("https://github.com/sjawhar/ghost-wispr#join-pointer"))

// worldPointerKey is the key a pointer of the join join must carry: a v5
// UUID over the agent, the meeting, the join, both ends of the range and
// whether the join is over, in that order.
//
// It is written here, from what the key must name, and not computed by
// pointerKey. An expectation taken from the code under test cannot see that
// code change: the KEY check read the key back through pointerKey itself,
// and a cut that dropped the join from the key left every key still
// resolving, so the check could not fail (the key cut of R6's controls).
func worldPointerKey(agent, session string, join, since, to int64, ended bool) string {
	return uuid.NewSHA1(worldKeyNamespace, fmt.Appendf(nil, "%s\x00%s\x00%d\x00%d\x00%d\x00%t", agent, session, join, since, to, ended)).String()
}

// joinOfKey is the joined_agents row whose pointer p is, read from its
// idempotency key, which must name the row; 0 when the key is not the key of
// any row's pointer over p's range.
func joinOfKey(p *storedPointer) int64 {
	for id := int64(1); id <= 4096; id++ {
		if worldPointerKey(p.agent, p.session, id, p.since, p.to, p.ended) == p.key {
			return id
		}
	}
	return 0
}

// pointers are copies of the pointers Envoy stored, in the order it stored
// them.
func (e *worldEnvoy) pointers() []storedPointer {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]storedPointer, len(e.stored))
	for i, p := range e.stored {
		out[i] = *p
	}
	return out
}

// envoyLink is the unit's Envoy session as one roster of a world reaches it:
// once the world has restarted the unit that roster ran in, nothing of it
// reaches Envoy.
type envoyLink struct {
	e    *worldEnvoy
	gone *atomic.Bool
}

func (l *envoyLink) Lookup(_ context.Context, id string) (envoy.SessionInfo, error) {
	if l.gone.Load() {
		return envoy.SessionInfo{}, errUnitGone
	}
	return l.e.lookup(id)
}

func (l *envoyLink) Send(_ context.Context, r *envoy.SendRequest) (envoy.SendResult, error) {
	if l.gone.Load() {
		return envoy.SendResult{}, errUnitGone
	}
	return l.e.send(r)
}

// worldMeeting is one recorder session of a world.
type worldMeeting struct {
	id   string
	test bool
	// failedStart: the recorder refused to start it, so it is no meeting,
	// though the store has its row; orphan: the end of that row failed too,
	// so it stays active until a start's recovery ends it.
	failedStart, orphan bool
	start, end          time.Time
	// closedAt is when an end that failed closed the recording; the retry
	// of that end ends the meeting at it (session.Manager.endSession).
	closedAt time.Time
	lines    []int64
	refined  bool
	// refinedLines are the meeting's lines once its refinement replaced
	// them, and refinedOrder the place in the record where it did.
	refinedLines []int64
	refinedOrder int
	refinedAt    time.Time
}

// endFailed reports whether an end of the meeting failed and none has
// ended it since.
func (m *worldMeeting) endFailed() bool { return !m.closedAt.IsZero() && m.end.IsZero() }

// worldMail is a JOIN or LEAVE an agent sent, at its place in the stream.
type worldMail struct {
	command, agent string
	seq            uint64
}

type worldLeave struct {
	agent string
	at    time.Time
}

// worldJoin is the join an agent's newest applied JOIN made.
type worldJoin struct {
	agent   string
	at      time.Time
	meeting string // the meeting it must hear, "" until one runs
	// answers is the number of the last gone answer read before the JOIN
	// that made it applied (worldEnvoy.answers): only a later one ends it.
	answers uint64
	// waited is true while nothing could yet have bound the row that waited
	// for meeting: start gave it meeting, and no line of that meeting was
	// stored and no JOIN of the agent came since. Only the agent's round
	// binds such a row to the meeting that records (planAgent), and its
	// check owes the agent no round while that meeting holds no line
	// (dueOf); each line moves the clock past the join's time (joinRig.say).
	waited bool
}

// worldInterval is the span the world's rosters run at: the setting's
// default, written here as the spec gives it and set on each roster, not
// read from the code under test. worldRoundWait is the spec's deadline of
// one agent's round. A line stored while everything answers is named
// within the two (worldDueBound): an agent gets a round for new lines no
// later than one interval after its last one began, and that round ends
// within its deadline. The sum is R3's 90 s.
const (
	worldInterval  = time.Minute
	worldRoundWait = 30 * time.Second
	worldDueBound  = worldInterval + worldRoundWait
)

// worldWords is what the room says in every line of a world. No pointer may
// carry it: a pointer names a range, and the agent reads the words from the
// unit.
const worldWords = "the words the room spoke"

// dueLine is a line a joined agent must be told of within worldDueBound of
// at, when it was stored: join is the world's join that listens to it.
type dueLine struct {
	join    worldJoin
	meeting string
	ms      int64
	at      time.Time
}

// worldHold is what the world does while Envoy holds a send open.
type worldHold struct {
	what      string // the event or timer that started the round of the send
	events    []string
	restarted bool
	refuse    map[string]bool // the store calls refused as the send lands
	// send is the held send, and roster the roster whose round makes it.
	// stopped is closed once that roster's shutdown returns, when a
	// restart stopped it while its send was held.
	send    *heldSend
	roster  *JoinedAgents
	stopped chan struct{}
}

// world is one random world.
type world struct {
	t    *testing.T
	seed int
	rig  *joinRig
	f    *worldFaults
	rec  *worldRecord
	e    *worldEnvoy
	rng  *rand.Rand
	cfg  JoinedAgentsConfig
	// gone stops the unit the current roster runs in (restart).
	gone  *atomic.Bool
	steps int

	meetings []*worldMeeting
	byID     map[string]*worldMeeting
	now      *worldMeeting
	seq      uint64
	newest   map[string]uint64
	mail     []worldMail
	joins    map[string]*worldJoin // the join each agent's newest applied word made
	// past is an agent's join of a meeting whose end failed, kept beside
	// the waiting join its JOIN made after that failure, until the retry
	// ends that meeting (Join, pastItsEnd).
	past      map[string]*worldJoin
	expect    []worldJoin  // agent must be listed for the meeting
	leaves    []worldLeave // each LEAVE that applied
	due       []dueLine
	unhealthy time.Time
	// acrossSingle counts the lines checked whose wait held a single store
	// fault (checkNamed): what shows the check saw one.
	acrossSingle int
	// singleArmed is when the single store fault now armed was armed
	// (armSingle).
	singleArmed time.Time
	sealsOwed   []*worldMeeting
	// holding is the send Envoy holds, from the event or timer that started
	// its round until it is let go: while its round waits for it, the world
	// waits for every other round alone (quiet).
	holding *worldHold
	// held is the sequence of each agent's newest refused LEAVE the running
	// roster holds (JoinedAgents.leaving, holdLocked): a JOIN sent at or
	// after it applies that LEAVE first (Join, leaveLocked). The roster
	// keeps it in memory, so a restart loses it.
	held map[string]uint64

	problems []string
	seen     map[string]bool
}

func (w *world) say(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	w.rec.say("%s", line)
	if w.holding != nil {
		w.holding.events = append(w.holding.events, line)
	}
}

// problem records a broken rule once, however many steps find it. Its kind
// is the text before the first colon.
func (w *world) problem(format string, args ...any) {
	p := fmt.Sprintf(format, args...)
	if w.seen[p] {
		return
	}
	w.seen[p] = true
	w.problems = append(w.problems, p)
	w.rec.say("PROBLEM %s", p)
}

func (w *world) clockNow() time.Time { return w.rig.clock.Now() }

func (w *world) roster() *JoinedAgents { return w.rig.roster }

// newRoster is the roster of a unit that has just started. Its rounds read
// the store, so each must be over before the store closes and none may
// start after: the test's cleanup shuts it down, as newJoinRig does its own.
func (w *world) newRoster() *JoinedAgents {
	cfg := w.cfg
	cfg.Store = &worldStore{JoinedStore: w.rig.store, f: w.f, rec: w.rec, e: w.e, gone: w.gone}
	cfg.Envoy = &envoyLink{e: w.e, gone: w.gone}
	roster := NewJoinedAgents(&cfg)
	w.t.Cleanup(roster.shutdown)
	return roster
}

// startUnit starts the current roster as the unit does: Serve's start sweep,
// which ends the joins of each meeting that is over and checks every agent,
// and the open of the unit's Envoy session (EnvoyOpened) when it is open,
// since a unit that starts opens its session anew. The world runs the sweep
// itself rather than Serve on a goroutine, so that it is over when the step
// ends and each round it started counts in quiet; what Serve does after it,
// wait for its context and shut the roster down, retire does.
func (w *world) startUnit() {
	roster := w.roster()
	roster.wakeJoined()
	if w.rig.envoyOpen() {
		roster.EnvoyOpened()
	}
	w.quiet()
}

// retire shuts down the roster of a unit the world stops: its timers stop
// and it starts no round again. A roster whose round waits for the send
// Envoy holds cannot finish shutting down before that send is let go, so its
// shutdown runs on a goroutine of its own, which holdASend waits for once it
// lets the send go.
func (w *world) retire(roster *JoinedAgents) {
	if h := w.holding; h != nil && h.roster == roster && h.stopped == nil {
		h.stopped = make(chan struct{})
		go func() { defer close(h.stopped); roster.shutdown() }()
		return
	}
	roster.shutdown()
}

func (w *world) healthy() bool { return !w.f.any() && w.rig.envoyOpen() }

// quiet waits until no goroutine of the current roster runs or is about to,
// but the round whose send Envoy holds: each event the world gave it has
// been handled and each round that started is over, as joinRig.settled
// waits, save the one round that waits for the world itself. A timer still
// armed is no round: it runs when the world moves the clock.
func (w *world) quiet() {
	r := w.roster()
	for spin := 0; ; spin++ {
		busy := 0
		if h := w.holding; h != nil && h.roster == r && sendTaken(h.send) {
			busy = 1
		}
		r.wmu.Lock()
		running := r.pending
		r.wmu.Unlock()
		if running <= busy {
			return
		}
		if spin < 64 {
			runtime.Gosched()
		} else {
			time.Sleep(50 * time.Microsecond)
		}
	}
}

// sendTaken reports whether the send h holds has come to Envoy.
func sendTaken(h *heldSend) bool {
	select {
	case <-h.started:
		return true
	default:
		return false
	}
}

// checkOf is when the current roster's armed check of agent falls due, the
// end of its interval or of its retry wait; false when none is armed.
// nextCheck is the earliest of every agent's.
func (w *world) checkOf(agent string) (time.Time, bool) {
	r := w.roster()
	r.wmu.Lock()
	defer r.wmu.Unlock()
	if wake := r.wakes[agent]; wake != nil && wake.timer != nil {
		return wake.due, true
	}
	return time.Time{}, false
}

func (w *world) nextCheck() (time.Time, bool) {
	r := w.roster()
	r.wmu.Lock()
	defer r.wmu.Unlock()
	var next time.Time
	for _, wake := range r.wakes {
		if wake.timer != nil && (next.IsZero() || wake.due.Before(next)) {
			next = wake.due
		}
	}
	return next, !next.IsZero()
}

// advance moves the clock by d, and the roster's own timers run the rounds
// that fall due in that time, each at its time: the clock stops at each
// armed check of an agent, and at least once a second for any other timer
// (a sweep tried again), and the world waits for the rounds each one
// starts before it moves on. No event comes meanwhile, so no round may read
// the Envoy session of an agent the store owes no pointer, or send to it
// (checkIdle).
func (w *world) advance(d time.Duration) {
	target := w.clockNow().Add(d)
	var owed map[string]bool
	for now := w.clockNow(); now.Before(target); now = w.clockNow() {
		step := min(target.Sub(now), time.Second)
		if due, ok := w.nextCheck(); ok && due.Before(now.Add(step)) {
			step = max(due.Sub(now), min(time.Millisecond, target.Sub(now)))
		}
		if due, ok := w.nextCheck(); ok && !due.After(now.Add(step)) {
			w.armSingleAtCheck(due)
		}
		if owed == nil {
			owed = w.owedAgents()
		}
		calls := w.e.callsOf()
		w.rig.clock.Advance(step)
		if !w.healthy() {
			w.unhealthy = w.clockNow()
		}
		w.quiet()
		if w.checkIdle(owed, calls) {
			// A round ran: what the store owes is read again.
			owed = nil
		}
		w.forgetGoneJoins()
	}
}

// checkIdle reports whether any agent was read or sent to since calls, and
// fails the world for each such agent outside owed, the agents the store
// owed a pointer before the clock moved: with no event, only an agent owed
// a pointer may get a round (spec, #pointer-on-event).
func (w *world) checkIdle(owed map[string]bool, calls map[string]int) bool {
	now := w.e.callsOf()
	if maps.Equal(calls, now) {
		return false
	}
	for _, agent := range slices.Sorted(maps.Keys(now)) {
		if n := now[agent] - calls[agent]; n > 0 && !owed[agent] {
			w.problem("IDLE ROUND: as the clock moved to %s with no event, a round read the Envoy session of %s or sent to it %d times while the store owed it no pointer",
				w.clockNow().Format("15:04:05.000"), agent, n)
		}
	}
	return true
}

// owedAgents are the agents the store owes a pointer, or may owe one: a
// last pointer, a pointer whose send is out (its flight), lines of the
// join's meeting past its cursor, a meeting that has ended, and for a join
// that waits, any meeting it may bind to that holds a line or has ended
// (mayBind). It takes more as owed than the roster's check does (dueOf),
// never less, so an agent outside it is owed nothing.
func (w *world) owedAgents() map[string]bool {
	owed := map[string]bool{}
	last, err := w.rig.store.JoinedAgentsOwedAPointer()
	if err != nil {
		w.t.Fatal(err)
	}
	for i := range last {
		owed[last[i].Agent] = true
	}
	open, err := w.rig.store.OpenJoinedAgents()
	if err != nil {
		w.t.Fatal(err)
	}
	for i := range open {
		a := &open[i]
		mayBeOwed := a.Flight != nil
		switch {
		case mayBeOwed:
		case a.SessionID == "":
			mayBeOwed = w.mayBind(a.JoinedAt)
		default:
			s, err := w.rig.store.GetSession(a.SessionID)
			lines, linesErr := w.rig.store.SegmentsInRange(a.SessionID, a.SinceMs, math.MaxInt64)
			mayBeOwed = err != nil || s.EndedAt != nil || linesErr != nil || len(lines) > 0
		}
		if mayBeOwed {
			owed[a.Agent] = true
		}
	}
	return owed
}

// mayBind reports whether a join made at at that waits for a meeting may
// bind to one that holds a line or has ended: a meeting of the room that had
// not ended a second before at (the store's bind, FirstSessionNotEndedBy,
// which cuts at that second).
func (w *world) mayBind(at time.Time) bool {
	for _, m := range w.meetings {
		if m.test || m.failedStart || (!m.end.IsZero() && !m.end.After(at.Add(-time.Second))) {
			continue
		}
		if len(m.lines) > 0 || !m.end.IsZero() {
			return true
		}
	}
	return false
}

// forgetGoneJoins forgets the join of each agent a registry read answered
// gone, an hour or more after it was last seen, since that join was made:
// the round that read the answer ended the join (R5, applyAnswerLocked), so
// the world owes it nothing.
//
// Away an hour is not enough by itself. No round reads the registry while
// the unit's Envoy session is closed, or while the registry does not
// answer, and the roster keeps the join open until one does; the agent's
// next JOIN then binds that open join, as the world's own deliver does.
// Forgetting on the clock alone made the world expect a new join the roster
// never made (seed 463 of 600: the unit's Envoy session closed while the
// agent was away, and stayed closed past its hour).
func (w *world) forgetGoneJoins() {
	for _, joins := range []map[string]*worldJoin{w.joins, w.past} {
		for a, j := range joins {
			if w.e.goneReadOf(a) > j.answers {
				delete(joins, a)
				w.dropDue(a)
			}
		}
	}
}

// checkNamed checks each line stored while everything answered, but for
// single store faults (armSingle): once worldDueBound has passed since its
// store, a pointer Envoy stored within that bound names it to each join that
// listens. A line is due only while everything has answered since one
// interval before its store (unhealthy), single store faults aside: a fault
// before that leaves no retry wait to end after the line, and one after it
// may hold the line up. A single store fault must not: the roster checks
// again storeRetryWait after it.
func (w *world) checkNamed() {
	now := w.clockNow()
	keep := w.due[:0]
	stored := w.e.pointers()
	for i := range w.due {
		l := &w.due[i]
		if !w.unhealthy.Before(l.at.Add(-(worldInterval + time.Second))) {
			continue
		}
		if now.Sub(l.at) < worldDueBound {
			keep = append(keep, *l)
			continue
		}
		single := w.rec.singleWithin(l.at.Add(-(worldInterval + time.Second)), l.at.Add(worldDueBound))
		if single {
			w.acrossSingle++
		}
		named := false
		for i := range stored {
			p := &stored[i]
			if p.agent == l.join.agent && p.session == l.meeting && p.since < l.ms && l.ms <= p.to && p.at.Sub(l.at) <= worldDueBound {
				named = true
			}
		}
		if named {
			continue
		}
		w.problem("R3 90s%s: the line %d of %s, stored at %s, was not named to %s within one interval and the round's deadline (%s) while everything answered but single store faults (one in its wait: %v)",
			w.joinCause(&l.join, w.byID[l.meeting], l.at.Add(worldDueBound)), l.ms, l.meeting, l.at.Format("15:04:05.000"), l.join.agent, worldDueBound, single)
	}
	w.due = keep
}

func (w *world) dropDue(agent string) {
	w.due = slices.DeleteFunc(w.due, func(l dueLine) bool { return l.join.agent == agent })
}

// setPhase is the meeting the recorder's manager names to the roster, and
// the phase it is in (session.Manager.MeetingPhase).
func (w *world) setPhase(id string, phase MeetingPhase) {
	w.rig.mu.Lock()
	defer w.rig.mu.Unlock()
	w.rig.meeting, w.rig.phase = id, phase
}

func (w *world) deliver(m worldMail) {
	// The answers read before this word are applied first: a round that read
	// the agent gone ended its join, so the JOIN below makes one of its own.
	w.forgetGoneJoins()
	err := w.roster().deliver(context.Background(), m.command, m.agent, storage.MessageOrder{StreamID: "s", Seq: m.seq})
	// A JOIN, and the end of a LEAVE's hold, check the agent (wake): its
	// round runs on the roster's goroutine, and is over before the world
	// goes on.
	w.quiet()
	w.say("%s %s seq %d: %v", m.command, m.agent, m.seq, err)
	held, holds := w.held[m.agent]
	if err != nil {
		w.mail = append(w.mail, m)
		// Every refused LEAVE is held, and the hold keeps the newest one
		// (Leave, holdLocked). A hold sends the agent nothing until a word
		// at or after it comes, so no line is due to it meanwhile (line).
		if m.command == leaveText && (!holds || m.seq >= held) {
			w.held[m.agent] = m.seq
			w.dropDue(m.agent)
		}
		return
	}
	// A word sent at or after the held LEAVE ends the hold, whether it
	// applied or was applied already (releaseLocked, appliesLocked).
	if holds && m.seq >= held {
		delete(w.held, m.agent)
	}
	if m.seq < w.newest[m.agent] {
		return
	}
	// The JOIN applied the held LEAVE first, when that LEAVE was newer
	// than every word applied before it: the agent left before it joined
	// again, so the last pointers it was owed are dropped (leaveLocked).
	if m.command != leaveText && holds && m.seq >= held && held > w.newest[m.agent] {
		w.leave(m.agent)
	}
	w.newest[m.agent] = m.seq
	if m.command == leaveText {
		w.leave(m.agent)
		return
	}
	w.dropDue(m.agent)
	if old := w.joins[m.agent]; old != nil {
		if w.now != nil && old.meeting == w.now.id && w.now.endFailed() {
			// The JOIN came after an end of the meeting old listens to
			// failed: it binds old if old still waited (bindWaitingOfLocked),
			// and adds a waiting join beside it, while old keeps hearing
			// that meeting until the retry ends it (Join, pastItsEnd).
			old.waited = false
			w.past[m.agent] = old
		} else if old.meeting == "" || (w.now != nil && old.meeting == w.now.id) {
			old.waited = false // the JOIN binds its own waiting row (Join, bindWaitingOfLocked)
			return             // it has a join that has not ended
		}
	}
	// The gone answers that end it are those read after the roster wrote it
	// (answersAtJoin): the JOIN's own read of the agent's title comes
	// before that write and ends nothing, and the agent's round after it
	// may end it.
	j := &worldJoin{agent: m.agent, at: w.clockNow(), answers: w.e.answersAtJoin(m.agent)}
	// A JOIN made while an end of the meeting runs, or after one failed,
	// listens to the next meeting (N2).
	if w.now != nil && !w.now.test && !w.now.endFailed() {
		j.meeting = w.now.id
	}
	w.joins[m.agent] = j
}

// leave applies a LEAVE of agent now: its joins end, and it is owed nothing.
// Envoy judges R5 from the roster's own LEAVE write (leaveWritten), not from
// here: the roster has applied the LEAVE before this runs.
func (w *world) leave(agent string) {
	w.leaves = append(w.leaves, worldLeave{agent, w.clockNow()})
	w.dropDue(agent)
	delete(w.joins, agent)
	delete(w.past, agent)
}

// start starts a meeting, a test session if test. One in seven starts of a
// real meeting fails: the recorder cannot open its recording, so the manager
// discards the row it made — a session whose recording never started is no
// meeting, so it is discarded and not ended (session.Manager.startSession)
// — and one in four of those discards fails too, which leaves the row
// active and current to nobody. The next start's recovery retires such a
// row as discarded too, as it left no close time and no recording
// (storage.SQLiteStore.RecoverStaleSessions).
func (w *world) start(test bool) {
	m := &worldMeeting{id: fmt.Sprintf("m%02d", len(w.meetings)+1), test: test, start: w.clockNow()}
	w.meetings = append(w.meetings, m)
	w.byID[m.id] = m
	if !test && w.rng.IntN(7) == 0 {
		m.failedStart = true
		if err := w.rig.store.CreateSession(m.id, m.start); err != nil {
			w.t.Fatal(err)
		}
		if w.rng.IntN(4) == 0 {
			m.orphan = true
			w.say("the start of %s failed, and so did the discard of its row: it stays active", m.id)
			return
		}
		m.end = w.clockNow()
		if err := w.rig.store.DiscardSession(m.id); err != nil {
			w.t.Fatal(err)
		}
		w.say("the start of %s failed: its row was discarded at once", m.id)
		return
	}
	if test {
		w.rig.recordTest(m.id)
	} else {
		w.rig.record(m.id)
	}
	w.now = m
	w.say("start %s test %v", m.id, test)
	if !test {
		for _, j := range w.joins {
			if j.meeting == "" {
				j.meeting, j.waited = m.id, true
			}
		}
	}
}

// line stores a line of the meeting that records, and gives the roster the
// event of it (LinesStored), as the manager's flush does once it has stored
// lines; the rounds it starts are over before the world goes on. It may arm
// a single store fault first (armSingleAtLine).
func (w *world) line() {
	w.armSingleAtLine()
	at := w.clockNow()
	ms := w.rig.say(w.now.id, worldWords)
	w.roster().LinesStored(w.now.id)
	w.quiet()
	w.now.lines = append(w.now.lines, ms)
	if w.now.test {
		return
	}
	for _, joins := range []map[string]*worldJoin{w.joins, w.past} {
		for a, j := range joins {
			if j.meeting != w.now.id {
				continue
			}
			// The meeting holds a line now, so the agent's round may have
			// bound the join that waited for it.
			j.waited = false
			// A held LEAVE holds every pointer to the agent (deliver).
			if _, held := w.held[a]; w.e.live[a] && !w.goneFor(a, w.now.start) && !held {
				w.due = append(w.due, dueLine{join: *j, meeting: w.now.id, ms: ms, at: at})
			}
		}
	}
}

// failEnd is an end of the meeting that saved no recording after it stored
// when the recording closed: the manager keeps the meeting current and goes
// on storing its lines, and names it PhaseEndFailedRecording until a retry
// ends it at that close time. A JOIN made now waits for the next meeting,
// since this one's close time is before it; the agents already on this one
// are owed every line it still stores.
func (w *world) failEnd() {
	m := w.now
	m.closedAt = w.clockNow()
	if err := w.rig.store.RecordSessionClose(m.id, m.closedAt); err != nil {
		w.t.Fatal(err)
	}
	w.setPhase(m.id, PhaseEndFailedRecording)
	w.say("an end of %s failed after its recording closed; it goes on recording", m.id)
	w.waitOnPastTheClose(m)
}

// waitOnPastTheClose moves to the next meeting each join that waited for m,
// was made at the instant m's recording closed, and that nothing bound
// before the close: the store binds a waiting join only to a meeting that
// had not ended by the join's time (FirstSessionNotEndedBy, B5 bind-by-end),
// and a meeting whose recording closed at that very instant had. endJoinsOf
// counts by the same rule, so m's end does not expect it either; the lines
// already owed to it as m's are not owed.
//
// It reads the store for each join it moves, which fails the world when the
// roster bound that join to m after all: the move would otherwise stop the
// world expecting lines the roster owes, which no check of the world could
// then fail (worldJoin.waited is the world's own reckoning of what could
// have bound the row, and this is what proves it right).
func (w *world) waitOnPastTheClose(m *worldMeeting) {
	for a, j := range w.joins {
		if j.meeting != m.id || !j.waited || m.closedAt.After(j.at) {
			continue
		}
		open, err := w.rig.store.OpenJoinedAgents()
		if err != nil {
			w.t.Fatal(err)
		}
		for i := range open {
			if open[i].Agent == a && open[i].SessionID == m.id {
				w.t.Fatalf("seed %d: the world moved the waiting join of %s made at %s on past %s, closed at that instant, while the store has that join bound to %s: the world's reckoning of what could have bound the row is wrong",
					w.seed, a, j.at.Format("15:04:05.000"), m.id, m.id)
			}
		}
		j.meeting, j.waited = "", false
		w.due = slices.DeleteFunc(w.due, func(l dueLine) bool { return l.join.agent == a && l.meeting == m.id })
		w.say("the waiting join of %s made at %s waits on: %s closed at that instant, so it binds to the next meeting", a, j.at.Format("15:04:05.000"), m.id)
	}
}

// seal runs the sealed hook of m, and starts its refinement as the manager
// does once the hook reports its lines sealed, unless the world checks that
// no join of it is still open.
func (w *world) seal(m *worldMeeting) {
	if err := w.roster().SessionSealed(m.id); err != nil {
		w.say("seal %s: %v", m.id, err)
		w.sealsOwed = append(w.sealsOwed, m)
		return
	}
	w.say("sealed %s", m.id)
	if m.test || m.refined || len(m.lines) == 0 || w.rng.Float64() >= 0.8 {
		return
	}
	open, err := w.rig.store.OpenJoinedAgents()
	if err != nil {
		w.t.Fatal(err)
	}
	for i := range open {
		if r := &open[i]; r.SessionID == m.id {
			w.problem("REFINED WHILE OPEN: the sealed hook of %s reported its lines sealed while the join %d of %s to it was open", m.id, r.ID, r.Agent)
		}
	}
	w.rig.refine(m.id)
	segments, err := w.rig.store.SegmentsInRange(m.id, 0, math.MaxInt64)
	if err != nil {
		w.t.Fatal(err)
	}
	for _, s := range segments {
		m.refinedLines = append(m.refinedLines, s.Timestamp.UnixMilli())
	}
	m.refined, m.refinedOrder, m.refinedAt = true, w.rec.next(), w.clockNow()
	w.say("refined %s", m.id)
}

// sealOwed runs again each sealed hook that reported its meeting unsealed.
func (w *world) sealOwed() {
	owed := w.sealsOwed
	w.sealsOwed = nil
	for _, m := range owed {
		w.seal(m)
	}
}

// endMeeting ends the meeting that records, with no hook: an end that is
// retried after one failed ends it when the failed one closed its recording.
func (w *world) endMeeting() *worldMeeting {
	m := w.now
	w.now = nil
	m.end = w.clockNow()
	if !m.closedAt.IsZero() {
		m.end = m.closedAt
	}
	if err := w.rig.store.EndSession(m.id, m.end, "", ""); err != nil {
		w.t.Fatal(err)
	}
	w.setPhase("", PhaseNone)
	w.say("end %s after %d lines", m.id, len(m.lines))
	w.endJoinsOf(m)
	return m
}

// endJoinsOf ends the joins of the world that listened to m.
func (w *world) endJoinsOf(m *worldMeeting) {
	if m.test {
		return
	}
	for _, joins := range []map[string]*worldJoin{w.joins, w.past} {
		for a, j := range joins {
			if j.meeting == m.id {
				if m.end.After(j.at) {
					w.expect = append(w.expect, *j)
				}
				delete(joins, a)
			}
		}
	}
}

// end ends the meeting that records: one in seven first ends of a meeting
// fail, and one in ten ends that do not runs no hook, as when the stop came
// first, and the unit restarts. Else the sealed hook runs, and the end hook
// gives the roster the event of the end (SessionEnded), which returns at
// once: each agent owed a last pointer gets a round of its own, which the
// world waits for (quiet).
func (w *world) end() {
	if m := w.now; !m.test && m.closedAt.IsZero() && w.rng.IntN(7) == 0 {
		w.failEnd()
		return
	}
	m := w.endMeeting()
	if w.rng.Float64() < 0.1 {
		w.say("no hook for %s", m.id)
		w.restart()
		return
	}
	w.seal(m)
	w.roster().SessionEnded(m.id)
	w.quiet()
}

// restart stops the unit and starts it again on the same store. A meeting
// that recorded ends as the start's recovery ends it: at the time an end
// stored when its recording closed, else now; an active row a failed start
// left ends now (storage.SQLiteStore.RecoverStaleSessions). No hook runs for
// them.
func (w *world) restart() {
	w.say("restart")
	w.gone.Store(true)
	w.gone = &atomic.Bool{}
	w.retire(w.roster())
	w.rec.restarted()
	if w.holding != nil {
		w.holding.restarted = true
	}
	w.unhealthy = w.clockNow()
	if w.now != nil {
		m := w.now
		w.now = nil
		m.end = w.clockNow()
		if !m.closedAt.IsZero() {
			m.end = m.closedAt
		}
		if err := w.rig.store.EndSession(m.id, m.end, "", ""); err != nil {
			w.t.Fatal(err)
		}
		w.setPhase("", PhaseNone)
		w.say("the start's recovery ended %s", m.id)
		w.endJoinsOf(m)
	}
	// A failed start's active row has no close time, no recording and no
	// line, so the start's recovery retires it as discarded, not ended
	// (storage.SQLiteStore.endStaleSession).
	for _, m := range w.meetings {
		if m.orphan && m.end.IsZero() {
			m.end = w.clockNow()
			if err := w.rig.store.DiscardSession(m.id); err != nil {
				w.t.Fatal(err)
			}
			w.say("the start's recovery discarded the active row of %s", m.id)
		}
	}
	clear(w.held)
	w.rig.roster = w.newRoster()
	w.startUnit()
}

// joinRow is the row the JOIN that made j added, if the store has one: an
// open row, a row of one of the world's meetings, or a row that ended while
// it waited for a meeting (JoinedAgentsOf("")).
func (w *world) joinRow(j *worldJoin) (storage.JoinedAgent, bool) {
	rows, err := w.rig.store.OpenJoinedAgents()
	if err != nil {
		w.t.Fatal(err)
	}
	for _, id := range append([]string{""}, w.meetingIDs()...) {
		of, err := w.rig.store.JoinedAgentsOf(id)
		if err != nil {
			w.t.Fatal(err)
		}
		rows = append(rows, of...)
	}
	for i := range rows {
		if rows[i].Agent == j.agent && rows[i].JoinedAt.Equal(j.at) {
			return rows[i], true
		}
	}
	return storage.JoinedAgent{}, false
}

// meetingIDs are the ids of the world's meetings, in the order they began.
func (w *world) meetingIDs() []string {
	ids := make([]string, 0, len(w.meetings))
	for _, m := range w.meetings {
		ids = append(ids, m.id)
	}
	return ids
}

// joinCause names the fault of the world that explains why the join j heard
// less of m than R1 and R3 promise, by the name the review of #348 gives
// that finding; "" when the world injected nothing that does. A failed end
// counts when it came before the time before.
func (w *world) joinCause(j *worldJoin, m *worldMeeting, before time.Time) string {
	row, found := w.joinRow(j)
	if !found {
		return " (N-e, its JOIN made no row of its own)"
	}
	if row.SessionID == "" && !row.LeftAt.IsZero() {
		return fmt.Sprintf(" (its row ended unbound, %s, at %s)", row.LeaveReason, row.LeftAt.Format("15:04:05.000"))
	}
	if f := w.byID[row.SessionID]; f != nil && f != m {
		switch {
		case f.failedStart && f.orphan:
			return " (N-b, bound to the active row a failed start left)"
		case f.failedStart:
			return " (N-a, bound to a failed start)"
		default:
			return " (bound to another meeting)"
		}
	}
	if row.SessionID == "" {
		for _, f := range w.meetings {
			if f != m && f.orphan && !f.start.After(m.start) && (f.end.IsZero() || f.end.After(m.start)) {
				return " (N-b, waits while the active row a failed start left stands)"
			}
		}
	}
	if !m.closedAt.IsZero() && m.closedAt.Before(before) {
		return " (R-B1, after a failed end)"
	}
	return ""
}

// awayBetween reports whether agent's Envoy session stopped at any time
// from from to to.
func (w *world) awayBetween(agent string, from, to time.Time) bool {
	for _, a := range w.e.away[agent] {
		if a.stopped.Before(to) && (a.back.IsZero() || a.back.After(from)) {
			return true
		}
	}
	return false
}

// goneFor reports whether agent had been away an hour or more at at.
func (w *world) goneFor(agent string, at time.Time) bool {
	for _, a := range w.e.away[agent] {
		if !a.stopped.Add(time.Hour).After(at) && (a.back.IsZero() || a.back.After(at)) {
			return true
		}
	}
	return false
}

// stopOrReturn stops agent's Envoy session, or brings it back.
func (w *world) stopOrReturn(a string) {
	w.e.mu.Lock()
	defer w.e.mu.Unlock()
	if w.e.live[a] {
		w.e.live[a] = false
		w.e.away[a] = append(w.e.away[a], awaySpan{stopped: w.clockNow()})
		w.say("%s stops", a)
		w.dropDue(a)
		return
	}
	w.e.live[a] = true
	w.e.away[a][len(w.e.away[a])-1].back = w.clockNow()
	w.say("%s is back", a)
}

// mailAgain delivers again each JOIN and LEAVE that was refused.
func (w *world) mailAgain() {
	mail := w.mail
	w.mail = nil
	for _, m := range mail {
		w.deliver(m)
	}
}

// toggleFaults turns the faults off, or one set of them on.
func (w *world) toggleFaults() {
	if w.f.any() {
		w.f.set(0, 0, 0, 0)
	} else {
		switch w.rng.IntN(4) {
		case 0:
			w.f.set(0.15, 0, 0, 0)
		case 1:
			w.f.set(0, 0.6, 0, 0)
		case 2:
			w.f.set(0, 0, 0.3, 0.3)
		case 3:
			w.f.set(0.05, 0.3, 0.2, 0.2)
		}
	}
	w.f.mu.Lock()
	w.say("faults store %.2f lookup %.2f send %.2f lost %.2f", w.f.store, w.f.lookup, w.f.send, w.f.lost)
	w.f.mu.Unlock()
	w.unhealthy = w.clockNow()
}

// singleSpacing is the least time between two single store faults: no line's
// wait, from one interval before its store to worldDueBound after it, holds
// two of them.
const singleSpacing = worldInterval + worldDueBound + time.Second

// roundStoreCalls are the store calls an agent's check makes for a line.
var roundStoreCalls = []string{
	"OpenJoinedAgents", "JoinedAgentsOwedAPointer", "SegmentsInRange", "StoreJoinedAgentFlight", "GetSession",
	"LandJoinedAgentPointer", "UncheckedJoinedAgents",
}

// armSingle arms a single fault of the store, one of calls, while no other
// fault is on and no single fault fired within singleSpacing
// (worldFaults.once): the next call of that method the roster makes is
// refused, and nothing else fails. It replaces one armed that has not fired
// when replace is set, or when that one was armed singleSpacing ago. A
// single fault leaves the world healthy, so R3's 90 s holds across it
// (checkNamed): the roster checks again a short wait after a store fault
// (storeRetryWait).
func (w *world) armSingle(calls []string, replace bool) {
	now := w.clockNow()
	if w.f.any() || w.rec.singleWithin(now.Add(-singleSpacing), now) {
		return
	}
	once := calls[w.rng.IntN(len(calls))]
	w.f.mu.Lock()
	armed := replace || w.f.once == "" || now.Sub(w.singleArmed) > singleSpacing
	if armed {
		w.f.once, w.singleArmed = once, now
	}
	w.f.mu.Unlock()
	if armed {
		w.say("fault once: the next call of %s is refused", once)
	}
}

// armSingleAtLine arms, at one line in four, a single fault of any call the
// roster makes (armSingle): the line's own event, a JOIN, a LEAVE or a
// sweep may meet it.
func (w *world) armSingleAtLine() {
	if w.rng.IntN(4) == 0 {
		w.armSingle(append(slices.Clone(joinedStoreCalls), "AddJoinedAgentBeside"), false)
	}
}

// armSingleAtCheck arms a single fault of a call an agent's check makes
// (roundStoreCalls) for the check that falls due at due
// while a line the world checks waits for that agent: the end of the line's
// interval, where the line has waited longest. A roster that checked again
// only one interval after the fault would name that line past R3's 90 s.
func (w *world) armSingleAtCheck(due time.Time) {
	for _, l := range w.due {
		if !w.unhealthy.Before(l.at.Add(-(worldInterval + time.Second))) {
			continue
		}
		if at, ok := w.checkOf(l.join.agent); ok && at.Equal(due) {
			w.armSingle(roundStoreCalls, true)
			return
		}
	}
}

// toggleEnvoy closes the unit's Envoy session, or opens it; an open gives
// the roster its event (EnvoyOpened), which starts the rounds it held.
func (w *world) toggleEnvoy() {
	w.rig.mu.Lock()
	w.rig.open = !w.rig.open
	open := w.rig.open
	w.rig.mu.Unlock()
	w.unhealthy = w.clockNow()
	w.say("envoy open %v", open)
	if open {
		w.roster().EnvoyOpened()
		w.quiet()
	}
}

// readPage reads the page of a meeting of the world as the server does
// (Listed): it reads the Envoy session of each agent on it that no page read
// asked about in the last listedReadEvery, applies the answers, and wakes
// every agent, and the world waits for the rounds that starts.
func (w *world) readPage() {
	if len(w.meetings) == 0 {
		return
	}
	m := w.meetings[len(w.meetings)-1-w.rng.IntN(min(len(w.meetings), 3))]
	rows, err := w.roster().Listed(context.Background(), m.id)
	w.quiet()
	w.forgetGoneJoins()
	agents := make([]string, 0, len(rows))
	for i := range rows {
		agents = append(agents, rows[i].Agent)
	}
	w.say("the page of %s lists %v (%v)", m.id, agents, err)
}

// act runs one step of the world under the wall-clock bound, and checks the
// world after it.
func (w *world) act(name string, bound time.Duration, step func()) {
	w.steps++
	done := watchStep(fmt.Sprintf("random world seed %d, step %d (%s)", w.seed, w.steps, name), bound)
	defer done()
	step()
	w.check()
}

// step takes one random step.
func (w *world) step(agents []string) {
	a := agents[w.rng.IntN(len(agents))]
	switch p := w.rng.IntN(100); {
	case p < 23:
		d := time.Duration(1+w.rng.IntN(40000)) * time.Millisecond
		w.act("advance "+d.String(), worldStepBound, func() { w.advance(d) })
	case p < 28:
		d := time.Duration(20+w.rng.IntN(80)) * time.Minute
		w.act("advance "+d.String(), worldStepBound, func() { w.advance(d) })
	case p < 42:
		if w.now == nil {
			test := w.rng.IntN(8) == 0
			w.act("start a meeting", worldStepBound, func() { w.start(test) })
		} else {
			w.act("a line", worldStepBound, w.line)
		}
	case p < 58:
		if w.now != nil {
			w.act("a line", worldStepBound, w.line)
		}
	case p < 68:
		if w.now != nil {
			w.act("end "+w.now.id, worldStepBound, w.end)
		}
	case p < 78:
		if w.e.live[a] {
			w.seq++
			m := worldMail{joinText, a, w.seq}
			w.act("JOIN from "+a, worldStepBound, func() { w.deliver(m) })
		}
	case p < 81:
		if w.e.live[a] {
			w.seq++
			m := worldMail{leaveText, a, w.seq}
			w.act("LEAVE from "+a, worldStepBound, func() { w.deliver(m) })
		}
	case p < 85:
		w.act("deliver the refused messages again", worldStepBound, w.mailAgain)
	case p < 89:
		w.act("stop or bring back "+a, worldStepBound, func() { w.stopOrReturn(a) })
	case p < 91:
		w.act("close or open Envoy", worldStepBound, w.toggleEnvoy)
	case p < 94:
		w.act("turn faults on or off", worldStepBound, w.toggleFaults)
	case p < 95:
		if w.now == nil {
			w.act("restart", worldStepBound, w.restart)
		}
	case p < 96:
		w.act("run the owed sealed hooks again", worldStepBound, w.sealOwed)
	case p < 97:
		w.act("read a page", worldStepBound, w.readPage)
	default:
		// The hold's own bound covers every event it runs, each under a
		// bound of its own, so a hang inside one names that event first.
		w.act("hold the next send to "+a, 8*worldStepBound, func() { w.holdASend(agents, a) })
	}
}

// holdASend holds the next send to agent open, in whatever round makes it,
// one an event started or one a timer of the roster's started
// (startARound). While Envoy holds it the world does one to four other
// things, each of which waits for every round but the held one (quiet);
// then Envoy stores the send or not and answers, and the world waits for
// that round's end and for every round after it.
func (w *world) holdASend(agents []string, agent string) {
	h := w.e.holdNext(agent, w.rng.IntN(2) == 0)
	hold := &worldHold{send: h, roster: w.roster()}
	w.holding = hold
	func() {
		stop := watchStep(fmt.Sprintf("random world seed %d, step %d: a round, until its send to %s is held or no round runs", w.seed, w.steps, agent), worldStepBound)
		defer stop()
		hold.what = w.startARound(agent)
	}()
	if !sendTaken(h) {
		// No round runs, so none can take the hold now.
		w.holding = nil
		w.e.dropHold()
		w.say("%s sent nothing to %s, so no send was held", hold.what, agent)
		return
	}
	hold.events = nil
	heldAt := w.clockNow()
	w.say("Envoy holds the send to %s in %s", agent, hold.what)
	for i := range 1 + w.rng.IntN(4) {
		name := fmt.Sprintf("random world seed %d, step %d, event %d while the send to %s in %s is held", w.seed, w.steps, i+1, agent, hold.what)
		func() {
			stop := watchStep(name, worldStepBound)
			defer stop()
			w.whileHeld(agents)
			if w.clockNow().Sub(heldAt) > worldRoundWait {
				// Held past the round's deadline (below).
				w.unhealthy = w.clockNow()
			}
			w.check()
		}()
	}
	var outcome heldOutcome
	switch r := w.rng.IntN(10); {
	case hold.restarted:
		// The unit that sent it has stopped: what Envoy does with the
		// request still on its way, nobody hears.
		outcome = heldOutcome{store: w.rng.IntN(2) == 0, err: errUnitGone}
	case h.storeFirst && r < 8, !h.storeFirst && r < 7:
		outcome = heldOutcome{store: true}
	case h.storeFirst, r < 8:
		outcome = heldOutcome{store: true, err: errors.New("the answer was lost")}
	default:
		outcome = heldOutcome{err: errors.New("the send was refused")}
	}
	w.f.refuseLanding(hold.refuse)
	from := w.rec.next()
	w.say("Envoy lets the send to %s go: stored %v, answer %v", agent, outcome.store || h.storeFirst, outcome.err)
	w.holding = nil
	h.release <- outcome
	func() {
		stop := watchStep(fmt.Sprintf("random world seed %d, step %d: %s, after its held send to %s was let go", w.seed, w.steps, hold.what, agent), worldStepBound)
		defer stop()
		// A roster a restart stopped while it held the send finishes
		// shutting down once that send's round is over.
		if hold.stopped != nil {
			<-hold.stopped
		}
		w.quiet()
	}()
	to := w.rec.next()
	// A refused send, a lost answer and a refused landing are faults like
	// any other: no line is due within 90 s across them. So is a hold
	// longer than the round's deadline: the unit cuts such a send on its
	// own clock (agentRoundWait), which the world's Envoy does not see.
	if outcome.err != nil || len(hold.refuse) > 0 || w.clockNow().Sub(heldAt) > worldRoundWait {
		w.unhealthy = w.clockNow()
	}
	w.f.refuseLanding(nil)
	w.e.dropHold()
	refused, _ := w.rec.between(from, to)
	w.e.mu.Lock()
	if p := w.e.byKey[h.key]; p != nil {
		p.held, p.whileHeld, p.refusedLanding = true, hold.events, refused
	}
	w.e.mu.Unlock()
}

// startARound gives the roster an event or a timer that may start a round
// of agent, and says which. One time in four while a meeting records, it is
// that meeting's end (SessionEnded); else one of what can be done now: the
// clock moves to agent's armed check, a line is stored (LinesStored), the
// unit's Envoy session opens (EnvoyOpened), or agent sends a JOIN.
func (w *world) startARound(agent string) string {
	if w.now != nil && !w.now.endFailed() && w.rng.IntN(4) == 0 {
		m := w.endMeeting()
		w.seal(m)
		w.roster().SessionEnded(m.id)
		w.quiet()
		return "the round the end of " + m.id + " started"
	}
	var ways []string
	if _, armed := w.checkOf(agent); armed {
		ways = append(ways, "timer", "timer")
	}
	if w.now != nil {
		ways = append(ways, "line", "line")
	}
	if !w.rig.envoyOpen() {
		ways = append(ways, "open")
	}
	if w.e.live[agent] {
		ways = append(ways, "join")
	}
	if len(ways) == 0 {
		return "no event and no timer"
	}
	switch ways[w.rng.IntN(len(ways))] {
	case "timer":
		due, _ := w.checkOf(agent)
		w.advance(due.Sub(w.clockNow()))
		return "the round its check armed for " + due.Format("15:04:05.000") + " started"
	case "line":
		id := w.now.id
		w.line()
		return "the round a line of " + id + " started"
	case "open":
		w.toggleEnvoy()
		return "the round the open of the unit's Envoy session started"
	default:
		w.seq++
		w.deliver(worldMail{joinText, agent, w.seq})
		return "the round a JOIN from " + agent + " started"
	}
}

// whileHeld is one thing the world does while Envoy holds a send open.
func (w *world) whileHeld(agents []string) {
	a := agents[w.rng.IntN(len(agents))]
	switch p := w.rng.IntN(100); {
	case p < 18:
		if w.now != nil {
			w.line()
		} else {
			w.start(false)
		}
	case p < 36:
		if w.now != nil {
			w.end()
		} else {
			w.sealOwed()
		}
	case p < 44:
		w.sealOwed()
	case p < 60:
		w.refuseLanding()
	case p < 68:
		w.restart()
	case p < 80:
		if w.e.live[a] {
			w.seq++
			command := joinText
			if w.rng.IntN(3) == 0 {
				command = leaveText
			}
			w.deliver(worldMail{command, a, w.seq})
		}
	case p < 88:
		w.advance(time.Duration(1+w.rng.IntN(5000)) * time.Millisecond)
	case p < 92:
		// The clock moves to the next armed check: a round of another
		// agent, which its timer starts, runs beside the held send, and one
		// of the held agent waits for the round that holds it.
		if due, armed := w.nextCheck(); armed {
			w.advance(due.Sub(w.clockNow()))
		} else {
			w.stopOrReturn(a)
		}
	case p < 94:
		w.readPage()
	default:
		w.stopOrReturn(a)
	}
}

// refuseLanding picks the store calls the held send's landing finds refused:
// every one, one time in four, else each with a chance of three in ten.
func (w *world) refuseLanding() {
	names := map[string]bool{}
	if w.rng.IntN(4) == 0 {
		names[""] = true
	} else {
		for _, n := range joinedStoreCalls {
			if w.rng.Float64() < 0.3 {
				names[n] = true
			}
		}
	}
	w.holding.refuse = names
	list := slices.Sorted(maps.Keys(names))
	w.say("the store will refuse %q as the held send lands", list)
}

// settle stops every fault, opens the unit's Envoy session, delivers each
// refused message, ends the meeting, seals each meeting whose seal is owed,
// and lets four intervals pass.
func (w *world) settle() {
	w.f.set(0, 0, 0, 0)
	w.rig.mu.Lock()
	opened := !w.rig.open
	w.rig.open = true
	w.rig.mu.Unlock()
	w.unhealthy = w.clockNow()
	if opened {
		w.say("envoy open true")
		w.roster().EnvoyOpened()
		w.quiet()
	}
	for range 3 {
		mail := w.mail
		w.mail = nil
		slices.SortFunc(mail, func(a, b worldMail) int { return int(a.seq) - int(b.seq) })
		for _, m := range mail {
			w.deliver(m)
		}
	}
	if w.now != nil {
		m := w.endMeeting()
		w.seal(m)
		w.roster().SessionEnded(m.id)
		w.quiet()
	}
	for range 3 {
		w.sealOwed()
	}
	w.say("settled")
	w.advance(4 * worldInterval)
}

// check checks the world after a step.
func (w *world) check() {
	w.checkNamed()
	byJoin := map[int64][]storedPointer{}
	stored := w.e.pointers()
	for i := range stored {
		p := &stored[i]
		m := w.byID[p.session]
		switch {
		case m == nil:
			w.problem("UNKNOWN SESSION: a pointer to %s names the session %q, which the world never made", p.agent, p.session)
			continue
		case p.join == 0:
			w.problem("KEY: the key of the pointer to %s of %s over (%d,%d] names no join", p.agent, p.session, p.since, p.to)
			continue
		case m.test:
			w.problem("TEST SESSION: a pointer of the test session %s went to %s", m.id, p.agent)
		case m.failedStart:
			w.problem("NO MEETING%s: a pointer of %s, whose recording never started, went to %s (join %d, ended %v, %d lines)", failedStartCause(m), m.id, p.agent, p.join, p.ended, p.lines)
		}
		// A pointer Envoy stored after the refinement may count the lines
		// the refinement left: the round that counted may have come after it.
		refinedFirst := m.refined && p.order > m.refinedOrder && countIn(m.refinedLines, p.since, p.to) == p.lines
		if n := countIn(m.lines, p.since, p.to); n != p.lines && !refinedFirst {
			w.problem("R3 COUNT: the pointer of %s to %s over (%d,%d] ended %v says %d lines, the room spoke %d there", p.session, p.agent, p.since, p.to, p.ended, p.lines, n)
		}
		byJoin[p.join] = append(byJoin[p.join], *p)
	}
	for join, ps := range byJoin {
		w.checkJoin(join, ps)
	}
	w.checkMeetingOrder(stored)
	open, err := w.rig.store.OpenJoinedAgents()
	if err != nil {
		w.t.Fatal(err)
	}
	for i := range open {
		r := &open[i]
		if m := w.byID[r.SessionID]; m != nil && m.refined {
			w.problem("OPEN AFTER REFINEMENT: the join %d of %s is open and bound to %s, whose refinement has started", r.ID, r.Agent, m.id)
		}
	}
}

// checkMeetingOrder checks each agent's pointers in the order Envoy stored
// them: an agent hears every pointer of a meeting before the first pointer
// of a meeting that began after it, since a round plans the oldest
// obligation first and stops at the first pointer that does not go
// (agentWorkLocked, sendAgent), and a failed one goes again before any
// newer. The one exception is a held send whose unit restarted while Envoy
// held it: a request still on its way from a unit that has stopped lands
// when it lands, and no roster orders it.
func (w *world) checkMeetingOrder(stored []storedPointer) {
	index := map[string]int{}
	for i, m := range w.meetings {
		index[m.id] = i
	}
	newest := map[string]*storedPointer{}
	for i := range stored {
		p := &stored[i]
		at, known := index[p.session]
		if !known || (p.held && slices.Contains(p.whileHeld, "restart")) {
			continue
		}
		q := newest[p.agent]
		if q != nil && index[q.session] > at {
			w.problem("ORDER OF MEETINGS: %s got %s of %s after %s of %s, which began later", p.agent, describe(p), p.session, describe(q), q.session)
		}
		if q == nil || at > index[q.session] {
			newest[p.agent] = p
		}
	}
}

// checkJoin checks the pointers one join was sent, in the order Envoy stored
// them.
func (w *world) checkJoin(join int64, ps []storedPointer) {
	m := w.byID[ps[0].session]
	last := -1
	for i := range ps {
		p := &ps[i]
		if last >= 0 {
			w.problem("ORDER: the join %d of %s got a pointer of %s over (%d,%d] ended %v after its last pointer", join, p.agent, p.session, p.since, p.to, p.ended)
		}
		if p.ended && last < 0 {
			last = i
		}
		for k := i + 1; k < len(ps); k++ {
			q := &ps[k]
			if twice := countIn(m.lines, max(p.since, q.since), min(p.to, q.to)); twice > 0 {
				w.problem("NAMED TWICE (%s): %d lines of %s were named to the join %d of %s by %s and again by %s",
					w.whyTwice(p, q), twice, m.id, join, p.agent, describe(p), describe(q))
			}
		}
	}
	if last < 0 {
		return
	}
	rows, err := w.rig.store.JoinedAgentsOf(m.id)
	if err != nil {
		w.t.Fatal(err)
	}
	for i := range rows {
		r := &rows[i]
		// A join whose agent went away while it listened is owed nothing
		// more (R5).
		if r.ID != join || r.LeaveReason != storage.LeaveMeetingEnded || w.awayBetween(r.Agent, r.JoinedAt, m.end) {
			continue
		}
		unnamed, afterClose := 0, 0
		for _, ms := range m.lines {
			named := false
			for i := range ps {
				named = named || (ps[i].since < ms && ms <= ps[i].to)
			}
			if !named {
				unnamed++
				if !m.closedAt.IsZero() && ms >= m.closedAt.UnixMilli() {
					afterClose++
				}
			}
		}
		if unnamed == 0 {
			continue
		}
		cause := ""
		switch {
		case afterClose == unnamed:
			cause = " (R-B1, lines stored after a failed end)"
		case m.refined && ps[0].order > m.refinedOrder:
			cause = " (its first pointer came after the refinement)"
		}
		w.problem("R3 UNNAMED%s: the join %d of %s listened to %s through its end and its last pointer is stored, but %d of its %d lines were named by none of its pointers", cause, join, r.Agent, m.id, unnamed, len(m.lines))
	}
}

// whyTwice says what came between two pointers that named a line twice.
func (w *world) whyTwice(first, second *storedPointer) string {
	refused, restarted := w.rec.between(first.order, second.order)
	switch {
	case !first.answered:
		return "the first one's answer was lost"
	case first.held && slices.Contains(first.refusedLanding, "LandJoinedAgentPointer"):
		return "the landing write was refused as the held pointer landed"
	case restarted || (first.held && slices.ContainsFunc(first.whileHeld, func(e string) bool { return e == "restart" })):
		return "a restart came between them"
	case len(refused) > 0:
		return "after refused " + strings.Join(refused, ", ")
	default:
		return "no injected fault came between them"
	}
}

// describe names a pointer in a problem.
func describe(p *storedPointer) string {
	kind := "live"
	if p.ended {
		kind = "last"
	}
	s := fmt.Sprintf("the %s pointer over (%d,%d]", kind, p.since, p.to)
	if p.held {
		s += fmt.Sprintf(" (held while %q; the landing found %q refused)", p.whileHeld, p.refusedLanding)
	}
	return s
}

// failedStartCause names the finding a failed start's row is evidence of:
// N-a when the manager ended the row at once, N-b when it stayed active.
func failedStartCause(m *worldMeeting) string {
	if m.orphan {
		return " (N-b)"
	}
	return " (N-a)"
}

// countIn is how many of lines are in (since, to].
func countIn(lines []int64, since, to int64) int64 {
	n := int64(0)
	for _, ms := range lines {
		if since < ms && ms <= to {
			n++
		}
	}
	return n
}

// checkEnd checks what must have arrived once everything has answered for
// four intervals.
func (w *world) checkEnd() {
	if len(w.mail) > 0 || len(w.sealsOwed) > 0 {
		w.problem("SETTLE: after everything answers, %d messages are still refused and %d meetings are not sealed", len(w.mail), len(w.sealsOwed))
	}
	owed, err := w.rig.store.JoinedAgentsOwedAPointer()
	if err != nil || len(owed) > 0 {
		w.problem("R3 OWED: %d last pointers are still owed after four good intervals (%v)", len(owed), err)
	}
	open, err := w.rig.store.OpenJoinedAgents()
	if err != nil {
		w.t.Fatal(err)
	}
	for i := range open {
		if r := &open[i]; r.SessionID != "" {
			w.problem("R5 OPEN: the join of %s to the ended meeting %s is still open", r.Agent, r.SessionID)
		}
	}
	stored := w.e.pointers()
	for _, m := range w.meetings {
		w.checkMeetingEnd(m, stored)
	}
	for _, b := range w.e.bad {
		w.problem("%s", b)
	}
}

// checkMeetingEnd checks one meeting's page and the pointers its joins got.
func (w *world) checkMeetingEnd(m *worldMeeting, stored []storedPointer) {
	rows, err := w.rig.store.JoinedAgentsOf(m.id)
	if err != nil {
		w.t.Fatal(err)
	}
	listed := map[string]bool{}
	for i := range rows {
		r := &rows[i]
		listed[r.Agent] = true
		if m.test {
			w.problem("TEST SESSION: the test session %s lists %s", m.id, r.Agent)
		}
		if m.failedStart {
			w.problem("NO MEETING%s: %s, whose recording never started, lists %s", failedStartCause(m), m.id, r.Agent)
		}
	}
	if m.test || m.failedStart {
		return
	}
	for _, j := range w.expect {
		if j.meeting != m.id {
			continue
		}
		// Only an agent that was there from its join to the end.
		there := true
		for _, a := range w.e.away[j.agent] {
			if a.back.IsZero() || a.back.After(j.at) {
				there = false
			}
		}
		if !there {
			continue
		}
		if !listed[j.agent] {
			w.problem("R1%s: %s joined at %s and was live throughout, but %s (began %s) does not list it",
				w.joinCause(&j, m, m.end.Add(time.Millisecond)), j.agent, j.at.Format("15:04:05.000"), m.id, m.start.Format("15:04:05.000"))
			continue
		}
		leftLater := slices.ContainsFunc(w.leaves, func(l worldLeave) bool { return l.agent == j.agent && !l.at.Before(j.at) })
		if leftLater {
			continue
		}
		last := false
		named := map[int64]bool{}
		for i := range stored {
			p := &stored[i]
			if p.agent != j.agent || p.session != m.id {
				continue
			}
			last = last || p.ended
			for _, ms := range m.lines {
				if p.since < ms && ms <= p.to {
					named[ms] = true
				}
			}
		}
		if !last {
			w.problem("R3 NO LAST POINTER%s: %s never got the last pointer of %s", w.joinCause(&j, m, m.end.Add(time.Millisecond)), j.agent, m.id)
		} else if len(named) != len(m.lines) {
			w.problem("R3 TOLD%s: %s was told of %d of the %d lines of %s", w.joinCause(&j, m, m.end.Add(time.Millisecond)), j.agent, len(named), len(m.lines), m.id)
		}
	}
}

// timeline is the world's own account of what happened, for a world that
// broke a rule: every meeting with the times of its start, its close, its
// end, its seal and its refinement, the lines it stored before and after the
// refinement; every join the store holds, with the meeting it was bound to
// and when it ended; and every pointer Envoy stored, in order, with its
// range. It answers, for a line in no pointer, which of the two came first:
// the pointer's range or the refinement that replaced the line it names.
func (w *world) timeline() string {
	var b strings.Builder
	at := func(t time.Time) string {
		if t.IsZero() {
			return "-"
		}
		return t.Format("15:04:05.000")
	}
	b.WriteString("meetings (start, close of a failed end, end, refinement, lines):\n")
	for _, m := range w.meetings {
		kind := ""
		switch {
		case m.test:
			kind = " test session"
		case m.orphan:
			kind = " the start failed and its row stayed active"
		case m.failedStart:
			kind = " the start failed"
		}
		refined := "-"
		if m.refined {
			refined = fmt.Sprintf("%s (order %d), its lines after it %v", at(m.refinedAt), m.refinedOrder, m.refinedLines)
		}
		fmt.Fprintf(&b, "  %s%s start %s close %s end %s refined %s\n    lines as the room spoke them %v\n",
			m.id, kind, at(m.start), at(m.closedAt), at(m.end), refined, m.lines)
	}
	b.WriteString("joins the store holds (agent, joined, meeting, left, reason, owed):\n")
	rows, err := w.rig.store.OpenJoinedAgents()
	if err != nil {
		fmt.Fprintf(&b, "  read the open joins: %v\n", err)
	}
	for _, m := range w.meetings {
		of, err := w.rig.store.JoinedAgentsOf(m.id)
		if err != nil {
			fmt.Fprintf(&b, "  read the joins of %s: %v\n", m.id, err)
			continue
		}
		rows = append(rows, of...)
	}
	for i := range rows {
		r := &rows[i]
		owed := "-"
		if r.Owed != nil {
			owed = fmt.Sprintf("(%d,%d] %d lines", r.Owed.SinceMs, r.Owed.ToMs, r.Owed.Lines)
		}
		fmt.Fprintf(&b, "  join %d %s joined %s meeting %q left %s %q since_ms %d owed %s\n",
			r.ID, r.Agent, at(r.JoinedAt), r.SessionID, at(r.LeftAt), r.LeaveReason, r.SinceMs, owed)
	}
	b.WriteString("the binds and ends of joins, as the rosters logged them:\n")
	for _, line := range w.rec.lines() {
		if strings.Contains(line, "listens to the meeting") || strings.Contains(line, "joined the meeting") || strings.Contains(line, "in the meeting") {
			fmt.Fprintf(&b, "  %s\n", strings.TrimSpace(line))
		}
	}
	b.WriteString("the pointers Envoy stored, in order:\n")
	stored := w.e.pointers()
	for i := range stored {
		p := &stored[i]
		fmt.Fprintf(&b, "  order %d at %s to %s join %d of %s over (%d,%d] %d lines ended %v answered %v held %v\n",
			p.order, at(p.at), p.agent, p.join, p.session, p.since, p.to, p.lines, p.ended, p.answered, p.held)
	}
	return b.String()
}

// worldsToRun is how many worlds run and the first one's seed.
func worldsToRun(t *testing.T) (count, from int) {
	count, from = 50, 1
	for name, v := range map[string]*int{"GW_RANDOM_WORLDS": &count, "GW_RANDOM_WORLDS_FROM": &from} {
		if s := os.Getenv(name); s != "" {
			n, err := strconv.Atoi(s)
			if err != nil || n < 1 {
				t.Fatalf("%s=%q is no positive whole number", name, s)
			}
			*v = n
		}
	}
	return count, from
}

// newWorldEnvoy is the Envoy of a world whose faults are f, with nothing in
// it yet.
func newWorldEnvoy(f *worldFaults, rec *worldRecord, now func() time.Time) *worldEnvoy {
	return &worldEnvoy{
		f: f, rec: rec, now: now, live: map[string]bool{}, away: map[string][]awaySpan{},
		flights: map[worldFlight][]uint64{}, words: map[string][]worldWord{}, goneRead: map[string]uint64{}, byKey: map[string]*storedPointer{},
		calls: map[string]int{}, joinAnswers: map[string]uint64{},
	}
}

// runWorld runs the world of seed and gives back its problems, its record,
// its timeline, and how many meetings it held, how many it refined, how
// many pointers Envoy stored, and how many lines it checked for R3's 90 s
// across a single store fault.
func runWorld(t *testing.T, seed int) (problems, record []string, timeline string, meetings, refined, pointers, acrossSingle int) {
	rng := rand.New(rand.NewPCG(uint64(seed), 1))
	rig := newJoinRig(t, "")
	rig.clock.Advance(3 * time.Hour)
	f := &worldFaults{seed: uint64(seed), made: map[string]uint64{}}
	rec := &worldRecord{now: rig.clock.Now}
	e := newWorldEnvoy(f, rec, rig.clock.Now)
	w := &world{
		t: t, seed: seed, rig: rig, f: f, rec: rec, e: e, rng: rng, gone: &atomic.Bool{},
		byID: map[string]*worldMeeting{}, newest: map[string]uint64{}, joins: map[string]*worldJoin{}, past: map[string]*worldJoin{}, held: map[string]uint64{},
		seen: map[string]bool{},
	}
	w.cfg = rig.roster.cfg
	w.cfg.Logf = rec.logf
	w.cfg.Interval = worldInterval
	rig.roster = w.newRoster()
	agents := []string{"a1", "a2", "a3"}
	for _, a := range agents {
		e.live[a] = true
	}
	w.startUnit()
	for range 160 {
		w.step(agents)
	}
	w.act("settle", 2*worldStepBound, w.settle)
	w.act("the checks after four good intervals", worldStepBound, w.checkEnd)
	for _, m := range w.meetings {
		if !m.failedStart {
			meetings++
		}
		if m.refined {
			refined++
		}
	}
	return w.problems, rec.lines(), w.timeline(), meetings, refined, len(e.pointers()), w.acrossSingle
}

// TestRandomWorldsKeepTheRostersRules fails if any random world breaks a rule
// the world checks (the comment at the top of this file). Each problem names
// its kind; the test's log ends with each kind and the seeds of the worlds
// that reached it. A seed is reproduced by running that seed alone:
// GW_RANDOM_WORLDS_FROM=<seed> GW_RANDOM_WORLDS=1 GW_RANDOM_WORLDS_LOG=1.
func TestRandomWorldsKeepTheRostersRules(t *testing.T) {
	runParallel(t)
	count, from := worldsToRun(t)
	kinds := map[string][]int{}
	var meetings, refined, pointers, acrossSingle int
	for seed := from; seed < from+count; seed++ {
		t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
			problems, record, timeline, m, r, p, s := runWorld(t, seed)
			meetings, refined, pointers, acrossSingle = meetings+m, refined+r, pointers+p, acrossSingle+s
			if len(problems) == 0 {
				return
			}
			for _, p := range problems {
				kind, _, _ := strings.Cut(p, ":")
				if !slices.Contains(kinds[kind], seed) {
					kinds[kind] = append(kinds[kind], seed)
				}
			}
			t.Errorf("seed %d broke the roster's rules:\n%s\nwhat happened in it:\n%s", seed, strings.Join(problems, "\n"), timeline)
			if os.Getenv("GW_RANDOM_WORLDS_LOG") != "" {
				t.Logf("the world of seed %d:\n%s", seed, strings.Join(record, "\n"))
			}
		})
	}
	t.Logf("%d worlds from seed %d: %d meetings (%d refined), %d pointers stored, %d lines checked for R3's 90 s across a single store fault", count, from, meetings, refined, pointers, acrossSingle)
	if count >= 50 && acrossSingle == 0 {
		t.Errorf("no line of %d worlds was checked for R3's 90 s across a single store fault, so that check proves nothing", count)
	}
	for _, kind := range slices.Sorted(maps.Keys(kinds)) {
		t.Logf("KIND %s: %d worlds, seeds %v", kind, len(kinds[kind]), kinds[kind])
	}
}

// TestTheSealedHookRefusesAMeetingWhoseJoinIsStillOpen fails if the sealed
// hook reports a meeting's lines sealed while a join of that meeting is
// open. The manager runs the hook only after the meeting's end is written
// (session.Manager.endSession), and the hook's sweep ends every open join of
// an ended meeting first, so the random worlds never reach the hook's own
// check of the open joins, and cutting it changed none of them. Here the
// meeting still records when the hook runs: the one state in which that
// check, and nothing before it, refuses the hook.
func TestTheSealedHookRefusesAMeetingWhoseJoinIsStillOpen(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("m1")
	rig.join("agent-1")
	rig.say("m1", "a line")
	open, err := rig.store.OpenJoinedAgents()
	if err != nil || len(open) != 1 || open[0].SessionID != "m1" {
		t.Fatalf("control: the open joins are %+v (%v), want agent-1's, bound to m1", open, err)
	}
	if err := rig.roster.SessionSealed("m1"); err == nil {
		t.Fatal("the sealed hook reported the lines of m1 sealed while the join of agent-1 to it is open")
	}
}

// TestALivePointerThatLandsLateLeavesTheLastPointerAsItWas fails if a live
// pointer that lands after its join ended changes the last pointer the end
// fixed, whatever range that last pointer holds. The end fixes the last
// range from where the flight ends (sinceOf), so a live pointer's landing has
// nothing to give it: the landing write moves the cursor and clears the
// flight (landFlight, storage.SQLiteStore.LandJoinedAgentPointer), and only
// the landing of a last pointer forgets what the join is owed.
//
// It is R6's test of the base-equality guard of raiseOwedLocked (control
// m-guard941), ported to the stored flight. R3 deleted the raise, and the
// guard with it: no landing rewrites a last pointer now. What stands between
// a live landing and the last pointer is landFlight's own check that the
// pointer it landed is a last one before it forgets the owed range. The
// state is built in the store, a live flight kept across a "meeting ended"
// end, and landFlight is called on it; the two owed ranges are R6's, one
// that begins after the live pointer and one that ends inside it.
func TestALivePointerThatLandsLateLeavesTheLastPointerAsItWas(t *testing.T) {
	runParallel(t)
	for _, c := range []struct {
		name string
		owed storage.OwedPointer
	}{
		{"the last pointer begins after the live pointer", storage.OwedPointer{SinceMs: 100, ToMs: 200, Lines: 2}},
		{"the last pointer ends before the live pointer does", storage.OwedPointer{SinceMs: 0, ToMs: 40, Lines: 1}},
	} {
		t.Run(c.name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			rig.record("m1")
			rig.join("agent-1")
			join := rig.openJoin("agent-1")
			// A live pointer of the same join and meeting is out: its flight
			// is on the row, and the end for the meeting keeps it.
			live := pointer{join: join.ID, agent: "agent-1", sessionID: "m1", since: 0, to: 50, lines: 1}
			if stored, err := rig.store.StoreJoinedAgentFlight(join.ID, "m1", storage.PointerFlight{SinceMs: live.since, ToMs: live.to, Lines: live.lines}); err != nil || !stored {
				t.Fatalf("control: the flight of the live pointer was not written (%v, %v)", stored, err)
			}
			rig.endWrite("m1")
			if err := rig.store.EndJoinedAgent(join.ID, rig.clock.Now(), storage.LeaveMeetingEnded, &c.owed); err != nil {
				t.Fatal(err)
			}
			rig.roster.landFlight(live)
			owed, err := rig.store.JoinedAgentsOwedAPointer()
			if err != nil {
				t.Fatal(err)
			}
			if len(owed) != 1 || owed[0].Owed == nil {
				// The landing forgot the last pointer. That breaks the
				// rule the range check below states, and leaves no range to
				// compare, so it is reported in that check's words.
				t.Errorf("the last pointer of agent-1 is no longer owed (the joins owed one: %+v); the live pointer over (0,50] landed after the end fixed it, so it must stay (%d,%d] %d lines",
					owed, c.owed.SinceMs, c.owed.ToMs, c.owed.Lines)
				return
			}
			if owed[0].Flight != nil || owed[0].SinceMs != live.to {
				t.Fatalf("control: the live pointer did not land (flight %+v, cursor %d), so its landing was never tried against the last pointer", owed[0].Flight, owed[0].SinceMs)
			}
			if *owed[0].Owed != c.owed {
				t.Errorf("the last pointer of agent-1 is (%d,%d] %d lines; the live pointer over (0,50] landed after the end fixed it, so it must stay (%d,%d] %d lines",
					owed[0].Owed.SinceMs, owed[0].Owed.ToMs, owed[0].Owed.Lines, c.owed.SinceMs, c.owed.ToMs, c.owed.Lines)
			}
		})
	}
}

// TestTheWorldsJudgeOfR5OrdersEachSendByItsFlightWrite fails if the random
// worlds' judge of R5 (worldEnvoy.send) passes a send it must fail, or fails
// one it must pass, on orders of the roster's writes built by hand. The
// worlds rarely put a LEAVE between a round's plan and its flight write, so
// a roster cut to send after a LEAVE can run hundreds of worlds without the
// order arising; this shows the judge live on each order, whatever the
// worlds reach. The steps are the roster's writes as the world's store
// reports them, a flight (f), a LEAVE (l) and a JOIN that adds a join (j),
// and the sends of the one pointer, one Envoy stores (s) and one it refuses
// (r).
func TestTheWorldsJudgeOfR5OrdersEachSendByItsFlightWrite(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	p := pointer{join: 7, agent: "a1", sessionID: "m1", since: 100, to: 200, lines: 2, ended: true}
	req := &envoy.SendRequest{Target: p.agent, Message: rig.roster.pointerText(p), Reply: envoy.ReplyNone, IdempotencyKey: pointerKey(p)}
	flight := worldFlight{p.join, p.sessionID, p.since, p.to, p.ended}
	for _, c := range []struct {
		steps string
		r5    bool
		why   string
	}{
		{"fs", false, "control: the agent never left"},
		{"fls", false, "the flight was written before the LEAVE, so the pointer was on its way (seed 435)"},
		{"lfs", true, "the flight was written after the LEAVE"},
		{"ls", true, "no flight was written for this send, and the agent has left"},
		{"frls", true, "the refused send took the flight's beat, so the send after the LEAVE has none"},
		{"ffrls", true, "one send takes every beat of its pointer: the older flight write does not excuse a later send"},
		{"fsls", false, "Envoy stored this send under its key already, so it reaches no one again"},
		{"lfjs", true, "the flight was written while the agent had left; its JOIN after that does not excuse it"},
		{"ljfs", false, "the agent joined again before the flight was written"},
		{"lfls", true, "a second LEAVE keeps the first one's beat, so the flight between them is after a LEAVE"},
	} {
		t.Run(c.steps, func(t *testing.T) {
			e := newWorldEnvoy(&worldFaults{made: map[string]uint64{}}, &worldRecord{now: rig.clock.Now}, rig.clock.Now)
			for _, step := range c.steps {
				switch step {
				case 'f':
					e.flightWritten(flight)
				case 'l':
					e.leaveWritten(p.agent)
				case 'j':
					e.joinWritten(p.agent)
				case 's':
					if _, err := e.send(req); err != nil {
						t.Fatalf("control: Envoy refused a send it should store: %v", err)
					}
				case 'r':
					h := e.holdNext(p.agent, false)
					h.release <- heldOutcome{err: errors.New("the send was refused")}
					if _, err := e.send(req); err == nil {
						t.Fatal("control: Envoy stored a send it should refuse")
					}
				default:
					t.Fatalf("no step %q", step)
				}
			}
			var r5 []string
			for _, bad := range e.bad {
				if strings.HasPrefix(bad, "R5:") {
					r5 = append(r5, bad)
				}
			}
			if got := len(r5) > 0; got != c.r5 || len(r5) > 1 {
				t.Errorf("after %s the judge found %q; want R5 %t: %s", c.steps, r5, c.r5, c.why)
			}
		})
	}
}

// TestTheWorldForgetsAJoinOnlyWhenARegistryReadAnsweredItGone fails if the
// random worlds forget an agent's join (forgetGoneJoins) on the clock alone,
// an hour after the agent stopped, with no registry read that answered it
// gone; or keep a join made before such an answer; or forget one made at the
// very instant of the answer. The roster ends a join only by a round's
// registry read (applyAnswerLocked), and no round reads the registry while
// the unit's own Envoy session is closed, so a world that forgets by the
// clock makes a join of its own on the agent's next JOIN that the roster
// rightly never made. Seed 463 failed so once (69887bc9); since e97f2929 a
// JOIN past a meeting's end adds a join beside the old one, as that world's
// new join did, and the clock-only world fails no seed of 1 to 1200. So this
// test is what catches that world (the cut clockgone).
func TestTheWorldForgetsAJoinOnlyWhenARegistryReadAnsweredItGone(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	e := newWorldEnvoy(&worldFaults{made: map[string]uint64{}}, &worldRecord{now: rig.clock.Now}, rig.clock.Now)
	w := &world{t: t, rig: rig, e: e, joins: map[string]*worldJoin{}, past: map[string]*worldJoin{}}
	old := &worldJoin{agent: "a1", at: rig.clock.Now(), answers: e.goneAnswers()}
	w.joins["a1"] = old
	e.away["a1"] = []awaySpan{{stopped: rig.clock.Now()}}
	rig.clock.Advance(2 * time.Hour)
	w.forgetGoneJoins()
	if w.joins["a1"] != old {
		t.Errorf("the world forgot the join of a1 two hours after a1 stopped, with no registry read that answered it gone; the roster keeps that join until a round reads it gone")
	}
	if _, err := e.lookup("a1"); err != nil || e.goneReadOf("a1") == 0 {
		t.Fatalf("control: the registry read did not answer a1 gone two hours after it stopped (%v)", err)
	}
	// a1 joins again at the instant of the read: its old join is the one the
	// answer ends, and the new one is not.
	again := &worldJoin{agent: "a1", at: rig.clock.Now(), answers: e.goneAnswers()}
	w.past["a1"], w.joins["a1"] = old, again
	w.forgetGoneJoins()
	if w.past["a1"] != nil {
		t.Errorf("the world kept the join of a1 that a registry read answered gone, an hour after a1 was last seen")
	}
	if w.joins["a1"] != again {
		t.Errorf("the world forgot the join of a1 made at the instant of the read that answered a1 gone; only a later answer ends it")
	}
}

// unansweredRegistry is the rig's Envoy with a registry that does not
// answer while refusing is set; sends go through.
type unansweredRegistry struct {
	*joinEnvoy
	refusing atomic.Bool
}

func (u *unansweredRegistry) Lookup(ctx context.Context, id string) (envoy.SessionInfo, error) {
	if u.refusing.Load() {
		return envoy.SessionInfo{}, errors.New("the registry did not answer")
	}
	return u.joinEnvoy.Lookup(ctx, id)
}

// TestAJoinThatWaitsPastARefinementIsToldTheMeetingsLines fails if a join
// that waits through a whole meeting, because the registry does not answer
// for its agent until the meeting has ended and been refined, is never told
// the lines the room spoke. It is the order seed 304 of the random worlds
// reached, written out so that it does not depend on that world's draws.
// The agent was read as gone once, an hour after it was last seen, by the
// round a stored line of an earlier meeting gave it, which ended its first
// join; it comes back and joins again while nothing records, and from then
// on the registry does not answer for it. The meeting records five lines,
// each stored line an event, and ends; its sealed hook runs and its
// refinement replaces the lines, and only then does the registry answer.
// Each line the room spoke must be in some pointer to the agent; a last
// pointer that names only the refined line leaves the agent no pointer to
// the meeting's own lines.
func TestAJoinThatWaitsPastARefinementIsToldTheMeetingsLines(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	registry := &unansweredRegistry{joinEnvoy: rig.envoy}
	cfg := rig.roster.cfg
	cfg.Envoy = registry
	rig.roster = NewJoinedAgents(&cfg)
	t.Cleanup(rig.roster.shutdown)
	// An agent owed nothing gets no round, so no registry read: the line
	// of m0 makes agent-1 owed a pointer, and the round that line starts
	// reads it gone.
	rig.record("m0")
	rig.join("agent-1")
	rig.envoy.gone("agent-1", rig.clock.Now().Add(-2*time.Hour))
	rig.say("m0", "a line")
	rig.stored("m0")
	if open, err := rig.store.OpenJoinedAgents(); err != nil || len(open) != 0 {
		t.Fatalf("control: after a round read agent-1 gone the open joins are %+v (%v), want none", open, err)
	}
	rig.end("m0")
	registry.refusing.Store(true)
	rig.clock.Advance(time.Minute)
	rig.join("agent-1")
	rig.record("m1")
	var spoken []int64
	for range 5 {
		spoken = append(spoken, rig.say("m1", "a line"))
		rig.stored("m1")
		rig.clock.Advance(20 * time.Second)
		rig.settled()
	}
	rig.endWrite("m1")
	if err := rig.roster.SessionSealed("m1"); err != nil {
		t.Logf("the sealed hook of m1: %v", err)
	}
	// The end's rounds are over before the refinement starts.
	rig.roster.SessionEnded("m1")
	rig.settled()
	rig.refine("m1")
	registry.refusing.Store(false)
	// The agent's own timers run its rounds from here: the retry of what
	// it could not be sent, one interval after the round that tried.
	for range 4 {
		rig.clock.Advance(time.Minute)
		rig.settled()
	}
	sent := rig.envoy.to("agent-1")
	var ranges []string
	unnamed := 0
	for _, ms := range spoken {
		named := false
		for i := range sent {
			p := &sent[i]
			since, _ := strconv.ParseInt(p.field("since"), 10, 64)
			to, _ := strconv.ParseInt(p.field("to_ms"), 10, 64)
			named = named || (p.field("session") == "m1" && since < ms && ms <= to)
		}
		if !named {
			unnamed++
		}
	}
	for i := range sent {
		ranges = append(ranges, fmt.Sprintf("(%s,%s] %s lines ended %s", sent[i].field("since"), sent[i].field("to_ms"), sent[i].field("lines"), sent[i].field("ended")))
	}
	if unnamed > 0 {
		t.Errorf("%d of the %d lines the room spoke in m1 (%v) are in no pointer to agent-1; it got %d: %s", unnamed, len(spoken), spoken, len(sent), strings.Join(ranges, "; "))
	}
}
