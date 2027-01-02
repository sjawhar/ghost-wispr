package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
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

// phaseFailing is sessionSummaries whose calls in phase fail fail, as a model
// that refuses them.
type phaseFailing struct {
	*sessionSummaries
	fail string
}

func (s phaseFailing) failing() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.phase == s.fail
}

func (s phaseFailing) Summarize(ctx context.Context, sessionID, transcript string) (string, string, string, string, error) {
	title, summary, kind, data, err := s.sessionSummaries.Summarize(ctx, sessionID, transcript)
	if s.failing() {
		return "", "", "", "", errors.New("the model refused the summary")
	}
	return title, summary, kind, data, err
}

func (s phaseFailing) SummarizeWithPreset(ctx context.Context, sessionID, transcript, preset string) (string, string, string, error) {
	title, summary, data, err := s.sessionSummaries.SummarizeWithPreset(ctx, sessionID, transcript, preset)
	if s.failing() {
		return "", "", "", errors.New("the model refused the summary")
	}
	return title, summary, data, err
}

func (s phaseFailing) SummarizeReported(ctx context.Context, sessionID, transcript string) (string, string, string, string, string, error) {
	title, summary, kind, data, model, err := s.sessionSummaries.SummarizeReported(ctx, sessionID, transcript)
	if s.failing() {
		return "", "", "", "", "", errors.New("the model refused the summary")
	}
	return title, summary, kind, data, model, err
}

// TestAPassReadsTheStartsOwnersNotARowARetryChanged fails if a pass of the
// start reads which pass owns a session's outcome from the row after the
// start's automatic retry of that session ended, and not as the start's
// recovery read it, before any pass ran (storage's StartRetryOwns). The
// retry's end takes its mark off the row. The session had a segment
// deletion, and a stop cut off its refinement; the retry's entry check
// refuses it, and the summary it then owes fails at the model. The start's
// backfill and deletion recovery, reading after that end, must still leave
// the session to the retry: the failed summary waits for the next start,
// and this start calls the summarizer once. The order is fixed: the retry
// ends first, then the other passes read.
func TestAPassReadsTheStartsOwnersNotARowARetryChanged(t *testing.T) {
	runParallel(t)
	const id = "20261120080125"
	store, dir := deletionOwingItsSummary(t, id)
	if _, err := store.DB().Exec(`UPDATE sessions SET refinement_status = ? WHERE id = ?`, storage.RefinementRunning, id); err != nil {
		t.Fatal(err)
	}
	recovery := recoverAtStart(store) // the stop cut the refinement off
	if _, err := store.RecoverInterruptedSummaries(); err != nil {
		t.Fatal(err)
	}
	if !store.StartRetryOwns(id) {
		t.Fatalf("UNKNOWN: the start's retries %v; the case needs the session's", store.StartRetries())
	}
	summaries := phaseFailing{sessionSummaries: &sessionSummaries{}, fail: "retry"}
	manager := session.NewManager(store, nil, summaries, nil, session.NewDetector(time.Hour), 0)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	manager.SetBatchTranscriber(&transcriptions{})
	runner := deletionRunnerOf(t, store, manager, dir)
	recovery.retryRefused = func(context.Context, string) error {
		return errors.New("no recording is available on this unit or Drive")
	}
	recovery.summarizeOwed = runner.summarizeOwedAfterRetry
	summaries.setPhase("retry")
	recovery.retry(context.Background(), newWarningsRegistry(), runner.retryRefinement)
	recovery.retries.Wait()
	afterRetry, made := summaryMade(t, store, id, 10*time.Second)
	if !made || afterRetry.SummaryStatus != storage.SummaryFailed || resumeOf(t, store, id) != "" {
		t.Fatalf("UNKNOWN: after the retry the summary is %q and the mark %q; the case needs the summary failed and the mark gone", afterRetry.SummaryStatus, resumeOf(t, store, id))
	}

	owns, err := store.DeletionRecoveryOwns(id)
	if err != nil {
		t.Fatal(err)
	}
	refine, err := store.DeletionsToRefine()
	if err != nil {
		t.Fatal(err)
	}
	summaries.setPhase("backfill")
	var listed []string
	online := newOnlineSummaries(store, fixedSummarizerOf(summaries), &recordingBroadcaster{}, func(string) {})
	summaryBackfill{store: store, online: func(ctx context.Context, ids []string) {
		listed = append(listed, ids...)
		online(ctx, ids)
	}}.run(context.Background())
	summaries.setPhase("recovery")
	runner.recoverAtStart(context.Background(), nil, newWarningsRegistry())
	joinCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := manager.StopBackground(joinCtx); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("after the retry's end: the retry owns it %t, the recovery %t, the recovery refines %v, the backfill listed %v; summary %q; calls: retry %d, backfill %d, recovery %d",
		store.StartRetryOwns(id), owns, refine, listed, got.SummaryStatus, summaries.count("retry", id), summaries.count("backfill", id), summaries.count("recovery", id))
	if !store.StartRetryOwns(id) || owns || slices.Contains(refine, id) || slices.Contains(listed, id) {
		t.Errorf("FAULT: after the retry's end another pass took the session: the retry owns it %t, the recovery %t, the recovery refines %v, the backfill listed %v", store.StartRetryOwns(id), owns, refine, listed)
	}
	if n := summaries.total(id); n != 1 {
		t.Errorf("FAULT: the start called the summarizer %d times for the session; want the retry's one", n)
	}
}

