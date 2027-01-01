// Package sqlitetest lets a test see a store wait in SQLite's busy handler.
package sqlitetest

import (
	"runtime"
	"strings"
	"testing"
	"time"
)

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

// WaitInBusyHandler returns once goroutine id is in SQLite's busy handler.
// It fails t if returned closes first (the store ended before it waited on
// the lock) or if limit passes.
func WaitInBusyHandler(t testing.TB, id string, returned <-chan struct{}, limit time.Duration) {
	t.Helper()
	deadline := time.After(limit)
	tick := time.NewTicker(10 * time.Millisecond)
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
