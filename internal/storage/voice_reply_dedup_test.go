package storage

import (
	"errors"
	"path/filepath"
	"reflect"
	"testing"
)

func TestReplyEventIsUniqueAcrossRecordingSessions(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	recordSessions(t, store, "old", "new")
	original := VoiceItem{SessionID: "old", At: recordStarted, Kind: "reply", EventID: "evt-one", Text: "first reply", Held: true}
	id := addVoiceItem(t, store, original)
	retry := original
	retry.SessionID = "new"
	got, inserted, err := store.AddVoiceItem(retry)
	if err != nil || inserted || got != id {
		t.Fatalf("redelivery = id %d, inserted %v, err %v; want original id %d", got, inserted, err, id)
	}
	row, found, err := store.VoiceReplyByEvent("evt-one")
	if err != nil || !found || row.ID != id || row.SessionID != "old" {
		t.Fatalf("reply lookup = %+v, %v, %v; want original row", row, found, err)
	}
	if rows := voiceRecordRows(t, store); len(rows) != 1 {
		t.Fatalf("redelivery left %d rows, want one", len(rows))
	}
}

func TestConcurrentReplyEventsAreStoredOnce(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	recordSessions(t, store, "old", "new")
	type result struct {
		id       int64
		inserted bool
		err      error
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	for _, session := range []string{"old", "new"} {
		go func() {
			<-start
			id, inserted, err := store.AddVoiceItem(VoiceItem{SessionID: session, At: recordStarted, Kind: "reply", EventID: "evt-race"})
			results <- result{id, inserted, err}
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first.err != nil || second.err != nil || first.id != second.id || first.inserted == second.inserted {
		t.Fatalf("concurrent deliveries = %+v, %+v; want one insert and one duplicate", first, second)
	}
}

func TestDeletedReplyEventCannotBeStoredAgain(t *testing.T) {
	runParallel(t)
	for _, deletion := range []string{"session", "reply row"} {
		t.Run(deletion, func(t *testing.T) {
			store := newTestSQLiteStore(t)
			recordSessions(t, store, "old", "new")
			item := VoiceItem{SessionID: "old", At: recordStarted, Kind: "reply", EventID: "evt-deleted", Text: "deleted text", Held: true}
			addVoiceItem(t, store, item)
			if deletion == "session" {
				if err := store.EndSession("old", recordStarted, "", ""); err != nil {
					t.Fatal(err)
				}
				if _, err := store.DeleteSession("old", t.TempDir()); err != nil {
					t.Fatal(err)
				}
			} else if _, err := store.DB().Exec(`DELETE FROM voice_record WHERE session_id = 'old' AND kind = 'reply'`); err != nil {
				t.Fatal(err)
			}
			_, found, err := store.VoiceReplyByEvent(item.EventID)
			if found || !errors.Is(err, ErrVoiceItemErased) {
				t.Fatalf("deleted reply lookup: found %v, err %v; want erased", found, err)
			}
			item.SessionID = "new"
			if id, inserted, err := store.AddVoiceItem(item); inserted || !errors.Is(err, ErrVoiceItemErased) {
				t.Fatalf("deleted reply redelivery = %d, %v, %v; want erased", id, inserted, err)
			}
			item.EventID = "evt-other"
			addVoiceItem(t, store, item)
			if rows := voiceRecordRows(t, store); len(rows) != 1 {
				t.Fatalf("record = %v; want only the new-event control", rows)
			}
		})
	}
}

func TestReplyEventIndexMigratesFromSessionScopedIndex(t *testing.T) {
	runParallel(t)
	path := filepath.Join(t.TempDir(), "voice.db")
	store, err := openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	recordSessions(t, store, "old", "new")
	item := VoiceItem{SessionID: "old", At: recordStarted, Kind: "reply", EventID: "evt-migrated", Text: "kept"}
	id := addVoiceItem(t, store, item)
	if _, err := store.DB().Exec(`
		DROP INDEX idx_voice_record_reply_event;
		CREATE UNIQUE INDEX idx_voice_record_reply_event ON voice_record(session_id, event_id) WHERE kind = 'reply';
		DELETE FROM migrations WHERE name = 'voice-reply-events-global';
	`); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	item.SessionID = "new"
	if got, inserted, err := store.AddVoiceItem(item); err != nil || inserted || got != id {
		t.Fatalf("after migration redelivery = %d, %v, %v; want %d and no insert", got, inserted, err, id)
	}
}

func TestDeletedReplyEventStaysErasedAfterRestart(t *testing.T) {
	runParallel(t)
	path := filepath.Join(t.TempDir(), "voice.db")
	store, err := openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	recordSessions(t, store, "old", "new")
	item := VoiceItem{SessionID: "old", At: recordStarted, Kind: "reply", EventID: "evt-erased", Text: "erased"}
	addVoiceItem(t, store, item)
	if _, err := store.DB().Exec(`DELETE FROM voice_record WHERE event_id = ?`, item.EventID); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	item.SessionID = "new"
	if id, inserted, err := store.AddVoiceItem(item); inserted || !errors.Is(err, ErrVoiceItemErased) {
		t.Fatalf("after restart redelivery = %d, %v, %v; want erased", id, inserted, err)
	}
}

// Old session-scoped uniqueness allowed the same event in two meetings.
// Migration must retain both rows and their event IDs, but route a redelivery
// to the first row. Deleting either row must tombstone the event.
func TestReplyMigrationPreservesCrossSessionDuplicates(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		deleted string
		session bool
	}{{"old", false}, {"new", false}, {"old", true}, {"new", true}} {
		name := tc.deleted + "-row"
		if tc.session {
			name = tc.deleted + "-session"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "voice.db")
			store, err := openTestStore(path)
			if err != nil {
				t.Fatal(err)
			}
			recordSessions(t, store, "old", "new", "later")
			if _, err := store.DB().Exec(`
				DROP INDEX idx_voice_record_reply_event;
				CREATE UNIQUE INDEX idx_voice_record_reply_event ON voice_record(session_id, event_id) WHERE kind = 'reply';
				DELETE FROM migrations WHERE name = 'voice-reply-events-global';
			`); err != nil {
				t.Fatal(err)
			}
			first := VoiceItem{SessionID: "old", At: recordStarted, Kind: "reply", EventID: "same-event", Text: "original words"}
			firstID := addVoiceItem(t, store, first)
			second := first
			second.SessionID, second.Text = "new", "different preserved words"
			secondID := addVoiceItem(t, store, second)
			beforeOld, err := store.VoiceItems("old")
			if err != nil {
				t.Fatal(err)
			}
			beforeNew, err := store.VoiceItems("new")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.DB().Exec(`ALTER TABLE voice_record DROP COLUMN announced_at`); err != nil {
				t.Fatal(err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			store, err = openTestStore(path)
			if err != nil {
				t.Fatalf("open old database with legal duplicates: %v", err)
			}
			t.Cleanup(func() { _ = store.Close() })
			for id, before := range map[string][]VoiceItem{"old": beforeOld, "new": beforeNew} {
				after, err := store.VoiceItems(id)
				if err != nil || !reflect.DeepEqual(after, before) {
					t.Fatalf("%s rows after migration = %+v, %v; want %+v", id, after, err, before)
				}
			}
			first.SessionID = "later"
			if got, inserted, err := store.AddVoiceItem(first); err != nil || inserted || got != firstID {
				t.Fatalf("redelivery = %d, %v, %v; want original %d", got, inserted, err, firstID)
			}
			deleteID := firstID
			if tc.deleted == "new" {
				deleteID = secondID
			}
			if tc.session {
				_, err = store.DB().Exec(`DELETE FROM sessions WHERE id = ?`, tc.deleted)
			} else {
				_, err = store.DB().Exec(`DELETE FROM voice_record WHERE id = ?`, deleteID)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			store, err = openTestStore(path)
			if err != nil {
				t.Fatal(err)
			}
			if _, inserted, err := store.AddVoiceItem(first); inserted || !errors.Is(err, ErrVoiceItemErased) {
				t.Fatalf("redelivery after deletion = inserted %v, %v; want erased", inserted, err)
			}
			kept := "old"
			if tc.deleted == "old" {
				kept = "new"
			}
			rows, err := store.VoiceItems(kept)
			if err != nil || len(rows) != 1 || rows[0].EventID != "same-event" {
				t.Fatalf("other row after deletion = %+v, %v; want it intact", rows, err)
			}
		})
	}
}
