package storage

import (
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// backfillStates is a store with one ended session in each summary state a
// backfill meets, oldest first: pending, running (being made now), failed,
// completed with a summary, completed empty while summaries were off (no
// summarizer made it), and completed empty by a summarizer (a transcript too
// short to summarize gets its title alone).
func backfillStates(t *testing.T) *SQLiteStore {
	t.Helper()
	store, err := NewSQLiteStore(filepath.Join(t.TempDir(), "backfill.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	started := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	for i, id := range []string{"a-pending", "b-running", "c-failed", "d-completed", "e-empty", "f-short"} {
		at := started.Add(time.Duration(i) * time.Hour)
		if err := store.CreateSession(id, at); err != nil {
			t.Fatal(err)
		}
		if err := store.AppendSegment(id, transcribe.Segment{Text: "We talked.", StartTime: 0, EndTime: 1, Timestamp: at}); err != nil {
			t.Fatal(err)
		}
		if err := store.EndSession(id, at.Add(time.Minute), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"b-running", "c-failed", "d-completed", "f-short"} {
		if _, err := store.StartSummaryLegacy(id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.StartEmptySummary("e-empty"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FailSummaryAtGeneration("c-failed", "summarization failed: model unavailable (503)", 0); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateSummaryAtGeneration("d-completed", "Talk", "They talked.", SummaryCompleted, "default", "{}", "gemini-x", 0); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteWithoutSummarizerAtGeneration("e-empty", 0); err != nil {
		t.Fatal(err)
	}
	_, _, read, err := store.CanonicalizeForSummaryAt("f-short")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateSummaryAtRead("f-short", "We talked", "", SummaryCompleted, "default", "{}", "", read); err != nil {
		t.Fatal(err)
	}
	return store
}

// TestABackfillLeavesASummaryBeingMadeNow fails if GetSessionsForBackfill
// takes a session whose summary is running: in this run of the app that
// summary is being made now (one the last run left running is pending again
// from the start, RecoverInterruptedSummaries), and POST
// /api/sessions/batch-backfill during the start's backlog summarized the
// same session twice. It takes a pending, failed or completed empty summary
// no summarizer made, and leaves one a summarizer made empty.
func TestABackfillLeavesASummaryBeingMadeNow(t *testing.T) {
	runParallel(t)
	store := backfillStates(t)
	got, err := store.GetSessionsForBackfill()
	if want := []string{"a-pending", "c-failed", "e-empty"}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("GetSessionsForBackfill = %v, %v; want %v", got, err, want)
	}
}

// TestASummaryTheLastRunLeftRunningIsTakenAtTheStart fails if a summary the
// last run of the app left running (it stopped during it) is not pending
// again after RecoverInterruptedSummaries, which the start runs before any
// summary, or is then not in the start's backlog (GetSessionsForBackfill):
// the start finishes it. It returns the sessions it recovered, and keeps
// every other summary state.
func TestASummaryTheLastRunLeftRunningIsTakenAtTheStart(t *testing.T) {
	runParallel(t)
	store := backfillStates(t)
	recovered, err := store.RecoverInterruptedSummaries()
	if err != nil || !slices.Equal(recovered, []string{"b-running"}) {
		t.Fatalf("RecoverInterruptedSummaries = %v, %v; want [b-running]", recovered, err)
	}
	for id, want := range map[string]string{"a-pending": SummaryPending, "b-running": SummaryPending, "c-failed": SummaryFailed, "d-completed": SummaryCompleted, "e-empty": SummaryCompleted, "f-short": SummaryCompleted} {
		if sess, err := store.GetSession(id); err != nil || sess.SummaryStatus != want {
			t.Errorf("session %s: summary status %q, %v; want %q", id, sess.SummaryStatus, err, want)
		}
	}
	got, err := store.GetSessionsForBackfill()
	if want := []string{"a-pending", "b-running", "c-failed", "e-empty"}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("GetSessionsForBackfill after the recovery = %v, %v; want %v", got, err, want)
	}
}

// TestABackfillStartsOnlyASummaryItCanTake fails if StartBackfillSummaryLegacy
// starts a summary that is running (another run makes it now), completed
// with text (made since the backlog listed it) or completed empty by a
// summarizer, or refuses a pending, failed or completed empty one no
// summarizer made. A backlog starts each session only through it, so two
// backlogs listing the same session make its summary once.
func TestABackfillStartsOnlyASummaryItCanTake(t *testing.T) {
	runParallel(t)
	store := backfillStates(t)
	for id, takes := range map[string]bool{"a-pending": true, "b-running": false, "c-failed": true, "d-completed": false, "e-empty": true, "f-short": false} {
		_, err := store.StartBackfillSummaryLegacy(id)
		switch {
		case takes && err != nil:
			t.Errorf("StartBackfillSummaryLegacy(%s) = %v; want the summary started", id, err)
		case !takes && !errors.Is(err, sql.ErrNoRows):
			t.Errorf("StartBackfillSummaryLegacy(%s) = %v; want %v, the summary left as it is", id, err, sql.ErrNoRows)
		}
		if takes {
			if sess, _ := store.GetSession(id); sess.SummaryStatus != SummaryRunning {
				t.Errorf("session %s: summary status %q after the start; want %q", id, sess.SummaryStatus, SummaryRunning)
			}
			if _, err := store.StartBackfillSummaryLegacy(id); !errors.Is(err, sql.ErrNoRows) {
				t.Errorf("a second StartBackfillSummaryLegacy(%s) = %v; want %v: the first one makes it now", id, err, sql.ErrNoRows)
			}
		}
	}
	if sess, _ := store.GetSession("d-completed"); sess.SummaryStatus != SummaryCompleted || sess.Summary != "They talked." {
		t.Errorf("the completed session reads %q (%s) after a refused start; want its summary as it was", sess.Summary, sess.SummaryStatus)
	}
}

// TestAnEmptySummaryFromBeforeSummarizedRevisionsWereKeptIsTakenOnce fails if
// a database whose sessions have no summarized_revision column does not gain
// it at open with each completed empty summary owed (no stored field tells
// one a summarizer made from one stored while summaries were off), or if such
// a summary is still owed once a summarizer has made it again.
func TestAnEmptySummaryFromBeforeSummarizedRevisionsWereKeptIsTakenOnce(t *testing.T) {
	runParallel(t)
	path := filepath.Join(t.TempDir(), "revisions.db")
	store, err := openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	if err := store.CreateSession("short", at); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendSegment("short", transcribe.Segment{Text: "We talked.", StartTime: 0, EndTime: 1, Timestamp: at}); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("short", at.Add(time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	summarizeEmpty := func() {
		t.Helper()
		if _, err := store.StartBackfillSummaryLegacy("short"); err != nil {
			t.Fatal(err)
		}
		_, _, read, err := store.CanonicalizeForSummaryAt("short")
		if err != nil {
			t.Fatal(err)
		}
		if err := store.UpdateSummaryAtRead("short", "We talked", "", SummaryCompleted, "default", "{}", "", read); err != nil {
			t.Fatal(err)
		}
	}
	summarizeEmpty()
	if _, err := store.DB().Exec(`ALTER TABLE sessions DROP COLUMN summarized_revision`); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if store, err = openTestStore(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if got, err := store.GetSessionsForBackfill(); err != nil || !slices.Equal(got, []string{"short"}) {
		t.Fatalf("the backlog after the column was added = %v, %v; want [short]", got, err)
	}
	summarizeEmpty()
	if got, err := store.GetSessionsForBackfill(); err != nil || len(got) != 0 {
		t.Fatalf("the backlog once a summarizer made the summary again = %v, %v; want none", got, err)
	}
}

// TestAnEmptyTranscriptCompletedWhileSummariesWereOffIsFinishedOnce fails if
// the summary of a session with no words, completed while summaries were off,
// cannot be completed by a summarizer's empty run (StartEmptySummaryAtGeneration
// refuses it), so every backlog lists it again, or if it is still listed
// once that run completed it.
func TestAnEmptyTranscriptCompletedWhileSummariesWereOffIsFinishedOnce(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	at := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	if err := store.CreateSession("silent", at); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("silent", at.Add(time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StartEmptySummary("silent"); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteWithoutSummarizerAtGeneration("silent", 0); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetSessionsForBackfill(); err != nil || !slices.Equal(got, []string{"silent"}) {
		t.Fatalf("the backlog with the summary completed while summaries were off = %v, %v; want [silent]", got, err)
	}
	if _, err := store.StartEmptySummaryAtGeneration("silent", 0); err != nil {
		t.Fatalf("a summarizer's empty run of it: %v; want it started", err)
	}
	_, _, read, err := store.CanonicalizeForSummaryAt("silent")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateSummaryAtRead("silent", "", "", SummaryCompleted, "", "{}", "", read); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetSessionsForBackfill(); err != nil || len(got) != 0 {
		t.Fatalf("the backlog once a summarizer completed it = %v, %v; want none", got, err)
	}
	if _, err := store.StartEmptySummaryAtGeneration("silent", 0); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("a second empty run of it: %v; want %v, the completion it has kept", err, sql.ErrNoRows)
	}
}
