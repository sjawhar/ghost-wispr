package voice

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strconv"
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

// sentPointer is one send the fake Envoy saw, read apart from its text.
type sentPointer struct {
	to, key, text string
	at            time.Time
}

// field reads one labelled line of a pointer, "" when it has none.
func (p sentPointer) field(name string) string {
	for line := range strings.SplitSeq(p.text, "\n") {
		if rest, found := strings.CutPrefix(line, name+": "); found {
			return rest
		}
	}
	return ""
}

// number reads one labelled line of a pointer as a number.
func (p sentPointer) number(t *testing.T, name string) int64 {
	t.Helper()
	n, err := strconv.ParseInt(p.field(name), 10, 64)
	if err != nil {
		t.Fatalf("the pointer has no %s:\n%s", name, p.text)
	}
	return n
}

// joinEnvoy is Envoy as the roster's sends meet it: it stores one message
// for every send under one idempotency key, and reports each session's
// state. A send answers recipient, which Envoy's own answer carries.
type joinEnvoy struct {
	mu        sync.Mutex
	now       func() time.Time
	states    map[string]envoy.SessionInfo
	stored    []sentPointer
	sends     []sentPointer
	fail      error
	recipient envoy.SessionState
	state     string
	// answer, unless nil, is the hub's answer to the next sends: whether
	// the hub stores the copy, what it answers and what the unit's client
	// gives back. It is how a test plays one row of the answer map, which
	// the doc of JoinedAgents.send states: a store
	// with an answer the unit cannot read is a 503 after the store, and a
	// refusal stores nothing.
	answer *hubAnswer
	// sending is closed as the next send starts and hold holds it there,
	// so a test can make one round take time on its own clock. byAgent
	// does the same for the next send to one agent: a round sends to its
	// agents together, so the next send of all may be any agent's.
	sending chan struct{}
	hold    chan struct{}
	byAgent map[string]sendHold
	// lookups holds the registry read of one agent where it is, so a test
	// can see what the rest of a round does while one read is out.
	lookups map[string]sendHold
	// reads are the agents whose registry state was read, one entry for
	// each read, in order.
	reads []string
}

// hubAnswer is one row of the answer map as the fake hub plays it: whether
// the hub holds the message under its key after the call, and what the
// unit's own client gives back for it.
type hubAnswer struct {
	stores bool
	result envoy.SendResult
	err    error
}

// sendHold is a held send: closed when it starts, and what lets it go.
type sendHold struct {
	started, release chan struct{}
}

func newJoinEnvoy(now func() time.Time) *joinEnvoy {
	return &joinEnvoy{now: now, states: map[string]envoy.SessionInfo{}, recipient: envoy.StateLive, state: "connected", byAgent: map[string]sendHold{}, lookups: map[string]sendHold{}}
}

// answers makes the hub answer every send as that row of the answer map,
// until it is called with nil.
func (e *joinEnvoy) answers(answer *hubAnswer) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.answer = answer
}

// holdNextLookupOf stops the registry read of agent where it is, as
// holdNextSendTo stops a send.
func (e *joinEnvoy) holdNextLookupOf(agent string) (started, release chan struct{}) {
	e.mu.Lock()
	defer e.mu.Unlock()
	held := sendHold{started: make(chan struct{}), release: make(chan struct{})}
	e.lookups[agent] = held
	return held.started, held.release
}

// holdNextSend stops the next send where it is, and gives back the channel
// that is closed when it gets there and the one that lets it go.
func (e *joinEnvoy) holdNextSend() (started, release chan struct{}) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sending, e.hold = make(chan struct{}), make(chan struct{})
	return e.sending, e.hold
}

// holdNextSendTo stops the next send to agent where it is, as holdNextSend
// stops the next send of all.
func (e *joinEnvoy) holdNextSendTo(agent string) (started, release chan struct{}) {
	e.mu.Lock()
	defer e.mu.Unlock()
	held := sendHold{started: make(chan struct{}), release: make(chan struct{})}
	e.byAgent[agent] = held
	return held.started, held.release
}

