package phone

import "time"

// The watch's clock in round 10's tests (round10_test.go). The code before
// round 10 has no clock of the watch's own: this copy of the adapter moves
// the test's clock with time itself, so that the tests run on that code and
// fail on their own assertions.

// r10Clock returns the time package's clock, and a function that waits d
// of real time, for call c's watch.
func r10Clock(*Call) (now func() time.Time, advance func(time.Duration)) {
	return time.Now, time.Sleep
}
