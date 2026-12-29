package session

import (
	"context"
	"errors"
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

// TestEndingSessionHoldsThroughAnEndThatFailedAfterTheRecordingClosed fails
// if EndingSession reports no end while an end of the session that failed
// after it stored the close time waits for its retry. The retry ends the
// session at that close time, so an agent that joins in between and listens
// to the session would be over at once, with a leave before its join. It
// breaks if EndingSession reads only the end under way. The retry that
// writes the end is the control: then it reports none.
func TestEndingSessionHoldsThroughAnEndThatFailedAfterTheRecordingClosed(t *testing.T) {
	store := newStoreMock()
	recorder := &recorderMock{endErr: errors.New("encode the recording: no space left on device")}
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

	if err := manager.endCurrentSession(context.Background()); err == nil {
		t.Fatal("the end saved a recording the recorder could not save")
	}
	if !manager.EndingSession() {
		t.Errorf("EndingSession is false while the end of session %s that failed to save its recording waits to be retried", sessionID)
	}
	if active, _ := manager.ActiveSession(); active != sessionID {
		t.Fatalf("ActiveSession = %q after the failed end, want %q still current", active, sessionID)
	}

	recorder.mu.Lock()
	recorder.endErr = nil
	recorder.mu.Unlock()
	if err := manager.endCurrentSession(context.Background()); err != nil {
		t.Fatalf("retry the end: %v", err)
	}
	if manager.EndingSession() {
		t.Error("control: EndingSession is true once the retried end has written the session's end")
	}
}
