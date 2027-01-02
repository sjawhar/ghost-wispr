package main

import (
	"flag"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/tempdirtest"
)

// TestMain runs the tests with every real audio device refused (a test of
// this package may not open a microphone or a speaker: audiotest), with the
// stores they open flushing nothing to disk (storage.SkipFlushesForTests),
// and with their temporary directories in memory where the machine allows
// (tempdirtest.InMemory): they keep nothing, and their disk writes made the
// package slow on a busy disk. Unless the run gives -test.parallel, the
// tests that call runParallel run as many at once as it bounds
// (parallelSlots), not go test's default, as many as GOMAXPROCS.
func TestMain(m *testing.M) {
	flag.Parse()
	if os.Getenv(ownProcessEnv) == "" && !flagGiven("test.parallel") {
		if err := flag.Set("test.parallel", strconv.Itoa(cap(parallelSlots))); err != nil {
			panic(err)
		}
	}
	storage.SkipFlushesForTests()
	storage.SkipPreMigrationBackupsForTests()
	os.Exit(audio.RunWithoutRealDevices(tempdirtest.InMemory(m)))
}

// flagGiven says whether the command line set the flag name.
func flagGiven(name string) bool {
	given := false
	flag.Visit(func(f *flag.Flag) { given = given || f.Name == name })
	return given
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
// directory is not where TestMain put them (tempdirtest.CheckTempDirs).
func TestTheTestsTempDirsAreWhereTestMainChose(t *testing.T) {
	runParallel(t)
	tempdirtest.CheckTempDirs(t)
}
