package session

import (
	"context"
	"log"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// rosterMeeting wires the roster of joined agents to a manager as the unit
// does (cmd/ghost-wispr.joinedMeeting): the current meeting, its phase and
// the time an end under way ends it at, read under one hold of the
// manager's lock. The switch names every Phase and has no default, as every
// reader of a phase must (TestEveryPhaseSwitchNamesEveryPhase).
func rosterMeeting(manager *Manager) func() (string, voice.MeetingPhase, time.Time) {
	return func() (string, voice.MeetingPhase, time.Time) {
		id, phase, endsAt := manager.MeetingPhase()
		switch phase {
		case PhaseNone:
			return id, voice.PhaseNone, endsAt
		case PhaseStarting:
			return id, voice.PhaseStarting, endsAt
		case PhaseRecording:
			return id, voice.PhaseRecording, endsAt
		case PhaseEnding:
			return id, voice.PhaseEnding, endsAt
		case PhaseEndFailedRecording:
			return id, voice.PhaseEndFailedRecording, endsAt
		case PhaseEndFailedSealed:
			return id, voice.PhaseEndFailedSealed, endsAt
		}
		panic("session: the roster has no phase for " + phase.String())
	}
}

// heldAppendStore holds the first segment of a real store between the stamp
// the flush gave it and the insert that stores it, so a second flush can
// store a newer line first.
type heldAppendStore struct {
	*storage.SQLiteStore
	hold    atomic.Bool
	entered chan time.Time
	release chan struct{}
}

//nolint:gocritic // Test double matches the production Store contract.
func (s *heldAppendStore) AppendSegment(sessionID string, seg transcribe.Segment) error {
	if s.hold.CompareAndSwap(true, false) {
		s.entered <- seg.Timestamp
		<-s.release
	}
	return s.SQLiteStore.AppendSegment(sessionID, seg)
}

// countedAppends is the manager as the roster reads its oldest stamped and
// unstored line (voice.JoinedAppends), counting each read: each check of an
// agent reads it once before it reads the lines, so a count above the one a
// test saw shows that a check ran after that point.
type countedAppends struct {
	manager *Manager
	reads   atomic.Int64
}

func (a *countedAppends) EarliestPendingAppend() time.Time {
	a.reads.Add(1)
	return a.manager.EarliestPendingAppend()
}

// aheadClock is the wall clock read ahead by ahead. A line's flush starts
// its round at once, in the millisecond that stored it, which a pointer may
// not end in yet (the roster's rangeCap); read 2 ms ahead, every line stored
// is in a millisecond that has passed, so the oldest stamped and unstored
// line is the only cap a round meets.
type aheadClock struct {
	voice.WallClock
	ahead time.Duration
}

func (c aheadClock) Now() time.Time { return c.WallClock.Now().Add(c.ahead) }

// serveRoster runs the roster as the unit does (voice.JoinedAgents.Serve),
// and returns what stops it: the stop cancels Serve and waits for it, which
// waits for every round in flight. The test's cleanup stops it too.
func serveRoster(t *testing.T, roster *voice.JoinedAgents) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan struct{})
	go func() {
		defer close(served)
		roster.Serve(ctx)
	}()
	stop = func() {
		cancel()
		<-served
	}
	t.Cleanup(stop)
	return stop
}

