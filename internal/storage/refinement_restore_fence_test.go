package storage

import "testing"

// TestRestoreAudioForRefinementFencesTheAudioPath fails if an attempt's
// restore (RestoreAudioForRefinement) records restored recordings over a
// session that no longer names the recording path it read before the
// restore, or refuses one that still does.
func TestRestoreAudioForRefinementFencesTheAudioPath(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	endedWith(t, store, "session", "before.mp3", RefinementPending)
	attempt := startAttempt(t, store, "session")

	restored, err := store.RestoreAudioForRefinement(attempt, "after-gc.mp3", "restored.mp3")
	if err != nil {
		t.Fatal(err)
	}
	if restored {
		t.Fatal("restored audio after the session audio path changed")
	}
	session, err := store.GetSession("session")
	if err != nil {
		t.Fatal(err)
	}
	if session.AudioPath != "before.mp3" {
		t.Fatalf("audio path = %q, want the path GC had not changed", session.AudioPath)
	}

	restored, err = store.RestoreAudioForRefinement(attempt, "before.mp3", "restored.mp3")
	if err != nil {
		t.Fatal(err)
	}
	if !restored {
		t.Fatal("did not restore audio while the path still matched")
	}
}
