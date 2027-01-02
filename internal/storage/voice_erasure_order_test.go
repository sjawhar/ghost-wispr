package storage

import (
	"slices"
	"testing"
	"time"
)

// TestAMergedLineDeleteNotifiesTheMergedSessionThenEachSource fails if a
// line delete in a merged session does not send its erased notice for the
// merged session first and then for each source that held the words, once
// each, in that order. The voice keeps a meeting's words under the session
// it was recorded in, so it forgets them only at the source's notice. An
// untimed line came from one source; a line cut from the merged recording
// tells every source, in start order.
func TestAMergedLineDeleteNotifiesTheMergedSessionThenEachSource(t *testing.T) {
	runParallel(t)
	t.Run("a line with no recording time", func(t *testing.T) {
		store := newTestSQLiteStore(t)
		for _, id := range []string{"source", "other"} {
			if err := store.CreateSession(id, recordStarted); err != nil {
				t.Fatal(err)
			}
			if err := store.AppendSegment(id, transcribeSegment(id+" words", 0, recordStarted.Add(3*time.Second))); err != nil {
				t.Fatal(err)
			}
			if err := store.EndSession(id, recordStarted.Add(time.Minute), "", ""); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.MergeSessions("merged", []string{"source", "other"}, recordStarted, recordStarted.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		var notified []string
		store.SetVoiceRecordErased(func(id string) { notified = append(notified, id) })
		if err := store.DeleteRefinedSegmentText("merged", segmentID(t, store, "merged", "source words"), 0); err != nil {
			t.Fatal(err)
		}
		if want := []string{"merged", "source"}; !slices.Equal(notified, want) {
			t.Errorf("the untimed line's delete notified %v, want %v", notified, want)
		}
	})
	t.Run("a line cut from the merged recording", func(t *testing.T) {
		store := newTestSQLiteStore(t)
		target := mergedSessionWithSecret(t, store)
		var notified []string
		store.SetVoiceRecordErased(func(id string) { notified = append(notified, id) })
		span := DeletedSpan{AudioPath: "recording-source-a.mp3", Start: 2, End: 4, SHA256Before: "a-sha", SHA256After: "after"}
		if err := store.DeleteRefinedSegmentAudio("merged", target.id, target.revision, &span); err != nil {
			t.Fatal(err)
		}
		if want := []string{"merged", "source-a", "source-b"}; !slices.Equal(notified, want) {
			t.Errorf("the cut's delete notified %v, want %v", notified, want)
		}
	})
}
