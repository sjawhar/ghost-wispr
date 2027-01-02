// Package xcorr is the cross-correlation of two sampled signals in FFT blocks,
// with the radix-2 Fourier transform it runs on. Its memory is the lags asked
// for and a few blocks of one FFT size, whatever the signals' lengths: a
// caller that needs many lags asks for them a stretch at a time. callprobe's
// echo analysis (tools/callprobe/analyze) and ghost-wispr measure align use
// it.
package xcorr

import (
	"math"
	"math/bits"
	"math/cmplx"
)

// FFT is a radix-2 Fourier transform of one size, made once and used on each
// block.
type FFT struct {
	twiddle []complex128 // exp(-2πik/n), k < n/2
	reverse []int32      // each index's bits reversed
}

// NewFFT makes the transform of size n, a power of two.
func NewFFT(n int) *FFT {
	f := &FFT{twiddle: make([]complex128, n/2), reverse: make([]int32, n)}
	for k := range f.twiddle {
		s, c := math.Sincos(-2 * math.Pi * float64(k) / float64(n))
		f.twiddle[k] = complex(c, s)
	}
	shift := bits.UintSize - bits.TrailingZeros(uint(n))
	for i := range f.reverse {
		f.reverse[i] = int32(bits.Reverse(uint(i)) >> shift)
	}
	return f
}

// Transform replaces a, of the FFT's size, with its transform, or with its
// inverse scaled by 1/n.
func (f *FFT) Transform(a []complex128, inverse bool) {
	n := len(a)
	for i, j := range f.reverse {
		if int32(i) < j {
			a[i], a[j] = a[j], a[i]
		}
	}
	for size := 2; size <= n; size <<= 1 {
		half, step := size/2, n/size
		for start := 0; start < n; start += size {
			for k := range half {
				w := f.twiddle[k*step]
				if inverse {
					w = cmplx.Conj(w)
				}
				u, v := a[start+k], a[start+k+half]*w
				a[start+k], a[start+k+half] = u+v, u-v
			}
		}
	}
	if inverse {
		scale := complex(1/float64(n), 0)
		for i := range a {
			a[i] *= scale
		}
	}
}

// Correlate is, for each lag from lo to hi, the sum of x[n]·y[n+lag] over
// every n where both have a sample. It holds the hi-lo+1 sums and blocks of
// an FFT size of about three times that, at least 2^14.
func Correlate(x, y []float32, lo, hi int) []float64 {
	lags := hi - lo + 1
	block := min(len(x), max(3*lags, 1<<14))
	return correlateSize(x, y, lo, hi, 1<<bits.Len(uint(block+lags-2)))
}

// correlateSize is Correlate in FFT blocks of size, which must exceed the
// number of lags. Each block of x is transformed with the stretch of y its
// lags reach, packed as one complex signal (x real, y imaginary), so a block
// takes two transforms, not three.
func correlateSize(x, y []float32, lo, hi, size int) []float64 {
	lags := hi - lo + 1
	block := size - lags + 1
	out := make([]float64, lags)
	f := NewFFT(size)
	z := make([]complex128, size)
	c := make([]complex128, size)
	for start := 0; start < len(x); start += block {
		end := min(start+block, len(x))
		clear(z)
		for n := start; n < end; n++ {
			z[n-start] = complex(float64(x[n]), 0)
		}
		// y from start+lo, as far as the block's last sample reaches at lag
		// hi; zero where y has no sample.
		from, to := max(0, start+lo), min(len(y), end-1+hi+1)
		for m := from; m < to; m++ {
			z[m-start-lo] += complex(0, float64(y[m]))
		}
		f.Transform(z, false)
		for k := range size {
			zk, zn := z[k], cmplx.Conj(z[(size-k)%size])
			xk, yk := (zk+zn)/2, (zk-zn)/complex(0, 2)
			c[k] = cmplx.Conj(xk) * yk
		}
		f.Transform(c, true)
		for k := range out {
			out[k] += real(c[k])
		}
	}
	return out
}
