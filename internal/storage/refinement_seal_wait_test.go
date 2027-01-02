package storage

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// startAttempt starts an attempt at session id's refinement on a unit that
// refines recordings (StartRefinement with OwesRefinement), as an end, a
// person's Retry or RefineSession does before the attempt waits for the
// session's lines to be sealed: the start's own statement marks the session
// held (seal_wait, or restoring when its recording must come back first).
func startAttempt(t *testing.T, store *SQLiteStore, id string) RefinementClaim {
	t.Helper()
	claim, err := store.StartRefinement(id, OwesRefinement)
	if err != nil {
		t.Fatalf("StartRefinement(%s): %v", id, err)
	}
	return claim
}

// TestARefinementAStopFoundWaitingForSealedLinesIsOwedOneRetry fails if a
// refinement that a stop found waiting, before it started, for the meeting's
// lines to be sealed (session.Manager.SetSessionSealedHook) is not owed the
// next start's automatic retry, or is owed it more than once. Such a
// refinement never ran, so nothing marked it running, and recovery once
// retried only running ones: it stayed pending, and no start ran it. The
// attempt's start marks it (seal_wait) in its own statement.
func TestARefinementAStopFoundWaitingForSealedLinesIsOwedOneRetry(t *testing.T) {
	runParallel(t)
	path := filepath.Join(t.TempDir(), "sealwait.db")
	store := newStoreAt(t, path)
	endedWith(t, store, "20261120080131", "/audio/a.mp3", RefinementPending)
	startAttempt(t, store, "20261120080131")
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store = newStoreAt(t, path)
	recoverRefinements(t, store) // the start after the stop
	expectResumes(t, store, "after a stop during the wait", []string{"20261120080131"}, nil)
	expectAudio(t, store, "20261120080131", "/audio/a.mp3", "", RefinementFailed)
	retry, ok := resumeClaim(t, store, "20261120080131")
	if !ok {
		t.Fatal("the automatic retry of a refinement a stop found waiting for its sealed lines was not claimed")
	}
	retry, claimed, err := store.ClaimRefinement(retry, "/audio/a.mp3")
	if err != nil || !claimed {
		t.Fatalf("the retry's ClaimRefinement: claimed=%t, %v", claimed, err)
	}
	if _, _, err := store.PublishRefinement(retry, "", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishRefinementResume(retry); err != nil {
		t.Fatal(err)
	}
	recoverRefinements(t, store) // the start after that
	expectResumes(t, store, "once the retry completed", nil, nil)
	expectAudio(t, store, "20261120080131", "/audio/a.mp3", "", RefinementCompleted)
}

// TestAPendingRefinementWithNoSealWaitIsNotRetried fails if the start retries
// a refinement that is merely pending: one with nothing to refine it, or
// whose end has not started it yet, was never cut off by a stop. Only the
// mark an attempt's start writes (seal_wait) makes a pending refinement owed
// a retry.
func TestAPendingRefinementWithNoSealWaitIsNotRetried(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	endedWith(t, store, "20261120080131", "/audio/a.mp3", RefinementPending)
	endedWith(t, store, "20261120081500", "/audio/b.mp3", RefinementPending)
	startAttempt(t, store, "20261120081500")
	recoverRefinements(t, store)
	expectResumes(t, store, "after a stop", []string{"20261120081500"}, nil)
	expectAudio(t, store, "20261120080131", "/audio/a.mp3", "", RefinementPending)
	if claimResume(t, store, "20261120080131") {
		t.Fatal("the start claimed an automatic retry of a refinement that is merely pending")
	}
}

// TestTheRefinementsClaimClearsItsSealWait fails if a refinement that waited
// for its sealed lines, then started and completed, is retried by the next
// start: the attempt's claim (ClaimRefinement) clears the mark its start
// wrote, in its own statement. It also fails if the start's own automatic
// retry, whose wait a stop cut off, is owed another: its start's mark
// (attempted) holds the session through its wait, so that refinement is
// exhausted, as when a stop cuts the retry off while it runs, and only a
// person's Retry runs it.
func TestTheRefinementsClaimClearsItsSealWait(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	endedWith(t, store, "20261120080131", "/audio/a.mp3", RefinementPending)
	attempt := startAttempt(t, store, "20261120080131")
	// The lines are sealed: the refinement claims the recording and
	// completes.
	attempt, claimed, err := store.ClaimRefinement(attempt, "/audio/a.mp3")
	if err != nil || !claimed {
		t.Fatalf("ClaimRefinement: claimed=%t, %v", claimed, err)
	}
	if got := rowForTest(t, store, "20261120080131", "refinement_resume"); got != "" {
		t.Fatalf("after the claim the mark is %q, want none", got)
	}
	if _, _, err := store.PublishRefinement(attempt, "", "", nil, nil); err != nil {
		t.Fatal(err)
	}

	// The start's automatic retry of another session is claimed, and a stop
	// cuts off its wait for the sealed lines.
	endedWith(t, store, "20261120081500", "/audio/b.mp3", RefinementRunning)
	recoverRefinements(t, store)
	if !claimResume(t, store, "20261120081500") {
		t.Fatal("control: the automatic retry was not claimed")
	}

	recoverRefinements(t, store)
	expectResumes(t, store, "after a stop", nil, []string{"20261120081500"})
	expectAudio(t, store, "20261120080131", "/audio/a.mp3", "", RefinementCompleted)
}

// TestAnAutomaticRetryCutOffAfterItsRestoreIsExhausted fails if the start's
// automatic retry of a refinement whose recording GC took, cut off by a stop
// after it restored the recording and before the refinement started (while
// it waited for the sealed lines), is left with nothing owed and no warning:
// no start lists a pending refinement, and the page offers no Retry for one.
// The retry's restore, under its claim, makes the refinement pending and
// keeps the retry's own mark (RestoreAudioForRefinement: attempted), and GC
// may take the restored recording again while the retry waits (no_audio:
// this is a row from before GC held an attempt's recording).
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
			retry, ok := resumeClaim(t, store, "20261120080131")
			if !ok {
				t.Fatal("control: the automatic retry was not claimed")
			}
			removed, err := store.GetSession("20261120080131")
			if err != nil {
				t.Fatal(err)
			}
			if restored, err := store.RestoreAudioForRefinement(retry, removed.AudioPath, "/audio/a.mp3"); err != nil || !restored {
				t.Fatalf("the retry's restore: restored=%t, %v", restored, err)
			}
			expectAudio(t, store, "20261120080131", "/audio/a.mp3", "", RefinementPending)
			// The retry waits for the sealed lines; a stop cuts it off.
			if got := rowForTest(t, store, "20261120080131", "refinement_resume"); got != refinementResumeAttempted {
				t.Fatalf("during the retry's wait the mark is %q, want attempted", got)
			}
			if tc.takenAgain {
				gcRemovedHeldForTest(t, store, "20261120080131", "/audio/a.mp3", "", false)
			}

			recoverRefinements(t, store)
			expectResumes(t, store, "after a stop during the retry's wait", nil, []string{"20261120080131"})
			if got, err := store.GetSession("20261120080131"); err != nil || got.RefinementStatus != tc.want {
				t.Fatalf("after the stop the refinement is %q (%v), want %q", got.RefinementStatus, err, tc.want)
			}
		})
	}
}

