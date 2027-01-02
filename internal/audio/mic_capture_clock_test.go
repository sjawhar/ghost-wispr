package audio_test

import (
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/audio/audiotest"
)

const (
	// clockRate is the rate the Mic runs at in the tests on a VirtualCapture:
	// a tenth of the unit's 16 kHz, so that hours of capture run in seconds
	// under the race detector. The Mic and its capture clock work in frames
	// and seconds, a frame (0.625 ms) is still shorter than a step's 1 ms
	// tolerance, and the tests in cmd/ghost-wispr run the same Mic at 16 kHz.
	clockRate   = 1600
	clockFrames = 400 // 250 ms, as the unit's microphone reads
	// clockBound is how far from its capture a buffer may be timed, early or
	// late: one look of the Mic (micReadPoll, 10 ms) and 1 ms.
	clockBound = 11 * time.Millisecond
	// clockStep is how much less than a buffer's length the time of a buffer
	// may follow the time of the buffer before, unless it is its read.
	clockStep = time.Millisecond
	// clockLength is a buffer's length.
	clockLength = 250 * time.Millisecond
)

// clockSteps are the ways a capture stream counts its frames: each frame as
// it comes, or only whole periods of 100, 250 or 375 ms, as ALSA's rate
// converter counts its periods.
var clockSteps = []struct {
	name string
	step int
}{
	{"each frame", 1},
	{"100 ms periods", framesIn(100 * time.Millisecond)},
	{"250 ms periods", clockFrames},
	{"375 ms periods", framesIn(375 * time.Millisecond)},
}

// framesIn is how many frames d of capture holds at clockRate.
func framesIn(d time.Duration) int { return int(d * clockRate / time.Second) }

// clockWriter is a writer behind a Mic on a VirtualCapture. It holds the Mic
// up on each buffer for hold(k) of the capture's clock, as a slow write does,
// keeps each buffer's time and read against its capture, and ends the Stream
// with errEnough at its nth buffer.
type clockWriter struct {
	t       *testing.T
	capture *audiotest.VirtualCapture
	hold    func(k int) time.Duration
	n       int

	k     int // buffers written since the capture's Start
	first int // the first buffer of this Stream
	// ends is the frames read since the capture's Start at each buffer's
	// write, so its last frame; offs is each buffer's time less that
	// frame's capture, and reads when the Mic read it: the clock at the
	// write, which no read moves. behind says whether, once the write of the
	// buffer returned, the capture already held the next buffer: the Mic
	// read it from what the capture held.
	ends   []int
	offs   []time.Duration
	reads  []time.Time
	behind []bool
	stamps []time.Time
}

func (w *clockWriter) Write(p []byte) (int, error) { return w.WriteCaptured(p, time.Time{}) }

func (w *clockWriter) WriteCaptured(p []byte, at time.Time) (int, error) {
	k := w.k
	w.k++
	if at.IsZero() {
		w.t.Fatalf("buffer %d has no capture time", k)
	}
	end := w.capture.Taken()
	w.ends = append(w.ends, end)
	w.offs = append(w.offs, at.Sub(w.capture.Captured(end)))
	w.reads = append(w.reads, w.capture.Now())
	w.stamps = append(w.stamps, at)
	if hold := w.hold(k); hold > 0 {
		w.capture.Advance(hold)
	}
	w.behind = append(w.behind, w.capture.Counted()-w.capture.Taken() >= clockFrames)
	if w.k-w.first == w.n {
		return 0, errEnough
	}
	return len(p), nil
}

// readLate is how long after its capture the Mic read buffer k.
func (w *clockWriter) readLate(k int) time.Duration {
	return w.reads[k].Sub(w.capture.Captured(w.ends[k]))
}

// extremes is the earliest and the latest a buffer from from up to to was
// timed against its capture, and the buffers they came at.
func (w *clockWriter) extremes(from, to int) (early, late time.Duration, earlyAt, lateAt int) {
	earlyAt, lateAt = -1, -1
	for k := from; k < to; k++ {
		if off := w.offs[k]; earlyAt < 0 || off < early {
			early, earlyAt = off, k
		}
		if off := w.offs[k]; lateAt < 0 || off > late {
			late, lateAt = off, k
		}
	}
	return early, late, earlyAt, lateAt
}

// within is the first buffer from which on every buffer is timed within
// clockBound of its capture; len(offs) if the last is not.
func (w *clockWriter) within() int {
	k := len(w.offs)
	for k > 0 && abs(w.offs[k-1]) <= clockBound {
		k--
	}
	return k
}

// checkRange fails t if a buffer from from up to to was timed more than
// early before its capture or more than late after it.
func (w *clockWriter) checkRange(from, to int, early, late time.Duration) {
	w.t.Helper()
	e, l, eAt, lAt := w.extremes(from, to)
	if from < to && -e > early {
		w.t.Errorf("buffer %d timed %v before its capture, want at most %v before", eAt, -e, early)
	}
	if from < to && l > late {
		w.t.Errorf("buffer %d timed %v after its capture, want at most %v after", lAt, l, late)
	}
	w.t.Logf("buffers %d to %d: earliest %v before their capture (buffer %d), latest %v after (buffer %d)", from, to-1, -e, eAt, l, lAt)
}

