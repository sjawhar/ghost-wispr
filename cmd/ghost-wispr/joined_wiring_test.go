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
// stamped and not yet stored, keeps the hook its end path runs, and keeps
// the work it is given to start, which the test starts itself.
type rosterManager struct {
	mu      sync.Mutex
	session string
	phase   session.Phase
	pending time.Time
	sealed  func(sessionID string) error
	work    []func(context.Context)
	asked   atomic.Int64
}

// SettledSession is the session the voice's own deps read; it names the
// session in every phase but none and a start, as the manager's does.
func (m *rosterManager) SettledSession() string {
	id, _, _ := m.MeetingPhase()
	return id
}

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

func (m *rosterManager) Go(f func(ctx context.Context)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.work = append(m.work, f)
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
// it counts each time it is asked for its session, and has one only while
// the test opens it.
type rosterLifetime struct {
	open  atomic.Bool
	asked atomic.Int64
}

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
// startVoice builds over it, must start its rounds at the configured
// interval, ask the unit's own Envoy lifetime before it sends, take a JOIN
// through the voice into the store for the meeting the manager names, stop
// below the lines the manager has stamped and not stored, name its lines at
// the unit's own address, end a meeting's joins while the unit's Envoy
// session is closed and send nothing then, fix each last range on the
// manager's end path, and make a JOIN that comes while the manager ends a
// meeting wait for the next one. Every test of the roster itself passes
// without this wiring, because its rig supplies each of these: this test
// reads the unit's.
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
	work := manager.startedWork()
	if len(work) != 1 {
		t.Fatalf("the unit started %d pieces of work on the manager, want the roster's rounds: nothing else starts them", len(work))
	}
	ctx, cancel := context.WithCancel(context.Background())
	running := make(chan struct{})
	go func() { defer close(running); work[0](ctx) }()
	t.Cleanup(func() {
		cancel()
		<-running
	})
	deadline := time.Now().Add(10 * time.Second)
	for lifetime.asked.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the roster's first round never asked the unit's Envoy lifetime whether its session is open: the roster's gate is not the lifetime's")
		}
		time.Sleep(time.Millisecond)
	}
	if n := clock.Started(45 * time.Second); n != 1 {
		t.Errorf("the rounds armed %d timers of the configured 45s, want 1: the roster does not run at the unit's interval", n)
	}

	// A JOIN through the voice the unit starts over the roster.
	if err := store.CreateSession("sess-1", base.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	manager.records("sess-1")
	output := audio.NewOutput(audio.OutputConfig{Open: noSpeaker})
	t.Cleanup(func() { _ = output.Close() })
	var link voiceLink
	if err := startVoice(&voiceDeps{
		output: output, tap: voice.NewTap(), link: &link,
		live:    func() (voice.Voice, error) { return nil, errors.New("no voice in this test") },
		enabled: func() bool { return true }, wakePhrases: []string{"Wispr"},
		session: manager.SettledSession,
		mark:    func() (string, uint64) { return manager.SettledSession(), 1 },
		red:     func() bool { return true }, notify: func(string, string) {},
		joined: joined,
	}); err != nil {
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
	open, err := store.OpenJoinedAgents()
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 1 || open[0].Agent != "agent-1" || open[0].SessionID != "sess-1" {
		t.Fatalf("the JOIN left %+v in the store; want agent-1 listening to sess-1, the meeting the manager names as recording", open)
	}

	// A line the recorder has stamped and not stored stops the round below
	// it; once stored, the next round names both lines at the unit's own
	// address.
	at := clock.Now()
	if err := store.AppendSegment("sess-1", transcribe.Segment{Text: "the bridge holds", Timestamp: at}); err != nil {
		t.Fatal(err)
	}
	manager.stamping(at)
	clock.Advance(2 * time.Millisecond)
	lifetime.open.Store(true)
	joined.Round(context.Background())
	if manager.asked.Load() == 0 {
		t.Fatalf("the round never asked the manager for the lines it has stamped: the roster is built without that reader")
	}
	if sent := agents.all(); len(sent) != 0 {
		t.Fatalf("a round sent %d pointers over a line the recorder had stamped and not stored, want none", len(sent))
	}
	if err := store.AppendSegment("sess-1", transcribe.Segment{Text: "the hinge is cut", Timestamp: at}); err != nil {
		t.Fatal(err)
	}
	manager.stamping(time.Time{})
	joined.Round(context.Background())
	sent := agents.all()
	if len(sent) != 1 {
		t.Fatalf("the round after the flush sent %d pointers, want the one that names both lines", len(sent))
	}
	want := fmt.Sprintf("read: https://unit.example.test/api/sessions/sess-1/segments?since=0&until=%d&reader=agent-1", at.UnixMilli())
	if !strings.Contains(sent[0].text, want) || !strings.Contains(sent[0].text, "lines: 2") {
		t.Errorf("the pointer does not name both lines at the unit's own address:\n%s\nwant 2 lines and %q", sent[0].text, want)
	}
	// Each of the two rounds over the open session wrote the agent's
	// pointer_round line through the unit's hook: the first sent nothing,
	// held below the stamped line, and the second sent the one pointer.
	var rounds []string
	for _, line := range timing.all() {
		rounds = append(rounds, fmt.Sprintf("%s %s %v %v", line.event, line.sessionID, line.kv["agent"], line.kv["pointers"]))
	}
	if want := []string{"pointer_round sess-1 agent-1 0", "pointer_round sess-1 agent-1 1"}; !slices.Equal(rounds, want) {
		t.Errorf("the roster wrote the timing lines %q through the unit's hook, want %q", rounds, want)
	}

	// The meeting ends while the unit's Envoy session is closed: the round
	// ends the join, which writes the store alone, and sends nothing.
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
	lifetime.open.Store(false)
	asked := lifetime.asked.Load()
	joined.Round(context.Background())
	if lifetime.asked.Load() == asked {
		t.Errorf("the round never asked the unit's Envoy lifetime whether its session is open")
	}
	if n := len(agents.all()); n != 1 {
		t.Errorf("a round sent %d messages while the unit's Envoy session was closed, want none", n-1)
	}
	if open, err := store.OpenJoinedAgents(); err != nil || len(open) != 0 {
		t.Errorf("the join of the ended meeting is still open (%+v, %v): the end is written whether or not Envoy is open", open, err)
	}
	lifetime.open.Store(true)
	joined.Round(context.Background())
	if sent := agents.all(); len(sent) != 2 || !strings.Contains(sent[1].text, "ended: true") || !strings.Contains(sent[1].text, fmt.Sprintf("to_ms: %d", last.UnixMilli())) {
		t.Errorf("once the session opened the roster sent %d messages, want the last pointer of sess-1 to %d too:\n%v", len(sent), last.UnixMilli(), sent)
	}

	// The manager's end path fixes the last range of the next meeting's
	// join, and sends nothing: the unit's stop waits for it.
	clock.Advance(time.Second)
	if err := store.CreateSession("sess-2", clock.Now()); err != nil {
		t.Fatal(err)
	}
	manager.records("sess-2")
	if err := link.Deliver(context.Background(), &envoy.Message{EventID: "join-2", SourceSession: "agent-2", Text: "JOIN", IssuedAt: clock.Now()}); err != nil {
		t.Fatal(err)
	}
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
