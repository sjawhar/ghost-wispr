package audio

import (
	"math"
	"math/rand/v2"
	"testing"
)

// TestUpperHullFindsTheLeastSlopeOfEveryPoint fails if the least slope a
// CaptureClock's hull gives from its points to a point right of them differs
// from the least over every point added, for random points: the rate the
// clock learns would rest on a pair of bounds that is not the tightest.
func TestUpperHullFindsTheLeastSlopeOfEveryPoint(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for trial := range 2000 {
		var h upperHull
		var xs, ys []float64
		x := 0.0
		for range 1 + r.IntN(60) {
			x += 1 + float64(r.IntN(5000))
			y := x*6.25e-5 + r.NormFloat64()*0.01
			if trial%3 == 0 {
				y = x * 6.25e-5 // collinear points
			}
			h.add(x, y)
			xs, ys = append(xs, x), append(ys, y)
			px := x + 1 + float64(r.IntN(5000))
			py := px*6.25e-5 + r.NormFloat64()*0.01
			want := math.Inf(1)
			for i := range xs {
				want = min(want, (py-ys[i])/(px-xs[i]))
			}
			got, ok := h.leastSlopeTo(px, py)
			if !ok || math.Abs(got-want) > 1e-12*math.Max(1, math.Abs(want)) {
				t.Fatalf("trial %d, %d points: least slope to (%v, %v) is %v, want %v", trial, len(xs), px, py, got, want)
			}
		}
	}
	var h upperHull
	if _, ok := h.leastSlopeTo(1, 1); ok {
		t.Fatal("an empty hull gave a slope")
	}
}
