package storage

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// TestAJoinedTableWithoutThePointerColumnsGetsThem fails if opening a
// database whose joined_agents table was made before the pointer bookkeeping
// existed leaves the table without those columns: CREATE TABLE IF NOT EXISTS
// passes over a table that is there, whatever its columns, so the roster
// would then fail every read of its joins. It breaks if the addColumns call
// for joined_agents goes (internal/storage/sqlite.go).
func TestAJoinedTableWithoutThePointerColumnsGetsThem(t *testing.T) {
	runParallel(t)
	path := filepath.Join(t.TempDir(), "joined.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open the database: %v", err)
	}
	_, err = db.Exec(`CREATE TABLE joined_agents (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		agent TEXT NOT NULL,
		title TEXT NOT NULL DEFAULT '',
		session_id TEXT NOT NULL DEFAULT '',
		joined_at TEXT NOT NULL,
		left_at TEXT,
		leave_reason TEXT NOT NULL DEFAULT ''
	)`)
	if closeErr := db.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatalf("make the table as a build without the pointer columns made it: %v", err)
	}

	store, err := openTestStore(path)
	if err != nil {
		t.Fatalf("open the store on that database: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.OpenJoinedAgents(); err != nil {
		t.Fatalf("list the open joins: %v; want the missing columns added at the open", err)
	}
	id := addJoin(t, store, "agent-one", "Agent One", "s1", joinStarted)
	last := OwedPointer{SinceMs: 1000, ToMs: 4321, Lines: 5}
	if err := store.EndJoinedAgent(id, joinStarted.Add(time.Hour), LeaveMeetingEnded, &last); err != nil {
		t.Fatalf("end join %d: %v", id, err)
	}
	if join := joinRow(t, store, "s1", id); join.Owed == nil || *join.Owed != last {
		t.Errorf("the join is %v; want it owed %d to %d ms, %d lines",
			describeJoins([]JoinedAgent{join}), last.SinceMs, last.ToMs, last.Lines)
	}
}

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