// checkSteps fails t if a buffer was timed after its read, or less than a
// buffer's length less clockStep after the buffer before, or, when it was
// timed at its read, less than a buffer's length less clockBound (a look
// and 1 ms) after it: no buffer is timed in the future, and that wins over
// the step, but a step back at a read overlaps the buffer before, and a wake
// word in the overlap loses it in the replay. Rows with a stated limit on
// that overlap assert it with checkStepsAtRead. It logs the least step of
// each kind.
func (w *clockWriter) checkSteps() {
	w.t.Helper()
	w.checkStepsAtRead(clockBound)
}

// checkStepsAtRead is checkSteps with a step back of at most atRead at a
// read.
func (w *clockWriter) checkStepsAtRead(atRead time.Duration) {
	w.t.Helper()
	back, backAt, readBack, readBackAt, atReads := time.Duration(0), -1, time.Duration(0), -1, 0
	for k := range w.stamps {
		if w.stamps[k].After(w.reads[k]) {
			w.t.Errorf("buffer %d timed %v after its read", k, w.stamps[k].Sub(w.reads[k]))
		}
		if k == 0 || k == w.first {
			continue
		}
		step := w.stamps[k].Sub(w.stamps[k-1]) - clockLength
		if w.stamps[k].Equal(w.reads[k]) {
			atReads++
			if readBackAt < 0 || step < readBack {
				readBack, readBackAt = step, k
			}
			continue
		}
		if backAt < 0 || step < back {
			back, backAt = step, k
		}
	}
	if back < -clockStep {
		w.t.Errorf("buffer %d timed %v less than a buffer's length after the buffer before, want at most %v less", backAt, -back, clockStep)
	}
	if readBack < -atRead {
		w.t.Errorf("buffer %d, timed at its read, %v less than a buffer's length after the buffer before, want at most %v less", readBackAt, -readBack, atRead)
	}
	w.t.Logf("least step %v more than a buffer's length (buffer %d); %d buffers timed at their read, the least step of them %v (buffer %d)", back, backAt, atReads, readBack, readBackAt)
}

// check is checkRange for the buffers from from on, within clockBound, and
// checkSteps.
func (w *clockWriter) check(from int) {
	w.t.Helper()
	w.checkRange(from, len(w.offs), clockBound, clockBound)
	w.checkSteps()
}

func abs(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// noHold holds no buffer up.
func noHold(int) time.Duration { return 0 }

// runClock runs one Stream of mic until w has written w.n buffers more.
func runClock(t *testing.T, mic *audio.Mic, w *clockWriter) {
	t.Helper()
	w.first = w.k
	if err := mic.Stream(w); !errors.Is(err, errEnough) {
		t.Fatalf("Stream: %v, want the writer's %v", err, errEnough)
	}
}

// startClockMic opens a Mic on s, a capture stream that reads from capture,
// and starts it.
func startClockMic(t *testing.T, capture *audiotest.VirtualCapture, s audio.InputStream) *audio.Mic {
	t.Helper()
	capture.UseThrough(t, s)
	mic, err := audio.NewMic("", clockRate, clockFrames)
	if err != nil {
		t.Fatalf("NewMic: %v", err)
	}
	t.Cleanup(func() { _ = mic.Close() })
	if err := mic.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	return mic
}

// clockMic opens a Mic on capture and starts it.
func clockMic(t *testing.T, capture *audiotest.VirtualCapture) *audio.Mic {
	t.Helper()
	return startClockMic(t, capture, capture)
}

var clockBase = time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC)

// buffersIn is how many buffers d of capture holds.
func buffersIn(d time.Duration) int { return int(d / clockLength) }

// lateRead holds the Mic up so it reads buffers from to to-1 each late(k)
// after its capture, as a writer that takes as long as a buffer lasts keeps
// it reading, and then lets it keep up again.
func lateRead(capture *audiotest.VirtualCapture, from, to int, late func(k int) time.Duration) func(k int) time.Duration {
	return func(k int) time.Duration {
		if next := k + 1; next >= from && next < to {
			return max(capture.Captured((next+1)*clockFrames).Add(late(next)).Sub(capture.Now()), 0)
		}
		return 0
	}
}

// checkReadLate fails t if the Mic did not read buffer k late after its
// capture, to within a look: the schedule did not happen.
func (w *clockWriter) checkReadLate(k int, late time.Duration) {
	w.t.Helper()
	if got := w.readLate(k); got < late || got > late+clockBound {
		w.t.Fatalf("control: buffer %d read %v after its capture, want %v", k, got, late)
	}
}

