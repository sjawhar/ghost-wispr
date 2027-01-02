package main

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/session"
)

// TestAPausesEndWithinTheGraceLeavesTheStopNoError fails if the pause's
// settlement releases its session end's context (session.Manager.EndContext)
// before its work, which the stop waits for, has ended. A stop past its
// deadline that wakes between the two finds no end under way and work still
// running, gives up on that work, and returns its deadline's error, though
// the pause's end finished within the stored-words grace and its work was
// about to end. The test holds that window open: once the settlement's end
// has returned, its work waits until the test lets it end. The stop must
// still wait then, and return nil once the work has ended. The control
// checks that the stop waits while the end runs.
func TestAPausesEndWithinTheGraceLeavesTheStopNoError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := session.NewManager(nil, nil, nil, nil, session.NewDetector(time.Hour), 0)
		sessions := &heldSettlementEnd{Manager: manager, entered: make(chan struct{}), release: make(chan struct{})}
		background := &heldWorkEnd{backgroundWork: manager, ended: make(chan struct{}), release: make(chan struct{})}
		app, stopApp := context.WithCancel(context.Background())
		defer stopApp()
		capture := newSessionCaptureGate(app, sessions, noPreroll{}, func() deepgramFinalizer { return nil }, time.Second, testEndRetry, nopLogf)
		capture.background = background
		capture.Pause()
		<-sessions.entered
		// The shutdown's deadline has passed: the stop waits past it only
		// while a session end on its end context is under way.
		shutdown, cancel := context.WithDeadline(context.Background(), time.Now())
		defer cancel()
		stopped := make(chan error, 1)
		go func() { stopped <- manager.StopBackground(shutdown) }()
		synctest.Wait()
		select {
		case err := <-stopped:
			t.Errorf("control: the stop returned %v while the pause's end ran on its end context, want it to wait", err)
		default:
		}
		close(sessions.release)
		<-background.ended
		synctest.Wait()
		select {
		case err := <-stopped:
			t.Errorf("the stop returned %v once the pause's end had returned and before the settlement's work ended: it gave up on work about to end, want it to wait for that work and return nil", err)
			close(background.release)
			return
		default:
		}
		close(background.release)
		if err := <-stopped; err != nil {
			t.Errorf("the stop = %v once the pause's settlement ended within the grace, want nil", err)
		}
	})
}

// heldSettlementEnd is the session manager whose ForceEndSession waits until
// release closes, once it has closed entered. It is called once.
type heldSettlementEnd struct {
	*session.Manager
	entered, release chan struct{}
}

func (s *heldSettlementEnd) ForceEndSession(ctx context.Context) error {
	close(s.entered)
	<-s.release
	return s.Manager.ForceEndSession(ctx)
}

// heldWorkEnd is background work whose Run, once its work has returned,
// closes ended and waits until release closes before the work counts as
// ended. It runs one work.
type heldWorkEnd struct {
	backgroundWork
	ended, release chan struct{}
}

func (b *heldWorkEnd) Run(ctx context.Context, f func(ctx context.Context) error) error {
	return b.backgroundWork.Run(ctx, func(ctx context.Context) error {
		err := f(ctx)
		close(b.ended)
		<-b.release
		return err
	})
}

// noPreroll is a recorder that keeps no preroll audio.
type noPreroll struct{}

func (noPreroll) DiscardPreroll() {}
