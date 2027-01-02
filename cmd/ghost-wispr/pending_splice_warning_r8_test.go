package main

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

func TestR8RecoveryResultsClearPendingWarningThroughStatus(t *testing.T) {
	runParallel(t)
	store, recording, _ := r4PendingStore(t)
	registry := newWarningsRegistry()
	failSplice := func(context.Context, string, float64, float64) (string, error) {
		return "", errors.New("splicer unavailable")
	}

	outcomes, err := recoveryRunner(store, filepath.Dir(recording), failSplice, nil).recoverPendingSplices(context.Background(), nil)
	if err != nil || len(outcomes) != 1 || outcomes[0].Recovered || outcomes[0].Err == nil {
		t.Fatalf("failed recovery = outcomes:%v err:%v, want one failed span", outcomes, err)
	}
	applyPendingSpliceRecoveryWarnings(registry, outcomes)
	if warnings := statusWarnings(t, registry); len(warnings) != 1 || !strings.Contains(warnings[0], "splicer unavailable") {
		t.Fatalf("status warnings after failed recovery = %q, want the pending-splice failure", warnings)
	}

	outcomes, err = recoveryRunner(store, filepath.Dir(recording), fakeSplice, nil).recoverPendingSplices(context.Background(), nil)
	if err != nil || len(outcomes) != 1 || !outcomes[0].Recovered || outcomes[0].Err != nil {
		t.Fatalf("successful recovery = outcomes:%v err:%v, want one recovered span", outcomes, err)
	}
	applyPendingSpliceRecoveryWarnings(registry, outcomes)
	if warnings := statusWarnings(t, registry); len(warnings) != 0 {
		t.Fatalf("status warnings after successful recovery = %q, want none", warnings)
	}
}

// TestR8RefinementFailureAfterADeletionWarnsFromItsRow fails if a
// refinement after a segment deletion that failed has no warning of its own
// on GET /api/status, if that warning says the audio needs recovery, or if
// it stays after a Retry refines the session. The start's recovery of the
// deletion runs its refinement as an attempt (refineUnfinishedDeletion),
// whose failure the attempt's commit writes on the session's row, where the
// status reads it (refinementWarnings); the audio recovery succeeded, so
// the registry holds no warning of it. The row forms of
// TestR8RefinementFailureUsesItsOwnStatusWarning and
// TestR8SuccessfulRefinementRetryClearsItsStatusWarning, whose registry key
// is deleted.
func TestR8RefinementFailureAfterADeletionWarnsFromItsRow(t *testing.T) {
	runParallel(t)
	store, recording, _ := r4PendingStore(t)
	audioDir := filepath.Dir(recording)
	var down atomic.Bool
	down.Store(true)
	manager := session.NewManager(store, nil, nil, nil, session.NewDetector(time.Hour), 0)
	manager.SetBatchTranscriber(batchFunc(func(ctx context.Context, path string) (transcribe.BatchResult, error) {
		if down.Load() {
			return transcribe.BatchResult{}, errors.New("the transcription service is down")
		}
		return oneLineTranscriber("refined words").Transcribe(ctx, path)
	}))
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	runner := recoveryRunner(store, audioDir, fakeSplice, manager.RefineSession)
	runner.background = manager

	outcomes, err := runner.recoverPendingSplices(context.Background(), nil)
	if err != nil || len(outcomes) != 1 || !outcomes[0].Recovered || outcomes[0].Err == nil {
		t.Fatalf("refinement failure = outcomes:%v err:%v, want one recovered, failed span", outcomes, err)
	}
	registry := newWarningsRegistry()
	applyPendingSpliceRecoveryWarnings(registry, outcomes)
	status := apiStatusWarnings(registry, newRefusedCuts(store), func() string { return audioDir })
	warnings := status()
	if len(warnings) != 1 || !strings.HasPrefix(warnings[0], "Session session is not refined: ") || !strings.Contains(warnings[0], "the transcription service is down") || !strings.HasSuffix(warnings[0], ". Press Retry refinement.") || strings.Contains(warnings[0], "needs audio recovery") {
		t.Fatalf("status warnings after the deletion's refinement failed = %q, want the row's one warning of the failed refinement, with no audio-recovery claim", warnings)
	}

	down.Store(false)
	if err := retryRunner(store, func() string { return audioDir }, nil, manager.RefineSession, registry).retryRefinement(context.Background(), "session"); err != nil {
		t.Fatalf("Retry refinement: %v", err)
	}
	if warnings := status(); len(warnings) != 0 {
		t.Fatalf("status warnings after a Retry refined the session = %q, want none", warnings)
	}
}
