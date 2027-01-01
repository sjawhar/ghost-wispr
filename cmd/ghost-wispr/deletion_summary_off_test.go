package main

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// deletionOwingItsSummary leaves session id as a stop leaves "Delete text and
// audio" after its splice and before its summary: the refinement completed,
// the splice done, the Drive replacement owed and the summary pending. It
// returns the store and the audio directory.
func deletionOwingItsSummary(t *testing.T, id string) (*storage.SQLiteStore, string) {
	t.Helper()
	dir := t.TempDir()
	store := openResumeStore(t, filepath.Join(t.TempDir(), "deletion-summary.db"))
	recording := endedResumeSession(t, store, dir, id)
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
// (main), and its deletion recovery, which lists the session
// (DeletionsToRefine), starts no refinement (ErrRefinementNotOwed). That
// recovery must make the summary, on both of its paths: a deletion whose
// splice was done (refineUnfinishedDeletion) and one whose splice the start
// finished (refineAfterDeletion). On a unit that refines, the recovery
// refines the session again, and the refinement's commit makes the summary.
// With summaries on, the start's summary backfill lists its sessions after
// that recovery has returned, so the summary is made once.
func TestADeletionsSummaryIsMadeAfterARestartOnAUnitThatRefinesNothing(t *testing.T) {
	const id = "20261120080125"
	noBatch := func(t *testing.T, store *storage.SQLiteStore) *session.Manager {
		t.Helper()
		manager := session.NewManager(store, nil, nil, nil, session.NewDetector(time.Hour), 0) // no batch transcriber, no summarizer
		t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
		if manager.RefinesRecordings() {
			t.Fatal("UNKNOWN: the unit refines recordings; the case needs one that refines none")
		}
		return manager
	}

	t.Run("splice done before the stop", func(t *testing.T) {
		store, dir := deletionOwingItsSummary(t, id)
		runner := deletionRunnerOf(t, store, noBatch(t, store), dir)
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

	t.Run("summaries on: the backfill after the recovery does not summarize it again", func(t *testing.T) {
		store, dir := deletionOwingItsSummary(t, id)
		summarizer := &countingSummarizer{}
		manager := session.NewManager(store, nil, summarizer, nil, session.NewDetector(time.Hour), 0) // no batch transcriber
		t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
		runner := deletionRunnerOf(t, store, manager, dir)
		runner.recoverAtStart(context.Background(), nil, newWarningsRegistry())
		got, made := summaryMade(t, store, id, 0)
		t.Logf("after the start's deletion recovery: summary %q %q, %d summarizer calls", got.SummaryStatus, got.Summary, summarizer.calls.Load())
		if !made || summarizer.calls.Load() != 1 {
			t.Fatalf("FAULT: the recovery left the summary %q after %d summarizer calls; want it made by one", got.SummaryStatus, summarizer.calls.Load())
		}

		// The start's summary backfill lists its sessions after this
		// recovery returned (main, summaryBackfill.after), and finds the
		// summary made: it does not make it again.
		var backfilled []string
		recovered := make(chan struct{})
		close(recovered)
		summaryBackfill{after: recovered, store: store, online: func(_ context.Context, ids []string) { backfilled = append(backfilled, ids...) }}.run(context.Background())
		if slices.Contains(backfilled, id) {
			t.Errorf("FAULT: the backfill after the recovery summarizes session %s again (it lists %v)", id, backfilled)
		}
	})

	t.Run("splice finished by the start", func(t *testing.T) {
		store, dir := deletionOwingItsSummary(t, id)
		runner := deletionRunnerOf(t, store, noBatch(t, store), dir)
		if err := runner.refineAfterDeletion(context.Background(), id, "", time.Time{}); err != nil {
			t.Fatalf("refineAfterDeletion: %v", err)
		}
		if got, made := summaryMade(t, store, id, 0); !made {
			t.Errorf("FAULT: after the start finished the splice the summary is %q, so the Drive replacement waits for good", got.SummaryStatus)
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

// TestTheStartsSummaryBackfillWaitsForTheDeletionRecovery: the start's
// summary backfill lists its sessions only once the start's deletion
// recovery has returned (summaryBackfill.after), so a deletion's owed
// summary, which that recovery makes, is made once.
func TestTheStartsSummaryBackfillWaitsForTheDeletionRecovery(t *testing.T) {
	store := openResumeStore(t, filepath.Join(t.TempDir(), "backfill-after.db"))
	const id = "20261120080126"
	endedResumeSession(t, store, t.TempDir(), id)
	after := make(chan struct{})
	listed := make(chan []string, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		summaryBackfill{after: after, store: store, online: func(_ context.Context, ids []string) { listed <- ids }}.run(context.Background())
	}()
	select {
	case ids := <-listed:
		t.Fatalf("FAULT: the backfill listed %v before the deletion recovery returned", ids)
	case <-time.After(300 * time.Millisecond):
	}
	close(after)
	select {
	case ids := <-listed:
		if !slices.Contains(ids, id) {
			t.Errorf("control: the backfill listed %v, not the pending session %s", ids, id)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the backfill did not run once the deletion recovery returned")
	}
	<-done
}
