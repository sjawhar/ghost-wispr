package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/logtest"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// refinementMarks is what a start of an attempt at session id's refinement
// writes (storage's StartRefinement): the attempt's number and its owed
// mark; and the reason a failed attempt stored.
type refinementMarks struct {
	Attempt       int
	Resume, Error string
	Status        string
}

func marksOf(t *testing.T, store *storage.SQLiteStore, id string) refinementMarks {
	t.Helper()
	var m refinementMarks
	if err := store.DB().QueryRow(`SELECT refinement_attempt, refinement_resume, refinement_error, refinement_status FROM sessions WHERE id = ?`, id).
		Scan(&m.Attempt, &m.Resume, &m.Error, &m.Status); err != nil {
		t.Fatal(err)
	}
	return m
}

// TestARetryOnAUnitThatRefinesNothingOwesNothingAfterARestart fails if a
// person's press of Retry refinement on a unit that refines no recording
// starts an attempt at the refinement (review finding D-3): it takes a number
// and marks the refinement owed, so the next start owes an automatic retry
// this unit cannot run, or records a failure. The press only restores the
// recording (plan 2.2, round 8 item 5). It runs through the app's delete
// runner, whose starts are the session manager's
// (session.Manager.StartRefinement, owed only when the unit refines).
func TestARetryOnAUnitThatRefinesNothingOwesNothingAfterARestart(t *testing.T) {
	runParallel(t)
	dir := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "d3.db")
	store := openResumeStore(t, dbPath)
	const id = "20261231090001"
	recording := endedResumeSession(t, store, dir, id)
	if err := os.Remove(recording); err != nil {
		t.Fatal(err)
	}
	// The refinement failed, and GC took the recording, which Drive holds.
	if _, err := store.DB().Exec(`UPDATE sessions SET refinement_status = ?, audio_path = '', audio_removed_at = ?, sync_status = ?, sync_state = ?, gdrive_folder_id = 'folder-1' WHERE id = ?`,
		storage.RefinementFailed, "2026-12-31T09:30:00Z", storage.SyncSynced, storage.SyncStateSynced, id); err != nil {
		t.Fatal(err)
	}
	manager := session.NewManager(store, nil, nil, nil, session.NewDetector(time.Hour), 0) // no batch transcriber
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	if manager.RefinesRecordings() {
		t.Fatal("UNKNOWN: the unit refines recordings; the test needs one that refines none")
	}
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
	var restored atomic.Int32
	runner.ensureRecordings = func(context.Context, storage.Session) (deletionRecordingSet, error) {
		restored.Add(1)
		if err := os.WriteFile(recording, []byte("recorded audio"), 0o600); err != nil {
			return deletionRecordingSet{}, err
		}
		return deletionRecordingSet{Paths: []string{recording}}, nil
	}

	work, err := runner.pressRetryRefinement(context.Background(), id)
	if err != nil {
		t.Fatalf("the press was refused: %v", err)
	}
	work(context.Background())
	if restored.Load() != 1 {
		t.Fatalf("control: the press restored the recording %d times; want once", restored.Load())
	}
	got, err := store.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.AudioPath != recording {
		t.Fatalf("control: after the press the session names %q; want the restored recording %q", got.AudioPath, recording)
	}
	after := marksOf(t, store, id)
	t.Logf("after the press: %+v", after)
	if after.Attempt != 0 || after.Resume != "" {
		t.Errorf("the press on a unit that refines nothing took attempt %d and left the mark %q; want no number and no mark", after.Attempt, after.Resume)
	}

	// The next start.
	_ = recoverAtStart(store)
	restart := marksOf(t, store, id)
	t.Logf("after a restart: %+v", restart)
	if restart.Resume != "" {
		t.Errorf("after a restart the refinement is owed (%q); want nothing owed on a unit that refines nothing", restart.Resume)
	}
	if restart.Error != "" {
		t.Errorf("after a restart the row holds refinement_error %q; want none", restart.Error)
	}
}

