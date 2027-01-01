package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/fakeclock"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// rosterManager is the recorder's manager as startJoinedAgents wires it: it
// names the current meeting and its phase, answers for the lines it has
// stamped and not yet stored, keeps the hooks its end path and its flushes
// run, and keeps the work it is given to start, which the test starts
// itself.
type rosterManager struct {
	mu      sync.Mutex
	session string
	phase   session.Phase
	pending time.Time
	sealed  func(sessionID string) error
	stored  func(sessionID string)
	work    []func(context.Context)
	asked   atomic.Int64
}

// SettledSession is the session the voice's own reads of the recorder
// (recordingSessions) name; it names the session in every phase but none and
// a start, as the manager's does.
func (m *rosterManager) SettledSession() string {
	id, _, _ := m.MeetingPhase()
	return id
}

// SessionMark counts one start: no exchange in this test opens before a start.
func (m *rosterManager) SessionMark() (string, uint64) { return m.SettledSession(), 1 }

// SessionOfStart names no start, and StartSettledAt no time: no exchange in
// this test waits for a start to bind to.
func (*rosterManager) SessionOfStart(uint64) string    { return "" }
func (*rosterManager) StartSettledAt(uint64) time.Time { return time.Time{} }

// MeetingPhase names no time for an end under way: no JOIN through this
// manager comes from an agent whose join waits through an end, which is the
// one reader of that time (TestTheRosterReadsWhenTheEndUnderWayEndsTheMeeting
// reads the wiring of it).
func (m *rosterManager) MeetingPhase() (string, session.Phase, time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch m.phase {
	case session.PhaseNone, session.PhaseStarting:
		return "", m.phase, time.Time{}
	case session.PhaseRecording, session.PhaseEnding, session.PhaseEndFailedRecording, session.PhaseEndFailedSealed:
		return m.session, m.phase, time.Time{}
	}
	panic(fmt.Sprintf("rosterManager: no answer for %s", m.phase))
}

func (m *rosterManager) EarliestPendingAppend() time.Time {
	m.asked.Add(1)
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pending
}

func (m *rosterManager) SetSessionSealedHook(hook func(sessionID string) error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sealed = hook
}

func (m *rosterManager) SetLinesStoredHook(hook func(sessionID string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stored = hook
}

func (m *rosterManager) Go(f func(ctx context.Context)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.work = append(m.work, f)
}

// storedLines is a flush that has stored lines of id: it runs the hook the
// unit gave the manager for it, as Manager.flushBuffer does, and fails the
// test when the unit gave none.
func (m *rosterManager) storedLines(t *testing.T, id string) {
	t.Helper()
	m.mu.Lock()
	hook := m.stored
	m.mu.Unlock()
	if hook == nil {
		t.Fatalf("the unit built the roster without giving the manager a lines-stored hook: no flush starts a round")
	}
	hook(id)
}

// records makes id the meeting that records; "" is none.
func (m *rosterManager) records(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.session, m.phase = id, session.PhaseRecording
	if id == "" {
		m.phase = session.PhaseNone
	}
}

// enters puts the meeting that records in phase, as the manager's end path
// moves it (PhaseEnding from its claim, PhaseEndFailedRecording after an end
// that failed once it stored the close time).
func (m *rosterManager) enters(phase session.Phase) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.phase = phase
}

// stamping is a flush that has stamped a line at at and not stored it yet;
// the zero time is none.
func (m *rosterManager) stamping(at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pending = at
}

func (m *rosterManager) startedWork() []func(context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.work
}

func (m *rosterManager) sealedHook() func(sessionID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sealed
}

// rosterLifetime is the unit's Envoy lifetime as startJoinedAgents takes it:
// it counts each time it is asked for its session, has one only while the
// test opens it, runs the hooks the unit added when the test opens it
// (opened), as envoyLifetime runs its own at each open, and names the unit's
// own session id (rosterSelf).
type rosterLifetime struct {
	open  atomic.Bool
	asked atomic.Int64
	mu    sync.Mutex
	hooks []func()
}

// rosterSelf is the unit's own Envoy session id in the roster's wiring tests.
const rosterSelf = "ghost-wispr-unit"

