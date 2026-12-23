package storage

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
)

// statementLog records each statement the stores opened after
// recordStatements send to SQLite, in order.
type statementLog struct {
	mu         sync.Mutex
	statements []string
}

func (l *statementLog) add(query string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.statements = append(l.statements, query)
}

func (l *statementLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.statements)
}

// recordStatements makes every store opened from now until the test ends
// send its statements through a log. It replaces sqliteDriver, so a test
// that calls it does not call runParallel.
func recordStatements(t *testing.T) *statementLog {
	t.Helper()
	log := &statementLog{}
	original := sqliteDriver
	sqliteDriver = &recordingDriver{Driver: original, log: log}
	t.Cleanup(func() { sqliteDriver = original })
	return log
}

type recordingDriver struct {
	driver.Driver
	log *statementLog
}

func (d *recordingDriver) Open(name string) (driver.Conn, error) {
	conn, err := d.Driver.Open(name)
	if err != nil {
		return nil, err
	}
	return &recordingConn{sqliteConn: conn.(sqliteConn), log: d.log}, nil
}

type recordingConn struct {
	sqliteConn
	log *statementLog
}

func (c *recordingConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	c.log.add(query)
	return c.sqliteConn.PrepareContext(ctx, query)
}

func (c *recordingConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.log.add(query)
	return c.sqliteConn.ExecContext(ctx, query, args)
}

func (c *recordingConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.log.add(query)
	return c.sqliteConn.QueryContext(ctx, query, args)
}

// schemaStatement matches a call that creates or alters a table, an index,
// a trigger or a view, in any of the statements it sends: a call can send
// several, one to a line, and the first can be a DROP. A DROP alone is not
// one: every start drops the write-ahead log's scratch table if a stop left
// it.
var schemaStatement = regexp.MustCompile(`(?im)^\s*(CREATE|ALTER)\b`)

// alterStatement matches a call that sends an ALTER, in any of its statements.
var alterStatement = regexp.MustCompile(`(?im)^\s*ALTER\b`)

func schemaStatements(log *statementLog) []string {
	var found []string
	for _, statement := range log.all() {
		if schemaStatement.MatchString(statement) {
			found = append(found, strings.TrimSpace(statement))
		}
	}
	return found
}

// openAndClose opens the store at path, as the app's start does, and closes it.
func openAndClose(t *testing.T, path string) {
	t.Helper()
	store, err := openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
}

// changeDatabase runs statement on the database at path outside the store,
// as another program or build would.
func changeDatabase(t *testing.T, path, statement string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(statement, args...); err != nil {
		t.Fatalf("%s: %v", statement, err)
	}
}

// TestAStartOnAnUpToDateDatabaseRunsNoSchemaStatement fails if opening a
// database whose schema this build made, and nothing changed since, runs a
// statement of the migration again (migrateSchema): each costs SQLite a parse
// of its text, and an ALTER that adds a column the table has fails only after
// it. The open still runs what every start runs, such as the backup.
func TestAStartOnAnUpToDateDatabaseRunsNoSchemaStatement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ghost-wispr.db")
	openAndClose(t, path)
	log := recordStatements(t)
	openAndClose(t, path)
	if !slices.ContainsFunc(log.all(), func(statement string) bool { return strings.HasPrefix(statement, "VACUUM INTO") }) {
		t.Fatalf("the log holds no backup of the second open, so it did not see the open: %q", log.all())
	}
	if found := schemaStatements(log); len(found) > 0 {
		t.Errorf("the second open of an up-to-date database ran %d schema statements, want none:\n%s", len(found), strings.Join(found, "\n"))
	}
}