// lives makes Envoy report agent live, with title.
func (e *joinEnvoy) lives(agent, title string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.states[agent] = envoy.SessionInfo{SessionID: agent, State: envoy.StateLive, Title: title}
}

// gone makes Envoy report agent gone, last seen at lastSeen.
func (e *joinEnvoy) gone(agent string, lastSeen time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.states[agent] = envoy.SessionInfo{SessionID: agent, State: envoy.StateGone, LastSeen: lastSeen}
}

// fails makes every send fail until it is called with nil.
func (e *joinEnvoy) fails(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.fail = err
}

func (e *joinEnvoy) Lookup(ctx context.Context, id string) (envoy.SessionInfo, error) {
	e.mu.Lock()
	e.reads = append(e.reads, id)
	held, holding := e.lookups[id]
	if holding {
		delete(e.lookups, id)
	}
	e.mu.Unlock()
	if holding {
		close(held.started)
		select {
		case <-held.release:
		case <-ctx.Done():
			return envoy.SessionInfo{}, ctx.Err()
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if info, known := e.states[id]; known {
		return info, nil
	}
	return envoy.SessionInfo{SessionID: id, State: envoy.StateGone}, nil
}

func (e *joinEnvoy) Send(_ context.Context, request *envoy.SendRequest) (envoy.SendResult, error) {
	e.mu.Lock()
	held, byAgent := e.byAgent[request.Target]
	if byAgent {
		delete(e.byAgent, request.Target)
	} else {
		held = sendHold{started: e.sending, release: e.hold}
		e.sending, e.hold = nil, nil
	}
	e.mu.Unlock()
	if held.release != nil {
		close(held.started)
		<-held.release
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	sent := sentPointer{to: request.Target, key: request.IdempotencyKey, text: request.Message, at: e.now()}
	e.sends = append(e.sends, sent)
	if e.fail != nil {
		return envoy.SendResult{}, e.fail
	}
	duplicate := false
	for _, held := range e.stored {
		if held.key == sent.key {
			duplicate = true
			break
		}
	}
	// Every answer the hub gives carries an event id, a duplicate's
	// included: publishHeld answers with the copy it read back
	// (cmd/listener/stored_copy.go:91,99 at hub 41754000). The unit's own
	// client takes an answer with none for an error it cannot read
	// (internal/envoy/session.go:228-230, 954-955), which the rows below
	// name as such.
	if e.answer == nil {
		if duplicate {
			return envoy.SendResult{EventID: sent.key, RecipientState: e.recipient, State: e.state, Duplicate: true}, nil
		}
		e.stored = append(e.stored, sent)
		return envoy.SendResult{EventID: sent.key, RecipientState: e.recipient, State: e.state}, nil
	}
	// The hub stores the copy before it answers, so a row that stores and
	// then fails to answer is the lost answer, not a lost pointer.
	if e.answer.stores && !duplicate {
		e.stored = append(e.stored, sent)
	}
	result := e.answer.result
	if duplicate {
		// A resend of a message the hub holds under that key: duplicate,
		// with whatever state the row names, and with its event id.
		result.Duplicate = true
	}
	if result.EventID == "" && e.answer.err == nil {
		result.EventID = sent.key
	}
	return result, e.answer.err
}

// readCount is how many registry reads Envoy has answered or held, of any
// agent.
func (e *joinEnvoy) readCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.reads)
}

// allSends is how many sends Envoy has seen, to any agent, stored or not.
func (e *joinEnvoy) allSends() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.sends)
}

// attempts are the sends made to agent, in order, stored or not.
func (e *joinEnvoy) attempts(agent string) []sentPointer {
	e.mu.Lock()
	defer e.mu.Unlock()
	var mine []sentPointer
	for _, p := range e.sends {
		if p.to == agent {
			mine = append(mine, p)
		}
	}
	return mine
}

