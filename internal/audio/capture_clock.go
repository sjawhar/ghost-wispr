package audio

import (
	"fmt"
	"math"
	"os"
	"sync"
	"time"
)

// CaptureStepTolerance is how much less than its length after the buffer
// before a CaptureClock may time a buffer, unless it times it at its read.
const CaptureStepTolerance = time.Millisecond

// captureLook is how far a lower bound may move a time later than the times
// before it put it, at once, while the reads keep up: one look of Mic.Stream
// (micReadPoll). A move of more is a step in the capture (the card dropped
// audio, or began late), or a stream that counted a period late.
const captureLook = micReadPoll

// captureCountLagLeast and captureCountLagMost bound how long after its
// capture the rate takes a frame to first show in the count, once the bounds
// show that it can come later than at once (CaptureClock's countLag). A USB
// card's driver adds what it captured to the count a packet of about a
// millisecond at a time, as it hands each packet on, which can come a little
// late; so the count shows a period that ends inside a packet only then, and
// a look between the two is a lower bound later than the period's end.
// captureCountLagMost stays under a look: the rate learns nothing from a
// lower bound that moves a time later by more than a look.
const (
	captureCountLagLeast = time.Millisecond
	captureCountLagMost  = 8 * time.Millisecond
)

// captureStartRises is how many rises of the count since a start may move
// the time at once by more than a look, before a lower bound came within a
// look of it, by as much as the start can explain: the stream's start call,
// from the Start to its return (Started), and a look. A card that began
// capturing late shows it there: the first look may find several periods at
// once, which bound their capture only loosely, and the next rise shows the
// late start. A larger jump, as of a period counted late, waits for the next
// rise as any other does, and so does any jump after them, as on a stream
// whose reads never keep up.
const captureStartRises = 2

// captureSingleRises is how many rises of the count between two looks no
// more than two looks apart since a start the longest of them must rest on
// before it bounds a rise of more than one step. A part of a period that a
// status read showed in the first periods since the start looks, for a
// period, like a shorter period: the rises around it are a part and the rest
// of the period, and only the next one is a whole period.
const captureSingleRises = 3

// captureRateRange is how far from its nominal rate a CaptureClock takes a
// capture clock to run, at most: 0.5%, some fifty times a typical card's
// error. A rate the bounds put further off times buffers at this edge.
const captureRateRange = 0.005

// captureRateSpread is how narrow the range of rates the bounds allow must be
// before a CaptureClock times buffers by its middle, as a share of the
// nominal rate: 20 ppm, so the rate is off by 10 ppm at most once the count
// shows each frame within the lag learned so far (countLag).
const captureRateSpread = 20e-6

// captureHullMost is how many bounds a CaptureClock keeps for the rate before
// it starts again.
const captureHullMost = 1 << 14

// captureReportAfter is how much capture after a Start a CaptureClock's
// report covers (CaptureClock.Report).
const captureReportAfter = 10 * time.Second

// captureCatchUpAfter is how much capture after the reads catch up from a run
// of late reads a CaptureClock's catch-up report covers (CaptureClock.CaughtUp):
// the time moves at the second rise of the count after the catch-up at the
// latest, as a lower bound that moves it by more than a look waits for the
// next rise to agree.
const captureCatchUpAfter = time.Second

// captureJumpWait is how long a report on a jump of the time that the next
// rise agreed with waits for a buffer's time to step back
// (CaptureClock.CaughtUp). Periods counted late in a row move the time later at
// the second of them, and the first counted on time after them steps it back,
// one period after the jump for each late count after the first: with six
// counted late, 0.5 s after the jump on 100 ms periods, 1.25 s on 250 ms
// periods and 1.875 s on 375 ms periods, past captureCatchUpAfter. A step back
// more than captureJumpWait after the jump gets no report: 22 counted late on
// 250 ms periods step back 5.25 s after it.
const captureJumpWait = 5 * time.Second

