package storage

import "testing"

func TestR3BatchSummaryAtSubmitGenerationIsRefusedAfterRefinedDelete(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	_, _ = segmentTestSession(t, store, "s")
	revision, segs := publishRefinedSegmentTestSession(t, store, "s", "recording.mp3", "b")
	submitted, err := store.DeletionGeneration("s")
	if err != nil {
		t.Fatal(err)
	}
	batch, err := store.StartBatchSummary("s")
	if err != nil {
		t.Fatal(err)
	}
	span := DeletedSpan{AudioPath: "recording.mp3", Start: 2, End: 4, SHA256Before: "b", SHA256After: "a"}
	if err := store.DeleteRefinedSegmentAudio("s", segs[1].ID, revision, &span); err != nil {
		t.Fatal(err)
	}
	_, _ = store.StartSummary("s", nil)
	err = store.UpdateSummary(batch, SummaryReadAt(submitted), SummaryFields{Title: "Private deletion token", Summary: "about private deletion token", Preset: "default", SpeakerNames: "{}"})
	sess, _ := store.GetSession("s")
	if err == nil || sess.Title != "" {
		t.Fatal("stale batch summary stored")
	}
}