// TestTheDeletionRecoveryReadsWhetherTheStartRanTheBackfillNotTheSettingNow
// fails if the start's deletion recovery decides whether the start's
// backfill makes the summary of a session it does not own from the
// summaries setting as it reads it, and not from whether the start ran the
// backfill (backfillAtStart, as main decided it). The session has a lost
// cut, no audio to refine and a pending summary. Summaries turned on after
// a start that ran no backfill: the recovery makes the summary, once.
// Turned off after a start that ran it: the recovery makes none, and the
// backfill makes it, once. The recovery runs before the backfill reaches
// the session, as the two run beside each other.
func TestTheDeletionRecoveryReadsWhetherTheStartRanTheBackfillNotTheSettingNow(t *testing.T) {
	runParallel(t)
	const id = "20261120080125"
	for _, onAtStart := range []bool{false, true} {
		t.Run(map[bool]string{false: "summaries turned on after a start that ran no backfill", true: "summaries turned off after a start that ran it"}[onAtStart], func(t *testing.T) {
			store, dir := deletionOwingItsSummary(t, id)
			if _, err := store.DB().Exec(`UPDATE sessions SET refinement_status = 'no_audio', audio_path = '' WHERE id = ?`, id); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(dir, id+".mp3")); err != nil {
				t.Fatal(err)
			}
			_ = recoverAtStart(store)
			if owns, err := store.DeletionRecoveryOwns(id); err != nil || owns || store.StartRetryOwns(id) {
				t.Fatalf("UNKNOWN: the recovery owns it %t (%v), the retry %t; the case needs neither", owns, err, store.StartRetryOwns(id))
			}
			summarizer := &sessionSummaries{}
			var atStart session.Summarizer
			if onAtStart {
				atStart = summarizer
			}
			manager := session.NewManager(store, nil, atStart, nil, session.NewDetector(time.Hour), 0)
			t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
			runner := deletionRunnerOf(t, store, manager, dir) // the start decides whether it runs the backfill
			if runner.backfillAtStart != onAtStart {
				t.Fatalf("UNKNOWN: the start runs the backfill %t; the case needs %t", runner.backfillAtStart, onAtStart)
			}
			if onAtStart {
				manager.SetSummarizer(nil)
			} else {
				manager.SetSummarizer(summarizer)
			}
			var recoveryMade atomic.Int32
			summarize := runner.summarize
			runner.summarize = func(ctx context.Context, sessionID string, startedAt time.Time) error {
				if sessionID == id {
					recoveryMade.Add(1)
				}
				return summarize(ctx, sessionID, startedAt)
			}
			summarizer.setPhase("recovery")
			runner.recoverAtStart(context.Background(), nil, newWarningsRegistry())
			afterRecovery, err := store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			if onAtStart {
				// The backfill this start ran, with the summarizer it began
				// with.
				summarizer.setPhase("backfill")
				summaryBackfill{store: store, online: newOnlineSummaries(store, fixedSummarizerOf(summarizer), &recordingBroadcaster{}, func(string) {})}.run(context.Background())
			}
			got, _ := summaryMade(t, store, id, 5*time.Second)
			t.Logf("after the recovery: summary %q, made by it %d times; after the start: summary %q; summarizer calls: recovery %d, backfill %d",
				afterRecovery.SummaryStatus, recoveryMade.Load(), got.SummaryStatus, summarizer.count("recovery", id), summarizer.count("backfill", id))
			if got.SummaryStatus != storage.SummaryCompleted {
				t.Errorf("FAULT: after the start the summary is %q; want it made", got.SummaryStatus)
			}
			want := map[bool][2]int{false: {1, 0}, true: {0, 1}}[onAtStart]
			if int(recoveryMade.Load()) != want[0] || summarizer.count("backfill", id) != want[1] {
				t.Errorf("FAULT: the recovery made the summary %d times and the backfill called the summarizer %d times; want %d and %d", recoveryMade.Load(), summarizer.count("backfill", id), want[0], want[1])
			}
		})
	}
}

