package voice

import (
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/fakeclock"
)

// What package voice_test's rows over the real voice sessions read of the
// loop: a loop on a test clock, its waits, what it tells a voice, and a
// speaker device that plays in real time; and the package's runParallel.

// RunParallel is runParallel, for package voice_test's tests.
func RunParallel(t *testing.T) {
	t.Helper()
	runParallel(t)
}

// NewLoopOn is NewLoop on clock: its time and its timers.
func NewLoopOn(c *LoopConfig, clock *fakeclock.Clock) *Loop {
	cfg := *c
	cfg.Clock = clock
	return newLoop(&cfg, loopOptions{after: clock.AfterFunc})
}

// PacedDevice takes each frame as fast as a 48 kHz device plays it.
type PacedDevice = pacedDevice

// The loop's waits, and what it tells a voice.
const (
	LoopNoWordWait    = loopNoWordWait
	LoopWorkWait      = loopWorkWait
	LoopIdleClose     = loopIdleClose
	LoopCheckEvery    = loopCheckEvery
	HeldAnswerContext = heldAnswerContext
)
