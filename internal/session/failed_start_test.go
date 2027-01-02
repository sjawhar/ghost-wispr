package session

import (
	"errors"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// TestAFailedStartDiscardsTheSession fails if a start whose recorder failed
// leaves its session ended in the store, as a meeting with no lines: a
// session whose recording never started is no meeting, so it is discarded,
// and no meeting list, join or Drive sync counts it.
func TestAFailedStartDiscardsTheSession(t *testing.T) {
	runParallel(t)
	store := openStore(t, "start.db")
	manager := NewManager(store, &recorderMock{startErr: errors.New("synthetic recorder start failure")}, nil, nil, NewDetector(time.Hour), 0)
	if err := manager.ensureSessionStarted(time.Now().UTC()); err == nil {
		t.Fatal("control: the start whose recorder failed reported no error")
	}
	var id, status string
	if err := store.DB().QueryRow(`SELECT id, status FROM sessions`).Scan(&id, &status); err != nil {
		t.Fatal(err)
	}
	if status != storage.SessionDiscarded {
		t.Errorf("the session whose recording never started is %q, want %q", status, storage.SessionDiscarded)
	}
}