// TestMicStreamTimesEachBufferByItsCaptureThroughASustainedLateRead fails if
// the time of a buffer moves more than a look (10 ms) and 1 ms away from its
// capture, early or late, while the Mic reads each buffer late by up to a
// period for a long while, and after it catches up; or if a buffer's time
// comes less than a buffer's length less 1 ms after the one before, unless
// it is its read. A writer that holds each buffer up as long as a buffer
// lasts keeps the Mic reading each buffer as late as the first hold made it.
// On a stream that counts whole periods each read then shows only the frames
// of the periods that ended, so the count no longer says when the buffer was
// captured: a time held only to the buffer before plus a buffer's length and
// a margin took that margin each buffer, until it was as late as the read.
// Two hours of capture with three such spells, on 250 ms periods; one spell
// of 1000 buffers on each way of counting, and on periods that end a frame
// apart (unevenStep); and a lateness that ramps from 0 to 249 ms over 30 min
// and back. With the capture clock off the system's
// as well, the times drift to the edge of what the looks show: on a slow
// clock up to a buffer's length less the lateness early, on a fast one up to
// the lateness late, and back within 11 ms once the reads catch up.
func TestMicStreamTimesEachBufferByItsCaptureThroughASustainedLateRead(t *testing.T) {
	if inOwnProcess(t) {
		return
	}
	type spell struct {
		late          time.Duration
		from, buffers int // the first buffer read late, and how many are
	}
	run := func(t *testing.T, step int, ppm float64, total int, spells ...spell) *clockWriter {
		capture := stepCapture(clockRate*(1+ppm/1e6), step)
		mic := stepMic(t, capture, step)
		holds := make([]func(int) time.Duration, len(spells))
		for i, s := range spells {
			holds[i] = lateRead(capture, s.from, s.from+s.buffers, func(int) time.Duration { return s.late })
		}
		w := &clockWriter{t: t, capture: capture, n: total, hold: func(k int) time.Duration {
			for _, hold := range holds {
				if d := hold(k); d > 0 {
					return d
				}
			}
			return 0
		}}
		runClock(t, mic, w)
		for _, s := range spells {
			w.checkReadLate(s.from+s.buffers/2, s.late)
		}
		return w
	}
	for _, s := range []spell{
		{200 * time.Millisecond, 1, buffersIn(30 * time.Minute)},
		{100 * time.Millisecond, buffersIn(20 * time.Minute), buffersIn(20 * time.Minute)},
		{249 * time.Millisecond, buffersIn(time.Hour), buffersIn(30 * time.Minute)},
	} {
		t.Run(fmt.Sprintf("2 h, 250 ms periods, %v late from buffer %d for %d buffers", s.late, s.from, s.buffers), func(t *testing.T) {
			run(t, clockFrames, 0, buffersIn(2*time.Hour), s).check(0)
		})
	}
	for _, c := range append(clockSteps[:len(clockSteps):len(clockSteps)], struct {
		name string
		step int
	}{"250 ms periods a frame apart", unevenStep}) {
		t.Run(c.name+", 200ms late from buffer 10 for 1000 buffers", func(t *testing.T) {
			run(t, c.step, 0, 1200, spell{200 * time.Millisecond, 10, 1000}).check(0)
		})
	}
	t.Run("250 ms periods, lateness ramping from 0 to 249ms over 30 min and back", func(t *testing.T) {
		const from, half = 10, 7200 // buffers in 30 min
		capture := audiotest.NewVirtualCapture(clockBase, clockRate, clockFrames)
		mic := clockMic(t, capture)
		ramp := func(k int) time.Duration {
			return time.Duration(float64(249*time.Millisecond) * (1 - math.Abs(float64(k-from-half))/half))
		}
		w := &clockWriter{t: t, capture: capture, n: from + 2*half + 100, hold: lateRead(capture, from, from+2*half, ramp)}
		runClock(t, mic, w)
		w.checkReadLate(from+half, 249*time.Millisecond)
		w.check(0)
	})
	for _, ppm := range []float64{-2000, -1000, 1000, 2000} {
		t.Run(fmt.Sprintf("250 ms periods, a clock %+.1f%% off, 200ms late from buffer 10 for 30 min", ppm/1e4), func(t *testing.T) {
			const from, buffers = 10, 7200
			w := run(t, clockFrames, ppm, from+buffers+100, spell{200 * time.Millisecond, from, buffers})
			early, late := clockBound, clockBound
			atRead := clockBound
			if ppm < 0 {
				early += clockLength - 200*time.Millisecond
			} else {
				late += 200 * time.Millisecond
				// The stated limit: the last buffer read late is timed up to
				// the lateness late, and the first read on time steps back
				// onto it by as much.
				atRead = 200*time.Millisecond + clockStep
			}
			// Before the rate is learned, the first buffer after the catch-up
			// waits for the next rise of the count, and stays inside the
			// phase's bounds; every later one is within 11 ms.
			w.checkRange(0, from+buffers+1, early, late)
			w.checkRange(from+buffers+1, len(w.offs), clockBound, clockBound)
			w.checkStepsAtRead(atRead)
		})
	}
}

