package main

import (
	"bytes"
	"os"
	"os/exec"
	"regexp"
	"testing"
	"time"
)

// parallelSlots bounds how many tests run beside each other (runParallel).
// The tests that call it mostly wait, on timers and fakes: the package used
// 29% of one CPU over its 533 s at main 3420ffa (4 CPUs, under load). On 4
// CPUs of a busy machine (taskset, 2026-12-22), the package took 243 s with
// 4 slots, 212 s with 6, and 224 s with 8, its CPUs full. TestMain raises go
// test's -parallel, which is GOMAXPROCS by default (4 on a CI runner), to
// this bound. The bound holds whatever -parallel is: on a machine with 288
// CPUs, Go's default would start them all at once, and each would wait on the
// others' CPU work.
var parallelSlots = make(chan struct{}, 6)

// runParallel runs t beside the other tests that call it, at most
// cap(parallelSlots) at a time, after every test that does not. A test that
// calls it changes no process state (environment, working directory, default
// logger, signals), writes no package-level variable that only tests set (a
// hook such as openBlink1Command), and touches no package-level variable that
// the program changes while it runs and whose state another test could see
// (a cache shared by configs, such as unitProviders), in it or in any function
// of the module it runs. It may read a hook another test sets: those tests
// run alone and restore it, and run before it. A lock, an atomic counter
// that only orders or names things, a cache of values that never differ
// (applyingSettings, questionsAsked, logging's sdkOfPC), and process state
// every caller sets to the same value and none reads back (the paused
// listener's core-dump limit of zero) are shared safely. A test that bounds
// wall time tightly is best left alone: beside others on a busy machine its
// timing slips. A test whose clock is a testing/synctest bubble's, as the
// gptlive-timeline's live runs, may call it. Call it first, in a top-level
// test only: a test that holds a slot while its subtests wait for one would
// deadlock.
func runParallel(t *testing.T) {
	t.Helper()
	t.Parallel()
	parallelSlots <- struct{}{}
	t.Cleanup(func() { <-parallelSlots })
}

// ownProcessEnv names, in a child runInOwnProcess starts, the one test the
// child runs.
const ownProcessEnv = "GHOST_WISPR_TEST_CHILD"

// runInOwnProcess runs t in a process of its own, beside the other tests
// that call runParallel or it, so what t changes of its process (the
// environment, the default logger, a package-level variable such as
// unitProviders or a test's hook) reaches no other test. The parent holds a
// parallel slot and runs the test binary again with only t; the child runs
// t's body. Call it first, in a top-level test: in the parent it returns
// true, and the test returns. A test that bounds wall time tightly is still
// best left alone (runParallel). A child that hangs times out before the
// parent does (childTimeout), so that the parent prints the child's stacks.
func runInOwnProcess(t *testing.T) bool {
	t.Helper()
	if os.Getenv(ownProcessEnv) == t.Name() {
		return false
	}
	runParallel(t)
	args := []string{"-test.run=^" + regexp.QuoteMeta(t.Name()) + "$", "-test.count=1", "-test.v"}
	if deadline, ok := t.Deadline(); ok {
		args = append(args, "-test.timeout="+childTimeout(time.Until(deadline)).String())
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], args...)
	cmd.Env = append(os.Environ(), ownProcessEnv+"="+t.Name())
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s in a process of its own: %v\n%s", t.Name(), err, out)
	}
	if !bytes.Contains(out, []byte("--- PASS: "+t.Name()+" (")) {
		t.Fatalf("%s did not run in the process of its own:\n%s", t.Name(), out)
	}
	return true
}

// childTimeout is the time limit of a child runInOwnProcess starts with left
// until the parent's own: a tenth less, and at least 10 s less, which the child
// has to start in and, if it hangs, to print its stacks in (2 s was too little
// on a loaded machine). With under 15 s left the child gets a third of it: the
// margin is then under 10 s, and a loaded machine can lose the stacks.
func childTimeout(left time.Duration) time.Duration {
	return max(left-max(left/10, 10*time.Second), left/3)
}
