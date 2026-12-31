package voice

import (
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/fakeclock"
)

// What package voice_test's rows over the real voice sessions read of the
// loop: a loop on a test clock, its waits, what it tells a voice and when it
// has told it, and a speaker device that plays in real time; and the
// package's runParallel.

// RunParallel is runParallel, for package voice_test's tests.
func RunParallel(t *testing.T) {
	t.Helper()
	runParallel(t)
}

// WaitSounds is waitSounds, for package voice_test's tests.
func WaitSounds(t *testing.T, l *Loop) {
	t.Helper()
	waitSounds(t, l)
}

// NewLoopOn is NewLoop on clock: its time and its timers.
func NewLoopOn(c *LoopConfig, clock *fakeclock.Clock) *Loop {
	cfg := *c
	cfg.Clock = clock
	return newLoop(&cfg, loopOptions{after: clock.AfterFunc})
}

// NewBubbleLoopOn is NewLoopOn for a loop run in a testing/synctest bubble:
// it writes its log and timing lines on their caller
// (loopOptions.syncJournal), as the process's journal worker cannot run in a
// bubble.
func NewBubbleLoopOn(c *LoopConfig, clock *fakeclock.Clock) *Loop {
	cfg := *c
	cfg.Clock = clock
	return newLoop(&cfg, loopOptions{after: clock.AfterFunc, syncJournal: true})
}

// FlushTalks waits until each open talk of l has run what it had queued for
// its conversation (its mutes and unmutes among them), and reports false if
// that took longer than d. A check that reads what reached the voice after
// it sees each of them.
func FlushTalks(l *Loop, d time.Duration) bool {
	l.mu.Lock()
	var ran []chan struct{}
	for _, tk := range l.talks {
		q := tk.ops
		q.mu.Lock()
		if !q.closed {
			done := make(chan struct{})
			q.fs = append(q.fs, func() { close(done) })
			ran = append(ran, done)
		}
		q.mu.Unlock()
		q.signal()
	}
	l.mu.Unlock()
	deadline := time.After(d)
	for _, done := range ran {
		select {
		case <-done:
		case <-deadline:
			return false
		}
	}
	return true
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
