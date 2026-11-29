package call

import (
	"testing"
	"time"
)

// TestDelayChangeKeepsOneMillisecondBucketsAroundTheFirstDifference fails if
// DelayChange does not give c-link's one-way delay change: each per-mille
// quantile, by nearest rank, of the raw differences (receive time less the
// sender's clock), less the smallest difference, in whole milliseconds; if
// its buckets are not 1 ms wide from 2 s below to 2 s above the first
// difference, with a difference outside them counted in the edge bucket and
// in OutOfRange; if a rank is taken with floating point (99.9 % of 10,000 is
// rank 9,990, which a float product rounds to 9,991); or if Add allocates.
func TestDelayChangeKeepsOneMillisecondBucketsAroundTheFirstDifference(t *testing.T) {
	var h DelayChange
	if h.Count() != 0 || h.QuantileMS(500) != 0 {
		t.Fatalf("an empty DelayChange counts %d and gives a median of %d, want 0 and 0", h.Count(), h.QuantileMS(500))
	}
	// A sender whose clock runs 7 s ahead: every raw difference is about
	// -7 s. The first difference, 40.5 ms above the offset, is bucket 2,000;
	// the smallest, 20.2 ms, is bucket 1,979 and the largest, 41.9 ms, bucket
	// 2,001. The median is the first, 21 buckets above the smallest, and the
	// p99.9 the largest, 22 above.
	offset := -7 * time.Second
	ms := func(f float64) time.Duration { return offset + time.Duration(f*float64(time.Millisecond)) }
	h.Add(ms(40.5))
	h.Add(ms(20.2))
	h.Add(ms(41.9))
	if got := h.QuantileMS(500); got != 21 {
		t.Errorf("median of 40.5, 20.2 and 41.9 ms = %d ms above the smallest, want 21", got)
	}
	if got := h.QuantileMS(999); got != 22 {
		t.Errorf("p99.9 of 40.5, 20.2 and 41.9 ms = %d ms above the smallest, want 22", got)
	}
	if h.OutOfRange() != 0 {
		t.Errorf("out of range = %d with every difference within 2 s of the first, want 0", h.OutOfRange())
	}

	// The edges: 2 s below the first is the first bucket, and anything below
	// it counts there too; 2 s above the first is past the last bucket.
	h.Reset()
	h.Add(ms(0))
	h.Add(ms(-1999.5)) // in range, the first bucket
	if h.OutOfRange() != 0 || h.QuantileMS(1000) != 2000 {
		t.Errorf("1999.5 ms below the first: out of range %d, top %d ms above the smallest; want 0 and 2000", h.OutOfRange(), h.QuantileMS(1000))
	}
	h.Add(ms(-2500))   // below the range: the first bucket, and counted
	h.Add(ms(-2000.5)) // half a millisecond below it: the same
	h.Add(ms(2000))    // at the top edge: past the last bucket, the last, and counted
	if h.OutOfRange() != 3 {
		t.Errorf("out of range = %d after differences 2.5 s and 2000.5 ms below the first and one 2 s above, want 3", h.OutOfRange())
	}
	if got := h.QuantileMS(1000); got != 3999 {
		t.Errorf("the top difference is %d ms above the smallest, want 3999: the last bucket less the first", got)
	}
	if h.Count() != 5 {
		t.Errorf("count = %d, want 5", h.Count())
	}

	// Ranks in whole numbers: 9,990 frames at 40 ms and 10 at 600 ms. The
	// p99.9 is the 9,990th, 40 ms, the smallest: 0.
	h.Reset()
	for i := range 10000 {
		d := 40.0
		if i%1000 == 999 {
			d = 600
		}
		h.Add(ms(d))
	}
	if got := h.QuantileMS(999); got != 0 {
		t.Errorf("p99.9 of 9,990 frames at 40 ms and 10 at 600 ms = %d ms above the smallest, want 0 (rank 9,990)", got)
	}
	if got := h.QuantileMS(1000); got != 560 {
		t.Errorf("the largest of them = %d ms above the smallest, want 560", got)
	}
	if allocs := testing.AllocsPerRun(100, func() { h.Add(ms(41)) }); allocs != 0 {
		t.Errorf("Add allocates %v times, want none", allocs)
	}
}

// TestRoundTripsGiveTheirQuantilesAndTheLongest fails if RoundTrips does not
// give, in whole milliseconds, the per-mille quantiles by nearest rank of the
// ping round trips it was given, from 1 ms buckets that start at 0, and the
// longest exactly, also past the buckets' 4 s.
func TestRoundTripsGiveTheirQuantilesAndTheLongest(t *testing.T) {
	var r RoundTrips
	if r.Count() != 0 {
		t.Fatalf("an empty RoundTrips counts %d, want 0", r.Count())
	}
	for _, d := range []time.Duration{30 * time.Millisecond, 20500 * time.Microsecond, 100 * time.Millisecond} {
		r.Add(d)
	}
	if r.QuantileMS(500) != 30 || r.QuantileMS(999) != 100 || r.MaxMS() != 100 {
		t.Errorf("20.5, 30 and 100 ms give p50 %d, p99.9 %d, longest %d; want 30, 100, 100", r.QuantileMS(500), r.QuantileMS(999), r.MaxMS())
	}
	r.Add(5 * time.Second)
	if r.QuantileMS(1000) != 3999 || r.MaxMS() != 5000 {
		t.Errorf("after a 5 s round trip: top bucket %d, longest %d; want 3999 and 5000", r.QuantileMS(1000), r.MaxMS())
	}
	r.Reset()
	if r.Count() != 0 || r.MaxMS() != 0 {
		t.Errorf("after Reset: count %d, longest %d; want 0 and 0", r.Count(), r.MaxMS())
	}
}
