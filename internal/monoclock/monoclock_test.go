package monoclock

import (
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func clockMonotonic(t *testing.T) int64 {
	t.Helper()
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		t.Fatalf("CLOCK_MONOTONIC: %v", err)
	}
	return ts.Nano()
}

// TestNowReadsTheMonotonicClockAtTheCall fails if a Stamp's Mono is not
// CLOCK_MONOTONIC read during the call to Now: it must lie between a read of
// that clock before the call and one after, with no tolerance, as the
// acceptance driver compares it with its own reads. A conversion from Go's
// clock calibrated once at startup lands outside the bracket by as long as
// that calibration was held up.
func TestNowReadsTheMonotonicClockAtTheCall(t *testing.T) {
	for range 1000 {
		before := clockMonotonic(t)
		got := Now()
		after := clockMonotonic(t)
		if got.Mono < before || got.Mono > after {
			t.Fatalf("Now().Mono = %d, outside [%d, %d]", got.Mono, before, after)
		}
	}
}

// TestNowReadsTheWallClockBesideIt fails if a Stamp's Wall is not time.Now
// read during the same call: the journal selects lines by it.
func TestNowReadsTheWallClockBesideIt(t *testing.T) {
	before := time.Now()
	got := Now()
	after := time.Now()
	if got.Wall.Before(before) || got.Wall.After(after) {
		t.Fatalf("Now().Wall = %v, outside [%v, %v]", got.Wall, before, after)
	}
}

// TestNowReadsAgainWhenItsReadingsLieApart fails if Now gives a Stamp whose
// Wall and Mono may lie further apart than stampSpread when a closer pair
// could be read, or reads more than stampTries times, or gives a later
// instant than the one its read began at. A goroutine held up between the two
// readings, on its way back from the monotonic clock's system call or by the
// kernel, gave a stamp whose clocks lay 1.6 ms apart (TestOrdinaryStartsAreTimed
// in CI run 47477826200). The wall clock read again after the monotonic one
// bounds how far apart they lie; when every read was held up, Now keeps the
// closest. A stamp read again is still the instant of its first wall reading,
// its monotonic reading moved back by the wall time since: a later instant
// would put the stamp after whatever happened while its read was held up
// (Sol's review of #243 at 2f945464: a Cancel then hid a speech's start).
func TestNowReadsAgainWhenItsReadingsLieApart(t *testing.T) {
	held := 2 * time.Millisecond
	everyRead := make([]time.Duration, stampTries)
	for k := range everyRead {
		everyRead[k] = held
	}
	everyRead[4] = time.Millisecond // the closest of the held-up reads
	for _, tc := range []struct {
		name string
		gaps []time.Duration // each read's time from its wall reading to the next
		want int             // the read whose two clocks Now keeps
	}{
		{"the first read is close", []time.Duration{time.Microsecond}, 0},
		{"the first read was held up", []time.Duration{held, time.Microsecond}, 1},
		{"a read exactly stampSpread apart", []time.Duration{held, stampSpread}, 1},
		{"every read was held up", everyRead, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const monoBase = 5_000_000_000
			var walls []time.Time
			var monos []int64 // the k'th read's monotonic reading: k+1 ns after its wall reading
			start := time.Unix(1_000_000, 0)
			at := start
			for k, gap := range tc.gaps {
				monos = append(monos, monoBase+int64(at.Sub(start))+int64(k+1))
				walls = append(walls, at, at.Add(gap))
				at = at.Add(gap + time.Millisecond)
			}
			read := walls
			wallNow := func() time.Time {
				if len(read) == 0 {
					t.Fatalf("Now read the wall clock more than the %d times of %d reads", len(walls), len(tc.gaps))
				}
				w := read[0]
				read = read[1:]
				return w
			}
			monoReads := 0
			monoNow := func() int64 {
				monoReads++
				return monos[monoReads-1]
			}

			got := From(wallNow, monoNow)

			// The instant of the first wall reading, on the monotonic clock as
			// read k measured it: k+1 ns after.
			if want := int64(monoBase + tc.want + 1); !got.Wall.Equal(walls[0]) || got.Mono != want {
				t.Fatalf("stamp = %v, %d; want the first wall reading %v and read %d's monotonic reading moved back to it, %d", got.Wall, got.Mono, walls[0], tc.want, want)
			}
			if len(read) != 0 || monoReads != len(tc.gaps) {
				t.Fatalf("Now made %d reads and left %d wall readings; want the %d reads, each with its two wall readings", monoReads, len(read), len(tc.gaps))
			}
		})
	}
}