// TestAPersonsRetryThatAStopFoundWaitingIsOwedOneRetry fails if a person's
// Retry of a refinement the store owed an automatic retry, or whose automatic
// retry a stop cut off, is left pending with nothing owed when a stop comes
// while it waits for the sealed lines. The Retry's start marks the session
// (StartRefinement: restoring, while its recording GC took comes back), and
// its restore makes the refinement pending and its mark seal_wait
// (RestoreAudioForRefinement); the page offers no Retry for a pending
// refinement, and no start retries one unmarked. The start's mark replaces
// the owed or exhausted retry: while the Retry waits the start cannot claim
// the owed retry (two refinements of one session), and after the stop the
// refinement is owed one automatic retry. A third session, owed a retry with
// its recording still on the unit (failed, so the start could claim it),
// shows the start cannot claim the owed retry while the person's Retry of it
// waits. A fourth, whose automatic retry a stop cut off with its recording
// still on the unit, holds the start to replacing an exhausted retry: no
// restore runs for it, so nothing but the start writes the mark in the
// exhausted record's place.
func TestAPersonsRetryThatAStopFoundWaitingIsOwedOneRetry(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	const owed, exhausted, kept, spent = "20261120081500", "20261120083000", "20261120084500", "20261120090000"
	endedAndSynced(t, store, owed, "/audio/b.mp3", RefinementRunning)
	endedAndSynced(t, store, exhausted, "/audio/c.mp3", RefinementRunning)
	endedWith(t, store, kept, "/audio/d.mp3", RefinementRunning)
	endedWith(t, store, spent, "/audio/e.mp3", RefinementRunning)
	recoverRefinements(t, store)
	for _, id := range []string{exhausted, spent} {
		if !claimResume(t, store, id) {
			t.Fatalf("control: the automatic retry of %s was not claimed", id)
		}
	}
	recoverRefinements(t, store) // a stop cut those retries off
	expectResumes(t, store, "control: before the Retries", []string{owed, kept}, []string{exhausted, spent})
	for id, path := range map[string]string{owed: "/audio/b.mp3", exhausted: "/audio/c.mp3"} {
		if _, changed, err := store.MarkAudioRemoved(id, path, "", false, time.Now()); err != nil || !changed {
			t.Fatalf("GC's mark of %s: changed=%t, %v", id, changed, err)
		}
		removed, err := store.GetSession(id)
		if err != nil {
			t.Fatal(err)
		}
		press := startAttempt(t, store, id)
		if restored, err := store.RestoreAudioForRefinement(press, removed.AudioPath, path); err != nil || !restored {
			t.Fatalf("the Retry's restore of %s: restored=%t, %v", id, restored, err)
		}
		// The Retry waits for the sealed lines; a stop cuts it off.
	}
	for _, id := range []string{kept, spent} {
		startAttempt(t, store, id) // its recording is here: the Retry waits at once
	}
	for _, id := range []string{kept, owed} {
		if claimResume(t, store, id) {
			t.Fatalf("the start claimed the owed automatic retry of %s while a person's Retry of it waited", id)
		}
	}

	recoverRefinements(t, store)
	expectResumes(t, store, "after a stop during the Retries' waits", []string{owed, exhausted, kept, spent}, nil)
	expectAudio(t, store, owed, "/audio/b.mp3", "", RefinementFailed)
	expectAudio(t, store, exhausted, "/audio/c.mp3", "", RefinementFailed)
	expectAudio(t, store, kept, "/audio/d.mp3", "", RefinementFailed)
	expectAudio(t, store, spent, "/audio/e.mp3", "", RefinementFailed)
	for _, id := range []string{owed, exhausted, kept, spent} {
		if !claimResume(t, store, id) {
			t.Fatalf("the automatic retry of %s, owed after the stop, was not claimed", id)
		}
	}
}

// TestAStartMarksNeitherAMergedNorATestSession fails if an attempt's start
// (StartRefinement), whose statement writes the seal_wait mark, marks a
// session that was merged into another, or a test session, or does not mark
// an ordinary ended one (the control). The merge refines a merged session's
// recording, and a test session is never refined (CreateTestSession): the
// next start would make either's refinement failed and owe it a retry that
// cannot run. It breaks if the start's UPDATE loses its condition on the
// session's status or on test_session.
func TestAStartMarksNeitherAMergedNorATestSession(t *testing.T) {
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
		_, err := store.StartRefinement(id, OwesRefinement)
		if refused := errors.Is(err, ErrRefinementNotOwed); refused != (want == "") || (err != nil && !refused) {
			t.Errorf("StartRefinement(%s) = %v; want refused (ErrRefinementNotOwed) %t", id, err, want == "")
		}
		if got := rowForTest(t, store, id, "refinement_resume"); got != want {
			t.Errorf("after StartRefinement(%s) refinement_resume is %q, want %q", id, got, want)
		}
	}
}
