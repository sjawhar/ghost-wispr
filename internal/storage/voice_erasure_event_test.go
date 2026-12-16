package storage

import (
	"testing"
	"time"
)

func TestSegmentErasureNotifiesAfterCommit(t *testing.T) {
	runParallel(t)
	for _, audio := range []bool{false, true} {
		name := "text"
		if audio {
			name = "text and audio"
		}
		t.Run(name, func(t *testing.T) {
			store := newTestSQLiteStore(t)
			segmentTestSessionWith(t, store, "s", func(started time.Time) {
				addVoiceItem(t, store, spokenItem("s", "said", "erased answer", started.Add(2500*time.Millisecond), started.Add(3500*time.Millisecond)))
			})
			var sessions []string
			store.SetVoiceRecordErased(func(id string) {
				sessions = append(sessions, id)
				rows, err := store.VoiceItems(id)
				if err != nil || len(rows) != 0 {
					t.Errorf("notification preceded committed erasure: rows=%+v err=%v", rows, err)
				}
			})
			// A refused transaction must not claim that anything was erased.
			if err := store.DeleteRefinedSegmentText("s", -1, 1); err == nil {
				t.Fatal("control deletion was not refused")
			}
			if len(sessions) != 0 {
				t.Fatalf("refusal notified %v", sessions)
			}
			id := segmentID(t, store, "s", "deleted segment words")
			var err error
			if audio {
				err = deleteRefinedAudioTestSegment(t, store, "s", id, DeletedSpan{AudioPath: "recording.mp3", Start: 2, End: 4, SHA256Before: "b", SHA256After: "a"})
			} else {
				err = deleteRefinedTextTestSegment(t, store, "s", id, TextDeletionSpan{AudioPath: "recording.mp3", Start: 2, End: 4, SHA256: "b"})
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(sessions) != 1 || sessions[0] != "s" {
				t.Fatalf("committed erasure notified %v, want [s]", sessions)
			}
		})
	}
}

func TestUntimedErasureNotifiesMergedAndSourcePages(t *testing.T) {
	runParallel(t)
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
	addVoiceItem(t, store, spokenItem("source", "said", "erased answer", recordStarted, recordStarted.Add(time.Second)))
	if err := store.MergeSessions("merged", []string{"source", "other"}, recordStarted, recordStarted.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	notified := map[string]bool{}
	store.SetVoiceRecordErased(func(id string) {
		notified[id] = true
		rows, err := store.VoiceItems("source")
		if err != nil || len(rows) != 0 {
			t.Errorf("notification preceded source erasure: rows=%+v err=%v", rows, err)
		}
	})
	if err := store.DeleteRefinedSegmentText("merged", segmentID(t, store, "merged", "source words"), 0); err != nil {
		t.Fatal(err)
	}
	if !notified["merged"] || !notified["source"] {
		t.Fatalf("untimed source erasure notified %v, want merged and source pages", notified)
	}
}
