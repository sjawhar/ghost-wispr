package storage

import (
	"path/filepath"
	"testing"
	"time"
)

func TestReplyAnnouncementClaimIsDurableAndAtomic(t *testing.T) {
	runParallel(t)
	path := filepath.Join(t.TempDir(), "voice.db")
	store, err := openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	recordSessions(t, store, "active")
	id := addVoiceItem(t, store, VoiceItem{SessionID: "active", At: recordStarted, Kind: "reply", EventID: "reply", Held: true})
	const n = 8
	start := make(chan struct{})
	type result struct {
		claimed bool
		err     error
	}
	results := make(chan result, n)
	for range n {
		go func() {
			<-start
			claimed, err := store.MarkVoiceReplyAnnounced(id, recordStarted)
			results <- result{claimed, err}
		}()
	}
	close(start)
	claims := 0
	for range n {
		r := <-results
		if r.err != nil {
			t.Fatal(r.err)
		}
		if r.claimed {
			claims++
		}
	}
	if claims != 1 {
		t.Fatalf("got %d claims, want one", claims)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	row, found, err := store.VoiceReplyByEvent("reply")
	if err != nil || !found || row.AnnouncedAt == nil || !row.AnnouncedAt.Equal(recordStarted) {
		t.Fatalf("reopened reply = %+v, found %v, error %v", row, found, err)
	}
	if claimed, err := store.MarkVoiceReplyAnnounced(id, recordStarted.Add(time.Minute)); err != nil || claimed {
		t.Fatalf("reopened claim = %v, %v", claimed, err)
	}
}

func TestReplyAnnouncementClaimRefusesEndedOrErasedSessions(t *testing.T) {
	runParallel(t)
	for _, deleted := range []bool{false, true} {
		name := "ended"
		if deleted {
			name = "deleted"
		}
		t.Run(name, func(t *testing.T) {
			store := newTestSQLiteStore(t)
			recordSessions(t, store, "session")
			id := addVoiceItem(t, store, VoiceItem{SessionID: "session", At: recordStarted, Kind: "reply", EventID: "reply", Held: true})
			if deleted {
				if _, err := store.DB().Exec(`DELETE FROM sessions WHERE id = ?`, "session"); err != nil {
					t.Fatal(err)
				}
			} else if err := store.EndSession("session", recordStarted.Add(time.Minute), "", ""); err != nil {
				t.Fatal(err)
			}
			if claimed, err := store.MarkVoiceReplyAnnounced(id, recordStarted); err != nil || claimed {
				t.Fatalf("claim after %s = %v, %v", name, claimed, err)
			}
		})
	}
}

func TestAnnouncementColumnMigratesLegacyRows(t *testing.T) {
	runParallel(t)
	path := filepath.Join(t.TempDir(), "voice.db")
	store, err := openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	recordSessions(t, store, "active")
	id := addVoiceItem(t, store, VoiceItem{SessionID: "active", At: recordStarted, Kind: "reply", EventID: "reply", Held: true})
	if _, err := store.DB().Exec(`ALTER TABLE voice_record DROP COLUMN announced_at`); err != nil {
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
	row, found, err := store.VoiceReplyByEvent("reply")
	if err != nil || !found || row.ID != id || row.AnnouncedAt != nil {
		t.Fatalf("migrated reply = %+v, found %v, error %v", row, found, err)
	}
	if claimed, err := store.MarkVoiceReplyAnnounced(id, recordStarted); err != nil || !claimed {
		t.Fatalf("migrated claim = %v, %v", claimed, err)
	}
}

func TestAnnouncementClaimRespectsErasureOfLegacyDuplicate(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	recordSessions(t, store, "old", "new")
	id := addVoiceItem(t, store, VoiceItem{SessionID: "old", At: recordStarted, Kind: "reply", EventID: "event", Held: true})
	duplicate := addVoiceItem(t, store, VoiceItem{SessionID: "new", At: recordStarted, Kind: "reply", Held: true})
	if _, err := store.DB().Exec(`INSERT INTO voice_reply_duplicate_events(voice_record_id, event_id) VALUES(?, ?)`, duplicate, "event"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`DELETE FROM voice_record WHERE id = ?`, duplicate); err != nil {
		t.Fatal(err)
	}
	if claimed, err := store.MarkVoiceReplyAnnounced(id, recordStarted); err != nil || claimed {
		t.Fatalf("claim after duplicate erasure = %v, %v", claimed, err)
	}
}