func (l *rosterLifetime) sessionID() string { return rosterSelf }

// rosterSession stands for the session an open lifetime holds. The roster
// only asks whether there is one; it sends through the unit's agents.
type rosterSession struct{ envoySession }

func (l *rosterLifetime) current() envoySession {
	l.asked.Add(1)
	if l.open.Load() {
		return rosterSession{}
	}
	return nil
}

func (l *rosterLifetime) whenOpened(hook func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.hooks = append(l.hooks, hook)
}

// opened opens the session and runs each open hook, as an open of the
// unit's Envoy session does.
func (l *rosterLifetime) opened() {
	l.open.Store(true)
	l.mu.Lock()
	hooks := slices.Clone(l.hooks)
	l.mu.Unlock()
	for _, hook := range hooks {
		hook()
	}
}

// openHooks is how many open hooks the unit added.
func (l *rosterLifetime) openHooks() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.hooks)
}

// sentMessage is one send the counting Envoy saw.
type sentMessage struct{ to, text string }

// countingEnvoy is Envoy as the roster's sends meet it: it reports each
// agent live and keeps what it is sent.
type countingEnvoy struct {
	mu   sync.Mutex
	sent []sentMessage
}

func (e *countingEnvoy) Lookup(_ context.Context, id string) (envoy.SessionInfo, error) {
	return envoy.SessionInfo{SessionID: id, State: envoy.StateLive, Title: "agent " + id}, nil
}

func (e *countingEnvoy) Send(_ context.Context, request *envoy.SendRequest) (envoy.SendResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sent = append(e.sent, sentMessage{to: request.Target, text: request.Message})
	return envoy.SendResult{RecipientState: envoy.StateLive, State: "connected"}, nil
}

func (e *countingEnvoy) all() []sentMessage {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]sentMessage(nil), e.sent...)
}

// rosterTiming records the timing lines the roster writes through the hook
// startJoinedAgents gives it.
type rosterTiming struct {
	mu    sync.Mutex
	lines []timingLine
}

type timingLine struct {
	event, sessionID string
	kv               map[string]any
}

func (r *rosterTiming) write(event, sessionID string, _ monoclock.Stamp, kv ...any) {
	line := timingLine{event: event, sessionID: sessionID, kv: map[string]any{}}
	for i := 0; i+1 < len(kv); i += 2 {
		line.kv[fmt.Sprint(kv[i])] = kv[i+1]
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, line)
}

func (r *rosterTiming) all() []timingLine {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.lines)
}

