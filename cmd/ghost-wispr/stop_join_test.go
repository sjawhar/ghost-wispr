package main

import (
	"context"
	"errors"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/gdrive"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/stopping"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/storeguard"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// watchedBackground admits work as the session manager does, with no stop,
// counts what it admits, and says whether admitted work is running (inside):
// a fake that the work under test reaches checks it, so the test sees that
// the store work ran as work the stop waits for. refuse makes it refuse, as
// the manager does once stopped.
type watchedBackground struct {
	running, admitted atomic.Int32
	refuse            atomic.Bool
}

func (b *watchedBackground) Go(f func(context.Context)) {
	if b.refuse.Load() {
		return
	}
	b.admitted.Add(1)
	b.running.Add(1)
	go func() {
		defer b.running.Add(-1)
		f(context.Background())
	}()
}

func (b *watchedBackground) Run(ctx context.Context, f func(context.Context) error) error {
	if b.refuse.Load() {
		return stopping.ErrStopped
	}
	b.admitted.Add(1)
	b.running.Add(1)
	defer b.running.Add(-1)
	return f(ctx)
}

func (b *watchedBackground) inside() bool { return b.running.Load() > 0 }

// watchingSyncer is a syncer that counts the syncs it runs outside bg.
type watchingSyncer struct {
	countingSyncer
	bg      *watchedBackground
	outside atomic.Int64
}

func (s *watchingSyncer) SyncSession(ctx context.Context, id string) error {
	if !s.bg.inside() {
		s.outside.Add(1)
	}
	return s.countingSyncer.SyncSession(ctx, id)
}

// watchingSweepStore is the sweep's store with one session to sync, counting
// the erasure retries it runs outside bg.
type watchingSweepStore struct {
	sweepStoreStub
	bg               *watchedBackground
	retries, outside atomic.Int64
}

func (s *watchingSweepStore) RetryOwedErasure() error {
	s.retries.Add(1)
	if !s.bg.inside() {
		s.outside.Add(1)
	}
	return nil
}

// TestTheAppsDriveWorkRunsAsWorkTheStopWaitsFor fails if a sync that Retry
// sync starts, or a pass of the Drive sweep (its syncs and its erasure
// retries), writes the store outside the work the stop cuts off and waits
// for: the store closes after the stop, under it. It also fails if the sweep
// keeps running once the stop refuses its passes.
func TestTheAppsDriveWorkRunsAsWorkTheStopWaitsFor(t *testing.T) {
	t.Run("a retried sync", func(t *testing.T) {
		bg := &watchedBackground{}
		syncer := &watchingSyncer{bg: bg}
		if err := retrySync(context.Background(), bg, syncer, "20261106090000"); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, "the retried sync", func() bool { return syncer.calls.Load() == 1 })
		if n := syncer.outside.Load(); n != 0 {
			t.Fatalf("the retried sync ran outside the work the stop waits for")
		}
	})
	t.Run("the Drive sweep", func(t *testing.T) {
		bg := &watchedBackground{}
		syncer := &watchingSyncer{bg: bg}
		drive := &driveSync{}
		drive.Set(syncer)
		store := &watchingSweepStore{bg: bg}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		swept := goDone(func() { sweepDriveSync(ctx, bg, store, drive, newWarningsRegistry(), time.Millisecond, nil) })
		waitUntil(t, "two sweep passes", func() bool { return syncer.calls.Load() >= 2 && store.retries.Load() >= 2 })
		if syncer.outside.Load() != 0 || store.outside.Load() != 0 {
			t.Fatalf("a sweep pass ran %d syncs and %d erasure retries outside the work the stop waits for", syncer.outside.Load(), store.outside.Load())
		}
		bg.refuse.Store(true)
		if !returnedWithin(swept, 5*time.Second) {
			t.Fatal("the sweep kept running once the stop refused its passes")
		}
	})
}

// TestRunPassesEndsWhenTheStopRefusesAPass fails if runPasses runs a pass
// outside the work the stop waits for, or keeps running once the stop
// refuses a pass: garbage collection, the census and the Drive sweep run
// their passes through it.
func TestRunPassesEndsWhenTheStopRefusesAPass(t *testing.T) {
	bg := &watchedBackground{}
	var passes, outside atomic.Int32
	done := goDone(func() {
		runPasses(context.Background(), bg, time.Millisecond, func(context.Context) {
			if !bg.inside() {
				outside.Add(1)
			}
			if passes.Add(1) == 3 {
				bg.refuse.Store(true)
			}
		})
	})
	if !returnedWithin(done, 5*time.Second) {
		t.Fatal("runPasses kept running once the stop refused a pass")
	}
	if passes.Load() != 3 || outside.Load() != 0 {
		t.Fatalf("%d passes ran, %d outside the work the stop waits for; want 3, none outside", passes.Load(), outside.Load())
	}
}