// CaptureClock times each buffer read from a capture stream by when its last
// frame was captured: Mic.Stream's buffers, and the voice replay's loopback's.
// It learns that from the stream's start (Start) and looks at the stream
// (Look): how many frames the stream had counted since it started, seen
// between two times. A stream that counts only whole periods, as ALSA's rate
// converter does, counts a period's frames only when the period ends, so a
// look shows nothing of the frames captured since; but each frame counted
// was captured, and a frame is counted once its period ends. So each look
// that finds the count risen bounds when its frames were captured:
//   - they were all captured by the time the look ended (the upper bound);
//   - the frames the count rose by were not all captured when the look
//     before began (the lower bound): the count's next value had not come.
//     A rise of less than twice the least rise since the start is one step
//     of the count, so the bound holds for the count the look shows. A
//     larger rise is more than one step, and the bound holds for the count
//     before and the longest single step seen: a period for a stream that
//     counts whole periods, a packet or so more for one whose periods end a
//     few frames apart (as a USB card's driver counts whole packets of
//     about a millisecond), and for one that counts each frame, what it
//     captured between two looks, which leaves the bound early by a look
//     at most. A stream that counts whole periods counts a part of one when
//     a program reads its status (Linux updates the count then), which
//     makes the least rise a part of a period for good, and a whole period
//     two steps or more by it. Between two looks no more than two looks
//     apart, though, the count rises by one step at most of a stream whose
//     periods are longer than that, and by what a stream that counts each
//     frame captured; so the longest single step includes the longest rise
//     seen between two such looks, whatever its size, which no later rise
//     shortens. A part shown in the first periods since the start makes
//     the first such rises parts too, so a larger rise rests on them only
//     from the captureSingleRises-th on; until then it bounds no more than
//     the count it shows. Between two looks further apart, the count may
//     have held back more than that step, as when a program's status reads
//     stopped as the reads fell behind: there a bound that rests on it, and
//     would move the time later by more than a look, bounds no more than
//     the count it shows.
//
// The bounds hold for those frames, and move to a buffer's last frame by the
// frames between them. Between the bounds, a buffer is timed its frames after
// the buffer before, at the capture clock's rate, or for the first buffer
// since Start, after the start. So the times follow the capture to within a
// look while the reads keep up, and run on at the capture clock's rate while
// the reads come late, when a look bounds the time only to a period.
//
// The rate is the one the bounds allow. It holds across Starts, as one card's
// clock does, and moves only when the bounds since the last Start exclude
// it; once they allow a range of no more than captureRateSpread, it is the
// middle of that range. It stays within captureRateRange of the nominal rate.
// Bounds that no one rate meets mean a step in the capture, and the range
// starts again from them; but if they would meet one with the lower bounds
// captureCountLagMost earlier, they mean a count that shows frames a little
// after their capture, as a USB card's does: the rate learns from each lower
// bound that much earlier from then on, a lag that starts at none and
// doubles from captureCountLagLeast, up to captureCountLagMost, each time.
// A lower bound a millisecond late against the bounds of a few seconds
// before moves the range hundreds of ppm past the true rate, and again after
// each start of the range, so the lag holds across Starts, as the card
// does. A lower bound that moves a time later by more than
// a look is a step in the capture or a count that came late, so the rate
// does not learn from it; after a step, the bounds that follow start the
// range again.
//
// A lower bound that would move a time later by more than a look waits for
// the next rise of the count to agree, as a stream that counted a period
// late, once, would seem to have dropped audio: the buffers until then are
// timed as before. That holds after a backlog too, as a period counted late
// leaves nothing to read and the reads seem to catch up: a time the late
// reads hid moves at the second rise after the catch-up. No buffer is timed
// less than its length, less
// CaptureStepTolerance, after the buffer before, nor after the end of the last
// look: of the two, the second wins.
//
// Until the rate is learned, the times run on at the nominal rate through
// reads that come late, and drift by the capture clock's error inside the
// looks' bounds: on a capture clock faster than the nominal rate, later than
// the capture, by up to the lateness. The first buffer read on time then
// steps back onto the last one read late by that drift, and a wake word in
// the overlap loses it in the voice's replay. When the rate is first
// learned, the clock reports the most that could have been (Learned). After
// each run of late reads that lasted a second or moved a time by more than
// CaptureStepTolerance, it reports how far the looks moved the times once the
// reads caught up (CaughtUp): once the rate is learned, the times drift by the
// rate's error, a few ppm, inside the looks' bounds.
type CaptureClock struct {
	mu      sync.Mutex
	nominal float64 // seconds a frame at the nominal rate
	// perFrame is the seconds a frame of the capture clock, as the clock
	// times buffers by it. It holds across Starts.
	perFrame float64

	start time.Time // when the stream started (Start), zero for none
	read  int       // frames read since the start
	// startedBy is when the stream's start call returned (Started); the
	// start until then.
	startedBy time.Time
	// looked says a look, or the start, came; count is what the last of
	// them counted, between began and ended.
	looked       bool
	count        int
	began, ended time.Time
	// The upper bound: frame upper was captured by upperAt. The lower
	// bound: frame lower was captured after lowerAt.
	upper, lower       int
	upperAt, lowerAt   time.Time
	hasUpper, hasLower bool
	// step is the least the count rose by since the start, and most the
	// most it rose by in one step (by less than twice step); single is the
	// most it rose by between two looks no more than two looks apart, which
	// a later, smaller rise does not lower, and singles counts those rises;
	// 0 before the first rise. coarse says one of those rises was longer than
	// the time between its two looks: the stream counts in steps, as one that
	// counts whole periods does, and where its steps are uneven (a status
	// read made a part of one), single may be a part of one.
	step, most, single, singles int
	coarse                      bool
	// waiting says a rise would have moved the time later by more than a
	// look, and waits for the next to agree; pinned says a lower bound since
	// the start came within a look of the time or moved it, so the times no
	// longer rest on the start's own time alone; risen counts the rises of
	// the count since the start.
	waiting, pinned bool
	risen           int
	// The report on the capture since the start (Report): shownAfter and
	// shownBy bound, in seconds, how long after the start the count showed
	// the frames it counted, less their length at the rate, for the rises
	// in its first captureReportAfter; rises counts them, and reported says
	// Report gave it.
	shownAfter, shownBy float64
	rises               int
	reported            bool
	// Until the rate is first learned: lateRun is how long the reads have
	// come late since a rise between two looks no more than two looks apart
	// (as when the reads keep up), rise after rise between looks further
	// apart, and lateLongest the longest such run; overlap is the most a
	// buffer's time stepped back onto the end of the buffer before (its time
	// and length). learned says the rate was learned once (the range the
	// bounds allow no wider than captureRateSpread), and learnt is the report
	// then; learntFinal says the reads kept up once it was learned, which
	// ends a run of late reads the times drifted in before it or in which it
	// was learned (so lateRun, lateLongest and overlap count until then), and
	// learntGiven says Learned gave the report.
	lateRun, lateLongest, overlap     time.Duration
	learned, learntFinal, learntGiven bool
	learnt                            LearnedReport
	// The run of late reads the clock follows for CaughtUp: running says a
	// rise between looks further apart than two looks came and no rise
	// between closer looks since; catching says one came since, and the run
	// goes on until the frames read reach catchUpTo; run is its report so
	// far. caught is the report on the runs closed since CaughtUp last gave
	// one, and caughtReady says it holds one. jumpUntil, once a jump of the
	// time moved it, is the frames read until which the open report or run,
	// or a run that ended the report, waits for a buffer's time to step back
	// (captureJumpWait), and zero once one did or none waits.
	run                            CatchUpReport
	running, catching, caughtReady bool
	catchUpTo, jumpUntil           int
	caught                         CatchUpReport
	// stamped is the time of the last buffer, and stampedAt its frames read
	// since the start; zero before the first.
	stamped   time.Time
	stampedAt int

	// The rates the bounds since the last Start allow: lows holds each lower
	// bound and highs each upper one, negated, as (frames since the start,
	// seconds since base), on their upper hulls; slowest and fastest are the
	// most and the least seconds a frame of a line between them, with each
	// lower bound countLag seconds earlier, and slowestMost and fastestMost
	// the same with each captureCountLagMost earlier. countLag is the lag of
	// the count the bounds have shown (captureCountLagLeast), kept across
	// Starts.
	base                     time.Time
	lows, highs              upperHull
	slowest, fastest         float64
	slowestMost, fastestMost float64
	countLag                 float64
}

