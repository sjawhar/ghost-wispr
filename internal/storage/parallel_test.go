package storage

import "testing"

// parallelSlots bounds how many tests run beside each other (runParallel).
// The tests use the processor more than they wait: one after another they
// took 245 s at main f37cf8c0 (4 CPUs, temporary directories on disk). The
// bound holds whatever -parallel is, so a machine with many CPUs does not
// start them all at once, each then waiting on the others' work.
var parallelSlots = make(chan struct{}, 4)

// runParallel runs t beside the other tests that call it, at most
// cap(parallelSlots) at a time, after every test that does not. A test that
// calls it writes no package-level variable that tests replace
// (vacuumInto, postDeleteMaintenance, truncateWriteAheadLog,
// commitBackupScrub, flushRecordingDirectory, sqliteDriver), as
// failVacuumInto and failWriteAheadLogOverwrite do, and changes no process
// state (the working directory, which t.Chdir changes). The tests that do
// run alone, before it, and restore what they change, so it may read it.
// The package's code writes none of those variables while it runs. Call it
// first, in a top-level test only: a test that holds a slot while its
// subtests wait for one would deadlock.
func runParallel(t *testing.T) {
	t.Helper()
	t.Parallel()
	parallelSlots <- struct{}{}
	t.Cleanup(func() { <-parallelSlots })
}
