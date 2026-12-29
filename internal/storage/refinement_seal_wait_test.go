package storage

import (
	"path/filepath"
	"testing"
	"time"
)

func markSealWait(t *testing.T, store *SQLiteStore, id string) {
	t.Helper()
	if err := store.MarkRefinementSealWait(id); err != nil {
		t.Fatalf("MarkRefinementSealWait(%s): %v", id, err)
	}
}

// TestARefinementAStopFoundWaitingForSealedLinesIsOwedOneRetry fails if a
// refinement that a stop found waiting, before it started, for the meeting's
// lines to be sealed (session.Manager.SetSessionSealedHook) is not owed the
// next start's automatic retry, or is owed it more than once. Such a
// refinement never ran, so nothing marked it running, and recovery once
// retried only running ones: it stayed pending, and no start ran it.
func TestARefinementAStopFoundWaitingForSealedLinesIsOwedOneRetry(t *testing.T) {
	runParallel(t)
	path := filepath.Join(t.TempDir(), "sealwait.db")
	store := newStoreAt(t, path)
	endedWith(t, store, "20261120080131", "/audio/a.mp3", RefinementPending)
	markSealWait(t, store, "20261120080131")
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store = newStoreAt(t, path)
	recoverRefinements(t, store) // the start after the stop
	expectResumes(t, store, "after a stop during the wait", []string{"20261120080131"}, nil)
	expectAudio(t, store, "20261120080131", "/audio/a.mp3", "", RefinementFailed)
	if !claimResume(t, store, "20261120080131") {
		t.Fatal("the automatic retry of a refinement a stop found waiting for its sealed lines was not claimed")
	}
	if _, claimed, err := store.ClaimRefinement("20261120080131", "/audio/a.mp3"); err != nil || !claimed {
		t.Fatalf("the retry's ClaimRefinement: claimed=%t, %v", claimed, err)
	}
	if err := store.UpdateRefinementAtGeneration("20261120080131", "", RefinementCompleted, "", 0); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishRefinementResume("20261120080131"); err != nil {
		t.Fatal(err)
	}
	recoverRefinements(t, store) // the start after that
	expectResumes(t, store, "once the retry completed", nil, nil)
	expectAudio(t, store, "20261120080131", "/audio/a.mp3", "", RefinementCompleted)
}

// TestAPendingRefinementWithNoSealWaitIsNotRetried fails if the start retries
// a refinement that is merely pending: one with nothing to refine it, or
// whose end has not started it yet, was never cut off by a stop. Only the
// mark of a wait for sealed lines makes a pending refinement owed a retry.
func TestAPendingRefinementWithNoSealWaitIsNotRetried(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	endedWith(t, store, "20261120080131", "/audio/a.mp3", RefinementPending)
	endedWith(t, store, "20261120081500", "/audio/b.mp3", RefinementPending)
	markSealWait(t, store, "20261120081500")
	recoverRefinements(t, store)
	expectResumes(t, store, "after a stop", []string{"20261120081500"}, nil)
	expectAudio(t, store, "20261120080131", "/audio/a.mp3", "", RefinementPending)
	if claimResume(t, store, "20261120080131") {
		t.Fatal("the start claimed an automatic retry of a refinement that is merely pending")
	}
}

// TestTheRefinementsClaimClearsItsSealWait fails if a refinement that waited
// for its sealed lines, then started and completed, is retried by the next
// start: the refinement's claim (ClaimRefinement) clears the mark, as the
// wait's end does. It also fails if the mark replaces the start's own
// automatic retry, whose wait a stop cut off: that refinement is exhausted,
// as when a stop cuts the retry off while it runs, and only a person's Retry
// runs it.
func TestTheRefinementsClaimClearsItsSealWait(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	endedWith(t, store, "20261120080131", "/audio/a.mp3", RefinementPending)
	markSealWait(t, store, "20261120080131")
	// The lines are sealed: the refinement starts and completes.
	if _, claimed, err := store.ClaimRefinement("20261120080131", "/audio/a.mp3"); err != nil || !claimed {
		t.Fatalf("ClaimRefinement: claimed=%t, %v", claimed, err)
	}
	if err := store.UpdateRefinementAtGeneration("20261120080131", "", RefinementCompleted, "", 0); err != nil {
		t.Fatal(err)
	}

	// The start's automatic retry of another session is claimed, and a stop
	// cuts off its wait for the sealed lines.
	endedWith(t, store, "20261120081500", "/audio/b.mp3", RefinementRunning)
	recoverRefinements(t, store)
	if !claimResume(t, store, "20261120081500") {
		t.Fatal("control: the automatic retry was not claimed")
	}
	markSealWait(t, store, "20261120081500")

	recoverRefinements(t, store)
	expectResumes(t, store, "after a stop", nil, []string{"20261120081500"})
	expectAudio(t, store, "20261120080131", "/audio/a.mp3", "", RefinementCompleted)
}

