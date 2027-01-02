package storage

import (
	"testing"
	"time"
)

// joinMade is when the join of the first-session tests is made.
var joinMade = time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)

// startMeeting creates recorder session id, started at started, and fails
// unless it went in.
func startMeeting(t *testing.T, store *SQLiteStore, id string, started time.Time) {
	t.Helper()
	if err := store.CreateSession(id, started); err != nil {
		t.Fatalf("create meeting %s: %v", id, err)
	}
}

// endMeeting ends recorder session id at ended, and fails unless it did.
func endMeeting(t *testing.T, store *SQLiteStore, id string, ended time.Time) {
	t.Helper()
	if err := store.EndSession(id, ended, "", ""); err != nil {
		t.Fatalf("end meeting %s: %v", id, err)
	}
}

// listensTo is the meeting a join made at at listens to, with live the
// meeting recording then, so a failure names what the store answered.
func listensTo(t *testing.T, store *SQLiteStore, at time.Time, live string) (Session, bool) {
	t.Helper()
	session, ok, err := store.FirstSessionNotEndedBy(at, live)
	if err != nil {
		t.Fatalf("read the first session not ended by %s: %v", at.Format(time.RFC3339Nano), err)
	}
	return session, ok
}

// TestAJoinListensToTheOldestMeetingNotEndedWhenItWasMade fails if the
// store names a meeting that ended before or at the join, a later one over
// the oldest that had not ended, or none while one had not: a join that
// waits binds by this. The meeting it names began before the join, as the
// recorder's preroll dates a session's start back, and the second read finds
// it after it ended, since a meeting that began and ended between two rounds
// is still the one the join listens to. It breaks if the query keeps a
// meeting that ended at the join itself, if it leaves an ended meeting out,
// if it goes by the start, and if it orders the meetings the other way.
func TestAJoinListensToTheOldestMeetingNotEndedWhenItWasMade(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	if _, ok := listensTo(t, store, joinMade, ""); ok {
		t.Error("a store with no meeting named one")
	}
	startMeeting(t, store, "over", joinMade.Add(-10*time.Minute))
	endMeeting(t, store, "over", joinMade.Add(-time.Minute))
	startMeeting(t, store, "ends-at-the-join", joinMade.Add(-5*time.Minute))
	endMeeting(t, store, "ends-at-the-join", joinMade)
	// Claimed after the JOIN, its start dated back by the preroll.
	startMeeting(t, store, "dated-back", joinMade.Add(-5*time.Second))
	startMeeting(t, store, "next", joinMade.Add(time.Minute))
	endMeeting(t, store, "next", joinMade.Add(90*time.Second))
	startMeeting(t, store, "later", joinMade.Add(3*time.Minute))

	session, ok := listensTo(t, store, joinMade, "dated-back")
	if !ok || session.ID != "dated-back" {
		t.Errorf("a join made at %s listens to %q (found %t); want \"dated-back\"",
			joinMade.Format(time.RFC3339), session.ID, ok)
	}
	if !session.StartedAt.Equal(joinMade.Add(-5 * time.Second)) {
		t.Errorf("it started at %s; want %s", session.StartedAt.Format(time.RFC3339Nano),
			joinMade.Add(-5*time.Second).Format(time.RFC3339))
	}

	endMeeting(t, store, "dated-back", joinMade.Add(30*time.Second))
	if session, ok := listensTo(t, store, joinMade, "later"); !ok || session.ID != "dated-back" {
		t.Errorf("once it ended, a join made at %s listens to %q (found %t); want \"dated-back\" still",
			joinMade.Format(time.RFC3339), session.ID, ok)
	}
	if session, ok := listensTo(t, store, joinMade.Add(30*time.Second), "later"); !ok || session.ID != "next" {
		t.Errorf("a join made as \"dated-back\" ended listens to %q (found %t); want \"next\"", session.ID, ok)
	}
	if session, ok := listensTo(t, store, joinMade.Add(2*time.Minute), "later"); !ok || session.ID != "later" {
		t.Errorf("a join made after \"next\" ended listens to %q (found %t); want \"later\"", session.ID, ok)
	}
	endMeeting(t, store, "later", joinMade.Add(4*time.Minute))
	if session, ok := listensTo(t, store, joinMade.Add(4*time.Minute), ""); ok {
		t.Errorf("a join made as the last meeting ended listens to %q; want none", session.ID)
	}
}

