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
// GC's write; the start's recovery reads the row. The session a merge makes
// of one is owed a retry of its own: the merge left its refinement pending
// and marked it (MergeSessions with OwesRefinement). The controls: a marked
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
		// alsoOwed are the other sessions the next start owes a retry: the
		// session a merge made of this one, whose own refinement the merge
		// left pending and marked (MergeSessions with OwesRefinement).
		alsoOwed []string
	}{
		{name: "ordinary (control)", owed: true},
		{name: "merged into another", alsoOwed: []string{"20261120080132"}, then: func(t *testing.T, store *SQLiteStore) {
			started := time.Date(2026, 11, 6, 14, 0, 0, 0, time.UTC)
			if err := store.MergeSessions("20261120080132", []string{id}, started, started.Add(time.Minute), OwesRefinement); err != nil {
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
				expectResumes(t, store, "after the next start", append([]string{id}, tc.alsoOwed...), nil)
				if after.RefinementStatus != RefinementFailed {
					t.Fatalf("after the next start the owed refinement is %q, want %q", after.RefinementStatus, RefinementFailed)
				}
				return
			}
			expectResumes(t, store, "after the next start", tc.alsoOwed, nil)
			if after.RefinementStatus != before.RefinementStatus {
				t.Fatalf("the next start made the refinement %q, from %q: its session is not refined again", after.RefinementStatus, before.RefinementStatus)
			}
			if got := refinementResume(t, store, id); got == refinementResumePending {
				t.Fatalf("the next start owes the refinement a retry (%q)", got)
			}
		})
	}
}

