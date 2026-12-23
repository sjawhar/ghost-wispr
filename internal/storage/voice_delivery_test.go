package storage

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

type deliverySetter interface {
	SetVoiceDelivery(id int64, text, status string, held bool, exchange int, speech uint64, from, to time.Time) (bool, error)
}

func TestSetVoiceDeliveryChangesOnlyPendingRows(t *testing.T) {
	store := newTestSQLiteStore(t)
	recordSessions(t, store, "s")
	set, ok := any(store).(deliverySetter)
	if !ok {
		t.Fatal("store cannot decide a pending voice delivery")
	}
	from, to := recordStarted.Add(time.Second), recordStarted.Add(2*time.Second)
	makeItem := func(kind, status string) int64 {
		item := spokenItem("s", kind, "before", from, to)
		item.Status = status
		return addVoiceItem(t, store, item)
	}
	pending := makeItem("said", "delivery_pending")
	unknown := makeItem("said", "delivery_unknown")
	heard := makeItem("heard", "delivery_pending")
	if changed, err := set.SetVoiceDelivery(pending, "confirmed", "", false, 1, 0, from, to); err != nil || !changed {
		t.Fatalf("confirm pending: changed=%t err=%v", changed, err)
	}
	for _, id := range []int64{pending, unknown, heard, 123456} {
		if changed, err := set.SetVoiceDelivery(id, "incorrect", "delivery_held", true, 1, 0, from, to); err != nil || changed {
			t.Errorf("redecide %d: changed=%t err=%v", id, changed, err)
		}
	}
	items, err := store.VoiceItems("s")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 || items[0].Text != "confirmed" || items[0].Status != "" || items[0].Held || items[1].Text != "before" || items[1].Status != "delivery_unknown" || items[2].Text != "before" {
		t.Fatalf("unexpected rows after decisions: %+v", items)
	}
}

func TestHeldDeliveryAfterSessionEndStaysUnheld(t *testing.T) {
	store := newTestSQLiteStore(t)
	recordSessions(t, store, "s")
	set, ok := any(store).(deliverySetter)
	if !ok {
		t.Fatal("store cannot decide a pending voice delivery")
	}
	item := spokenItem("s", "said", "not yet", recordStarted.Add(time.Second), recordStarted.Add(2*time.Second))
	item.Status = "delivery_pending"
	id := addVoiceItem(t, store, item)
	if err := store.EndSession("s", recordStarted.Add(time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	if changed, err := set.SetVoiceDelivery(id, "late result", "delivery_held", true, 1, 0, *item.HeardFrom, *item.HeardTo); err != nil || !changed {
		t.Fatalf("decide after session end: changed=%t err=%v", changed, err)
	}
	items, err := store.VoiceItems("s")
	if err != nil || len(items) != 1 || items[0].Status != "delivery_held" || items[0].Held || items[0].Text != "late result" {
		t.Fatalf("ended-session delivery = %+v, err=%v", items, err)
	}
}

func TestMigrationKeepsHeldSaidDistinctAfterSessionEnds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "voice.db")
	store, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	recordSessions(t, store, "active", "ended")
	for _, id := range []string{"active", "ended"} {
		item := spokenItem(id, "said", id, recordStarted.Add(time.Second), recordStarted.Add(2*time.Second))
		item.Held = true
		addVoiceItem(t, store, item)
	}
	if _, err := store.DB().Exec(`UPDATE sessions SET status = 'ended' WHERE id = 'ended'; DELETE FROM migrations WHERE name IN ('held-said-delivery', 'clear-ended-session-held-results')`); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	for id, held := range map[string]bool{"active": true, "ended": false} {
		items, err := store.VoiceItems(id)
		if err != nil || len(items) != 1 || items[0].Status != "delivery_held" || items[0].Held != held {
			t.Fatalf("%s after migration: %+v, %v", id, items, err)
		}
	}
}

type movingDeliverySetter interface {
	SetVoiceDelivery(int64, string, string, bool, int, uint64, time.Time, time.Time) (bool, error)
}

// TestDeliveryMovesAConfirmedRowToItsFinalExchange fails if a decision
// leaves a row written while pending at the exchange, speech or heard span
// its first words had, and not its final speech's, or if a speech the
// Deepgram agent numbers from 1<<63 does not round-trip.
func TestDeliveryMovesAConfirmedRowToItsFinalExchange(t *testing.T) {
	store := newTestSQLiteStore(t)
	recordSessions(t, store, "s")
	set, ok := any(store).(movingDeliverySetter)
	if !ok {
		t.Fatal("delivery updates cannot move the row to its final exchange")
	}
	from, to := recordStarted.Add(time.Second), recordStarted.Add(2*time.Second)
	item := spokenItem("s", "said", "pending", from, to)
	item.Status, item.Speech = "delivery_pending", 1<<63+7
	id := addVoiceItem(t, store, item)
	if items, err := store.VoiceItems("s"); err != nil || len(items) != 1 || items[0].Speech != 1<<63+7 {
		t.Fatalf("control: the pending row = %+v, err=%v, want speech 1<<63+7", items, err)
	}
	newFrom, newTo := recordStarted.Add(10*time.Second), recordStarted.Add(11*time.Second)
	if changed, err := set.SetVoiceDelivery(id, "confirmed", "", false, 2, 9, newFrom, newTo); err != nil || !changed {
		t.Fatalf("move decision: changed=%t err=%v", changed, err)
	}
	items, err := store.VoiceItems("s")
	if err != nil || len(items) != 1 || items[0].ID != id || items[0].Exchange != 2 || items[0].Speech != 9 ||
		items[0].Text != "confirmed" || items[0].Status != "" ||
		!items[0].HeardFrom.Equal(newFrom) || !items[0].HeardTo.Equal(newTo) {
		t.Fatalf("moved row = %+v, err=%v", items, err)
	}
}

