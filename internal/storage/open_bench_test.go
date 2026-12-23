package storage

import (
	"fmt"
	"path/filepath"
	"testing"
)

// BenchmarkOpenNewDatabase opens a store on a new database each time: the
// migration runs whole.
func BenchmarkOpenNewDatabase(b *testing.B) {
	dir := b.TempDir()
	for i := 0; b.Loop(); i++ {
		s, err := openSQLiteStore(filepath.Join(dir, fmt.Sprint(i), "test.db"), true)
		if err != nil {
			b.Fatal(err)
		}
		_ = s.Close()
	}
}

// BenchmarkOpenUpToDateDatabase opens a store on a database an earlier open
// migrated, as each start of the app does.
func BenchmarkOpenUpToDateDatabase(b *testing.B) {
	path := filepath.Join(b.TempDir(), "test.db")
	s, err := openSQLiteStore(path, true)
	if err != nil {
		b.Fatal(err)
	}
	_ = s.Close()
	for b.Loop() {
		s, err := openSQLiteStore(path, true)
		if err != nil {
			b.Fatal(err)
		}
		_ = s.Close()
	}
}