// awaitOwed waits until agent's join is owed a last pointer, as a meeting's
// end writes it, and fails the test by name when none comes. The bound
// decides only how a hang is reported: an end that never owes it must name
// itself rather than end the package in go test's own timeout.
func (r *joinRig) awaitOwed(agent string) {
	r.t.Helper()
	for until := time.Now().Add(30 * time.Second); time.Now().Before(until); time.Sleep(time.Millisecond) {
		owed, err := r.store.JoinedAgentsOwedAPointer()
		if err != nil {
			r.t.Fatalf("read the joins owed a last pointer: %v", err)
		}
		for i := range owed {
			if owed[i].Agent == agent && owed[i].Owed != nil {
				return
			}
		}
	}
	r.t.Fatalf("no end owed %s a last pointer within 30 s", agent)
}

// to are the pointers Envoy stored for agent, oldest first.
func (e *joinEnvoy) to(agent string) []sentPointer {
	e.mu.Lock()
	defer e.mu.Unlock()
	var mine []sentPointer
	for _, p := range e.stored {
		if p.to == agent {
			mine = append(mine, p)
		}
	}
	return mine
}

// tries are the sends attempted for agent, stored or not.
func (e *joinEnvoy) tries(agent string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, p := range e.sends {
		if p.to == agent {
			n++
		}
	}
	return n
}

// joinRig is a roster over a real store, a fake Envoy and a test clock.
type joinRig struct {
	t      *testing.T
	store  *storage.SQLiteStore
	rounds *countingStore
	path   string
	envoy  *joinEnvoy
	clock  *fakeclock.Clock
	holds  *joinAppends
	roster *JoinedAgents
	// faults are the store and the Envoy the roster holds for its whole
	// life: a test puts a store or an Envoy that fails in place with
	// useStore and useEnvoy, never by a write of the roster's config, which
	// a round reads on a goroutine of the roster's own.
	faults *rigFaults

	mu      sync.Mutex
	meeting string
	phase   MeetingPhase
	// endsAt is the time the end under way ends the meeting at, which the
	// manager names in PhaseEnding alone (claimEnd, beginEnd).
	endsAt time.Time
	open   bool
}

// rigFaults is the store and the Envoy that a rig's roster calls, each of
// which hands every call to the one a test put in place last. A round runs
// on a goroutine of the roster's own, and an event it did not wait for (a
// JOIN's, a LEAVE's, a timer's) can start one while a test swaps its fault
// in or out: each swap and each read of it is atomic, so the round meets the
// old one or the new one, whole.
type rigFaults struct {
	store atomic.Pointer[JoinedStore]
	envoy atomic.Pointer[JoinedEnvoy]
}

// useStore puts s in place as the store every later call of the roster
// reaches; useStore(r.rounds) puts the rig's own store back.
func (r *joinRig) useStore(s JoinedStore) { r.faults.store.Store(&s) }

// useEnvoy puts e in place as the Envoy every later call of the roster
// reaches; useEnvoy(r.envoy) puts the rig's own fake back.
func (r *joinRig) useEnvoy(e JoinedEnvoy) { r.faults.envoy.Store(&e) }

// faultStore is the rig's roster's store: each call goes to the store in
// place when it is made (useStore).
type faultStore struct{ f *rigFaults }

func (s faultStore) in() JoinedStore { return *s.f.store.Load() }

func (s faultStore) AddJoinedAgent(agent, title, sessionID string, at time.Time, order storage.MessageOrder) (bool, error) {
	return s.in().AddJoinedAgent(agent, title, sessionID, at, order)
}

func (s faultStore) AddJoinedAgentBeside(agent, title, beside string, at time.Time, order storage.MessageOrder) (bool, error) {
	return s.in().AddJoinedAgentBeside(agent, title, beside, at, order)
}

