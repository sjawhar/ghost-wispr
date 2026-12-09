package main

import (
	"bytes"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// sessionIDs reads every session id of the unit's database through db.
func sessionIDs(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT id FROM sessions ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

// TestOpenUnitDatabaseReadsBesideTheUnitWithoutWriting fails if
// openUnitDatabase, which ghost-wispr voice replay reads the unit's database
// through, opens a unit with no database as one with nothing in it, changes
// any file of a stopped unit's data directory, or misses what a running unit
// has only in its write-ahead log.
func TestOpenUnitDatabaseReadsBesideTheUnitWithoutWriting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ghost-wispr.db")
	if _, err := openUnitDatabase(path); err == nil || !strings.Contains(err.Error(), "no database") {
		t.Fatalf("no database: openUnitDatabase = %v, want an error naming it", err)
	}

	unit, err := storage.NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 25, 9, 0, 0, 0, time.UTC)
	if err := unit.CreateSession("s1", at); err != nil {
		t.Fatal(err)
	}
	if err := unit.Close(); err != nil {
		t.Fatal(err)
	}
	before := dirState(t, dir)
	db, err := openUnitDatabase(path)
	if err != nil {
		t.Fatal(err)
	}
	if ids := sessionIDs(t, db); len(ids) != 1 || ids[0] != "s1" {
		t.Fatalf("a stopped unit's sessions = %v, want [s1]", ids)
	}
	_ = db.Close()
	after := dirState(t, dir)
	for name, was := range before {
		if now := after[name]; now != was {
			t.Errorf("the unit's %s was %s; after the read it is %q", name, was, now)
		}
	}
	for name := range after {
		if _, ok := before[name]; !ok {
			t.Errorf("the read left %s in the unit's data directory", name)
		}
	}

	// The unit runs: a session still in its write-ahead log is read too.
	running, err := storage.NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = running.Close() })
	if err := running.CreateSession("s2", at.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	db, err = openUnitDatabase(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if ids := sessionIDs(t, db); len(ids) != 2 || ids[1] != "s2" {
		t.Fatalf("beside the running unit the sessions = %v, want [s1 s2]", ids)
	}
}

// TestTheVoiceCommandIsReplay fails if ghost-wispr voice with no subcommand,
// or one it no longer has (questions), does not exit 2 with the replay's
// usage.
func TestTheVoiceCommandIsReplay(t *testing.T) {
	for name, args := range map[string][]string{
		"no subcommand":         {"voice"},
		"the removed questions": {"voice", "questions"},
	} {
		var stdout, stderr bytes.Buffer
		if code := runVoiceCommand(args, filepath.Join(t.TempDir(), "ghost-wispr.yaml"), &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "usage: ghost-wispr voice replay") {
			t.Errorf("%s: exit %d, stderr %q; want 2 with the replay's usage", name, code, stderr.String())
		}
	}
}
