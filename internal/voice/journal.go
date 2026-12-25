package voice

import (
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"
)

// journalCap bounds the writes the journal holds unwritten, of every loop
// together. A write beyond it is dropped and counted (journal.write). Voice
// logs a few lines a second: 1024 lines is minutes of them, and well under a
// megabyte.
const journalCap = 1024

// journalQueue is the process's journal: the writes every loop queued, in
// order, and the one worker that makes them. The loop logs, and writes its
// timing lines, with its lock held, and both go to the service's journal. A
// write there can stall for seconds, as journald's can behind a busy SD card,
// and under the lock it held up the exchange's end and a stop with it: a
// test's log write, its output on a busy disk, stalled 1.9 to 4.1 s while the
// exchange ended, and the voice's session closed only after it (INFRA-1027).
// A write that never returns holds the worker for good, and the worker lives
// as long as the process: no loop leaves a goroutine behind on it.
//
// The journal keeps nothing of a loop but its queued writes:
// a write refused because the journal is full only counts in refused, and
// the worker reports the count through the process's logger (log.Printf,
// journald on the Pi), before the next write it makes. A reader of the
// journal (the acceptance driver) learns that lines were lost, not whose.
type journalQueue struct {
	once    sync.Once
	mu      sync.Mutex
	entries []journalEntry // at most journalCap writes, and the marks of FlushJournal calls
	refused atomic.Int64   // writes refused, of every owner, not yet reported
	wake    chan struct{}
}

// journalEntry is one queued write, and the journal it belongs to: nil for a
// write that is no journal's, which no close waits for or drops (post).
type journalEntry struct {
	j *journal
	w func()
}

// theJournal is the process's journal.
var theJournal journalQueue

// journal is a loop's part of the process's journal: its
// log lines (Logf) and its timing lines (Timing). A caller only queues the
// write, and never waits for it. A loop with loopOptions.syncJournal has a
// nil journal: write, post and close then act on their caller, and the loop
// logs through its own logf, not through printf, which needs a journal.
type journal struct {
	q    *journalQueue
	logf func(string, ...any) // the owner's log
	// Under q.mu:
	pending int           // writes of j queued or being made
	closed  bool          // close was called: a write is made on its caller
	drained chan struct{} // closed once pending is 0, after close
}

// newJournal is a journal whose log lines go to logf, on the process's
// journal, whose worker it starts if none runs.
func newJournal(logf func(string, ...any)) *journal {
	theJournal.start()
	return &journal{q: &theJournal, logf: logf}
}

// start starts q's worker if none runs.
func (q *journalQueue) start() {
	q.once.Do(func() {
		q.wake = make(chan struct{}, 1)
		go q.run()
	})
}

// FlushJournal waits, up to d, until the process's journal has made every
// write queued before the call, of every loop, and reports
// whether it has. Their log lines and timing lines reach their Logf and
// Timing from the journal's worker, after the call that made them returned:
// a test that reads them calls FlushJournal first. Its mark is no write: it
// is queued even when the journal is full, and counts as no dropped line.
func FlushJournal(d time.Duration) bool {
	q := &theJournal
	q.start()
	done := make(chan struct{})
	q.mu.Lock()
	q.entries = append(q.entries, journalEntry{w: func() { close(done) }})
	q.mu.Unlock()
	q.signal()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// run makes the queued writes, one at a time, in order, for the life of the
// process. Before each, and whenever it has made the last, it reports the
// writes refused since its last report, and counts them reported only once
// that line's write has returned.
func (q *journalQueue) run() {
	for {
		if n := q.refused.Load(); n > 0 {
			log.Printf("voice: journal dropped %d lines", n)
			q.refused.Add(-n)
		}
		q.mu.Lock()
		if len(q.entries) == 0 {
			q.mu.Unlock()
			<-q.wake
			continue
		}
		e := q.entries[0]
		q.entries[0] = journalEntry{}
		q.entries = q.entries[1:]
		q.mu.Unlock()
		e.w()
		if j := e.j; j != nil {
			q.mu.Lock()
			j.pending--
			if j.pending == 0 && j.drained != nil {
				close(j.drained)
				j.drained = nil
			}
			q.mu.Unlock()
		}
	}
}

// pushLocked queues w as a write of j (nil for none), or, with the journal
// full, counts it refused and drops it; it reports whether it queued w. q.mu
// is held.
func (q *journalQueue) pushLocked(j *journal, w func()) bool {
	if len(q.entries) >= journalCap {
		q.refused.Add(1)
		return false
	}
	q.entries = append(q.entries, journalEntry{j: j, w: w})
	if j != nil {
		j.pending++
	}
	return true
}

// signal wakes the worker, if it waits.
func (q *journalQueue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// write queues w. When the journal holds journalCap writes it drops w and
// counts it: the worker writes "voice: journal dropped N lines" before the
// next write it makes. Once j is closed, or on a nil journal, w is made at
// once on the caller.
func (j *journal) write(w func()) {
	if j == nil {
		w()
		return
	}
	q := j.q
	q.mu.Lock()
	if j.closed {
		q.mu.Unlock()
		w()
		return
	}
	queued := q.pushLocked(j, w)
	q.mu.Unlock()
	if queued {
		q.signal()
	}
}

// printf queues a log line, formatted at once, for j's log.
func (j *journal) printf(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	logf := j.logf
	j.write(func() { logf("%s", line) })
}

// post queues a line for the process's logger, as no journal's write: no
// close waits for it or drops it, and it keeps nothing of j. A Close posts
// its note of goroutines that did not return, so that it neither waits on a
// log nor loses the note to its own limit. A nil journal logs it on the
// caller.
func (j *journal) post(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	if j == nil {
		log.Print(line)
		return
	}
	q := j.q
	q.mu.Lock()
	queued := q.pushLocked(nil, func() { log.Print(line) })
	q.mu.Unlock()
	if queued {
		q.signal()
	}
}

// close waits, up to d, until j's writes are made, and reports whether they
// were; a write after it is made on its caller. A write still stalled at d
// stays with the worker, and j's writes queued behind it are dropped: a
// test's log after the test ended is a failure, and at shutdown the service
// exits anyway. close calls no log. A nil journal holds no write.
func (j *journal) close(d time.Duration) bool {
	if j == nil {
		return true
	}
	q := j.q
	q.mu.Lock()
	j.closed = true
	if j.pending == 0 {
		q.mu.Unlock()
		return true
	}
	drained := make(chan struct{})
	j.drained = drained
	q.mu.Unlock()
	select {
	case <-drained:
		return true
	case <-time.After(d):
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	j.drained = nil
	if j.pending == 0 { // its last write ended as d did
		return true
	}
	kept := q.entries[:0]
	for _, e := range q.entries {
		if e.j == j {
			j.pending--
		} else {
			kept = append(kept, e)
		}
	}
	clear(q.entries[len(kept):])
	q.entries = kept
	return false
}