// TestAStartMigratesADatabaseItsStampDoesNotDescribe fails if an open skips
// the migration of a database whose schema is not the one this build left
// stamped: one from a build before the stamp, one another build stamped, one
// whose schema or recorded data migrations changed after the stamp (a
// rollback to an older build, which makes its own triggers). It fails too if
// the migrating open leaves the old stamp, so that each later open migrates
// again.
func TestAStartMigratesADatabaseItsStampDoesNotDescribe(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, path string)
		// migrated fails the test if the reopened store lacks what the
		// migration makes.
		migrated func(t *testing.T, store *SQLiteStore)
	}{
		{
			name: "a database from a build before the stamp",
			change: func(t *testing.T, path string) {
				changeDatabase(t, path, `DELETE FROM app_state WHERE key = ?`, schemaStampKey)
			},
		},
		{
			name: "a database another build stamped",
			change: func(t *testing.T, path string) {
				db, err := sql.Open("sqlite", path)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = db.Close() }()
				have, err := describeSchema(db)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec(`UPDATE app_state SET value = ? WHERE key = ?`, schemaStamp("another build", have), schemaStampKey); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "a database missing a column an older build did not have",
			change: func(t *testing.T, path string) {
				changeDatabase(t, path, `ALTER TABLE sessions DROP COLUMN summarized_revision`)
			},
			migrated: func(t *testing.T, store *SQLiteStore) {
				var columns int
				if err := store.DB().QueryRow(`SELECT count(*) FROM pragma_table_info('sessions') WHERE name = 'summarized_revision'`).Scan(&columns); err != nil {
					t.Fatal(err)
				}
				if columns != 1 {
					t.Errorf("sessions has %d summarized_revision columns after the open, want 1", columns)
				}
			},
		},
		{
			name: "a database an older build made its own trigger in",
			change: func(t *testing.T, path string) {
				changeDatabase(t, path, `DROP TRIGGER sessions_au; CREATE TRIGGER sessions_au AFTER UPDATE ON sessions BEGIN SELECT 1; END`)
			},
			migrated: func(t *testing.T, store *SQLiteStore) {
				var trigger string
				if err := store.DB().QueryRow(`SELECT sql FROM sqlite_master WHERE name = 'sessions_au'`).Scan(&trigger); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(trigger, "AFTER UPDATE OF title, summary, canonical_transcript ON sessions") {
					t.Errorf("sessions_au after the open is the older build's:\n%s", trigger)
				}
			},
		},
		{
			name: "a database that has not run a data migration",
			change: func(t *testing.T, path string) {
				changeDatabase(t, path, `DELETE FROM migrations WHERE name = 'restored-sessions-synced'`)
			},
			migrated: func(t *testing.T, store *SQLiteStore) {
				var recorded int
				if err := store.DB().QueryRow(`SELECT count(*) FROM migrations WHERE name = 'restored-sessions-synced'`).Scan(&recorded); err != nil {
					t.Fatal(err)
				}
				if recorded != 1 {
					t.Errorf("the migration is recorded %d times after the open, want 1", recorded)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "ghost-wispr.db")
			openAndClose(t, path)
			tc.change(t, path)
			log := recordStatements(t)
			store, err := openTestStore(path)
			if err != nil {
				t.Fatal(err)
			}
			if len(schemaStatements(log)) == 0 {
				t.Errorf("the open ran no schema statement, want the migration's")
			}
			if tc.migrated != nil {
				tc.migrated(t, store)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			migrating := len(schemaStatements(log))
			openAndClose(t, path)
			if again := schemaStatements(log)[migrating:]; len(again) > 0 {
				t.Errorf("the open after the migrating one ran %d schema statements, want none: the migration left no stamp of this build", len(again))
			}
		})
	}
}

