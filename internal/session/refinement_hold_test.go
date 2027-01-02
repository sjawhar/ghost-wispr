package session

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

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// sealingStore is the unit's store with reads of a meeting's lines that
// fail while failures is above 0, one for each read, and that closes refined
// once the meeting's refinement is published. owedReads counts the reads of
// the joins owed a last pointer that have returned.
type sealingStore struct {
	*storage.SQLiteStore
	failures  atomic.Int32
	owedReads atomic.Int32
	refined   chan struct{}
	once      sync.Once
}

func (s *sealingStore) SegmentsInRange(sessionID string, sinceMs, untilMs int64) ([]transcribe.Segment, error) {
	if s.failures.Add(-1) >= 0 {
		return nil, errors.New("the lines could not be read")
	}
	return s.SQLiteStore.SegmentsInRange(sessionID, sinceMs, untilMs)
}

func (s *sealingStore) JoinedAgentsOwedAPointer() ([]storage.JoinedAgent, error) {
	owed, err := s.SQLiteStore.JoinedAgentsOwedAPointer()
	s.owedReads.Add(1)
	return owed, err
}

//nolint:gocritic // Test double matches the production Store contract.
func (s *sealingStore) PublishRefinement(claim storage.RefinementClaim, transcript, model string, words []storage.RefinedWord, segments []storage.RefinedSegment) (int, storage.SummaryClaim, error) {
	n, summary, err := s.SQLiteStore.PublishRefinement(claim, transcript, model, words, segments)
	if err == nil {
		s.once.Do(func() { close(s.refined) })
	}
	return n, summary, err
}

// lockedEnvoy takes the roster's pointers, as the unit's Envoy session does,
// from sends that may run together.
type lockedEnvoy struct {
	mu       sync.Mutex
	messages []string
}

func (*lockedEnvoy) Lookup(context.Context, string) (envoy.SessionInfo, error) {
	return envoy.SessionInfo{State: envoy.StateLive, Title: "A joined agent"}, nil
}

func (e *lockedEnvoy) Send(_ context.Context, request *envoy.SendRequest) (envoy.SendResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.messages = append(e.messages, request.Message)
	return envoy.SendResult{State: "connected"}, nil
}

func (e *lockedEnvoy) all() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.messages...)
}