// TestMicStreamTimesEachBufferByItsCaptureAfterALateFirstRead fails if a
// buffer is timed more than a look (10 ms) and 1 ms away from its capture,
// early or late, or less than a buffer's length less 1 ms after the one
// before unless it is its read, when a Stream first reads the stream long
// after the stream started: its first read then shows the frames of every
// whole period since the start, so the count says the last of them were
// captured as late as the read. So does a slow write of a status between the
// open and the Stream. It fails too if a second Stream on the same open
// stream, 300 ms after the first ended (as after a write the capture gate
// refused), or a Stream after a reopen, times a buffer so.
func TestMicStreamTimesEachBufferByItsCaptureAfterALateFirstRead(t *testing.T) {
	for _, c := range clockSteps {
		for _, late := range []time.Duration{450 * time.Millisecond, 700 * time.Millisecond, 1100 * time.Millisecond} {
			t.Run(fmt.Sprintf("%s, first read %v after the start", c.name, late), func(t *testing.T) {
				capture := audiotest.NewVirtualCapture(clockBase, clockRate, c.step)
				mic := clockMic(t, capture)
				capture.Advance(late)
				w := &clockWriter{t: t, capture: capture, n: 40, hold: noHold}
				runClock(t, mic, w)
				if started, looked := capture.Started(); looked.Sub(started) != late {
					t.Fatalf("control: the first look came %v after the start, want %v", looked.Sub(started), late)
				}
				w.check(0)
			})
		}
		t.Run(c.name+", first read 700ms after an Open", func(t *testing.T) {
			capture := audiotest.NewVirtualCapture(clockBase, clockRate, c.step)
			mic := clockMic(t, capture)
			w := &clockWriter{t: t, capture: capture, n: 4, hold: noHold}
			runClock(t, mic, w)
			if err := mic.Open(); err != nil {
				t.Fatalf("Open: %v", err)
			}
			opened, _ := capture.Started()
			capture.Advance(700 * time.Millisecond)
			reopened := &clockWriter{t: t, capture: capture, n: 40, hold: noHold}
			runClock(t, mic, reopened)
			if started, looked := capture.Started(); started != opened || looked.Sub(started) != 700*time.Millisecond {
				t.Fatalf("control: the first look came %v after the Open's start, want 700ms", looked.Sub(started))
			}
			reopened.check(0)
		})
		if c.step != clockFrames { // reads of whole buffers end no Stream part-way
			t.Run(c.name+", a second Stream after one that ended part-way through a buffer", func(t *testing.T) {
				capture := audiotest.NewVirtualCapture(clockBase, clockRate, c.step)
				failing := &failingLook{VirtualCapture: capture}
				mic := startClockMic(t, capture, failing)
				w := &clockWriter{t: t, capture: capture, n: 20, hold: func(k int) time.Duration {
					if k == 9 {
						failing.armed = true
					}
					return 0
				}}
				w.first = w.k
				if err := mic.Stream(w); !errors.Is(err, errLook) {
					t.Fatalf("Stream: %v, want the look's %v", err, errLook)
				}
				if failing.at%clockFrames == 0 {
					t.Fatalf("control: the Stream ended %d frames into a buffer, want part-way", failing.at%clockFrames)
				}
				capture.Advance(300 * time.Millisecond)
				runClock(t, mic, w)
				w.check(0)
			})
		}
		t.Run(c.name+", a second Stream 300ms after the first", func(t *testing.T) {
			capture := audiotest.NewVirtualCapture(clockBase, clockRate, c.step)
			mic := clockMic(t, capture)
			w := &clockWriter{t: t, capture: capture, n: 20, hold: noHold}
			runClock(t, mic, w)
			end := capture.Now()
			capture.Advance(300 * time.Millisecond)
			runClock(t, mic, w)
			if got := w.reads[20].Sub(end); got < 300*time.Millisecond {
				t.Fatalf("control: the second Stream read its first buffer %v after the first ended, want at least 300ms", got)
			}
			w.check(0)
		})
		t.Run(c.name+", a Stream after a reopen 2s after a Stream", func(t *testing.T) {
			capture := audiotest.NewVirtualCapture(clockBase, clockRate, c.step)
			mic := clockMic(t, capture)
			w := &clockWriter{t: t, capture: capture, n: 20, hold: noHold}
			runClock(t, mic, w)
			w.check(0)
			capture.Advance(2 * time.Second)
			if err := mic.Open(); err != nil {
				t.Fatalf("Open: %v", err)
			}
			reopened := &clockWriter{t: t, capture: capture, n: 20, hold: noHold}
			runClock(t, mic, reopened)
			if started, _ := capture.Started(); started.Sub(clockBase) < 2*time.Second {
				t.Fatalf("control: the capture started again %v after the first start, want at least 2s", started.Sub(clockBase))
			}
			reopened.check(0)
		})
	}
}

