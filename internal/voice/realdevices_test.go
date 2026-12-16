package voice

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/tempdirtest"
)

// TestMain runs the tests with every real audio device refused (a test of
// this package may not open a microphone or a speaker: audiotest), with the
// stores they open flushing nothing to disk (storage.SkipFlushesForTests),
// and with their temporary directories in memory where the machine allows
// (tempdirtest.InMemory): they keep nothing, and beside a busy disk a test
// that opened a store took 10 to 28 s, against under 1 s on an idle one.
func TestMain(m *testing.M) {
	storage.SkipFlushesForTests()
	os.Exit(audio.RunWithoutRealDevices(tempdirtest.InMemory(m)))
}

// TestThePackagesStoresSkipFlushes fails if a store this package's tests open
// flushes each commit to disk (SQLite's synchronous, 0 when off): opening
// one then flushes about 80 times, which a busy disk makes take seconds.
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
