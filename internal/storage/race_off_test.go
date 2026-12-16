//go:build !race

package storage

// raceEnabled is whether this test binary has the race detector, so a
// program a test builds matches it and reuses its build cache.
const raceEnabled = false