// TestTheDeletionsBackgroundWorkRunsAsWorkTheStopWaitsFor fails if Retry
// refinement, called directly or started in the background as a deletion
// starts it, or the start's recovery of pending splices, does its store work
// outside the work the stop cuts off and waits for.
func TestTheDeletionsBackgroundWorkRunsAsWorkTheStopWaitsFor(t *testing.T) {
	runParallel(t)
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "retry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	started := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
	ended := started.Add(time.Minute)
	rs := gdrive.RestoredSession{ID: "restored", StartedAt: started, EndedAt: &ended, DriveFolderID: "folder-1", HasAudio: true}
	restored := restoredDriveSession(&rs, ended)
	if err := store.ImportSession(&restored, nil, nil); err != nil {
		t.Fatal(err)
	}
	bg := &watchedBackground{}
	var ensured, outside atomic.Int32
	runner := retryRunner(store, t.TempDir, func(context.Context, storage.Session) (deletionRecordingSet, error) {
		ensured.Add(1)
		if !bg.inside() {
			outside.Add(1)
		}
		return deletionRecordingSet{}, errors.New("nothing to restore")
	}, func(context.Context, string, string, time.Time) error { return nil }, newWarningsRegistry())
	runner.background = bg

	if err := runner.retryRefinement(context.Background(), "restored"); err == nil {
		t.Fatal("control: the retry succeeded with nothing to restore")
	}
	runner.startRetryRefinement("restored")
	waitUntil(t, "the retry a deletion starts", func() bool { return ensured.Load() == 2 })
	if n := outside.Load(); n != 0 {
		t.Fatalf("%d of 2 Retry refinements restored outside the work the stop waits for", n)
	}

	before := bg.admitted.Load()
	runner.recoverAtStart(context.Background(), nil, newWarningsRegistry())
	if bg.admitted.Load() == before {
		t.Fatal("the start's recovery of pending splices ran outside the work the stop waits for")
	}
}

// TestTheStopWaitsForAMergedSessionsSummary fails if the stop, as main runs
// it, returns while the summary of a session a merge made (the merge hook, as
// main wires it) still runs, or if the summary it cut off is recorded failed
// instead of left running for the next start.
func TestTheStopWaitsForAMergedSessionsSummary(t *testing.T) {
	runParallel(t)
	store := openResumeStore(t, filepath.Join(t.TempDir(), "merged.db"))
	const id = "20261120090000"
	endedSessionWithWords(t, store, id, storage.SummaryCompleted)
	manager := session.NewManager(store, nil, nil, nil, session.NewDetector(time.Hour), 0)
	summarizer := &heldSummarizer{entered: make(chan struct{}), stall: 100 * time.Millisecond}
	hook := mergedSessionHook(manager, store, fixedSummarizerOf(summarizer), &recordingBroadcaster{}, func(string) {},
		func(context.Context, string) error { return errors.New("no retry") })
	go hook(context.Background(), id) // as the API runs it
	stopDuringSummary(t, store, manager, summarizer, id, nil)
}

