package audio

import (
	"fmt"
	"testing"
	"time"
)

var clockTestStart = time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC)

// periodLooks drives a CaptureClock at 16 kHz on 250 ms periods: count
// counts one more period between a look at before and one at after, reads
// it and times it.
type periodLooks struct {
	clock   *CaptureClock
	counted int
}

func newPeriodLooks() *periodLooks {
	c := NewCaptureClock(16000)
	c.Start(clockTestStart)
	return &periodLooks{clock: c}
}

func (p *periodLooks) look(at time.Time) { p.clock.Look(at, p.counted-p.clock.read, at) }

func (p *periodLooks) count(before, after time.Time) time.Time {
	p.look(before)
	p.counted += 4000
	p.look(after)
	p.clock.Took(4000)
	return p.clock.Stamp()
}

// near counts period k between looks 5 ms before and 5 ms after it ended, as
// while the reads keep up.
func (p *periodLooks) near(k int) time.Time {
	end := periodEnd(k)
	return p.count(end.Add(-5*time.Millisecond), end.Add(5*time.Millisecond))
}

// far counts period k with one look, 5 ms after it ended and a period after
// the look before: a rise between looks further apart than two looks, as
// while the reads are late.
func (p *periodLooks) far(k int) time.Time {
	p.counted += 4000
	p.look(periodEnd(k).Add(5 * time.Millisecond))
	p.clock.Took(4000)
	return p.clock.Stamp()
}

// periodEnd is when period k (from 1) of a capture that began at the start
// ended.
func periodEnd(k int) time.Time { return clockTestStart.Add(time.Duration(k) * 250 * time.Millisecond) }

// TestCaptureClockWaitsOnAJumpAtAnyWindow fails if a lower bound that moves a
// time later by more than a look (10 ms) moves it at once after a rise whose
// look left a window of 10 ms, 19.9 ms, 20.1 ms or 200 ms on its count, or
// does not move it at the next rise that agrees. A jump may be a period
// counted late (row (h)), and a period counted late while the reads are
// behind leaves nothing to read, so the rise that shows it comes after a
// narrow window right after wide ones, as at a catch-up (H2).
func TestCaptureClockWaitsOnAJumpAtAnyWindow(t *testing.T) {
	const look = 10 * time.Millisecond
	for _, window := range []time.Duration{10 * time.Millisecond, 19900 * time.Microsecond, 20100 * time.Microsecond, 200 * time.Millisecond} {
		t.Run(fmt.Sprintf("a window of %v", window), func(t *testing.T) {
			p := newPeriodLooks()
			// Ten periods read as they end, each counted between a look
			// 5 ms before its end and one 5 ms after.
			for k := 1; k <= 10; k++ {
				end := periodEnd(k)
				if got := p.count(end.Add(-5*time.Millisecond), end.Add(5*time.Millisecond)); got.Sub(end).Abs() > look {
					t.Fatalf("period %d timed %v from its end, want within %v", k, got.Sub(end), look)
				}
			}
			// The eleventh counted with a window of window.
			end := periodEnd(11)
			p.count(end.Add(5*time.Millisecond-window), end.Add(5*time.Millisecond))
			// The twelfth and thirteenth come 100 ms late: the capture
			// dropped 100 ms.
			end = periodEnd(12).Add(100 * time.Millisecond)
			if got := p.count(end.Add(-5*time.Millisecond), end.Add(5*time.Millisecond)); got.Sub(periodEnd(12)).Abs() > look {
				t.Errorf("after a window of %v the jump moved the time %v from where the periods before put it, want it to wait for the next rise", window, got.Sub(periodEnd(12)))
			}
			end = periodEnd(13).Add(100 * time.Millisecond)
			if got := p.count(end.Add(-5*time.Millisecond), end.Add(5*time.Millisecond)); got.Sub(end).Abs() > look {
				t.Errorf("after a window of %v the next rise that agrees left the time %v from the period's end, want within %v", window, got.Sub(end), look)
			}
		})
	}
}

