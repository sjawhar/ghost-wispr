package storage

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Sol's review of #195 at 48ca91a1 left these probes; each failed there. They
// were written on the question log (voice_questions) and now run on the voice
// record's heard rows, which the same erasure covers.

// TestReview195DeleteAfterEarlierSplice fails if a segment delete, after an
// earlier "Delete text and audio" cut ten seconds from the start of the same
// recording, places the segment by its spliced time rather than the time its
// words were said: the room's words heard in it stay, in the record and in
// the database file. The control, with no earlier cut, erases them.
func TestReview195DeleteAfterEarlierSplice(t *testing.T) {
	runParallel(t)
	for _, spliced := range []bool{false, true} {
		name := "original recording control"
		if spliced {
			name = "recording shortened by ten seconds"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "record.db")
			store, err := NewSQLiteStore(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			at := time.Now().UTC().Add(-time.Hour)
			if err := store.CreateSession("s", at); err != nil {
				t.Fatal(err)
			}
			if err := store.EndSession("s", at.Add(time.Minute), "recording.mp3", ""); err != nil {
				t.Fatal(err)
			}
			words := []RefinedWord{
				{RecordingPath: "recording.mp3", RecordingSHA256: "before", Ordinal: 0, Text: "Cut.", Start: 0, End: 10},
				{RecordingPath: "recording.mp3", RecordingSHA256: "before", Ordinal: 1, Text: "Target.", Start: 20, End: 21},
				{RecordingPath: "recording.mp3", RecordingSHA256: "before", Ordinal: 2, Text: "Kept.", Start: 50, End: 51},
			}
			revision, err := store.PublishRefinementAtGeneration("s", RefinedTranscript(words), "test", words, BuildRefinedSegments(words), 0)
			if err != nil {
				t.Fatal(err)
			}
			hearWords(t, store, "s", "deleted-words-marker", at.Add(20200*time.Millisecond), at.Add(20700*time.Millisecond))
			hearWords(t, store, "s", "kept-words-marker", at.Add(50200*time.Millisecond), at.Add(50700*time.Millisecond))
			if got := voiceRecordHeard(t, store); len(got) != 2 {
				t.Fatalf("control: heard rows before the deletes = %q", got)
			}
			if spliced {
				span := DeletedSpan{SessionID: "s", AudioPath: "recording.mp3", Start: 0, End: 10, SHA256Before: "before", SHA256After: "after"}
				if err := store.DeleteRefinedSegmentAudio("s", segmentID(t, store, "s", "Cut."), revision, &span); err != nil {
					t.Fatal(err)
				}
				if err := store.MarkSpliceComplete(&span); err != nil {
					t.Fatal(err)
				}
			}
			session, err := store.GetSession("s")
			if err != nil {
				t.Fatal(err)
			}
			if err := store.DeleteRefinedSegmentText("s", segmentID(t, store, "s", "Target."), session.RefinedRevision); err != nil {
				t.Fatal(err)
			}
			if got := voiceRecordHeard(t, store); len(got) != 1 || got[0] != "heard kept-words-marker" {
				t.Errorf("heard rows after Target's delete = %q, want only the kept one", got)
			}
			for _, suffix := range []string{"", "-wal"} {
				contents, err := os.ReadFile(path + suffix)
				if err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				if bytes.Contains(contents, []byte("deleted-words-marker")) {
					t.Errorf("the deleted words remain in the database file%s", suffix)
				}
			}
		})
	}
}

// TestReview195DelayedInsertCannotRestoreDeletedSegment fails if a heard row
// whose write lands after a delete of the segment its words were heard in is
// stored: the record writes apart from the deletion, so the write can come
// late, and it must not bring back words a person deleted. The control: the
// same row heard outside the deleted segment is stored.
func TestReview195DelayedInsertCannotRestoreDeletedSegment(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	segmentTestSessionWith(t, store, "s", func(time.Time) {})
	session, err := store.GetSession("s")
	if err != nil {
		t.Fatal(err)
	}
	late := func(words string, from time.Duration) VoiceItem {
		at := session.StartedAt.Add(from)
		return spokenItem("s", "heard", "late "+words, at, at.Add(time.Second))
	}
	if err := deleteRefinedTextTestSegment(t, store, "s", segmentID(t, store, "s", "deleted segment words"), TextDeletionSpan{AudioPath: "recording.mp3", Start: 2, End: 4, SHA256: "b"}); err != nil {
		t.Fatal(err)
	}
	if got := voiceRecordHeard(t, store); len(got) != 0 {
		t.Fatalf("control: heard rows after the delete = %q, want none", got)
	}
	_, _, err = store.AddVoiceItem(late("deleted-words-marker", 2500*time.Millisecond))
	for _, heard := range voiceRecordHeard(t, store) {
		if strings.Contains(heard, "deleted-words-marker") {
			t.Fatalf("a late write brought back the deleted segment's words (write error %v): %q", err, heard)
		}
	}
	if _, _, err := store.AddVoiceItem(late("kept-words-marker", 10*time.Second)); err != nil {
		t.Fatalf("control: a heard row outside the deleted segment: %v", err)
	}
	if got := voiceRecordHeard(t, store); len(got) != 1 || got[0] != "late kept-words-marker" {
		t.Errorf("control: heard rows = %q, want the one outside the deleted segment", got)
	}
}
