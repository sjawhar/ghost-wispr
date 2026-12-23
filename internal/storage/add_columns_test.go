package storage

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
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
	l.statements = append(l.statements, strings.TrimSpace(query))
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

// alterStatement matches a call that sends an ALTER, in any of its
// statements: a call can send several, one to a line.
var alterStatement = regexp.MustCompile(`(?im)^\s*ALTER\b`)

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

// TestAnOpenRunsNoAlterOfAColumnTheTableHas fails if opening a new database,
// or one an earlier open of this build made, adds a column with ALTER TABLE,
// or tries to: an ALTER that adds a column makes SQLite read the whole schema
// again, and one that fails, because the table has the column, costs its
// parse. Each table is created with every column, and addColumns adds only
// those a table lacks.
func TestAnOpenRunsNoAlterOfAColumnTheTableHas(t *testing.T) {
	for _, tc := range []struct {
		name    string
		earlier bool
	}{
		{name: "a new database"},
		{name: "a database an earlier open made", earlier: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "ghost-wispr.db")
			if tc.earlier {
				openAndClose(t, path)
			}
			log := recordStatements(t)
			openAndClose(t, path)
			statements := log.all()
			if !slices.ContainsFunc(statements, func(statement string) bool {
				return strings.HasPrefix(statement, "CREATE TABLE IF NOT EXISTS sessions")
			}) {
				t.Fatalf("the log holds no CREATE of the sessions table, so it did not see the open:\n%s", strings.Join(statements, "\n"))
			}
			for _, statement := range statements {
				if alterStatement.MatchString(statement) {
					t.Errorf("the open ran %s", statement)
				}
			}
		})
	}
}

// addColumnStatement matches an ALTER that adds a column, naming the table
// and the column.
var addColumnStatement = regexp.MustCompile(`^ALTER TABLE (\w+) ADD COLUMN (\w+)`)

