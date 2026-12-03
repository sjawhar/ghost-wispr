package main

import "time"

// clock is the bridge's and the watcher's time: realClock in production, and
// fakeClock (clock_test.go) in tests, so each time bound is tested without
// waiting for it. Until waits for a time, not a span: a wait computed from
// an earlier Now runs late by whatever passed between the two calls, which
// on a test's clock can be a whole step of it.
type clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
	Until(t time.Time) <-chan time.Time
}

type realClock struct{}

func (realClock) Now() time.Time                         { return time.Now() }
func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }
func (realClock) Until(t time.Time) <-chan time.Time     { return time.After(time.Until(t)) }

// ticker ticks every d in real time (realTimeClock).
func (realClock) ticker(d time.Duration) (<-chan time.Time, func()) {
	t := time.NewTicker(d)
	return t.C, t.Stop
}

// realTimeClock is a clock that runs in real time, as the release bridge's
// does: it gives the call mix its beat, a frame every 20 ms to a Pi that
// counts the link down after 250 ms with no message. A test's fakeClock
// moves only when the test moves it, so it gives no beat, and the call mix
// on it sends only the frames Attendee's audio fills.
type realTimeClock interface {
	ticker(d time.Duration) (c <-chan time.Time, stop func())
}