// TestTheStartsRetryMakesNoSummaryAnotherMakerOwns fails if the start's
// automatic retry, after an end that makes no summary, makes one another
// maker owns (summarizeOwedAfterRetry). Another attempt's refinement is
// pending when the retry's entry check refuses it: that attempt's commit
// makes the summary, and the retry makes none. The retry's refinement
// fails and the summary its failure's write started fails at the model
// (storage's FailRefinement): that was the summary's attempt, and the
// retry makes no second call.
func TestTheStartsRetryMakesNoSummaryAnotherMakerOwns(t *testing.T) {
	runParallel(t)
	const id = "20261120080131"
	failing := batchFunc(func(context.Context, string) (transcribe.BatchResult, error) {
		return transcribe.BatchResult{}, errors.New("the transcription service refused the recording")
	})
	for _, tc := range []struct {
		name        string
		transcriber transcribe.BatchTranscriber
		pending     bool   // another attempt's refinement is pending after the start's recovery
		refused     bool   // the entry check refuses the retry
		want        string // the summary's status after the retry
		calls       int    // the summarizer calls the retry makes
	}{
		{"another attempt's refinement is pending when the entry check refuses the retry", &transcriptions{}, true, true, storage.SummaryPending, 0},
		{"its refinement failed and the summary the failure started failed at the model", failing, false, false, storage.SummaryFailed, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			store := openResumeStore(t, filepath.Join(t.TempDir(), "retry-other-maker.db"))
			cutOffRefinement(t, store, id, endedWithALine(t, store, dir, id, time.Date(2026, 11, 20, 8, 1, 31, 0, time.UTC)))
			recovery := recoverAtStart(store)
			if _, err := store.RecoverInterruptedSummaries(); err != nil {
				t.Fatal(err)
			}
			if !store.StartRetryOwns(id) {
				t.Fatalf("UNKNOWN: the start's retries %v; the case needs the session's", store.StartRetries())
			}
			if tc.pending {
				// Another attempt, such as a person's Retry whose restore
				// left the refinement pending, owns the outcome now.
				if _, err := store.DB().Exec(`UPDATE sessions SET refinement_status = ? WHERE id = ?`, storage.RefinementPending, id); err != nil {
					t.Fatal(err)
				}
			}
			summaries := phaseFailing{sessionSummaries: &sessionSummaries{}, fail: "retry"}
			if tc.pending {
				summaries.fail = "" // every call answers
			}
			manager := session.NewManager(store, nil, summaries, nil, session.NewDetector(time.Hour), 0)
			t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
			manager.SetBatchTranscriber(tc.transcriber)
			runner := deletionRunnerOf(t, store, manager, dir)
			recovery.retryRefused = runner.automaticRetryRefused
			if tc.refused {
				recovery.retryRefused = func(context.Context, string) error {
					return errors.New("no recording is available on this unit or Drive")
				}
			}
			recovery.summarizeOwed = runner.summarizeOwedAfterRetry
			summaries.setPhase("retry")
			recovery.retry(context.Background(), newWarningsRegistry(), runner.retryRefinement)
			recovery.retries.Wait()
			joinCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := manager.StopBackground(joinCtx); err != nil {
				t.Fatal(err)
			}
			got, err := store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			calls := summaries.count("retry", id)
			t.Logf("refinement %q %q, resume %q; summary %q; summarizer calls %d", got.RefinementStatus, got.RefinementError, resumeOf(t, store, id), got.SummaryStatus, calls)
			if !tc.pending && got.RefinementStatus != storage.RefinementFailed {
				t.Fatalf("UNKNOWN: the retry left the refinement %q; the case needs its failure recorded", got.RefinementStatus)
			}
			if got.SummaryStatus != tc.want || calls != tc.calls {
				t.Errorf("FAULT: the retry left the summary %q after %d summarizer calls; want %q after %d", got.SummaryStatus, calls, tc.want, tc.calls)
			}
		})
	}
}