// TestTheUnitWiresItsRosterEndToEnd fails if a line of the roster's wiring
// is missing: the roster as startJoinedAgents builds it, with the voice
// startVoice builds over it, must start a round on the manager's flush hook
// and on the open of the unit's Envoy session, hold new lines for the
// configured interval, ask the unit's own Envoy lifetime before it sends,
// take a JOIN through the voice into the store for the meeting the manager
// names and drop one from the unit's own Envoy session, stop below the
// lines the manager has stamped and not stored, name its lines at the
// unit's own address, end a meeting's joins on the end that reaches it
// through the voice's link while the unit's Envoy session is closed and
// send nothing then, fix each last range on the manager's end path, and
// make a JOIN that comes while the manager ends a meeting wait for the next
// one. Every test of the roster itself passes without this wiring,
// because its rig supplies each of these: this test reads the unit's.
func TestTheUnitWiresItsRosterEndToEnd(t *testing.T) {
	runParallel(t)
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	clock := fakeclock.New(t, base)
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	manager := &rosterManager{}
	lifetime := &rosterLifetime{}
	agents := &countingEnvoy{}
	cfg := &config.Config{PublicURL: "https://unit.example.test/", Voice: config.Voice{JoinPointerInterval: "45s"}}

	timing := &rosterTiming{}
	joined := startJoinedAgents(manager, store, agents, cfg, lifetime, clock, timing.write)

	sealed := manager.sealedHook()
	if sealed == nil {
		t.Fatalf("the unit built the roster without giving the manager a sealed hook")
	}
	if n := lifetime.openHooks(); n != 1 {
		t.Fatalf("the unit added %d hooks to the open of its Envoy session, want the roster's", n)
	}
	work := manager.startedWork()
	if len(work) != 1 {
		t.Fatalf("the unit started %d pieces of work on the manager, want the roster's Serve: nothing else starts it", len(work))
	}
	ctx, cancel := context.WithCancel(context.Background())
	running := make(chan struct{})
	go func() { defer close(running); work[0](ctx) }()
	t.Cleanup(func() {
		cancel()
		<-running
	})

	// A JOIN through the voice the unit starts over the roster.
	if err := store.CreateSession("sess-1", base.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	manager.records("sess-1")
	output := audio.NewOutput(audio.OutputConfig{Open: noSpeaker})
	t.Cleanup(func() { _ = output.Close() })
	var link voiceLink
	link.setRoster(joined)
	if err := startVoice(&voiceDeps{
		output: output, tap: voice.NewTap(), link: &link,
		live:    func() (voice.Voice, error) { return nil, errors.New("no voice in this test") },
		enabled: func() bool { return true }, wakePhrases: []string{"Wispr"},
		red: func() bool { return true }, notify: func(string, string) {},
		joined: joined,
	}, manager); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(link.Close)
	// A JOIN is the only path that reads the registry, so a roster built
	// without an Envoy fails here as a panic rather than as an answer. The
	// panic is caught and named: a test that reports "the unit did not give
	// the roster an Envoy" tells the next reader what broke, where a
	// SIGSEGV tells them only that something did.
	deliverJoin := func() (err error) {
		defer func() {
			if recovered := recover(); recovered != nil {
				err = fmt.Errorf("the unit did not give the roster an Envoy to name joining agents with: %v", recovered)
			}
		}()
		return link.Deliver(context.Background(), &envoy.Message{EventID: "join-1", SourceSession: "agent-1", Text: "JOIN", IssuedAt: base})
	}
	if err := deliverJoin(); err != nil {
		t.Fatalf("the voice the unit starts refused a JOIN (%v): it is not given the roster", err)
	}
	// A JOIN from the unit's own Envoy session would join the unit to
	// itself: the roster drops it, by the id the unit's lifetime names.
	if err := link.Deliver(context.Background(), &envoy.Message{EventID: "join-self", SourceSession: rosterSelf, Text: "JOIN", IssuedAt: base}); err != nil {
		t.Fatalf("the voice refused a JOIN from the unit's own Envoy session (%v); want it dropped, so Envoy does not bring it again", err)
	}
	// The JOIN checks the agent (voice, deliver), and the check meets the
	// unit's Envoy session closed: it asks the lifetime and sends nothing.
	waitUntil(t, "the JOIN's check of agent-1 asking the unit's Envoy lifetime whether its session is open", func() bool { return lifetime.asked.Load() > 0 })
	open, err := store.OpenJoinedAgents()
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 1 || open[0].Agent != "agent-1" || open[0].SessionID != "sess-1" {
		t.Fatalf("the JOINs left %+v in the store; want agent-1 alone, listening to sess-1, the meeting the manager names as recording, and no join of the unit's own Envoy session %q", open, rosterSelf)
	}

	// A line the recorder has stamped and not stored stops the round below
	// it: the open of the unit's Envoy session checks the agent, which reads
	// the stamp. Once the line is stored, the manager's flush hook starts the
	// round that names both lines at the unit's own address.
	at := clock.Now()
	if err := store.AppendSegment("sess-1", transcribe.Segment{Text: "the bridge holds", Timestamp: at}); err != nil {
		t.Fatal(err)
	}
	manager.stamping(at)
	clock.Advance(2 * time.Millisecond)
	lifetime.opened()
	waitUntil(t, "the open's check asking the manager for the lines it has stamped (the roster is built without that reader, or the open hook starts no check)", func() bool { return manager.asked.Load() > 0 })
	if err := store.AppendSegment("sess-1", transcribe.Segment{Text: "the hinge is cut", Timestamp: at}); err != nil {
		t.Fatal(err)
	}
	manager.stamping(time.Time{})
	manager.storedLines(t, "sess-1")
	waitUntil(t, "the pointer the flush's round sends, and its timing line", func() bool { return len(agents.all()) > 0 && len(timing.all()) > 0 })
	sent := agents.all()
	if len(sent) != 1 {
		t.Fatalf("the round after the flush sent %d pointers, want the one that names both lines: the check over the stamped line sent one", len(sent))
	}
	want := fmt.Sprintf("read: https://unit.example.test/api/sessions/sess-1/segments?since=0&until=%d&reader=agent-1", at.UnixMilli())
	if !strings.Contains(sent[0].text, want) || !strings.Contains(sent[0].text, "lines: 2") {
		t.Errorf("the pointer does not name both lines at the unit's own address:\n%s\nwant 2 lines and %q", sent[0].text, want)
	}
	// The round wrote the agent's pointer_round line through the unit's
	// hook. The check over the stamped line was owed nothing it could send,
	// so it ran no round and wrote no line.
	var rounds []string
	for _, line := range timing.all() {
		rounds = append(rounds, fmt.Sprintf("%s %s %v %v", line.event, line.sessionID, line.kv["agent"], line.kv["pointers"]))
	}
	if want := []string{"pointer_round sess-1 agent-1 1"}; !slices.Equal(rounds, want) {
		t.Errorf("the roster wrote the timing lines %q through the unit's hook, want %q", rounds, want)
	}

	// A line stored inside the configured 45 s waits for the interval's
	// end, counted from the start of the round that sent (the clock has not
	// moved since): one timer is armed for that end, and the pointer goes
	// when it ends. The flush's check arms it 44 s away; the round that sent
	// arms it 45 s away instead when its own last read of the store, after
	// its send, already sees the line.
	sentAt := clock.Now()
	if err := store.AppendSegment("sess-1", transcribe.Segment{Text: "the arch settles", Timestamp: sentAt}); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Second)
	manager.storedLines(t, "sess-1")
	waitUntil(t, "a timer for the end of agent-1's 45 s interval (the roster does not hold new lines for the unit's interval)", func() bool {
		return clock.Started(44*time.Second)+clock.Started(45*time.Second) > 0
	})
	clock.Advance(44*time.Second - time.Millisecond)
	if n := len(agents.all()); n != 1 {
		t.Fatalf("the roster sent %d pointers before agent-1's interval ended, want the 1 before it", n)
	}
	clock.Advance(time.Millisecond)
	waitUntil(t, "the pointer at the end of agent-1's interval", func() bool { return len(agents.all()) == 2 })
	if sent := agents.all(); !strings.Contains(sent[1].text, "lines: 1") || !strings.Contains(sent[1].text, fmt.Sprintf("until=%d", sentAt.UnixMilli())) {
		t.Errorf("the pointer at the interval's end does not name the line stored inside it:\n%s", sent[1].text)
	}

	// The meeting ends while the unit's Envoy session is closed: the end
	// reaches the roster through the voice's link (wireVoiceSessionHooks,
	// voiceLink.setRoster), ends the join, which writes the store alone, and
	// sends nothing; the open of the session sends its last pointer. The
	// session closes first, so the end of the round that just sent, which
	// reads the store once more, sends nothing either.
	lifetime.open.Store(false)
	clock.Advance(time.Second)
	last := clock.Now()
	if err := store.AppendSegment("sess-1", transcribe.Segment{Text: "the beam rests", Timestamp: last}); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Millisecond)
	if err := store.EndSession("sess-1", clock.Now(), "", ""); err != nil {
		t.Fatal(err)
	}
	manager.records("")
	asked := lifetime.asked.Load()
	link.SessionEnded("sess-1")
	waitUntil(t, "the end's check of agent-1 asking the unit's Envoy lifetime whether its session is open", func() bool { return lifetime.asked.Load() > asked })
	if open, err := store.OpenJoinedAgents(); err != nil || len(open) != 0 {
		t.Errorf("the join of the ended meeting is still open (%+v, %v): the end is written whether or not Envoy is open", open, err)
	}
	if n := len(agents.all()); n != 2 {
		t.Errorf("a round sent %d messages while the unit's Envoy session was closed, want none", n-2)
	}
	lifetime.opened()
	waitUntil(t, "the last pointer of sess-1 once the unit's Envoy session opened", func() bool { return len(agents.all()) >= 3 })
	if sent := agents.all(); len(sent) != 3 || !strings.Contains(sent[2].text, "ended: true") || !strings.Contains(sent[2].text, fmt.Sprintf("to_ms: %d", last.UnixMilli())) {
		t.Errorf("once the session opened the roster sent %d messages, want the last pointer of sess-1 to %d too:\n%v", len(sent), last.UnixMilli(), sent)
	}

	// The manager's end path fixes the last range of the next meeting's
	// join, and sends nothing: the unit's stop waits for it.
	clock.Advance(time.Second)
	if err := store.CreateSession("sess-2", clock.Now()); err != nil {
		t.Fatal(err)
	}
	manager.records("sess-2")
	// The JOIN's own check meets the session closed, so it is over before
	// the meeting gains its line and ends, and no event after it reaches
	// the roster until the sealed hook has run.
	lifetime.open.Store(false)
	asked = lifetime.asked.Load()
	if err := link.Deliver(context.Background(), &envoy.Message{EventID: "join-2", SourceSession: "agent-2", Text: "JOIN", IssuedAt: clock.Now()}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the JOIN's check of agent-2", func() bool { return lifetime.asked.Load() > asked })
	lifetime.open.Store(true)
	line := clock.Now()
	if err := store.AppendSegment("sess-2", transcribe.Segment{Text: "another meeting", Timestamp: line}); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Millisecond)
	if err := store.EndSession("sess-2", clock.Now(), "", ""); err != nil {
		t.Fatal(err)
	}
	manager.records("")
	before := len(agents.all())

	if err := sealed("sess-2"); err != nil {
		t.Errorf("the sealed hook reported %v, want the last range of sess-2 fixed", err)
	}

	if n := len(agents.all()); n != before {
		t.Errorf("the sealed hook sent %d messages, want none: the unit's stop waits for it", n-before)
	}
	owed, err := store.JoinedAgentsOwedAPointer()
	if err != nil {
		t.Fatal(err)
	}
	if len(owed) != 1 || owed[0].Agent != "agent-2" || owed[0].Owed == nil || owed[0].Owed.Lines != 1 || owed[0].Owed.ToMs != line.UnixMilli() {
		t.Errorf("after the sealed hook the store owes %+v; want agent-2 the last pointer of sess-2, 1 line to %d", owed, line.UnixMilli())
	}

	// A JOIN that comes while the manager ends the meeting it still names
	// (PhaseEnding), or after an end of it failed once it stored the close
	// time (PhaseEndFailedRecording), waits for the next meeting
	// (joinedMeeting, voice's joinTarget): it would otherwise listen to the
	// meeting that is going, and leave before it joined. The JOIN made while
	// the manager names the meeting as recording is the control: it listens
	// to the same meeting.
	clock.Advance(time.Second)
	if err := store.CreateSession("sess-3", clock.Now()); err != nil {
		t.Fatal(err)
	}
	manager.records("sess-3")
	manager.enters(session.PhaseEnding)
	if err := link.Deliver(context.Background(), &envoy.Message{EventID: "join-3", SourceSession: "agent-3", Text: "JOIN", IssuedAt: clock.Now()}); err != nil {
		t.Fatal(err)
	}
	manager.enters(session.PhaseEndFailedRecording)
	if err := link.Deliver(context.Background(), &envoy.Message{EventID: "join-5", SourceSession: "agent-5", Text: "JOIN", IssuedAt: clock.Now()}); err != nil {
		t.Fatal(err)
	}
	manager.enters(session.PhaseRecording)
	if err := link.Deliver(context.Background(), &envoy.Message{EventID: "join-4", SourceSession: "agent-4", Text: "JOIN", IssuedAt: clock.Now()}); err != nil {
		t.Fatal(err)
	}
	open, err = store.OpenJoinedAgents()
	if err != nil {
		t.Fatal(err)
	}
	listening := map[string]string{}
	for i := range open {
		listening[open[i].Agent] = open[i].SessionID
	}
	if got, ok := listening["agent-4"]; !ok || got != "sess-3" {
		t.Errorf("control: the JOIN made while the meeting records listens to %q (open %t); want sess-3, the meeting the manager names", got, ok)
	}
	if got, ok := listening["agent-3"]; !ok || got != "" {
		t.Errorf("the JOIN made while the manager ended a meeting listens to %q (open %t); want it waiting for the next meeting", got, ok)
	}
	if got, ok := listening["agent-5"]; !ok || got != "" {
		t.Errorf("the JOIN made after an end of the meeting failed with its close time stored listens to %q (open %t); want it waiting for the next meeting: that end is retried at a time before this JOIN", got, ok)
	}
}