// NewCaptureClock is a CaptureClock for a stream of rate frames a second.
func NewCaptureClock(rate int) *CaptureClock {
	c := &CaptureClock{nominal: 1 / float64(rate)}
	c.perFrame = c.nominal
	c.startRate()
	return c
}

// Start begins a stream that captures nothing before at: it starts the
// stream's frames, bounds and times again, and keeps the rate.
func (c *CaptureClock) Start(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cctrace("Start %d", at.UnixNano())
	c.start, c.startedBy, c.read = at, at, 0
	c.looked, c.count, c.began, c.ended = true, 0, at, at
	c.hasUpper, c.hasLower, c.waiting, c.pinned, c.risen = false, false, false, false, 0
	c.step, c.most, c.single, c.singles, c.coarse = 0, 0, 0, 0, false
	c.shownAfter, c.shownBy, c.rises, c.reported = math.Inf(-1), math.Inf(1), 0, false
	c.stamped, c.stampedAt = time.Time{}, 0
	c.lateRun = 0 // the times start again from the start
	c.closeRun()  // a catch-up's report ends at the start
	// The report's window is in frames read, which start again from zero.
	c.running, c.catchUpTo, c.jumpUntil = false, 0, 0
	c.base = at
	c.startRate()
	c.lows.add(0, 0) // no frame was captured before the start
}

