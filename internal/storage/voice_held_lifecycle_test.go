package storage

import (
	"path/filepath"
	"testing"
	"time"
)

// An end must clear held results in its own transaction, even when the voice
// loop has already closed or no loop exists during crash recovery.
func TestSessionEndAndRecoveryClearHeldAtomically(t *testing.T) {
	runParallel(t)
	for _, mode := range []string{"end", "recovery"} {
		t.Run(mode, func(t *testing.T) {
			store := newTestSQLiteStore(t)
			recordSessions(t, store, "ending", "other")
			for _, id := range []string{"ending", "other"} {
				addVoiceItem(t, store, VoiceItem{SessionID: id, At: recordStarted, Kind: "reply", Text: id, Held: true})
			}
			if mode == "recovery" {
				// Recovery ends all active sessions; leave the control ended with a
				// held row as an old database could have left it.
				if _, err := store.DB().Exec(`UPDATE sessions SET status = 'ended' WHERE id = 'other'`); err != nil {
					t.Fatal(err)
				}
			}
			end := func() error {
				if mode == "end" {
					return store.EndSession("ending", recordStarted.Add(time.Minute), "", "session_ended")
				}
				_, err := store.RecoverStaleSessions(t.TempDir(), "session_ended")
				return err
			}
			if _, err := store.DB().Exec(`CREATE TRIGGER refuse_held_clear BEFORE UPDATE OF held ON voice_record WHEN OLD.session_id = 'ending' BEGIN SELECT RAISE(ABORT, 'held clear refused'); END`); err != nil {
				t.Fatal(err)
			}
			if err := end(); err == nil {
				t.Fatal("end succeeded when held cleanup was refused")
			}
			sess, err := store.GetSession("ending")
			if err != nil || sess.Status != SessionActive {
				t.Fatalf("failed end left session %+v, %v; want active", sess, err)
			}
			var queued int
			if err := store.DB().QueryRow(`SELECT COUNT(*) FROM envoy_lifecycle_events WHERE session_id = 'ending' AND event_type = 'session_ended'`).Scan(&queued); err != nil || queued != 0 {
				t.Fatalf("failed end queued %d lifecycle events, %v; want none", queued, err)
			}
			if _, err := store.DB().Exec(`DROP TRIGGER refuse_held_clear`); err != nil {
				t.Fatal(err)
			}
			if err := end(); err != nil {
				t.Fatal(err)
			}
			for id, want := range map[string]bool{"ending": false, "other": true} {
				items, err := store.VoiceItems(id)
				if err != nil || len(items) != 1 || items[0].Held != want {
					t.Fatalf("%s items = %+v, %v; want one row held=%v", id, items, err, want)
				}
			}
			// A delayed write that began before the end cannot recreate a hold.
			addVoiceItem(t, store, VoiceItem{SessionID: "ending", At: recordStarted, Kind: "reply", Text: "late", Held: true})
			items, err := store.VoiceItems("ending")
			if err != nil || len(items) != 2 || items[1].Held {
				t.Fatalf("late items = %+v, %v; want the late row unheld", items, err)
			}
		})
	}
}

func TestUpgradeClearsHeldResultsOfAlreadyEndedSessions(t *testing.T) {
	runParallel(t)
	path := filepath.Join(t.TempDir(), "voice.db")
	store, err := openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	recordSessions(t, store, "ended", "active")
	for _, id := range []string{"ended", "active"} {
		addVoiceItem(t, store, VoiceItem{SessionID: id, At: recordStarted, Kind: "reply", Text: id, Held: true})
	}
	if _, err := store.DB().Exec(`UPDATE sessions SET status = 'ended' WHERE id = 'ended'; DELETE FROM migrations WHERE name = 'clear-ended-session-held-results'`); err != nil {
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
	for id, held := range map[string]bool{"ended": false, "active": true} {
		items, err := store.VoiceItems(id)
		if err != nil || len(items) != 1 || items[0].Held != held {
			t.Fatalf("%s items after upgrade = %+v, %v; want held=%v", id, items, err, held)
		}
	}
}
