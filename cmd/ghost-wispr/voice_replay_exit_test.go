package main

import "testing"

// TestMinUsefulStillDecidesTheExitBesideTheBars fails if --min-useful stops
// deciding the replay's exit as it did before the bars: with the bars met, a
// run with fewer useful requests than --min-useful exits 1 and one with as
// many exits 0, and with no --min-useful (-1) only the bars decide.
func TestMinUsefulStillDecidesTheExitBesideTheBars(t *testing.T) {
	doc := func(useful int, barsMet bool) *replayDocument {
		return &replayDocument{Runs: []*replayRun{{
			Summary: replaySummary{Useful: useful, Requests: 13},
			Bars:    &barsReport{Met: barsMet},
		}}}
	}
	for _, tc := range []struct {
		name      string
		useful    int
		barsMet   bool
		minUseful int
		want      int
	}{
		{"bars met, fewer useful than --min-useful", 9, true, 10, 1},
		{"bars met, as many useful as --min-useful", 10, true, 10, 0},
		{"bars met, no --min-useful", 0, true, -1, 0},
		{"bars missed, --min-useful met", 13, false, 10, 1},
		{"bars missed, no --min-useful", 13, false, -1, 1},
	} {
		if got := doc(tc.useful, tc.barsMet).exitCode(tc.minUseful); got != tc.want {
			t.Errorf("%s: exit %d, want %d", tc.name, got, tc.want)
		}
	}
}
