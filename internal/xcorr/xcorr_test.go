package xcorr

import (
	"math"
	"math/rand/v2"
	"testing"
)

// The cross-correlation runs in FFT blocks; each lag's value is the direct
// sum over every sample where both files have one. A block boundary off by
// one, a negative lag counted from the wrong end, or a missing zero past a
// file's end changes some lag's sum.
func TestCorrelateMatchesTheDirectSum(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	signal := func(n int) []float32 {
		x := make([]float32, n)
		for i := range x {
			x[i] = float32(r.NormFloat64())
		}
		return x
	}
	for _, tc := range []struct {
		name           string
		nx, ny, lo, hi int
		size           int
	}{
		{"both signs of lag, many blocks", 3000, 2600, -150, 220, 1024},
		{"the reference longer than the recording", 2600, 700, -400, 90, 1024},
		{"positive lags only, as an autocorrelation", 3000, 3000, 0, 40, 256},
		{"one block", 500, 500, -20, 20, 4096},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x, y := signal(tc.nx), signal(tc.ny)
			got := correlateSize(x, y, tc.lo, tc.hi, tc.size)
			if len(got) != tc.hi-tc.lo+1 {
				t.Fatalf("got %d lags, want %d", len(got), tc.hi-tc.lo+1)
			}
			for i := range got {
				lag := tc.lo + i
				var want float64
				for n := range x {
					if m := n + lag; m >= 0 && m < len(y) {
						want += float64(x[n]) * float64(y[m])
					}
				}
				if math.Abs(got[i]-want) > 1e-6 || math.IsNaN(got[i]) {
					t.Fatalf("lag %d: got %v, want %v", lag, got[i], want)
				}
			}
		})
	}
}
