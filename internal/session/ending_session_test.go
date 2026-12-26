package session

import (
	"context"
	"testing"
	"time"
)

// TestEndingSessionIsTrueFromTheClaimUntilTheSessionIsCleared fails if
// EndingSession does not report an end of the session for the whole of it:
// the roster of joined agents reads it, with SettledSession, so that an
// agent that joins while a meeting is ending listens to the next recorder
// session, not to the one that is going, which SettledSession still names
// meanwhile.
// The end is held in the recorder, which it calls while it holds the claim.
func TestEndingSessionIsTrueFromTheClaimUntilTheSessionIsCleared(t *testing.T) {
	store := newStoreMock()
	recorder := &recorderMock{}
	entered, release := blockFirstEnd(recorder)
	manager := NewManager(store, recorder, nil, &hubMock{}, NewDetector(time.Hour), 0)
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
	if manager.EndingSession() {
		t.Fatalf("EndingSession is true while session %s records and no end has begun", sessionID)
	}

	ended := make(chan error, 1)
	go func() { ended <- manager.endCurrentSession(context.Background()) }()
	waitClosed(t, entered, "the end to reach the recorder")

	if !manager.EndingSession() {
		t.Errorf("EndingSession is false while the end of session %s holds the recorder", sessionID)
	}
	if active, _ := manager.ActiveSession(); active != sessionID {
		t.Errorf("ActiveSession = %q while the end runs, want the ending session %q", active, sessionID)
	}

	close(release)
	if err := <-ended; err != nil {
		t.Fatalf("end session: %v", err)
	}
	if manager.EndingSession() {
		t.Error("EndingSession is true once the end has returned")
	}
	if active, _ := manager.ActiveSession(); active != "" {
		t.Errorf("ActiveSession = %q once the end has returned, want no session", active)
	}
}