// Started records that the stream's start call, which began at the last
// Start, returned at at. A card that began capturing by then explains a
// jump of the time in the first rises since the start (captureStartRises).
func (c *CaptureClock) Started(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cctrace("Started %d", at.UnixNano())
	if at.After(c.startedBy) {
		c.startedBy = at
	}
}

// Look records a look at the stream that began at began and ended at ended,
// and found available frames not read yet.
func (c *CaptureClock) Look(began time.Time, available int, ended time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cctrace("Look %d %d %d", began.UnixNano(), available, ended.UnixNano())
	counted := c.read + available
	switch {
	case !c.looked:
		// No start: nothing bounds when the frames counted now came.
		c.upper, c.upperAt, c.hasUpper = counted, ended, true
		c.base = began
	case counted > c.count:
		rise := counted - c.count
		if c.step == 0 || rise < c.step {
			c.step = rise
		}
		if c.most >= 2*c.step {
			c.most = c.step
		}
		// A rise between two looks no more than two looks apart is one step
		// at most, whatever the least rise (a part of a period, when a status
		// read showed one, makes a whole period look like two steps).
		near := ended.Sub(c.began) <= 2*captureLook
		if near {
			c.single = max(c.single, rise)
			c.singles++
			// Frames the count held back before the look before came in a
			// step: a rise longer than the time between the two looks, and
			// the tolerance for each.
			c.coarse = c.coarse || c.frames(rise) > ended.Sub(c.began)+2*CaptureStepTolerance
		}
		if !c.learntFinal {
			c.lateRise(near, ended)
		}
		c.catchUp(near, counted, ended)
		// A rise of less than two steps is one step of the count: its frames
		// end at the count it shows. A larger one is more than one step, and
		// the first of them ends no more than the longest step after the
		// count before, and no later than the count it shows; until the
		// longest step rests on captureSingleRises rises, which a part of a
		// period shown since the start may have made parts too, no earlier
		// than the count it shows.
		next, sure := counted, true
		if rise < 2*c.step {
			c.most = max(c.most, rise)
		} else if c.singles >= captureSingleRises {
			next = min(c.count+max(c.most, c.single), counted)
			// Between two looks further apart, the count may have held back
			// more than the longest single step seen between close looks: a
			// stream that counts whole periods, whose status another program
			// read until the Mic's reads fell behind, counted parts of
			// periods between close looks and whole ones since. So a bound
			// there that rests on that step, and would move the time later
			// by more than a look, bounds no more than the count it shows. On
			// a stream that counts in steps, a status read shows the count at
			// its own time, up to a look before the look that sees it, so the
			// longest single step seen can fall short of a period by any
			// amount. Its steps are then uneven: the least and the longest
			// differ by more than the tolerance (parts). On such a stream, a
			// bound that rests on the longest step bounds no more than the
			// count it shows if it would move the time later at all; the rate
			// does not learn from one that would not either, as it may still
			// be false by as much as the time is already late, and learning
			// from it would make the times later still for as long as the
			// looks stay far apart. On a stream whose steps are all one
			// period, the longest step is a whole one, and on one that counts
			// each frame, what it captured between two looks: the bound holds.
			if parts := c.uneven(); !near {
				if predicted, ok := c.predict(next); ok && (c.began.Sub(predicted) > captureLook || parts && c.began.After(predicted)) {
					next = counted
				} else if parts {
					sure = false
				}
			}
		}
		c.rise(next, sure, c.began, counted, ended)
	}
	c.looked = true
	c.count, c.began, c.ended = counted, began, ended
}

