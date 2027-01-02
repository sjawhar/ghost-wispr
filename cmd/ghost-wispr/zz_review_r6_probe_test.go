package main

// Review probes, round 6 (scratch tree only; not for commit).

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// r6Start is one start's passes over store, wired as main wires them, with
// the manager kept so the probe can join its work.
type r6Start struct {
	t          *testing.T
	store      *storage.SQLiteStore
	recovery   *stopRecovery
	runner     *segmentDeleteRunner
	manager    *session.Manager
	summarizer *sessionSummaries
}

func r6NewStart(t *testing.T, store *storage.SQLiteStore, dir string, transcriber transcribe.BatchTranscriber) *r6Start {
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
	return &r6Start{t: t, store: store, recovery: recovery, runner: runner, manager: manager, summarizer: summarizer}
}

func (s *r6Start) backfill() []string {
	s.summarizer.setPhase("backfill")
	var listed []string
	online := newOnlineSummaries(s.store, fixedSummarizerOf(s.summarizer), &recordingBroadcaster{}, func(string) {})
	summaryBackfill{store: s.store, online: func(ctx context.Context, ids []string) {
		listed = append(listed, ids...)
		online(ctx, ids)
	}}.run(context.Background())
	return listed
}

func (s *r6Start) retry(ctx context.Context) {
	s.summarizer.setPhase("retry")
	s.recovery.retry(ctx, newWarningsRegistry(), s.runner.retryRefinement)
	s.recovery.retries.Wait()
}

func (s *r6Start) deletion() {
	s.summarizer.setPhase("deletion")
	s.runner.recoverAtStart(context.Background(), nil, newWarningsRegistry())
}

func (s *r6Start) join() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = s.manager.StopBackground(ctx)
}

// inRetrysWindow runs pass once, inside the retry's owed summary: after the
// retry's end and its read of the session, before its summary's start.
func (s *r6Start) inRetrysWindow(pass func()) *bool {
	ran := false
	var once sync.Once
	inner := s.runner.summarize
	s.runner.summarize = func(ctx context.Context, sessionID string, at time.Time) error {
		once.Do(func() {
			ran = true
			pass()
			s.summarizer.setPhase("retry")
		})
		return inner(ctx, sessionID, at)
	}
	return &ran
}

func (s *r6Start) counts(id string) map[string]int {
	out := map[string]int{}
	for _, phase := range []string{"backfill", "retry", "deletion", "person"} {
		if n := s.summarizer.count(phase, id); n > 0 {
			out[phase] = n
		}
	}
	return out
}

func r6Revisions(t *testing.T, store *storage.SQLiteStore, id string) (resume string, summarized, refined int) {
	t.Helper()
	if err := store.DB().QueryRow(`SELECT refinement_resume, summarized_revision, refined_revision FROM sessions WHERE id = ?`, id).Scan(&resume, &summarized, &refined); err != nil {
		t.Fatal(err)
	}
	return resume, summarized, refined
}

func r6exec(t *testing.T, store *storage.SQLiteStore, q string, args ...any) {
	t.Helper()
	if _, err := store.DB().Exec(q, args...); err != nil {
		t.Fatal(err)
	}
}