// TestAnAutomaticRetryCutOffAfterItsRestoreIsExhausted fails if the start's
// automatic retry of a refinement whose recording GC took, cut off by a stop
// after it restored the recording and before the refinement started (while
// it waited for the sealed lines), is left with nothing owed and no warning:
// no start lists a pending refinement, and the page offers no Retry for one.
// The restore makes the refinement pending (RestoreAudioForRefinement), and
// GC may take the restored recording again while the retry waits (no_audio).
// The next start must find the cut-off retry as it finds one cut off while it
// ran: exhausted, for a person's Retry, with Retry's warning.
func TestAnAutomaticRetryCutOffAfterItsRestoreIsExhausted(t *testing.T) {
	for _, tc := range []struct {
		name       string
		takenAgain bool
		want       string
	}{
		{name: "pending after the restore", want: RefinementFailed},
		{name: "GC took the restored recording again", takenAgain: true, want: RefinementNoAudio},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runParallel(t)
			store := newTestSQLiteStore(t)
			endedAndSynced(t, store, "20261120080131", "/audio/a.mp3", RefinementRunning)
			recoverRefinements(t, store)
			if _, changed, err := store.MarkAudioRemoved("20261120080131", "/audio/a.mp3", "", false, time.Now()); err != nil || !changed {
				t.Fatalf("GC's mark: changed=%t, %v", changed, err)
			}
			if !claimResume(t, store, "20261120080131") {
				t.Fatal("control: the automatic retry was not claimed")
			}
			removed, err := store.GetSession("20261120080131")
			if err != nil {
				t.Fatal(err)
			}
			if restored, err := store.RestoreAudioForRefinement("20261120080131", removed.AudioPath, "/audio/a.mp3"); err != nil || !restored {
				t.Fatalf("the retry's restore: restored=%t, %v", restored, err)
			}
			expectAudio(t, store, "20261120080131", "/audio/a.mp3", "", RefinementPending)
			markSealWait(t, store, "20261120080131") // the retry's wait; a stop cuts it off
			if tc.takenAgain {
				if _, changed, err := store.MarkAudioRemoved("20261120080131", "/audio/a.mp3", "", false, time.Now()); err != nil || !changed {
					t.Fatalf("GC's second mark: changed=%t, %v", changed, err)
				}
			}

			recoverRefinements(t, store)
			expectResumes(t, store, "after a stop during the retry's wait", nil, []string{"20261120080131"})
			if got, err := store.GetSession("20261120080131"); err != nil || got.RefinementStatus != tc.want {
				t.Fatalf("after the stop the refinement is %q (%v), want %q", got.RefinementStatus, err, tc.want)
			}
		})
	}
}

// TestTheEndOfASealWaitClearsOnlyItsMark fails if a wait for the sealed lines
// that ended, with no refinement claimed after it (the recording or the
// session was gone), leaves the refinement owed a retry at the next start, or
// if the end of a wait changes a retry the store owes or records.
func TestTheEndOfASealWaitClearsOnlyItsMark(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	endedWith(t, store, "20261120080131", "/audio/a.mp3", RefinementPending)
	markSealWait(t, store, "20261120080131")
	if err := store.EndRefinementSealWait("20261120080131"); err != nil {
		t.Fatal(err)
	}

	// One owed a retry, and one whose retry was cut off; neither waits.
	endedWith(t, store, "20261120081500", "/audio/b.mp3", RefinementRunning)
	endedWith(t, store, "20261120083000", "/audio/c.mp3", RefinementRunning)
	recoverRefinements(t, store)
	if !claimResume(t, store, "20261120083000") {
		t.Fatal("control: the automatic retry was not claimed")
	}
	recoverRefinements(t, store) // a stop cut that retry off
	expectResumes(t, store, "control: before the ends", []string{"20261120081500"}, []string{"20261120083000"})
	for _, id := range []string{"20261120081500", "20261120083000"} {
		if err := store.EndRefinementSealWait(id); err != nil {
			t.Fatal(err)
		}
	}

	recoverRefinements(t, store)
	expectResumes(t, store, "after the ends", []string{"20261120081500"}, []string{"20261120083000"})
	expectAudio(t, store, "20261120080131", "/audio/a.mp3", "", RefinementPending)
}

