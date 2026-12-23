package storage

import (
	"context"
	"database/sql"
	"database/sql/driver"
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

// TestAnOldDatabaseGetsTheColumnsANewOneHas fails if opening a database with
// the tables the oldest builds made (testdata/oldest-schema.sql) leaves any
// table with other columns than a new database's, each with its type, NOT
// NULL and default, or adds them with any ALTER but one for each column a
// table lacks: a column a CREATE TABLE has and its addColumns call lacks is
// missing from an old database. Primary keys are not compared: ALTER cannot
// put a column in a key, and drive_replacements' key gained generation.
func TestAnOldDatabaseGetsTheColumnsANewOneHas(t *testing.T) {
	columns := func(t *testing.T, path string) map[string]string {
		t.Helper()
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		rows, err := db.Query(`SELECT m.name, c.name, c.type, c."notnull", coalesce(c.dflt_value, 'NULL')
			FROM sqlite_master AS m JOIN pragma_table_info(m.name) AS c
			WHERE m.type = 'table' AND m.name NOT LIKE 'sqlite_%' AND m.name NOT LIKE 'sessions_fts%'`)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		found := map[string]string{}
		for rows.Next() {
			var table, name, typ, value string
			var notNull int
			if err := rows.Scan(&table, &name, &typ, &notNull, &value); err != nil {
				t.Fatal(err)
			}
			found[table+"."+name] = fmt.Sprintf("%s notnull=%d default=%s", typ, notNull, value)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return found
	}
	fresh := filepath.Join(t.TempDir(), "ghost-wispr.db")
	openAndClose(t, fresh)
	want := columns(t, fresh)

	oldest, err := os.ReadFile(filepath.Join("testdata", "oldest-schema.sql"))
	if err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(t.TempDir(), "ghost-wispr.db")
	db, err := sql.Open("sqlite", old)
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
	before := columns(t, old)
	var lacked []string
	for column := range want {
		if _, ok := before[column]; !ok {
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
