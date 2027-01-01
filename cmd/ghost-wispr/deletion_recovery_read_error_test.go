package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/session"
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
	const id = "deletion-read"
	store, dir, started := deletionOwedFixture(t, id)
	manager := refiningManager(t, store)
	refine, ran := deletionRefineRecorder(store)

	// The first start: the session's row cannot be read. A started_at the
	// store cannot parse fails GetSession and no list query, as a transient
	// read error would.
	if _, err := store.DB().Exec(`UPDATE sessions SET started_at = 'not a time' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetSession(id); err == nil {
		t.Fatal("UNKNOWN: the session reads although its start was made unreadable; the read error is not injected")
	}
	attemptBefore, _, _, _ := deletionRefinementRow(t, store, id)
	first := recoveryRunner(store, dir, nil, refine)
	first.background = manager
	outcomes, err := first.recoverPendingSplices(t.Context(), nil)
	t.Logf("first start: recovery error %v, outcomes %+v", err, outcomes)
	if got := ran(); len(got) != 0 {
		t.Fatalf("UNKNOWN: the first start refined %v although the session could not be read", got)
	}
	// Which order ran (review finding D10-2): (a) the read failed before any
	// start, so the refinement attempt did not move; (b) the start ran
	// before the failed read, and took a new attempt. In (b) the first start
	// must commit no failure: the deletion stays owed only while the row's
	// refinement is not failed.
	attempt, resume, status, reason := deletionRefinementRow(t, store, id)
	order := "(a) the read failed before any start"
	if attempt != attemptBefore {
		order = "(b) the start ran before the failed read"
	}
	t.Logf("after the first start: refinement_attempt %d -> %d, refinement_resume %q, refinement_status %q, refinement_error %q: order %s",
		attemptBefore, attempt, resume, status, reason, order)
	if attempt != attemptBefore && (status == storage.RefinementFailed || reason != "") {
		t.Errorf("order (b): the first start recorded a failure (refinement_status %q, refinement_error %q) for a read error; the deletion's refinement must stay owed", status, reason)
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
	second.background = manager
	deletionNextStart(t.Context(), t, store, second)
	got := ran()
	t.Logf("the next start's refinements: %+v", got)
	switch {
	case len(got) == 0:
		t.Errorf("the next start did not refine session %s: the failed read lost the deletion's mark, so the deleted words stay in its refined transcript (D10 = A does not hold; build D10 = B)", id)
	case !slices.Equal(deletionRefinedIDs(got), []string{id}):
		t.Errorf("the next start refined %v, want [%s] once", deletionRefinedIDs(got), id)
	}
	// Review finding D10-3: the deletion's refinement runs as an attempt the
	// recovery started, whose claim still holds the session when it runs.
	for _, c := range got {
		if c.err != nil || !c.carried || !c.held {
			t.Errorf("the next start refined session %s with no claim that holds it (claim carried %t, held %t, %v): deletion recovery must refine under its own start's claim", c.id, c.carried, c.held, c.err)
		}
	}
}

// deletionRefineCall is one refinement a recovery ran: its session, the
// recovery that called it, whether its context carried a refinement claim
// for that session, and whether the claim still held the session when the
// refinement ran.
type deletionRefineCall struct {
	id            string
	via           string
	carried, held bool
	err           error
}

// deletionRefinedIDs is the sessions of calls, in order.
func deletionRefinedIDs(calls []deletionRefineCall) []string {
	ids := make([]string, 0, len(calls))
	for _, c := range calls {
		ids = append(ids, c.id)
	}
	return ids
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

// deletionRefinementRow is the session's refinement attempt, mark, status and
// stored reason, read without GetSession (the test makes the row unreadable
// to it). Before the plan's refinement_error column the reason is "".
func deletionRefinementRow(t *testing.T, store *storage.SQLiteStore, id string) (attempt int, resume, status, reason string) {
	t.Helper()
	if err := store.DB().QueryRow(`SELECT refinement_attempt, refinement_resume, refinement_status FROM sessions WHERE id = ?`, id).Scan(&attempt, &resume, &status); err != nil {
		t.Fatal(err)
	}
	if hasRefinementErrorColumn(t, store) {
		if err := store.DB().QueryRow(`SELECT refinement_error FROM sessions WHERE id = ?`, id).Scan(&reason); err != nil {
			t.Fatal(err)
		}
	}
	return attempt, resume, status, reason
}

// TestADeletionRecoveryRefinesUnderItsOwnStartsClaim (review finding D10-3): the
// start's recovery of a segment deletion refines the session as an attempt
// it started, and that attempt's claim still holds the session when the
// refinement runs. Only the deletion recovery runs here, so the refinement
// recorded is its own.
func TestADeletionRecoveryRefinesUnderItsOwnStartsClaim(t *testing.T) {
	runParallel(t)
	const id = "deletion-claim"
	store, dir, _ := deletionOwedFixture(t, id)
	refine, ran := deletionRefineRecorder(store)
	runner := recoveryRunner(store, dir, nil, refine)
	runner.background = refiningManager(t, store)
	outcomes, err := runner.recoverPendingSplices(t.Context(), nil)
	got := ran()
	t.Logf("recovery error %v, outcomes %+v; refinements %+v", err, outcomes, got)
	if !slices.Equal(deletionRefinedIDs(got), []string{id}) {
		t.Fatalf("UNKNOWN: the recovery refined %v, want [%s] once: the fixture is not a deletion it refines", deletionRefinedIDs(got), id)
	}
	if c := got[0]; c.err != nil || !c.carried || !c.held {
		t.Errorf("the deletion recovery refined session %s with no claim that holds it (claim carried %t, held %t, %v): it must refine under its own start's claim", id, c.carried, c.held, c.err)
	}
}

// deletionOwedFixture opens a store with session id ended, its recording in
// dir, and a segment deletion whose splice is done and whose refinement a
// stop cut off: the deletion left the refinement pending; the summary is
// done, so the pending refinement is the only thing that owes the deletion.
func deletionOwedFixture(t *testing.T, id string) (*storage.SQLiteStore, string, time.Time) {
	t.Helper()
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), id+".db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	dir := t.TempDir()
	recording := filepath.Join(dir, "recording.mp3")
	if err := os.WriteFile(recording, []byte("spliced"), 0o600); err != nil {
		t.Fatal(err)
	}
	started := time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC)
	if err := store.CreateSession(id, started); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession(id, started.Add(time.Minute), recording, ""); err != nil {
		t.Fatal(err)
	}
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
	return store, dir, started
}

// refiningManager is the session manager the app's runner starts each
// attempt through (newAppDeleteRunner), so a test's runner whose background
// it is starts its attempts as the app's does. Its transcriber makes it a
// unit that refines recordings (RefinesRecordings), as the app's unit is
// when a deletion owes a refinement; the tests' refine stub runs instead of
// RefineSession, so the transcriber is never heard.
func refiningManager(t *testing.T, store *storage.SQLiteStore) *session.Manager {
	t.Helper()
	manager := session.NewManager(store, nil, nil, nil, session.NewDetector(time.Hour), 0)
	manager.SetBatchTranscriber(oneLineTranscriber("not heard: the test's refine stub runs instead"))
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	return manager
}

// deletionRefineRecorder returns a refine stub that records each call (its
// session, the recovery that called it, and the claim its context carries:
// review finding D10-3), and ran, which returns the calls since its last call.
func deletionRefineRecorder(store *storage.SQLiteStore) (refine func(context.Context, string, string, time.Time) error, ran func() []deletionRefineCall) {
	var mu sync.Mutex
	var refined []deletionRefineCall
	refine = func(ctx context.Context, sessionID, _ string, _ time.Time) error {
		carried, held, err := probeRefinementHeldIn(ctx, store, sessionID)
		via := refineCaller()
		mu.Lock()
		defer mu.Unlock()
		refined = append(refined, deletionRefineCall{id: sessionID, via: via, carried: carried, held: held, err: err})
		return nil
	}
	ran = func() []deletionRefineCall {
		mu.Lock()
		defer mu.Unlock()
		out := refined
		refined = nil
		return out
	}
	return refine, ran
}

// refineCaller names the recovery on the caller's stack, for the log: the
// deletion recovery (refineUnfinishedDeletion) or the automatic retry
// (resumeStoppedRefinements, or the runner's retryRefinement it calls).
func refineCaller() string {
	pcs := make([]uintptr, 64)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		f, more := frames.Next()
		switch {
		case strings.Contains(f.Function, "refineUnfinishedDeletion"):
			return "deletion recovery"
		case strings.Contains(f.Function, "resumeStoppedRefinements"), strings.Contains(f.Function, "retryRefinement"):
			return "automatic retry"
		}
		if !more {
			return "unknown"
		}
	}
}
