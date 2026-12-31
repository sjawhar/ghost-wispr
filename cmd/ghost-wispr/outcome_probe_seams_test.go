package main

// The seams of the round-12 outcome-ownership probes (outcome_owner_r12_test.go,
// outcome_harness_test.go): each call of an API that the round-12 plan deletes
// or changes is here, behind one small helper, and only here. This is the
// version for the tree before the change. The other files are the same in
// every tree; this one is the file to replace.

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/server"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// probeStatusWarnings is the warnings GET /api/status lists for store and
// registry (apiStatusWarnings).
func probeStatusWarnings(store *storage.SQLiteStore, registry *warningsRegistry) []string {
	return apiStatusWarnings(registry, newRefusedCuts(store))()
}

// probeStatusWarningsIn is probeStatusWarnings for a unit whose recordings
// are in audioDir, where the warnings read from the rows check, as Retry
// does, for a recording on the unit. The tree before the change keeps no
// warning in a row, so audioDir is not read here.
func probeStatusWarningsIn(store *storage.SQLiteStore, registry *warningsRegistry, _ string) []string {
	return probeStatusWarnings(store, registry)
}

// probeRecoverAtStart is the start's recovery of the refinements the last
// stop cut off, with the warnings it gives on registry, as main runs it
// before anything can start a refinement.
func probeRecoverAtStart(store stopRecoveryStore, registry *warningsRegistry) *stopRecovery {
	recovery := recoverAtStart(store)
	recovery.warnRefinementsToRetry(registry)
	return recovery
}

// probeRetryAtStart starts the start's automatic retries in the background
// (stopRecovery.retry); recovery.retries waits for them.
func probeRetryAtStart(ctx context.Context, recovery *stopRecovery, registry *warningsRegistry, retryRefinement func(context.Context, string) error) {
	recovery.retry(ctx, registry, retryRefinement)
}

// probeWireRefinementWarnings gives registry the manager's refinement
// warnings, as main does.
func probeWireRefinementWarnings(manager *session.Manager, registry *warningsRegistry) {
	manager.SetRefinementWarningHook(refinementWarningHook(registry))
}

// probeRetryFailed reports whether warnings, the text of GET /api/status,
// tell that a Retry refinement of session id failed.
func probeRetryFailed(warnings []string, id string) bool {
	for _, warning := range warnings {
		if strings.Contains(warning, "Retry refinement failed for session "+id) {
			return true
		}
	}
	return false
}

// probeAppDeleteRunner is the app's delete runner (newAppDeleteRunner), which
// also runs the person's Retry refinement.
func probeAppDeleteRunner(store *storage.SQLiteStore, cfgStore *config.Store, manager *session.Manager, refused *refusedCuts, registry *warningsRegistry) (*segmentDeleteRunner, error) {
	return newAppDeleteRunner(store, cfgStore, manager, refused, registry, discardLogger)
}

// probeRetryRunner is a delete runner for the person's Retry refinement
// (retryRunner): it restores the recording with ensure and refines with
// refine.
func probeRetryRunner(store *storage.SQLiteStore, audioDir func() string, ensure func(context.Context, storage.Session) (deletionRecordingSet, error), refine func(context.Context, string, string, time.Time) error, registry *warningsRegistry) *segmentDeleteRunner {
	return retryRunner(store, audioDir, ensure, refine, registry)
}

// probeWireStoreWork gives hooks the API requests' work on the store, as main
// wires it (wireStoreWork).
func probeWireStoreWork(hooks *server.ControlHooks, manager *session.Manager, store *storage.SQLiteStore, runner *segmentDeleteRunner, summarizer unitSummarizer, hub summaryBroadcaster, cfgStore *config.Store) {
	wireStoreWork(hooks, &storeWork{
		manager: manager, store: store, drive: &driveSync{}, deletion: runner,
		summarizer:                    fixedSummarizerOf(summarizer),
		hub:                           hub,
		publishSummaryReady:           func(string) {},
		recordMergedRefinementFailure: newMergedRefinementFailureRecorder(store),
		cfgStore:                      cfgStore,
	})
}

// probeSummarizeMergedSession makes the summary of session id as a merge's
// own attempt at its refinement does (summarizeMergedSession), and returns
// when it has ended.
func probeSummarizeMergedSession(ctx context.Context, manager *session.Manager, store *storage.SQLiteStore, summarizer session.ReportedSummarizer, id string) {
	ctx, _ = manager.StartRefinementAttempt(ctx, id)
	summarizeMergedSession(ctx, store, summarizer, &recordingBroadcaster{}, func(string) {}, id)
}

// errProbeLocked is the store error of a fault seam.
var errProbeLocked = errors.New("database is locked")

// probeFault makes one store write fail once, at its n-th call, as a locked
// database does; calls counts that write's calls. store wraps the app's
// store for the manager.
type probeFault struct {
	n     int32
	calls atomic.Int32
	store func(*storage.SQLiteStore) session.Store
}

func (f *probeFault) fails() bool { return f.calls.Add(1) == f.n }

// probeClaimFails is "the newer claim fails": the n-th claim of a session's
// refinement for its transcription fails.
func probeClaimFails(n int32) *probeFault {
	f := &probeFault{n: n}
	f.store = func(db *storage.SQLiteStore) session.Store { return &probeClaimFault{SQLiteStore: db, fault: f} }
	return f
}

type probeClaimFault struct {
	*storage.SQLiteStore
	fault *probeFault
}

func (s *probeClaimFault) ClaimRefinement(id, audioPath string) (int, bool, error) {
	if s.fault.fails() {
		return 0, false, errProbeLocked
	}
	return s.SQLiteStore.ClaimRefinement(id, audioPath)
}

// probeStartFails is "the newer start fails": the n-th start of an attempt
// at a session's refinement fails in the store (its owed mark).
func probeStartFails(n int32) *probeFault {
	f := &probeFault{n: n}
	f.store = func(db *storage.SQLiteStore) session.Store { return &probeStartFault{SQLiteStore: db, fault: f} }
	return f
}

type probeStartFault struct {
	*storage.SQLiteStore
	fault *probeFault
}

func (s *probeStartFault) MarkRefinementSealWait(id string) error {
	if s.fault.fails() {
		return errProbeLocked
	}
	return s.SQLiteStore.MarkRefinementSealWait(id)
}
