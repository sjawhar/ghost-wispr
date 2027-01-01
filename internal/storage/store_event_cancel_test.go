package storage

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/sjawhar/ghost-wispr/internal/sqlitetest"
)

// TestAStoreWaitingOnAWriteLockEndsWithinBusyTimeout fails if a StoreEvent
// waits on another connection's write lock for more or less than one
// busy_timeout. SQLite's busy handler sleeps without heeding the driver's
// interrupt, so a cancel does not end that wait: it ends, stored or failed,
// when the lock is released or busy_timeout runs out. The Deepgram client's
// Close relies on that bound for a status store still running when it
// returns. It also fails if a store whose context lives does not fail with
// SQLite's busy error once busy_timeout runs out, or does not wait for the
// lock to be released, though the lock was held for less than busy_timeout.
//
// busy_timeout is a sum of sleeps, not a time on the clock. SQLite's busy
// handler (sqliteDefaultBusyCallback) adds up the sleeps it asks for, reads
// no clock, and gives up once they reach busy_timeout. Each of its 60 or so
// sleeps is a system call (clock_nanosleep), after which the goroutine waits
// for a processor before it tries the lock again, so on a busy machine the
// wait outlasts busy_timeout on the clock by what the sleeps lost; and a
// sleep can also end early. So the test cancels the store once it is in the
// busy handler, and checks that, with the lock held throughout, the store
// ends by itself, fails, and made one wait of busy_timeout
// (requireOneBusyWait): from when the test saw it in the busy handler to its
// end, at least four fifths of busy_timeout, as the driver reports a store
// that ended after its cancel as cancelled, whatever ended it; and in all,
// less than sqlitetest.MaxRatio (1.15) times the wait of a raw INSERT on a
// connection of its own (sqlitetest.Reference) that waits on the same lock
// at the same time (MaxRatio says which extra time that rejects). It reads
// busy_timeout from both connections. storeWaitLimit ends a wait that never
// would.
func TestAStoreWaitingOnAWriteLockEndsWithinBusyTimeout(t *testing.T) {
	runParallel(t)
	path := filepath.Join(t.TempDir(), "locked.db")
	locker, err := openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = locker.Close() }()
	writer, err := openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	// The reference's connection is opened before the lock is taken: opening
	// a store migrates its database, which needs the write lock.
	other, err := openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()

	hold := func() func() {
		tx, err := locker.DB().Begin()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO mcp_events(event_type, payload) VALUES('lock', '{}')`); err != nil {
			t.Fatal(err)
		}
		return func() { _ = tx.Rollback() }
	}
	busyTimeout := busyTimeoutMillis * time.Millisecond

	// Cancelled while it waits in the busy handler, with the lock held
	// throughout: the busy handler ends the wait, after the busy_timeout of
	// sleep it asks for. The reference waits beside it.
	release := hold()
	defer func() { release() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ref := sqlitetest.StartReference(other.DB(), referenceInsert)
	sqlitetest.WaitInBusyHandler(t, ref.Goroutine, ref.Returned, storeWaitLimit)
	cancelled := startStore(ctx, writer, "connected")
	seen := sqlitetest.WaitInBusyHandler(t, cancelled.goroutine, cancelled.returned, storeWaitLimit)
	cancel()
	select {
	case <-cancelled.returned:
	case <-time.After(storeWaitLimit):
		t.Fatalf("a cancelled store still waited on the write lock %v after its cancel: it waits for the lock, not for busy_timeout (%v)", storeWaitLimit, busyTimeout)
	}
	one := ref.RequireOneWait(t, busyTimeout, storeWaitLimit)
	release()
	if cancelled.err == nil {
		t.Fatal("the store stored while the other connection held the write lock")
	}
	requireOneBusyWait(t, "the cancelled store", cancelled, seen, one, busyTimeout)
	for name, db := range map[string]*SQLiteStore{"the store's": writer, "the reference's": other} {
		var timeout int
		if err := db.DB().QueryRow("PRAGMA busy_timeout").Scan(&timeout); err != nil {
			t.Fatal(err)
		}
		if got := time.Duration(timeout) * time.Millisecond; got != busyTimeout {
			t.Fatalf("%s connection waits busy_timeout %v, want %v", name, got, busyTimeout)
		}
	}

	// Not cancelled, with the lock held throughout: the busy handler gives up
	// after the busy_timeout of sleep it asks for, and the store fails with
	// SQLite's busy error. The reference waits beside it.
	release = hold()
	ref = sqlitetest.StartReference(other.DB(), referenceInsert)
	sqlitetest.WaitInBusyHandler(t, ref.Goroutine, ref.Returned, storeWaitLimit)
	held := startStore(t.Context(), writer, "reconnecting")
	seen = sqlitetest.WaitInBusyHandler(t, held.goroutine, held.returned, storeWaitLimit)
	select {
	case <-held.returned:
	case <-time.After(storeWaitLimit):
		t.Fatalf("a store still waited on the write lock %v after it started: it waits for the lock, not for busy_timeout (%v)", storeWaitLimit, busyTimeout)
	}
	one = ref.RequireOneWait(t, busyTimeout, storeWaitLimit)
	release()
	var busy *sqlite.Error
	if !errors.As(held.err, &busy) || busy.Code()&0xff != sqlite3.SQLITE_BUSY {
		t.Fatalf("a store that waited out busy_timeout under the lock returned %v, want SQLite's busy error", held.err)
	}
	requireOneBusyWait(t, "the store that waited out busy_timeout", held, seen, one, busyTimeout)

	// Not cancelled: it waits for the lock and then stores. The lock stays
	// held for drainingLockHold once the store is in the busy handler, so a
	// store that gives up after a short wait of its own fails: it ends under
	// the lock, or it fails once the lock is released.
	release = hold()
	waiting := startStore(t.Context(), writer, "draining")
	sqlitetest.WaitInBusyHandler(t, waiting.goroutine, waiting.returned, storeWaitLimit)
	select {
	case <-waiting.returned:
		t.Fatalf("a store ended %v after it started, with %v, while the other connection held the write lock for less than busy_timeout (%v): it gave up before the lock was released", waiting.took, waiting.err, busyTimeout)
	case <-time.After(drainingLockHold):
	}
	release()
	select {
	case <-waiting.returned:
		if waiting.err != nil {
			t.Fatalf("a store that waited for the lock failed once it was released: %v", waiting.err)
		}
		t.Logf("the store that waited for the lock ended %v after it started", waiting.took)
	case <-time.After(3 * time.Second):
		t.Fatal("a store that waited for the lock did not finish within 3 s of its release")
	}
}

// referenceInsert is the reference's statement: a write to the table
// StoreEvent writes, so it waits on the same lock.
const referenceInsert = `INSERT INTO mcp_events(event_type, payload) VALUES('reference', '{}')`

// requireOneBusyWait fails t unless run waited in SQLite's busy handler for
// at least four fifths of busyTimeout, from seen (when WaitInBusyHandler saw
// it there) to its end, and took less than sqlitetest.MaxRatio times one, the
// time of the reference's single wait beside it: one wait in the busy
// handler, whose sleeps add up to busy_timeout, and nothing else. A cancel
// that ended the wait, or a shorter busy_timeout, ends it sooner. The store
// can have been in the busy handler for sqlitetest.PollInterval before seen,
// so that much counts toward the four fifths. Anything more after the wait,
// such as a retry, a second statement that waits, or a sleep, takes the store
// past the limit once it is at least 0.15 times the reference's wait: 1 s
// while that wait is under about 6.67 s (see sqlitetest.MaxRatio).
func requireOneBusyWait(t *testing.T, what string, run *storeRun, seen time.Time, one, busyTimeout time.Duration) {
	t.Helper()
	waited := run.end.Sub(seen)
	if waited+sqlitetest.PollInterval < busyTimeout*4/5 {
		t.Fatalf("%s ended %v after the test saw it in SQLite's busy handler (%v after it started), with %v: it waited there less than four fifths of busy_timeout (%v), so something other than the busy handler ended its wait", what, waited, run.took, run.err, busyTimeout)
	}
	ratio := run.took.Seconds() / one.Seconds()
	if ratio >= sqlitetest.MaxRatio {
		t.Fatalf("%s ended %v after it started, with %v: longer than one wait of busy_timeout (%v), as it took %.2f times or more (ratio %.3f) the %v of the reference's one wait beside it", what, run.took, run.err, busyTimeout, sqlitetest.MaxRatio, ratio, one)
	}
	t.Logf("%s ended %v after it started and %v after the test saw it in SQLite's busy handler, with %v; the reference's one wait beside it took %v (ratio %.3f)", what, run.took, waited, run.err, one, ratio)
}

// storeRun is a StoreEvent of a component status on a goroutine of its own.
type storeRun struct {
	goroutine string        // set before startStore returns
	returned  chan struct{} // closed once err, took and end are set
	err       error
	took      time.Duration
	end       time.Time // when StoreEvent returned
}

func startStore(ctx context.Context, store *SQLiteStore, status string) *storeRun {
	run := &storeRun{returned: make(chan struct{})}
	started := make(chan struct{})
	go func() {
		defer close(run.returned)
		run.goroutine = sqlitetest.GoroutineID()
		close(started)
		start := time.Now()
		run.err = store.StoreEvent(ctx, "component_status", `{"component":"deepgram","status":"`+status+`"}`)
		run.end = time.Now()
		run.took = run.end.Sub(start)
	}()
	<-started
	return run
}

// storeWaitLimit is how long a test waits for a store that waits on another
// connection's write lock to end: a limit for a wait that would never end.
// The busy handler ends it after busy_timeout of sleep, which a busy machine
// stretches on the clock by what each sleep loses.
const storeWaitLimit = 60 * time.Second

// drainingLockHold is how long the test holds the write lock once the store
// is in the busy handler, before it releases the lock for the store. A store
// that gives up after a wait shorter than this, before busy_timeout, fails.
// It is well under busy_timeout. A sleep can end early: each is one
// clock_nanosleep call, which a signal cuts short, and neither musl's
// nanosleep nor SQLite's unixSleep sleeps the rest. But for the busy
// handler's sleeps to add up to busy_timeout (5 s) within this 1 s on the
// clock, signals would have to cut them short by more than four fifths. If
// that ever happens, the store ends under the lock and the test fails: the
// failure is seen, not hidden.
const drainingLockHold = time.Second