// TestAJoinListensToNoTestDiscardedOrMergedMeeting fails if a test recorder
// session, whose words never leave the unit, a meeting that ended too short
// to keep, or one merged into another is named: a join would listen to a
// meeting it can never be told about, or read a range of lines that now
// belong to the meeting its own was merged into. The test session is read
// where it meets every other condition: while it records, as the session
// recording now (live), and once it has ended after the join. An ordinary
// meeting after the three is named: the control. It breaks if the query
// loses its test_session condition, and if its status condition loses
// either state.
func TestAJoinListensToNoTestDiscardedOrMergedMeeting(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	if err := store.CreateTestSession("test", joinMade.Add(time.Minute)); err != nil {
		t.Fatalf("create the test session: %v", err)
	}
	startMeeting(t, store, "discarded", joinMade.Add(2*time.Minute))
	if err := store.DiscardSession("discarded"); err != nil {
		t.Fatalf("discard the short meeting: %v", err)
	}
	// A merge leaves the source like this, and its lines with the session it
	// was merged into (MergeSessions).
	startMeeting(t, store, "merged", joinMade.Add(3*time.Minute))
	if _, err := store.DB().Exec(`UPDATE sessions SET status = ?, merged_into = ? WHERE id = ?`,
		SessionMerged, "the-meeting-it-joined", "merged"); err != nil {
		t.Fatalf("merge the meeting into another: %v", err)
	}
	if session, ok := listensTo(t, store, joinMade, "test"); ok {
		t.Errorf("while the test session records, the test, discarded and merged meetings left %q to listen to; want none", session.ID)
	}
	if err := store.EndSession("test", joinMade.Add(90*time.Second), "", ""); err != nil {
		t.Fatalf("end the test session: %v", err)
	}
	if session, ok := listensTo(t, store, joinMade, ""); ok {
		t.Errorf("once the test session ended after the join, the test, discarded and merged meetings left %q to listen to; want none", session.ID)
	}
	startMeeting(t, store, "kept", joinMade.Add(4*time.Minute))
	if session, ok := listensTo(t, store, joinMade, "kept"); !ok || session.ID != "kept" {
		t.Errorf("control: a join made at %s listens to %q (found %t); want \"kept\"",
			joinMade.Format(time.RFC3339), session.ID, ok)
	}
}

// TestAJoinsMeetingIsReadByTimesNotTheirText fails if the times of two
// meetings in one second are compared as text: RFC3339Nano leaves a time's
// trailing zeros out, so a time on the second itself ("...:05Z") follows one
// a fraction later ("...:05.9Z") as text while it came first. A meeting that
// ended on the second, before the join, would then be one that had not
// ended; a join made on the second itself would lose the meeting that ended
// a fraction after it; and a start on the second would lose to a later one.
// It breaks if the query compares ended_at's text with the join's time, if
// it picks the first row of ORDER BY started_at, and if it stops at the
// first row it keeps.
func TestAJoinsMeetingIsReadByTimesNotTheirText(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	second := joinMade.Add(5 * time.Second)

	startMeeting(t, store, "ended-on-the-second", second.Add(-time.Minute))
	endMeeting(t, store, "ended-on-the-second", second)
	startMeeting(t, store, "ended-a-fraction-later", second.Add(-30*time.Second))
	endMeeting(t, store, "ended-a-fraction-later", second.Add(900*time.Millisecond))
	if session, ok := listensTo(t, store, second.Add(500*time.Millisecond), ""); !ok || session.ID != "ended-a-fraction-later" {
		t.Errorf("a join made half a second after %s listens to %q (found %t); want \"ended-a-fraction-later\", the one meeting that had not ended",
			second.Format(time.RFC3339), session.ID, ok)
	}
	if session, ok := listensTo(t, store, second, ""); !ok || session.ID != "ended-a-fraction-later" {
		t.Errorf("a join made on the second %s listens to %q (found %t); want \"ended-a-fraction-later\", which ended 0.9 s after it",
			second.Format(time.RFC3339Nano), session.ID, ok)
	}

	later := second.Add(time.Hour)
	startMeeting(t, store, "fraction", later.Add(900*time.Millisecond))
	endMeeting(t, store, "fraction", later.Add(time.Hour))
	startMeeting(t, store, "whole", later)
	endMeeting(t, store, "whole", later.Add(time.Hour))
	if session, ok := listensTo(t, store, later.Add(-time.Minute), ""); !ok || session.ID != "whole" {
		t.Errorf("a join made before two meetings began in one second listens to %q (found %t); want \"whole\", which began first",
			session.ID, ok)
	}
}