// TestAKeptRecordingMarksOnlyTheRefinementItMakesPending fails if the write
// that gives a session which ended with no recording the one saved from its
// kept raw recording (RecordKeptRecording with OwesRefinement, as the
// caller gives on a unit that refines a recording) does not mark the
// refinement it makes pending, or marks a row it must not: a test session,
// which nothing refines, or one whose automatic retry is under way, whose
// record that write must not replace. The control, an ordinary session, is
// marked and owed one automatic retry at the next start; neither of the
// others is.
func TestAKeptRecordingMarksOnlyTheRefinementItMakesPending(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	started := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	const ordinary, test, retried = "20261120080131", "20261120081500", "20261120083000"
	for _, id := range []string{ordinary, retried} {
		if err := store.CreateSession(id, started); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.CreateTestSession(test, started); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{ordinary, test, retried} {
		if err := store.EndSession(id, started.Add(time.Minute), "", "", OwesRefinement); err != nil {
			t.Fatalf("EndSession(%s): %v", id, err)
		}
	}
	// As the start's automatic retry of that session's refinement left it.
	if _, err := store.db.Exec(`UPDATE sessions SET refinement_resume = ? WHERE id = ?`, refinementResumeAttempted, retried); err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{ordinary, test, retried} {
		recorded, err := store.RecordKeptRecording(id, "/audio/"+id+".mp3", nil, OwesRefinement)
		if err != nil || !recorded {
			t.Fatalf("RecordKeptRecording(%s) = %t, %v; want the recording recorded", id, recorded, err)
		}
	}

	for id, want := range map[string]string{ordinary: refinementResumeSealWait, test: "", retried: refinementResumeAttempted} {
		if got := refinementResume(t, store, id); got != want {
			t.Errorf("after the recording kept for it, session %s has refinement_resume %q, want %q", id, got, want)
		}
	}
	recoverRefinements(t, store) // the next start
	// The session whose automatic retry was under way is exhausted, as a
	// retry a stop cut off always is; the test session is left pending,
	// which on a test session nothing runs or retries.
	expectResumes(t, store, "after the next start", []string{ordinary}, []string{retried})
	expectAudio(t, store, ordinary, "/audio/"+ordinary+".mp3", "", RefinementFailed)
	expectAudio(t, store, test, "/audio/"+test+".mp3", "", RefinementPending)
}

// TestAMergeMarksTheRefinementItMakesPending fails if the write that gives a
// merged session the sources' recordings does not mark the refinement it
// makes pending (MergeSessions with OwesRefinement, as the caller gives on
// a unit that refines a recording), or marks one where the merge leaves no
// refinement to run: sources with no recording leave the merged session
// no_audio. The sources, merged away, are refined no more, and the next
// start owes them nothing, whatever their own marks say.
func TestAMergeMarksTheRefinementItMakesPending(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	started := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	const recorded, unrecorded = "20261120090000", "20261120091500"
	endedWith(t, store, "20261120080131", "/audio/a.mp3", RefinementPending)
	markSealWait(t, store, "20261120080131")
	endedWith(t, store, "20261120081500", "", RefinementNoAudio)
	endedWith(t, store, "20261120083000", "", RefinementNoAudio)
	if err := store.MergeSessions(recorded, []string{"20261120080131", "20261120081500"}, started, started.Add(time.Hour), OwesRefinement); err != nil {
		t.Fatalf("MergeSessions: %v", err)
	}
	if err := store.MergeSessions(unrecorded, []string{"20261120083000"}, started, started.Add(time.Hour), OwesRefinement); err != nil {
		t.Fatalf("MergeSessions of a source with no recording: %v", err)
	}

	for id, want := range map[string]string{recorded: refinementResumeSealWait, unrecorded: ""} {
		if got := refinementResume(t, store, id); got != want {
			t.Errorf("after the merge session %s has refinement_resume %q, want %q", id, got, want)
		}
	}
	expectAudio(t, store, unrecorded, "", "", RefinementNoAudio)

	recoverRefinements(t, store) // the next start
	expectResumes(t, store, "after the next start", []string{recorded}, nil)
	expectAudio(t, store, recorded, "/audio/a.mp3", "", RefinementFailed)
}

// TestARestoreForARetryMarksOnlyARefinementItMakesPending fails if the write
// that records the recordings restored for a retry
// (RestoreAudioForRefinement) does not mark the refinement it makes pending,
// or marks a row it must not: a refinement a merge claimed before the
// restore, which is running and which the next start's recovery retries on
// its own; a session whose automatic retry is under way, whose record it
// must not replace; or a test session, which nothing refines.
func TestARestoreForARetryMarksOnlyARefinementItMakesPending(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	const failed, running, retried, test = "20261120080131", "20261120081500", "20261120083000", "20261120084500"
	endedAndSynced(t, store, failed, "/audio/a.mp3", RefinementFailed)
	endedAndSynced(t, store, running, "/audio/b.mp3", RefinementRunning)
	endedAndSynced(t, store, retried, "/audio/c.mp3", RefinementRunning)
	started := time.Date(2026, 11, 20, 8, 45, 0, 0, time.UTC)
	if err := store.CreateTestSession(test, started); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession(test, started.Add(time.Minute), "/audio/d.wav", ""); err != nil {
		t.Fatal(err)
	}
	recoverRefinements(t, store) // a stop cut both running refinements off
	if !claimResume(t, store, retried) {
		t.Fatal("control: the automatic retry was not claimed")
	}
	if _, claimed, err := store.ClaimRefinement(running, "/audio/b.mp3"); err != nil || !claimed {
		t.Fatalf("control: the merge's claim before its restore: claimed=%t, %v", claimed, err)
	}

	for id, path := range map[string]string{failed: "/audio/a.mp3", running: "/audio/b.mp3", retried: "/audio/c.mp3", test: "/audio/d.wav"} {
		restored, err := store.RestoreAudioForRefinement(id, path, path+".restored", OwesRefinement)
		if err != nil || !restored {
			t.Fatalf("RestoreAudioForRefinement(%s) = %t, %v; want the recordings recorded", id, restored, err)
		}
	}

	for id, want := range map[string]string{failed: refinementResumeSealWait, running: "", retried: refinementResumeAttempted, test: ""} {
		if got := refinementResume(t, store, id); got != want {
			t.Errorf("after the restore session %s has refinement_resume %q, want %q", id, got, want)
		}
	}
	expectAudio(t, store, running, "/audio/b.mp3.restored", "", RefinementRunning)
}

// TestARestoreForARetryOwesARefinementOnlyWhenTheUnitRefines fails if the
// write that records the recordings restored for a person's Retry owes the
// refinement to the next start on a unit that refines no recording, or owes
// nothing on one that does. The Retry route gives the option its own unit
// answers (cmd/ghost-wispr, segmentDeleteRunner.refines,
// session.Manager.RefinesRecordings). Where nothing refines, the write must
// leave the row as it found it but for the recording: made pending, the
// refinement would read as one under way that nothing runs, the page would
// offer no Retry for it (web/src/components/SessionCard.svelte) and its
// delete note would say the conversation is still being refined
// (web/src/components/AudioPlayer.svelte); marked as well, the next start
// would make it failed with a Retry that unit can never run.
func TestARestoreForARetryOwesARefinementOnlyWhenTheUnitRefines(t *testing.T) {
	for _, tc := range []struct {
		name    string
		refines bool
	}{
		{name: "the unit refines recordings", refines: true},
		{name: "no batch transcription"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runParallel(t)
			store := newTestSQLiteStore(t)
			const id = "20261120080131"
			endedAndSynced(t, store, id, "/audio/a.mp3", RefinementFailed)
			var opts []EndOption
			if tc.refines {
				opts = append(opts, OwesRefinement)
			}

			restored, err := store.RestoreAudioForRefinement(id, "/audio/a.mp3", "/audio/a-restored.mp3", opts...)
			if err != nil || !restored {
				t.Fatalf("RestoreAudioForRefinement = %t, %v; want the recordings recorded", restored, err)
			}

			want, status := "", RefinementFailed
			var owed []string
			if tc.refines {
				want, status, owed = refinementResumeSealWait, RefinementPending, []string{id}
			}
			if got := refinementResume(t, store, id); got != want {
				t.Errorf("after the recordings restored for a Retry on a unit that refines recordings %t, session %s has refinement_resume %q; want %q", tc.refines, id, got, want)
			}
			session, err := store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			if session.RefinementStatus != status {
				t.Errorf("after the recordings restored for a Retry on a unit that refines recordings %t, the refinement of %s is %q; want %q", tc.refines, id, session.RefinementStatus, status)
			}
			if !tc.refines && !retryOffered(session.RefinementStatus) {
				t.Errorf("after the Retry's restore on a unit that refines no recording the refinement is %q, which the page offers no Retry for: the person has lost the button the restore was pressed from", session.RefinementStatus)
			}
			recoverRefinements(t, store) // the next start
			expectResumes(t, store, "after the next start", owed, nil)
			after, err := store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.refines && !retryOffered(after.RefinementStatus) {
				t.Errorf("after the next start the refinement of %s is %q on a unit that refines no recording, which the page offers no Retry for", id, after.RefinementStatus)
			}
		})
	}
}