// TestCaptureClockBoundsACountByTheStartOfTheLookBefore fails if a period
// is timed more than a look (10 ms) from its end when two periods in a row
// are each counted after a look that read the count 5 ms before the period
// ended and returned 60 ms after, as a look held up after its read is. Such
// a look gives the count when it began, so the frames it did not count may
// have come at any time after its start: a lower bound from its end put the
// second period 60 ms late (the first waited on the jump).
func TestCaptureClockBoundsACountByTheStartOfTheLookBefore(t *testing.T) {
	p := newPeriodLooks()
	for k := 1; k <= 13; k++ {
		end := periodEnd(k)
		var got time.Time
		if k == 11 || k == 12 {
			p.clock.Look(end.Add(-5*time.Millisecond), p.counted-p.clock.read, end.Add(60*time.Millisecond))
			p.counted += 4000
			p.look(end.Add(65 * time.Millisecond))
			p.clock.Took(4000)
			got = p.clock.Stamp()
		} else {
			got = p.count(end.Add(-5*time.Millisecond), end.Add(5*time.Millisecond))
		}
		if got.Sub(end).Abs() > 10*time.Millisecond {
			t.Errorf("period %d timed %v from its end, want within 10ms (a look)", k, got.Sub(end))
		}
	}
}

// TestCaptureClockReportsWhenTheCountShowedTheCapture fails if the report on
// the first 10 s after a start (the microphone's journal line) does not
// bound a 30 ms delay from the start to the capture within a look, with the
// step as the least and the longest, even, and nothing counted late; does not show a period counted 60 ms late
// as counted at least 50 ms later than the others; or comes before 10 s, more
// than once a start, or not again after the next start.
func TestCaptureClockReportsWhenTheCountShowedTheCapture(t *testing.T) {
	run := func(t *testing.T, delay time.Duration, late map[int]time.Duration) CaptureReport {
		p := newPeriodLooks()
		var report CaptureReport
		for k := 1; k <= 44; k++ {
			shown := periodEnd(k).Add(delay + late[k])
			p.count(shown.Add(-4*time.Millisecond), shown.Add(6*time.Millisecond))
			r, ok := p.clock.Report()
			if ok != (k == 40) {
				t.Fatalf("after %d periods a report came: %v, want one after 10 s of capture, once", k, ok)
			}
			if ok {
				report = r
			}
		}
		p.clock.Start(clockTestStart.Add(time.Minute))
		if p.clock.reported {
			t.Fatal("a new start kept the report given, want a new report for it")
		}
		return report
	}
	t.Run("capture 30ms after the start", func(t *testing.T) {
		r := run(t, 30*time.Millisecond, nil)
		if r.ShownAfter > 30*time.Millisecond || r.ShownBy < 30*time.Millisecond || r.ShownBy-r.ShownAfter > 10*time.Millisecond || r.Step != 4000 || r.Longest != 4000 || r.Uneven || r.CountedLate != 0 || r.Rises != 40 {
			t.Errorf("report %+v, want 30ms between ShownAfter and ShownBy, a look apart at most, step 4000 the least and the longest, not uneven, 40 rises, nothing counted late", r)
		}
	})
	t.Run("a period counted 60ms late", func(t *testing.T) {
		if r := run(t, 0, map[int]time.Duration{20: 60 * time.Millisecond}); r.CountedLate < 50*time.Millisecond {
			t.Errorf("report %+v, want a period counted at least 50ms later than the others", r)
		}
	})
}