// rise records a count that rose to counted by by, whose first step, to next,
// was not reached at after; the rate learns from it only if sure. A lower
// bound that moves the time later by more than a look waits for the next rise
// to agree, unless it comes in the first captureStartRises rises since the
// start, no lower bound before it came within a look of the time, and the
// start explains it (a card that began capturing by the end of its start call,
// and a look): then it overrules only the start's own time, and moves it at
// once. The rate does not learn from a jump: it is a step in the capture, or a
// count that came late and does not hold. After a step, the bounds that follow
// start the range again. A jump that moves the time because the next rise
// agreed, while no run of late reads is open, opens a report for CaughtUp, as
// a catch-up does, or takes an open one further: the report covers that rise
// and the captureCatchUpAfter after it, and waits up to captureJumpWait for a
// buffer's time to step back, and the captureCatchUpAfter after that; a run of
// late reads that starts first ends the report and waits in its place. In an
// open run, as when the look that sees the rise comes late, the jump leaves
// the run's report as it is and makes it wait for the step back the same way.
// So the reports give the move and the step back after it: periods counted
// late in a row move the time later, and the first counted on time steps it
// back.
func (c *CaptureClock) rise(next int, sure bool, after time.Time, counted int, by time.Time) {
	c.upper, c.upperAt, c.hasUpper = counted, by, true
	c.risen++
	if !c.start.IsZero() && time.Duration(float64(counted)*c.nominal*1e9) <= captureReportAfter {
		c.rises++
		c.shownAfter = max(c.shownAfter, after.Sub(c.start).Seconds()-float64(next)*c.perFrame)
		c.shownBy = min(c.shownBy, by.Sub(c.start).Seconds()-float64(counted)*c.perFrame)
	}
	predicted, ok := c.predict(next)
	jumped := ok && after.Sub(predicted) > captureLook
	started := !c.pinned && c.risen <= captureStartRises && after.Sub(predicted) <= c.startedBy.Sub(c.start)+captureLook
	if jumped && !c.waiting && !started {
		c.waiting = true
		return
	}
	if jumped && c.waiting {
		if !c.running {
			if !c.catching {
				c.run, c.catching = CatchUpReport{Learned: c.learned}, true
			}
			c.catchUpTo = max(c.catchUpTo, counted+int(math.Round(captureCatchUpAfter.Seconds()/c.nominal)))
		}
		c.jumpUntil = counted + int(math.Round(captureJumpWait.Seconds()/c.nominal))
	}
	c.waiting = false
	c.pinned = c.pinned || ok && after.Sub(predicted) >= -captureLook
	c.lower, c.lowerAt, c.hasLower = next, after, true
	if !jumped && sure {
		c.learn(float64(next), after.Sub(c.base).Seconds(), float64(counted), by.Sub(c.base).Seconds())
	}
}

// lateRise records a rise of the count until the learned report is final
// (learntFinal): near says it came between two looks no more than two looks
// apart, as when the reads keep up, and ended is when its look ended.
func (c *CaptureClock) lateRise(near bool, ended time.Time) {
	if near {
		c.lateRun = 0
		return
	}
	c.lateRun += ended.Sub(c.ended)
	c.lateLongest = max(c.lateLongest, c.lateRun)
}

// catchUp follows the runs of late reads for CaughtUp: near says a rise of
// the count to counted came between two looks no more than two looks apart,
// as when the reads keep up, and ended is when its look ended. A rise between
// looks further apart starts a run, or goes on with one; the first near rise
// after it is the catch-up, and the run goes on for captureCatchUpAfter more.
// A run that starts while a report waits for a jump's step back (jumpUntil)
// ends that report, and waits for the step back in its place.
func (c *CaptureClock) catchUp(near bool, counted int, ended time.Time) {
	switch {
	case !near:
		if !c.running {
			until := c.jumpUntil
			c.closeRun()
			c.run, c.running, c.jumpUntil = CatchUpReport{Learned: c.learned}, true, until
		}
		c.run.Late += ended.Sub(c.ended)
	case c.running:
		c.running, c.catching = false, true
		c.catchUpTo = counted + int(math.Round(captureCatchUpAfter.Seconds()/c.nominal))
	}
}

// closeRun ends the run of late reads whose reads caught up, for CaughtUp. A
// run shorter than captureCatchUpAfter that moved no time by more than
// CaptureStepTolerance gives no report: a look that comes a little late while
// the reads keep up makes such a run. A report not yet taken takes in the
// next one, so that none is lost: the two runs' late times add up, and the
// report keeps the larger of each move and the first run's Learned.
func (c *CaptureClock) closeRun() {
	if !c.catching {
		return
	}
	c.catching, c.jumpUntil = false, 0
	r := c.run
	if r.Late < captureCatchUpAfter && max(r.Later, r.Back) <= CaptureStepTolerance {
		return
	}
	if c.caughtReady {
		r.Late += c.caught.Late
		r.ReadLate = max(r.ReadLate, c.caught.ReadLate)
		r.Later, r.Back = max(r.Later, c.caught.Later), max(r.Back, c.caught.Back)
		r.Learned = c.caught.Learned
	}
	c.caught, c.caughtReady = r, true
}

