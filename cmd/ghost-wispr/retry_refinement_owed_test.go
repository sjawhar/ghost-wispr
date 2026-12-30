package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// TestARetrysRestoreOwesARefinementOnlyWhenTheUnitRefines fails if the Retry
// that restores a session's recording owes its refinement to the next start
// on a unit that refines no recording, or owes nothing on one that does. The
// runner asks its own unit (segmentDeleteRunner.refines, which the app gives
// it from session.Manager.RefinesRecordings) and passes the answer to the
// write (storage.OwesRefinement). Without it the refinement ends failed,
// which the page offers a Retry and the recording for: a failed one is left
// as the restore found it, and a no_audio one, which GC left when it took
// the last recording, becomes failed with its recording back. With it the
// row is marked, and a stop before the refinement claims the recording
// leaves the next start owing one automatic retry.
func TestARetrysRestoreOwesARefinementOnlyWhenTheUnitRefines(t *testing.T) {
	for _, tc := range []struct {
		name    string
		refines bool
		// start is the refinement the Retry was pressed on: failed, or
		// no_audio once GC took the last recording Drive still holds.
		start  string
		resume string
		status string
	}{
		{name: "the unit refines recordings", refines: true, start: storage.RefinementFailed, resume: "seal_wait", status: storage.RefinementPending},
		{name: "no batch transcription", start: storage.RefinementFailed, resume: "", status: storage.RefinementFailed},
		{name: "the unit refines recordings, GC took the recording", refines: true, start: storage.RefinementNoAudio, resume: "seal_wait", status: storage.RefinementPending},
		{name: "no batch transcription, GC took the recording", start: storage.RefinementNoAudio, resume: "", status: storage.RefinementFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runParallel(t)
			store := openKeptStore(t)
			dir := t.TempDir()
			const id = "20261120080131"
			started := time.Date(2026, 11, 20, 8, 1, 31, 0, time.UTC)
			recording := filepath.Join(dir, id+".mp3")
			if err := store.CreateSession(id, started); err != nil {
				t.Fatal(err)
			}
			if err := store.EndSession(id, started.Add(time.Minute), recording, ""); err != nil {
				t.Fatal(err)
			}
			// The refinement failed, or GC took the last recording and
			// left it no_audio: the page offers the Retry this restore
			// comes from for either.
			if _, err := store.DB().Exec(`UPDATE sessions SET refinement_status = ?, audio_path = '', audio_removed_at = ?, sync_status = ?, sync_state = ?, gdrive_folder_id = 'folder-1' WHERE id = ?`,
				tc.start, started.Format(time.RFC3339Nano), storage.SyncSynced, storage.SyncStateSynced, id); err != nil {
				t.Fatal(err)
			}
			session, err := store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			if !retryOfferedByThePage(&session) {
				t.Fatalf("control: the page offers no Retry for the row the Retry is pressed on (%q, audio_removed_at %q)", session.RefinementStatus, session.AudioRemovedAt)
			}

			runner := &segmentDeleteRunner{refines: func() bool { return tc.refines }}
			if err := runner.restoreRefinementRecording(context.Background(), store, &session, dir, func(context.Context, storage.Session) (deletionRecordingSet, error) {
				// Drive's copy comes back on this unit.
				if err := os.WriteFile(recording, []byte("recorded audio"), 0o600); err != nil {
					return deletionRecordingSet{}, err
				}
				return deletionRecordingSet{Paths: []string{recording}}, nil
			}); err != nil {
				t.Fatalf("the Retry's restore: %v", err)
			}

			after, err := store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			if after.AudioPath != recording {
				t.Fatalf("control: after the restore the session names %q, want the restored recording %q", after.AudioPath, recording)
			}
			var resume string
			if err := store.DB().QueryRow(`SELECT refinement_resume FROM sessions WHERE id = ?`, id).Scan(&resume); err != nil {
				t.Fatal(err)
			}
			if resume != tc.resume {
				t.Errorf("after the Retry's restore on a unit that refines recordings %t, session %s has refinement_resume %q; want %q", tc.refines, id, resume, tc.resume)
			}
			if after.RefinementStatus != tc.status {
				t.Errorf("after the Retry's restore on a unit that refines recordings %t, the refinement of %s is %q, audio_removed_at %q, recording %q; want %q", tc.refines, id, after.RefinementStatus, after.AudioRemovedAt, after.AudioPath, tc.status)
			}
			if !recordingOfferedByThePage(&after) {
				t.Errorf("after the Retry's restore the page offers no recording to play, with the recording %q on the unit: the refinement is %q with audio_removed_at %q", after.AudioPath, after.RefinementStatus, after.AudioRemovedAt)
			}
			if !tc.refines && !retryOfferedByThePage(&after) {
				t.Errorf("after the Retry's restore on a unit that refines no recording the refinement of %s is %q with audio_removed_at %q, which the page offers no Retry for", id, after.RefinementStatus, after.AudioRemovedAt)
			}
		})
	}
}

// retryOfferedByThePage is the page's rule for the Retry button
// (web/src/components/SessionCard.svelte): a failed refinement, a no_audio
// one whose recording Drive can still return (canRestoreRefinement,
// web/src/lib/audio.ts: removed from this unit, a Drive folder, synced, and
// not deleted from Drive), and a completed one with no refined revision. A
// no_audio row whose recording is already back gets none. It is the same
// rule as internal/storage's retryOffered, which the storage tests read
// from inside their package, where this package cannot reach it.
func retryOfferedByThePage(session *storage.Session) bool {
	switch session.RefinementStatus {
	case storage.RefinementFailed:
		return true
	case storage.RefinementNoAudio:
		return session.AudioRemovedAt != "" && session.GDriveFolderID != "" &&
			session.SyncStatus == storage.SyncSynced && session.SyncState != storage.SyncStateRemoteDeleted
	case storage.RefinementCompleted:
		return session.RefinedRevision == 0
	}
	return false
}

// recordingOfferedByThePage is the player's rule for the recording
// (web/src/components/AudioPlayer.svelte, noRecording): it reads every
// no_audio refinement as a session that ended with no recording, whatever
// the row names.
func recordingOfferedByThePage(session *storage.Session) bool {
	return session.RefinementStatus != storage.RefinementNoAudio
}

// TestADeleteRunnerWithoutTheUnitsAnswerIsRefused fails if a runner can be
// built without the answer to whether this unit refines a recording: the
// Retry's restore would then owe no refinement whatever the unit does, and
// nothing would say so. It is the same rule as every other dependency of the
// runner (newSegmentDeleteRunner): a missing one is an error there, never a
// step skipped later.
func TestADeleteRunnerWithoutTheUnitsAnswerIsRefused(t *testing.T) {
	_, err := newSegmentDeleteRunner(&segmentDeleteRunner{})
	if err == nil {
		t.Fatal("a runner with no dependency at all was built")
	}
	if !strings.Contains(err.Error(), "refines") {
		t.Errorf("a runner built without the unit's answer is refused with %q; want it to name refines", err)
	}
}
