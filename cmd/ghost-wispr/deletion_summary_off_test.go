package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// deletionOwingItsSummary leaves session id as a stop leaves "Delete text and
// audio" after its splice and before its summary: the words the deletion
// left, the refinement completed, the splice done, the Drive replacement owed
// and the summary pending. It returns the store and the audio directory.
func deletionOwingItsSummary(t *testing.T, id string) (*storage.SQLiteStore, string) {
	t.Helper()
	return deletionLeavingOwingItsSummary(t, id, "the words the deletion left")
}

// deletionLeavingOwingItsSummary is deletionOwingItsSummary with the words
// the deletion left, words; with none when words is empty.
func deletionLeavingOwingItsSummary(t *testing.T, id, words string) (*storage.SQLiteStore, string) {
	t.Helper()
	dir := t.TempDir()
	store := openResumeStore(t, filepath.Join(t.TempDir(), "deletion-summary.db"))
	at := time.Date(2026, 11, 20, 8, 1, 25, 0, time.UTC)
	recording := filepath.Join(dir, id+".mp3")
	if err := os.WriteFile(recording, []byte("synthetic fixture; no room audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSession(id, at); err != nil {
		t.Fatal(err)
	}
	if words != "" {
		if err := store.AppendSegment(id, transcribe.Segment{Text: words, StartTime: 0, EndTime: 1, Timestamp: at}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.EndSession(id, at.Add(21*time.Second), recording, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE sessions SET refinement_status = ?, summary_status = ?, refinement_resume = '',
		drive_replace_pending = 1, drive_replace_since = '2026-11-20T09:00:00Z', sync_status = ?, sync_state = ?, gdrive_folder_id = 'folder-1' WHERE id = ?`,
		storage.RefinementCompleted, storage.SummaryPending, storage.SyncSynced, storage.SyncStateSynced, id); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`INSERT INTO deleted_segments(session_id, audio_path, start, end, sha256_before, sha256_after, splice_complete, deleted_at)
		VALUES(?, ?, 1, 2, 'before', 'after', 1, '2026-11-20T09:00:00Z')`, id, recording); err != nil {
		t.Fatal(err)
	}
	_ = recoverAtStart(store) // the store's recovery, as main runs it first
	listed, err := store.DeletionsToRefine()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(listed, id) {
		t.Fatalf("UNKNOWN: DeletionsToRefine lists %v, not %s; the row is not the state under test", listed, id)
	}
	return store, dir
}

// deletionRunnerOf is the app's delete runner over store and manager, with
// audio directory dir.
func deletionRunnerOf(t *testing.T, store *storage.SQLiteStore, manager *session.Manager, dir string) *segmentDeleteRunner {
	t.Helper()
	cfgStore, _, err := config.NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	if err := cfgStore.Update(func(c *config.Config) { c.AudioDir = dir }); err != nil {
		t.Fatal(err)
	}
	runner, err := newAppDeleteRunner(store, cfgStore, manager, newRefusedCuts(store), newWarningsRegistry(), discardLogger)
	if err != nil {
		t.Fatal(err)
	}
	return runner
}

// summaryMade waits up to wait for session id's summary to be completed or
// failed, and returns the session as last read.
func summaryMade(t *testing.T, store *storage.SQLiteStore, id string, wait time.Duration) (storage.Session, bool) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for {
		got, err := store.GetSession(id)
		if err != nil {
			t.Fatal(err)
		}
		if got.SummaryStatus == storage.SummaryCompleted || got.SummaryStatus == storage.SummaryFailed {
			return got, true
		}
		if time.Now().After(deadline) {
			return got, false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestADeletionsSummaryIsMadeAfterARestartOnAUnitThatRefinesNothing: a stop
// came after a "Delete text and audio" spliced its recording and before its
// summary, so the summary is pending. The Drive replacement the deletion owes
// waits until the summary is completed or failed (gdrive's
// replacementReady): a summary pending for good keeps the deleted words and
// the unspliced recording on Drive. The app starts again with batch
// transcription and summaries off, so the start runs no summary backfill
// (main, startBackfillSummarizes false), and its deletion recovery, which
// lists the session (DeletionsToRefine), starts no refinement
// (ErrRefinementNotOwed). That recovery must make the summary, on both of
// its paths: a deletion whose splice was done (refineUnfinishedDeletion) and
// one whose splice the start finished (refineAfterDeletion); and with one
// summarizer call when summaries are turned on after that start; a deletion
// that left no words gets an empty summary with no summarizer call. On a unit
// that refines, the recovery refines the session again, and the
// refinement's commit makes the summary.
func TestADeletionsSummaryIsMadeAfterARestartOnAUnitThatRefinesNothing(t *testing.T) {
	const id = "20261120080125"
	noBatch := func(t *testing.T, store *storage.SQLiteStore, summarizer session.Summarizer) *session.Manager {
		t.Helper()
		manager := session.NewManager(store, nil, summarizer, nil, session.NewDetector(time.Hour), 0) // no batch transcriber
		t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
		if manager.RefinesRecordings() {
			t.Fatal("UNKNOWN: the unit refines recordings; the case needs one that refines none")
		}
		return manager
	}

	t.Run("splice done before the stop", func(t *testing.T) {
		store, dir := deletionOwingItsSummary(t, id)
		runner := deletionRunnerOf(t, store, noBatch(t, store, nil), dir)
		runner.recoverAtStart(context.Background(), nil, newWarningsRegistry())
		got, made := summaryMade(t, store, id, 0)
		t.Logf("after the start: refinement %q, summary %q, drive_replace_pending %v", got.RefinementStatus, got.SummaryStatus, got.DriveReplacePending)
		if !made {
			t.Errorf("FAULT: after the start the summary is %q, so the Drive replacement (pending=%v) waits for good and Drive keeps the deleted words", got.SummaryStatus, got.DriveReplacePending)
		}
		if got.RefinementStatus != storage.RefinementCompleted {
			t.Errorf("FAULT: the start changed the refinement to %q; want it left completed", got.RefinementStatus)
		}
	})

	t.Run("splice finished by the start", func(t *testing.T) {
		store, dir := deletionOwingItsSummary(t, id)
		runner := deletionRunnerOf(t, store, noBatch(t, store, nil), dir)
		if err := runner.refineAfterDeletion(context.Background(), id, "", time.Time{}); err != nil {
			t.Fatalf("refineAfterDeletion: %v", err)
		}
		if got, made := summaryMade(t, store, id, 0); !made {
			t.Errorf("FAULT: after the start finished the splice the summary is %q, so the Drive replacement waits for good", got.SummaryStatus)
		}
	})

	t.Run("summaries turned on after a start that ran no backfill", func(t *testing.T) {
		store, dir := deletionOwingItsSummary(t, id)
		summarizer := &countingSummarizer{}
		runner := deletionRunnerOf(t, store, noBatch(t, store, summarizer), dir)
		runner.recoverAtStart(context.Background(), nil, newWarningsRegistry())
		got, made := summaryMade(t, store, id, 0)
		t.Logf("after the start's deletion recovery: summary %q %q, %d summarizer calls", got.SummaryStatus, got.Summary, summarizer.calls.Load())
		if !made || summarizer.calls.Load() != 1 {
			t.Errorf("FAULT: the recovery left the summary %q after %d summarizer calls; want it made by one", got.SummaryStatus, summarizer.calls.Load())
		}
	})

	t.Run("a deletion that left no words: an empty summary, with no summarizer call", func(t *testing.T) {
		store, dir := deletionLeavingOwingItsSummary(t, id, "")
		summarizer := &countingSummarizer{}
		runner := deletionRunnerOf(t, store, noBatch(t, store, summarizer), dir)
		runner.recoverAtStart(context.Background(), nil, newWarningsRegistry())
		got, made := summaryMade(t, store, id, 0)
		t.Logf("after the start's deletion recovery: summary %q %q, %d summarizer calls, drive_replace_pending %v", got.SummaryStatus, got.Summary, summarizer.calls.Load(), got.DriveReplacePending)
		if calls := summarizer.calls.Load(); calls != 0 {
			t.Errorf("FAULT: the summarizer was called %d times for a session the deletion left with no words; want none", calls)
		}
		if !made || got.SummaryStatus != storage.SummaryCompleted || got.Summary != "" {
			t.Errorf("FAULT: the summary is %q %q; want it completed and empty, so the Drive replacement goes on", got.SummaryStatus, got.Summary)
		}
	})

	t.Run("control: a unit that refines", func(t *testing.T) {
		store, dir := deletionOwingItsSummary(t, id)
		manager := session.NewManager(store, nil, nil, nil, session.NewDetector(time.Hour), 0) // no summarizer
		t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
		heard := &transcriptions{}
		manager.SetBatchTranscriber(heard)
		runner := deletionRunnerOf(t, store, manager, dir)
		runner.recoverAtStart(context.Background(), nil, newWarningsRegistry())
		got, made := summaryMade(t, store, id, 20*time.Second)
		t.Logf("after the start: refinement %q, summary %q, transcribed %v", got.RefinementStatus, got.SummaryStatus, heard.list())
		if len(heard.list()) == 0 {
			t.Errorf("control: the start did not refine the session on a unit that refines")
		}
		if !made {
			t.Errorf("FAULT: on a unit that refines, the summary is %q after the start's refinement", got.SummaryStatus)
		}
	})
}

// TestTheStartsBackfillAloneMakesADeletionsOwedSummary: the same session,
// on a unit that refines nothing, starts with summaries on. The start's
// summary backfill owns every summary pending then (main,
// startBackfillSummarizes), so the start's deletion recovery makes no
// summarizer call and leaves the summary pending, and the backfill makes it
// with exactly one call. Neither waits for the other: in main they run at
// once; here the recovery runs first, the order in which a recovery that
// also summarized would be seen.
func TestTheStartsBackfillAloneMakesADeletionsOwedSummary(t *testing.T) {
	const id = "20261120080125"
	store, dir := deletionOwingItsSummary(t, id)
	summarizer := &countingSummarizer{}
	manager := session.NewManager(store, nil, summarizer, nil, session.NewDetector(time.Hour), 0) // no batch transcriber
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	if manager.RefinesRecordings() {
		t.Fatal("UNKNOWN: the unit refines recordings; the case needs one that refines none")
	}
	runner := deletionRunnerOf(t, store, manager, dir)
	runner.startBackfillSummarizes = true // as main sets it when it starts the backfill

	runner.recoverAtStart(context.Background(), nil, newWarningsRegistry())
	got, _ := summaryMade(t, store, id, 0)
	t.Logf("after the start's deletion recovery: summary %q, %d summarizer calls", got.SummaryStatus, summarizer.calls.Load())
	if calls := summarizer.calls.Load(); calls != 0 {
		t.Errorf("FAULT: the start's deletion recovery made %d summarizer calls; the backfill owns the summary", calls)
	}
	if got.SummaryStatus != storage.SummaryPending {
		t.Errorf("FAULT: the start's deletion recovery left the summary %q; want it pending, for the backfill", got.SummaryStatus)
	}

	var listed []string
	online := newOnlineSummaries(store, fixedSummarizerOf(summarizer), &recordingBroadcaster{}, func(string) {})
	summaryBackfill{store: store, online: func(ctx context.Context, ids []string) {
		listed = append(listed, ids...)
		online(ctx, ids)
	}}.run(context.Background())
	got, made := summaryMade(t, store, id, 0)
	t.Logf("after the start's backfill (listed %v): summary %q %q, %d summarizer calls", listed, got.SummaryStatus, got.Summary, summarizer.calls.Load())
	if !slices.Contains(listed, id) {
		t.Errorf("control: the backfill did not list session %s (it listed %v)", id, listed)
	}
	if calls := summarizer.calls.Load(); !made || calls != 1 {
		t.Errorf("FAULT: after the recovery and the backfill the summary is %q after %d summarizer calls; want it made by exactly one", got.SummaryStatus, calls)
	}
}
