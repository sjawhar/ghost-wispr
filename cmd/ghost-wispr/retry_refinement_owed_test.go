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
// write (storage.OwesRefinement). Without it the restored row is left as the
// restore found it, so the refinement keeps the failed the page offers a
// Retry for; with it the row is marked, and a stop before the refinement
// claims the recording leaves the next start owing one automatic retry.
func TestARetrysRestoreOwesARefinementOnlyWhenTheUnitRefines(t *testing.T) {
	for _, tc := range []struct {
		name    string
		refines bool
		resume  string
		status  string
	}{
		{name: "the unit refines recordings", refines: true, resume: "seal_wait", status: storage.RefinementPending},
		{name: "no batch transcription", resume: "", status: storage.RefinementFailed},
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
			// The refinement failed, and GC took the recording to free
			// space: the page offers the Retry this restore comes from.
			if _, err := store.DB().Exec(`UPDATE sessions SET refinement_status = ?, audio_path = '', audio_removed_at = ?, sync_status = ?, sync_state = ?, gdrive_folder_id = 'folder-1' WHERE id = ?`,
				storage.RefinementFailed, started.Format(time.RFC3339Nano), storage.SyncSynced, storage.SyncStateSynced, id); err != nil {
				t.Fatal(err)
			}
			session, err := store.GetSession(id)
			if err != nil {
				t.Fatal(err)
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
				t.Errorf("after the Retry's restore on a unit that refines recordings %t, the refinement of %s is %q; want %q", tc.refines, id, after.RefinementStatus, tc.status)
			}
		})
	}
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