// TestMicStreamTimesEachBufferByItsCaptureOnAClockOffTheSystems fails if, on
// a capture clock 0.1% or 0.2% slower or faster than the system's, a buffer
// is timed more than a look (10 ms) and 1 ms away from its capture, early or
// late, or less than a buffer's length less 1 ms after the one before unless
// it is its read: over two hours at 0.1% on a stream that counts each frame
// or 250 ms periods, else over 10 min (at 0.2% the system's clock alone
// drifts 1.2 s from the capture in 10 min); and, with looks off the grid of
// the periods, over 10 min. The read schedule: the Mic reads as soon as the
// stream counts a buffer, looking every 10 ms, and no write holds it up. Timed by the system's clock and the frames read alone, the times would
// drift from the capture by 3.6 s an hour at 0.1%; held to the buffer before
// plus a buffer's length and 0.1%, they drift on a clock slower than that.
// It logs, and does not check, how a capture clock 0.5% to 5% off is timed,
// for the largest error the design holds on each side: on a fast clock the
// true step falls under a buffer's length less 1 ms past 0.4%, where each
// buffer is timed at its read.
func TestMicStreamTimesEachBufferByItsCaptureOnAClockOffTheSystems(t *testing.T) {
	if inOwnProcess(t) {
		return
	}
	run := func(t *testing.T, ppm float64, span time.Duration, step int, waits func(int) time.Duration) *clockWriter {
		capture := audiotest.NewVirtualCapture(clockBase, clockRate*(1+ppm/1e6), step)
		capture.Waits = waits
		mic := clockMic(t, capture)
		w := &clockWriter{t: t, capture: capture, n: buffersIn(span), hold: noHold}
		runClock(t, mic, w)
		// The schedule: the capture's rate, as the reads measure it, from
		// the first to the last buffer that ends at a period's end (each is
		// read within a look of its capture).
		first, n := -1, 0
		for k := range w.reads {
			if (k+1)*clockFrames%step == 0 {
				if first < 0 {
					first = k
				}
				n = k
			}
		}
		rate := float64((n-first)*clockFrames) / w.reads[n].Sub(w.reads[first]).Seconds()
		if want := clockRate * (1 + ppm/1e6); math.Abs(rate/want-1) > 1e-4 {
			t.Fatalf("control: the reads measure the capture at %.2f frames a second, want %.2f", rate, want)
		}
		return w
	}
	for _, ppm := range []float64{-2000, -1000, 1000, 2000} {
		for _, c := range clockSteps {
			span := 10 * time.Minute
			if math.Abs(ppm) == 1000 && (c.step == 1 || c.step == clockFrames) {
				span = 2 * time.Hour
			}
			t.Run(fmt.Sprintf("%+.1f%%, %s, %v", ppm/1e4, c.name, span), func(t *testing.T) {
				if span == 2*time.Hour && inOwnProcess(t) {
					return
				}
				run(t, ppm, span, c.step, nil).check(0)
			})
		}
	}
	// Looks off the grid of the periods, some late: each Wait 10 ms, but
	// one in 7 3.3 ms longer and one in 13 7 ms longer. A look then bounds
	// the count to within the longest wait, and the times stay within it
	// and 1 ms.
	uneven := func(n int) time.Duration {
		switch {
		case n%13 == 12:
			return 17 * time.Millisecond
		case n%7 == 6:
			return 13300 * time.Microsecond
		}
		return 10 * time.Millisecond
	}
	for _, ppm := range []float64{-1000, 1000} {
		for _, c := range clockSteps {
			t.Run(fmt.Sprintf("%+.1f%%, %s, uneven looks", ppm/1e4, c.name), func(t *testing.T) {
				w := run(t, ppm, 10*time.Minute, c.step, uneven)
				w.checkRange(0, len(w.offs), 17*time.Millisecond+clockStep, 17*time.Millisecond+clockStep)
				w.checkSteps()
			})
		}
	}
	for _, ppm := range []float64{-50000, -20000, -10000, -5000, 5000, 10000, 20000, 50000} {
		t.Run(fmt.Sprintf("sweep %+.1f%%, 250 ms periods", ppm/1e4), func(t *testing.T) {
			w := run(t, ppm, 10*time.Minute, clockFrames, nil)
			early, late, eAt, lAt := w.extremes(0, len(w.offs))
			back, atRead := time.Duration(0), 0
			for k := 1; k < len(w.stamps); k++ {
				if w.stamps[k].Equal(w.reads[k]) {
					atRead++
				} else if step := w.stamps[k].Sub(w.stamps[k-1]) - clockLength; step < back {
					back = step
				}
			}
			held := -early <= clockBound && late <= clockBound && back >= -clockStep
			t.Logf("held %v: earliest %v before the capture (buffer %d), latest %v after (buffer %d); least step %v more than a buffer's length; %d buffers timed at their read", held, -early, eAt, late, lAt, back, atRead)
		})
	}
}

// errLook is the error of failingLook's look.
var errLook = errors.New("the look failed")

// failingLook is a capture stream whose look at the frames it holds fails
// once, at the first look once armed that comes part-way through a buffer;
// at is the frames read then.
type failingLook struct {
	*audiotest.VirtualCapture
	armed, done bool
	at          int
}

func (s *failingLook) AvailableToRead() (int, error) {
	if taken := s.Taken(); s.armed && !s.done && taken%clockFrames != 0 {
		s.done, s.at = true, taken
		return 0, errLook
	}
	return s.VirtualCapture.AvailableToRead()
}

// lateCount is a capture stream whose look at the frames it holds takes long
// once, at the first look from look at on that counts a whole buffer: the
// count it gives is the count when that look began. uneven counts as
// unevenStep says.
type lateCount struct {
	*audiotest.VirtualCapture
	at, look int
	took     time.Duration
	done     bool
	uneven   bool
}

func (s *lateCount) AvailableToRead() (int, error) {
	n, err := s.VirtualCapture.AvailableToRead()
	if s.uneven {
		n, err = unevenAvailable(s.VirtualCapture)
	}
	if s.look++; !s.done && s.look > s.at && n >= clockFrames {
		s.done = true
		s.Advance(s.took)
	}
	return n, err
}

// TestMicStreamTimesNoBufferBeforeTheBufferBefore fails if a buffer is timed
// less than a buffer's length less 1 ms after the buffer before unless it is
// its read, or more than a look (10 ms) and 1 ms away from its capture, when
// one look at the frames the stream holds takes 50 or 250 ms: its count is
// then behind the read, and the next look counts what the slow look did not.
// Timed by the read less the frames counted after a buffer, the buffer of the
// slow look seemed captured as much later than it was, and the next one no
// later. It fails too if a buffer is timed after its read on a capture clock
// 1% fast, where the true step is 2.5 ms under a buffer's length: no buffer
// is timed in the future, which wins over the step.
func TestMicStreamTimesNoBufferBeforeTheBufferBefore(t *testing.T) {
	for _, step := range []struct {
		name string
		step int
	}{{"250 ms periods", clockFrames}, {"375 ms periods", framesIn(375 * time.Millisecond)}, {"250 ms periods a frame apart", unevenStep}} {
		for _, took := range []time.Duration{50 * time.Millisecond, clockLength} {
			for _, c := range []struct {
				name string
				at   int
			}{{"the first look", 0}, {"a look 1000 in", 1000}} {
				t.Run(fmt.Sprintf("%s, %s takes %v", step.name, c.name, took), func(t *testing.T) {
					capture := &lateCount{VirtualCapture: stepCapture(clockRate, step.step), at: c.at, took: took, uneven: step.step == unevenStep}
					mic := startClockMic(t, capture.VirtualCapture, capture)
					w := &clockWriter{t: t, capture: capture.VirtualCapture, n: 80, hold: noHold}
					runClock(t, mic, w)
					if !capture.done {
						t.Fatal("control: no look took long")
					}
					w.check(0)
				})
			}
		}
	}
	t.Run("a capture clock 1% fast", func(t *testing.T) {
		capture := audiotest.NewVirtualCapture(clockBase, clockRate*1.01, clockFrames)
		mic := clockMic(t, capture)
		w := &clockWriter{t: t, capture: capture, n: 200, hold: noHold}
		runClock(t, mic, w)
		atRead := 0
		for k := range w.stamps {
			if w.stamps[k].Equal(w.reads[k]) {
				atRead++
			}
		}
		if atRead == 0 {
			t.Fatal("control: no buffer was timed at its read: the step never met the read")
		}
		w.check(0)
	})
}