// TestAPersonsRetryThatAStopFoundWaitingIsOwedOneRetry fails if a person's
// Retry of a refinement the store owed an automatic retry, or whose automatic
// retry a stop cut off, is left pending with nothing owed when a stop comes
// while it waits for the sealed lines. The Retry restored the recording GC
// took, which makes the refinement pending (RestoreAudioForRefinement); the
// page offers no Retry for a pending refinement, and no start retries one.
// The wait's mark replaces the owed or exhausted retry, as the Retry's claim
// would a moment later: while it waits the start cannot claim the owed retry
// (two refinements of one session), and after the stop the refinement is owed
// one automatic retry. A third session, owed a retry with its recording still
// on the unit (failed, so the start could claim it), shows the start cannot
// claim the owed retry while the person's Retry of it waits.
func TestAPersonsRetryThatAStopFoundWaitingIsOwedOneRetry(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	const owed, exhausted, kept = "20261120081500", "20261120083000", "20261120084500"
	endedAndSynced(t, store, owed, "/audio/b.mp3", RefinementRunning)
	endedAndSynced(t, store, exhausted, "/audio/c.mp3", RefinementRunning)
	endedWith(t, store, kept, "/audio/d.mp3", RefinementRunning)
	recoverRefinements(t, store)
	if !claimResume(t, store, exhausted) {
		t.Fatal("control: the automatic retry was not claimed")
	}
	recoverRefinements(t, store) // a stop cut that retry off
	expectResumes(t, store, "control: before the Retries", []string{owed, kept}, []string{exhausted})
	for id, path := range map[string]string{owed: "/audio/b.mp3", exhausted: "/audio/c.mp3"} {
		if _, changed, err := store.MarkAudioRemoved(id, path, "", false, time.Now()); err != nil || !changed {
			t.Fatalf("GC's mark of %s: changed=%t, %v", id, changed, err)
		}
		removed, err := store.GetSession(id)
		if err != nil {
			t.Fatal(err)
		}
		if restored, err := store.RestoreAudioForRefinement(id, removed.AudioPath, path); err != nil || !restored {
			t.Fatalf("the Retry's restore of %s: restored=%t, %v", id, restored, err)
		}
		markSealWait(t, store, id) // the Retry's wait; a stop cuts it off
	}
	markSealWait(t, store, kept) // its recording is here: the Retry waits at once
	for _, id := range []string{kept, owed} {
		if claimResume(t, store, id) {
			t.Fatalf("the start claimed the owed automatic retry of %s while a person's Retry of it waited", id)
		}
	}

	recoverRefinements(t, store)
	expectResumes(t, store, "after a stop during the Retries' waits", []string{owed, exhausted, kept}, nil)
	expectAudio(t, store, owed, "/audio/b.mp3", "", RefinementFailed)
	expectAudio(t, store, exhausted, "/audio/c.mp3", "", RefinementFailed)
	expectAudio(t, store, kept, "/audio/d.mp3", "", RefinementFailed)
	for _, id := range []string{owed, exhausted, kept} {
		if !claimResume(t, store, id) {
			t.Fatalf("the automatic retry of %s, owed after the stop, was not claimed", id)
		}
	}
}

// TestASealWaitMarksNeitherAMergedNorATestSession fails if
// MarkRefinementSealWait marks a session that was merged into another, or a
// test session, or does not mark an ordinary ended one (the control). The
// merge refines a merged session's recording, and a test session is never
// refined (CreateTestSession): the next start would make either's refinement
// failed and owe it a retry that cannot run. It breaks if the mark's UPDATE
// loses its condition on the merged status or on test_session.
func TestASealWaitMarksNeitherAMergedNorATestSession(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	const ordinary, merged, test = "20261120080131", "20261120081500", "20261120083000"
	endedWith(t, store, ordinary, "/audio/a.mp3", RefinementPending)
	endedWith(t, store, merged, "/audio/b.mp3", RefinementPending)
	started := time.Date(2026, 11, 6, 14, 0, 0, 0, time.UTC)
	if err := store.MergeSessions("20261120081501", []string{merged}, started, started.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateTestSession(test, started); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession(test, started.Add(time.Minute), "/audio/c.wav", ""); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{ordinary: refinementResumeSealWait, merged: "", test: ""} {
		markSealWait(t, store, id)
		var got string
		if err := store.db.QueryRow(`SELECT refinement_resume FROM sessions WHERE id = ?`, id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("after MarkRefinementSealWait(%s) refinement_resume is %q, want %q", id, got, want)
		}
	}
}
