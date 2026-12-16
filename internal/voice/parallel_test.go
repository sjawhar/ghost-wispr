package voice

import "testing"

// parallelSlots bounds how many tests run beside each other (runParallel).
// The tests mostly wait in real time, on timers, fakes and paced audio: one
// after another they took 413 s at main c3a9809e (4 CPUs), close to go
// test's 10 minutes for one package; beside each other they take 143 s, with
// 24 s of CPU. The bound holds whatever -parallel is, so a machine with
// many CPUs does not start them all at once, each then waiting on the
// others' CPU work.
var parallelSlots = make(chan struct{}, 4)

// runParallel runs t beside the other tests that call it, at most
// cap(parallelSlots) at a time, after every test that does not. A test that
// calls it writes no package-level variable that a test shortens
// (ownWordsKept, recentKept, exchangeMax, leadLineDropWithin), changes no
// process state (slog's default logger, GOMAXPROCS), reads nothing of the
// whole process that other tests change (testing.AllocsPerRun counts the
// process's allocations, runtime.Stack with all set reads every goroutine's
// stack, runtime.NumGoroutine counts them), and holds no write of the
// process's one journal worker (a log or timing write that does not return
// holds every test's). The tests that do run alone, before it, and restore
// what they change, so it may read it. The package's code writes none of its
// package-level variables while it runs but the journal (theJournal), which
// the tests share as the process's loops do. A test that bounds wall time
// tightly is best left alone: beside others on a busy machine its timing
// slips. Call it first, in a top-level test only: a test that holds a slot
// while its subtests wait for one would deadlock.
func runParallel(t *testing.T) {
	t.Helper()
	t.Parallel()
	parallelSlots <- struct{}{}
	t.Cleanup(func() { <-parallelSlots })
}