// unevenStep, as the step of a capture stream in a test, is a stream that
// counts whole periods of a buffer's frames but ends each odd period a frame
// late: period k ends with frame k*clockFrames + k%2. So a USB card's driver
// counts a card at its own rate: it adds whole packets of about a
// millisecond to its count, and shows the count at the packet that completes
// a period. Its counts have no common divisor but 1.
const unevenStep = -1

// unevenAvailable is what such a stream shows of the frames capture, which
// counts each frame, holds; or a count a status read showed (ShowCount).
func unevenAvailable(capture *audiotest.VirtualCapture) (int, error) {
	n, err := capture.AvailableToRead()
	taken := capture.Taken()
	k := (n + taken) / clockFrames
	if k*clockFrames+k%2 > n+taken {
		k--
	}
	return max(k*clockFrames+k%2, capture.Shown()) - taken, err
}

// unevenCount is a capture stream that counts as unevenStep says.
type unevenCount struct{ *audiotest.VirtualCapture }

func (s *unevenCount) AvailableToRead() (int, error) { return unevenAvailable(s.VirtualCapture) }

// stepCapture is a VirtualCapture at rate for a stream that counts step
// frames at a time, or for unevenStep each frame, for unevenCount.
func stepCapture(rate float64, step int) *audiotest.VirtualCapture {
	if step == unevenStep {
		step = 1
	}
	return audiotest.NewVirtualCapture(clockBase, rate, step)
}

// stepMic opens a Mic on capture that counts as step says, and starts it.
func stepMic(t *testing.T, capture *audiotest.VirtualCapture, step int) *audio.Mic {
	t.Helper()
	if step == unevenStep {
		return startClockMic(t, capture, &unevenCount{capture})
	}
	return clockMic(t, capture)
}

// TestMicStreamTimesEachBufferByItsCaptureOnAStreamWhosePeriodsEndUnevenly
// fails if a buffer is timed more than a look (10 ms) and 1 ms away from its
// capture, or less than a buffer's length less 1 ms after the buffer before
// unless at its read, on a stream whose periods end a frame apart
// (unevenStep), when every 20th write takes 450 ms and the next 150 ms, on a
// capture clock as fast as the system's and 100 ppm off either way. With the
// step the greatest common divisor of the counts, 1, a lower bound from the
// frame after the count put each time a period late, so at its read: 109 ms
// late.
func TestMicStreamTimesEachBufferByItsCaptureOnAStreamWhosePeriodsEndUnevenly(t *testing.T) {
	for _, ppm := range []float64{0, 100, -100} {
		t.Run(fmt.Sprintf("%+.0f ppm, every 20th write 450 ms, the next 150 ms", ppm), func(t *testing.T) {
			capture := stepCapture(clockRate*(1+ppm/1e6), unevenStep)
			mic := stepMic(t, capture, unevenStep)
			w := &clockWriter{t: t, capture: capture, n: 600, hold: func(k int) time.Duration {
				switch {
				case k > 0 && k%20 == 0:
					return 450 * time.Millisecond
				case k > 1 && k%20 == 1:
					return 150 * time.Millisecond
				}
				return 0
			}}
			runClock(t, mic, w)
			w.check(0)
		})
	}
}

