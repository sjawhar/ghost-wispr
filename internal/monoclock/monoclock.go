// Package monoclock reads CLOCK_MONOTONIC, the clock the acceptance driver
// (deploy/pi/accept-voice.sh) times its rig recordings on. A step of the wall
// clock (settimeofday, an NTP step) does not move it, so the driver can compare
// the voice's times with its own across one. Each event the driver compares
// reads it where the event's time is taken, right beside its time.Now, and
// carries both readings: nothing converts a time.Time to this clock, so no
// conversion can be off.
package monoclock

import (
	"math"
	"time"

	"golang.org/x/sys/unix"
)

// Stamp is one instant read on two clocks: Wall from time.Now, for the journal
// and for people, and Mono, CLOCK_MONOTONIC in nanoseconds, read right after
// it, the instant the driver compares; 0 when that clock could not be read.
type Stamp struct {
	Wall time.Time
	Mono int64
}

// Now reads both clocks as one instant (stamp).
func Now() Stamp { return stamp(time.Now, Read) }

// stampTries bounds the reads of one stamp.
const stampTries = 10

// stampSpread bounds how far apart a stamp's two readings may lie. Read
// beside each other they lie about a microsecond apart, but a goroutine can be
// held up between them, on its way back from the monotonic clock's system
// call or by the kernel, for milliseconds on a busy machine.
const stampSpread = 100 * time.Microsecond

// stamp reads the wall clock, then the monotonic clock, then the wall clock
// again, which bounds how far apart the first two lie. A read whose two wall
// readings lie more than stampSpread apart is made again, up to stampTries
// reads, and the read whose readings lie closest is given.
func stamp(wallNow func() time.Time, monoNow func() int64) Stamp {
	var best Stamp
	bestSpread := time.Duration(math.MaxInt64)
	for range stampTries {
		wall := wallNow()
		mono := monoNow()
		spread := wallNow().Sub(wall)
		if spread < bestSpread {
			best, bestSpread = Stamp{Wall: wall, Mono: mono}, spread
		}
		if spread <= stampSpread {
			break
		}
	}
	return best
}

// Read returns CLOCK_MONOTONIC in nanoseconds, or 0 when it cannot be read.
func Read() int64 {
	var ts unix.Timespec
	if unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts) != nil {
		return 0
	}
	return ts.Nano()
}
