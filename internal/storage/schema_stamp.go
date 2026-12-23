package storage

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"debug/elf"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// schemaStampKey is the app_state key of the stamp ensureSchema leaves.
const schemaStampKey = "schema_stamp"

// schemaStamp is the stamp of a database whose schema is database
// (describeSchema), migrated by the build named build (buildID).
func schemaStamp(build, database string) string {
	sum := sha256.Sum256([]byte(build + "\x00" + database))
	return hex.EncodeToString(sum[:])
}

// buildID names the build whose migration runs: the Go build ID of the
// running binary, which the go command derives from everything built into
// it, so any change to migrateSchema, also one that changes only what an old
// database gets, makes another. It is read from /proc/self/exe, the running
// binary even after an update replaced the file at its path. Where no build
// ID the go command made can be read (goBuildID; a system without /proc), it
// is a random value of this process alone, and each start migrates.
var buildID = sync.OnceValue(func() string {
	if id, err := goBuildID("/proc/self/exe"); err == nil {
		return id
	}
	var nonce [16]byte
	_, _ = rand.Read(nonce[:])
	return "process " + hex.EncodeToString(nonce[:])
})

// goBuildID reads the Go build ID of the ELF binary at path, from the note
// Go's linker writes in .note.go.buildid: a name size, a description size
// and a type (4), then the name "Go" and the build ID, each padded to 4
// bytes. It refuses an ID with no "/": the go command's have one, and one set
// by hand (-ldflags=-buildid=...) could name two builds alike.
func goBuildID(path string) (string, error) {
	f, err := elf.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	section := f.Section(".note.go.buildid")
	if section == nil {
		return "", errors.New("no .note.go.buildid section")
	}
	note, err := section.Data()
	if err != nil {
		return "", err
	}
	if len(note) < 12 {
		return "", errors.New("the build ID note is cut short")
	}
	nameSize, descSize, kind := f.ByteOrder.Uint32(note), f.ByteOrder.Uint32(note[4:]), f.ByteOrder.Uint32(note[8:])
	descStart := 12 + (uint64(nameSize)+3)&^3
	if kind != 4 || descStart+uint64(descSize) > uint64(len(note)) || !bytes.HasPrefix(note[12:], []byte("Go\x00")) {
		return "", errors.New("the build ID note is not Go's")
	}
	id := string(note[descStart : descStart+uint64(descSize)])
	if !strings.Contains(id, "/") {
		return "", fmt.Errorf("the build ID %q was set by hand, not by the go command", id)
	}
	return id, nil
}

// ensureSchema runs migrateSchema, then stamps the database with this build
// and the schema the database then has (schemaStamp). It skips the migration
// when the stamp is already the database's: run again by the same build on
// the schema it left, migrateSchema changes nothing. A database from a build
// before the stamp has none; one another build migrated, or whose schema or
// recorded data migrations changed since (an older build that made its own
// triggers after a rollback), has another.
func (s *SQLiteStore) ensureSchema() error {
	build := buildID()
	if stamped, err := s.schemaStamped(build); err != nil || stamped {
		return err
	}
	if err := s.migrateSchema(); err != nil {
		return err
	}
	migrated, err := describeSchema(s.db)
	if err != nil {
		return fmt.Errorf("read the migrated schema for its stamp: %w", err)
	}
	if err := s.SetAppState(schemaStampKey, schemaStamp(build, migrated)); err != nil {
		return fmt.Errorf("stamp the migrated schema: %w", err)
	}
	return nil
}

// schemaStamped reports whether the database's stamp is that of build and
// the schema the database has.
func (s *SQLiteStore) schemaStamped(build string) (bool, error) {
	var tables int
	if err := s.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'app_state'`).Scan(&tables); err != nil {
		return false, fmt.Errorf("look for the schema stamp: %w", err)
	}
	if tables == 0 {
		return false, nil
	}
	stamp, ok, err := s.GetAppState(schemaStampKey)
	if err != nil || !ok {
		return false, err
	}
	have, err := describeSchema(s.db)
	if err != nil {
		return false, fmt.Errorf("read the schema to check its stamp: %w", err)
	}
	return stamp == schemaStamp(build, have), nil
}
