package storage

import (
	"errors"
	"testing"
	"time"
)

// untimedSessionForTest is ended session id with recording audio and one
// untimed segment (the delete runner's revision-0 Delete text), whose id it
// returns.
func untimedSessionForTest(t *testing.T, store *SQLiteStore, id, audio string) int64 {
	t.Helper()
	started := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
	if err := store.CreateSession(id, started); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendSegment(id, transcribeSegment("a live line", 0, started)); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendSegment(id, transcribeSegment("an untimed line", 1, started)); err != nil {
		t.Fatal(err)
	}
	var seg int64
	if err := store.DB().QueryRow(`SELECT MAX(id) FROM segments WHERE session_id = ?`, id).Scan(&seg); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE segments SET untimed = 1, transcript_revision = 0 WHERE id = ?`, seg); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession(id, started.Add(time.Minute), audio, ""); err != nil {
		t.Fatal(err)
	}
	return seg
}

// failureOutcome reads the refinement outcome a failure writes: status,
// mark, reason and attempt.
const failureOutcome = "refinement_status || '|' || refinement_resume || '|' || refinement_error || '|' || refinement_attempt"

// TestAnUnclaimedAttemptsFailureAfterAnUntimedDeletionIsRecorded fails if an
// attempt that failed before it claimed the transcription (a claim the store
// failed, R9 N3) records nothing because a "Delete text" of an untimed
// segment moved the transcript generation after its start: the row would
// keep its seal_wait mark, pending, with no warning and nothing to run it
// until the next start.
func TestAnUnclaimedAttemptsFailureAfterAnUntimedDeletionIsRecorded(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	seg := untimedSessionForTest(t, store, "s", "s.mp3")
	claim, err := store.StartRefinement("s", OwesRefinement)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteRefinedSegmentText("s", seg, 0); err != nil {
		t.Fatal(err)
	}
	if got := rowForTest(t, store, "s", failureOutcome); got != "pending|seal_wait||1" {
		t.Fatalf("control: after the deletion the row is %q, want the attempt's mark", got)
	}
	if _, _, err := store.FailRefinement(claim, "its refinement could not be started: a store error"); err != nil {
		t.Fatalf("the unclaimed attempt's failure after the deletion = %v, want it recorded", err)
	}
	if got := rowForTest(t, store, "s", failureOutcome); got != "failed||its refinement could not be started: a store error|1" {
		t.Errorf("after the failure the row is %q, want failed with the attempt's reason and no mark", got)
	}
	ws, err := store.RefinementWarnings()
	if err != nil || len(ws) != 1 || ws[0].Session.ID != "s" {
		t.Errorf("RefinementWarnings = %+v, %v; want the session", ws, err)
	}
}

// TestAClaimedAutomaticRetrysFailureAfterAnUntimedDeletionKeepsTheDeletionsReason
// fails if an attempt that claimed the transcription before the deletion can
// still record its failure over the deletion's. The automatic retry keeps its
// attempted mark through its claim, so FailRefinement's status-or-mark
// condition matches its row after the deletion failed it: the generation is
// its only fence.
func TestAClaimedAutomaticRetrysFailureAfterAnUntimedDeletionKeepsTheDeletionsReason(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	seg := untimedSessionForTest(t, store, "s", "s.mp3")
	setRowForTest(t, store, "s", "refinement_status = 'failed', refinement_resume = 'pending', refinement_resume_generation = deletion_generation")
	claim, ok, err := store.ClaimRefinementResume("s")
	if err != nil || !ok {
		t.Fatalf("control: the automatic retry's start: %v, %v", ok, err)
	}
	running, claimed, err := store.ClaimRefinement(claim, "s.mp3")
	if err != nil || !claimed {
		t.Fatalf("control: the retry's claim: %v, %v", claimed, err)
	}
	if err := store.DeleteRefinedSegmentText("s", seg, 0); err != nil {
		t.Fatal(err)
	}
	const deleted = "failed|attempted|a segment deletion changed the text while it was refined|1"
	if got := rowForTest(t, store, "s", failureOutcome); got != deleted {
		t.Fatalf("control: after the deletion the row is %q, want %q", got, deleted)
	}
	if _, _, err := store.FailRefinement(running, "the retry's transcription failed"); !errors.Is(err, ErrSuperseded) {
		t.Errorf("the claimed attempt's failure after the deletion = %v, want ErrSuperseded", err)
	}
	if got := rowForTest(t, store, "s", failureOutcome); got != deleted {
		t.Errorf("after the claimed attempt's failure the row is %q, want the deletion's %q", got, deleted)
	}
}
