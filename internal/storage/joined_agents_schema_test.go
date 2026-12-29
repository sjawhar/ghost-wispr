package storage

import (
	"database/sql"
	"fmt"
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

// joinedAgentTableColumns are the columns of the joined_agents table in the
// database at path, each with its type, its NOT NULL and its default, as
// TestAnOldDatabaseGetsTheColumnsANewOneHas compares them.
func joinedAgentTableColumns(t *testing.T, path string) map[string]string {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open the database at %s: %v", path, err)
	}
	defer func() { _ = db.Close() }()
	rows, err := db.Query(`SELECT name, type, "notnull", coalesce(dflt_value, 'NULL') FROM pragma_table_info('joined_agents')`)
	if err != nil {
		t.Fatalf("read the columns of joined_agents: %v", err)
	}
	defer func() { _ = rows.Close() }()
	found := map[string]string{}
	for rows.Next() {
		var name, typ, value string
		var notNull int
		if err := rows.Scan(&name, &typ, &notNull, &value); err != nil {
			t.Fatalf("read a column of joined_agents: %v", err)
		}
		found[name] = fmt.Sprintf("%s notnull=%d default=%s", typ, notNull, value)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read the columns of joined_agents: %v", err)
	}
	if len(found) == 0 {
		t.Fatalf("the database at %s has no joined_agents table, so its columns prove nothing", path)
	}
	return found
}

// TestAnOldDatabaseTakesTheFlightOfAPointer fails if a database made before
// the flight columns existed cannot hold the flight of a pointer after an
// open: the open adds the columns, and a flight written on a join there is
// read back, landed and cleared as on a new database. It names the columns
// the oldest schema lacks first, as the control: were they ever written into
// testdata/oldest-schema.sql the open would upgrade nothing and the test
// would prove nothing, and it fails there instead. It breaks if a flight
// column reaches the CREATE TABLE and not the addColumns call.
func TestAnOldDatabaseTakesTheFlightOfAPointer(t *testing.T) {
	runParallel(t)
	flightColumns := []string{"flight", "flight_since_ms", "flight_to_ms", "flight_lines", "flight_ended"}
	path := oldestDatabase(t)
	before := joinedAgentTableColumns(t, path)
	for _, column := range flightColumns {
		if _, has := before[column]; has {
			t.Fatalf("control: testdata/oldest-schema.sql already has joined_agents.%s, so the open upgrades nothing", column)
		}
	}

	store, err := openTestStore(path)
	if err != nil {
		t.Fatalf("open the old database: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	after := joinedAgentTableColumns(t, path)
	for _, column := range flightColumns {
		if got, want := after[column], "INTEGER notnull=1 default=0"; got != want {
			t.Errorf("after the open the old database's joined_agents.%s is %q, want %q", column, got, want)
		}
	}
	if t.Failed() {
		return
	}

	id := addJoin(t, store, "agent-one", "Agent One", "s1", joinStarted)
	flight := PointerFlight{SinceMs: 1000, ToMs: 4321, Lines: 5}
	if stored, err := store.StoreJoinedAgentFlight(id, "s1", flight); err != nil || !stored {
		t.Fatalf("store the flight of join %d in the old database: stored %t, %v; want it stored", id, stored, err)
	}
	if join := joinRow(t, store, "s1", id); join.Flight == nil || *join.Flight != flight {
		t.Fatalf("the join of the old database is %v; want a flight of %d to %d ms, %d lines",
			describeJoins([]JoinedAgent{join}), flight.SinceMs, flight.ToMs, flight.Lines)
	}
	if landed, err := store.LandJoinedAgentPointer(id, "s1", flight.SinceMs, flight.ToMs); err != nil || !landed {
		t.Fatalf("landing the pointer of join %d in the old database reported %t (%v); want true", id, landed, err)
	}
	if join := joinRow(t, store, "s1", id); join.SinceMs != flight.ToMs || join.Flight != nil {
		t.Errorf("after the landing the join of the old database is %v; want its pointers running from %d ms and no flight",
			describeJoins([]JoinedAgent{join}), flight.ToMs)
	}
}