// 5331fc1d, a retry that ends before another pass reads ownership: the
// retry's entry check refuses it (the recording is on neither the unit nor
// Drive), so it drops its mark and makes the owed summary. The start's
// backfill reads its list after the drop and before that summary's start.
// Control: the backfill first, as main starts it.
func TestReviewR6ProbeABackfillAfterARefusedRetrysEnd(t *testing.T) {
	const id = "20261120080131"
	for _, inWindow := range []bool{false, true} {
		t.Run(map[bool]string{false: "control: the backfill first", true: "the backfill inside the retry's window"}[inWindow], func(t *testing.T) {
			dir := t.TempDir()
			store := openResumeStore(t, filepath.Join(t.TempDir(), "r6.db"))
			path := endedWithALine(t, store, dir, id, time.Date(2026, 11, 20, 8, 1, 31, 0, time.UTC))
			cutOffRefinement(t, store, id, path)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			s := r6NewStart(t, store, dir, &transcriptions{})
			listed, _ := store.GetSessionsForStartBackfill()
			retries, _, _ := store.RefinementResumes()
			if slices.Contains(listed, id) || !slices.Contains(retries, id) {
				t.Fatalf("UNKNOWN: the start's backfill lists %v, its retry %v; the case needs the retry's", listed, retries)
			}
			var ran *bool
			if inWindow {
				ran = s.inRetrysWindow(func() { s.backfill() })
			} else {
				s.backfill()
			}
			s.retry(context.Background())
			s.join()
			got, _ := store.GetSession(id)
			resume, _, _ := r6Revisions(t, store, id)
			t.Logf("refinement %q %q resume %q; summary %q; calls %v", got.RefinementStatus, got.RefinementError, resume, got.SummaryStatus, s.counts(id))
			if inWindow && !*ran {
				t.Fatal("UNKNOWN: the retry made no owed summary, so the window never came")
			}
			if n := s.summarizer.total(id); n != 1 || got.SummaryStatus != storage.SummaryCompleted {
				t.Errorf("FINDING: %d summarizer calls %v, summary %q; want one", n, s.counts(id), got.SummaryStatus)
			}
		})
	}
}

// 5331fc1d, the same window and the start's deletion recovery: a deletion's
// session whose refinement a stop cut off, the summary pending, the
// recording on neither the unit nor Drive. The retry's entry check refuses
// it and drops the mark; the deletion recovery, which main starts after the
// retry, reads DeletionsToRefine after the drop and before the retry's owed
// summary starts. Control: the deletion recovery after the retry's end.
func TestReviewR6ProbeADeletionRecoveryAfterARefusedRetrysEnd(t *testing.T) {
	const id = "20261120080132"
	for _, inWindow := range []bool{false, true} {
		t.Run(map[bool]string{false: "control: the deletion recovery after the retry", true: "the deletion recovery inside the retry's window"}[inWindow], func(t *testing.T) {
			dir := t.TempDir()
			store := openResumeStore(t, filepath.Join(t.TempDir(), "r6.db"))
			path := endedWithALine(t, store, dir, id, time.Date(2026, 11, 20, 8, 1, 32, 0, time.UTC))
			r6exec(t, store, `UPDATE sessions SET refinement_status = ?, summary_status = ? WHERE id = ?`, storage.RefinementCompleted, storage.SummaryPending, id)
			r6exec(t, store, `INSERT INTO deleted_segments(session_id, audio_path, start, end, sha256_before, sha256_after, splice_complete, deleted_at)
				VALUES(?, ?, 1, 2, 'before', 'after', 1, '2026-11-20T09:00:00Z')`, id, path)
			cutOffRefinement(t, store, id, path)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			s := r6NewStart(t, store, dir, &transcriptions{})
			owns, _ := store.DeletionRecoveryOwns(id)
			retries, _, _ := store.RefinementResumes()
			if owns || !slices.Contains(retries, id) {
				t.Fatalf("UNKNOWN: the deletion recovery owns it %v, the retry lists %v; the case needs the retry's", owns, retries)
			}
			var ran *bool
			if inWindow {
				ran = s.inRetrysWindow(s.deletion)
				s.retry(context.Background())
			} else {
				s.retry(context.Background())
				s.deletion()
			}
			s.join()
			got, _ := store.GetSession(id)
			resume, _, _ := r6Revisions(t, store, id)
			t.Logf("refinement %q %q resume %q; summary %q; calls %v", got.RefinementStatus, got.RefinementError, resume, got.SummaryStatus, s.counts(id))
			if inWindow && !*ran {
				t.Fatal("UNKNOWN: the retry made no owed summary, so the window never came")
			}
			if n := s.summarizer.total(id); n != 1 || got.SummaryStatus != storage.SummaryCompleted {
				t.Errorf("FINDING: %d summarizer calls %v, summary %q; want one", n, s.counts(id), got.SummaryStatus)
			}
		})
	}
}