// TestMicStreamTimesNoBufferEarlyAfterASilentGap fails if, after the capture
// drops 300 or 600 ms of audio and reports nothing, as a card can, a buffer is
// timed more than a look (10 ms) and 1 ms away from its capture, early or
// late, once the Mic reads as the stream counts. While the Mic reads frames
// the capture held since a 1 s hold across the gap's end, it fails if a
// buffer from after the gap is timed earlier than its capture by more than
// the gap and 1 ms, or one from before it later by more than the gap and
// 11 ms; and if the times are not within 11 ms from one period of the count
// after the first buffer read once the reads catch up, or before then are
// early by more than the gap and 1 ms. It logs after how many buffers the
// times are back within 11 ms.
// The frames after a gap are numbered on from the last before
// it, so a time held to the buffer before plus a buffer's length and a
// margin stayed early by the gap, and came back 1 ms a second.
func TestMicStreamTimesNoBufferEarlyAfterASilentGap(t *testing.T) {
	if inOwnProcess(t) {
		return
	}
	const at, total = 100, 400 // the gap comes as the Mic writes buffer at
	type gapCase struct {
		name string
		step int
		ppm  float64
	}
	cases := []gapCase{}
	for _, c := range clockSteps {
		cases = append(cases, gapCase{c.name, c.step, 0})
	}
	cases = append(cases, gapCase{"250 ms periods, a clock 0.2% slow", clockFrames, -2000})
	for _, c := range cases {
		for _, gap := range []time.Duration{300 * time.Millisecond, 600 * time.Millisecond} {
			for _, hold := range []struct {
				name         string
				before, for_ time.Duration // the hold before the gap, and in all
			}{
				{"reads keeping up", 0, 0},
				{"in a 1s hold", 0, time.Second},
				{"300ms into a 1s hold", 300 * time.Millisecond, time.Second},
			} {
				t.Run(fmt.Sprintf("%s, a %v gap, %s", c.name, gap, hold.name), func(t *testing.T) {
					capture := audiotest.NewVirtualCapture(clockBase, clockRate*(1+c.ppm/1e6), c.step)
					mic := clockMic(t, capture)
					var gapAt time.Time // when the capture dropped the gap
					w := &clockWriter{t: t, capture: capture, n: total, hold: func(k int) time.Duration {
						if k != at {
							return 0
						}
						capture.Advance(hold.before)
						gapAt = capture.Now()
						capture.Drop(gap)
						return hold.for_ - hold.before
					}}
					runClock(t, mic, w)
					// The schedule: gap more between the captures of buffers
					// at and the last than their length.
					span := capture.Captured(total * clockFrames).Sub(capture.Captured(at * clockFrames))
					if want := time.Duration(float64((total-at)*clockLength)/(1+c.ppm/1e6)) + gap; span < want-time.Millisecond {
						t.Fatalf("control: buffers %d to %d captured over %v, want %v: the gap was not dropped", at, total-1, span, want)
					}
					// The buffers read from what the capture held at the
					// gap's end, before the reads caught up; of them, the
					// ones captured before the gap.
					caught := at + 1
					for caught < total && w.behind[caught-1] {
						caught++
					}
					for k := at + 1; k < caught; k++ {
						early, late := gap+clockStep, clockBound
						if capture.Captured((k + 1) * clockFrames).Before(gapAt.Add(gap)) {
							early, late = clockBound, gap+clockBound
						}
						if off := w.offs[k]; off < -early || off > late {
							t.Errorf("buffer %d, read from what the capture held after the gap, timed %v after its capture, want from %v to %v", k, off, -early, late)
						}
					}
					w.checkRange(0, at+1, clockBound, clockBound)
					// The first buffers read once the reads catch up may wait
					// for the next rise of the count, one period later, to
					// agree with the gap, and stay early by up to the gap
					// until then: one buffer on periods up to a buffer's
					// length, two on 375 ms periods.
					within := w.within()
					w.checkRange(caught, within, gap+clockStep, clockBound)
					w.check(within)
					if last := caught + (max(c.step, 1)+clockFrames-1)/clockFrames; within > last {
						t.Errorf("times within %v only from buffer %d on, want from buffer %d at the latest, one period of the count after the first read once the reads caught up", clockBound, within, last)
					}
					t.Logf("gap at buffer %d; reads caught up at buffer %d; times within %v from buffer %d on (%d after the gap, %v of capture)", at, caught, clockBound, within, within-at-1, capture.Captured((within+1)*clockFrames).Sub(gapAt.Add(gap)))
				})
			}
		}
	}
}

