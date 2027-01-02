package session

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/stopping"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// TestARestoreTheStopCutOffIsNotRecordedFailed fails if an attempt at a
// session's refinement whose restore of the recording the app's stop cut off
// (a Retry's, a merge's, or the start's deletion recovery's) is recorded
// failed (FailRefinementAttempt). The app's stop ends the app's context with
// stopping.ErrStopped before the session manager's StopBackground runs, so the
// attempt's failure can reach the manager first. It must record nothing: the
// row stays as the attempt's start left it, and the attempt holds the
// refinement, for the next start's recovery to retry, as when StopBackground
// has run and refuses the write. A restore
// that failed with no stop is recorded failed, with the page's Retry (the
// control).
func TestARestoreTheStopCutOffIsNotRecordedFailed(t *testing.T) {
	runParallel(t)
	const id = "20261120080131"
	for _, stopped := range []bool{true, false} {
		t.Run(map[bool]string{true: "cut off by the app's stop", false: "failed with no stop (control)"}[stopped], func(t *testing.T) {
			db := openStore(t, "restore-stop.db")
			endedWithWords(t, db, id, "the live words", storage.OwesRefinement)
			manager := NewManager(db, nil, &countingSummaries{}, nil, NewDetector(time.Hour), 0)
			t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
			// The unit refines recordings, so the session owes the attempt.
			manager.SetBatchTranscriber(batchTranscriberMock{err: errors.New("no transcription runs: the attempt ends in its restore")})
			appCtx, stopApp := context.WithCancelCause(context.Background())
			defer stopApp(nil)
			ctx, err := manager.StartRefinement(appCtx, id)
			if err != nil {
				t.Fatalf("control: StartRefinement: %v", err)
			}
			claim, carried, err := RefinementClaimOf(ctx, id)
			if err != nil || !carried {
				t.Fatalf("control: the attempt's context carries no claim (%t, %v)", carried, err)
			}
			atStart, err := db.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			cause := errors.New("drive refused the restore")
			if stopped {
				stopApp(stopping.ErrStopped) // the app's stop (main), before StopBackground
				cause = fmt.Errorf("restore recording for refinement: %w", ctx.Err())
			}
			failErr := manager.FailRefinementAttempt(ctx, id, time.Time{}, cause.Error(), cause)
			sess, getErr := db.GetSession(id)
			if getErr != nil {
				t.Fatal(getErr)
			}
			t.Logf("FailRefinementAttempt returned %v; refinement %q %q", failErr, sess.RefinementStatus, sess.RefinementError)
			if !stopped {
				if sess.RefinementStatus != storage.RefinementFailed || !errors.Is(failErr, ErrRefinementFailed) {
					t.Fatalf("control: a restore that failed left the refinement %q and returned %v; want %q and ErrRefinementFailed", sess.RefinementStatus, failErr, storage.RefinementFailed)
				}
				return
			}
			held, err := db.RefinementHeld(claim)
			if err != nil {
				t.Fatal(err)
			}
			if sess.RefinementStatus != atStart.RefinementStatus || sess.RefinementError != atStart.RefinementError || !held {
				t.Errorf("FAULT: the stop left the refinement %q (%q), held by the attempt: %t; want it as the attempt's start left it, %q (%q), and held, for the next start's recovery",
					sess.RefinementStatus, sess.RefinementError, held, atStart.RefinementStatus, atStart.RefinementError)
			}
			if !errors.Is(failErr, stopping.ErrStopped) {
				t.Errorf("FAULT: FailRefinementAttempt returned %v; want stopping.ErrStopped, as once StopBackground has run", failErr)
			}
		})
	}
}