// TestAPersonsRetryBeforeTheStartsRetryReachesItMakesTheOneSummary fails if
// the start's automatic retry makes the summary of a session whose
// refinement another attempt's start holds (storage's StartUnownedSummary).
// A stop cut off the session's refinement, and the start owes it one
// automatic retry. A person presses Retry refinement before that retry
// reaches the session: the press's start marks the session, and the
// refinement stays failed until the press claims it, so the retry's own
// start is refused. The press's commit makes the summary; the retry makes
// none, and the start calls the summarizer once. The order is fixed: the
// press starts, the retry ends, then the press refines. Rows: the recording
// on the unit, where the press's mark is seal_wait; and the recording the
// disk cleanup removed, which Drive holds, where the mark is restoring: the
// retry's entry check passes, and the press restores the recording first.
func TestAPersonsRetryBeforeTheStartsRetryReachesItMakesTheOneSummary(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name    string
		removed bool
		mark    string
	}{
		{"the recording on the unit", false, "seal_wait"},
		{"the recording on Drive only", true, "restoring"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "20261120080132"
			dir := t.TempDir()
			store := openResumeStore(t, filepath.Join(t.TempDir(), "retry-person-first.db"))
			path := endedWithALine(t, store, dir, id, time.Date(2026, 11, 20, 8, 1, 32, 0, time.UTC))
			cutOffRefinement(t, store, id, path)
			saved, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if tc.removed {
				// The disk cleanup took the recording, which Drive holds.
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if _, err := store.DB().Exec(`UPDATE sessions SET audio_path = '', audio_removed_at = ?, sync_status = ?, sync_state = ?, gdrive_folder_id = 'folder-1' WHERE id = ?`,
					"2026-11-20T09:00:00Z", storage.SyncSynced, storage.SyncStateSynced, id); err != nil {
					t.Fatal(err)
				}
			}
			recovery := recoverAtStart(store) // the stop cut the refinement off
			if _, err := store.RecoverInterruptedSummaries(); err != nil {
				t.Fatal(err)
			}
			if !store.StartRetryOwns(id) {
				t.Fatalf("UNKNOWN: the start's retries %v; the case needs the session's", store.StartRetries())
			}
			summaries := &sessionSummaries{}
			manager := session.NewManager(store, nil, summaries, nil, session.NewDetector(time.Hour), 0)
			t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
			manager.SetBatchTranscriber(&transcriptions{})
			runner := deletionRunnerOf(t, store, manager, dir)
			var restored atomic.Int32
			runner.ensureRecordings = func(context.Context, storage.Session) (deletionRecordingSet, error) {
				restored.Add(1) // Drive's copy comes back
				if err := os.WriteFile(path, saved, 0o600); err != nil {
					return deletionRecordingSet{}, err
				}
				return deletionRecordingSet{Paths: []string{path}}, nil
			}
			if err := runner.automaticRetryRefused(context.Background(), id); err != nil {
				t.Fatalf("UNKNOWN: the retry's entry check refuses it (%v); the case needs it to pass", err)
			}

			// The press starts its attempt, as a person's Retry does first
			// (retryRefinement, startRefinement), and refines after the retry.
			press, err := runner.startRefinement(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			pressed, err := store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			if pressed.RefinementStatus != storage.RefinementFailed || resumeOf(t, store, id) != tc.mark {
				t.Fatalf("UNKNOWN: after the press's start the refinement is %q and the mark %q; the case needs failed and %s", pressed.RefinementStatus, resumeOf(t, store, id), tc.mark)
			}
			recovery.retryRefused = runner.automaticRetryRefused
			recovery.summarizeOwed = runner.summarizeOwedAfterRetry
			summaries.setPhase("retry")
			recovery.retry(context.Background(), newWarningsRegistry(), runner.retryRefinement)
			recovery.retries.Wait()
			afterRetry := resumeOf(t, store, id)
			summaries.setPhase("press")
			if err := runner.retryRefinement(press, id); err != nil {
				t.Fatal(err)
			}
			joinCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := manager.StopBackground(joinCtx); err != nil {
				t.Fatal(err)
			}
			got, err := store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			retryCalls, pressCalls := summaries.count("retry", id), summaries.count("press", id)
			t.Logf("mark after the retry %q; refinement %q, mark %q; restores from Drive %d; summary %q; summarizer calls: retry %d, press %d",
				afterRetry, got.RefinementStatus, resumeOf(t, store, id), restored.Load(), got.SummaryStatus, retryCalls, pressCalls)
			if got.RefinementStatus != storage.RefinementCompleted {
				t.Fatalf("UNKNOWN: the press left the refinement %q (%s); the case needs it completed", got.RefinementStatus, got.RefinementError)
			}
			if tc.removed != (restored.Load() == 1) {
				t.Fatalf("UNKNOWN: the press restored the recording from Drive %d times; the case needs %t", restored.Load(), tc.removed)
			}
			if retryCalls != 0 || pressCalls != 1 || summaries.total(id) != 1 {
				t.Errorf("FAULT: the start called the summarizer %d times in the retry and %d in the press; want the press's one", retryCalls, pressCalls)
			}
		})
	}
}

