package storage_test

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/meetingnotes"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// endedMeeting opens a store at a fresh path and a meeting in it, ended.
func endedMeeting(t *testing.T) (*storage.SQLiteStore, storage.Meeting) {
	t.Helper()
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	start := time.Date(2027, 1, 4, 15, 0, 0, 0, time.UTC)
	m, err := store.OpenMeeting(t.Context(), start, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CloseMeeting(t.Context(), m.ID, start.Add(30*time.Minute), storage.MeetingEndWrapup); err != nil {
		t.Fatal(err)
	}
	return store, m
}

// storeVersion stores notes holding items as meeting m's next version.
func storeVersion(t *testing.T, store *storage.SQLiteStore, m *storage.Meeting, items ...storage.NotesActionItem) {
	t.Helper()
	generation, err := store.StartMeetingNotes(t.Context(), m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreMeetingNotes(t.Context(), m.ID, generation, "offsite planning", &storage.Notes{BottomLine: []string{"a", "b", "c"}, ActionItems: items}); err != nil {
		t.Fatal(err)
	}
}

// TestASettledOrFiledItemKeepsItsContact fails if a later notes version
// replaces the contact of an item that is settled or filed, the Theorem
// person who took it, in its row or in the notes; or if an item neither
// settled nor filed does not take the contact the newest version names.
func TestASettledOrFiledItemKeepsItsContact(t *testing.T) {
	ctx := t.Context()
	store, m := endedMeeting(t)
	texts := []string{"Send the signed order form", "Return the loaned projector", "Confirm the catering headcount"}
	version := func(contact string) {
		t.Helper()
		items := make([]storage.NotesActionItem, 0, len(texts))
		for _, text := range texts {
			items = append(items, storage.NotesActionItem{Text: text, Owner: "Dana", Contact: contact, Time: "0:04:00"})
		}
		storeVersion(t, store, &m, items...)
	}
	version("Priya")
	rows, err := store.FollowUpItems(ctx, m.ID)
	if err != nil || len(rows) != len(texts) {
		t.Fatalf("FollowUpItems = %+v, %v", rows, err)
	}
	settled, filed, open := rows[0].ID, rows[1].ID, rows[2].ID
	if err := store.SettleItem(ctx, settled, "Dana", "2027-01-08", m.StartAt.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkFiled(ctx, filed, "SANDBOX-41"); err != nil {
		t.Fatal(err)
	}
	version("Omar")

	want := map[int64]string{settled: "Priya", filed: "Priya", open: "Omar"}
	rows, err = store.FollowUpItems(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	for i := range rows {
		if rows[i].Contact != want[rows[i].ID] {
			t.Errorf("row %q after a version naming Omar has contact %q, want %q", rows[i].Text, rows[i].Contact, want[rows[i].ID])
		}
	}
	stored, err := store.Meeting(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	notes, err := storage.ParseNotes(stored.NotesJSON)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range notes.ActionItems {
		if a.Contact != want[a.ItemID] {
			t.Errorf("the notes give %q contact %q, want %q", a.Text, a.Contact, want[a.ItemID])
		}
	}
}

// TestASettledItemTakesTheDateOfTheNewestNotesVersion fails if a notes
// version that corrects a settled, filed item's date leaves the old date in
// its row or in the document its notes are on an issue as
// (meetingnotes.Document), or if the version's owner replaces the one who
// said yes.
func TestASettledItemTakesTheDateOfTheNewestNotesVersion(t *testing.T) {
	ctx := t.Context()
	store, m := endedMeeting(t)
	start := m.StartAt
	id, err := store.RecordItem(ctx, m.ID, storage.Item{Kind: storage.ItemAction, Text: "Send the venue shortlist", Owner: "Ines"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SettleItem(ctx, id, "Ines", "2027-01-08", start.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkFiled(ctx, id, "SANDBOX-41"); err != nil {
		t.Fatal(err)
	}
	version := func(owner, due string) {
		t.Helper()
		storeVersion(t, store, &m, storage.NotesActionItem{ItemID: id, Text: "Send the venue shortlist", Owner: owner, Due: due, Time: "0:04:00"})
	}
	version("Ines", "2027-01-08")
	version("Tomas", "2027-01-15")

	items, err := store.MeetingItems(ctx, m.ID)
	if err != nil || len(items) != 1 {
		t.Fatalf("MeetingItems = %+v, %v; want the one item", items, err)
	}
	if row := items[0]; row.Due != "2027-01-15" || row.Owner != "Ines" || row.SettledAt == nil || row.FiledKey != "SANDBOX-41" {
		t.Fatalf("row after the corrected version = %+v, want date 2027-01-15, still Ines's, settled and filed", row)
	}
	stored, err := store.Meeting(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	notes, err := storage.ParseNotes(stored.NotesJSON)
	if err != nil {
		t.Fatal(err)
	}
	doc := meetingnotes.Document(&stored, notes, "", nil)
	if !strings.Contains(doc, "Ines: Send the venue shortlist, by 2027-01-15") || strings.Contains(doc, "2027-01-08") || strings.Contains(doc, "Tomas") {
		t.Fatalf("the document on an issue:\n%s\nwant Ines's item by 2027-01-15, and neither the old date nor the version's owner", doc)
	}
}
