package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// TestADeletionRecoveryWhoseReadFailsLeavesTheDeletionToTheNextStart: when
// the start's recovery of a segment deletion cannot read the session
// (refineUnfinishedDeletion's GetSession), the deletion stays owed, so the
// next start refines the session again and the deleted words do not stay in
// its refined transcript. The read error is not recorded on the row
// (decision D10 = A: it is logged only); this test shows that nothing else is
// lost with it. If the deletion is not refined at the next start, D10 = A is
// wrong, and the read error needs a warning of its own (D10 = B).
func TestADeletionRecoveryWhoseReadFailsLeavesTheDeletionToTheNextStart(t *testing.T) {
	runParallel(t)
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "deletion-read.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	dir := t.TempDir()
	recording := filepath.Join(dir, "recording.mp3")
	if err := os.WriteFile(recording, []byte("spliced"), 0o600); err != nil {
		t.Fatal(err)
	}
	const id = "deletion-read"
	started := time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC)
	if err := store.CreateSession(id, started); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession(id, started.Add(time.Minute), recording, ""); err != nil {
		t.Fatal(err)
	}
	// A segment deletion whose splice is done and whose refinement a stop cut
	// off: the deletion left the refinement pending; the summary is done, so
	// the pending refinement is the only thing that owes the deletion.
	if _, err := store.DB().Exec(`UPDATE sessions SET refinement_status = ?, summary_status = ? WHERE id = ?`,
		storage.RefinementPending, storage.SummaryCompleted, id); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`INSERT INTO deleted_segments(session_id, audio_path, start, end, sha256_before, sha256_after, deleted_at, splice_complete)
		VALUES(?, ?, 1, 2, 'before', 'after', ?, 1)`, id, recording, started.Add(2*time.Minute).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if owed, err := store.DeletionsToRefine(); err != nil || !slices.Equal(owed, []string{id}) {
		t.Fatalf("UNKNOWN: before the first start the store owes the deletions of %v (%v), want [%s]: the fixture is not a deletion the start refines", owed, err, id)
	}

	var mu sync.Mutex
	var refined []string
	refine := func(_ context.Context, sessionID, _ string, _ time.Time) error {
		mu.Lock()
		defer mu.Unlock()
		refined = append(refined, sessionID)
		return nil
	}
	ran := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := refined
		refined = nil
		return out
	}

	// The first start: the session's row cannot be read. A started_at the
	// store cannot parse fails GetSession and no list query, as a transient
	// read error would.
	if _, err := store.DB().Exec(`UPDATE sessions SET started_at = 'not a time' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetSession(id); err == nil {
		t.Fatal("UNKNOWN: the session reads although its start was made unreadable; the read error is not injected")
	}
	first := recoveryRunner(store, dir, nil, refine)
	outcomes, err := first.recoverPendingSplices(t.Context(), nil)
	t.Logf("first start: recovery error %v, outcomes %+v", err, outcomes)
	if got := ran(); len(got) != 0 {
		t.Fatalf("UNKNOWN: the first start refined %v although the session could not be read", got)
	}

	// The read error passes; the app stops and starts again.
	if _, err := store.DB().Exec(`UPDATE sessions SET started_at = ? WHERE id = ?`, started.Format(time.RFC3339Nano), id); err != nil {
		t.Fatal(err)
	}
	owed, err := store.DeletionsToRefine()
	t.Logf("between the starts the store owes the deletions of %v (%v)", owed, err)

	// The next start, in main's order: the stale refinements (main.go:1157),
	// the interrupted summaries (:1171), the automatic retries (:2081), then
	// the deletions (:2110).
	second := recoveryRunner(store, dir, nil, refine)
	deletionNextStart(t.Context(), t, store, second)
	switch got := ran(); {
	case len(got) == 0:
		t.Errorf("the next start did not refine session %s: the failed read lost the deletion's mark, so the deleted words stay in its refined transcript (D10 = A does not hold; build D10 = B)", id)
	case !slices.Equal(got, []string{id}):
		t.Errorf("the next start refined %v, want [%s] once", got, id)
	}
}

// deletionNextStart runs the start's recoveries in main's order, each to its end.
func deletionNextStart(ctx context.Context, t *testing.T, store *storage.SQLiteStore, runner *segmentDeleteRunner) {
	t.Helper()
	recoverAtStart(store)
	if _, err := store.RecoverInterruptedSummaries(); err != nil {
		t.Fatal(err)
	}
	resumeStoppedRefinements(ctx, store, newWarningsRegistry(), runner.retryRefinement)
	if _, err := runner.recoverPendingSplices(ctx, nil); err != nil {
		t.Fatal(err)
	}
}