// TestMicStreamTimesEachBufferByItsCaptureWhenCaptureBeginsLate fails if,
// when the capture captures its first frame 50 ms after the stream's start,
// or 20 ms before it, a buffer is timed more than a look (10 ms) and 1 ms
// away from its capture once the Mic reads as the stream counts, or, before,
// earlier or later by more than that offset and 1 ms or 11 ms; or a buffer's
// time comes less than a buffer's length less 1 ms after the one before
// unless it is its read. It logs after how many buffers the times are within
// 11 ms: the Mic times a buffer from the start until its looks at the stream
// show when its frames were captured, and when those looks disagree with the
// start, the read wins. A card that begins 50 ms after a start call that
// returned at once has a delay that the start call does not explain, so the
// jump that shows it waits for the next rise to agree, as a count that came
// late would: its buffers may be early by the delay and 1 ms until the
// buffer read at the third rise since the start, and within 11 ms from it,
// with no buffer timed less than its length less 1 ms after the one before,
// even at its read (option (ii) of the review). With the reads
// 100 ms behind for the first 20 buffers as well, no look pins the time
// until the reads catch up: the buffers may be early by the delay and 1 ms
// until then, and are within 11 ms from one period of the count after the
// first buffer read once the reads caught up (the tester's probe, as the
// review ruled). A start call of 100 ms runs through Start, and through
// an Open after a Stream on the Mic's Start: each tells the capture clock when
// its call returned, so the jump it explains moves the time at once.
func TestMicStreamTimesEachBufferByItsCaptureWhenCaptureBeginsLate(t *testing.T) {
	type lateStart struct {
		name         string
		delay, takes time.Duration // Delay, and StartTakes
		behind       time.Duration // how late the reads of the first 20 buffers come
		open         bool          // the start is an Open, after a Stream on the Mic's Start
	}
	const behindFor = 20
	for _, start := range []lateStart{
		{"capture 50ms after the start", 50 * time.Millisecond, 0, 0, false},
		{"capture 50ms after the start, the reads 100ms behind for 20 buffers", 50 * time.Millisecond, 0, 100 * time.Millisecond, false},
		{"capture 20ms before the start", -20 * time.Millisecond, 0, 0, false},
		{"a Start that takes 100ms", 0, 100 * time.Millisecond, 0, false},
		{"an Open that takes 100ms", 0, 100 * time.Millisecond, 0, true},
	} {
		delay := start.delay + start.takes // the first frame's capture, after the start's time
		unexplained := start.delay > 0     // a card that begins after its start call returned
		for _, c := range clockSteps {
			for _, first := range []time.Duration{0, 700 * time.Millisecond} {
				t.Run(fmt.Sprintf("%s, %s, first read %v after the start", start.name, c.name, first), func(t *testing.T) {
					capture := audiotest.NewVirtualCapture(clockBase, clockRate, c.step)
					rising := &risingCapture{VirtualCapture: capture}
					if !start.open {
						capture.Delay, capture.StartTakes = start.delay, start.takes
					}
					mic := startClockMic(t, capture, rising)
					if start.open {
						runClock(t, mic, &clockWriter{t: t, capture: capture, n: 4, hold: noHold})
						capture.Delay, capture.StartTakes = start.delay, start.takes
						if err := mic.Open(); err != nil {
							t.Fatalf("Open: %v", err)
						}
					}
					base, _ := capture.Started() // the start's time: the Start's, or the Open's
					capture.Advance(first)
					counted := capture.Counted() / clockFrames // buffers the first read finds
					w := &clockWriter{t: t, capture: capture, n: 40, hold: noHold}
					if start.behind > 0 {
						w.hold = lateRead(capture, 0, behindFor, func(int) time.Duration { return start.behind })
					}
					runClock(t, mic, w)
					if started, looked := capture.Started(); started != base || looked.Sub(started) != first+start.takes {
						t.Fatalf("control: the first look came %v after the start, want %v", looked.Sub(started), first+start.takes)
					}
					if got := capture.Captured(1).Sub(base); got > delay+time.Millisecond || got < delay {
						t.Fatalf("control: the first frame captured %v after the start, want %v", got, delay)
					}
					within := w.within()
					if start.behind > 0 {
						lateBuffer := behindFor / 2 // a buffer read late that ends at a period's end
						for (lateBuffer+1)*clockFrames%max(c.step, 1) != 0 {
							lateBuffer++
						}
						w.checkReadLate(lateBuffer, start.behind)
						// The schedule: buffers 1 to 19 read late (the control
						// above), buffer 20 as it is counted.
						caught := behindFor
						last := caught + (max(c.step, 1)+clockFrames-1)/clockFrames
						if last >= len(w.offs) {
							t.Fatalf("control: %d buffers, want a period's buffers after buffer %d", len(w.offs), caught)
						}
						w.checkRange(0, within, delay+clockStep, clockBound)
						w.checkNoStepBack(0)
						w.check(within)
						if within > last {
							t.Errorf("times within %v only from buffer %d on, want from buffer %d at the latest, one period of the count after the first read once the reads caught up (buffer %d)", clockBound, within, last, caught)
						}
						t.Logf("the reads caught up at buffer %d; times within %v from buffer %d on", caught, clockBound, within)
						return
					}
					if unexplained {
						settled := rising.from(3)
						if settled >= len(w.offs) {
							t.Fatalf("control: the looks found the count risen %d times in %d buffers, want 3", rising.rises, len(w.offs))
						}
						w.checkRange(0, settled, delay+clockStep, clockBound)
						w.checkNoStepBack(0)
						w.check(settled)
						t.Logf("the first read found %d buffers; times within %v from buffer %d on; buffer %d was read at the third rise since the start", counted, clockBound, within, settled)
						return
					}
					w.checkRange(0, within, max(delay, 0)+clockStep, max(-delay, 0)+clockBound)
					// A capture that began before the start is timed late
					// from the start, and the step lets the times come back
					// only 1 ms a buffer: the first buffer the looks bound
					// stays late until a read comes as close.
					want := max(counted, 1)
					if delay < 0 {
						want++
					}
					if within > want {
						t.Errorf("times within %v only from buffer %d on, want from buffer %d", clockBound, within, want)
					}
					w.checkRange(within, len(w.offs), clockBound, clockBound)
					// The stated limit: the read that bounds a capture that
					// began before the start steps back onto the buffer
					// before by up to how much earlier it began, and 1 ms.
					w.checkStepsAtRead(max(-delay+clockStep, clockBound))
					t.Logf("the first read found %d buffers; times within %v from buffer %d on", counted, clockBound, within)
				})
			}
		}
	}
}

// risingCapture counts the rises of the count that the Mic's looks find,
// and how many each of its reads came after.
type risingCapture struct {
	*audiotest.VirtualCapture
	last, rises int
	atRead      []int
}

func (c *risingCapture) AvailableToRead() (int, error) {
	n, err := c.VirtualCapture.AvailableToRead()
	if counted := c.Taken() + n; err == nil && counted > c.last {
		c.rises++
		c.last = counted
	}
	return n, err
}

func (c *risingCapture) Read() error {
	c.atRead = append(c.atRead, c.rises)
	return c.VirtualCapture.Read()
}

// from is the first buffer the Mic read once its looks had found the count
// risen n times since the start; the number of buffers read for none.
func (c *risingCapture) from(n int) int {
	for k, r := range c.atRead {
		if r >= n {
			return k
		}
	}
	return len(c.atRead)
}
