package fakeclock_test

import (
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/fakeclock"
)

var start = time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)

// TestAdvanceRunsEachTimerDueByThenInOrderAtItsTime fails if Advance runs a
// timer out of the order the timers fall due (two due at one instant in the
// order they were set), with the clock reading anything but the timer's time,
// or a timer not yet due; or if the clock does not read the time it was
// moved to once Advance returns.
func TestAdvanceRunsEachTimerDueByThenInOrderAtItsTime(t *testing.T) {
	c := fakeclock.New(t, start)
	var ran []string
	set := func(name string, d time.Duration) {
		c.AfterFunc(d, func() {
			if got := c.Now(); !got.Equal(start.Add(d)) {
				t.Errorf("timer %s ran at %v, want %v", name, got, start.Add(d))
			}
			ran = append(ran, name)
		})
	}
	set("30ms", 30*time.Millisecond)
	set("10ms", 10*time.Millisecond)
	set("20ms first", 20*time.Millisecond)
	set("20ms second", 20*time.Millisecond)
	set("50ms", 50*time.Millisecond)
	c.Advance(40 * time.Millisecond)
	if want := []string{"10ms", "20ms first", "20ms second", "30ms"}; !slices.Equal(ran, want) {
		t.Fatalf("Advance(40ms) ran %q, want %q", ran, want)
	}
	if got := c.Now(); !got.Equal(start.Add(40 * time.Millisecond)) {
		t.Fatalf("after Advance(40ms) the clock reads %v, want %v", got, start.Add(40*time.Millisecond))
	}
	c.Advance(10 * time.Millisecond)
	if want := []string{"10ms", "20ms first", "20ms second", "30ms", "50ms"}; !slices.Equal(ran, want) {
		t.Fatalf("a further Advance(10ms) left the timers run %q, want %q", ran, want)
	}
}

// TestATimerSetWhileAdvancingRunsIfDueByThen fails if a timer that another
// timer's function sets is not run by the same Advance when it falls due by
// then, or is run when it falls due later.
func TestATimerSetWhileAdvancingRunsIfDueByThen(t *testing.T) {
	c := fakeclock.New(t, start)
	var ran []string
	c.AfterFunc(10*time.Millisecond, func() {
		ran = append(ran, "first")
		c.AfterFunc(5*time.Millisecond, func() { ran = append(ran, "set at 10ms, due at 15ms") })
		c.AfterFunc(50*time.Millisecond, func() { ran = append(ran, "set at 10ms, due at 60ms") })
	})
	c.Advance(20 * time.Millisecond)
	if want := []string{"first", "set at 10ms, due at 15ms"}; !slices.Equal(ran, want) {
		t.Fatalf("Advance(20ms) ran %q, want %q", ran, want)
	}
}

// TestStopKeepsATimerFromRunning fails if a stopped timer runs, or if Stop
// reports that it stopped a timer that had already run or been stopped.
func TestStopKeepsATimerFromRunning(t *testing.T) {
	c := fakeclock.New(t, start)
	stoppedRan, laterRan := false, false
	stopped := c.AfterFunc(10*time.Millisecond, func() { stoppedRan = true })
	ran := c.AfterFunc(5*time.Millisecond, func() { laterRan = true })
	if !stopped.Stop() {
		t.Fatal("Stop of a timer still to run reported that it stopped nothing")
	}
	if stopped.Stop() {
		t.Fatal("a second Stop reported that it stopped the timer again")
	}
	c.Advance(time.Second)
	if stoppedRan {
		t.Fatal("a stopped timer ran")
	}
	if !laterRan {
		t.Fatal("control: the timer left running did not run")
	}
	if ran.Stop() {
		t.Fatal("Stop of a timer that had run reported that it stopped it")
	}
}

// TestStartedCountsTheTimersOfADuration fails if Started leaves out a timer
// of the duration it is asked for, stopped or not, or counts another's.
func TestStartedCountsTheTimersOfADuration(t *testing.T) {
	c := fakeclock.New(t, start)
	c.AfterFunc(10*time.Second, func() {})
	c.AfterFunc(10*time.Second, func() {}).Stop()
	c.AfterFunc(5*time.Second, func() {})
	for d, want := range map[time.Duration]int{10 * time.Second: 2, 5 * time.Second: 1, time.Second: 0} {
		if got := c.Started(d); got != want {
			t.Errorf("Started(%v) = %d, want %d", d, got, want)
		}
	}
}

// TestKeepStoppedKeepsEachTimerStoppedBeforeItRan fails if a clock told to
// keep its stopped timers keeps none, or keeps one that had already run; or
// if a clock not told to keeps any.
func TestKeepStoppedKeepsEachTimerStoppedBeforeItRan(t *testing.T) {
	for _, keeps := range []bool{false, true} {
		c := fakeclock.New(t, start)
		if keeps {
			c.KeepStopped()
		}
		c.AfterFunc(time.Second, func() {}).Stop()
		ran := c.AfterFunc(time.Millisecond, func() {})
		c.Advance(time.Minute)
		ran.Stop()
		want := 0
		if keeps {
			want = 1
		}
		if got := c.Kept(); got != want {
			t.Errorf("keeps %v: Kept() = %d, want %d", keeps, got, want)
		}
	}
}

// TestATimerRunsOnceItsTestHasEnded fails if a timer still pending when the
// test that made the clock ends does not run then, or if a timer set after
// that end does not run at once: nothing moves the clock by then, so a wait
// on such a timer, as a Close a cleanup begins waits on its budget, would last
// until the test binary's timeout.
func TestATimerRunsOnceItsTestHasEnded(t *testing.T) {
	ran := make(chan string, 2)
	var c *fakeclock.Clock
	t.Run("the test", func(t *testing.T) {
		c = fakeclock.New(t, start)
		c.AfterFunc(time.Hour, func() { ran <- "pending at the end" })
	})
	for _, want := range []string{"pending at the end", "set after the end"} {
		if want == "set after the end" {
			c.AfterFunc(time.Hour, func() { ran <- want })
		}
		select {
		case got := <-ran:
			if got != want {
				t.Fatalf("%q ran, want %q", got, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("the timer %s did not run", want)
		}
	}
}