// TestAPressAsTheStartsRetryStartsItsSummaryMakesTheOneSummary fails if the
// start's automatic retry makes the summary it owes while a person's Retry
// refinement started after the retry read the session and before the
// retry's summary started: the retry's summary would read the live words
// and be stored, and the press's commit would call the summarizer again.
// The summary's start checks who owns the summary in its own write
// (storage's StartUnownedSummary), so it starts none, and the press's
// commit makes the one summary, of the refined words. A stop cut off the
// session's refinement, and its recording is gone, so the retry's entry
// check refuses it and the retry makes the owed summary; inside that
// summary, before its start, the person brings the recording back and
// presses Retry refinement, which refines after the retry's pass.
func TestAPressAsTheStartsRetryStartsItsSummaryMakesTheOneSummary(t *testing.T) {
	runParallel(t)
	const id = "20261120080143"
	dir := t.TempDir()
	store := openResumeStore(t, filepath.Join(t.TempDir(), "retry-press-in-window.db"))
	path := endedWithALine(t, store, dir, id, time.Date(2026, 11, 20, 8, 1, 43, 0, time.UTC))
	cutOffRefinement(t, store, id, path)
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	recovery := recoverAtStart(store) // the stop cut the refinement off
	if _, err := store.RecoverInterruptedSummaries(); err != nil {
		t.Fatal(err)
	}
	if !store.StartRetryOwns(id) {
		t.Fatalf("UNKNOWN: the start's retries %v; the case needs the session's", store.StartRetries())
	}
	summaries := &sessionSummaries{}
	manager := session.NewManager(store, nil, summaries, nil, session.NewDetector(time.Hour), 0)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	manager.SetBatchTranscriber(&transcriptions{})
	runner := deletionRunnerOf(t, store, manager, dir)
	recovery.retryRefused = runner.automaticRetryRefused
	recovery.summarizeOwed = runner.summarizeOwedAfterRetry

	var rest func(context.Context)
	var pressErr error
	pressed := false
	inner := runner.summarize
	runner.summarize = func(ctx context.Context, sessionID string, at time.Time) error {
		if !pressed {
			pressed = true
			if err := os.WriteFile(path, saved, 0o600); err != nil {
				t.Error(err)
			}
			rest, pressErr = runner.pressRetryRefinement(context.Background(), id)
		}
		return inner(ctx, sessionID, at)
	}
	summaries.setPhase("retry")
	recovery.retry(context.Background(), newWarningsRegistry(), runner.retryRefinement)
	recovery.retries.Wait()
	afterRetry, err := store.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	if !pressed {
		t.Fatal("UNKNOWN: the retry made no owed summary, so the press never came")
	}
	if rest == nil {
		t.Fatalf("UNKNOWN: the press started nothing: %v", pressErr)
	}
	summaries.setPhase("person")
	rest(context.Background())
	joinCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := manager.StopBackground(joinCtx); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	var summarized, refined int
	if err := store.DB().QueryRow(`SELECT summarized_revision, refined_revision FROM sessions WHERE id = ?`, id).Scan(&summarized, &refined); err != nil {
		t.Fatal(err)
	}
	retryCalls, personCalls := summaries.count("retry", id), summaries.count("person", id)
	t.Logf("after the retry: summary %q; at the end: refinement %q, mark %q, summary %q of revision %d (refined %d); summarizer calls: retry %d, person %d",
		afterRetry.SummaryStatus, got.RefinementStatus, resumeOf(t, store, id), got.SummaryStatus, summarized, refined, retryCalls, personCalls)
	if got.RefinementStatus != storage.RefinementCompleted {
		t.Fatalf("UNKNOWN: the press left the refinement %q (%s); the case needs it completed", got.RefinementStatus, got.RefinementError)
	}
	if afterRetry.SummaryStatus == storage.SummaryCompleted {
		t.Errorf("FAULT: the retry stored a summary of the live words before the press refined")
	}
	if retryCalls != 0 || personCalls != 1 || summaries.total(id) != 1 {
		t.Errorf("FAULT: the summarizer was called %d times in the retry and %d in the press; want the press's one", retryCalls, personCalls)
	}
	if got.SummaryStatus != storage.SummaryCompleted || summarized != refined {
		t.Errorf("FAULT: summary %q of revision %d; want the summary of the refined revision %d", got.SummaryStatus, summarized, refined)
	}
}

