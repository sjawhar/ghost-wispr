package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// TestMain runs the tests with every real audio device refused (a test of
// this package may not open a microphone or a speaker: audiotest), with the
// stores they open flushing nothing to disk (storage.SkipFlushesForTests),
// and with their temporary directories in memory where the machine allows
// (inMemoryTempDirs): they keep nothing, and their disk writes made the
// package slow on a busy disk.
func TestMain(m *testing.M) {
	storage.SkipFlushesForTests()
	os.Exit(audio.RunWithoutRealDevices(inMemoryTempDirs{m}))
}

// TestThePackagesStoresSkipFlushes fails if a store this package's tests open
// flushes each commit to disk (SQLite's synchronous, 0 when off): opening
// one then flushes about 80 times, and a busy disk pushed the package past go
// test's 10 minutes.
func TestThePackagesStoresSkipFlushes(t *testing.T) {
	runParallel(t)
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "flushes.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	var synchronous int
	if err := store.DB().QueryRow("PRAGMA synchronous").Scan(&synchronous); err != nil {
		t.Fatal(err)
	}
	if synchronous != 0 {
		t.Fatalf("the tests' stores run with synchronous %d, want 0: they flush each commit", synchronous)
	}
}

// TestTheTestsTempDirsAreWhereTestMainChose fails if a test's temporary
// directory is not where TestMain put them (chooseTempDir), or not on a
// memory file system when TestMain put them on one. It logs where they are,
// and, where TestMain kept them on disk, as on a memory file system it could
// not use, why.
func TestTheTestsTempDirsAreWhereTestMainChose(t *testing.T) {
	runParallel(t)
	if err := checkTempDir(tempDirs, t.TempDir(), probeMemoryFS); err != nil {
		t.Fatal(err)
	}
	if tempDirs.memory {
		t.Logf("the tests' temporary directories are in memory, in %s", tempDirs.dir)
	} else {
		t.Logf("the tests keep their temporary directories on disk, in %s: %s", tempDirs.dir, tempDirs.why)
	}
}