// stampRun adds a buffer to the run of late reads: f is its last frame, at
// its time, and end the end of the buffer before (zero for none). A report
// that waits for a step back after a jump (jumpUntil) covers the
// captureCatchUpAfter after the one that comes, or ends at jumpUntil.
func (c *CaptureClock) stampRun(f int, at, end time.Time) {
	c.run.ReadLate = max(c.run.ReadLate, c.ended.Sub(at))
	if !end.IsZero() {
		c.run.Later = max(c.run.Later, at.Sub(end))
		c.run.Back = max(c.run.Back, end.Sub(at))
		if c.jumpUntil > 0 && end.Sub(at) > CaptureStepTolerance {
			c.jumpUntil = 0
			c.catchUpTo = max(c.catchUpTo, f+int(math.Round(captureCatchUpAfter.Seconds()/c.nominal)))
		}
	}
	if c.catching && f >= c.catchUpTo && f >= c.jumpUntil {
		c.closeRun()
	}
}

// CatchUpReport is what a CaptureClock saw over a run of late reads and the
// first captureCatchUpAfter of capture after the reads caught up
// (CaptureClock.CaughtUp), or over each run that ended before the report was
// taken. A jump of the time that the next rise agreed with, while the reads
// keep up, gives one too, with Late zero, or takes the open one on: it covers
// that rise and the captureCatchUpAfter after it, and, up to captureJumpWait
// after the jump, the first buffer whose time steps back and the
// captureCatchUpAfter after that. A jump in a run of late reads makes the
// run's report wait the same way.
type CatchUpReport struct {
	// Late is how long the reads came late: the time the rises of the count
	// between looks further apart than two looks cover.
	Late time.Duration
	// ReadLate is the most a buffer was read after its time.
	ReadLate time.Duration
	// Later is the most a buffer's time moved later than the end of the
	// buffer before (its time and length): the times before it were early
	// by that much.
	Later time.Duration
	// Back is the most a buffer's time stepped back onto the end of the
	// buffer before, which a wake word there loses: the times before it
	// were late, and its read or the upper bound held it back. Where neither
	// holds it, the floor keeps a step back to 1 ms (CaptureStepTolerance).
	Back time.Duration
	// Learned says the rate was learned before the reads came late: the
	// times then drift by the learned rate's error alone.
	Learned bool
}

// CaughtUp is the report on the runs of late reads that ended since the last
// report, once the reads caught up and the first captureCatchUpAfter after it
// was timed (Stamp), or a Start or the next run ended it; false before, and
// once given. After a jump, the report also waits for a buffer's time to step
// back, up to captureJumpWait after the jump (CatchUpReport). A run shorter
// than captureCatchUpAfter that moved no time by more than
// CaptureStepTolerance gives none.
func (c *CaptureClock) CaughtUp() (CatchUpReport, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.caughtReady {
		return CatchUpReport{}, false
	}
	c.caughtReady = false
	return c.caught, true
}

// LearnedReport is what a CaptureClock knew when it first learned its rate
// (CaptureClock.Learned).
type LearnedReport struct {
	// Drift is how far the learned rate is from the nominal rate, as a share
	// of it: positive for a capture clock faster than the nominal rate.
	Drift float64
	// LateRun is the longest run of reads that came late before the report
	// was final: before the rate was learned, or in the run it was learned
	// in.
	LateRun time.Duration
	// Loss is the most a buffer's time stepped back onto the end of the
	// buffer before (its time and length) until the reads kept up once the
	// rate was learned: the times drifted before it was learned, and the
	// catch-up after a run of late reads then, or after one it was learned
	// in, steps back by as much. Where two buffers overlap, the tap starts in the newer one, so
	// a wake word in the overlap loses up to that much. The floor keeps it to
	// 1 ms but where the read holds a time back: after a run of late reads on
	// a capture clock faster than the nominal rate, whose times drifted late.
	// While the reads keep up, a time steps back by up to a look (10 ms) as
	// the rate moves.
	Loss time.Duration
}

// Learned is the report from when the clock first learned its rate; false
// until the first buffer timed (Stamp) once it is learned and the reads keep
// up, and once given.
func (c *CaptureClock) Learned() (LearnedReport, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.learntFinal || c.learntGiven {
		return LearnedReport{}, false
	}
	c.learntGiven = true
	return c.learnt, true
}

