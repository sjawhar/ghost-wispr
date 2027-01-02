package storage

import (
	"path/filepath"
	"testing"
	"time"
)

// TestTheJoinsSurviveAReopenAndAMeetingEndsWithoutThem fails if the joins
// written by one run are not there for the next, or if a meeting cannot end
// while the roster's own table is unreadable: the meeting record is the
// unit's, and no fault of the roster may hold it. Dropping the table is the
// control: the roster's read must really fail then. It breaks if the open
// recreates the table empty, and if EndSession takes anything from
// joined_agents.
func TestTheJoinsSurviveAReopenAndAMeetingEndsWithoutThem(t *testing.T) {
	runParallel(t)
	path := filepath.Join(t.TempDir(), "joined.db")
	store, err := openTestStore(path)
	if err != nil {
		t.Fatalf("open the store: %v", err)
	}
	if err := store.CreateSession("s1", joinStarted); err != nil {
		t.Fatalf("create the meeting: %v", err)
	}
	id := addJoin(t, store, "agent-one", "Agent One", "s1", joinStarted)
	if err := store.Close(); err != nil {
		t.Fatalf("close the store: %v", err)
	}

	store, err = openTestStore(path)
	if err != nil {
		t.Fatalf("open the store again: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	open, err := store.OpenJoinedAgents()
	if err != nil || len(open) != 1 || open[0].ID != id {
		t.Fatalf("after the reopen the open joins are %v, %v; want only join %d", describeJoins(open), err, id)
	}
	if _, err := store.DB().Exec(`DROP TABLE joined_agents`); err != nil {
		t.Fatalf("drop the joined agents table: %v", err)
	}
	if _, err := store.OpenJoinedAgents(); err == nil {
		t.Fatal("control: listing the open joins succeeded with no joined_agents table")
	}
	ended := joinStarted.Add(time.Hour)
	if err := store.EndSession("s1", ended, "", ""); err != nil {
		t.Fatalf("end the meeting while the roster's table is gone: %v", err)
	}
	meeting, err := store.GetSession("s1")
	if err != nil || meeting.Status != SessionEnded {
		t.Errorf("the meeting is %q, %v; want it ended", meeting.Status, err)
	}
}
