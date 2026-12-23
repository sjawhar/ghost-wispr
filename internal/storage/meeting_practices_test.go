package storage

import (
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func meetingAt(t *testing.T, store *SQLiteStore, at time.Time, keys ...string) Meeting {
	t.Helper()
	m := openTestMeeting(t, store, at)
	for _, key := range keys {
		if err := store.AddMeetingIssue(t.Context(), m.ID, key, MeetingIssueSpoken); err != nil {
			t.Fatalf("AddMeetingIssue(%s): %v", key, err)
		}
	}
	if err := store.CloseMeeting(t.Context(), m.ID, at.Add(10*time.Minute), MeetingEndWrapup); err != nil {
		t.Fatalf("CloseMeeting: %v", err)
	}
	return m
}

func idsOf(meetings []Meeting) []string {
	ids := make([]string, len(meetings))
	for i := range meetings {
		ids[i] = meetings[i].ID
	}
	return ids
}

// TestMeetingsNamingIssuesListsEarlierMeetingsOfThoseIssues fails if a
// meeting that names none of the keys, or that starts at or after the bound,
// is listed, or if one that names a key in another case is missed.
func TestMeetingsNamingIssuesListsEarlierMeetingsOfThoseIssues(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	first := meetingAt(t, store, meetingClock, "LINUX-2718")
	other := meetingAt(t, store, meetingClock.Add(time.Hour), "INFRA-1")
	later := meetingAt(t, store, meetingClock.Add(24*time.Hour), "LINUX-2718", "INFRA-1")

	got, err := store.MeetingsNamingIssues(t.Context(), []string{"linux-2718"}, later.StartAt)
	if err != nil {
		t.Fatalf("MeetingsNamingIssues: %v", err)
	}
	if want := []string{first.ID}; !slices.Equal(idsOf(got), want) {
		t.Fatalf("meetings of LINUX-2718 before the later one = %v, want %v", idsOf(got), want)
	}
	if len(got[0].Issues) != 1 || got[0].Issues[0].Key != "LINUX-2718" {
		t.Fatalf("listed meeting issues = %+v, want LINUX-2718", got[0].Issues)
	}
	got, err = store.MeetingsNamingIssues(t.Context(), []string{"LINUX-2718", "INFRA-1"}, later.StartAt.Add(time.Second))
	if err != nil {
		t.Fatalf("MeetingsNamingIssues: %v", err)
	}
	if want := []string{first.ID, other.ID, later.ID}; !slices.Equal(idsOf(got), want) {
		t.Fatalf("meetings of both issues = %v, want %v", idsOf(got), want)
	}
	if got, err := store.MeetingsNamingIssues(t.Context(), nil, later.StartAt); err != nil || len(got) != 0 {
		t.Fatalf("meetings of no issue = %v, %v; want none", idsOf(got), err)
	}
	if _, err := store.MeetingsNamingIssues(t.Context(), []string{"not a key"}, later.StartAt); err == nil {
		t.Fatal("a word that is no issue key was taken")
	}
}

// TestMeetingOriginIsTheEarlierOfTheMeetingAndItsFirstSession fails if the
// origin is not the start of a session recording before the meeting opened,
// or not the meeting's start when its sessions start after it.
func TestMeetingOriginIsTheEarlierOfTheMeetingAndItsFirstSession(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	if err := store.CreateSession("recording", meetingClock.Add(-2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	m := openTestMeeting(t, store, meetingClock)
	origin, err := store.MeetingOrigin(t.Context(), m.ID)
	if err != nil {
		t.Fatalf("MeetingOrigin: %v", err)
	}
	if want := meetingClock.Add(-2 * time.Minute); !origin.Equal(want) {
		t.Fatalf("origin = %s, want the session's start %s", origin, want)
	}
	if err := store.EndSession("recording", meetingClock.Add(time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.CloseMeeting(t.Context(), m.ID, meetingClock.Add(5*time.Minute), MeetingEndWrapup); err != nil {
		t.Fatal(err)
	}
	empty := openTestMeeting(t, store, meetingClock.Add(time.Hour))
	if origin, err := store.MeetingOrigin(t.Context(), empty.ID); err != nil || !origin.Equal(empty.StartAt) {
		t.Fatalf("origin of a meeting with no session = %s, %v; want its start %s", origin, err, empty.StartAt)
	}
	if _, err := store.MeetingOrigin(t.Context(), "meeting-none"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("origin of an unknown meeting: %v, want sql.ErrNoRows", err)
	}
}

// TestUnmarkFiledTakesBackOnlyTheKeyFiled fails if taking back another key
// changes the item, or taking back its own key leaves it filed.
func TestUnmarkFiledTakesBackOnlyTheKeyFiled(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := openTestMeeting(t, store, meetingClock)
	id, err := store.RecordItem(ctx, m.ID, Item{Kind: ItemAction, Text: "order the new chairs", Owner: "Aditya"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MarkFiled(ctx, id, "LINUX-2719"); err != nil {
		t.Fatal(err)
	}
	filedKey := func() string {
		t.Helper()
		items, err := store.MeetingItems(ctx, m.ID)
		if err != nil || len(items) != 1 {
			t.Fatalf("MeetingItems = %+v, %v", items, err)
		}
		return items[0].FiledKey
	}
	if err := store.UnmarkFiled(ctx, id, "LINUX-2720"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("taking back another key: %v, want sql.ErrNoRows", err)
	}
	if got := filedKey(); got != "LINUX-2719" {
		t.Fatalf("after taking back another key the item is filed as %q, want LINUX-2719", got)
	}
	if err := store.UnmarkFiled(ctx, id, "linux-2719"); err != nil {
		t.Fatalf("UnmarkFiled: %v", err)
	}
	if got := filedKey(); got != "" {
		t.Fatalf("after taking back its key the item is filed as %q, want not filed", got)
	}
}

// TestRecordItemAtItsTimeRefusesAnUntimedNewDecision fails if a decision
// that matches no row, as a renamed decision's old text does, is added
// without its time, or if one that matches a row is refused without a time
// or loses the time it has. Its control gives the new decision its time.
func TestRecordItemAtItsTimeRefusesAnUntimedNewDecision(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := openTestMeeting(t, store, meetingClock)
	said := meetingClock.Add(time.Minute)
	id, err := store.RecordItem(ctx, m.ID, Item{Kind: ItemDecision, Text: "Use the north room", Status: DecisionDecided, SaidAt: &said})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordItem(ctx, m.ID, Item{ID: id, Kind: ItemDecision, Text: "Use the east room", Status: DecisionDecided}); err != nil {
		t.Fatal(err)
	}
	var untimed *UntimedDecisionError
	if _, err := store.RecordItemAtItsTime(ctx, m.ID, &Item{Kind: ItemDecision, Text: "use the north room.", Status: DecisionProposed}); !errors.As(err, &untimed) || untimed.Text != "use the north room." {
		t.Fatalf("RecordItemAtItsTime = %v, want the untimed decision \"use the north room.\" refused", err)
	}
	items, err := store.MeetingItems(ctx, m.ID)
	if err != nil || len(items) != 1 || items[0].Text != "Use the east room" {
		t.Fatalf("items after the refusal = %+v (%v), want the one renamed decision", items, err)
	}
	if got, err := store.RecordItemAtItsTime(ctx, m.ID, &Item{Kind: ItemDecision, Text: "use the east room.", Status: DecisionDisputed}); err != nil || got != id {
		t.Fatalf("the recorded decision again without a time = %d, %v; want its row %d", got, err, id)
	}
	if items, err := store.MeetingItems(ctx, m.ID); err != nil || len(items) != 1 || items[0].SaidAt == nil || !items[0].SaidAt.Equal(said) {
		t.Fatalf("items = %+v (%v), want the decision still said at %s", items, err, said)
	}
	later := meetingClock.Add(2 * time.Minute)
	if got, err := store.RecordItemAtItsTime(ctx, m.ID, &Item{Kind: ItemDecision, Text: "use the north room.", Status: DecisionProposed, SaidAt: &later}); err != nil || got == id {
		t.Fatalf("control: the old text with its time = %d, %v; want a new decision", got, err)
	}
	if _, err := store.RecordItemAtItsTime(ctx, m.ID, &Item{ID: id + 100, Kind: ItemAction, Text: "Order the new chairs"}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("an item the meeting does not hold = %v, want sql.ErrNoRows", err)
	}
}

// TestReadOnlyMeetingOfSessionNamesItsMeeting fails if a session a meeting
// holds is not named with that meeting, one no meeting holds names one, or a
// database from before meetings is an error or claims to know.
func TestReadOnlyMeetingOfSessionNamesItsMeeting(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	if err := store.CreateSession("outside", meetingClock.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("outside", meetingClock.Add(-50*time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	m := openTestMeeting(t, store, meetingClock)
	if err := store.CreateSession("inside", meetingClock.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	unit := NewReadOnly(store.DB())
	if got, kept, err := unit.MeetingOfSession("inside"); err != nil || !kept || got != m.ID {
		t.Fatalf("MeetingOfSession(inside) = %q, %v, %v; want %s", got, kept, err, m.ID)
	}
	if got, kept, err := unit.MeetingOfSession("outside"); err != nil || !kept || got != "" {
		t.Fatalf("MeetingOfSession of a session no meeting holds = %q, %v, %v; want none, known", got, kept, err)
	}
	older, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "older.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = older.Close() })
	if _, err := older.Exec(`CREATE TABLE sessions (id TEXT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	if got, kept, err := NewReadOnly(older).MeetingOfSession("any"); err != nil || kept || got != "" {
		t.Fatalf("MeetingOfSession on a database with no meetings = %q, %v, %v; want none, not known", got, kept, err)
	}
}
