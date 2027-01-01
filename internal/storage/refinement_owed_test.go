package storage

import (
	"errors"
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
// mark of the attempt that holds the session (seal_wait, written by its
// start, StartRefinement) when it does not claim it: GC took part of the
// recording first (in a build before GC held an attempt's recording), so
// the session names another audio path, and its refinement is still
// pending with a recording to refine. Cleared, it would be pending, not
// running and not marked, and no start would run it. The claim that does
// claim clears it, in its own statement (the control).
func TestAClaimThatDoesNotClaimKeepsTheMark(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	const id = "20261120080131"
	endedAndSynced(t, store, id, "/audio/a.mp3", RefinementPending)
	attempt := startAttempt(t, store, id)
	gcRemovedHeldForTest(t, store, id, "/audio/a.mp3", "/audio/a-part.mp3", true)
	if _, claimed, err := store.ClaimRefinement(attempt, "/audio/a.mp3"); err != nil || claimed {
		t.Fatalf("control: the claim of the recording GC took part of: claimed=%t, %v; want not claimed", claimed, err)
	}
	if got := refinementResume(t, store, id); got != refinementResumeSealWait {
		t.Fatalf("after a claim that did not claim, the refinement's mark is %q, want %q", got, refinementResumeSealWait)
	}
	if _, claimed, err := store.ClaimRefinement(attempt, "/audio/a-part.mp3"); err != nil || !claimed {
		t.Fatalf("control: the claim of what is left: claimed=%t, %v", claimed, err)
	}
	if got := refinementResume(t, store, id); got != "" {
		t.Fatalf("after the claim, the refinement's mark is %q, want none", got)
	}
}

// TestAMarkTheRowNoLongerBearsOutOwesNothing fails if the next start
// (RecoverStaleRefinements) makes failed, and owes a retry, a refinement
// an attempt's start marked (StartRefinement: seal_wait) whose session was
// then merged into another, discarded, or lost its recording to GC: none of them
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
			gcRemovedHeldForTest(t, store, id, "/audio/a.mp3", left, audioLeft)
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
			// No start marks a discarded session (it is not ended); an
			// earlier build's mark could, and the recovery must still
			// read the row.
			if _, err := store.StartRefinement(id, OwesRefinement); !errors.Is(err, ErrRefinementNotOwed) {
				t.Fatalf("control: the start of a discarded session's refinement = %v, want ErrRefinementNotOwed", err)
			}
			setRowForTest(t, store, id, `refinement_resume = ?`, refinementResumeSealWait)
			if got := refinementResume(t, store, id); got != refinementResumeSealWait {
				t.Fatalf("control: the discarded session's mark is %q, want %q", got, refinementResumeSealWait)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runParallel(t)
			store := newTestSQLiteStore(t)
			endedAndSynced(t, store, id, "/audio/a.mp3", RefinementPending)
			startAttempt(t, store, id)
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
// caller gives on a unit that refines a recording) does not start and mark
// the refinement it makes pending, or marks a test session, which nothing
// refines. It is a start: on a session whose automatic retry is under way it
// takes a newer attempt and replaces the retry's mark with its own, as
// every start does (StartRefinement), so the retry's outcome is dropped and
// a stop before the kept recording's refinement owes that one a retry. The
// ordinary session and that one are marked and owed one automatic retry at
// the next start; the test session is not.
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

	for id, started := range map[string]bool{ordinary: true, test: false, retried: true} {
		claim, recorded, err := store.RecordKeptRecording(id, "/audio/"+id+".mp3", nil, OwesRefinement)
		if err != nil || !recorded || (claim != nil) != started {
			t.Fatalf("RecordKeptRecording(%s) = claim %v, %t, %v; want the recording recorded, and its refinement started %t", id, claim, recorded, err, started)
		}
	}

	for id, want := range map[string]string{ordinary: refinementResumeSealWait, test: "", retried: refinementResumeSealWait} {
		if got := refinementResume(t, store, id); got != want {
			t.Errorf("after the recording kept for it, session %s has refinement_resume %q, want %q", id, got, want)
		}
	}
	recoverRefinements(t, store) // the next start
	// The test session is left pending, which on a test session nothing
	// runs or retries.
	expectResumes(t, store, "after the next start", []string{ordinary, retried}, nil)
	expectAudio(t, store, ordinary, "/audio/"+ordinary+".mp3", "", RefinementFailed)
	expectAudio(t, store, retried, "/audio/"+retried+".mp3", "", RefinementFailed)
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
	startAttempt(t, store, "20261120080131")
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
// that records the recordings restored for an attempt
// (RestoreAudioForRefinement, under the attempt's claim) leaves the
// refinement it makes pending unmarked, or changes a mark it must keep. A
// person's Retry starts its attempt first (StartRefinement), which marks the
// session seal_wait, or restoring when GC took the recording; the restore
// makes restoring seal_wait and keeps seal_wait. It keeps an attempt that
// claimed its refinement before the restore running and unmarked (the
// next start's recovery retries a running one on its own), and keeps the
// automatic retry's own mark (attempted), since its restore is part of that
// retry. A test session takes no start (nothing refines it), so no
// attempt's restore writes it; the restore on a unit with no attempt
// (RestoreAudioUnrefined) marks nothing.
func TestARestoreForARetryMarksOnlyARefinementItMakesPending(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	const failed, running, retried, test, removed = "20261120080131", "20261120081500", "20261120083000", "20261120084500", "20261120090000"
	endedAndSynced(t, store, failed, "/audio/a.mp3", RefinementFailed)
	endedAndSynced(t, store, running, "/audio/b.mp3", RefinementRunning)
	endedAndSynced(t, store, retried, "/audio/c.mp3", RefinementRunning)
	endedAndSynced(t, store, removed, "/audio/e.mp3", RefinementFailed)
	started := time.Date(2026, 11, 20, 8, 45, 0, 0, time.UTC)
	if err := store.CreateTestSession(test, started); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession(test, started.Add(time.Minute), "/audio/d.wav", ""); err != nil {
		t.Fatal(err)
	}
	recoverRefinements(t, store) // a stop cut both running refinements off
	retry, ok := resumeClaim(t, store, retried)
	if !ok {
		t.Fatal("control: the automatic retry was not claimed")
	}
	claims := map[string]RefinementClaim{failed: startAttempt(t, store, failed), retried: retry}
	claimed, err := startAndClaimRefinementForTest(store, running)
	if err != nil {
		t.Fatalf("control: the attempt's claim before its restore: %v", err)
	}
	claims[running] = claimed
	if _, changed, err := store.MarkAudioRemoved(removed, "/audio/e.mp3", "", false, time.Now()); err != nil || !changed {
		t.Fatalf("control: GC's mark: changed=%t, %v", changed, err)
	}
	claims[removed] = startAttempt(t, store, removed)
	if got := refinementResume(t, store, removed); got != refinementResumeRestoring {
		t.Fatalf("control: the start of a session whose recording GC took marks it %q, want %q", got, refinementResumeRestoring)
	}
	if _, err := store.StartRefinement(test, OwesRefinement); !errors.Is(err, ErrRefinementNotOwed) {
		t.Fatalf("control: the start of a test session's refinement = %v, want ErrRefinementNotOwed", err)
	}

	for id, path := range map[string]string{failed: "/audio/a.mp3", running: "/audio/b.mp3", retried: "/audio/c.mp3", removed: ""} {
		restored, err := store.RestoreAudioForRefinement(claims[id], path, "/audio/"+id+".restored")
		if err != nil || !restored {
			t.Fatalf("RestoreAudioForRefinement(%s) = %t, %v; want the recordings recorded", id, restored, err)
		}
	}
	if restored, err := store.RestoreAudioUnrefined(test, "/audio/d.wav", "/audio/"+test+".restored"); err != nil || !restored {
		t.Fatalf("RestoreAudioUnrefined(%s) = %t, %v; want the recordings recorded", test, restored, err)
	}

	for id, want := range map[string]string{failed: refinementResumeSealWait, running: "", retried: refinementResumeAttempted, test: "", removed: refinementResumeSealWait} {
		if got := refinementResume(t, store, id); got != want {
			t.Errorf("after the restore session %s has refinement_resume %q, want %q", id, got, want)
		}
	}
	expectAudio(t, store, running, "/audio/"+running+".restored", "", RefinementRunning)
	expectAudio(t, store, removed, "/audio/"+removed+".restored", "", RefinementPending)
}

// TestARestoreForARetryOwesARefinementOnlyWhenTheUnitRefines fails if the
// write that records the recordings restored for a person's Retry owes the
// refinement to the next start on a unit that refines no recording, or owes
// nothing on one that does, or leaves either kind of unit's row in a state
// the page reads wrongly. The Retry route gives the option its own unit
// answers (cmd/ghost-wispr, segmentDeleteRunner.refines,
// session.Manager.RefinesRecordings). Where nothing refines, the write must
// leave the refinement where the page offers a Retry for it and the player
// offers the recording: made pending, it would read as a refinement under
// way that nothing runs, with no Retry offered
// (web/src/components/SessionCard.svelte) and a delete note saying the
// conversation is still being refined; left at no_audio once GC's removal
// is undone, the page would offer neither the Retry, which a no_audio row
// gets only while its recording is still away (canRestoreRefinement,
// web/src/lib/audio.ts), nor the recording, which the player refuses for
// every no_audio row (web/src/components/AudioPlayer.svelte). Marked as
// well, the next start would make it failed with a Retry that unit can
// never run. Every other status a unit that refines nothing restores into
// is left as it was found, so the page answers as it did before the
// restore: a completed refinement with no refined revision keeps the Retry
// the page offers it, and a pending one stays without.
func TestARestoreForARetryOwesARefinementOnlyWhenTheUnitRefines(t *testing.T) {
	for _, tc := range []struct {
		name    string
		refines bool
		// start is the refinement before GC and the restore, failed
		// unless named.
		start string
		// removed is GC taking the last recording while Drive keeps its
		// copy, which leaves the refinement no_audio: the ordinary state
		// of the row a Retry is pressed on.
		removed bool
	}{
		{name: "the unit refines recordings", refines: true},
		{name: "no batch transcription"},
		{name: "the unit refines recordings, GC took the recording", refines: true, removed: true},
		{name: "no batch transcription, GC took the recording", removed: true},
		{name: "no batch transcription, completed with no refined revision", start: RefinementCompleted},
		{name: "no batch transcription, pending", start: RefinementPending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runParallel(t)
			store := newTestSQLiteStore(t)
			const id = "20261120080131"
			start := RefinementFailed
			if tc.start != "" {
				start = tc.start
			}
			if start == RefinementCompleted {
				// A refinement an earlier build completed, before refined
				// revisions were kept: no app path writes one now.
				endedAndSynced(t, store, id, "/audio/a.mp3", RefinementPending)
				setRowForTest(t, store, id, `refinement_status = ?`, RefinementCompleted)
			} else {
				endedAndSynced(t, store, id, "/audio/a.mp3", start)
			}
			before := "/audio/a.mp3"
			if tc.removed {
				if _, changed, err := store.MarkAudioRemoved(id, "/audio/a.mp3", "", false, time.Now()); err != nil || !changed {
					t.Fatalf("GC's mark: changed=%t, %v", changed, err)
				}
			}
			found, err := store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			if tc.removed {
				if found.RefinementStatus != RefinementNoAudio {
					t.Fatalf("control: once GC took the recording the refinement is %q; want %q, the state the Retry is pressed on", found.RefinementStatus, RefinementNoAudio)
				}
				if !retryOffered(&found) {
					t.Fatalf("control: the page offers no Retry for the row the Retry is pressed on (%q, audio_removed_at %q)", found.RefinementStatus, found.AudioRemovedAt)
				}
				before = found.AudioPath
			}
			if start == RefinementCompleted && (found.RefinedRevision != 0 || !retryOffered(&found)) {
				t.Fatalf("control: a completed refinement with refined revision %d is offered a Retry %t; want revision 0 and the Retry the page offers it", found.RefinedRevision, retryOffered(&found))
			}
			// A unit that refines starts the Retry's attempt and restores
			// under its claim; one that refines nothing starts nothing and
			// only brings the recording back.
			var restored bool
			if tc.refines {
				restored, err = store.RestoreAudioForRefinement(startAttempt(t, store, id), before, "/audio/a-restored.mp3")
			} else {
				restored, err = store.RestoreAudioUnrefined(id, before, "/audio/a-restored.mp3")
			}
			if err != nil || !restored {
				t.Fatalf("the Retry's restore = %t, %v; want the recordings recorded", restored, err)
			}

			// Where nothing refines, the status is left as found, but for
			// no_audio, which becomes failed with its recording back.
			want, status := "", start
			if tc.removed {
				status = RefinementFailed
			}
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
				t.Errorf("after the recordings restored for a Retry on a unit that refines recordings %t, the refinement is %q, audio_removed_at %q, refinement_resume %q, recording %q; want the refinement %q", tc.refines, session.RefinementStatus, session.AudioRemovedAt, want, session.AudioPath, status)
			}
			if !playsTheRecording(&session) {
				t.Errorf("after the Retry's restore the page offers no recording to play: the refinement is %q with the recording %q back on the unit", session.RefinementStatus, session.AudioPath)
			}
			if !tc.refines && retryOffered(&session) != retryOffered(&found) {
				t.Errorf("after the Retry's restore on a unit that refines no recording the refinement is %q with audio_removed_at %q, which the page offers a Retry %t; before the restore it was %q, offered a Retry %t", session.RefinementStatus, session.AudioRemovedAt, retryOffered(&session), found.RefinementStatus, retryOffered(&found))
			}
			recoverRefinements(t, store) // the next start
			expectResumes(t, store, "after the next start", owed, nil)
			after, err := store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			if !playsTheRecording(&after) {
				t.Errorf("after the next start the page offers no recording to play: the refinement of %s is %q with the recording %q on the unit", id, after.RefinementStatus, after.AudioPath)
			}
			if !tc.refines && (after.RefinementStatus != status || retryOffered(&after) != retryOffered(&found)) {
				t.Errorf("after the next start the refinement of %s is %q with audio_removed_at %q on a unit that refines no recording, offered a Retry %t; want %q, offered a Retry %t as before the restore", id, after.RefinementStatus, after.AudioRemovedAt, retryOffered(&after), status, retryOffered(&found))
			}
		})
	}
}