// TestARetryOnATestSessionWritesNoMark fails if a person's press of Retry
// refinement on a test session starts an attempt at its refinement: a test
// session is never refined (storage's StartRefinement refuses it, as the
// entry check does), so the press takes no number and writes no mark.
func TestARetryOnATestSessionWritesNoMark(t *testing.T) {
	runParallel(t)
	dir := t.TempDir()
	store := openResumeStore(t, filepath.Join(t.TempDir(), "test-session.db"))
	const id = "20261231090002"
	endedResumeSession(t, store, dir, id)
	if _, err := store.DB().Exec(`UPDATE sessions SET test_session = 1, refinement_status = ? WHERE id = ?`, storage.RefinementFailed, id); err != nil {
		t.Fatal(err)
	}
	var refined atomic.Int32
	runner := withTestDefaults(&segmentDeleteRunner{store: store, audioDir: func() string { return dir }, refine: func(context.Context, string, string, time.Time) error {
		refined.Add(1)
		return storage.ErrTestSession
	}})
	if !runner.refines() {
		t.Fatal("UNKNOWN: the runner's unit refines nothing; the test needs one that refines")
	}
	work, err := runner.pressRetryRefinement(context.Background(), id)
	if err != nil {
		t.Fatalf("the press was refused: %v", err)
	}
	work(context.Background())
	got := marksOf(t, store, id)
	t.Logf("after the press: %+v; refine calls %d", got, refined.Load())
	if got.Attempt != 0 || got.Resume != "" {
		t.Errorf("the press on a test session took attempt %d and left the mark %q; want no number and no mark", got.Attempt, got.Resume)
	}
}

// countingEntrySummarizer is fixedSummarizer that counts its summaries.
type countingEntrySummarizer struct {
	fixedSummarizer
	calls atomic.Int32
}

func (s *countingEntrySummarizer) Summarize(ctx context.Context, transcript, preset string) (string, string, string, string, error) {
	s.calls.Add(1)
	return s.fixedSummarizer.Summarize(ctx, transcript, preset)
}

func (s *countingEntrySummarizer) SummarizeWithPreset(ctx context.Context, transcript, preset, model string) (string, string, string, error) {
	s.calls.Add(1)
	return s.fixedSummarizer.SummarizeWithPreset(ctx, transcript, preset, model)
}

func (s *countingEntrySummarizer) SummarizeReported(ctx context.Context, transcript, preset string) (string, string, string, string, string, error) {
	s.calls.Add(1)
	return s.fixedSummarizer.SummarizeReported(ctx, transcript, preset)
}