// waitRoster waits up to 30 s on the wall clock for done, and fails the
// test with what when it does not happen: the roster runs each round on a
// goroutine of its own, which a test outside its package cannot wait for.
func waitRoster(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen within 30 s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// pointerField is the number a pointer gives for field, and -1 when it names
// none.
func pointerField(text, field string) int {
	for line := range strings.SplitSeq(text, "\n") {
		if value, ok := strings.CutPrefix(line, field+": "); ok {
			number, err := strconv.Atoi(value)
			if err != nil {
				return -1
			}
			return number
		}
	}
	return -1
}

// TestALineStampedBeforeAPointerAndStoredAfterItIsStillNamed fails if a line
// whose flush stamped it before a pointer went, and whose insert finished
// after, is named by no pointer at all: the manager stamps a segment before
// AppendSegment returns, so the store gains lines out of the order of their
// times, and a cursor that passed one would leave it unread for ever. The
// manager, the roster and the store are the unit's own here, wired as the
// unit wires them: each flush that stores lines starts the agent's round
// (Manager.SetLinesStoredHook), and the meeting's end starts the round of
// its last pointer (Manager.SetSessionEndedHook). The second flush's own
// round runs while the first flush's line is stamped and not stored. It
// breaks if the manager stops counting a stamped segment as pending, and if
// the roster stops capping a round's range below the oldest pending stamp.
func TestALineStampedBeforeAPointerAndStoredAfterItIsStillNamed(t *testing.T) {
	db, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "joined.db"))
	if err != nil {
		t.Fatalf("open the store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	held := &heldAppendStore{SQLiteStore: db, entered: make(chan time.Time, 1), release: make(chan struct{})}
	manager := NewManager(held, nil, nil, nil, NewDetector(time.Hour), 0)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	if err := manager.ensureSessionStarted(time.Now().UTC()); err != nil {
		t.Fatalf("start session: %v", err)
	}
	sessionID := manager.SettledSession()
	sent := &lockedEnvoy{}
	appends := &countedAppends{manager: manager}
	roster := voice.NewJoinedAgents(&voice.JoinedAgentsConfig{
		Store:     db,
		Envoy:     sent,
		Meeting:   rosterMeeting(manager),
		Appends:   appends,
		PublicURL: "https://unit.example",
		Clock:     aheadClock{ahead: 2 * time.Millisecond},
		Logf:      log.Printf,
	})
	manager.SetLinesStoredHook(roster.LinesStored)
	manager.SetSessionEndedHook(roster.SessionEnded)
	if err := roster.Join(context.Background(), "agent-one", storage.MessageOrder{}); err != nil {
		t.Fatalf("join the meeting: %v", err)
	}
	stop := serveRoster(t, roster)
	waitRoster(t, "the check of agent-one at the end of the start's sweep", func() bool { return appends.reads.Load() > 0 })

	held.hold.Store(true)
	manager.buffer.AddWords(spokenWord("the line whose insert is held"))
	heldFlush := make(chan error, 1)
	go func() { heldFlush <- manager.flushBuffer() }()
	stamped := <-held.entered
	// A second flush stores a newer line while the first is between its own
	// stamp and the insert that stores it; its store starts a round, which
	// reads the held stamp.
	time.Sleep(2 * time.Millisecond)
	checked := appends.reads.Load()
	manager.buffer.AddWords(spokenWord("the line that is stored first"))
	if err := manager.flushBuffer(); err != nil {
		t.Fatalf("the second flush: %v", err)
	}
	waitRoster(t, "the round the second flush's store started", func() bool { return appends.reads.Load() > checked })
	// That round owes nothing it may send: the newer line is above the cap
	// the held stamp sets, and the held line is not stored. A round that
	// passed the stamp would send the newer line now, and its cursor would
	// pass the held line before that line lands; the wait gives such a send
	// the time to arrive before the held line is let go, so the count below
	// can see it. Nothing can arrive in it when the cap holds.
	time.Sleep(300 * time.Millisecond)
	if early := sent.all(); len(early) != 0 {
		t.Errorf("a pointer went while a line was stamped and not stored:\n%s", strings.Join(early, "\n---\n"))
	}

	close(held.release)
	if err := <-heldFlush; err != nil {
		t.Fatalf("the held flush: %v", err)
	}
	waitRoster(t, "a pointer once the held line was stored", func() bool { return len(sent.all()) > 0 })
	if err := manager.ForceEndSession(context.Background()); err != nil {
		t.Fatalf("end the meeting: %v", err)
	}
	waitRoster(t, "the last pointer of the meeting", func() bool {
		return slices.ContainsFunc(sent.all(), func(m string) bool { return strings.Contains(m, "ended: true") })
	})
	stop()

	stored, err := db.GetSegments(sessionID)
	if err != nil {
		t.Fatalf("read the stored lines: %v", err)
	}
	messages := sent.all()
	named := 0
	for _, message := range messages {
		named += pointerField(message, "lines")
	}
	t.Logf("the held flush stamped %s; stored %d lines, %d pointers named %d",
		stamped.Format(time.RFC3339Nano), len(stored), len(messages), named)
	if len(stored) != 2 {
		t.Fatalf("the meeting stored %d lines; want the 2 the flushes took", len(stored))
	}
	if named != len(stored) {
		t.Errorf("the pointers named %d of the meeting's %d lines; want every one named once:\n%s", named, len(stored), strings.Join(messages, "\n---\n"))
	}
}