// 5331fc1d, "not claimed": a person's Retry refinement started the session's
// refinement before the start's automatic retry reached it. The retry is not
// claimed (the press replaced its mark). summarizeOwedAfterRetry makes none
// "while another attempt's refinement is pending or running": the press's
// commit makes it. Want one summarizer call in all, of the refined
// revision. Rows: the press's refinement not yet running (it holds the
// session, seal_wait), and running. Control: no press.
func TestReviewR6ProbeAPersonsRetryBeforeTheStartsRetryReachesIt(t *testing.T) {
	const id = "20261120080133"
	for _, press := range []string{"control: no press", "the press holds the session, not yet running", "the press's refinement runs"} {
		t.Run(press, func(t *testing.T) {
			dir := t.TempDir()
			store := openResumeStore(t, filepath.Join(t.TempDir(), "r6.db"))
			path := endedWithALine(t, store, dir, id, time.Date(2026, 11, 20, 8, 1, 33, 0, time.UTC))
			cutOffRefinement(t, store, id, path)
			entered, release := make(chan struct{}), make(chan struct{})
			var enterOnce sync.Once
			heard := &transcriptions{}
			transcriber := batchFunc(func(ctx context.Context, p string) (transcribe.BatchResult, error) {
				if press == "the press's refinement runs" {
					enterOnce.Do(func() { close(entered) })
					select {
					case <-release:
					case <-ctx.Done():
					}
				}
				return heard.Transcribe(ctx, p)
			})
			s := r6NewStart(t, store, dir, transcriber)
			ctx := context.Background()
			switch press {
			case "control: no press":
				s.retry(ctx)
			case "the press holds the session, not yet running":
				rest, err := s.runner.pressRetryRefinement(ctx, id)
				if err != nil || rest == nil {
					t.Fatalf("UNKNOWN: the press started nothing (%v)", err)
				}
				resume, _, _ := r6Revisions(t, store, id)
				t.Logf("after the press: resume %q", resume)
				s.retry(ctx)
				s.summarizer.setPhase("person")
				rest(ctx)
			case "the press's refinement runs":
				rest, err := s.runner.pressRetryRefinement(ctx, id)
				if err != nil || rest == nil {
					t.Fatalf("UNKNOWN: the press started nothing (%v)", err)
				}
				s.summarizer.setPhase("person")
				done := make(chan struct{})
				go func() { defer close(done); rest(ctx) }()
				select {
				case <-entered:
				case <-time.After(10 * time.Second):
					t.Fatal("UNKNOWN: the press's refinement never reached its transcription")
				}
				s.retry(ctx)
				s.summarizer.setPhase("person")
				close(release)
				<-done
			}
			got, made := summaryMade(t, store, id, 10*time.Second)
			s.join()
			got, _ = store.GetSession(id)
			resume, summarized, refined := r6Revisions(t, store, id)
			t.Logf("transcribed %v; refinement %q resume %q; summary %q (summarized revision %d, refined %d); calls %v", heard.list(), got.RefinementStatus, resume, got.SummaryStatus, summarized, refined, s.counts(id))
			if !made || got.RefinementStatus != storage.RefinementCompleted {
				t.Fatalf("UNKNOWN: refinement %q, summary %q; the row did not refine and summarize", got.RefinementStatus, got.SummaryStatus)
			}
			if n := s.summarizer.total(id); n != 1 || summarized != refined {
				t.Errorf("FINDING: %d summarizer calls %v; summary of revision %d, refined revision %d; want one call, of the refined revision", n, s.counts(id), summarized, refined)
			}
		})
	}
}