// TestTheDeletionRecoveryLeavesASessionTheStartsRetryOwnsToIt fails if the
// start's deletion recovery lists, among the deletions it refines
// (storage's DeletionsToRefine), a session the start's automatic retry owns
// (StartRetryOwns). The session had a segment deletion, and a stop cut off
// its refinement, so its row is one the recovery owns (its summary is
// pending) but for the retry. The recovery neither refines nor summarizes
// it: the retry refines it, and the retry's commit makes the summary, once.
// The order is fixed: the recovery runs first, then the retry.
func TestTheDeletionRecoveryLeavesASessionTheStartsRetryOwnsToIt(t *testing.T) {
	runParallel(t)
	const id = "20261120080125"
	store, dir := deletionOwingItsSummary(t, id)
	if _, err := store.DB().Exec(`UPDATE sessions SET refinement_status = ? WHERE id = ?`, storage.RefinementRunning, id); err != nil {
		t.Fatal(err)
	}
	recovery := recoverAtStart(store) // the stop cut the refinement off
	if _, err := store.RecoverInterruptedSummaries(); err != nil {
		t.Fatal(err)
	}
	before, err := store.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	if !store.StartRetryOwns(id) || before.RefinementStatus != storage.RefinementFailed || before.SummaryStatus != storage.SummaryPending {
		t.Fatalf("UNKNOWN: the retry owns it %t; refinement %q, summary %q; the case needs the retry's, failed and pending", store.StartRetryOwns(id), before.RefinementStatus, before.SummaryStatus)
	}
	refine, err := store.DeletionsToRefine()
	if err != nil {
		t.Fatal(err)
	}
	summaries := &sessionSummaries{}
	manager := session.NewManager(store, nil, summaries, nil, session.NewDetector(time.Hour), 0)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	manager.SetBatchTranscriber(&transcriptions{})
	runner := deletionRunnerOf(t, store, manager, dir)
	summaries.setPhase("recovery")
	runner.recoverAtStart(context.Background(), nil, newWarningsRegistry())
	recovery.retryRefused = runner.automaticRetryRefused
	recovery.summarizeOwed = runner.summarizeOwedAfterRetry
	summaries.setPhase("retry")
	recovery.retry(context.Background(), newWarningsRegistry(), runner.retryRefinement)
	recovery.retries.Wait()
	joinCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := manager.StopBackground(joinCtx); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	recoveryCalls, retryCalls := summaries.count("recovery", id), summaries.count("retry", id)
	t.Logf("the recovery refines %v; refinement %q, summary %q; summarizer calls: recovery %d, retry %d", refine, got.RefinementStatus, got.SummaryStatus, recoveryCalls, retryCalls)
	if slices.Contains(refine, id) {
		t.Errorf("FAULT: the deletion recovery lists %v to refine, with the session the start's retry owns", refine)
	}
	if got.RefinementStatus != storage.RefinementCompleted || got.SummaryStatus != storage.SummaryCompleted || recoveryCalls != 0 || retryCalls != 1 || summaries.total(id) != 1 {
		t.Errorf("FAULT: refinement %q, summary %q after %d summarizer calls in the recovery and %d in the retry; want both completed by the retry's one", got.RefinementStatus, got.SummaryStatus, recoveryCalls, retryCalls)
	}
}
