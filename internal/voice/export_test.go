package voice

import (
	"testing"
	"time"
)

// What package voice_test's rows over the real voice sessions read of the
// loop: its test clock, its waits, what it tells a voice, and a speaker
// device that plays in real time; and the package's runParallel.

// RunParallel is runParallel, for package voice_test's tests.
func RunParallel(t *testing.T) {
	t.Helper()
	runParallel(t)
}

// LoopClock is the loop tests' clock: Now moves only on Advance, which runs
// each timer due by then, in order, on the caller's goroutine.
type LoopClock = fakeLoopClock

// NewLoopClock is a test clock that starts at start.
func NewLoopClock(start time.Time) *LoopClock { return &fakeLoopClock{now: start} }

// NewLoopOn is NewLoop on clock: its time and its timers.
func NewLoopOn(c *LoopConfig, clock *LoopClock) *Loop {
	cfg := *c
	cfg.Clock = clock
	return newLoop(&cfg, loopOptions{after: clock.AfterFunc})
}

// FlushJournal waits until the loop's journal has written its log and
// timing lines.
func (l *Loop) FlushJournal(t testing.TB) {
	t.Helper()
	l.journal.flush(t)
}

// PacedDevice takes each frame as fast as a 48 kHz device plays it.
type PacedDevice = reviewPacedDevice

// The loop's waits, and what it tells a voice.
const (
	LoopNoWordWait     = loopNoWordWait
	LoopQuietWait      = loopQuietWait
	LoopIdleClose      = loopIdleClose
	LoopCheckEvery     = loopCheckEvery
	HeldAnswerContext  = heldAnswerContext
	HeldResultsContext = heldResultsContext
)
