package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// endedWithALine ends session id at at with one line and a synthetic
// recording in dir, and returns the recording's path. A test that makes a
// summary needs the line: a session with no words is summarized empty with
// no summarizer call.
func endedWithALine(t *testing.T, store *storage.SQLiteStore, dir, id string, at time.Time) string {
	t.Helper()
	path := filepath.Join(dir, id+".mp3")
	if err := os.WriteFile(path, []byte("synthetic fixture; no room audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSession(id, at); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendSegment(id, transcribe.Segment{Text: "a line of " + id, StartTime: 0, EndTime: 1, Timestamp: at}); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession(id, at.Add(time.Minute), path, ""); err != nil {
		t.Fatal(err)
	}
	return path
}

// startPasses is the start's summary passes over store, as main runs them:
// the store's recovery first (recoverAtStart, RecoverInterruptedSummaries),
// then the summary backfill, the automatic retries, and the deletion
// recovery, each counted in its own phase of summarizer.
type startPasses struct {
	store      *storage.SQLiteStore
	recovery   *stopRecovery
	runner     *segmentDeleteRunner
	summarizer *sessionSummaries
}

func newStartPasses(t *testing.T, store *storage.SQLiteStore, dir string, transcriber transcribe.BatchTranscriber) *startPasses {
	t.Helper()
	recovery := recoverAtStart(store)
	if _, err := store.RecoverInterruptedSummaries(); err != nil {
		t.Fatal(err)
	}
	summarizer := &sessionSummaries{}
	manager := session.NewManager(store, nil, summarizer, nil, session.NewDetector(time.Hour), 0)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	manager.SetBatchTranscriber(transcriber)
	runner := deletionRunnerOf(t, store, manager, dir)
	recovery.retryRefused = runner.automaticRetryRefused
	recovery.summarizeOwed = runner.summarizeOwedAfterRetry
	return &startPasses{store: store, recovery: recovery, runner: runner, summarizer: summarizer}
}

// backfill runs the start's summary backfill, online, and returns what it
// listed.
func (p *startPasses) backfill() []string {
	p.summarizer.setPhase("backfill")
	var listed []string
	online := newOnlineSummaries(p.store, fixedSummarizerOf(p.summarizer), &recordingBroadcaster{}, func(string) {})
	summaryBackfill{store: p.store, online: func(ctx context.Context, ids []string) {
		listed = append(listed, ids...)
		online(ctx, ids)
	}}.run(context.Background())
	return listed
}

// retry runs the start's automatic retries with retryRefinement, and waits
// for them to end.
func (p *startPasses) retry(ctx context.Context, retryRefinement func(context.Context, string) error) {
	p.summarizer.setPhase("retry")
	p.recovery.retry(ctx, newWarningsRegistry(), retryRefinement)
	p.recovery.retries.Wait()
}

// TestTheStartMakesTheSummaryOfAMergeTheStopCutOffOnce fails if the start
// after a stop that cut off a merge's refinement makes the merged session's
// summary more than once. The start's automatic retry refines the merge, and
// its refinement's commit makes the summary; the start's backfill must leave
// that summary to the retry (storage's GetSessionsForStartBackfill). main
// starts the backfill before the retries; the rows run both orders, with the
// refinement cut off while it ran and before it ran (the merge's own mark).
// A row whose retry did not refine cannot tell, and fails as UNKNOWN.
func TestTheStartMakesTheSummaryOfAMergeTheStopCutOffOnce(t *testing.T) {
	runParallel(t)
	const a, b, merged = "20261120080125", "20261120080205", "20261120080126"
	for _, tc := range []struct {
		name       string
		running    bool
		retryFirst bool
	}{
		// No comma in a name: the test's directory holds the recordings,
		// and a session lists its recordings separated by commas.
		{"cut off while it refined and the backfill first (main's order)", true, false},
		{"cut off while it refined and the retry first", true, true},
		{"cut off before it refined and the backfill first (main's order)", false, false},
		{"cut off before it refined and the retry first", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			store := openResumeStore(t, filepath.Join(t.TempDir(), "merge-summary.db"))
			at := time.Date(2026, 11, 20, 8, 1, 25, 0, time.UTC)
			endedWithALine(t, store, dir, a, at)
			endedWithALine(t, store, dir, b, at.Add(2*time.Minute))
			if err := store.MergeSessions(merged, []string{a, b}, at, at.Add(3*time.Minute), storage.OwesRefinement); err != nil {
				t.Fatal(err)
			}
			shaped, err := store.GetSession(merged)
			if err != nil {
				t.Fatal(err)
			}
			if tc.running {
				cutOffRefinement(t, store, merged, shaped.AudioPath)
			}

			heard := &transcriptions{}
			passes := newStartPasses(t, store, dir, heard)
			if tc.retryFirst {
				passes.retry(context.Background(), passes.runner.retryRefinement)
				passes.backfill()
			} else {
				passes.backfill()
				passes.retry(context.Background(), passes.runner.retryRefinement)
			}
			got, made := summaryMade(t, store, merged, 10*time.Second)
			backfillCalls, retryCalls := passes.summarizer.count("backfill", merged), passes.summarizer.count("retry", merged)
			t.Logf("transcribed %v; refinement %q, summary %q; summarizer calls: backfill %d, retry %d", heard.list(), got.RefinementStatus, got.SummaryStatus, backfillCalls, retryCalls)
			if len(heard.list()) == 0 || got.RefinementStatus != storage.RefinementCompleted {
				t.Fatalf("UNKNOWN: the start's retry did not refine the merge (transcribed %v, refinement %q); the row cannot count its summaries", heard.list(), got.RefinementStatus)
			}
			if !made || backfillCalls+retryCalls != 1 {
				t.Errorf("FAULT: the start made the merge's summary with %d summarizer calls (backfill %d, retry %d), summary %q; want one", backfillCalls+retryCalls, backfillCalls, retryCalls, got.SummaryStatus)
			}
		})
	}
}