// CaptureReport is what the looks in the first captureReportAfter of capture
// since a Start showed (CaptureClock.Report).
type CaptureReport struct {
	// ShownAfter and ShownBy bound how long after the start the count showed
	// the frames it counted, less their length at the rate: the delay from
	// the start to the capture's first frame, and the count's own delay. A
	// count that showed some periods later than others leaves ShownAfter
	// after ShownBy.
	ShownAfter, ShownBy time.Duration
	// CountedLate is how much later than the others the count showed a
	// period's end, at least: ShownAfter less ShownBy, or 0.
	CountedLate time.Duration
	// Step is the least the count rose by, Longest the most it rose by
	// between two looks no more than two looks apart (the longest single
	// step), and Rises the rises of the count the report rests on.
	Step, Longest, Rises int
	// Uneven says the stream counts in steps that differ by more than
	// CaptureStepTolerance (a status read made a part of a period, or the
	// count moves in packets of a few milliseconds): a bound between looks
	// further apart that rests on the longest step moves no time later.
	Uneven bool
	// StartCall is how long the stream's start call took, from the Start to
	// its return (Started): a jump of the time in the first rises no larger
	// than it and a look moves the time at once.
	StartCall time.Duration
}

// Report is the report on the first captureReportAfter of capture since the
// last Start, once the frames read cover it; false before, and once given.
func (c *CaptureClock) Report() (CaptureReport, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.reported || c.rises == 0 || time.Duration(float64(c.read)*c.nominal*1e9) < captureReportAfter {
		return CaptureReport{}, false
	}
	c.reported = true
	seconds := func(s float64) time.Duration { return time.Duration(math.Round(s * 1e9)) }
	r := CaptureReport{ShownAfter: seconds(c.shownAfter), ShownBy: seconds(c.shownBy), Step: c.step, Longest: c.single, Rises: c.rises, Uneven: c.uneven(), StartCall: c.startedBy.Sub(c.start)}
	r.CountedLate = max(r.ShownAfter-r.ShownBy, 0)
	return r, true
}

// uneven says the count's steps are uneven: it counts in steps (coarse), and
// its least and longest single steps differ by more than the tolerance.
func (c *CaptureClock) uneven() bool {
	return c.coarse && c.frames(c.single-c.step) > CaptureStepTolerance
}

// predict is when frame n was captured, by the last buffer's time and the
// lower bound: false before both.
func (c *CaptureClock) predict(n int) (time.Time, bool) {
	var at time.Time
	switch {
	case !c.stamped.IsZero():
		at = c.stamped.Add(c.frames(n - c.stampedAt))
	case !c.start.IsZero():
		at = c.start.Add(c.frames(n))
	}
	if c.hasLower {
		if lo := c.lowerAt.Add(c.frames(n - c.lower)); at.Before(lo) {
			at = lo
		}
	}
	return at, !at.IsZero()
}

// Took records that n more frames were read.
func (c *CaptureClock) Took(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cctrace("Took %d", n)
	c.read += n
}

// Stamp is when the last frame read was captured, or zero when no look
// counted it.
func (c *CaptureClock) Stamp() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	f := c.read
	if !c.hasUpper || c.upper < f {
		return time.Time{}
	}
	hi := c.upperAt.Add(c.frames(f - c.upper))
	at, ok := c.predict(f)
	if !ok || at.After(hi) {
		at = hi
	}
	var end time.Time // the buffer before's end: its time and this buffer's length
	if !c.stamped.IsZero() {
		length := time.Duration(math.Round(float64(f-c.stampedAt) * c.nominal * 1e9))
		end = c.stamped.Add(length)
		if least := c.stamped.Add(max(length-CaptureStepTolerance, 0)); at.Before(least) {
			at = least
		}
	}
	if at.After(c.ended) {
		at = c.ended
	}
	if c.running || c.catching {
		c.stampRun(f, at, end)
	}
	if !end.IsZero() && !c.learntFinal {
		c.overlap = max(c.overlap, end.Sub(at))
	}
	if c.learned && c.lateRun == 0 && !c.learntFinal {
		c.learntFinal = true
		c.learnt.LateRun, c.learnt.Loss = c.lateLongest, c.overlap
	}
	c.stamped, c.stampedAt = at, f
	cctrace("Stamp %d", at.UnixNano())
	return at
}

// Rate is the capture clock's rate, in frames a second, as the clock times
// buffers by it.
func (c *CaptureClock) Rate() float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return 1 / c.perFrame
}