// TestAMergedRefinementTheStopCutOffIsNotRecordedFailed fails if a merge's
// refinement, cut off by the stop while it restores a recording removed from
// this unit, is recorded failed by the stop, or is not retried by the next
// start (after the store's close and reopen, and the start's recovery); and
// if one whose restore failed for another reason is not recorded failed, with
// the page's Retry. The merge is real (storage.SQLiteStore.MergeSessions): a
// recording on this unit and one removed, so it starts pending, with a
// recording and the removal marker, a state no recovery lists. A refinement a
// stop cut off while it ran is the recovery's control.
func TestAMergedRefinementTheStopCutOffIsNotRecordedFailed(t *testing.T) {
	runParallel(t)
	for _, stopped := range []bool{true, false} {
		t.Run(map[bool]string{true: "cut off by the stop", false: "the restore failed (control)"}[stopped], func(t *testing.T) {
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "merge-restart.db")
			store := openResumeStore(t, dbPath)
			at := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
			endedResumeSession(t, store, dir, "local")
			endedResumeSession(t, store, dir, "removed")
			if _, err := store.DB().Exec(`UPDATE sessions SET audio_path = '', audio_removed_at = ?, gdrive_folder_id = 'source-folder' WHERE id = 'removed'`, at.Format(time.RFC3339Nano)); err != nil {
				t.Fatal(err)
			}
			if err := store.MergeSessions("merged", []string{"local", "removed"}, at, at.Add(2*time.Hour)); err != nil {
				t.Fatal(err)
			}
			if before := refinementOf(t, store, "merged"); before.RefinementStatus != storage.RefinementPending || before.AudioRemovedAt == "" || before.AudioPath == "" {
				t.Fatalf("control: the merge left refinement %q, recording %q, removal marker %q; want pending, with both", before.RefinementStatus, before.AudioPath, before.AudioRemovedAt)
			}
			path := endedResumeSession(t, store, dir, "running-control")
			cutOffRefinement(t, store, "running-control", path)
			guard := storeguard.New(t, store)
			manager := session.NewManager(store, nil, nil, nil, session.NewDetector(time.Hour), 0)
			// The unit refines recordings, so the merge owes the refinement.
			manager.SetBatchTranscriber(oneLineTranscriber("refined words"))
			appCtx, stopApp := newAppContext()
			defer stopApp()
			restoring := make(chan struct{}, 1)
			runner := retryRunner(store, func() string { return dir }, func(ctx context.Context, _ storage.Session) (deletionRecordingSet, error) {
				restoring <- struct{}{}
				if stopped {
					<-ctx.Done()
					return deletionRecordingSet{}, ctx.Err()
				}
				return deletionRecordingSet{}, errors.New("drive refused the restore")
			}, manager.RefineSession, newWarningsRegistry())
			runner.background = manager
			hook := mergedSessionHook(manager, store, fixedSummarizerOf(fixedSummarizer{}), &recordingBroadcaster{}, func(string) {}, runner.retryRefinement)
			done := make(chan struct{})
			go func() {
				defer close(done)
				hook(appCtx, "merged") // as the API runs it
			}()
			select {
			case <-restoring:
			case <-time.After(5 * time.Second):
				t.Fatal("control: the merge hook did not restore the removed recording")
			}
			if stopped {
				stopApp()
			} else {
				// A failure no stop cut off is recorded before any stop:
				// the hook ends on its own.
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("control: the merge hook did not end after its restore failed")
				}
			}
			joinCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := manager.StopBackground(joinCtx); err != nil {
				t.Fatal(err)
			}
			guard.Close(t) // as main closes the store after the stop
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("the merge hook did not end once the stop had run")
			}
			guard.Check(t)
			atStop := refinementOf(t, store, "merged").RefinementStatus
			if !stopped {
				if atStop != storage.RefinementFailed {
					t.Fatalf("a restore that failed left the refinement %q, want %q, which the page offers Retry for", atStop, storage.RefinementFailed)
				}
				return
			}
			if atStop == storage.RefinementFailed {
				t.Fatalf("the stop was recorded as the refinement's failure (%q)", atStop)
			}

			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			restarted := openResumeStore(t, dbPath)
			recoverAtStart(restarted)
			pending, exhausted, err := restarted.RefinementResumes()
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(pending, "running-control") {
				t.Fatalf("control: the start owes no retry to a refinement a stop cut off while it ran (owed %v, exhausted %v)", pending, exhausted)
			}
			if !slices.Contains(pending, "merged") {
				t.Fatalf("after the restart the merge's refinement is %q and owed no retry (owed %v, exhausted %v), with the refinement %q when the stop ran", refinementOf(t, restarted, "merged").RefinementStatus, pending, exhausted, atStop)
			}
			var retried []string
			resumeStoppedRefinements(context.Background(), restarted, newWarningsRegistry(), func(_ context.Context, id string) error {
				retried = append(retried, id)
				return nil
			})
			if !slices.Contains(retried, "merged") {
				t.Fatalf("the start retried %v, want the merge's refinement among them", retried)
			}
		})
	}
}