// TestCaptureClockKeepsACatchUpReportUntilItIsTaken fails if a run of late
// reads that ends before the report on the run before it is taken (CaughtUp)
// drops what that report holds. The microphone asks once a buffer, and where
// the count rises several times a buffer, two runs can end between two asks.
// Here the first run is 2 s late, with one buffer read 100 ms after its end,
// and in the second after its catch-up the capture drops 100 ms and then
// gains it back, which moves a time 100 ms later and steps one back by about
// as much; the second run is 1.5 s late, and the run after it ends it. The
// report must be late for 3.5 s and keep the first run's moves and late read;
// then the run after them gives its own, 1.5 s late; then none.
func TestCaptureClockKeepsACatchUpReportUntilItIsTaken(t *testing.T) {
	const ms = time.Millisecond
	p := newPeriodLooks()
	var shift time.Duration // how long after periodEnd the capture's periods end
	near := func(k int) {
		end := periodEnd(k).Add(shift)
		p.count(end.Add(-5*ms), end.Add(5*ms))
	}
	// far counts period k with one look, after it ended and a period after
	// the look before: a rise between looks further apart than two looks, as
	// while the reads are late.
	far := func(k int, after time.Duration) {
		p.counted += 4000
		p.look(periodEnd(k).Add(shift + after))
		p.clock.Took(4000)
		p.clock.Stamp()
	}
	k := 1
	for ; k <= 40; k++ {
		near(k)
	}
	for ; k <= 48; k++ { // a run 2 s late, period 43 read 100 ms after its end
		after := 5 * ms
		if k == 43 {
			after = 105 * ms
		}
		far(k, after)
	}
	for ; k <= 53; k++ { // its catch-up and the second after it, which ends it
		switch k {
		case 50:
			shift = 100 * ms // the capture drops 100 ms
		case 52:
			shift = 0 // and gains it back
		}
		near(k)
	}
	for ; k <= 59; k++ { // a run 1.5 s late
		far(k, 5*ms)
	}
	near(k) // its catch-up
	k++
	far(k, 5*ms) // the next run ends it
	k++
	r, ok := p.clock.CaughtUp()
	t.Logf("report after the two runs: %+v (%v)", r, ok)
	switch {
	case !ok || r.Late != 3500*ms:
		t.Fatalf("after runs 2s and 1.5s late the report is %+v (%v), want one late for 3.5s: a report not taken was lost", r, ok)
	case r.Later < 90*ms || r.Later > 110*ms || r.Back < 80*ms || r.Back > 110*ms:
		t.Errorf("after the two runs the report moved later by %v and back by %v, want the first run's moves, about 100ms later and 80 to 110ms back", r.Later, r.Back)
	case r.ReadLate < 100*ms || r.ReadLate > 110*ms:
		t.Errorf("after the two runs the report read late by %v, want the first run's, about 105ms", r.ReadLate)
	}
	for end := k + 5; k < end; k++ { // the next run goes on: 1.5 s late
		far(k, 5*ms)
	}
	for end := k + 5; k < end; k++ {
		near(k)
	}
	if r, ok := p.clock.CaughtUp(); !ok || r.Late != 1500*ms || r.Later > ms || r.Back > ms {
		t.Errorf("after the next run the report is %+v (%v), want its own: late for 1.5s, no move", r, ok)
	}
	if r, ok := p.clock.CaughtUp(); ok {
		t.Errorf("a report came again: %+v, want each once", r)
	}
}

// TestCaptureClockKeepsTheFirstRunsRateLearnedInAMergedReport fails if a
// report that folds in a later run (CaughtUp was not asked between them) says
// the rate was learned before it when it was learned only after the first run:
// the moves of the first run came before the rate was learned.
func TestCaptureClockKeepsTheFirstRunsRateLearnedInAMergedReport(t *testing.T) {
	p := newPeriodLooks()
	k := 0
	periods := func(n int, count func(int) time.Time) {
		for range n {
			k++
			count(k)
		}
	}
	periods(40, p.near)
	periods(8, p.far)  // a run 2 s late, before the rate is learned
	periods(5, p.near) // its catch-up, and the second after it: it ends
	for !p.clock.learned {
		if k > 10000 {
			t.Fatalf("the rate was not learned after %d periods of close looks", k)
		}
		periods(1, p.near)
	}
	t.Logf("the rate learned by period %d", k)
	periods(6, p.far)  // a run 1.5 s late, after the rate is learned
	periods(1, p.near) // its catch-up
	periods(1, p.far)  // the next run ends it
	r, ok := p.clock.CaughtUp()
	t.Logf("report after the two runs: %+v (%v)", r, ok)
	if !ok || r.Late != 3500*time.Millisecond || r.Learned {
		t.Errorf("after runs 2s and 1.5s late, the rate learned between them, the report is %+v (%v), want one late for 3.5s that says the rate was not learned before it", r, ok)
	}
}

// TestCaptureClockKeepsALateRunsReportThroughAJump fails if a jump of the
// time that the next rise agreed with, while a run of late reads is open,
// changes the run's report: it must keep the run's whole late time and give
// the move. The reads come late for 8 periods (looks 250 ms apart), and in the
// fifth the capture drops 300 ms, more than the looks' window, so the rises
// after it move the lower bound later by more than a look, and the second of
// them agrees (period 47, in the run). The reads then keep up, and the rest
// of the drop moves the time later in the report the catch-up opened.
func TestCaptureClockKeepsALateRunsReportThroughAJump(t *testing.T) {
	const ms = time.Millisecond
	const drop = 300 * ms
	p := newPeriodLooks()
	for k := 1; k <= 40; k++ {
		p.near(k)
	}
	farAt := func(k int, shift time.Duration) {
		p.counted += 4000
		p.look(periodEnd(k).Add(shift + 5*ms))
		p.clock.Took(4000)
		p.clock.Stamp()
	}
	for k := 41; k <= 48; k++ {
		shift := time.Duration(0)
		if k >= 45 {
			shift = drop
		}
		farAt(k, shift)
		if r, ok := p.clock.CaughtUp(); ok {
			t.Fatalf("a report came in the run, after period %d: %+v", k, r)
		}
	}
	var got []CatchUpReport
	for k := 49; k <= 80; k++ {
		end := periodEnd(k).Add(drop)
		p.count(end.Add(-5*ms), end.Add(5*ms))
		if r, ok := p.clock.CaughtUp(); ok {
			got = append(got, r)
		}
	}
	// The late time: seven far rises 250 ms apart and one 550 ms after the
	// one before, across the drop.
	const late = 7*250*ms + 550*ms
	t.Logf("reports: %+v", got)
	if len(got) != 1 || got[0].Late != late || got[0].Later <= 11*ms {
		t.Errorf("reports %+v, want one that keeps the run's late time, %v, and gives a move later over 11ms", got, late)
	}
}

