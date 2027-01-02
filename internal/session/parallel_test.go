package session

import "testing"

// parallelSlots bounds how many tests run beside each other (runParallel).
// Each test opens its own SQLite store, which uses the processor more than
// it waits; the bound holds whatever -parallel is, so a machine with many
// CPUs does not start them all at once, each then waiting on the others'
// work.
var parallelSlots = make(chan struct{}, 4)

// runParallel runs t beside the other tests that call it, at most
// cap(parallelSlots) at a time, after every test that does not. A test that
// calls it changes no process state (the working directory, which t.Chdir
// changes, the environment, or the default logger) and keeps no wall-time
// bound under 5 s on something that must happen, which the other tests'
// work could make it miss. The claims the store mock hands out come from
// one shared store (claims_mock_test.go), which serves concurrent tests.
// Call it first, in a top-level test only: a test that holds a slot while
// its subtests wait for one would deadlock.
func runParallel(t *testing.T) {
	t.Helper()
	t.Parallel()
	parallelSlots <- struct{}{}
	t.Cleanup(func() { <-parallelSlots })
}