func (s faultStore) LeaveJoinedAgent(agent string, at time.Time, order storage.MessageOrder) (bool, error) {
	return s.in().LeaveJoinedAgent(agent, at, order)
}

func (s faultStore) JoinOrderOf(agent string) (storage.MessageOrder, error) {
	return s.in().JoinOrderOf(agent)
}

func (s faultStore) OpenJoinedAgents() ([]storage.JoinedAgent, error) {
	return s.in().OpenJoinedAgents()
}

func (s faultStore) JoinedAgentsOwedAPointer() ([]storage.JoinedAgent, error) {
	return s.in().JoinedAgentsOwedAPointer()
}

func (s faultStore) JoinedAgentsOf(sessionID string) ([]storage.JoinedAgent, error) {
	return s.in().JoinedAgentsOf(sessionID)
}

func (s faultStore) BindJoinedAgent(id int64, sessionID string) (bool, error) {
	return s.in().BindJoinedAgent(id, sessionID)
}

func (s faultStore) SetJoinedAgentTitle(id int64, title string) error {
	return s.in().SetJoinedAgentTitle(id, title)
}

func (s faultStore) StoreJoinedAgentFlight(id int64, sessionID string, flight storage.PointerFlight) (bool, error) {
	return s.in().StoreJoinedAgentFlight(id, sessionID, flight)
}

func (s faultStore) LandJoinedAgentPointer(id int64, sessionID string, sinceMs, toMs int64) (bool, error) {
	return s.in().LandJoinedAgentPointer(id, sessionID, sinceMs, toMs)
}

func (s faultStore) ClearJoinedAgentFlight(id int64) error {
	return s.in().ClearJoinedAgentFlight(id)
}

func (s faultStore) EndJoinedAgent(id int64, at time.Time, reason string, owed *storage.OwedPointer) error {
	return s.in().EndJoinedAgent(id, at, reason, owed)
}

func (s faultStore) ForgetOwedPointer(id int64) error {
	return s.in().ForgetOwedPointer(id)
}

func (s faultStore) GetSession(id string) (storage.Session, error) {
	return s.in().GetSession(id)
}

func (s faultStore) FirstSessionNotEndedBy(at time.Time, live string) (storage.Session, bool, error) {
	return s.in().FirstSessionNotEndedBy(at, live)
}

func (s faultStore) UnbindJoinedAgent(id int64, sessionID string, at time.Time) (bool, error) {
	return s.in().UnbindJoinedAgent(id, sessionID, at)
}

func (s faultStore) UncheckedJoinedAgents() ([]storage.JoinedAgent, error) {
	return s.in().UncheckedJoinedAgents()
}

func (s faultStore) CheckJoinedAgent(id int64, sessionID string) error {
	return s.in().CheckJoinedAgent(id, sessionID)
}

func (s faultStore) SegmentsInRange(sessionID string, sinceMs, untilMs int64) ([]transcribe.Segment, error) {
	return s.in().SegmentsInRange(sessionID, sinceMs, untilMs)
}

// faultEnvoy is the rig's roster's Envoy: each call goes to the Envoy in
// place when it is made (useEnvoy).
type faultEnvoy struct{ f *rigFaults }

func (e faultEnvoy) Lookup(ctx context.Context, id string) (envoy.SessionInfo, error) {
	return (*e.f.envoy.Load()).Lookup(ctx, id)
}

func (e faultEnvoy) Send(ctx context.Context, request *envoy.SendRequest) (envoy.SendResult, error) {
	return (*e.f.envoy.Load()).Send(ctx, request)
}

// countingStore counts the writes with which a sender finishes a pointer: it
// lands the pointer Envoy holds for the join it sent to, or forgets the last
// pointer it owed, as the last thing it does for that pointer (landFlight),
// and then reads the clock no more. So a test that has seen Envoy store a
// pointer and waits for the write of it knows the clock is its own again and
// a step of it cannot land inside the round.
type countingStore struct {
	JoinedStore
	writes atomic.Int64
}