// frames is how long n frames last at the capture clock's rate.
func (c *CaptureClock) frames(n int) time.Duration {
	return time.Duration(math.Round(float64(n) * c.perFrame * 1e9))
}

// startRate forgets the bounds on the rate.
func (c *CaptureClock) startRate() {
	c.lows.clear()
	c.highs.clear()
	c.slowest, c.fastest = math.Inf(1), math.Inf(-1)
	c.slowestMost, c.fastestMost = math.Inf(1), math.Inf(-1)
}

// learn narrows the rates the bounds allow by a rise's: frame xLo captured
// after lo and frame xHi by hi seconds from base, each lower bound taken
// countLag earlier. Bounds no one rate meets with the ones before start the
// range again; if they would meet one with the lower bounds
// captureCountLagMost earlier, countLag doubles first.
func (c *CaptureClock) learn(xLo, lo, xHi, hi float64) {
	most := captureCountLagMost.Seconds()
	slowest, fastest := c.slowest, c.fastest
	slowestMost, fastestMost := c.slowestMost, c.fastestMost
	if s, ok := c.lows.leastSlopeTo(xHi, hi+c.countLag); ok {
		slowest = min(slowest, s)
	}
	if s, ok := c.lows.leastSlopeTo(xHi, hi+most); ok {
		slowestMost = min(slowestMost, s)
	}
	if s, ok := c.highs.leastSlopeTo(xLo, c.countLag-lo); ok {
		fastest = max(fastest, -s)
	}
	if s, ok := c.highs.leastSlopeTo(xLo, most-lo); ok {
		fastestMost = max(fastestMost, -s)
	}
	if fastest > slowest || len(c.lows.x)+len(c.highs.x) >= captureHullMost {
		if fastest > slowest && fastestMost <= slowestMost {
			c.countLag = min(max(2*c.countLag, captureCountLagLeast.Seconds()), most)
		}
		c.startRate()
		slowest, fastest = c.slowest, c.fastest
		slowestMost, fastestMost = c.slowestMost, c.fastestMost
	}
	c.slowest, c.fastest = slowest, fastest
	c.slowestMost, c.fastestMost = slowestMost, fastestMost
	c.lows.add(xLo, lo)
	c.highs.add(xHi, -hi)
	perFrame := c.perFrame
	if c.slowest-c.fastest <= captureRateSpread*c.nominal {
		perFrame = (c.slowest + c.fastest) / 2
	} else {
		perFrame = min(max(perFrame, c.fastest), c.slowest)
	}
	c.perFrame = min(max(perFrame, c.nominal*(1-captureRateRange)), c.nominal*(1+captureRateRange))
	if !c.learned && c.slowest-c.fastest <= captureRateSpread*c.nominal {
		c.learned = true
		c.learnt = LearnedReport{Drift: c.nominal/c.perFrame - 1}
	}
}

// upperHull is the upper convex hull of points added in increasing x.
type upperHull struct{ x, y []float64 }

func (h *upperHull) clear() { h.x, h.y = h.x[:0], h.y[:0] }

// add adds the point (x, y), right of every point before it.
func (h *upperHull) add(x, y float64) {
	for n := len(h.x); n >= 2; n = len(h.x) {
		ax, ay, bx, by := h.x[n-2], h.y[n-2], h.x[n-1], h.y[n-1]
		if (bx-ax)*(y-ay)-(by-ay)*(x-ax) < 0 {
			break // b is above the line from a to (x, y)
		}
		h.x, h.y = h.x[:n-1], h.y[:n-1]
	}
	h.x, h.y = append(h.x, x), append(h.y, y)
}

// leastSlopeTo is the least slope of a line from a point of the hull to
// (x, y), right of every point of it; false for an empty hull.
func (h *upperHull) leastSlopeTo(x, y float64) (float64, bool) {
	n := len(h.x)
	if n == 0 {
		return 0, false
	}
	slope := func(i int) float64 { return (y - h.y[i]) / (x - h.x[i]) }
	// Along the hull, the slope to (x, y) falls while the hull's own edge is
	// steeper than it, and rises after: find the first point whose edge is
	// not.
	lo, hi := 0, n-1
	for lo < hi {
		mid := (lo + hi) / 2
		edge := (h.y[mid+1] - h.y[mid]) / (h.x[mid+1] - h.x[mid])
		if edge > slope(mid) {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return slope(lo), true
}

func cctrace(format string, a ...any) {
	if os.Getenv("CCTRACE") != "" {
		fmt.Fprintf(os.Stderr, "CCT "+format+"\n", a...)
	}
}
