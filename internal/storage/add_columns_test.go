package storage

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"maps"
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
	db, err := sql.Open("sqlite", old)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE sessions (
		id TEXT PRIMARY KEY,
		started_at TEXT NOT NULL,
		ended_at TEXT,
		status TEXT NOT NULL,
		summary TEXT NOT NULL DEFAULT '',
		summary_status TEXT NOT NULL DEFAULT 'pending',
		audio_path TEXT NOT NULL DEFAULT ''
	)`)
	if closeErr := db.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	before := columns(t, old)
	log := recordStatements(t)
	openAndClose(t, old)
	if got := columns(t, old); !maps.Equal(got, want) {
		t.Errorf("the old database's sessions columns after the open differ from a new one's:\n got %v\nwant %v", got, want)
	}
	var added []string
	for _, statement := range log.all() {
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
