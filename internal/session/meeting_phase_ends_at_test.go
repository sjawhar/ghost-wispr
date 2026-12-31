package session

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// endTimesStore is the mock store, keeping the time each end gave for the
// close of a session and for its end. holdClose stops the next
// RecordSessionClose and holdEnd the next EndSession where they are, and
// failEnd fails the next EndSession, as a store that refused the write does.
type endTimesStore struct {
	*storeMock
	mu        sync.Mutex
	closedAt  map[string]time.Time
	endedAt   map[string]time.Time
	holdClose *heldWrite
	holdEnd   *heldWrite
	failEnd   bool
}

// heldWrite is a held store write: closed when it starts, and what lets it go.
type heldWrite struct {
	entered, release chan struct{}
}

func newHeldWrite() *heldWrite {
	return &heldWrite{entered: make(chan struct{}), release: make(chan struct{})}
}

func (s *endTimesStore) RecordSessionClose(id string, closedAt time.Time) error {
	s.mu.Lock()
	s.closedAt[id] = closedAt
	held := s.holdClose
	s.holdClose = nil
	s.mu.Unlock()
	if held != nil {
		close(held.entered)
		<-held.release
	}
	return s.storeMock.RecordSessionClose(id, closedAt)
}

func (s *endTimesStore) EndSession(id string, endedAt time.Time, audioPath, queue string, opts ...storage.EndOption) error {
	s.mu.Lock()
	held, fail := s.holdEnd, s.failEnd
	s.holdEnd, s.failEnd = nil, false
	s.mu.Unlock()
	if held != nil {
		close(held.entered)
		<-held.release
	}
	if fail {
		return errors.New("database is locked")
	}
	s.mu.Lock()
	s.endedAt[id] = endedAt
	s.mu.Unlock()
	return s.storeMock.EndSession(id, endedAt, audioPath, queue, opts...)
}

func (s *endTimesStore) times(id string) (closedAt, endedAt time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closedAt[id], s.endedAt[id]
}

// TestTheMeetingPhaseNamesWhenTheEndUnderWayEndsTheMeeting fails if
// MeetingPhase, while an end of the session runs, does not name the time that
// end ends the session at: the close time it stores and the ended_at it
// writes. For a moment after the claim the store holds no close time, and
// the roster of joined agents tells a join made before the end, which the
// end's seal binds to the meeting, from one made after it, which listens to
// the next meeting, by this time alone (voice, bindWaitingThroughEndLocked).
// The retry of an end that failed after it stored the close time ends the
// session at that time, and names it.
//
// The controls: no time while the session records, nor once the end is done.
func TestTheMeetingPhaseNamesWhenTheEndUnderWayEndsTheMeeting(t *testing.T) {
	for _, retry := range []bool{false, true} {
		name := "an end, read before it stores the close time"
		if retry {
			name = "the retry of an end that failed after it stored the close time"
		}
		t.Run(name, func(t *testing.T) {
			store := &endTimesStore{storeMock: newStoreMock(), closedAt: map[string]time.Time{}, endedAt: map[string]time.Time{}}
			manager := NewManager(store, &recorderMock{}, nil, &hubMock{}, NewDetector(time.Hour), 0)
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := manager.StopBackground(ctx); err != nil {
					t.Errorf("stop the background work: %v", err)
				}
			})
			if err := manager.ensureSessionStarted(time.Now().UTC()); err != nil {
				t.Fatalf("start session: %v", err)
			}
			sessionID := manager.currentSession()
			if id, phase, endsAt := manager.MeetingPhase(); id != sessionID || phase != PhaseRecording || !endsAt.IsZero() {
				t.Errorf("control: while the session records the manager reports %q in %s ending at %v; want %q in %s with no end time", id, phase, endsAt, sessionID, PhaseRecording)
			}

			gate := newHeldWrite()
			if retry {
				store.mu.Lock()
				store.failEnd = true
				store.mu.Unlock()
				if err := manager.endCurrentSession(context.Background()); err == nil {
					t.Fatal("setup: the end whose write the store refuses succeeded")
				}
				if _, phase, endsAt := manager.MeetingPhase(); phase != PhaseEndFailedRecording || !endsAt.IsZero() {
					t.Fatalf("setup: after the failed end the manager reports %s ending at %v; want %s with no end time", phase, endsAt, PhaseEndFailedRecording)
				}
				store.mu.Lock()
				store.holdEnd = gate
				store.mu.Unlock()
			} else {
				store.mu.Lock()
				store.holdClose = gate
				store.mu.Unlock()
			}
			ended := make(chan error, 1)
			go func() { ended <- manager.endCurrentSession(context.Background()) }()
			waitClosed(t, gate.entered, "the end to reach the held store write")

			id, phase, endsAt := manager.MeetingPhase()
			closedAt, _ := store.times(sessionID)
			close(gate.release)
			if err := <-ended; err != nil {
				t.Fatalf("end session: %v", err)
			}
			_, endedAt := store.times(sessionID)
			if closedAt.IsZero() || !closedAt.Equal(endedAt) {
				t.Fatalf("setup: the end stored the close time %v and ended the session at %v; want one time", closedAt, endedAt)
			}
			if id != sessionID || phase != PhaseEnding || !endsAt.Equal(endedAt) {
				t.Errorf("while the end runs the manager reports %q in %s ending at %v; want %q in %s ending at %v, the time the end wrote", id, phase, endsAt, sessionID, PhaseEnding, endedAt)
			}
			if _, phase, endsAt := manager.MeetingPhase(); phase != PhaseNone || !endsAt.IsZero() {
				t.Errorf("control: once the end is done the manager reports %s ending at %v; want %s with no end time", phase, endsAt, PhaseNone)
			}
		})
	}
}
