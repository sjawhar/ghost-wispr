package voice

import (
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/fakeclock"
)

// What package voice_test's rows over the real voice sessions read of the
// loop: its test clock, its waits, what it tells a voice, and a speaker
// device that plays in real time; and the package's runParallel.

// RunParallel is runParallel, for package voice_test's tests.
func RunParallel(t *testing.T) {
	t.Helper()
	runParallel(t)
}

// LoopClock is the loop tests' clock.
type LoopClock = fakeclock.Clock

// NewLoopClock is a test clock that starts at start, and that runs its timers
// once t has ended.
func NewLoopClock(t testing.TB, start time.Time) *LoopClock { return fakeclock.New(t, start) }

// NewLoopOn is NewLoop on clock: its time and its timers.
func NewLoopOn(c *LoopConfig, clock *LoopClock) *Loop {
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
