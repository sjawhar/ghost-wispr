package main

import (
	"context"
	"strings"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// structuredSummaryStore is newDeletionTestStore's session with the raw
// structured reply of a summarizer stored as its summary, completed, as an
// older run stored it, and its transcript generation.
func structuredSummaryStore(t *testing.T) (*storage.SQLiteStore, int64, int) {
	t.Helper()
	store, segmentID, _ := newDeletionTestStore(t, "recording.mp3")
	generation, err := store.DeletionGeneration("session")
	if err != nil {
		t.Fatal(err)
	}
	claim, err := store.StartSummary("session", nil)
	if err != nil {
		t.Fatal(err)
	}
	raw := `{"title":"Bridge talk","summary":"They talked about the bridge."}`
	if err := store.UpdateSummary(claim, storage.SummaryReadAt(generation), storage.SummaryFields{Summary: raw, Preset: "default", SpeakerNames: "{}", Model: "model-old-run"}); err != nil {
		t.Fatalf("store a structured summary: %v", err)
	}
	return store, segmentID, generation
}

// TestARepairKeepsASummaryWrittenWhileItRuns fails if the structured
// summary repair (repairStructuredSummaries) replaces a summary stored after
// it read the structured one, or writes a summary status: a summary started
// after the read keeps running while the repair rewrites the text it read.
// The repair compares the text it read (storage's RepairStructuredSummary)
// and names no status. Control: with nothing written since its read, the
// repair rewrites the summary, keeps it completed and publishes it.
func TestARepairKeepsASummaryWrittenWhileItRuns(t *testing.T) {
	runParallel(t)
	const id = "session"
	for _, tc := range []struct {
		name string
		// since runs after the repair read the session, before its write.
		since  func(t *testing.T, store *storage.SQLiteStore, generation int)
		check  func(t *testing.T, sess storage.Session, repaired int, published []string)
		before string
	}{
		{name: "a summary stored since", since: func(t *testing.T, store *storage.SQLiteStore, generation int) {
			claim, err := store.StartSummary(id, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.UpdateSummary(claim, storage.SummaryReadAt(generation), storage.SummaryFields{Title: "Newer title", Summary: "The newer summary.", Preset: "default", SpeakerNames: "{}", Model: "model-new"}); err != nil {
				t.Fatal(err)
			}
		}, check: func(t *testing.T, sess storage.Session, repaired int, published []string) {
			if sess.Summary != "The newer summary." || sess.Title != "Newer title" || sess.SummaryStatus != storage.SummaryCompleted || repaired != 0 || len(published) != 0 {
				t.Errorf("after a summary stored while the repair ran: %q %q (%s), repaired %d, published %v; want the newer summary kept, nothing repaired or published", sess.Title, sess.Summary, sess.SummaryStatus, repaired, published)
			}
		}},
		{name: "a summary started since", since: func(t *testing.T, store *storage.SQLiteStore, _ int) {
			if _, err := store.StartSummary(id, nil); err != nil {
				t.Fatal(err)
			}
		}, check: func(t *testing.T, sess storage.Session, repaired int, published []string) {
			if sess.SummaryStatus != storage.SummaryRunning {
				t.Errorf("after a summary started while the repair ran, its status is %q; want it running: the repair writes no status", sess.SummaryStatus)
			}
			if sess.Summary != "They talked about the bridge." || repaired != 1 || len(published) != 1 {
				t.Errorf("the repair over a running summary left %q, repaired %d, published %v; want the text it read repaired and published once", sess.Summary, repaired, published)
			}
		}},
		{name: "control: nothing since", check: func(t *testing.T, sess storage.Session, repaired int, published []string) {
			if sess.Summary != "They talked about the bridge." || sess.Title != "Bridge talk" || sess.SummaryStatus != storage.SummaryCompleted || repaired != 1 || len(published) != 1 {
				t.Errorf("control: the repair left %q %q (%s), repaired %d, published %v; want the readable summary and its title, completed, published once", sess.Title, sess.Summary, sess.SummaryStatus, repaired, published)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, _, generation := structuredSummaryStore(t)
			hooked := &writeHookStore{SQLiteStore: store}
			if tc.since != nil {
				hooked.beforeWrite = func() { tc.since(t, store, generation) }
			}
			var published []string
			repaired, err := repairStructuredSummaries(context.Background(), hooked, func(id string) { published = append(published, id) })
			if err != nil {
				t.Fatalf("repair: %v", err)
			}
			sess, err := store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			tc.check(t, sess, repaired, published)
		})
	}
}

// titleHookStore runs between (once) after the title backfill read a
// session's segments, before its write.
type titleHookStore struct {
	*storage.SQLiteStore
	between func()
}

func (s *titleHookStore) GetSegments(sessionID string) ([]transcribe.Segment, error) {
	segments, err := s.SQLiteStore.GetSegments(sessionID)
	if s.between != nil {
		between := s.between
		s.between = nil
		between()
	}
	return segments, err
}

// TestTheTitleBackfillFillsOnlyAnEmptyTitleOfCurrentText fails if the
// start's title backfill (backfillEmptyTitles) writes a title over one a
// person gave the session after the backfill read it, or writes a title
// made from text a segment deletion changed after the read (storage's
// FillEmptyTitle: an empty title, at the generation read before the
// segments). Control: a session with no title, and no change since the
// read, gets a title made from its words.
func TestTheTitleBackfillFillsOnlyAnEmptyTitleOfCurrentText(t *testing.T) {
	runParallel(t)
	const id = "session"
	for _, tc := range []struct {
		name    string
		between func(t *testing.T, store *storage.SQLiteStore, segmentID int64)
		check   func(t *testing.T, title string, filled int)
	}{
		{name: "a person's title since", between: func(t *testing.T, store *storage.SQLiteStore, _ int64) {
			if err := store.UpdateTitle(id, "A person's title"); err != nil {
				t.Fatal(err)
			}
		}, check: func(t *testing.T, title string, filled int) {
			if title != "A person's title" || filled != 0 {
				t.Errorf("after a person titled the session while the backfill ran: title %q, filled %d; want the person's title kept, none filled", title, filled)
			}
		}},
		{name: "a segment deletion since", between: func(t *testing.T, store *storage.SQLiteStore, segmentID int64) {
			if err := deleteRefinedAudioForTest(t, store, id, segmentID, &storage.DeletedSpan{AudioPath: "recording.mp3", Start: 1, End: 2, SHA256Before: "before", SHA256After: "after"}); err != nil {
				t.Fatal(err)
			}
		}, check: func(t *testing.T, title string, filled int) {
			if title != "" || filled != 0 {
				t.Errorf("after a segment deletion while the backfill ran: title %q, filled %d; want no title written from the text read before the deletion", title, filled)
			}
		}},
		{name: "control: nothing since", check: func(t *testing.T, title string, filled int) {
			if strings.TrimSpace(title) == "" || filled != 1 {
				t.Errorf("control: the backfill left title %q, filled %d; want a title made from the words, one filled", title, filled)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, segmentID, _ := newDeletionTestStore(t, "recording.mp3")
			if sess, err := store.GetSession(id); err != nil || sess.Title != "" {
				t.Fatalf("the session starts with title %q (%v); want none", sess.Title, err)
			}
			hooked := &titleHookStore{SQLiteStore: store}
			if tc.between != nil {
				hooked.between = func() { tc.between(t, store, segmentID) }
			}
			filled := backfillEmptyTitles(hooked)
			sess, err := store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			tc.check(t, sess.Title, filled)
		})
	}
}