func (s *countingStore) LandJoinedAgentPointer(id int64, sessionID string, sinceMs, toMs int64) (bool, error) {
	landed, err := s.JoinedStore.LandJoinedAgentPointer(id, sessionID, sinceMs, toMs)
	s.writes.Add(1)
	return landed, err
}

func (s *countingStore) ForgetOwedPointer(id int64) error {
	err := s.JoinedStore.ForgetOwedPointer(id)
	s.writes.Add(1)
	return err
}

// recorded reports whether n pointers have been written down.
func (s *countingStore) recorded(n int64) bool { return s.writes.Load() >= n }

// awaitSend waits for a held send to begin and fails the test by name when
// none comes. The bound decides only how a hang is reported, never whether
// the test passes: a pointer that never arrives must name itself, rather
// than end the whole package in go test's own timeout with a goroutine
// dump that names no test.
func (r *joinRig) awaitSend(started chan struct{}, what string) {
	r.t.Helper()
	select {
	case <-started:
	case <-time.After(30 * time.Second):
		r.t.Fatalf("%s never came", what)
	}
}

// newJoinRig is a roster whose Envoy session is open and that records
// nothing yet. path, unless "", is where its store keeps its file, so a test
// can build a second rig over it as a restart does.
func newJoinRig(t *testing.T, path string) *joinRig {
	t.Helper()
	if path == "" {
		path = filepath.Join(t.TempDir(), "ghost-wispr.db")
	}
	store, err := storage.NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	rig := &joinRig{t: t, store: store, rounds: &countingStore{JoinedStore: store}, path: path, open: true, clock: fakeclock.New(t, loopBase), holds: &joinAppends{}, faults: &rigFaults{}}
	rig.envoy = newJoinEnvoy(rig.clock.Now)
	rig.useStore(rig.rounds)
	rig.useEnvoy(rig.envoy)
	rig.roster = NewJoinedAgents(&JoinedAgentsConfig{
		Store:     faultStore{rig.faults},
		Envoy:     faultEnvoy{rig.faults},
		Meeting:   rig.nowMeeting,
		Appends:   rig.holds,
		PublicURL: "https://unit.example.test",
		// No Interval: the roster runs at the span the unit ships.
		EnvoyOpen: rig.envoyOpen,
		Clock:     rig.clock,
		Logf:      t.Logf,
	})
	// The roster's rounds read the store: each must be over before the
	// store closes, and none may start after (shutdown). A round still in
	// flight then would read a closed store and log that through t.Logf,
	// which panics the whole package once the test has returned.
	t.Cleanup(rig.roster.shutdown)
	return rig
}

// nowMeeting is the recorder's phase as the rig models it, which is what
// the unit's wiring reads from the manager (cmd/ghost-wispr.joinedMeeting):
// the time an end ends the meeting at is named while that end runs.
func (r *joinRig) nowMeeting() (string, MeetingPhase, time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.phase != PhaseEnding {
		return r.meeting, r.phase, time.Time{}
	}
	return r.meeting, r.phase, r.endsAt
}

func (r *joinRig) envoyOpen() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.open
}

// closeEnvoy and openEnvoy are the unit's Envoy session going and coming.
// While it is closed a send cannot reach Envoy, so one made then is lost.
func (r *joinRig) closeEnvoy() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.open = false
	r.envoy.fails(errEnvoyDown)
}

func (r *joinRig) openEnvoy() {
	r.mu.Lock()
	r.open = true
	r.envoy.fails(nil)
	r.mu.Unlock()
	r.roster.EnvoyOpened()
	r.settled()
}

// restart is the unit coming up again on the same store, with a roster and
// an Envoy that remember nothing.
func (r *joinRig) restart() *joinRig {
	r.t.Helper()
	r.roster.shutdown()
	if err := r.store.Close(); err != nil {
		r.t.Fatal(err)
	}
	return newJoinRig(r.t, r.path)
}

