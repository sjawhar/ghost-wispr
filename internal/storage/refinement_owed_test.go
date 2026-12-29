package storage

import (
	"testing"
	"time"
)

// refinementResume returns session id's refinement_resume.
func refinementResume(t *testing.T, store *SQLiteStore, id string) string {
	t.Helper()
	var resume string
	if err := store.db.QueryRow(`SELECT refinement_resume FROM sessions WHERE id = ?`, id).Scan(&resume); err != nil {
		t.Fatalf("read refinement_resume of %s: %v", id, err)
	}
	return resume
}

// TestAnEndThatOwesARefinementMarksItInItsOwnWrite fails if EndSession with
// OwesRefinement does not mark the session's refinement owed in its own write
// (refinement_resume seal_wait), so the next start owes it one automatic
// retry, or if EndSession marks one it should not: an end without the option
// (batch transcription off: the refinement reads pending for good, and the
// start would make it failed), a test session's, or one with no recording
// (no_audio).
func TestAnEndThatOwesARefinementMarksItInItsOwnWrite(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	const owed, notOwed, test, noAudio = "20261120080131", "20261120081500", "20261120083000", "20261120084500"
	started := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	for _, id := range []string{owed, notOwed, noAudio} {
		if err := store.CreateSession(id, started); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.CreateTestSession(test, started); err != nil {
		t.Fatal(err)
	}
	for _, end := range []struct {
		id, audio string
		opts      []EndOption
	}{
		{owed, "/audio/a.mp3", []EndOption{OwesRefinement}},
		{notOwed, "/audio/b.mp3", nil},
		{test, "/audio/c.wav", []EndOption{OwesRefinement}},
		{noAudio, "", []EndOption{OwesRefinement}},
	} {
		if err := store.EndSession(end.id, started.Add(time.Minute), end.audio, "", end.opts...); err != nil {
			t.Fatalf("EndSession(%s): %v", end.id, err)
		}
	}
	for id, want := range map[string]string{owed: refinementResumeSealWait, notOwed: "", test: "", noAudio: ""} {
		if got := refinementResume(t, store, id); got != want {
			t.Errorf("after its end session %s has refinement_resume %q, want %q", id, got, want)
		}
	}

	recoverRefinements(t, store) // the next start
	expectResumes(t, store, "after the next start", []string{owed}, nil)
	expectAudio(t, store, owed, "/audio/a.mp3", "", RefinementFailed)
	expectAudio(t, store, notOwed, "/audio/b.mp3", "", RefinementPending)
	expectAudio(t, store, noAudio, "", "", RefinementNoAudio)
}

// TestAClaimThatDoesNotClaimKeepsTheMark fails if ClaimRefinement clears the
// mark of a refinement owed (MarkRefinementSealWait, OwesRefinement) when it
// does not claim it: GC took part of the recording first, so the session
// names another audio path, and its refinement is still pending with a
// recording to refine. Cleared, it would be pending, not running and not
// marked, and no start would run it. The claim that does claim clears it, in
// its own statement (the control).
func TestAClaimThatDoesNotClaimKeepsTheMark(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	const id = "20261120080131"
	endedAndSynced(t, store, id, "/audio/a.mp3", RefinementPending)
	markSealWait(t, store, id)
	if _, changed, err := store.MarkAudioRemoved(id, "/audio/a.mp3", "/audio/a-part.mp3", true, time.Now()); err != nil || !changed {
		t.Fatalf("GC's mark: changed=%t, %v", changed, err)
	}
	if _, claimed, err := store.ClaimRefinement(id, "/audio/a.mp3"); err != nil || claimed {
		t.Fatalf("control: the claim of the recording GC took part of: claimed=%t, %v; want not claimed", claimed, err)
	}
	if got := refinementResume(t, store, id); got != refinementResumeSealWait {
		t.Fatalf("after a claim that did not claim, the refinement's mark is %q, want %q", got, refinementResumeSealWait)
	}
	if _, claimed, err := store.ClaimRefinement(id, "/audio/a-part.mp3"); err != nil || !claimed {
		t.Fatalf("control: the claim of what is left: claimed=%t, %v", claimed, err)
	}
	if got := refinementResume(t, store, id); got != "" {
		t.Fatalf("after the claim, the refinement's mark is %q, want none", got)
	}
}

// TestAMarkTheRowNoLongerBearsOutOwesNothing fails if the next start
// (RecoverStaleRefinements) makes failed, and owes a retry, a refinement
// marked owed (MarkRefinementSealWait, OwesRefinement) whose session was then
// merged into another, discarded, or lost its recording to GC: none of them
// is refined again, and failed would offer a Retry that cannot run, or replace
// the no_audio that keeps its own. Nothing clears the mark in the merge's or
// GC's write; the start's recovery reads the row. The controls: a marked
// ordinary session, and one GC removed only part of the recording of, stay
// owed. A discard clears the mark in its own write (DiscardSession).
func TestAMarkTheRowNoLongerBearsOutOwesNothing(t *testing.T) {
	const id = "20261120080131"
	removed := func(audioLeft bool) func(*testing.T, *SQLiteStore) {
		return func(t *testing.T, store *SQLiteStore) {
			left := ""
			if audioLeft {
				left = "/audio/a-part.mp3"
			}
			if _, changed, err := store.MarkAudioRemoved(id, "/audio/a.mp3", left, audioLeft, time.Now()); err != nil || !changed {
				t.Fatalf("GC's mark: changed=%t, %v", changed, err)
			}
		}
	}
	for _, tc := range []struct {
		name string
		then func(*testing.T, *SQLiteStore)
		owed bool // the next start owes the refinement a retry, and makes it failed
	}{
		{name: "ordinary (control)", owed: true},
		{name: "merged into another", then: func(t *testing.T, store *SQLiteStore) {
			started := time.Date(2026, 11, 6, 14, 0, 0, 0, time.UTC)
			if err := store.MergeSessions("20261120080132", []string{id}, started, started.Add(time.Minute)); err != nil {
				t.Fatalf("MergeSessions: %v", err)
			}
		}},
		{name: "recording removed", then: removed(false)},
		{name: "recording partly removed (control)", then: removed(true), owed: true},
		{name: "discarded", then: func(t *testing.T, store *SQLiteStore) {
			if err := store.DiscardSession(id); err != nil {
				t.Fatalf("DiscardSession: %v", err)
			}
			if got := refinementResume(t, store, id); got != "" {
				t.Errorf("a discarded session keeps the mark %q", got)
			}
		}},
		{name: "discarded, then marked", then: func(t *testing.T, store *SQLiteStore) {
			if err := store.DiscardSession(id); err != nil {
				t.Fatalf("DiscardSession: %v", err)
			}
			markSealWait(t, store, id)
			if got := refinementResume(t, store, id); got != refinementResumeSealWait {
				t.Fatalf("control: the discarded session's mark is %q, want %q", got, refinementResumeSealWait)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runParallel(t)
			store := newTestSQLiteStore(t)
			endedAndSynced(t, store, id, "/audio/a.mp3", RefinementPending)
			markSealWait(t, store, id)
			if tc.then != nil {
				tc.then(t, store)
			}
			before, err := store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}

			recoverRefinements(t, store) // the next start
			after, err := store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			if tc.owed {
				expectResumes(t, store, "after the next start", []string{id}, nil)
				if after.RefinementStatus != RefinementFailed {
					t.Fatalf("after the next start the owed refinement is %q, want %q", after.RefinementStatus, RefinementFailed)
				}
				return
			}
			expectResumes(t, store, "after the next start", nil, nil)
			if after.RefinementStatus != before.RefinementStatus {
				t.Fatalf("the next start made the refinement %q, from %q: its session is not refined again", after.RefinementStatus, before.RefinementStatus)
			}
			if got := refinementResume(t, store, id); got == refinementResumePending {
				t.Fatalf("the next start owes the refinement a retry (%q)", got)
			}
		})
	}
}