// TestTheStartsBackfillRetryAndDeletionRecoveryAgreeOnTheirSessions fails if
// a session whose summary the start owes is listed by more than one of the
// start's three summary makers, or made by none or twice: the summary
// backfill (GetSessionsForStartBackfill), the automatic retry of a
// refinement a stop cut off (RefinementResumes, pending), and the deletion
// recovery (DeletionRecoveryOwns). It runs the three passes in turn on one
// store and counts each session's summarizer calls.
func TestTheStartsBackfillRetryAndDeletionRecoveryAgreeOnTheirSessions(t *testing.T) {
	runParallel(t)
	dir := t.TempDir()
	store := openResumeStore(t, filepath.Join(t.TempDir(), "three-makers.db"))
	at := time.Date(2026, 11, 20, 7, 0, 0, 0, time.UTC)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := store.DB().Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	type fixture struct {
		id, state, owner string // the pass that makes the summary: "backfill", "retry" or "deletion"
	}
	fixtures := []fixture{
		{"20261120070001", "a refinement cut off while it ran, the summary pending", "retry"},
		{"20261120070002", "a refinement cut off while it ran, the summary failed", "retry"},
		{"20261120070003", "a refinement cut off while it ran, the summary made before it: the refinement's commit makes it again", "retry"},
		{"20261120070004", "a refinement cut off before it ran (the merge's mark), the summary pending", "retry"},
		{"20261120070005", "a failed refinement owed nothing, the summary failed", "backfill"},
		{"20261120070006", "an automatic retry cut off (exhausted), the summary pending", "backfill"},
		{"20261120070007", "a deletion's refinement done, its summary pending", "deletion"},
		{"20261120070008", "a deletion's refinement cut off while it ran, the summary pending", "retry"},
		{"20261120070009", "a summary completed empty and still owed, no refinement owed", "backfill"},
	}
	for i, f := range fixtures {
		path := endedWithALine(t, store, dir, f.id, at.Add(time.Duration(i)*time.Minute))
		switch f.id {
		case "20261120070001":
			cutOffRefinement(t, store, f.id, path)
		case "20261120070002":
			cutOffRefinement(t, store, f.id, path)
			exec(`UPDATE sessions SET summary_status = ?, summary_error = 'an earlier failure' WHERE id = ?`, storage.SummaryFailed, f.id)
		case "20261120070003":
			cutOffRefinement(t, store, f.id, path)
			exec(`UPDATE sessions SET summary_status = ?, summary = 'the summary', summarized_revision = refined_revision WHERE id = ?`, storage.SummaryCompleted, f.id)
		case "20261120070004":
			exec(`UPDATE sessions SET refinement_status = ?, refinement_resume = 'seal_wait' WHERE id = ?`, storage.RefinementPending, f.id)
		case "20261120070005":
			exec(`UPDATE sessions SET refinement_status = ?, refinement_error = 'an earlier failure', summary_status = ?, summary_error = 'an earlier failure' WHERE id = ?`, storage.RefinementFailed, storage.SummaryFailed, f.id)
		case "20261120070006":
			cutOffRefinement(t, store, f.id, path)
			exec(`UPDATE sessions SET refinement_resume = 'attempted' WHERE id = ?`, f.id)
		case "20261120070007", "20261120070008":
			exec(`UPDATE sessions SET refinement_status = ?, summary_status = ?, drive_replace_pending = 1, drive_replace_since = '2026-11-20T09:00:00Z' WHERE id = ?`,
				storage.RefinementCompleted, storage.SummaryPending, f.id)
			exec(`INSERT INTO deleted_segments(session_id, audio_path, start, end, sha256_before, sha256_after, splice_complete, deleted_at)
				VALUES(?, ?, 1, 2, 'before', 'after', 1, '2026-11-20T09:00:00Z')`, f.id, path)
			if f.id == "20261120070008" {
				cutOffRefinement(t, store, f.id, path)
			}
		case "20261120070009":
			exec(`UPDATE sessions SET refinement_status = ?, summary_status = ?, summary = '', summarized_revision = refined_revision + 1 WHERE id = ?`,
				storage.RefinementCompleted, storage.SummaryCompleted, f.id)
		}
	}

	heard := &transcriptions{}
	passes := newStartPasses(t, store, dir, heard)
	backfills, err := store.GetSessionsForStartBackfill()
	if err != nil {
		t.Fatal(err)
	}
	retries, _, err := store.RefinementResumes()
	if err != nil {
		t.Fatal(err)
	}
	var deletions []string
	for _, f := range fixtures {
		owns, err := store.DeletionRecoveryOwns(f.id)
		if err != nil {
			t.Fatal(err)
		}
		if owns {
			deletions = append(deletions, f.id)
		}
	}
	t.Logf("the start's backfill lists %v; its retry %v; its deletion recovery owns %v", backfills, retries, deletions)
	listedBy := func(id string) []string {
		var by []string
		for name, ids := range map[string][]string{"backfill": backfills, "retry": retries, "deletion": deletions} {
			if slices.Contains(ids, id) {
				by = append(by, name)
			}
		}
		slices.Sort(by)
		return by
	}
	for _, f := range fixtures {
		if by := listedBy(f.id); len(by) > 1 {
			t.Errorf("FAULT: %s (%s) is listed by %v; want one maker at most", f.id, f.state, by)
		}
	}

	passes.backfill()
	passes.retry(context.Background(), passes.runner.retryRefinement)
	passes.summarizer.setPhase("deletion")
	passes.runner.recoverAtStart(context.Background(), nil, newWarningsRegistry())
	for _, f := range fixtures {
		got, _ := summaryMade(t, store, f.id, 10*time.Second)
		counts := map[string]int{}
		for _, phase := range []string{"backfill", "retry", "deletion"} {
			if n := passes.summarizer.count(phase, f.id); n > 0 {
				counts[phase] = n
			}
		}
		t.Logf("%s (%s): listed by %v; summary %q; summarizer calls %v", f.id, f.state, listedBy(f.id), got.SummaryStatus, counts)
		want := map[string]int{f.owner: 1}
		if fmt.Sprint(counts) != fmt.Sprint(want) {
			t.Errorf("FAULT: %s (%s): summarizer calls %v; want %v", f.id, f.state, counts, want)
		}
	}
}

