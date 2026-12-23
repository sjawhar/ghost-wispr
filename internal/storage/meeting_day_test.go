package storage

import (
	"testing"
	"time"
)

// TestAMeetingLateInTheOfficesEveningHasItsDayThere fails if a meeting that
// started at 21:00 in the office, the next day in UTC, is given its UTC day:
// by MeetingDay, or in the name of its notes' document on an issue; or if
// that name changes when the issue is asked for again.
func TestAMeetingLateInTheOfficesEveningHasItsDayThere(t *testing.T) {
	runParallel(t)
	office, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 20, 21, 0, 0, 0, office).UTC()
	if got := MeetingDay(start, office); got != "2026-12-20" {
		t.Fatalf("MeetingDay of 21:00 in the office = %s, want 2026-12-20", got)
	}
	if got := MeetingDay(start, nil); got != "2026-12-21" {
		t.Fatalf("MeetingDay with no zone = %s, want the UTC day 2026-12-21", got)
	}

	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := openTestMeeting(t, store, start)
	if err := store.AddNoteTarget(ctx, m.ID, "OPS-12", "Ada", start.Add(time.Hour), office); err != nil {
		t.Fatal(err)
	}
	if err := store.RemoveNoteTarget(ctx, m.ID, "OPS-12", "Ada", start.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := store.AddNoteTarget(ctx, m.ID, "OPS-12", "Ben", start.Add(3*time.Hour), time.UTC); err != nil {
		t.Fatal(err)
	}
	targets, err := store.NoteTargets(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || targets[0].ArtifactSlug != "meeting-2026-12-20" {
		t.Fatalf("note targets = %+v, want one document meeting-2026-12-20, kept when asked for again", targets)
	}
}
