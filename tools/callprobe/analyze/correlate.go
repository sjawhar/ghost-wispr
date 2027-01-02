package analyze

import (
	"math/bits"

	"github.com/sjawhar/ghost-wispr/internal/xcorr"
)

// correlate is, for each lag from lo to hi, the sum of x[n]·y[n+lag] over
// every n where both have a sample (xcorr.Correlate).
func correlate(x, y []float32, lo, hi int) []float64 {
	return xcorr.Correlate(x, y, lo, hi)
}

// filter is x through the echo path h over the lags first to
// first+len(h)-1: for each m below n, the sum of h[j]·x[m-first-j] over
// every j where x has that sample.
func filter(x []float32, h []float64, first, n int) []float32 {
	return filterSize(x, h, first, n, 1<<bits.Len(uint(max(4*len(h), 1<<14)-1)))
}

// filterSize is filter in FFT blocks of size, which must exceed len(h)-1.
// Each block of x is transformed, multiplied by the path's transform, and
// added back at its place, the path's tail running on into the next block's.
func filterSize(x []float32, h []float64, first, n, size int) []float32 {
	out := make([]float32, n)
	block := size - len(h) + 1
	f := xcorr.NewFFT(size)
	path := make([]complex128, size)
	for j, v := range h {
		path[j] = complex(v, 0)
	}
	f.Transform(path, false)
	z := make([]complex128, size)
	for start := 0; start < len(x) && start+first < n; start += block {
		end := min(start+block, len(x))
		if end+first+len(h) < 2 { // each sample the block gives is before out's first
			continue
		}
		clear(z)
		for i := start; i < end; i++ {
			z[i-start] = complex(float64(x[i]), 0)
		}
		f.Transform(z, false)
		for k := range z {
			z[k] *= path[k]
		}
		f.Transform(z, true)
		for i, v := range z[:end-start+len(h)-1] {
			if m := start + first + i; m >= 0 && m < n {
				out[m] += float32(real(v))
			}
		}
	}
	return out
}
