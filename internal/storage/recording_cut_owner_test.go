package storage

import (
	"path/filepath"
	"testing"
	"time"
)

// TestTheLatestCutHashIsTheRecordingsWhoeverCutIt fails if a recording's
// latest cut hash is not found when the cut was made under another session
// than the one asked about: a merged session's recording cut under its
// source before the merge, or under the merged session after it. A restore
// from either session's Drive folder would then take a copy from before the
// cut, and bring the deleted audio back. Its control, a recording no session
// cut, has none.
func TestTheLatestCutHashIsTheRecordingsWhoeverCutIt(t *testing.T) {
	store, err := NewSQLiteStore(filepath.Join(t.TempDir(), "cut-owner.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	at := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	for _, id := range []string{"A", "B", "M"} {
		if err := store.CreateSession(id, at); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range []struct{ session, recording, hash string }{
		{"A", "data/audio/A.wav", "a-first"},  // under the source, before the merge
		{"M", "/elsewhere/A.wav", "a-latest"}, // under the merged session, after it
	} {
		if _, err := store.DB().Exec(`INSERT INTO deleted_segments(session_id, audio_path, start, end, sha256_before, sha256_after, deleted_at, splice_complete)
			VALUES(?, ?, 1, 2, 'before', ?, ?, 1)`, row.session, row.recording, row.hash, at.Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}
	for _, recording := range []string{"scratch/A.wav", "A.wav"} {
		hash, found, err := store.LatestRecordingSHA256(recording)
		if err != nil || !found || hash != "a-latest" {
			t.Errorf("asked for %s: hash %q, found %v, err %v; want a-latest, the recording's latest cut", recording, hash, found, err)
		}
	}
	if hash, found, err := store.LatestRecordingSHA256("B.wav"); err != nil || found {
		t.Errorf("the control, a recording nobody cut: hash %q, found %v, err %v; want none", hash, found, err)
	}
}