// retryOffered reports whether the page offers a Retry for a refinement in
// status (web/src/components/SessionCard.svelte): failed, and no_audio
// whose recording can be restored. It offers none for pending, which reads
// as a refinement under way.
func retryOffered(status string) bool {
	return status == RefinementFailed || status == RefinementNoAudio
}

// TestARefusedClaimKeepsARetryTheSessionMayStillTake fails if the start's
// claim of an owed automatic retry (ClaimRefinementResume), which it refuses
// while the refinement is pending or running, also drops the record of that
// retry: pending, the refinement would be left not running and not marked,
// which no start runs and the page offers no Retry for, and the record is
// the only sign it is owed. The control, a session that can never take the
// retry (merged into another), owes it no more.
func TestARefusedClaimKeepsARetryTheSessionMayStillTake(t *testing.T) {
	const id = "20261120080131"
	for _, tc := range []struct {
		name string
		then func(*testing.T, *SQLiteStore)
		want string
	}{
		{name: "pending (an earlier build's write left it so)", want: refinementResumePending, then: func(t *testing.T, store *SQLiteStore) {
			if _, err := store.db.Exec(`UPDATE sessions SET refinement_status = ? WHERE id = ?`, RefinementPending, id); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "running: a person's Retry claimed it first", want: refinementResumePending, then: func(t *testing.T, store *SQLiteStore) {
			if _, err := store.db.Exec(`UPDATE sessions SET refinement_status = ? WHERE id = ?`, RefinementRunning, id); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "merged into another (control)", want: "", then: func(t *testing.T, store *SQLiteStore) {
			started := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
			if err := store.MergeSessions("20261120090000", []string{id}, started, started.Add(time.Minute), OwesRefinement); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runParallel(t)
			store := newTestSQLiteStore(t)
			endedWith(t, store, id, "/audio/a.mp3", RefinementRunning)
			recoverRefinements(t, store) // a stop cut the refinement off: one retry owed
			if got := refinementResume(t, store, id); got != refinementResumePending {
				t.Fatalf("control: after the stop the record of the owed retry is %q, want %q", got, refinementResumePending)
			}
			tc.then(t, store)

			if claimResume(t, store, id) {
				t.Fatal("control: the start claimed a retry the session cannot take")
			}
			if got := refinementResume(t, store, id); got != tc.want {
				t.Errorf("after the refused claim the record of the owed retry is %q, want %q", got, tc.want)
			}
		})
	}
}
