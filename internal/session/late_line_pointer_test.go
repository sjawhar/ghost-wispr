package session

import (
	"context"
	"log"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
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

// pointerEnvoy takes the roster's pointers, as the unit's Envoy session does.
type pointerEnvoy struct{ messages []string }

func (*pointerEnvoy) Lookup(context.Context, string) (envoy.SessionInfo, error) {
	return envoy.SessionInfo{State: envoy.StateLive, Title: "A joined agent"}, nil
}

func (e *pointerEnvoy) Send(_ context.Context, request *envoy.SendRequest) (envoy.SendResult, error) {
	e.messages = append(e.messages, request.Message)
	return envoy.SendResult{State: "connected"}, nil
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
// manager, the roster and the store are the unit's own here. It breaks if
// the manager stops counting a stamped segment as pending, and if the roster
// stops capping a round's range below the oldest pending stamp.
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
	sent := &pointerEnvoy{}
	roster := voice.NewJoinedAgents(&voice.JoinedAgentsConfig{
		Store:     db,
		Envoy:     sent,
		Meeting:   rosterMeeting(manager),
		Appends:   manager,
		PublicURL: "https://unit.example",
		Logf:      log.Printf,
	})
	if err := roster.Join(context.Background(), "agent-one", storage.MessageOrder{}); err != nil {
		t.Fatalf("join the meeting: %v", err)
	}

	held.hold.Store(true)
	manager.buffer.AddWords(spokenWord("the line whose insert is held"))
	heldFlush := make(chan error, 1)
	go func() { heldFlush <- manager.flushBuffer() }()
	stamped := <-held.entered
	// A second flush stores a newer line while the first is between its own
	// stamp and the insert that stores it.
	time.Sleep(2 * time.Millisecond)
	manager.buffer.AddWords(spokenWord("the line that is stored first"))
	if err := manager.flushBuffer(); err != nil {
		t.Fatalf("the second flush: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	roster.Round(context.Background())

	close(held.release)
	if err := <-heldFlush; err != nil {
		t.Fatalf("the held flush: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	roster.Round(context.Background())
	if err := manager.ForceEndSession(context.Background()); err != nil {
		t.Fatalf("end the meeting: %v", err)
	}
	roster.SessionEnded(context.Background(), sessionID)

	stored, err := db.GetSegments(sessionID)
	if err != nil {
		t.Fatalf("read the stored lines: %v", err)
	}
	named := 0
	for _, message := range sent.messages {
		named += pointerField(message, "lines")
	}
	t.Logf("the held flush stamped %s; stored %d lines, %d pointers named %d",
		stamped.Format(time.RFC3339Nano), len(stored), len(sent.messages), named)
	if len(sent.messages) == 0 {
		t.Fatal("control: the roster sent the joined agent no pointer at all")
	}
	if len(stored) != 2 {
		t.Fatalf("the meeting stored %d lines; want the 2 the flushes took", len(stored))
	}
	if named != len(stored) {
		t.Errorf("the pointers named %d of the meeting's %d lines; want every one named once", named, len(stored))
	}
}