// TestTheManagersRefinementWaitsForEveryLastRange fails if the unit's own
// manager starts a meeting's refinement before the roster has fixed the
// last range of every join of it over the lines the room spoke: a join that
// waited for the meeting, and a join whose count of the lines failed on
// every try of the end's call to the sealed hook. The manager holds the
// refinement while the hook reports an error, and calls it again
// (awaitSessionSealed). The end hook waits for the refinement before it
// sends, a schedule the manager allows. A join bound before the end is the
// control. It breaks if the sealed hook fixes only bound joins, if it
// reports nil whatever it could not fix, and if the manager starts the
// refinement whatever the hook answered.
//
// The roster's start sweep is an event: it checks each agent (Serve), and
// an agent owed a line of the meeting that records gets its live pointer
// then (spec, "The pointer"), whose lines the last pointer then leaves out.
// The sweep runs on a goroutine of the roster's own, so the test waits for
// it to read the table, while no join is in it, before the meeting starts:
// a sweep that came after the first flush would send that live pointer, and
// the test would no longer read the last pointer alone.
func TestTheManagersRefinementWaitsForEveryLastRange(t *testing.T) {
	for _, tc := range []struct {
		name     string
		waiting  bool
		failures int32
	}{
		{"control: a join bound before the end", false, 0},
		{"a join that waited for the meeting", true, 0},
		{"one read of the lines fails", false, 1},
		{"every try of the end's call fails", false, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "joined.db"))
			if err != nil {
				t.Fatalf("open the store: %v", err)
			}
			t.Cleanup(func() { _ = db.Close() })
			store := &sealingStore{SQLiteStore: db, refined: make(chan struct{})}
			recorder := &recorderMock{recordingPath: filepath.Join(t.TempDir(), "meeting.mp3")}
			manager := NewManager(store, recorder, nil, nil, NewDetector(time.Hour), 0)
			t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
			sent := &lockedEnvoy{}
			roster := voice.NewJoinedAgents(&voice.JoinedAgentsConfig{
				Store:     store,
				Envoy:     sent,
				Appends:   manager,
				Meeting:   rosterMeeting(manager),
				PublicURL: "https://unit.example.test",
				Logf:      t.Logf,
			})
			manager.SetSessionSealedHook(roster.SessionSealed)
			stop := serveRoster(t, roster)
			// Nothing but the start's sweep reads the joins owed a last
			// pointer before the JOIN below, and the sweep makes all its
			// reads in one hold of the roster's lock (sweptAgents), which
			// the JOIN takes too: once one read has returned, the sweep
			// reads no join and checks no agent.
			waitRoster(t, "the roster's start sweep", func() bool { return store.owedReads.Load() > 0 })
			manager.SetBatchTranscriber(batchTranscriberMock{transcript: "the refined line", model: "refinement-model"})
			endHook := make(chan struct{})
			manager.SetSessionEndedHook(func(sessionID string) {
				defer close(endHook)
				select {
				case <-store.refined:
				case <-time.After(30 * time.Second):
					t.Error("the meeting's refinement never ran")
				}
				roster.SessionEnded(sessionID)
			})

			if tc.waiting {
				if err := roster.Join(context.Background(), "agent-1", storage.MessageOrder{}); err != nil {
					t.Fatalf("JOIN: %v", err)
				}
			}
			if err := manager.ensureSessionStarted(time.Now().UTC()); err != nil {
				t.Fatalf("start session: %v", err)
			}
			id := manager.SettledSession()
			if !tc.waiting {
				if err := roster.Join(context.Background(), "agent-1", storage.MessageOrder{}); err != nil {
					t.Fatalf("JOIN: %v", err)
				}
			}
			for i := range 3 {
				manager.buffer.AddWords(spokenWord(fmt.Sprintf("the line the room spoke %d", i)))
				if err := manager.flushBuffer(); err != nil {
					t.Fatalf("flush: %v", err)
				}
				time.Sleep(2 * time.Millisecond)
			}
			spoken, err := db.GetSegments(id)
			if err != nil || len(spoken) != 3 {
				t.Fatalf("the meeting stored %d lines (%v), want 3", len(spoken), err)
			}
			last := spoken[2].Timestamp.UnixMilli()
			store.failures.Store(tc.failures)

			if err := manager.ForceEndSession(context.Background()); err != nil {
				t.Fatalf("end the meeting: %v", err)
			}
			select {
			case <-endHook:
			case <-time.After(60 * time.Second):
				t.Fatal("the end hook never returned")
			}
			// The end hook's event starts the agent's round, which sends the
			// last pointer on a goroutine of the roster's own; the stop waits
			// for every round in flight, so no second send can come after
			// the count.
			waitRoster(t, "the last pointer of the meeting", func() bool {
				return slices.ContainsFunc(sent.all(), func(m string) bool { return strings.Contains(m, "\nended: true\n") })
			})
			stop()

			refined, err := db.GetSegments(id)
			if err != nil {
				t.Fatal(err)
			}
			// The test tells a range fixed before the refinement from one
			// counted after it only while the refinement changes the count.
			if len(refined) >= 3 {
				t.Fatalf("precondition: the refinement left %d lines of the 3 the room spoke; this test needs fewer", len(refined))
			}
			messages := sent.all()
			if len(messages) != 1 {
				t.Fatalf("Envoy took %d pointers, want the last pointer alone:\n%v", len(messages), messages)
			}
			lines, to := pointerField(messages[0], "lines"), pointerField(messages[0], "to_ms")
			t.Logf("the room spoke 3 lines to %d; the refinement left %d; the last pointer names %d lines to %d", last, len(refined), lines, to)
			if lines != 3 || int64(to) != last {
				t.Errorf("the last pointer names %d lines to %d; want the 3 lines the room spoke, to %d:\n%s", lines, to, last, messages[0])
			}
		})
	}
}
