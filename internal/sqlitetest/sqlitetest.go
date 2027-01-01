// Package sqlitetest lets a test see a store wait in SQLite's busy handler,
// and time one such wait beside it.
package sqlitetest

import (
	"context"
	"database/sql"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// Reference is one statement on a connection of its own, run on a goroutine
// of its own beside a store that waits on the same lock. Nothing around the
// statement can try it again, so it makes exactly one wait in SQLite's busy
// handler. The two waits run at the same time, under the same load, so a
// busy machine stretches both alike: a test compares the store's time with
// the reference's, not with the clock.
type Reference struct {
	Goroutine string        // set before StartReference returns
	Returned  chan struct{} // closed once Err and Took are set
	Err       error
	Took      time.Duration
}

// StartReference runs query on db, on a goroutine of its own.
func StartReference(db *sql.DB, query string) *Reference {
	r := &Reference{Returned: make(chan struct{})}
	started := make(chan struct{})
	go func() {
		defer close(r.Returned)
		r.Goroutine = GoroutineID()
		close(started)
		start := time.Now()
		_, r.Err = db.ExecContext(context.Background(), query)
		r.Took = time.Since(start)
	}()
	<-started
	return r
}

// RequireOneWait waits for the reference to end and returns how long it
// took. It fails t unless the reference ended within limit with SQLite's busy
// error, after at least four fifths of busyTimeout: one whole wait in the
// busy handler.
func (r *Reference) RequireOneWait(t testing.TB, busyTimeout, limit time.Duration) time.Duration {
	t.Helper()
	select {
	case <-r.Returned:
	case <-time.After(limit):
		t.Fatalf("the reference statement still waited on the lock %v after it started", limit)
	}
	var busy *sqlite.Error
	if !errors.As(r.Err, &busy) || busy.Code()&0xff != sqlite3.SQLITE_BUSY {
		t.Fatalf("the reference statement returned %v after %v, want SQLite's busy error", r.Err, r.Took)
	}
	if r.Took < busyTimeout*4/5 {
		t.Fatalf("the reference statement failed %v after it started: less than four fifths of busy_timeout (%v), so it did not wait out busy_timeout", r.Took, busyTimeout)
	}
	return r.Took
}

// busyHandler is the frame of SQLite's default busy handler in modernc
// sqlite, which sleeps while another connection holds the lock a statement
// needs and gives up once its sleeps add up to busy_timeout.
const busyHandler = "modernc.org/sqlite/lib._sqliteDefaultBusyCallback("

// GoroutineID is the id of the calling goroutine, as its stack names it.
func GoroutineID() string {
	buf := make([]byte, 64)
	buf = buf[:runtime.Stack(buf, false)]
	// The stack starts "goroutine 123 [running]:".
	fields := strings.Fields(string(buf))
	if len(fields) < 2 || fields[0] != "goroutine" {
		panic("sqlitetest: stack does not start with its goroutine: " + string(buf))
	}
	return fields[1]
}

// PollInterval is how often WaitInBusyHandler looks at the goroutine's stack.
// The goroutine can be in the busy handler for this long, and for the time
// the test waits for a processor, before WaitInBusyHandler sees it there. A
// floor of four fifths of busy_timeout (5 s), measured from that sighting,
// leaves about 1 s for a sighting that comes late.
const PollInterval = 10 * time.Millisecond

// MaxRatio is the most a store that makes one wait in the busy handler may
// take, as a multiple of the Reference's one wait beside it. It rejects an
// extra time after that wait only when the extra time is at least 0.15 times
// the reference's wait. So 1 s more, whether a busy wait or a sleep, fails
// while the reference's wait is under about 6.67 s: at 5 s it is a ratio of
// 1.2. At 7.5 s the least extra time it rejects is 1.125 s. With no load and
// with 8 and 12 goroutines spinning in the test's process, both waits
// stretched alike: in 128 test runs (192 stores), a store that made one wait
// took 0.93 to 1.044 times the reference. The store's longest wait was 7.6 s
// and the reference's 7.7 s. 1.15 is 0.106 above the largest ratio and 0.05
// under 1.2.
const MaxRatio = 1.15

// WaitInBusyHandler returns once goroutine id is in SQLite's busy handler,
// with the time just after it read the stack that showed the goroutine
// there. It sees a busy handler's frame, not which database or statement the
// goroutine waits on; in the write-lock tests, the goroutine runs one
// StoreEvent INSERT on the writer's database while another connection holds
// that database's write lock. It fails t if returned closes first (the store
// ended before it waited on the lock) or if limit passes.
func WaitInBusyHandler(t testing.TB, id string, returned <-chan struct{}, limit time.Duration) time.Time {
	t.Helper()
	deadline := time.After(limit)
	tick := time.NewTicker(PollInterval)
	defer tick.Stop()
	for !inBusyHandler(id) {
		select {
		case <-returned:
			t.Fatal("the store ended before it waited in SQLite's busy handler")
		case <-deadline:
			t.Fatalf("the store was not in SQLite's busy handler %v after the test started to look", limit)
		case <-tick.C:
		}
	}
	return time.Now()
}

func inBusyHandler(id string) bool {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	for _, stack := range strings.Split(string(buf), "\n\n") {
		if strings.HasPrefix(stack, "goroutine "+id+" ") {
			return strings.Contains(stack, busyHandler)
		}
	}
	return false
}
