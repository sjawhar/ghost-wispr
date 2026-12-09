package main

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
)

// openUnitDatabase opens the unit's database at dbPath through a read-only
// connection, for ghost-wispr voice replay: the running unit owns the
// database, and opening it as the unit does backs it up and finishes the
// unit's erases. While the unit runs, its write-ahead log is there and the
// connection reads through it. With no log, the unit is stopped and its
// database whole; a read-only connection would leave an empty log behind, so
// the database is read as immutable, which opens no file beside it. A unit
// that starts within that read, a few milliseconds, could checkpoint under
// it; the replay is for a person or an agent beside a running unit.
func openUnitDatabase(dbPath string) (*sql.DB, error) {
	if _, err := os.Stat(dbPath); errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("no database at %s: the unit has kept nothing yet", dbPath)
	} else if err != nil {
		return nil, err
	}
	query := "mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)"
	if _, err := os.Stat(dbPath + "-wal"); errors.Is(err, fs.ErrNotExist) {
		query = "mode=ro&immutable=1&_pragma=query_only(1)"
	} else if err != nil {
		return nil, err
	}
	dsn := url.URL{Scheme: "file", Path: dbPath, RawQuery: query}
	return sql.Open("sqlite", dsn.String())
}
