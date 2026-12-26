package storage

import (
	"testing"
	"time"
)

// meetingStarted is when the first-session tests' meetings begin.
var meetingStarted = time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)

// startMeeting creates recorder session id, started at started, and fails
// unless it went in.
func startMeeting(t *testing.T, store *SQLiteStore, id string, started time.Time) {
	t.Helper()
	if err := store.CreateSession(id, started); err != nil {
		t.Fatalf("create meeting %s: %v", id, err)
	}
}

// firstAfter is the first session started after at, as a sentence, so a
// failure names what the store answered.
func firstAfter(t *testing.T, store *SQLiteStore, at time.Time) (Session, bool) {
	t.Helper()
	session, ok, err := store.FirstSessionStartedAfter(at)
	if err != nil {
		t.Fatalf("read the first session started after %s: %v", at.Format(time.RFC3339Nano), err)
	}
	return session, ok
}

// TestTheFirstSessionAfterATimeIsTheOldestThatFollowsIt fails if the store
// names a meeting that started before or at that time, a later one over the
// oldest that follows, or none while one does: a join that waits binds by
// this, so a meeting that began and ended between two rounds is still the
// one it listens to, which is why the oldest meeting here has already
// ended. It breaks if the query takes a meeting that started at the time
// itself, if it leaves an ended meeting out, and if it orders the meetings
// the other way.
func TestTheFirstSessionAfterATimeIsTheOldestThatFollowsIt(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	if _, ok := firstAfter(t, store, meetingStarted); ok {
		t.Error("a store with no meeting named one")
	}
	startMeeting(t, store, "before", meetingStarted.Add(-time.Minute))
	startMeeting(t, store, "at", meetingStarted)
	startMeeting(t, store, "next", meetingStarted.Add(time.Minute))
	startMeeting(t, store, "later", meetingStarted.Add(2*time.Minute))
	// The meeting began and ended while nothing watched; the join that
	// waited through it still listens to it.
	if err := store.EndSession("next", meetingStarted.Add(90*time.Second), "", ""); err != nil {
		t.Fatalf("end the meeting that came and went: %v", err)
	}

	session, ok := firstAfter(t, store, meetingStarted)
	if !ok || session.ID != "next" {
		t.Errorf("the first meeting after %s is %q (found %t); want \"next\"",
			meetingStarted.Format(time.RFC3339), session.ID, ok)
	}
	if !session.StartedAt.Equal(meetingStarted.Add(time.Minute)) {
		t.Errorf("it started at %s; want %s", session.StartedAt.Format(time.RFC3339Nano),
			meetingStarted.Add(time.Minute).Format(time.RFC3339))
	}
	if session, ok := firstAfter(t, store, meetingStarted.Add(2*time.Minute)); ok {
		t.Errorf("the first meeting after the last one is %q; want none", session.ID)
	}
}

// TestTheFirstSessionAfterATimeLeavesOutTestDiscardedAndMergedMeetings fails
// if a test recorder session, whose words never leave the unit, a meeting
// that ended too short to keep, or one merged into another is named: a join
// would listen to a meeting it can never be told about, or read a range of
// lines that now belong to the meeting its own was merged into. The first
// read is the control: with those three alone the store must name none. It
// breaks if the query loses its test_session condition, and if its status
// condition loses either state.
func TestTheFirstSessionAfterATimeLeavesOutTestDiscardedAndMergedMeetings(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	if err := store.CreateTestSession("test", meetingStarted.Add(time.Minute)); err != nil {
		t.Fatalf("create the test session: %v", err)
	}
	startMeeting(t, store, "discarded", meetingStarted.Add(2*time.Minute))
	if err := store.DiscardSession("discarded"); err != nil {
		t.Fatalf("discard the short meeting: %v", err)
	}
	// A merge leaves the source like this, and its lines with the session it
	// was merged into (MergeSessions).
	startMeeting(t, store, "merged", meetingStarted.Add(3*time.Minute))
	if _, err := store.DB().Exec(`UPDATE sessions SET status = ?, merged_into = ? WHERE id = ?`,
		SessionMerged, "the-meeting-it-joined", "merged"); err != nil {
		t.Fatalf("merge the meeting into another: %v", err)
	}
	if session, ok := firstAfter(t, store, meetingStarted); ok {
		t.Errorf("control: the test, discarded and merged meetings left %q to listen to; want none", session.ID)
	}
	startMeeting(t, store, "kept", meetingStarted.Add(4*time.Minute))
	if session, ok := firstAfter(t, store, meetingStarted); !ok || session.ID != "kept" {
		t.Errorf("the first meeting after %s is %q (found %t); want \"kept\"",
			meetingStarted.Format(time.RFC3339), session.ID, ok)
	}
}

// TestTheFirstSessionAfterATimeComparesTimesNotTheirText fails if two
// meetings that began in one second are compared as the text of started_at:
// RFC3339Nano leaves a time's trailing zeros out, so a start on the second
// itself ("...:05Z") follows one a fraction later ("...:05.9Z") as text
// while it came first. It breaks if the query picks the first row of
// ORDER BY started_at, and if it stops at the first row it finds after the
// time.
func TestTheFirstSessionAfterATimeComparesTimesNotTheirText(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	second := meetingStarted.Add(5 * time.Second)
	startMeeting(t, store, "fraction", second.Add(900*time.Millisecond))
	startMeeting(t, store, "whole", second)

	if session, ok := firstAfter(t, store, second.Add(-500*time.Millisecond)); !ok || session.ID != "whole" {
		t.Errorf("the first meeting after half a second before %s is %q (found %t); want \"whole\", which began first",
			second.Format(time.RFC3339), session.ID, ok)
	}
	if session, ok := firstAfter(t, store, second); !ok || session.ID != "fraction" {
		t.Errorf("the first meeting after %s itself is %q (found %t); want \"fraction\"",
			second.Format(time.RFC3339), session.ID, ok)
	}
	if session, ok := firstAfter(t, store, second.Add(900*time.Millisecond)); ok {
		t.Errorf("the first meeting after the fraction is %q; want none", session.ID)
	}
}
