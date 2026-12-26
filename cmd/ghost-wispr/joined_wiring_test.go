package main

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// recordingManager is the recorder's manager as the roster's wiring uses it:
// it names the meeting that records, answers for the lines it has stamped
// and not yet stored, and keeps the hook its end path runs.
type recordingManager struct {
	session string
	pending atomic.Pointer[time.Time]
	asked   atomic.Int64
	sealed  func(sessionID string)
}

func (m *recordingManager) SettledSession() string { return m.session }

func (m *recordingManager) EndingSession() bool { return false }

func (m *recordingManager) EarliestPendingAppend() time.Time {
	m.asked.Add(1)
	if at := m.pending.Load(); at != nil {
		return *at
	}
	return time.Time{}
}

func (m *recordingManager) SetSessionSealedHook(hook func(sessionID string)) { m.sealed = hook }

// countingEnvoy is Envoy as the roster's wiring meets it: it reports each
// agent live and counts what it is sent.
type countingEnvoy struct{ sent atomic.Int64 }

func (e *countingEnvoy) Lookup(_ context.Context, id string) (envoy.SessionInfo, error) {
	return envoy.SessionInfo{SessionID: id, State: envoy.StateLive, Title: "agent " + id}, nil
}

func (e *countingEnvoy) Send(_ context.Context, _ *envoy.SendRequest) (envoy.SendResult, error) {
	e.sent.Add(1)
	return envoy.SendResult{RecipientState: envoy.StateLive, State: "connected"}, nil
}

// joinedWiring is the roster the unit builds, over a real store with one
// meeting that records and one agent joined to it, and the line the meeting
// stored at at.
func joinedWiring(t *testing.T, at time.Time) (*storage.SQLiteStore, *recordingManager, *countingEnvoy, interface {
	Round(context.Context)
}) {
	t.Helper()
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.CreateSession("sess-1", at.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendSegment("sess-1", transcribe.Segment{Text: "the bridge holds", Timestamp: at}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddJoinedAgent("agent-1", "", "sess-1", at.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	manager := &recordingManager{session: "sess-1"}
	agents := &countingEnvoy{}
	return store, manager, agents, joinedAgents(manager, store, agents, "https://unit.example.test", time.Minute, func() bool { return true })
}

// TestTheRosterStopsBelowTheRecordersStampedLines fails if the unit builds
// the roster without the manager's reader of the lines it has stamped and
// not yet stored. The roster would then cap each pointer at the millisecond
// that runs, and a line the recorder stamped earlier and stores later would
// land under a cursor an agent already has, in no range at all. Every test
// of the roster passes without this wiring, because its own rig supplies
// that reader: this is where the unit's own wiring is read.
func TestTheRosterStopsBelowTheRecordersStampedLines(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	store, manager, agents, roster := joinedWiring(t, at)
	// A flush has stamped a line of that same millisecond and has not
	// stored it yet.
	stamped := at
	manager.pending.Store(&stamped)

	roster.Round(context.Background())

	if manager.asked.Load() == 0 {
		t.Fatalf("the round never asked the manager for the lines it has stamped: the roster is built without that reader")
	}
	if sent := agents.sent.Load(); sent != 0 {
		t.Fatalf("the round sent %d pointers over a line the recorder had stamped and not stored, want none", sent)
	}

	// The flush stores its line; the next round names both.
	if err := store.AppendSegment("sess-1", transcribe.Segment{Text: "the hinge is cut", Timestamp: at}); err != nil {
		t.Fatal(err)
	}
	manager.pending.Store(nil)
	roster.Round(context.Background())

	if sent := agents.sent.Load(); sent != 1 {
		t.Errorf("the round after the flush sent %d pointers, want the one that names both lines", sent)
	}
	open, err := store.OpenJoinedAgents()
	if err != nil || len(open) != 1 {
		t.Fatalf("the store holds %+v (%v), want the one open join", open, err)
	}
	if open[0].SinceMs != at.UnixMilli() {
		t.Errorf("the join's cursor is %d, want %d: the pointer named both lines of that millisecond", open[0].SinceMs, at.UnixMilli())
	}
}

// TestTheRecordersSealedHookEndsTheMeetingsJoins fails if the unit builds
// the roster without giving the manager its sealed hook. The last range of
// each join would then be fixed by a later round, after the refinement that
// replaces the meeting's lines and their times can have started, and the
// agent would be told of lines the meeting no longer holds. The hook must
// also send nothing: the unit's stop waits for it.
func TestTheRecordersSealedHookEndsTheMeetingsJoins(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	store, manager, agents, _ := joinedWiring(t, at)
	if manager.sealed == nil {
		t.Fatalf("the unit built the roster without giving the manager a sealed hook")
	}
	if err := store.EndSession("sess-1", at.Add(time.Second), "", ""); err != nil {
		t.Fatal(err)
	}

	manager.sealed("sess-1")

	open, err := store.OpenJoinedAgents()
	if err != nil || len(open) != 0 {
		t.Errorf("the hook left %+v open (%v), want the join of the ended meeting ended", open, err)
	}
	owed, err := store.JoinedAgentsOwedAPointer()
	if err != nil || len(owed) != 1 || owed[0].Owed == nil {
		t.Fatalf("the hook left %+v owed (%v), want one last pointer fixed", owed, err)
	}
	if owed[0].Owed.Lines != 1 || owed[0].Owed.ToMs != at.UnixMilli() {
		t.Errorf("the last pointer names %d lines to %d; want 1 to %d", owed[0].Owed.Lines, owed[0].Owed.ToMs, at.UnixMilli())
	}
	if sent := agents.sent.Load(); sent != 0 {
		t.Errorf("the hook sent %d messages, want none: the unit's stop waits for it", sent)
	}
}
