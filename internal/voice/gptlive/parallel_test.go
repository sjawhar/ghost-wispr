package gptlive

import "testing"

// parallelSlots bounds how many tests run beside each other (runParallel).
// The tests mostly wait in real time, on fakes, paced audio and Outputs that
// settle a delta at a time: one after another they took 429 s at main
// 616ccdaf (4 CPUs) with 108 s of CPU, close to go test's 10 minutes for one
// package. The bound holds whatever -parallel is, so a machine with many CPUs
// does not start them all at once, each then waiting on the others' CPU work.
var parallelSlots = make(chan struct{}, 4)

// runParallel runs t beside the other tests that call it, at most
// cap(parallelSlots) at a time, after every test that does not. A test that
// calls it changes no process state (slog's default logger), writes no file
// another test reads (TestWireFixture's -update), and reads nothing of the
// whole process that other tests change (runtime.Stack with all set reads
// every goroutine's stack). The package's code shares only speechOwners, an
// atomic counter that names speeches, between sessions. A test that bounds
// wall time to a second or less (Close within 500 ms, a writer blocked within
// a second, a stalled reader found by its count standing still), or that
// plays a recorded wire in real time and checks when each event came, is best
// left alone: beside others on a busy machine its timing slips. Call it
// first, in a top-level test only: a test that holds a slot while its
// subtests wait for one would deadlock.
func runParallel(t *testing.T) {
	t.Helper()
	t.Parallel()
	parallelSlots <- struct{}{}
	t.Cleanup(func() { <-parallelSlots })
}