// recoverStaleSessions ends the recorder sessions a crash left open, as the
// unit's start does before its roster's first round.
func (r *joinRig) recoverStaleSessions() {
	r.t.Helper()
	if _, err := r.store.RecoverStaleSessions("", ""); err != nil {
		r.t.Fatal(err)
	}
}

// record starts recorder session id and makes it the one recording.
func (r *joinRig) record(id string) {
	r.t.Helper()
	if err := r.store.CreateSession(id, r.clock.Now()); err != nil {
		r.t.Fatal(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.meeting, r.phase = id, PhaseRecording
}

// recordTest starts a test recorder session, whose words never leave the
// unit, and makes it the one recording.
func (r *joinRig) recordTest(id string) {
	r.t.Helper()
	if err := r.store.CreateTestSession(id, r.clock.Now()); err != nil {
		r.t.Fatal(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.meeting, r.phase = id, PhaseRecording
}

// pause stops the recording without ending the session, as a pause does
// before the end is written.
func (r *joinRig) pause() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.meeting, r.phase = "", PhaseNone
}

// end ends recorder session id as the manager's end does: the write, then
// the hook, and waits for each round the end started.
func (r *joinRig) end(id string) {
	r.t.Helper()
	r.endWrite(id)
	r.roster.SessionEnded(id)
	r.settled()
}

// endWrite writes the end of recorder session id and leaves the hook unrun,
// as an end does that the unit's stop or a crash cut off.
func (r *joinRig) endWrite(id string) {
	r.t.Helper()
	if err := r.store.EndSession(id, r.clock.Now(), "", ""); err != nil {
		r.t.Fatal(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.meeting == id {
		r.meeting, r.phase = "", PhaseNone
	}
}

// beginEnd writes the end of the recorder session that records, and leaves
// the manager still naming it, as the unit does from the moment an end
// claims the session until it clears it (PhaseEnding).
func (r *joinRig) beginEnd(id string) {
	r.t.Helper()
	at := r.clock.Now()
	if err := r.store.EndSession(id, at, "", ""); err != nil {
		r.t.Fatal(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.meeting == id {
		r.phase, r.endsAt = PhaseEnding, at
	}
}

// claimEnd names the end of the recorder session as claimed, with no close
// time stored yet: the moment of session.Manager.endSession between its
// claim and the write of the close time, in which the store still holds the
// session as active and open (PhaseEnding). The end ends the session at the
// claim's time, now, which the manager names.
func (r *joinRig) claimEnd(id string) {
	r.t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.meeting != id {
		r.t.Fatalf("claimEnd(%q): the meeting is %q", id, r.meeting)
	}
	r.phase, r.endsAt = PhaseEnding, r.clock.Now()
}

// failEndRecording is an end that failed after it stored when the recording
// closed (storeClose): the session still records and stores lines, and the
// retry will end it at that stored close time (PhaseEndFailedRecording).
func (r *joinRig) failEndRecording(id string, closedAt time.Time) {
	r.t.Helper()
	if err := r.store.RecordSessionClose(id, closedAt); err != nil {
		r.t.Fatal(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.meeting, r.phase = id, PhaseEndFailedRecording
}

// say stores one line in recorder session id, at the clock's time, and
// returns its stored time in Unix milliseconds. The clock then leaves that
// millisecond, as it does on the unit: a round counts no line of the
// millisecond that runs now, since a flush can still write into it. It
// tells the roster nothing, as a flush with no lines-stored hook does: a
// test whose subject is the event of new lines calls stored, and every
// other test runs its rounds itself (round).
func (r *joinRig) say(id, text string) int64 {
	r.t.Helper()
	at := r.clock.Now().UTC()
	if err := r.store.AppendSegment(id, transcribe.Segment{Text: text, Timestamp: at}); err != nil {
		r.t.Fatal(err)
	}
	r.clock.Advance(time.Millisecond)
	return at.UnixMilli()
}

// join is a JOIN from agent with no place in the stream, as a delivery
// brings it; such a message cannot be ordered and always applies.
func (r *joinRig) join(agent string) {
	r.t.Helper()
	r.joinAt(agent, storage.MessageOrder{})
}

// joinAt is a JOIN from agent at order in the Envoy stream.
func (r *joinRig) joinAt(agent string, order storage.MessageOrder) {
	r.t.Helper()
	r.envoy.lives(agent, "agent "+agent)
	if err := r.roster.deliver(context.Background(), joinText, agent, order); err != nil {
		r.t.Fatalf("JOIN from %s at %+v: %v", agent, order, err)
	}
	// A JOIN checks the agent, whose round runs when it is owed a pointer.
	r.settled()
}

// leave is a LEAVE from agent with no place in the stream.
func (r *joinRig) leave(agent string) {
	r.t.Helper()
	r.leaveAt(agent, storage.MessageOrder{})
}

// leaveAt is a LEAVE from agent at order in the Envoy stream.
func (r *joinRig) leaveAt(agent string, order storage.MessageOrder) {
	r.t.Helper()
	if err := r.roster.deliver(context.Background(), leaveText, agent, order); err != nil {
		r.t.Fatalf("LEAVE from %s at %+v: %v", agent, order, err)
	}
	// The end of a LEAVE's hold checks the agent.
	r.settled()
}

// stored is the event of new lines in recorder session id, as the
// manager's flush gives it (LinesStored), and waits for each round it
// started.
func (r *joinRig) stored(id string) {
	r.t.Helper()
	r.roster.LinesStored(id)
	r.settled()
}

// deleted is the event of a delete of recorder session id: the store's
// delete, then the hook, and waits for each round it started.
func (r *joinRig) deleted(id string) {
	r.t.Helper()
	if _, err := r.store.DeleteSession(id, ""); err != nil {
		r.t.Fatal(err)
	}
	r.roster.SessionsDeleted([]string{id})
	r.settled()
}

// round runs a round of every agent owed a pointer, as if each agent's
// interval had just ended and no failed send waited for its retry: what each
// is owed goes now. It is how a test whose subject is not the timing of the
// rounds moves them on; a test of that timing moves the clock instead.
func (r *joinRig) round() {
	r.t.Helper()
	r.roster.endIntervals()
	r.roster.wakeJoined()
	r.settled()
}

// endIntervals ends every agent's interval and retry wait, and stops their
// timers, as if each had run out.
func (r *JoinedAgents) endIntervals() {
	r.wmu.Lock()
	defer r.wmu.Unlock()
	for _, w := range r.wakes {
		if w.timer != nil {
			w.timer.Stop()
			w.timer, w.due = nil, time.Time{}
		}
		if w.forget != nil {
			w.forget.Stop()
			w.forget = nil
		}
		w.lastSent, w.retryAt = time.Time{}, time.Time{}
	}
}

// run starts the roster as the unit does (Serve) and waits for the start's
// sweep and each round it started. The rig's cleanup stops it.
func (r *joinRig) run() {
	r.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var serving atomic.Int64
	go func() { defer close(done); serving.Store(goroutineID()); r.roster.Serve(ctx) }()
	r.t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			r.t.Error("the roster did not stop within 10 s of the test's end")
		}
	})
	// Serve sweeps, checks each agent, and then waits for ctx: once it
	// waits, the start's sweep is over and each round it started counts in
	// settled.
	eventually(r.t, "the start's sweep", func() bool {
		id := serving.Load()
		return id != 0 && goroutineBlockedIn(id, "[chan receive", "(*JoinedAgents).Serve(")
	})
	r.settled()
}

// settled waits until no round of the roster runs or is about to: each
// event the test made has been handled, and each round it started is over.
// A timer still armed is no round: it runs when the test moves the clock.
func (r *joinRig) settled() {
	r.t.Helper()
	eventually(r.t, "the roster's rounds to end", r.roster.idle)
}

// goroutineID is the id the runtime prints for the calling goroutine.
func goroutineID() int64 {
	buf := make([]byte, 64)
	buf = buf[:runtime.Stack(buf, false)]
	field, _, _ := strings.Cut(strings.TrimPrefix(string(buf), "goroutine "), " ")
	id, err := strconv.ParseInt(field, 10, 64)
	if err != nil {
		panic(fmt.Sprintf("read the goroutine id from %q: %v", buf, err))
	}
	return id
}

// goroutineBlockedIn reports whether goroutine id is in the state state
// with frame in its stack.
func goroutineBlockedIn(id int64, state, frame string) bool {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	prefix := fmt.Sprintf("goroutine %d %s", id, state)
	for g := range strings.SplitSeq(string(buf), "\n\n") {
		if strings.HasPrefix(g, prefix) {
			return strings.Contains(g, frame)
		}
	}
	return false
}

// listed are the agents the page of recorder session id lists.
func (r *joinRig) listed(id string) []storage.JoinedAgent {
	r.t.Helper()
	agents, err := r.store.JoinedAgentsOf(id)
	if err != nil {
		r.t.Fatal(err)
	}
	return agents
}

// joins are the rows of the table that no meeting's page lists: those still
// open, those owed a last pointer, and those that ended while they waited
// for a meeting.
func (r *joinRig) joins() []storage.JoinedAgent {
	r.t.Helper()
	open, err := r.store.OpenJoinedAgents()
	if err != nil {
		r.t.Fatal(err)
	}
	owed, err := r.store.JoinedAgentsOwedAPointer()
	if err != nil {
		r.t.Fatal(err)
	}
	rows, seen := []storage.JoinedAgent{}, map[int64]bool{}
	for _, set := range [][]storage.JoinedAgent{open, owed, r.listed("")} {
		for i := range set {
			if !seen[set[i].ID] {
				seen[set[i].ID] = true
				rows = append(rows, set[i])
			}
		}
	}
	return rows
}

// openJoin is agent's join that has not ended, and fails the test when it
// has none.
func (r *joinRig) openJoin(agent string) storage.JoinedAgent {
	r.t.Helper()
	open, err := r.store.OpenJoinedAgents()
	if err != nil {
		r.t.Fatal(err)
	}
	for i := range open {
		if open[i].Agent == agent {
			return open[i]
		}
	}
	r.t.Fatalf("%s has no open join; the table holds %+v", agent, open)
	return storage.JoinedAgent{}
}

// onePointer is the one pointer Envoy stored for agent, and fails the test
// for any other count.
func (r *joinRig) onePointer(agent string) sentPointer {
	r.t.Helper()
	stored := r.envoy.to(agent)
	if len(stored) != 1 {
		r.t.Fatalf("Envoy stored %d pointers for %s, want 1:\n%s", len(stored), agent, pointersOf(stored))
	}
	return stored[0]
}

func pointersOf(stored []sentPointer) string {
	var b strings.Builder
	for i := range stored {
		fmt.Fprintf(&b, "--- %d ---\n%s", i, stored[i].text)
	}
	return b.String()
}

var errEnvoyDown = errors.New("the listener did not answer")

// joinAppends is the recorder's manager as the roster reads it: a test says
// which line a flush has stamped and not yet stored
// (session.Manager.EarliestPendingAppend).
type joinAppends struct {
	mu      sync.Mutex
	pending time.Time
}

func (a *joinAppends) EarliestPendingAppend() time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pending
}

// stamping is a flush that has stamped a line at at and has not stored it.
func (r *joinRig) stamping(at time.Time) {
	r.holds.mu.Lock()
	defer r.holds.mu.Unlock()
	r.holds.pending = at.UTC()
}

// flushed is that flush once its line is in the store.
func (r *joinRig) flushed() {
	r.holds.mu.Lock()
	defer r.holds.mu.Unlock()
	r.holds.pending = time.Time{}
}