// TestTheBuildIsNamedByTheRunningBinarysGoBuildID fails unless buildID, which
// tells this build's migration from another's, is the Go build ID that go
// tool buildid reads from the running test binary: it changes with any change
// to the code built into the binary.
func TestTheBuildIsNamedByTheRunningBinarysGoBuildID(t *testing.T) {
	runParallel(t)
	if runtime.GOOS != "linux" {
		t.Skip("buildID reads /proc/self/exe, which only Linux has")
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("go", "tool", "buildid", binary).Output()
	if err != nil {
		t.Fatalf("go tool buildid %s: %v", binary, err)
	}
	want := strings.TrimSpace(string(out))
	if want == "" {
		t.Fatalf("go tool buildid %s printed no build ID", binary)
	}
	if got := buildID(); got != want {
		t.Errorf("buildID() = %q, want the binary's Go build ID %q", got, want)
	}
}

// TestABuildIDSetByHandNamesNoBuild fails if goBuildID takes the build ID of
// a binary built with -ldflags=-buildid=fixed: such an ID stays the same
// whatever the binary holds, so two builds would share a stamp.
func TestABuildIDSetByHandNamesNoBuild(t *testing.T) {
	runParallel(t)
	if runtime.GOOS != "linux" {
		t.Skip("goBuildID reads ELF binaries")
	}
	dir := t.TempDir()
	for name, text := range map[string]string{
		"go.mod":  "module handset\n\ngo 1.26\n",
		"main.go": "package main\n\nfunc main() {}\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	binary := filepath.Join(dir, "handset")
	build := exec.Command("go", "build", "-ldflags=-buildid=fixed", "-o", binary, ".")
	build.Dir = dir
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	if out, err := exec.Command("go", "tool", "buildid", binary).Output(); err != nil || strings.TrimSpace(string(out)) != "fixed" {
		t.Fatalf("control: go tool buildid reads %q (%v) from the binary, want fixed", out, err)
	}
	if id, err := goBuildID(binary); err == nil {
		t.Errorf("goBuildID took the hand-set build ID %q", id)
	}
}

// TestANewDatabaseIsMadeWithoutAnAlter fails if opening a new database adds a
// column with ALTER TABLE, or tries to: an ALTER that adds a column makes
// SQLite read the whole schema again, and one that fails, because the table
// has the column, costs its parse. Each table is created with every column.
func TestANewDatabaseIsMadeWithoutAnAlter(t *testing.T) {
	log := recordStatements(t)
	openAndClose(t, filepath.Join(t.TempDir(), "ghost-wispr.db"))
	found := schemaStatements(log)
	if !slices.ContainsFunc(found, func(statement string) bool {
		return strings.HasPrefix(statement, "CREATE TABLE IF NOT EXISTS sessions")
	}) {
		t.Fatalf("the log holds no CREATE of the sessions table, so it did not see the migration:\n%s", strings.Join(found, "\n"))
	}
	for _, statement := range found {
		if alterStatement.MatchString(statement) {
			t.Errorf("a new database ran %s", statement)
		}
	}
}

// TestAnOldDatabaseGetsTheColumnsANewOneHas fails if opening a database whose
// sessions table has only the columns the first builds made leaves it with
// other columns than a new database's, each with its type, constraint and
// default, or adds them with any ALTER but one for each column it lacks.
func TestAnOldDatabaseGetsTheColumnsANewOneHas(t *testing.T) {
	columns := func(t *testing.T, path string) map[string]string {
		t.Helper()
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		rows, err := db.Query(`SELECT name, type, "notnull", coalesce(dflt_value, 'NULL'), pk FROM pragma_table_info('sessions')`)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		found := map[string]string{}
		for rows.Next() {
			var name, typ, value string
			var notNull, pk int
			if err := rows.Scan(&name, &typ, &notNull, &value, &pk); err != nil {
				t.Fatal(err)
			}
			found[name] = fmt.Sprintf("%s notnull=%d default=%s pk=%d", typ, notNull, value, pk)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return found
	}
	fresh := filepath.Join(t.TempDir(), "ghost-wispr.db")
	openAndClose(t, fresh)
	want := columns(t, fresh)

	old := filepath.Join(t.TempDir(), "ghost-wispr.db")
	changeDatabase(t, old, `CREATE TABLE sessions (
		id TEXT PRIMARY KEY,
		started_at TEXT NOT NULL,
		ended_at TEXT,
		status TEXT NOT NULL,
		summary TEXT NOT NULL DEFAULT '',
		summary_status TEXT NOT NULL DEFAULT 'pending',
		audio_path TEXT NOT NULL DEFAULT ''
	)`)
	before := columns(t, old)
	log := recordStatements(t)
	openAndClose(t, old)
	if got := columns(t, old); !maps.Equal(got, want) {
		t.Errorf("the old database's sessions columns after the open differ from a new one's:\n got %v\nwant %v", got, want)
	}
	var added []string
	for _, statement := range schemaStatements(log) {
		if name, ok := strings.CutPrefix(statement, "ALTER TABLE sessions ADD COLUMN "); ok {
			name, _, _ = strings.Cut(name, " ")
			added = append(added, name)
		} else if alterStatement.MatchString(statement) {
			t.Errorf("the open ran %s", statement)
		}
	}
	var lacked []string
	for name := range want {
		if _, ok := before[name]; !ok {
			lacked = append(lacked, name)
		}
	}
	slices.Sort(added)
	slices.Sort(lacked)
	if !slices.Equal(added, lacked) {
		t.Errorf("the open added the sessions columns %v, want each it lacked once: %v", added, lacked)
	}
}