// rosterUnit is the roster as startJoinedAgents builds it over the test's
// manager, lifetime and Envoy, with sess-1 recording and the roster's Serve
// not yet started (serve).
type rosterUnit struct {
	clock    *fakeclock.Clock
	store    *storage.SQLiteStore
	manager  *rosterManager
	lifetime *rosterLifetime
	agents   *countingEnvoy
	joined   *voice.JoinedAgents
}

func newRosterUnit(t *testing.T) *rosterUnit {
	t.Helper()
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	u := &rosterUnit{clock: fakeclock.New(t, base), manager: &rosterManager{}, lifetime: &rosterLifetime{}, agents: &countingEnvoy{}}
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	u.store = store
	if err := store.CreateSession("sess-1", base.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	u.manager.records("sess-1")
	cfg := &config.Config{PublicURL: "https://unit.example.test/"}
	u.joined = startJoinedAgents(u.manager, store, u.agents, cfg, u.lifetime, u.clock, nil)
	return u
}

// serve starts the work the unit gave the manager, the roster's Serve, until
// the test ends.
func (u *rosterUnit) serve(t *testing.T) {
	t.Helper()
	work := u.manager.startedWork()
	if len(work) != 1 {
		t.Fatalf("the unit started %d pieces of work on the manager, want the roster's Serve", len(work))
	}
	ctx, cancel := context.WithCancel(context.Background())
	running := make(chan struct{})
	go func() { defer close(running); work[0](ctx) }()
	t.Cleanup(func() {
		cancel()
		<-running
	})
}

// join makes agent listen to sess-1 with no event: Join alone, not the
// voice's deliver, which checks the agent after it.
func (u *rosterUnit) join(t *testing.T, agent string) {
	t.Helper()
	if err := u.joined.Join(context.Background(), agent, storage.MessageOrder{}); err != nil {
		t.Fatal(err)
	}
}

// serveSettled starts the roster's Serve with the unit's Envoy session
// closed, waits until the start's sweep has checked agent (the check asks the
// lifetime and stops there), and then opens the session with no event: the
// open hooks do not run. From then on only the test's own event checks an
// agent: the start's sweep is over and no timer is armed.
func (u *rosterUnit) serveSettled(t *testing.T, agent string) {
	t.Helper()
	asked := u.lifetime.asked.Load()
	u.serve(t)
	waitUntil(t, "the start's sweep checking "+agent, func() bool { return u.lifetime.asked.Load() > asked })
	u.lifetime.open.Store(true)
}

// TestTheUnitsFlushStartsTheRostersRound fails if startJoinedAgents does
// not give the manager the roster's lines-stored hook
// (Manager.SetLinesStoredHook), or gives it one that starts no round: no
// timer runs the roster's rounds, so a unit without it would send an agent
// no pointer for the lines of a meeting until that meeting ended. The
// agent joins with no event, and its line is stored after the start's own
// sweep has checked it, so the flush's hook is the only event that can
// send the pointer.
func TestTheUnitsFlushStartsTheRostersRound(t *testing.T) {
	runParallel(t)
	u := newRosterUnit(t)
	u.join(t, "agent-1")
	u.serveSettled(t, "agent-1")
	at := u.clock.Now()
	if err := u.store.AppendSegment("sess-1", transcribe.Segment{Text: "the bridge holds", Timestamp: at}); err != nil {
		t.Fatal(err)
	}
	u.clock.Advance(2 * time.Millisecond)
	if sent := u.agents.all(); len(sent) != 0 {
		t.Fatalf("control: the roster sent %+v before the flush's hook ran, want nothing", sent)
	}

	u.manager.storedLines(t, "sess-1")

	waitUntil(t, "the pointer the flush's hook starts", func() bool { return len(u.agents.all()) > 0 })
	if sent := u.agents.all(); len(sent) != 1 || sent[0].to != "agent-1" || !strings.Contains(sent[0].text, "lines: 1") || !strings.Contains(sent[0].text, fmt.Sprintf("until=%d", at.UnixMilli())) {
		t.Errorf("the flush's hook sent %+v, want agent-1's pointer to the 1 line stored at %d", sent, at.UnixMilli())
	}
}

// TestTheUnitsEnvoyOpenSendsTheStartsOwedLastPointer fails if
// startJoinedAgents does not add the roster's hook to the open of the
// unit's Envoy session (envoyLifetime.whenOpened), or adds one that starts
// no round. The roster runs no round while that session is closed, and the
// session opens after the start (followVoiceEnabled): the last pointer the
// start's sweep leaves owed, for a meeting that ended while the unit was
// down, goes when the session opens or never. The sweep's own check meets
// the session closed and sends nothing, which is the control that the
// open, not the sweep, sends it.
func TestTheUnitsEnvoyOpenSendsTheStartsOwedLastPointer(t *testing.T) {
	runParallel(t)
	u := newRosterUnit(t)
	u.join(t, "agent-1")
	at := u.clock.Now()
	if err := u.store.AppendSegment("sess-1", transcribe.Segment{Text: "the bridge holds", Timestamp: at}); err != nil {
		t.Fatal(err)
	}
	u.clock.Advance(time.Millisecond)
	if err := u.store.EndSession("sess-1", u.clock.Now(), "", ""); err != nil {
		t.Fatal(err)
	}
	u.manager.records("")

	u.serve(t)
	waitUntil(t, "the start's sweep owing agent-1 its last pointer, and its check meeting the session closed", func() bool {
		owed, err := u.store.JoinedAgentsOwedAPointer()
		return err == nil && len(owed) == 1 && u.lifetime.asked.Load() > 0
	})
	if sent := u.agents.all(); len(sent) != 0 {
		t.Fatalf("control: the start's sweep sent %+v while the unit's Envoy session was closed, want nothing", sent)
	}

	u.lifetime.opened()

	waitUntil(t, "the start's owed last pointer once the unit's Envoy session opened", func() bool { return len(u.agents.all()) > 0 })
	if sent := u.agents.all(); len(sent) != 1 || sent[0].to != "agent-1" || !strings.Contains(sent[0].text, "ended: true") || !strings.Contains(sent[0].text, fmt.Sprintf("to_ms: %d", at.UnixMilli())) {
		t.Errorf("the open sent %+v, want agent-1's last pointer of sess-1 to %d", sent, at.UnixMilli())
	}
}

// TestTheVoicesLinkCarriesAMeetingsDeleteToTheRoster fails if the voice's
// link (voiceLink.setRoster) does not pass a delete of recorder sessions to
// the roster, which the API's delete and the store's cleanup call through it
// (wireVoiceSessionHooks): the delete takes the meeting's end with its row,
// so no other event ends a join still open on it, and its agent would never
// hear that the meeting went. The store's delete alone, with no event, sends
// nothing, which is the control that the link's call does.
func TestTheVoicesLinkCarriesAMeetingsDeleteToTheRoster(t *testing.T) {
	runParallel(t)
	u := newRosterUnit(t)
	u.join(t, "agent-1")
	u.serveSettled(t, "agent-1")
	var link voiceLink
	link.setRoster(u.joined)
	u.clock.Advance(time.Millisecond)
	if err := u.store.EndSession("sess-1", u.clock.Now(), "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := u.store.DeleteSession("sess-1", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	u.manager.records("")
	if sent := u.agents.all(); len(sent) != 0 {
		t.Fatalf("control: the store's delete alone sent %+v, want nothing", sent)
	}

	link.SessionsDeleted([]string{"sess-1"})

	waitUntil(t, "agent-1's last pointer of the deleted meeting", func() bool { return len(u.agents.all()) > 0 })
	if sent := u.agents.all(); len(sent) != 1 || sent[0].to != "agent-1" || !strings.Contains(sent[0].text, "ended: true") || !strings.Contains(sent[0].text, "was deleted") {
		t.Errorf("the delete sent %+v, want agent-1's last pointer saying sess-1 was deleted", sent)
	}
}
