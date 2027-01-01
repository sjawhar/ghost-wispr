package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// TestEachRefinementWarningHasThePlansText: GET /api/status gives each
// session whose refinement failed exactly one warning, read from the
// session's row, with the text of decision D3, and gives none to a session
// that an attempt holds or the start owes, that is merged, discarded or a
// test session, or that ended without a recording. The texts are this test's
// own table (tests file I3): the production text builder is not its oracle.
//
// Each row's reason is the first of: the refinement_error the row stores;
// "its automatic retry was cut off" when its automatic retry was cut off;
// "its refinement failed" (plan v5.1 D3). A completed row that stores a
// reason is a Retry that failed before its claim (a restore failure) on a
// session that keeps its earlier refinement, and it warns with its own text
// (the round-12 ruling (b)). Whether the person can press Retry is the check
// Retry runs (refinementRecordingAvailable): a recording on this unit, or one
// removed from it whose synced Drive folder still exists.
func TestEachRefinementWarningHasThePlansText(t *testing.T) {
	runParallel(t)
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "warning-text.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	audioDir := t.TempDir()
	hasReason := hasRefinementErrorColumn(t, store)

	const (
		timedOut   = "the transcriber timed out"
		restore    = "the Drive restore failed: the download was refused"
		refusal    = "refinement refused: the model the deleted text was recorded under cannot be used"
		removedAt  = "2026-12-31T10:00:00Z"
		pressRetry = ". Press Retry refinement."
	)
	type where int
	const (
		onUnit where = iota
		onDrive
		removedNoFolder
		removedFolderDeleted
		removedNotSynced
		nowhere
	)
	rows := []struct {
		id      string
		refine  string
		resume  string
		reason  string
		at      where
		session string // sessions.status; "" is ended
		test    bool
		want    string // "" for no warning
	}{
		{id: "failed-on-unit", refine: storage.RefinementFailed, reason: timedOut, at: onUnit,
			want: "Session failed-on-unit is not refined: " + timedOut + pressRetry},
		{id: "failed-no-reason", refine: storage.RefinementFailed, at: onUnit,
			want: "Session failed-no-reason is not refined: its refinement failed" + pressRetry},
		{id: "retry-cut-off", refine: storage.RefinementFailed, resume: "exhausted", at: onUnit,
			want: "Session retry-cut-off is not refined: its automatic retry was cut off" + pressRetry},
		{id: "cut-off-other-error", refine: storage.RefinementFailed, resume: "exhausted", reason: timedOut, at: onUnit,
			want: "Session cut-off-other-error is not refined: " + timedOut + pressRetry},
		// A no_audio row whose automatic retry was cut off, with no stored
		// reason (review finding D3-1 (iii)): the exhausted text, then the tail
		// of the check Retry runs.
		{id: "no-audio-cut-off", refine: storage.RefinementNoAudio, resume: "exhausted", at: onDrive,
			want: "Session no-audio-cut-off is not refined: its automatic retry was cut off" + pressRetry},
		{id: "no-audio-cut-off-gone", refine: storage.RefinementNoAudio, resume: "exhausted", at: removedFolderDeleted,
			want: "Session no-audio-cut-off-gone is not refined: its automatic retry was cut off. It cannot be refined again: the recording was removed from this unit and its Drive folder is deleted."},
		{id: "failed-on-drive", refine: storage.RefinementFailed, reason: timedOut, at: onDrive,
			want: "Session failed-on-drive is not refined: " + timedOut + pressRetry},
		{id: "removed-no-folder", refine: storage.RefinementFailed, reason: timedOut, at: removedNoFolder,
			want: "Session removed-no-folder is not refined: " + timedOut + ". It cannot be refined again: the recording was removed from this unit, but no Drive folder is listed."},
		{id: "restore-failed", refine: storage.RefinementNoAudio, reason: restore, at: removedFolderDeleted,
			want: "Session restore-failed is not refined: " + restore + ". It cannot be refined again: the recording was removed from this unit and its Drive folder is deleted."},
		{id: "removed-not-synced", refine: storage.RefinementFailed, reason: timedOut, at: removedNotSynced,
			want: "Session removed-not-synced is not refined: " + timedOut + ". It cannot be refined again: the recording was removed from this unit and its Drive copy is not synced."},
		{id: "no-recording", refine: storage.RefinementFailed, at: nowhere,
			want: "Session no-recording is not refined: its refinement failed. It cannot be refined again: no recording is available on this unit or Drive."},
		{id: "model-refused", refine: storage.RefinementFailed, reason: refusal, at: onUnit,
			want: "Session model-refused was not refined, and keeps its deleted text out: " + refusal},
		// A Retry that failed before its claim on a session that keeps its
		// earlier refinement (ruling (b)).
		{id: "completed-retry-failed", refine: storage.RefinementCompleted, reason: restore, at: onDrive,
			want: "Session completed-retry-failed keeps its earlier refinement, but Retry refinement failed: " + restore + pressRetry},
		{id: "completed-retry-failed-gone", refine: storage.RefinementCompleted, reason: restore, at: removedFolderDeleted,
			want: "Session completed-retry-failed-gone keeps its earlier refinement, but Retry refinement failed: " + restore + ". It cannot be refined again: the recording was removed from this unit and its Drive folder is deleted."},
		// No warning: refined, held or owed by the start, gone from the list,
		// or never recorded.
		{id: "completed", refine: storage.RefinementCompleted, at: onUnit},
		{id: "owed-retry", refine: storage.RefinementFailed, resume: "pending", reason: timedOut, at: onUnit},
		{id: "held-attempted", refine: storage.RefinementFailed, resume: "attempted", reason: timedOut, at: onUnit},
		{id: "held-seal-wait", refine: storage.RefinementPending, resume: "seal_wait", at: onUnit},
		{id: "held-restoring", refine: storage.RefinementPending, resume: "restoring", at: removedNotSynced},
		{id: "completed-retry-held", refine: storage.RefinementCompleted, resume: "restoring", reason: restore, at: onDrive},
		{id: "completed-retry-merged", refine: storage.RefinementCompleted, reason: restore, at: onDrive, session: storage.SessionMerged},
		{id: "merged", refine: storage.RefinementFailed, reason: timedOut, at: onUnit, session: storage.SessionMerged},
		{id: "discarded", refine: storage.RefinementFailed, reason: timedOut, at: onUnit, session: storage.SessionDiscarded},
		{id: "test-session", refine: storage.RefinementFailed, reason: timedOut, at: onUnit, test: true},
		{id: "never-recorded", refine: storage.RefinementNoAudio, at: nowhere},
	}
	started := time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC)
	var want []string
	for i, row := range rows {
		at := started.Add(time.Duration(i) * time.Minute)
		if err := store.CreateSession(row.id, at); err != nil {
			t.Fatal(err)
		}
		recording := ""
		if row.at != nowhere {
			recording = filepath.Join(audioDir, row.id+".mp3")
			if row.at == onUnit {
				if err := os.WriteFile(recording, []byte(row.id), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := store.EndSession(row.id, at.Add(30*time.Second), recording, ""); err != nil {
			t.Fatal(err)
		}
		status := row.session
		if status == "" {
			status = storage.SessionEnded
		}
		removed, folder, syncStatus, syncState := "", "", "", ""
		switch row.at {
		case onDrive:
			removed, folder, syncStatus, syncState = removedAt, "folder-"+row.id, storage.SyncSynced, storage.SyncStateSynced
		case removedNoFolder:
			removed, syncStatus, syncState = removedAt, storage.SyncSynced, storage.SyncStateSynced
		case removedFolderDeleted:
			removed, folder, syncStatus, syncState = removedAt, "folder-"+row.id, storage.SyncSynced, storage.SyncStateRemoteDeleted
		case removedNotSynced:
			removed, folder, syncStatus, syncState = removedAt, "folder-"+row.id, storage.SyncPending, storage.SyncStatePending
		}
		if _, err := store.DB().Exec(`UPDATE sessions SET status = ?, test_session = ?, refinement_status = ?, refinement_resume = ?,
			audio_removed_at = ?, gdrive_folder_id = ?, sync_status = COALESCE(NULLIF(?, ''), sync_status), sync_state = COALESCE(NULLIF(?, ''), sync_state) WHERE id = ?`,
			status, row.test, row.refine, row.resume, removed, folder, syncStatus, syncState, row.id); err != nil {
			t.Fatal(err)
		}
		if hasReason {
			if _, err := store.DB().Exec(`UPDATE sessions SET refinement_error = ? WHERE id = ?`, row.reason, row.id); err != nil {
				t.Fatal(err)
			}
		}
		if row.want != "" {
			want = append(want, row.want)
		}
	}

	got := probeStatusWarningsIn(store, newWarningsRegistry(), audioDir)
	slices.Sort(got)
	slices.Sort(want)
	if slices.Equal(got, want) {
		return
	}
	for _, w := range want {
		if !slices.Contains(got, w) {
			t.Errorf("missing: %s", w)
		}
	}
	for _, g := range got {
		if !slices.Contains(want, g) {
			t.Errorf("not wanted: %s", g)
		}
	}
	for _, row := range rows {
		n := 0
		for _, g := range got {
			if strings.HasPrefix(g, "Session "+row.id+" ") {
				n++
			}
		}
		if n > 1 {
			t.Errorf("session %s has %d warnings, want at most one", row.id, n)
		}
	}
}

// hasRefinementErrorColumn reports whether the store's sessions have the
// refinement_error column the plan adds. Before it, the reason of a row is
// not stored, and every warning that names one is missing.
func hasRefinementErrorColumn(t *testing.T, store *storage.SQLiteStore) bool {
	t.Helper()
	var n int
	if err := store.DB().QueryRow(`SELECT COUNT(*) FROM pragma_table_info('sessions') WHERE name = 'refinement_error'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Log("the sessions table has no refinement_error column: no row stores its reason")
	}
	return n == 1
}

// TestARetryCutOffByAStopWarnsOnce: an automatic retry that a stop cut off
// is made exhausted by the next start (RecoverStaleRefinements, plan W9), and
// GET /api/status then says so exactly once, with the plan's text.
func TestARetryCutOffByAStopWarnsOnce(t *testing.T) {
	runParallel(t)
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "cut-off.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	audioDir := t.TempDir()
	const id = "retry-cut-off-by-a-stop"
	recording := filepath.Join(audioDir, id+".mp3")
	if err := os.WriteFile(recording, []byte(id), 0o600); err != nil {
		t.Fatal(err)
	}
	started := time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC)
	if err := store.CreateSession(id, started); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession(id, started.Add(time.Minute), recording, ""); err != nil {
		t.Fatal(err)
	}
	// The start's automatic retry was transcribing when the stop came.
	if _, err := store.DB().Exec(`UPDATE sessions SET refinement_status = ?, refinement_resume = 'attempted' WHERE id = ?`, storage.RefinementRunning, id); err != nil {
		t.Fatal(err)
	}
	if err := store.RecoverStaleRefinements(); err != nil {
		t.Fatal(err)
	}
	var status, resume string
	if err := store.DB().QueryRow(`SELECT refinement_status, refinement_resume FROM sessions WHERE id = ?`, id).Scan(&status, &resume); err != nil {
		t.Fatal(err)
	}
	t.Logf("after the start's recovery: refinement %s, resume %q", status, resume)
	want := []string{"Session " + id + " is not refined: its automatic retry was cut off. Press Retry refinement."}
	if got := probeStatusWarningsIn(store, newWarningsRegistry(), audioDir); !slices.Equal(got, want) {
		t.Errorf("GET /api/status warns %q; want %q", got, want)
	}
}