func TestDeliveryRefusesMoveIntoAnErasedSpan(t *testing.T) {
	store := newTestSQLiteStore(t)
	var started time.Time
	segmentTestSessionWith(t, store, "s", func(at time.Time) { started = at })
	set, ok := any(store).(movingDeliverySetter)
	if !ok {
		t.Fatal("delivery updates cannot move the row to its final exchange")
	}
	from, to := started.Add(10*time.Second), started.Add(11*time.Second)
	item := spokenItem("s", "said", "not erased", from, to)
	item.Status = "delivery_pending"
	id := addVoiceItem(t, store, item)
	deleted := segmentID(t, store, "s", "deleted segment words")
	if err := deleteRefinedTextTestSegment(t, store, "s", deleted, TextDeletionSpan{AudioPath: "recording.mp3", Start: 2, End: 4, SHA256: "b"}); err != nil {
		t.Fatal(err)
	}
	erasedFrom, erasedTo := started.Add(2500*time.Millisecond), started.Add(3500*time.Millisecond)
	if changed, err := set.SetVoiceDelivery(id, "must not enter erased span", "", false, 2, 0, erasedFrom, erasedTo); changed || !errors.Is(err, ErrVoiceItemErased) {
		t.Fatalf("move into erased span: changed=%t err=%v", changed, err)
	}
	items, err := store.VoiceItems("s")
	if err != nil || len(items) != 1 || items[0].ID != id || items[0].Text != "not erased" ||
		items[0].Status != "delivery_pending" || items[0].Exchange != 1 {
		t.Fatalf("refused move changed source row: %+v, err=%v", items, err)
	}
}

// No conversation survives a restart, so startup recovery decides every
// pending row unknown. Confirmed, unknown and held rows keep their status; a
// stale session's held flag clears as it ends.
func TestRecoveryFinalizesOrphanedDelivery(t *testing.T) {
	for _, status := range []string{"", VoiceDeliveryUnknown, VoiceDeliveryHeld, VoiceDeliveryPending} {
		name := status
		if name == "" {
			name = "confirmed_control"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "voice.db")
			store, err := NewSQLiteStore(path)
			if err != nil {
				t.Fatal(err)
			}
			from := time.Now().UTC().Add(-time.Minute)
			to := from.Add(time.Second)
			if err := store.CreateSession("s", from.Add(-time.Minute)); err != nil {
				t.Fatal(err)
			}
			if _, inserted, err := store.AddVoiceItem(VoiceItem{SessionID: "s", Exchange: 1, At: from, HeardFrom: &from, HeardTo: &to,
				Kind: "said", Text: "Persisted words.", Status: status, Held: status == VoiceDeliveryHeld}); err != nil || !inserted {
				t.Fatalf("inserted=%t err=%v", inserted, err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			store, err = NewSQLiteStore(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			if rows, err := store.VoiceItems("s"); err != nil || len(rows) != 1 || rows[0].Status != status {
				t.Fatalf("control: opening the database changed the row: %+v, %v", rows, err)
			}
			if ids, err := store.RecoverStaleSessions(t.TempDir(), ""); err != nil || len(ids) != 1 {
				t.Fatalf("recovered=%v err=%v", ids, err)
			}
			rows, err := store.VoiceItems("s")
			if err != nil || len(rows) != 1 {
				t.Fatalf("rows=%v err=%v", rows, err)
			}
			want := status
			if status == VoiceDeliveryPending {
				want = VoiceDeliveryUnknown
			}
			if rows[0].Status != want || rows[0].Held {
				t.Fatalf("after recovery: status=%q held=%t; want status=%q held=false", rows[0].Status, rows[0].Held, want)
			}
		})
	}
}

// A session ended before the restart leaves no stale session to recover, but
// its pending row lost its conversation too.
func TestRecoveryFinalizesPendingRowOfAnEndedSession(t *testing.T) {
	store := newTestSQLiteStore(t)
	recordSessions(t, store, "s")
	item := spokenItem("s", "said", "pending", recordStarted.Add(time.Second), recordStarted.Add(2*time.Second))
	item.Status = VoiceDeliveryPending
	addVoiceItem(t, store, item)
	if err := store.EndSession("s", recordStarted.Add(time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	if ids, err := store.RecoverStaleSessions(t.TempDir(), ""); err != nil || len(ids) != 0 {
		t.Fatalf("control: recovered=%v err=%v, want none", ids, err)
	}
	rows, err := store.VoiceItems("s")
	if err != nil || len(rows) != 1 || rows[0].Status != VoiceDeliveryUnknown {
		t.Fatalf("ended session's pending row after recovery: %+v, %v", rows, err)
	}
}
