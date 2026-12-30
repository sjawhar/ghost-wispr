package storage

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// joinedAgentIndexes are the indexes of joined_agents in the database at
// path, each with the SQL that made it.
func joinedAgentIndexes(t *testing.T, path string) map[string]string {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := db.Query(`SELECT name, COALESCE(sql, '') FROM sqlite_master WHERE type = 'index' AND tbl_name = 'joined_agents'`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	found := map[string]string{}
	for rows.Next() {
		var name, made string
		if err := rows.Scan(&name, &made); err != nil {
			t.Fatal(err)
		}
		found[name] = made
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return found
}

// joinedAgentRows counts the rows of joined_agents in the database at path.
func joinedAgentRows(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var rows int
	if err := db.QueryRow(`SELECT count(*) FROM joined_agents`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

// insertJoin writes one join row straight into the table, under the index's
// own rules and none of the store's, and reports what SQLite said.
func insertJoin(t *testing.T, store *SQLiteStore, agent, sessionID string, at time.Time) error {
	t.Helper()
	_, err := store.DB().Exec(`INSERT INTO joined_agents(agent, title, session_id, joined_at) VALUES (?, '', ?, ?)`,
		agent, sessionID, at.UTC().Format(time.RFC3339Nano))
	return err
}

// TestAnAgentHoldsOneOpenJoinOfEachMeetingAndOneWaiting fails if the index
// that holds the open joins apart lets an agent hold two open joins of one
// meeting, or two open waiting joins. An agent whose join is bound to a
// meeting whose end failed holds a waiting join for the next meeting beside
// it (AddJoinedAgentBeside), and that is the only pair allowed.
//
// The insert that must now pass and the inserts that must still fail are
// made side by side: a test that showed the new pair alone would pass with
// no uniqueness at all.
func TestAnAgentHoldsOneOpenJoinOfEachMeetingAndOneWaiting(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	at := joinStarted

	// Must pass: the row bound to the failed meeting, and a waiting row of
	// the same agent beside it.
	if err := insertJoin(t, store, "agent-one", "m1", at); err != nil {
		t.Fatalf("the first open join of agent-one was refused: %v", err)
	}
	if err := insertJoin(t, store, "agent-one", "", at.Add(time.Second)); err != nil {
		t.Fatalf("a waiting join of agent-one beside its join of m1 was refused: %v", err)
	}
	// Must still fail: a second waiting join, and a second join of m1.
	if err := insertJoin(t, store, "agent-one", "", at.Add(2*time.Second)); err == nil {
		t.Error("a second open waiting join of agent-one was stored; one agent waits for the next meeting once")
	}
	if err := insertJoin(t, store, "agent-one", "m1", at.Add(3*time.Second)); err == nil {
		t.Error("a second open join of agent-one to m1 was stored; one agent listens to one meeting once")
	}
	// Another agent is held apart from neither, and a join that ended frees
	// its place.
	if err := insertJoin(t, store, "agent-two", "", at); err != nil {
		t.Errorf("the waiting join of agent-two was refused: %v", err)
	}
	if _, err := store.DB().Exec(`UPDATE joined_agents SET left_at = ?, leave_reason = ? WHERE agent = 'agent-one' AND session_id = 'm1'`,
		at.Add(4*time.Second).Format(time.RFC3339Nano), LeaveMeetingEnded); err != nil {
		t.Fatal(err)
	}
	if err := insertJoin(t, store, "agent-one", "m1", at.Add(5*time.Second)); err != nil {
		t.Errorf("a join of agent-one to m1 after its first one ended was refused: %v", err)
	}
}

// TestTheOpenJoinIndexIsMigratedAndLosesNoRow fails if the move from the
// index of one open join of an agent to the index of one for each meeting
// does not run on a database that already holds joins, runs differently the
// second time, or loses a row. It runs on the Pi's own database at the next
// release, so it is read from the oldest schema the unit still opens, from
// today's, and from the schema of the roster's earlier builds (97b6fec2,
// 83d43b58), which made the index of one open join of an agent; each is
// opened twice.
//
// The earlier builds' database is the one case that holds the old index,
// and so the one case in which dropping it is seen: neither of the other
// two ever made it. That half guards behaviour that already held when it was
// written, so it is shown live by a mutation that keeps the old index, not
// by a red run.
func TestTheOpenJoinIndexIsMigratedAndLosesNoRow(t *testing.T) {
	runParallel(t)
	const old, now = "idx_joined_agents_open", "idx_joined_agents_open_meeting"
	const earlier = "the schema of the roster's earlier builds"
	for _, from := range []string{"the oldest schema", "today's schema", earlier} {
		t.Run(from, func(t *testing.T) {
			var path string
			if from == "the oldest schema" {
				path = oldestDatabase(t)
			} else {
				path = filepath.Join(t.TempDir(), "ghost-wispr.db")
				store, err := openTestStore(path)
				if err != nil {
					t.Fatalf("make a database of today's schema: %v", err)
				}
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
			}
			// The joins a unit of the older schema wrote, through its own
			// index: one open join for each of two agents, and one ended.
			rows := [][2]string{{"agent-one", "m1"}, {"agent-two", ""}, {"agent-three", "m1"}}
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			if from == earlier {
				// What the earlier builds made: their index of one open
				// join of an agent, word for word, and not today's.
				if _, err := db.Exec(`DROP INDEX ` + now + `;
					CREATE UNIQUE INDEX IF NOT EXISTS ` + old + ` ON joined_agents(agent) WHERE left_at IS NULL`); err != nil {
					t.Fatalf("make the index of the earlier builds: %v", err)
				}
			}
			for i, row := range rows {
				left := "NULL"
				if i == 2 {
					left = "'" + joinStarted.Format(time.RFC3339Nano) + "'"
				}
				if _, err := db.Exec(`INSERT INTO joined_agents(agent, title, session_id, joined_at, left_at) VALUES (?, '', ?, ?, `+left+`)`,
					row[0], row[1], joinStarted.Format(time.RFC3339Nano)); err != nil {
					t.Fatalf("write the joins of the older unit: %v", err)
				}
			}
			if from == earlier {
				if _, err := db.Exec(`INSERT INTO joined_agents(agent, title, session_id, joined_at) VALUES ('agent-one', '', '', ?)`,
					joinStarted.Add(time.Second).Format(time.RFC3339Nano)); err == nil {
					t.Fatal("control: the earlier builds' index stored a waiting join of agent-one beside its open join of m1, so it does not hold the rule the open must drop")
				}
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			before := joinedAgentRows(t, path)
			if before != len(rows) {
				t.Fatalf("control: the database holds %d joins before the open, want %d", before, len(rows))
			}
			made := joinedAgentIndexes(t, path)
			switch from {
			case "the oldest schema":
				if made[old] != "" || made[now] != "" {
					t.Fatalf("control: the oldest schema already has the index %q or %q (%v), so the open migrates nothing", old, now, made)
				}
			case earlier:
				if made[old] == "" || made[now] != "" {
					t.Fatalf("control: the earlier builds' database has the indexes %v, want %q and not %q", made, old, now)
				}
			}

			for _, open := range []string{"the first open", "the second open"} {
				store, err := openTestStore(path)
				if err != nil {
					t.Fatalf("%s of the database: %v", open, err)
				}
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
				made := joinedAgentIndexes(t, path)
				if _, still := made[old]; still {
					t.Errorf("after %s the index of one open join of an agent, %q, is still there: an agent could not hold a waiting join beside the one it listens with", open, old)
				}
				if made[now] == "" {
					t.Errorf("after %s the database has no index %q; its indexes are %v", open, now, made)
				}
				if got := joinedAgentRows(t, path); got != before {
					t.Errorf("after %s the database holds %d joins, want the %d it held before", open, got, before)
				}
			}

			// The migrated database holds the new rule, and only it.
			store, err := openTestStore(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			if err := insertJoin(t, store, "agent-one", "", joinStarted.Add(time.Second)); err != nil {
				t.Errorf("after the migration a waiting join of agent-one beside its join of m1 was refused: %v", err)
			}
			if err := insertJoin(t, store, "agent-one", "", joinStarted.Add(2*time.Second)); err == nil {
				t.Error("after the migration a second open waiting join of agent-one was stored")
			}
			if err := insertJoin(t, store, "agent-two", "", joinStarted.Add(time.Second)); err == nil {
				t.Error("after the migration a second open waiting join of agent-two was stored")
			}
		})
	}
}

// TestAJoinBesideAFailedMeetingIsAddedOnlyThere fails if
// AddJoinedAgentBeside adds a waiting join while the agent holds an open
// join of another meeting or a waiting one of its own, or refuses one while
// the agent's only open join is of the meeting named. It is the store's half
// of the rule that a JOIN made after a meeting's close time was stored is
// not absorbed by the join that listens to that meeting.
func TestAJoinBesideAFailedMeetingIsAddedOnlyThere(t *testing.T) {
	runParallel(t)
	at := joinStarted
	t.Run("beside the agent's open join of the meeting named", func(t *testing.T) {
		store := newTestSQLiteStore(t)
		id := addJoin(t, store, "agent-one", "Agent One", "m1", at)
		added, err := store.AddJoinedAgentBeside("agent-one", "Agent One", "m1", at.Add(time.Second), MessageOrder{})
		if err != nil || !added {
			t.Fatalf("the JOIN beside the join of m1 added %t (%v), want a waiting join", added, err)
		}
		open, err := store.OpenJoinedAgents()
		if err != nil || len(open) != 2 {
			t.Fatalf("the agent has the open joins %v (%v), want its join of m1 and a waiting one", describeJoins(open), err)
		}
		for i := range open {
			if open[i].ID == id && open[i].SessionID != "m1" {
				t.Errorf("the join of m1 is %v, want it still listening to m1", describeJoins(open[i:i+1]))
			}
			if open[i].ID != id && open[i].SessionID != "" {
				t.Errorf("the join the JOIN added listens to %q, want it waiting for the next meeting", open[i].SessionID)
			}
		}
	})
	t.Run("the agent already waits", func(t *testing.T) {
		store := newTestSQLiteStore(t)
		addJoin(t, store, "agent-one", "Agent One", "", at)
		added, err := store.AddJoinedAgentBeside("agent-one", "Agent One", "m1", at.Add(time.Second), MessageOrder{})
		if err != nil || added {
			t.Errorf("the JOIN added %t (%v) while the agent already waits, want none: a waiting join hears the next meeting already", added, err)
		}
	})
	t.Run("the agent listens to another meeting", func(t *testing.T) {
		store := newTestSQLiteStore(t)
		addJoin(t, store, "agent-one", "Agent One", "m2", at)
		added, err := store.AddJoinedAgentBeside("agent-one", "Agent One", "m1", at.Add(time.Second), MessageOrder{})
		if err != nil || added {
			t.Errorf("the JOIN added %t (%v) while the agent listens to m2, want none", added, err)
		}
	})
	t.Run("the agent has no open join", func(t *testing.T) {
		store := newTestSQLiteStore(t)
		added, err := store.AddJoinedAgentBeside("agent-one", "Agent One", "m1", at, MessageOrder{})
		if err != nil || !added {
			t.Fatalf("the JOIN added %t (%v) for an agent with no open join, want the waiting join", added, err)
		}
		if open, err := store.OpenJoinedAgents(); err != nil || len(open) != 1 || open[0].SessionID != "" {
			t.Errorf("the agent has the open joins %v (%v), want one waiting join", describeJoins(open), err)
		}
	})
	t.Run("no meeting named", func(t *testing.T) {
		store := newTestSQLiteStore(t)
		if _, err := store.AddJoinedAgentBeside("agent-one", "Agent One", "", at, MessageOrder{}); err == nil {
			t.Error("the store added a join beside no meeting at all")
		}
	})
	t.Run("the order is written whether or not a row is added", func(t *testing.T) {
		store := newTestSQLiteStore(t)
		addJoin(t, store, "agent-one", "Agent One", "", at)
		order := MessageOrder{StreamID: "s", Seq: 7}
		if _, err := store.AddJoinedAgentBeside("agent-one", "Agent One", "m1", at.Add(time.Second), order); err != nil {
			t.Fatal(err)
		}
		if got, err := store.JoinOrderOf("agent-one"); err != nil || got != order {
			t.Errorf("after the JOIN that added no row the order of agent-one is %+v (%v), want %+v", got, err, order)
		}
	})
}

// TestALeaveEndsEveryOpenJoinOfTheAgent fails if LeaveJoinedAgent leaves one
// of an agent's two open joins open: the join of a meeting whose end failed
// and the waiting join AddJoinedAgentBeside added beside it. The LEAVE is
// the agent's word that it hears nothing more, so both end with
// LeaveMessage, and another agent's join is not touched.
//
// It guards behaviour that already held when the second open join became
// possible (the statement names the agent alone), so it is shown live by a
// mutation that ends only the oldest open join, not by a red run.
func TestALeaveEndsEveryOpenJoinOfTheAgent(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	at := joinStarted
	addJoin(t, store, "agent-one", "Agent One", "m1", at)
	if added, err := store.AddJoinedAgentBeside("agent-one", "Agent One", "m1", at.Add(time.Second), MessageOrder{}); err != nil || !added {
		t.Fatalf("control: the waiting join beside the join of m1 was added %t (%v)", added, err)
	}
	other := addJoin(t, store, "agent-two", "Agent Two", "m1", at)
	if open, err := store.OpenJoinedAgents(); err != nil || len(open) != 3 {
		t.Fatalf("control: the open joins are %v (%v), want agent-one's two and agent-two's one", describeJoins(open), err)
	}

	left, err := store.LeaveJoinedAgent("agent-one", at.Add(2*time.Second), MessageOrder{})
	if err != nil || !left {
		t.Fatalf("the LEAVE of agent-one ended %t (%v), want its joins ended", left, err)
	}

	open, err := store.OpenJoinedAgents()
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 1 || open[0].ID != other {
		t.Errorf("after the LEAVE of agent-one the open joins are %v, want only agent-two's: the LEAVE ends every open join of the agent that sent it", describeJoins(open))
	}
	ended := 0
	for _, id := range []string{"m1", ""} {
		rows, err := store.JoinedAgentsOf(id)
		if err != nil {
			t.Fatal(err)
		}
		for i := range rows {
			if rows[i].Agent == "agent-one" && rows[i].LeaveReason == LeaveMessage && !rows[i].LeftAt.IsZero() {
				ended++
			}
		}
	}
	if ended != 2 {
		t.Errorf("%d of agent-one's joins ended by its LEAVE, want 2", ended)
	}
}