// TestTheStartsRetryMakesTheSummaryItOwesOnceWhateverItsEnd fails if an
// automatic retry of a refinement a stop cut off ends with the session's
// owed summary not made, or made twice. The start's backfill leaves that
// summary to the retry (GetSessionsForStartBackfill). The refinement's
// commit makes it when the refinement publishes, or records a failure of a
// refinement that ran or over a summary not completed (storage's
// FailRefinement; the controls); every other end makes it after the retry
// (stopRecovery.summarizeOwed), a failure of the retry's restore over a
// completed summary included: the refinement never ran. A stop that cuts
// the retry off leaves the summary to the next start: to its backfill for
// the retry it cut off, which is not retried again, and to its retry for
// one not reached.
func TestTheStartsRetryMakesTheSummaryItOwesOnceWhateverItsEnd(t *testing.T) {
	runParallel(t)
	const id = "20261120080131"
	failing := batchFunc(func(context.Context, string) (transcribe.BatchResult, error) {
		return transcribe.BatchResult{}, errors.New("the transcription service refused the recording")
	})
	owedEmpty := func(t *testing.T, store *storage.SQLiteStore) {
		t.Helper()
		if _, err := store.DB().Exec(`UPDATE sessions SET summary_status = ?, summary = '', summarized_revision = refined_revision + 1 WHERE id = ?`, storage.SummaryCompleted, id); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name        string
		summary     func(t *testing.T, store *storage.SQLiteStore) // the summary's state before the stop; nil leaves it pending
		transcriber transcribe.BatchTranscriber
		refused     bool                                           // the entry check refuses the retry
		removed     bool                                           // the recording is gone from the unit, and its restore from Drive fails
		atStart     func(t *testing.T, store *storage.SQLiteStore) // after the store's recovery
		retry       func(ctx context.Context, sessionID string) error
	}{
		{name: "its entry check refused it", transcriber: &transcriptions{}, refused: true},
		{name: "its start was not claimed: a deletion since the stop", transcriber: &transcriptions{}, atStart: func(t *testing.T, store *storage.SQLiteStore) {
			t.Helper()
			if _, err := store.DB().Exec(`UPDATE sessions SET deletion_generation = deletion_generation + 1 WHERE id = ?`, id); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "its wait for the sealed lines ended", transcriber: &transcriptions{}, retry: func(context.Context, string) error {
			return fmt.Errorf("refine session %s: %w", id, session.ErrRefinementWaitEnded)
		}},
		{name: "its restore failed over a completed summary still owed", summary: owedEmpty, transcriber: &transcriptions{}, removed: true},
		{name: "control: it published the refinement", transcriber: &transcriptions{}},
		{name: "control: its restore failed over a pending summary", transcriber: &transcriptions{}, removed: true},
		{name: "control: its refinement failed over a completed summary still owed", summary: owedEmpty, transcriber: failing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			store := openResumeStore(t, filepath.Join(t.TempDir(), "retry-summary.db"))
			path := endedWithALine(t, store, dir, id, time.Date(2026, 11, 20, 8, 1, 31, 0, time.UTC))
			cutOffRefinement(t, store, id, path)
			if tc.summary != nil {
				tc.summary(t, store)
			}
			if tc.removed {
				// Drive holds it, as the entry check reads the row, but this
				// unit has no Drive to restore it from.
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if _, err := store.DB().Exec(`UPDATE sessions SET audio_removed_at = '2026-11-20T09:00:00Z', gdrive_folder_id = 'folder-1', sync_status = ?, sync_state = ? WHERE id = ?`,
					storage.SyncSynced, storage.SyncStateSynced, id); err != nil {
					t.Fatal(err)
				}
			}
			passes := newStartPasses(t, store, dir, tc.transcriber)
			if listed, err := store.GetSessionsForStartBackfill(); err != nil || slices.Contains(listed, id) {
				t.Fatalf("the start's backfill lists %v (%v); want the session left to the retry", listed, err)
			}
			if tc.refused {
				passes.recovery.retryRefused = func(context.Context, string) error {
					return errors.New("no recording is available on this unit or Drive")
				}
			}
			if tc.atStart != nil {
				tc.atStart(t, store)
			}
			retry := passes.runner.retryRefinement
			if tc.retry != nil {
				retry = tc.retry
			}
			passes.retry(context.Background(), retry)
			got, made := summaryMade(t, store, id, 10*time.Second)
			calls := passes.summarizer.total(id)
			t.Logf("refinement %q %q, resume after the retry %q; summary %q; summarizer calls %d", got.RefinementStatus, got.RefinementError, resumeOf(t, store, id), got.SummaryStatus, calls)
			if !made || got.SummaryStatus != storage.SummaryCompleted || calls != 1 {
				t.Errorf("FAULT: the retry's end left the summary %q after %d summarizer calls; want it made by one", got.SummaryStatus, calls)
			}
		})
	}

	t.Run("the stop cut it off: the next start's backfill makes that summary and its retry the one not reached", func(t *testing.T) {
		const notReached = "20261120080132"
		dir := t.TempDir()
		store := openResumeStore(t, filepath.Join(t.TempDir(), "retry-stop.db"))
		at := time.Date(2026, 11, 20, 8, 1, 31, 0, time.UTC)
		cutOffRefinement(t, store, id, endedWithALine(t, store, dir, id, at))
		cutOffRefinement(t, store, notReached, endedWithALine(t, store, dir, notReached, at.Add(time.Minute)))
		passes := newStartPasses(t, store, dir, &transcriptions{})
		ctx, stop := context.WithCancel(context.Background())
		passes.retry(ctx, func(context.Context, string) error {
			stop() // the stop, inside the first retry
			return fmt.Errorf("refine session %s: %w", id, context.Canceled)
		})
		if calls := passes.summarizer.total(id) + passes.summarizer.total(notReached); calls != 0 {
			t.Errorf("FAULT: the start the stop cut off made %d summaries; want none", calls)
		}
		recoverAtStart(store) // the next start
		backfills, err := store.GetSessionsForStartBackfill()
		if err != nil {
			t.Fatal(err)
		}
		retries, exhausted, err := store.RefinementResumes()
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("the next start: its backfill lists %v; its retry %v; exhausted %v", backfills, retries, exhausted)
		if !slices.Contains(backfills, id) || slices.Contains(retries, id) {
			t.Errorf("FAULT: the retry the stop cut off: the next start's backfill lists %v and its retry %v; want the backfill's", backfills, retries)
		}
		if !slices.Contains(retries, notReached) || slices.Contains(backfills, notReached) {
			t.Errorf("FAULT: the retry not reached: the next start's backfill lists %v and its retry %v; want the retry's", backfills, retries)
		}
	})
}

// resumeOf is session id's refinement_resume.
func resumeOf(t *testing.T, store *storage.SQLiteStore, id string) string {
	t.Helper()
	var resume string
	if err := store.DB().QueryRow(`SELECT refinement_resume FROM sessions WHERE id = ?`, id).Scan(&resume); err != nil {
		t.Fatal(err)
	}
	return resume
}
