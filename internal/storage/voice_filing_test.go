package storage

import (
	"slices"
	"testing"
)

// TestAVoiceFilingIsKeptExactlyUntilItsAnswerIsRecorded fails if a filing
// begun is not listed back field for field with its act and, once its row
// holds Dispatch's answer, that answer, if an item with one does not read
// unresolved to the claim rule while an item without one does, if an ended
// filing stays listed or keeps its item unresolved, or if a filing outlives
// its voice record row or a deletion in its meeting.
func TestAVoiceFilingIsKeptExactlyUntilItsAnswerIsRecorded(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := endedMeetingWith(t, store, "s1", "We plan the rollout.")
	storeTestNotes(t, store, &m)
	item, err := store.RecordItem(ctx, m.ID, Item{Kind: ItemAction, Text: "Draft the rollout checklist", Owner: "Mara"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := store.RecordItem(ctx, m.ID, Item{Kind: ItemAction, Text: "Order the badges", Owner: "Mara"})
	if err != nil {
		t.Fatal(err)
	}
	row := func(act string) int64 {
		t.Helper()
		id, inserted, err := store.AddVoiceItem(VoiceItem{SessionID: "s1", Exchange: 1, At: meetingClock, Kind: "write", Name: "file_item", Act: act, Status: "held", Target: "SANDBOX", Text: "Action item from the meeting."})
		if err != nil || !inserted {
			t.Fatalf("voice row = %d, %v, %v", id, inserted, err)
		}
		return id
	}
	unresolved := func(id int64) bool {
		t.Helper()
		var n int
		if err := store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM meeting_items WHERE id = ? AND `+unresolvedVoiceFiling, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}
	kept := func() int {
		t.Helper()
		var n int
		if err := store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM voice_filings`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	first := VoiceFiling{VoiceItem: row("a1"), ItemID: item, IdempotencyKey: "5b0c7d2e-1f6a-4e83-9a41-6c2f0d9b8e17", Project: "SANDBOX", Title: "Draft the rollout checklist", Parent: "SANDBOX-1", Body: "Action item from the meeting.\n\nwritten by Ghost Wispr"}
	if err := store.BeginVoiceFiling(ctx, &first); err != nil {
		t.Fatal(err)
	}
	listed, err := store.VoiceFilings(ctx)
	want := first
	want.SessionID, want.Act = "s1", "a1"
	if err != nil || !slices.Equal(listed, []VoiceFiling{want}) {
		t.Fatalf("VoiceFilings = %+v, %v; want %+v", listed, err, want)
	}
	if !unresolved(item) || unresolved(other) {
		t.Fatalf("unresolved: the item with a filing %v, without %v; want true, false", unresolved(item), unresolved(other))
	}
	if err := store.BeginVoiceFiling(ctx, &first); err == nil {
		t.Fatal("a second filing begun for one voice record row was taken")
	}
	if err := store.SetVoiceItem(first.VoiceItem, &VoiceItemUpdate{Status: "ok", Link: "dispatch://SANDBOX-9"}); err != nil {
		t.Fatal(err)
	}
	want.Link = "dispatch://SANDBOX-9"
	if listed, err := store.VoiceFilings(ctx); err != nil || !slices.Equal(listed, []VoiceFiling{want}) || !unresolved(item) {
		t.Fatalf("with the answer on its row: VoiceFilings = %+v, %v, unresolved %v; want %+v, true", listed, err, unresolved(item), want)
	}

	if err := store.EndVoiceFiling(ctx, first.VoiceItem); err != nil {
		t.Fatal(err)
	}
	if listed, err := store.VoiceFilings(ctx); err != nil || len(listed) != 0 || unresolved(item) {
		t.Fatalf("after its end: VoiceFilings = %+v, %v, the item unresolved %v; want none, false", listed, err, unresolved(item))
	}

	gone := VoiceFiling{VoiceItem: row("a2"), ItemID: other, IdempotencyKey: "0d4e9a61-7c3b-4f25-8e10-2b6a5f9c4d38", Project: "SANDBOX", Title: "Order the badges", Body: "body"}
	if err := store.BeginVoiceFiling(ctx, &gone); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().ExecContext(ctx, `DELETE FROM voice_record WHERE id = ?`, gone.VoiceItem); err != nil {
		t.Fatal(err)
	}
	if listed, err := store.VoiceFilings(ctx); err != nil || len(listed) != 0 || unresolved(other) || kept() != 0 {
		t.Fatalf("after its voice row went: VoiceFilings = %+v, %v, the item unresolved %v, %d rows kept; want none, false, 0", listed, err, unresolved(other), kept())
	}

	erased := VoiceFiling{VoiceItem: row("a3"), ItemID: item, IdempotencyKey: "9e2f4c10-3a7d-4b6e-8f51-0c9d2e7a6b43", Project: "SANDBOX", Title: "Draft the rollout checklist", Body: "body"}
	if err := store.BeginVoiceFiling(ctx, &erased); err != nil {
		t.Fatal(err)
	}
	if kept() != 1 {
		t.Fatal("control: the filing was not kept")
	}
	if _, err := store.DB().ExecContext(ctx, `UPDATE sessions SET deletion_generation = deletion_generation + 1 WHERE id = 's1'`); err != nil {
		t.Fatal(err)
	}
	if kept() != 0 || unresolved(item) {
		t.Fatalf("after a deletion in its meeting: %d rows kept, the item unresolved %v; want none, false", kept(), unresolved(item))
	}
}