// TestAMergeTheStopCutOffMakesNoSummary fails if a merge whose restore of a
// removed recording the stop cut off goes on to the merge's summary, or logs
// the cut-off retry as failed (review finding M). The restore's failure is
// stopping.ErrStopped once the stop cut it off (FailRefinementAttempt): the
// refinement stays owed, and the next start's retry of it makes the summary
// with its commit. The control: a restore that failed with no stop is
// recorded failed, and its commit made the summary, so the merge makes none.
func TestAMergeTheStopCutOffMakesNoSummary(t *testing.T) {
	keepDefaultLogger(t)
	for _, stopped := range []bool{false, true} {
		t.Run(map[bool]string{true: "cut off by the stop", false: "control: the restore failed"}[stopped], func(t *testing.T) {
			logged := &cliOutput{}
			log.SetOutput(logged)
			slog.SetDefault(slog.New(slog.NewTextHandler(logged, nil)))
			const merged = "merged-stop-check"
			dir := t.TempDir()
			store := openResumeStore(t, filepath.Join(dir, "merge-stop.db"))
			at := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
			local := filepath.Join(dir, "local.mp3")
			if err := os.WriteFile(local, []byte("synthetic fixture; no room audio"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := store.CreateSession("local", at); err != nil {
				t.Fatal(err)
			}
			if err := store.AppendSegment("local", transcribe.Segment{Text: "the local words", StartTime: 0, EndTime: 1, Timestamp: at}); err != nil {
				t.Fatal(err)
			}
			if err := store.EndSession("local", at.Add(21*time.Second), local, ""); err != nil {
				t.Fatal(err)
			}
			endedResumeSession(t, store, dir, "removed")
			if _, err := store.DB().Exec(`UPDATE sessions SET audio_path = '', audio_removed_at = ?, gdrive_folder_id = 'source-folder' WHERE id = 'removed'`, at.Format(time.RFC3339Nano)); err != nil {
				t.Fatal(err)
			}
			if err := store.MergeSessions(merged, []string{"local", "removed"}, at, at.Add(2*time.Hour)); err != nil {
				t.Fatal(err)
			}
			manager := session.NewManager(store, nil, nil, nil, session.NewDetector(time.Hour), 0)
			manager.SetBatchTranscriber(oneLineTranscriber("refined words"))
			appCtx, stopApp := newAppContext()
			defer stopApp()
			restoring := make(chan struct{}, 1)
			runner := retryRunner(store, func() string { return dir }, func(ctx context.Context, _ storage.Session) (deletionRecordingSet, error) {
				restoring <- struct{}{}
				if stopped {
					<-ctx.Done()
					return deletionRecordingSet{}, ctx.Err()
				}
				return deletionRecordingSet{}, errors.New("drive refused the restore")
			}, manager.RefineSession, newWarningsRegistry())
			runner.background = manager
			summarizer := &countingSummarizer{}
			before := refinementOf(t, store, merged)
			hook := mergedSessionHook(manager, store, fixedSummarizerOf(summarizer), &recordingBroadcaster{}, func(string) {}, runner.retryRefinement)
			done := make(chan struct{})
			go func() {
				defer close(done)
				hook(appCtx, merged) // as the API runs it
			}()
			select {
			case <-restoring:
			case <-time.After(5 * time.Second):
				t.Fatal("control: the merge hook did not restore the removed recording")
			}
			if stopped {
				stopApp()
			}
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the merge hook did not end")
			}
			joinCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := manager.StopBackground(joinCtx); err != nil {
				t.Fatal(err)
			}
			after := refinementOf(t, store, merged)
			var mine []string
			for _, line := range strings.Split(logged.String(), "\n") {
				if strings.Contains(line, "session_id="+merged) {
					mine = append(mine, line)
				}
			}
			t.Logf("refinement %q -> %q (%q); summary %q -> %q; the merge's summarizer calls %d; its log lines %q",
				before.RefinementStatus, after.RefinementStatus, after.RefinementError, before.SummaryStatus, after.SummaryStatus, summarizer.calls.Load(), mine)
			if len(mine) == 0 {
				t.Fatal("control: no log line names the merged session; the log is not read")
			}
			if !stopped {
				if after.RefinementStatus != storage.RefinementFailed || summarizer.calls.Load() != 0 {
					t.Errorf("control: refinement %q and %d calls of the merge's summarizer; want failed and none", after.RefinementStatus, summarizer.calls.Load())
				}
				return
			}
			if summarizer.calls.Load() != 0 || after.SummaryStatus != before.SummaryStatus {
				t.Errorf("FAULT: after the stop cut off the merge's restore, the merge went on to its summary: %d summarizer calls, summary %q -> %q", summarizer.calls.Load(), before.SummaryStatus, after.SummaryStatus)
			}
			for _, line := range mine {
				if strings.Contains(line, "level=WARN") {
					t.Errorf("FAULT: the stop's cut-off retry is logged as a warning: %s", line)
				}
			}
		})
	}
}