// TestCaptureClockGivesAJumpsReportWithinTheWaitAfterAStart fails if a Start
// leaves the report window of the stream before it in place: the frames read
// start again from zero at a Start, so a catch-up near the end of a long
// stream would hold a jump's report in the next stream until its count passed
// the old one. The stream before ends with a run of late reads (8 periods,
// looks 250 ms apart) and the reads keeping up for 3 s; after a Start, the
// capture drops 100 ms before period 50 and the reads keep up. No buffer's
// time steps back, so the jump's report waits the whole captureJumpWait after
// the rise that agreed, and then the first buffer at or past it: 21 periods.
func TestCaptureClockGivesAJumpsReportWithinTheWaitAfterAStart(t *testing.T) {
	const ms = time.Millisecond
	const jumpAt = 50 // the capture drops 100 ms before period jumpAt ends
	for _, c := range []struct {
		name   string
		before int // periods in the stream before the Start, 0 for none
	}{
		{"no stream before", 0},
		{"after a 1 min stream that caught up at its end", 240},
		{"after a 10 min stream that caught up at its end", 2400},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newPeriodLooks()
			start := clockTestStart
			end := func(k int, shift time.Duration) time.Time { return start.Add(time.Duration(k)*250*ms + shift) }
			near := func(k int, shift time.Duration) {
				e := end(k, shift)
				p.count(e.Add(-5*ms), e.Add(5*ms))
			}
			if c.before > 0 {
				for k := 1; k <= c.before; k++ {
					near(k, 0)
				}
				for k := c.before + 1; k <= c.before+8; k++ {
					p.counted += 4000
					p.look(end(k, 0).Add(5 * ms))
					p.clock.Took(4000)
					p.clock.Stamp()
				}
				for k := c.before + 9; k <= c.before+20; k++ {
					near(k, 0)
				}
				if r, ok := p.clock.CaughtUp(); !ok || r.Late != 8*250*ms {
					t.Fatalf("the stream before gave %+v (%v), want its run's report, 2s late", r, ok)
				}
				start = end(c.before+21, time.Second)
				p.clock.Start(start)
				p.counted = 0
			}
			got := -1
			for k := 1; k <= jumpAt+100 && got < 0; k++ {
				shift := time.Duration(0)
				if k >= jumpAt {
					shift = 100 * ms
				}
				near(k, shift)
				if r, ok := p.clock.CaughtUp(); ok {
					got = k
					t.Logf("the jump's report after period %d: %+v", k, r)
					if r.Late != 0 || r.Later < 90*ms {
						t.Errorf("report %+v, want the jump's: late 0 and a move later of about 100ms", r)
					}
				}
			}
			if got != jumpAt+21 {
				t.Errorf("the jump's report came after period %d, want after period %d: 5 s after the rise that agreed (period %d), and the first buffer past it", got, jumpAt+21, jumpAt+1)
			}
		})
	}
}

