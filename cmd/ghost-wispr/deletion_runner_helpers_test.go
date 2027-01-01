package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// cleanCutTranscriber hears, at every cut, one word no segment has, so the
// check after a cut accepts the first cut.
func cleanCutTranscriber(context.Context, string, string) ([]transcribe.TimestampedWord, error) {
	return []transcribe.TimestampedWord{{Text: "checkword", Start: 0, End: math.MaxFloat64}}, nil
}

var errTestRunnerHasNo = errors.New("this test runner has none")

// directBackground admits work as the session manager does, with no stop: Go
// runs it in a goroutine on a context that never ends, Run runs it at once.
type directBackground struct{}

func (directBackground) Go(f func(context.Context)) { go f(context.Background()) }

func (directBackground) Run(ctx context.Context, f func(context.Context) error) error { return f(ctx) }

// storeAttempts is a test runner's background when it has no session
// manager: it admits work as directBackground does, and starts an attempt at
// a session's refinement, and records its failure before the refinement, on
// the runner's store, as the session manager does (session.Manager's
// StartRefinement and FailRefinementAttempt). It has no summarizer: the
// summary a recorded failure starts is put back to pending, for a backlog.
type storeAttempts struct {
	directBackground
	runner *segmentDeleteRunner
}

func (b storeAttempts) StartRefinement(ctx context.Context, id string) (context.Context, error) {
	if _, carried, err := session.RefinementClaimOf(ctx, id); err != nil || carried {
		return ctx, err
	}
	claim, err := b.runner.store.StartRefinement(id, storage.RefinementOwed(b.runner.refines())...)
	if err != nil {
		return ctx, err
	}
	return session.WithRefinementClaim(ctx, id, claim), nil
}

func (b storeAttempts) FailRefinementAttempt(ctx context.Context, id string, _ time.Time, reason string, cause error) error {
	claim, carried, err := session.RefinementClaimOf(ctx, id)
	if err != nil {
		return err
	}
	if !carried {
		return cause
	}
	summary, started, err := b.runner.store.FailRefinement(claim, reason)
	switch {
	case errors.Is(err, storage.ErrSuperseded):
		return fmt.Errorf("refine session %s: %w", id, session.ErrRefinementSuperseded)
	case err != nil:
		return fmt.Errorf("refine session %s: %w: %w", id, session.ErrRefinementFailed, errors.Join(cause, err))
	}
	if started {
		_, _ = b.runner.store.ReleaseSummary(summary)
	}
	return fmt.Errorf("refine session %s: %w: %s", id, session.ErrRefinementFailed, reason)
}

// withTestDefaults gives r, which has its store, a fake for each dependency
// it leaves nil, and checks it as the app's runner is checked. The fakes
// change nothing: no recordings, no splice, a duration of -1 (unknown), a
// refinement and a summary that do nothing, and a cut check that accepts.
func withTestDefaults(r *segmentDeleteRunner) *segmentDeleteRunner {
	if r.audioDir == nil {
		r.audioDir = func() string { return "" }
	}
	if r.ensureRecordings == nil {
		r.ensureRecordings = func(context.Context, storage.Session) (deletionRecordingSet, error) {
			return deletionRecordingSet{}, errTestRunnerHasNo
		}
	}
	if r.duration == nil {
		r.duration = func(context.Context, string) (float64, error) { return -1, nil }
	}
	if r.splice == nil {
		r.splice = func(context.Context, string, float64, float64) (string, error) { return "", errTestRunnerHasNo }
	}
	if r.refine == nil {
		r.refine = func(context.Context, string, string, time.Time) error { return nil }
	}
	if r.refines == nil {
		// A test unit refines its recordings unless it says otherwise.
		r.refines = func() bool { return true }
	}
	if r.summarize == nil {
		r.summarize = func(context.Context, string, time.Time) error { return nil }
	}
	if r.summarizes == nil {
		// A test unit has summaries on unless it says otherwise.
		r.summarizes = func() bool { return true }
	}
	// Its start runs the summary backfill when summaries are on then, as
	// main decides it.
	r.backfillAtStart = r.summarizes()
	if r.transcribeCut == nil {
		r.transcribeCut = cleanCutTranscriber
	}
	if r.refused == nil {
		r.refused = newRefusedCuts(r.store)
	}
	if r.warnings == nil {
		r.warnings = newWarningsRegistry()
	}
	if r.background == nil {
		r.background = storeAttempts{runner: r}
	}
	runner, err := newSegmentDeleteRunner(r)
	if err != nil {
		panic(err)
	}
	return runner
}

// testDeleteRunner is r with test fakes for the dependencies it leaves nil;
// a runner with no store gets one of its own.
func testDeleteRunner(t *testing.T, r *segmentDeleteRunner) *segmentDeleteRunner {
	t.Helper()
	if r.store == nil {
		store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "runner.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		r.store = store
	}
	return withTestDefaults(r)
}

// recoveryRunner is a runner on store and audioDir that recovers with
// splice and refine; a nil one is a fake.
func recoveryRunner(store *storage.SQLiteStore, audioDir string, splice func(context.Context, string, float64, float64) (string, error), refine func(context.Context, string, string, time.Time) error) *segmentDeleteRunner {
	return withTestDefaults(&segmentDeleteRunner{store: store, audioDir: func() string { return audioDir }, splice: splice, refine: refine})
}

// retryRunner is a runner on store and audioDir that restores recordings
// with ensure, refines with refine, and keeps a failed retry's warning in
// warnings, for "Retry refinement".
func retryRunner(store *storage.SQLiteStore, audioDir func() string, ensure func(context.Context, storage.Session) (deletionRecordingSet, error), refine func(context.Context, string, string, time.Time) error, warnings *warningsRegistry) *segmentDeleteRunner {
	return withTestDefaults(&segmentDeleteRunner{store: store, audioDir: audioDir, ensureRecordings: ensure, refine: refine, warnings: warnings})
}

// noCutsGuard is a recording restore guard with no cuts and no sources: a
// restore then checks no recording against a cut hash.
type noCutsGuard struct{}

func (noCutsGuard) LatestRecordingSHA256(string) (string, bool, error) { return "", false, nil }

func (noCutsGuard) RefinementRecordingSources(string) ([]storage.RefinementRecordingSource, error) {
	return nil, nil
}

// TestADeleteRunnerWithoutACutCheckDoesNotStart fails if the app could run
// "Delete text and audio" with no transcription to check each cut, or with
// any other dependency missing: the runner is refused when it is built.
func TestADeleteRunnerWithoutACutCheckDoesNotStart(t *testing.T) {
	runParallel(t)
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "runner.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	runner := withTestDefaults(&segmentDeleteRunner{store: store})
	runner.transcribeCut = nil
	if _, err := newSegmentDeleteRunner(runner); err == nil || err.Error() != "segment deletion is missing transcribeCut" {
		t.Fatalf("runner with no cut check: err = %v, want it refused naming transcribeCut", err)
	}
	if _, err := newSegmentDeleteRunner(&segmentDeleteRunner{}); err == nil {
		t.Fatal("an empty runner was accepted")
	}
}
