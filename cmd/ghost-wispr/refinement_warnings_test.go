package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"google.golang.org/api/googleapi"

	"github.com/sjawhar/ghost-wispr/internal/providererr"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// TestARefinementWarningQuotesNoProviderMessage fails if the warning
// GET /api/status reads from a session's row names a provider's own error
// rather than the error as it was reduced (providererr): a provider's
// message can quote a session's title or transcript. A Retry whose restore
// of the removed recording fails with Drive's error records that failure on
// the row (retryRefinement), and the warning quotes the stored reason.
func TestARefinementWarningQuotesNoProviderMessage(t *testing.T) {
	runParallel(t)
	const planted = "quokkaplantedroomword"
	drive := &googleapi.Error{Code: 400, Message: "Invalid value: 2026-11-20 " + planted, Errors: []googleapi.ErrorItem{{Reason: "badRequest", Message: planted}}}
	s := newRefinedSession(t, func(db *storage.SQLiteStore) session.Store { return db })
	if _, err := s.db.DB().Exec(`UPDATE sessions SET audio_removed_at = ? WHERE id = ?`, "2026-11-20T09:00:00Z", s.id); err != nil {
		t.Fatal(err)
	}
	runner := retryRunner(s.db, func() string { return s.dir }, func(context.Context, storage.Session) (deletionRecordingSet, error) {
		return deletionRecordingSet{}, fmt.Errorf("list the Drive folder: %w", providererr.From("drive", drive))
	}, s.manager.RefineSession, newWarningsRegistry())
	runner.background = s.manager
	if err := runner.retryRefinement(context.Background(), s.id); err == nil {
		t.Fatal("control: the Retry whose restore failed returned no error")
	}
	got := s.statusWarnings()
	t.Logf("warnings: %q", got)
	if len(got) != 1 || !strings.Contains(got[0], "drive answered HTTP 400 (badRequest)") {
		t.Fatalf("GET /api/status warns %q; want one warning that names Drive's reduced error", got)
	}
	if strings.Contains(got[0], planted) {
		t.Errorf("the warning %q quotes Drive's own message", got[0])
	}
}

// rowsOrError is a refinementWarningsStore that lists rows, or fails with
// err.
type rowsOrError struct {
	rows []storage.RefinementWarning
	err  error
}

func (s rowsOrError) RefinementWarnings() ([]storage.RefinementWarning, error) { return s.rows, s.err }

// TestAFailedReadOfTheRowsIsOneWarning fails if GET /api/status shows
// nothing when the rows of the failed refinements cannot be read: the page
// would read as if no refinement had failed. The control: rows that are read
// give their warnings.
func TestAFailedReadOfTheRowsIsOneWarning(t *testing.T) {
	failed := refinementWarnings(rowsOrError{err: errors.New("database is locked")}, t.TempDir())
	if want := []string{"The sessions whose refinement failed could not be read; the app's log says why."}; !slices.Equal(failed, want) {
		t.Errorf("a failed read of the rows warns %q; want %q", failed, want)
	}
	row := storage.RefinementWarning{Session: storage.Session{ID: "20261120080131", RefinementStatus: storage.RefinementFailed}}
	read := refinementWarnings(rowsOrError{rows: []storage.RefinementWarning{row}}, t.TempDir())
	if want := []string{"Session 20261120080131 is not refined: its refinement failed. It cannot be refined again: no recording is available on this unit or Drive."}; !slices.Equal(read, want) {
		t.Errorf("control: a row that is read warns %q; want %q", read, want)
	}
}

// TestAFailedRetryOfARefinedSessionWarnsFromItsRow fails if a Retry whose
// restore of the recording fails, on a session whose refinement completed
// before, shows no warning on GET /api/status, or loses it at a restart, or
// if a later refinement that publishes leaves it. The failure keeps the
// row completed, so the session keeps its earlier refinement as its
// canonical text, and it stores its reason, so the row warns that the Retry
// failed (the round-12 ruling inside D3, 2027-01-01).
func TestAFailedRetryOfARefinedSessionWarnsFromItsRow(t *testing.T) {
	runParallel(t)
	s := newRefinedSession(t, func(db *storage.SQLiteStore) session.Store { return db })
	if err := s.manager.RefineSession(context.Background(), s.id, s.audio, s.started); err != nil {
		t.Fatalf("control: the first refinement: %v", err)
	}
	// The recording was removed from this unit, and its Drive copy is
	// synced: a Retry restores it first, and may be pressed again.
	if _, err := s.db.DB().Exec(`UPDATE sessions SET audio_removed_at = ?, gdrive_folder_id = 'folder', sync_status = ? WHERE id = ?`, "2026-11-20T09:00:00Z", storage.SyncSynced, s.id); err != nil {
		t.Fatal(err)
	}
	runner := retryRunner(s.db, func() string { return s.dir }, func(context.Context, storage.Session) (deletionRecordingSet, error) {
		return deletionRecordingSet{}, errors.New("Drive listing timed out")
	}, s.manager.RefineSession, newWarningsRegistry())
	runner.background = s.manager
	if err := runner.retryRefinement(context.Background(), s.id); err == nil {
		t.Fatal("control: the Retry whose restore failed returned no error")
	}
	if status, transcript := s.refinement(t); status != storage.RefinementCompleted || transcript != supersededLine {
		t.Fatalf("control: the failed Retry left the refinement %q with %q; want it completed with its earlier %q", status, transcript, supersededLine)
	}
	want := []string{"Session " + s.id + " keeps its earlier refinement, but Retry refinement failed: restore recording for refinement: Drive listing timed out. Press Retry refinement."}
	if got := s.statusWarnings(); !slices.Equal(got, want) {
		t.Errorf("after the failed Retry GET /api/status warns %q; want %q", got, want)
	}

	// A restart: a new handle on the database, the start's recovery, and a
	// new registry.
	restarted := openTestStore(t, s.dbPath)
	recoverAtStart(restarted)
	if got := apiStatusWarnings(newWarningsRegistry(), newRefusedCuts(restarted), func() string { return s.dir })(); !slices.Equal(got, want) {
		t.Errorf("after a restart GET /api/status warns %q; want %q", got, want)
	}

	// A later refinement that publishes clears it.
	if err := s.manager.RefineSession(context.Background(), s.id, s.audio, s.started); err != nil {
		t.Fatalf("the later refinement: %v", err)
	}
	if got := s.statusWarnings(); len(got) != 0 {
		t.Errorf("after a later refinement published, GET /api/status warns %q; want nothing", got)
	}
}
