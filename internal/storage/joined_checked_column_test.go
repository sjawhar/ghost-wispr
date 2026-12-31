package storage

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// TestARosterTableFromBeforeTheCheckMarkTakesItAtOpen fails if a database
// whose joined_agents table an earlier roster build made, before the checked
// column existed (87a4b09f's CREATE TABLE), cannot run the roster's binding
// check after an open: the open adds the column, as it adds the flight
// columns, and the check reads and writes it there as on a new database.
// No release has the table, so this is the schema's one rule for one table,
// not a repair. The control is a table from a later build of the branch
// (a65dbc91's), which already has the column.
func TestARosterTableFromBeforeTheCheckMarkTakesItAtOpen(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name        string
		withChecked bool
	}{
		{"87a4b09f's table, with no checked column", false},
		{"control: a65dbc91's table, with the checked column", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "old.db")
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			checked := ""
			if tc.withChecked {
				checked = ",\n\t\t\tchecked INTEGER NOT NULL DEFAULT 0"
			}
			if _, err := db.Exec(`CREATE TABLE joined_agents (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			agent TEXT NOT NULL,
			title TEXT NOT NULL DEFAULT '',
			session_id TEXT NOT NULL DEFAULT '',
			joined_at TEXT NOT NULL,
			left_at TEXT,
			leave_reason TEXT NOT NULL DEFAULT '',
			since_ms INTEGER NOT NULL DEFAULT 0,
			owed INTEGER NOT NULL DEFAULT 0,
			owed_since_ms INTEGER NOT NULL DEFAULT 0,
			owed_to_ms INTEGER NOT NULL DEFAULT 0,
			owed_lines INTEGER NOT NULL DEFAULT 0` + checked + `
		);
		CREATE UNIQUE INDEX IF NOT EXISTS idx_joined_agents_open ON joined_agents(agent) WHERE left_at IS NULL;
		CREATE INDEX IF NOT EXISTS idx_joined_agents_session ON joined_agents(session_id);`); err != nil {
				t.Fatalf("make the old table: %v", err)
			}
			if err := db.Close(); err != nil {
				t.Fatalf("close the old database: %v", err)
			}
			if _, has := joinedAgentTableColumns(t, path)["checked"]; has != tc.withChecked {
				t.Fatalf("setup: the old table has the checked column: %t, want %t", has, tc.withChecked)
			}

			store, err := openTestStore(path)
			if err != nil {
				t.Fatalf("this head's store refuses the old database: %v", err)
			}
			t.Cleanup(func() { _ = store.Close() })
			if got, want := joinedAgentTableColumns(t, path)["checked"], "INTEGER notnull=1 default=0"; got != want {
				t.Errorf("after the open the old database's joined_agents.checked is %q, want %q", got, want)
			}
			if err := store.CreateSession("s1", joinStarted); err != nil {
				t.Fatalf("create the meeting: %v", err)
			}
			id := addJoin(t, store, "agent-one", "Agent One", "s1", joinStarted)
			unchecked, uerr := store.UncheckedJoinedAgents()
			cerr := store.CheckJoinedAgent(id, "s1")
			after, aerr := store.UncheckedJoinedAgents()
			t.Logf("UncheckedJoinedAgents err=%v; CheckJoinedAgent err=%v; then UncheckedJoinedAgents err=%v", uerr, cerr, aerr)
			if uerr != nil || cerr != nil || aerr != nil {
				t.Fatalf("the roster's binding check cannot run on this database: %v / %v / %v", uerr, cerr, aerr)
			}
			if len(unchecked) != 1 || unchecked[0].ID != id || len(after) != 0 {
				t.Errorf("the join bound to s1 reads as unchecked %v before its check and %v after; want it once before and not after", describeJoins(unchecked), describeJoins(after))
			}
		})
	}
}