// retryOffered reports whether the page offers a Retry for session
// (web/src/components/SessionCard.svelte): a failed refinement, a no_audio
// one whose recording Drive can still return (canRestoreRefinement), and a
// completed one with no refined revision. It offers none for pending, which
// reads as a refinement under way, and none for a no_audio row whose
// recording is already back, which it reads as a session that never had one.
func retryOffered(session *Session) bool {
	switch session.RefinementStatus {
	case RefinementFailed:
		return true
	case RefinementNoAudio:
		return canRestoreRefinement(session)
	case RefinementCompleted:
		return session.RefinedRevision == 0
	}
	return false
}

// canRestoreRefinement is the page's rule for a recording Drive can return
// (web/src/lib/audio.ts): GC took it from this unit, the session has a
// folder, it synced, and Drive still holds it.
func canRestoreRefinement(session *Session) bool {
	return session.AudioRemovedAt != "" && session.GDriveFolderID != "" &&
		session.SyncStatus == SyncSynced && session.SyncState != SyncStateRemoteDeleted
}

// playsTheRecording reports whether the page offers the session's recording
// to play: the player reads every no_audio refinement as a session that
// ended with no recording, whatever the row names
// (web/src/components/AudioPlayer.svelte).
func playsTheRecording(session *Session) bool {
	return session.RefinementStatus != RefinementNoAudio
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