// oldestDatabase makes a database at a new path from testdata/oldest-schema.sql,
// the tables as the oldest builds made them, and returns the path.
func oldestDatabase(t *testing.T) string {
	t.Helper()
	oldest, err := os.ReadFile(filepath.Join("testdata", "oldest-schema.sql"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ghost-wispr.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(string(oldest))
	if closeErr := db.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// TestAnOldDatabaseGetsTheColumnsANewOneHas fails if opening a database with
// the tables the oldest builds made (testdata/oldest-schema.sql) leaves any
// table with other columns than a new database's, each with its type, NOT
// NULL, default and place in the primary key, or adds them with any ALTER but
// one for each column a table lacks: a column a CREATE TABLE has and its
// addColumns call lacks is missing from an old database. It fails too if a
// table of a new database is not in that file, which then tests nothing of it.
func TestAnOldDatabaseGetsTheColumnsANewOneHas(t *testing.T) {
	columns := func(t *testing.T, path string) map[string]string {
		t.Helper()
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		rows, err := db.Query(`SELECT m.name, c.name, c.type, c."notnull", coalesce(c.dflt_value, 'NULL'), c.pk
			FROM sqlite_master AS m JOIN pragma_table_info(m.name) AS c
			WHERE m.type = 'table' AND m.name NOT LIKE 'sqlite_%' AND m.name NOT LIKE 'sessions_fts%'`)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		found := map[string]string{}
		for rows.Next() {
			var table, name, typ, value string
			var notNull, pk int
			if err := rows.Scan(&table, &name, &typ, &notNull, &value, &pk); err != nil {
				t.Fatal(err)
			}
			found[table+"."+name] = fmt.Sprintf("%s notnull=%d default=%s pk=%d", typ, notNull, value, pk)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return found
	}
	tables := func(columns map[string]string) map[string]bool {
		found := map[string]bool{}
		for column := range columns {
			table, _, _ := strings.Cut(column, ".")
			found[table] = true
		}
		return found
	}
	fresh := filepath.Join(t.TempDir(), "ghost-wispr.db")
	openAndClose(t, fresh)
	want := columns(t, fresh)

	old := oldestDatabase(t)
	before := columns(t, old)
	oldTables := tables(before)
	for table := range tables(want) {
		if !oldTables[table] {
			t.Errorf("a new database has table %s, which testdata/oldest-schema.sql lacks: add it there as the builds that first made it made it", table)
		}
	}
	// A table the old database lacks is created whole, with no ALTER.
	var lacked []string
	for column := range want {
		table, _, _ := strings.Cut(column, ".")
		if _, ok := before[column]; !ok && oldTables[table] {
			lacked = append(lacked, column)
		}
	}
	if !slices.Contains(lacked, "segments.recording_path") {
		t.Fatalf("control: the oldest schema has segments.recording_path, so it is not the oldest builds': lacked %v", lacked)
	}
	log := recordStatements(t)
	openAndClose(t, old)
	got := columns(t, old)
	for column, definition := range want {
		if got[column] != definition {
			t.Errorf("after the open the old database's %s is %q, want a new database's %q", column, got[column], definition)
		}
	}
	for column := range got {
		if _, ok := want[column]; !ok {
			t.Errorf("after the open the old database has %s, which a new database lacks", column)
		}
	}
	var added []string
	for _, statement := range log.all() {
		if m := addColumnStatement.FindStringSubmatch(statement); m != nil {
			added = append(added, m[1]+"."+m[2])
		}
	}
	slices.Sort(added)
	slices.Sort(lacked)
	if !slices.Equal(added, lacked) {
		t.Errorf("the open added the columns %v, want each the old database lacked once: %v", added, lacked)
	}
}

// TestADriveReplacementsTableWithoutGenerationInItsKeyIsRebuilt fails unless
// opening a database whose drive_replacements an earlier build made without
// generation (testdata/oldest-schema.sql) keys it on session_id, generation,
// name and old_id, keeps the rows of each session the database has, drops a
// row of a session gone (a build that turned foreign keys on for its first
// connection only left such rows) instead of failing the open, and lets a
// replacement at a later generation record an old id that a row of an earlier
// one holds, as a deletion of text alone between the two leaves it: the old
// key refuses that row as a duplicate.
func TestADriveReplacementsTableWithoutGenerationInItsKeyIsRebuilt(t *testing.T) {
	runParallel(t)
	path := oldestDatabase(t)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		INSERT INTO sessions(id, started_at, status) VALUES('s', '2026-11-01T09:00:00Z', 'ended');
		INSERT INTO drive_replacements(session_id, name, old_id, new_id, state) VALUES('s', 'transcript.md', 'old-file', '', 'uploading');
		INSERT INTO drive_replacements(session_id, name, old_id, new_id, state) VALUES('gone', 'transcript.md', 'old-file', '', 'uploading')`)
	if closeErr := db.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	store, err := openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	rows, err := store.DB().Query(`SELECT name FROM pragma_table_info('drive_replacements') WHERE pk > 0 ORDER BY pk`)
	if err != nil {
		t.Fatal(err)
	}
	var key []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		key = append(key, name)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"session_id", "generation", "name", "old_id"}; !slices.Equal(key, want) {
		t.Errorf("drive_replacements is keyed on %v, want %v", key, want)
	}
	kept, err := store.DriveReplacements("s", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) != 1 || kept[0].Name != "transcript.md" || kept[0].OldID != "old-file" || kept[0].State != DriveReplacementUploading {
		t.Errorf("drive_replacements rows after the open = %+v, want the earlier build's one row at generation 0", kept)
	}
	var orphans int
	if err := store.DB().QueryRow(`SELECT count(*) FROM drive_replacements WHERE session_id = 'gone'`).Scan(&orphans); err != nil {
		t.Fatal(err)
	}
	if orphans != 0 {
		t.Errorf("%d drive_replacements rows of a session gone after the open, want none", orphans)
	}
	if err := store.StartDriveReplacement("s", "transcript.md", 1, []string{"old-file"}); err != nil {
		t.Errorf("a replacement at generation 1 of the file generation 0's row holds: %v", err)
	}
}