// TestCaptureClockEndsACatchUpsReportAtAStart fails if a Start leaves open
// the report on a run of late reads whose catch-up is still going on: the
// run ends at the start, so its report is ready at once and holds nothing
// from the stream after it. The stream before ends with a run 2 s late (8
// periods, looks 250 ms apart, each 5 ms after its period ended) and one
// period read as it ends, the catch-up; the Start comes before the second
// after it. The first period after the start is read 19 ms after it ended,
// between looks two looks apart (the reads keep up), later than any read in
// the run. The microphone asks for the report after each buffer, so the
// report asked after that period must still be the run's.
func TestCaptureClockEndsACatchUpsReportAtAStart(t *testing.T) {
	const ms = time.Millisecond
	for _, atStart := range []bool{true, false} {
		name := "asked after the first period after the start"
		if atStart {
			name = "asked at the start"
		}
		t.Run(name, func(t *testing.T) {
			p := newPeriodLooks()
			k := 0
			periods := func(n int, count func(int) time.Time) {
				for range n {
					k++
					count(k)
				}
			}
			periods(40, p.near)
			periods(8, p.far)  // a run 2 s late
			periods(1, p.near) // its catch-up
			if r, ok := p.clock.CaughtUp(); ok {
				t.Fatalf("control: a report came before the start: %+v, want none until the run ends", r)
			}
			start := periodEnd(k + 1)
			p.clock.Start(start)
			p.counted = 0
			var r CatchUpReport
			var ok bool
			if atStart {
				r, ok = p.clock.CaughtUp()
			}
			end := start.Add(250 * ms)
			at := p.count(end.Add(-ms), end.Add(19*ms))
			t.Logf("the first period after the start timed %v from its end", at.Sub(end))
			if atStart {
				if r2, ok2 := p.clock.CaughtUp(); ok2 {
					t.Errorf("after the first period after the start a report came again: %+v, want each once", r2)
				}
			} else {
				r, ok = p.clock.CaughtUp()
			}
			t.Logf("report: %+v (%v)", r, ok)
			switch {
			case !ok:
				t.Errorf("no report, want the run's: a start ends the run")
			case r.Late != 8*250*ms:
				t.Errorf("report %+v, want the run's, late for 2s", r)
			case r.ReadLate > 10*ms:
				t.Errorf("report %+v read late by %v, want the run's, about 5ms: the read 19ms after its period ended came after the start", r, r.ReadLate)
			}
		})
	}
}

// TestCaptureClockReportsNoShortRunThatMovedNoTime fails if a run of late
// reads shorter than a second, whose times moved by no more than 1 ms, gives
// a report (CaughtUp), as a look 30 ms after the look before makes while the
// reads keep up; or if a short run whose times moved gives none: after a look
// 200 ms after the one before, a capture that drops 100 ms moves the times
// 100 ms later, and the report must say so (it waits up to captureJumpWait,
// 5 s, for a step back that a drop does not make, so the test looks for it
// over 30 periods); after another, a capture that gains the 100 ms back
// steps the times back, and that report must say so.
func TestCaptureClockReportsNoShortRunThatMovedNoTime(t *testing.T) {
	p := newPeriodLooks()
	for k := 1; k <= 60; k++ {
		if k == 41 {
			end := periodEnd(k)
			p.count(end.Add(-25*time.Millisecond), end.Add(5*time.Millisecond))
		} else {
			p.near(k)
		}
		if r, ok := p.clock.CaughtUp(); ok {
			t.Fatalf("after period %d a report came: %+v, want none for a look 30ms after the one before, which moved no time", k, r)
		}
	}
	var last CatchUpReport
	reports := 0
	for k := 61; k <= 90; k++ {
		end := periodEnd(k)
		if k == 61 {
			p.count(end.Add(-195*time.Millisecond), end.Add(5*time.Millisecond))
		} else {
			end = end.Add(100 * time.Millisecond)
			p.count(end.Add(-5*time.Millisecond), end.Add(5*time.Millisecond))
		}
		if r, ok := p.clock.CaughtUp(); ok {
			last, reports = r, reports+1
		}
	}
	if reports != 1 || last.Later < 90*time.Millisecond || last.Later > 110*time.Millisecond {
		t.Errorf("%d reports, the last %+v, want one whose times moved later by about 100ms", reports, last)
	}
	last, reports = CatchUpReport{}, 0
	for k := 91; k <= 100; k++ {
		end := periodEnd(k)
		if k == 91 {
			end = end.Add(100 * time.Millisecond)
			p.count(end.Add(-195*time.Millisecond), end.Add(5*time.Millisecond))
		} else {
			p.count(end.Add(-5*time.Millisecond), end.Add(5*time.Millisecond))
		}
		if r, ok := p.clock.CaughtUp(); ok {
			last, reports = r, reports+1
		}
	}
	t.Logf("the run whose times stepped back: %+v", last)
	if reports != 1 || last.Back < 80*time.Millisecond || last.Back > 110*time.Millisecond || last.Later > time.Millisecond {
		t.Errorf("%d reports, the last %+v, want one whose times stepped back by about 100ms and moved no later", reports, last)
	}
}