// TestAMergeThatOwesNoRefinementSummarizesAtTheMerge fails if a merge whose
// session is owed no refinement (the unit refines no recording, or the
// merged session has no recording) starts an attempt at the refinement
// (plan 2.2's entry check): it would take a number and mark the refinement
// owed, so the next start owes an automatic retry nothing can run, and the
// merge's summary waits on a refinement that never comes. The merge makes
// its summary at once, as main.go did before the plan.
func TestAMergeThatOwesNoRefinementSummarizesAtTheMerge(t *testing.T) {
	runParallel(t)
	for _, test := range []struct {
		name       string
		refines    bool
		recordings bool
	}{
		{name: "the unit refines no recording", recordings: true},
		{name: "the merged session has no recording", refines: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			store := openResumeStore(t, filepath.Join(t.TempDir(), "merge.db"))
			at := time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC)
			for i, id := range []string{"20261231090003", "20261231090004"} {
				start := at.Add(time.Duration(i) * time.Hour)
				if err := store.CreateSession(id, start); err != nil {
					t.Fatal(err)
				}
				if err := store.AppendSegment(id, transcribe.Segment{Text: "synthetic words of " + id + ", no room audio", StartTime: 0, EndTime: 1, Timestamp: start}); err != nil {
					t.Fatal(err)
				}
				path := ""
				if test.recordings {
					path = filepath.Join(dir, id+".mp3")
					if err := os.WriteFile(path, []byte("synthetic fixture; no room audio"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if err := store.EndSession(id, start.Add(time.Minute), path, ""); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.MergeSessions("merged", []string{"20261231090003", "20261231090004"}, at, at.Add(2*time.Hour)); err != nil {
				t.Fatal(err)
			}
			manager := session.NewManager(store, nil, nil, nil, session.NewDetector(time.Hour), 0)
			t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
			if test.refines {
				manager.SetBatchTranscriber(oneLineTranscriber("refined words"))
			}
			if manager.RefinesRecordings() != test.refines {
				t.Fatalf("UNKNOWN: the unit refines recordings %t; want %t", manager.RefinesRecordings(), test.refines)
			}
			summarizer := &countingEntrySummarizer{}
			retry := func(context.Context, string) error {
				t.Error("the merge restored a recording for a refinement it is not owed")
				return nil
			}
			merged := marksOf(t, store, "merged") // the merge's own reset of the numbers
			mergedSessionHook(manager, store, fixedSummarizerOf(summarizer), &recordingBroadcaster{}, func(string) {}, retry)(context.Background(), "merged")

			got, err := store.GetSession("merged")
			if err != nil {
				t.Fatal(err)
			}
			marks := marksOf(t, store, "merged")
			t.Logf("after the merge: %+v; summary %q, %d summaries", marks, got.SummaryStatus, summarizer.calls.Load())
			if summarizer.calls.Load() != 1 || got.SummaryStatus != storage.SummaryCompleted {
				t.Errorf("the merge made %d summaries, leaving the summary %q; want one, completed, at the merge", summarizer.calls.Load(), got.SummaryStatus)
			}
			if marks.Attempt != merged.Attempt || marks.Resume != "" {
				t.Errorf("the merge hook moved the attempt from %d to %d and left the mark %q; want no number taken and no mark", merged.Attempt, marks.Attempt, marks.Resume)
			}
			_ = recoverAtStart(store)
			restart := marksOf(t, store, "merged")
			t.Logf("after a restart: %+v", restart)
			if restart.Resume != "" || restart.Error != "" {
				t.Errorf("after a restart the merged session is owed %q with refinement_error %q; want nothing owed and no error", restart.Resume, restart.Error)
			}
		})
	}
}

// TestACallerRefusedWhileARefinementRunsWarnsOfNothing fails if a caller
// other than the Retry handler, whose start of an attempt at the
// refinement is refused because another attempt's refinement runs
// (storage.ErrRefinementRunning, decision D2), warns of a failure, records
// one, or makes a summary (review finding D-5): the running attempt's commit
// makes the outcome and the summary. The callers are the merge hook and the
// start's recovery of a segment deletion; the kept recording's pass is
// TestASupersededRefinementOfAKeptRecordingLogsNoFailure's. Neither logs a
// warning either: the refusal is logged as information. It reads slog's
// default logger (logtest.Capture), so it does not run in parallel.
func TestACallerRefusedWhileARefinementRunsWarnsOfNothing(t *testing.T) {
	s := newRefinedSession(t, func(db *storage.SQLiteStore) session.Store { return db })
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	s.manager.SetBatchTranscriber(batchFunc(func(ctx context.Context, path string) (transcribe.BatchResult, error) {
		once.Do(func() { close(entered) })
		select {
		case <-release:
		case <-ctx.Done():
			return transcribe.BatchResult{}, ctx.Err()
		}
		return oneLineTranscriber(supersededLine).Transcribe(ctx, path)
	}))
	other := make(chan error, 1)
	go func() { other <- s.manager.RefineSession(context.Background(), s.id, s.audio, s.started) }()
	waitSuperseded(t, entered, "the other attempt did not begin its transcription")
	running := marksOf(t, s.db, s.id)
	if running.Status != storage.RefinementRunning {
		t.Fatalf("control: while the other attempt transcribes the refinement is %q; want running", running.Status)
	}

	logs := logtest.Capture(t)
	summaryBefore := summaryRowOf(t, s.db, s.id)

	// The merge hook.
	summarizer := &countingEntrySummarizer{}
	retry := func(context.Context, string) error {
		t.Error("the merge restored a recording this unit still has")
		return nil
	}
	mergedSessionHook(s.manager, s.db, fixedSummarizerOf(summarizer), &recordingBroadcaster{}, func(string) {}, retry)(context.Background(), s.id)
	if n := summarizer.calls.Load(); n != 0 {
		t.Errorf("the merge, refused while another attempt's refinement runs, made %d summaries; want none", n)
	}
	if after := summaryRowOf(t, s.db, s.id); after != summaryBefore {
		t.Errorf("the merge, refused while another attempt's refinement runs, moved the summary from %q to %q; want it as the running attempt has it", summaryBefore, after)
	}

	// The start's recovery of a segment deletion.
	runner := withTestDefaults(&segmentDeleteRunner{store: s.db, audioDir: func() string { return s.dir }, refine: s.manager.RefineSession, background: s.manager})
	outcome := runner.refineUnfinishedDeletion(context.Background(), nil, s.dir, s.id)
	registry := newWarningsRegistry()
	applyPendingSpliceRecoveryWarnings(registry, []pendingSpliceOutcome{outcome})
	if outcome.Err != nil || len(registry.List()) != 0 {
		t.Errorf("the deletion recovery, refused while another attempt's refinement runs, reported %v and warns %v; want no error and no warning", outcome.Err, registry.List())
	}
	if now := marksOf(t, s.db, s.id); now.Attempt != running.Attempt || now.Error != "" {
		t.Errorf("the refused callers moved the refinement to %+v from %+v; want it as the running attempt has it", now, running)
	}
	for _, record := range logs.Records() {
		if record.Level == "WARN" || record.Level == "ERROR" {
			t.Errorf("a refused caller logged %s %q; want the refusal logged as information only", record.Level, record.Message)
		}
	}

	close(release)
	if err := <-other; err != nil {
		t.Fatalf("the other attempt: %v", err)
	}
	if status, transcript := s.refinement(t); status != storage.RefinementCompleted || transcript != supersededLine {
		t.Errorf("control: the other attempt left the refinement %q with %q; want it completed with %q", status, transcript, supersededLine)
	}
	if n := summarizer.calls.Load(); n != 0 {
		t.Errorf("after the running attempt completed, the refused merge's summarizer made %d summaries; want none", n)
	}
	if errors.Is(outcome.Err, storage.ErrRefinementRunning) {
		t.Errorf("the deletion recovery returned the refused start as its error: %v", outcome.Err)
	}
}

// summaryRowOf is session id's summary number and status, as
// "<summary_attempt>|<summary_status>".
func summaryRowOf(t *testing.T, db *storage.SQLiteStore, id string) string {
	t.Helper()
	var row string
	if err := db.DB().QueryRow(`SELECT summary_attempt || '|' || summary_status FROM sessions WHERE id = ?`, id).Scan(&row); err != nil {
		t.Fatal(err)
	}
	return row
}

// TestAnAutomaticRetryWaitsForNoDriveSync fails if the start drops the
// automatic retry a stop owes a session whose recording was removed from the
// unit because its Drive copy is not synced now. The copy's sync state
// changes with any later write to the session (the start's backfill of its
// summary makes it pending), while the recording stays on Drive, where the
// retry's restore reads it: the retry runs. The control: a session whose
// recording is neither on the unit nor listed on Drive is dropped, with
// that reason.
func TestAnAutomaticRetryWaitsForNoDriveSync(t *testing.T) {
	runParallel(t)
	for _, test := range []struct {
		name, folder string
		retried      bool
	}{
		{name: "the Drive copy is not synced", folder: "folder", retried: true},
		{name: "control: no Drive folder is listed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newRefinedSession(t, func(db *storage.SQLiteStore) session.Store { return db })
			if _, err := s.db.DB().Exec(`UPDATE sessions SET audio_removed_at = ?, gdrive_folder_id = ?, sync_status = ?,
				refinement_status = ?, refinement_resume = 'pending', refinement_resume_generation = deletion_generation WHERE id = ?`,
				"2026-11-20T09:00:00Z", test.folder, storage.SyncPending, storage.RefinementFailed, s.id); err != nil {
				t.Fatal(err)
			}
			// The start's recovery reads the retries the start owes
			// (storage's StartRetries); it leaves this failed row's mark as
			// it is.
			if err := s.db.RecoverStaleRefinements(); err != nil {
				t.Fatal(err)
			}
			runner := withTestDefaults(&segmentDeleteRunner{store: s.db, audioDir: func() string { return s.dir }})
			var retried []string
			resumeStoppedRefinementsChecked(context.Background(), s.db, func(_ context.Context, id string) error {
				retried = append(retried, id)
				return nil
			}, runner.automaticRetryRefused, nil)
			after := marksOf(t, s.db, s.id)
			t.Logf("retried %v; the row %+v", retried, after)
			if got := len(retried) == 1; got != test.retried {
				t.Errorf("the start retried %v; want the owed automatic retry run: %t", retried, test.retried)
			}
			if !test.retried && after.Error != "the recording was removed from this unit, but no Drive folder is listed" {
				t.Errorf("control: the dropped retry stored %q; want the check's reason", after.Error)
			}
		})
	}
}
