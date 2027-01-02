package audio_test

import (
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/audio/audiotest"
	"github.com/sjawhar/ghost-wispr/internal/logtest"
)

// clockPhase is how late the reads of a sustained phase come: 200 ms on
// 250 ms buffers, for clockPhaseSpan. On a capture clock off the system's,
// a look then bounds the time only to 50 ms early and 200 ms late.
const (
	clockPhase     = 200 * time.Millisecond
	clockPhaseSpan = 30 * time.Minute
)

// learnedPhase runs a Mic on a capture clock ppm off the system's, counting
// step frames at a time: the reads keep up for learn, then come clockPhase
// late for clockPhaseSpan, then keep up for 100 buffers. It gives the writer
// and the first buffer read late and the first after the catch-up.
func learnedPhase(t *testing.T, mic *audio.Mic, capture *audiotest.VirtualCapture, learn time.Duration) (w *clockWriter, from, caught int) {
	t.Helper()
	return phase(t, mic, capture, learn, clockPhaseSpan)
}

// phase is learnedPhase with a phase of span.
func phase(t *testing.T, mic *audio.Mic, capture *audiotest.VirtualCapture, learn, span time.Duration) (w *clockWriter, from, caught int) {
	t.Helper()
	return phaseLate(t, mic, capture, learn, span, clockPhase)
}

// phaseLate is phase with reads lateness late.
func phaseLate(t *testing.T, mic *audio.Mic, capture *audiotest.VirtualCapture, learn, span, lateness time.Duration) (w *clockWriter, from, caught int) {
	t.Helper()
	return phaseLateWith(t, mic, capture, learn, span, lateness, nil)
}

// phaseLateWith is phaseLate with event, when set, run as the Mic writes
// each buffer k, before its hold: it holds the reads up by what it gives.
func phaseLateWith(t *testing.T, mic *audio.Mic, capture *audiotest.VirtualCapture, learn, span, lateness time.Duration, event func(k int) time.Duration) (w *clockWriter, from, caught int) {
	t.Helper()
	from = max(buffersIn(learn), 1)
	caught = from + buffersIn(span)
	late := lateRead(capture, from, caught, func(int) time.Duration { return lateness })
	w = &clockWriter{t: t, capture: capture, n: caught + 100, hold: func(k int) time.Duration {
		if k == from-1 {
			t.Logf("rate at the phase's start: %.4f frames a second, the capture's %.4f", audio.MicCaptureRate(mic), capture.Rate)
		}
		var held time.Duration
		if event != nil {
			held = event(k)
		}
		return held + late(k)
	}}
	runClock(t, mic, w)
	w.checkReadLate(from+1, lateness)
	w.checkReadLate(caught-1, lateness)
	return w, from, caught
}

// checkNoStepBack fails t if a buffer from from on was timed less than a
// buffer's length less clockStep after the buffer before, even at its read:
// an overlap of the audio, which the voice's tap refuses and the replay
// loses.
func (w *clockWriter) checkNoStepBack(from int) {
	w.t.Helper()
	back, backAt := time.Duration(0), -1
	for k := max(from, 1); k < len(w.stamps); k++ {
		if k == w.first {
			continue
		}
		if step := w.stamps[k].Sub(w.stamps[k-1]) - clockLength; backAt < 0 || step < back {
			back, backAt = step, k
		}
	}
	if back < -clockStep {
		w.t.Errorf("buffer %d timed %v less than a buffer's length after the buffer before, want at most %v less", backAt, -back, clockStep)
	}
}

// checkStepBackWithin fails t if a buffer was timed less than a buffer's
// length less tolerance after the buffer before, even at its read.
func (w *clockWriter) checkStepBackWithin(tolerance time.Duration) {
	w.t.Helper()
	for k := 1; k < len(w.stamps); k++ {
		if k == w.first {
			continue
		}
		if step := w.stamps[k].Sub(w.stamps[k-1]); step < clockLength-tolerance {
			w.t.Errorf("buffer %d timed %v less than a buffer's length after the buffer before, want at most %v less", k, clockLength-step, tolerance)
			return
		}
	}
}

// clockLearn is how long the reads keep up on a capture clock 100 ppm slow
// or fast, on 250 ms periods, before the Mic times a sustained phase within
// 11 ms (TestMicStreamLearnsTheCaptureClocksRate: 5 min slow, 2 min fast);
// clockLearned is how long they keep up before the rows that take the rate
// as learned, long enough at 20 ppm (20 min slow, 10 min fast). The virtual
// capture looks every 10 ms exactly, so the looks sweep the periods' ends
// only as the clock's error moves them: the slowest case.
const (
	clockLearn   = 5 * time.Minute
	clockLearned = 20 * time.Minute
)

// TestMicStreamTimesASustainedLateReadByTheRateItLearned fails if a buffer
// is timed more than a look (10 ms) and 1 ms from its capture, or less than
// a buffer's length less 1 ms after the buffer before (even at its read),
// through a phase of reads 200 ms late on a capture clock 20, 50 or 100 ppm
// slow or fast, after the reads kept up long enough to learn the rate: 20 min
// (clockLearned), or 5 min at 100 ppm (clockLearn). The Mic times the phase
// at the rate it learned. At the nominal rate, the times would drift to the
// edges of the looks' bounds (up to 50 ms early or 200 ms late) and come back
// at the catch-up with an overlap: 36 ms in the 30 min phase at 20 ppm, and
// 30 and 60 ms in the 10 min phase at 50 and 100 ppm. It runs on 250 ms
// periods, on a stream that counts each frame, and
// on periods that end a frame apart (unevenStep). There, a lower bound from
// the count before and the least rise is false by up to the frame for the
// periods after an odd one, and the rate never learned on a slow clock: the
// phase ran 50 ms early. It is also condition 4 on (d): no buffer before the
// buffer before, on case 1's schedule.
//
// It also runs on 250 ms periods counted in 1, 2, 4 and 8 ms packets, as a
// USB card's driver counts them (2 to 8 ms: a packet handed on late), with the
// looks 10 to 10.3 ms apart, so that they come at other times in the period:
// the count shows a period's end only once its packet is handed on, so the
// look before a rise can come after the period ended. The rate learned from
// such bounds as they came ran past the true rate again and again, and the
// phase up to 50 ms early and 200 ms late. There the rate learns the count's
// lag, and allows its bounds that much more, so the rate learned in 5 min can
// be a ppm off, and a buffer timed at its read may step back onto the one
// before by more than 1 ms (up to 1.05, 2.01, 4.24 and 6.56 ms on 1, 2, 4 and
// 8 ms packets): those rows check the steps by the rule for all, a look and
// 1 ms at a read.
//
// On 1 ms packets it also runs with one silent gap of 300 ms 15 s after the
// start (VirtualCapture.Drop), and checks the buffers before the gap and from
// the phase's start on (TestMicStreamTimesNoBufferEarlyAfterASilentGap checks
// the ones just after a gap). The gap makes the bounds allow no rate, even
// with every lower bound captureCountLagMost earlier, so the range starts
// again, and so does that widest range. Had the widest range kept what the
// bounds before the gap narrowed it to, it would allow no rate ever after,
// the count's lag would never be learned, and the phase ran up to 34.5 ms
// early and 43.9 ms late (tester round 14, finding 3).
func TestMicStreamTimesASustainedLateReadByTheRateItLearned(t *testing.T) {
	if inOwnProcess(t) {
		return
	}
	for _, ppm := range []float64{-100, -50, -20, 20, 50, 100} {
		for _, c := range []struct {
			name   string
			step   int
			packet time.Duration // VirtualCapture.Packet
			uneven bool          // looks 10 to 10.3 ms apart, a card that begins up to 10 ms late
			gap    bool          // one silent gap of 300 ms at 15 s
		}{
			{"250 ms periods", clockFrames, 0, false, false},
			{"each frame", 1, 0, false, false},
			{"250 ms periods a frame apart", unevenStep, 0, false, false},
			{"250 ms periods counted in 1 ms packets, looks 10 to 10.3 ms apart", clockFrames, time.Millisecond, true, false},
			{"250 ms periods counted in 2 ms packets, looks 10 to 10.3 ms apart", clockFrames, 2 * time.Millisecond, true, false},
			{"250 ms periods counted in 4 ms packets, looks 10 to 10.3 ms apart", clockFrames, 4 * time.Millisecond, true, false},
			{"250 ms periods counted in 8 ms packets, looks 10 to 10.3 ms apart", clockFrames, 8 * time.Millisecond, true, false},
			{"250 ms periods counted in 1 ms packets, looks 10 to 10.3 ms apart, a 300 ms gap at 15 s", clockFrames, time.Millisecond, true, true},
		} {
			t.Run(fmt.Sprintf("%+.0f ppm, %s", ppm, c.name), func(t *testing.T) {
				capture := stepCapture(clockRate*(1+ppm/1e6), c.step)
				capture.Packet = c.packet
				if c.uneven {
					r := rand.New(rand.NewPCG(0, 16))
					capture.Delay = time.Duration(r.IntN(10000)) * time.Microsecond
					capture.Waits = func(int) time.Duration {
						return 10*time.Millisecond + time.Duration(r.IntN(300))*time.Microsecond
					}
				}
				mic := stepMic(t, capture, c.step)
				learn, span := clockLearned, clockPhaseSpan
				if math.Abs(ppm) >= 50 {
					span = 10 * time.Minute
				}
				if math.Abs(ppm) == 100 {
					learn = clockLearn
				}
				var event func(k int) time.Duration
				at, dropped := buffersIn(15*time.Second), false
				if c.gap {
					event = func(k int) time.Duration {
						if k == at {
							capture.Drop(300 * time.Millisecond)
							dropped = true
						}
						return 0
					}
				}
				w, from, _ := phaseLateWith(t, mic, capture, learn, span, clockPhase, event)
				if c.gap {
					if !dropped {
						t.Fatal("control: the capture dropped no gap")
					}
					w.checkRange(0, at+1, clockBound, clockBound)
					w.check(from)
					return
				}
				w.check(0)
				if c.packet == 0 {
					w.checkNoStepBack(from)
				}
			})
		}
	}
}

// TestMicStreamTimesAPhaseBeforeLearningWithinTheLooksBounds fails if,
// through a 30 min phase of reads 200 ms late that begins 2.5 s after the
// start, before the Mic learned the rate, a buffer is timed outside the
// bounds the looks give (case 1): on a capture clock 100 ppm slow, more than
// 50 ms (a buffer's length less the lateness) and 11 ms early; on one 100 ppm
// fast, more than 200 ms and 11 ms late; or not within 11 ms from the second
// buffer after the catch-up (the first waits for the next rise of the count
// to agree, inside those bounds); or if the first buffer read on time steps
// back onto the last one read late by more than the drift the PR's Limits
// state for the row and 1 ms (a wake word in the overlap loses it). It logs
// the drift.
func TestMicStreamTimesAPhaseBeforeLearningWithinTheLooksBounds(t *testing.T) {
	for _, c := range []struct {
		ppm    float64
		span   time.Duration
		atRead time.Duration // the step back at a read the Limits allow
	}{
		{-100, clockPhaseSpan, clockBound},
		{20, clockPhaseSpan, 37 * time.Millisecond},
		{50, clockPhaseSpan, 91 * time.Millisecond},
		{100, clockPhaseSpan, 181 * time.Millisecond},
		{50, 4 * time.Minute, 13 * time.Millisecond},
	} {
		ppm := c.ppm
		t.Run(fmt.Sprintf("%+.0f ppm, a %v phase", ppm, c.span), func(t *testing.T) {
			capture := audiotest.NewVirtualCapture(clockBase, clockRate*(1+ppm/1e6), clockFrames)
			mic := clockMic(t, capture)
			w, from, caught := phase(t, mic, capture, 0, c.span)
			early, late := clockBound, clockBound
			if ppm < 0 {
				early += clockLength - clockPhase
			} else {
				late += clockPhase
			}
			w.checkRange(0, caught+1, early, late)
			w.checkRange(caught+1, len(w.offs), clockBound, clockBound)
			w.checkStepsAtRead(c.atRead)
			e, l, _, _ := w.extremes(from, caught)
			t.Logf("drift by the phase's end: earliest %v before the capture, latest %v after", -e, l)
		})
	}
}

// TestMicStreamTimesALongLateReadByTheLongestStep fails if, through 10 min
// of reads that come late before the rate is learned (5 s of prompt reads
// first), on a capture clock 500 ppm slow, a stream whose steps are all one
// period, which no status read made count part of one, is timed more than a
// period less the lateness and 11 ms early (11 ms where the reads come a
// period late or more), or more than 11 ms late, or from the second buffer
// after the catch-up, more than 11 ms from its capture. On such a stream the
// longest step seen between close looks is a whole one, so a bound between
// far looks that rests on it holds. A rule that let no such bound move a time
// later, on any stream that counts in steps, ran these times up to a buffer
// early (tester round 10: 150, 220 and 230 ms on 100, 125 and 20 ms periods).
// A stream that counts each frame, opened again after a first Stream on 250
// ms periods, keeps that bound too: an Open starts the stream's steps again,
// so the periods before it do not make it one that counts in steps. With one
// count 1.5 ms late, its least and longest steps differ by more than 1 ms, but
// no rise between close looks is longer than the time between them, so it is
// not one that counts in steps either; on a clock 0.2% slow, whose rate is not
// learned in 5 s, its times stay within the looks' bounds (a buffer less the
// lateness early) until the catch-up. Had the Open kept the mark of the
// periods before, or every stream been marked, no bound between far looks
// would move its times later, and they would run up to a buffer early.
func TestMicStreamTimesALongLateReadByTheLongestStep(t *testing.T) {
	if inOwnProcess(t) {
		return
	}
	const ms = time.Millisecond
	for _, c := range []struct {
		name    string
		step    int           // frames a step
		before  int           // frames a step of a first Stream before an Open; 0 for none
		counted time.Duration // buffer 6's step counted this late (CountLate); 0 for none
		ppm     float64
		late    time.Duration // the reads' lateness
		learn   time.Duration // the prompt reads before
		span    time.Duration // how long the reads come late
		early   time.Duration // the most a buffer may be timed before its capture until the catch-up
	}{
		{"100 ms periods", 160, 0, 0, -500, 200 * ms, 5 * time.Second, 10 * time.Minute, clockBound},
		{"125 ms periods", 200, 0, 0, -500, 30 * ms, 5 * time.Second, 10 * time.Minute, 95*ms + clockBound},
		{"20 ms periods", 32, 0, 0, -500, 30 * ms, 5 * time.Second, 10 * time.Minute, clockBound},
		{"each frame, opened again after 250 ms periods", 1, clockFrames, 0, -500, 200 * ms, 5 * time.Second, 10 * time.Minute, clockBound},
		{"each frame, one count 1.5 ms late, opened again after 250 ms periods", 1, clockFrames, 1500 * time.Microsecond, -2000, 200 * ms, 5 * time.Second, 10 * time.Minute, clockFrames*time.Second/clockRate - 200*ms},
	} {
		t.Run(fmt.Sprintf("%s, %+.0f ppm, reads %v late for %v after %v", c.name, c.ppm, c.late, c.span, c.learn), func(t *testing.T) {
			capture := stepCapture(clockRate*(1+c.ppm/1e6), max(c.before, c.step))
			mic := clockMic(t, capture)
			if c.before > 0 {
				runClock(t, mic, &clockWriter{t: t, capture: capture, n: 20, hold: noHold})
				capture.Step = c.step
				if err := mic.Open(); err != nil {
					t.Fatalf("Open: %v", err)
				}
			}
			happened := c.counted == 0
			w, _, caught := phaseLateWith(t, mic, capture, c.learn, c.span, c.late, func(k int) time.Duration {
				if k == 6 && c.counted > 0 {
					capture.CountLate(capture.Taken()+clockFrames/2, c.counted)
					happened = true
				}
				return 0
			})
			if !happened {
				t.Fatal("control: buffer 6's step was not counted late")
			}
			w.checkRange(0, caught+1, c.early, clockBound)
			w.checkRange(caught+1, len(w.offs), clockBound, clockBound)
		})
	}
}

// TestMicStreamTimesALongLateReadOnUnevenStepsWithinItsLimits pins the early
// times that the PR's Limits state for a stream whose steps are uneven: one
// whose count moves in packets of a few milliseconds, one that counted a step
// late, or one whose status another program read once, so that it counted part
// of a period. On such a stream the longest step seen between close looks can
// fall short of what the count held back between far looks, so a bound there
// that rests on it moves no time later, and the rate does not learn from it:
// through a run of late reads the times rest on the count each look shows.
// Before the rate is learned (5 s of prompt reads, on a clock 0.2% slow) they
// run early by up to a buffer; once it is learned (10 min of prompt reads
// first), by what the learned rate is off over 30 min of late reads, as the
// late reads do not correct it. The rows are the tester's worst (round 10).
// Each fails if a buffer is timed earlier than its stated number before the
// catch-up, more than 11 ms late, or more than 11 ms from its capture from the
// second buffer after the catch-up on, or if a buffer's time steps back onto
// the one before by more than 1 ms: no wake word loses audio.
func TestMicStreamTimesALongLateReadOnUnevenStepsWithinItsLimits(t *testing.T) {
	if inOwnProcess(t) {
		return
	}
	const ms = time.Millisecond
	for _, c := range []struct {
		name      string
		step      int           // frames a step
		packet    time.Duration // VirtualCapture.Packet
		part      bool          // a status read 100 ms into buffer 6 (ShowCount)
		lateCount time.Duration // buffer 6's step counted this late (CountLate)
		ppm       float64
		late      time.Duration // the reads' lateness
		learn     time.Duration // the prompt reads before
		span      time.Duration // how long the reads come late
		early     time.Duration // the Limits' most a buffer is timed before its capture until the catch-up
	}{
		{"each frame, in 4 ms packets", 1, 4 * ms, false, 0, -2000, 200 * ms, 5 * time.Second, 10 * time.Minute, 247900 * time.Microsecond},
		{"each frame, one step counted 50 ms late", 1, 0, false, 50 * ms, -2000, 200 * ms, 5 * time.Second, 10 * time.Minute, 250200 * time.Microsecond},
		{"100 ms periods, one part shown", 160, 0, true, 0, -2000, 130 * ms, 5 * time.Second, 30 * time.Minute, 170700 * time.Microsecond},
		{"each frame, in 4 ms packets", 1, 4 * ms, false, 0, -20, 30 * ms, 10 * time.Minute, 30 * time.Minute, 19400 * time.Microsecond},
		{"each frame, one step counted 50 ms late", 1, 0, false, 50 * ms, -20, 30 * ms, 10 * time.Minute, 30 * time.Minute, 24500 * time.Microsecond},
		{"100 ms periods, one part shown", 160, 0, true, 0, 0, 200 * ms, 10 * time.Minute, 30 * time.Minute, 16000 * time.Microsecond},
	} {
		t.Run(fmt.Sprintf("%s, %+.0f ppm, reads %v late for %v after %v", c.name, c.ppm, c.late, c.span, c.learn), func(t *testing.T) {
			capture := stepCapture(clockRate*(1+c.ppm/1e6), c.step)
			capture.Packet = c.packet
			mic := clockMic(t, capture)
			happened := false
			w, _, caught := phaseLateWith(t, mic, capture, c.learn, c.span, c.late, func(k int) time.Duration {
				if k != 6 {
					return 0
				}
				switch {
				case c.lateCount > 0:
					capture.CountLate(capture.Taken()+clockFrames/2, c.lateCount)
				case c.part:
					capture.Advance(100 * ms)
					capture.ShowCount()
				}
				happened = true
				return 0
			})
			if !happened {
				t.Fatal("control: buffer 6's event did not come")
			}
			w.checkRange(0, caught+1, c.early, clockBound)
			w.checkRange(caught+1, len(w.offs), clockBound, clockBound)
			w.checkNoStepBack(1)
		})
	}
}

// TestMicStreamLearnsTheCaptureClocksRate measures how long the reads must
// keep up on a capture clock 20 or 100 ppm slow or fast, or 2000 ppm fast,
// before the Mic times a 30 min phase of reads 200 ms late within 11 ms, of
// 1, 2, 5, 10 and 20 min (the least that holds; it tries no longer one), and
// logs it, for the PR's Limits. It fails if at 100 ppm that takes longer
// than clockLearn.
func TestMicStreamLearnsTheCaptureClocksRate(t *testing.T) {
	if inOwnProcess(t) {
		return
	}
	for _, ppm := range []float64{-20, 0, 20, -100, 100, 2000} {
		t.Run(fmt.Sprintf("%+.0f ppm", ppm), func(t *testing.T) {
			learned := time.Duration(0)
			for _, learn := range []time.Duration{time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 20 * time.Minute} {
				t.Run(fmt.Sprint(learn), func(t *testing.T) {
					capture := audiotest.NewVirtualCapture(clockBase, clockRate*(1+ppm/1e6), clockFrames)
					mic := clockMic(t, capture)
					w, _, _ := learnedPhase(t, mic, capture, learn)
					e, l, _, _ := w.extremes(0, len(w.offs))
					held := -e <= clockBound && l <= clockBound
					t.Logf("held %v after %v: earliest %v before the capture, latest %v after; rate %.3f frames a second, want %.3f", held, learn, -e, l, audio.MicCaptureRate(mic), clockRate*(1+ppm/1e6))
					if held {
						learned = learn
					}
				})
				if learned > 0 {
					break
				}
			}
			if learned == 0 {
				t.Logf("at %+.0f ppm no phase stayed within %v after the reads kept up for up to 20 min", ppm, clockBound)
			} else {
				t.Logf("at %+.0f ppm the reads must keep up for %v before a phase stays within %v", ppm, learned, clockBound)
			}
			if math.Abs(ppm) == 100 && (learned == 0 || learned > clockLearn) {
				t.Errorf("at %+.0f ppm the Mic learned the rate in %v (0: not within 20 min), want at most %v", ppm, learned, clockLearn)
			}
		})
	}
}

// TestMicStreamKeepsTheRateAcrossAnOpen fails if, after a reopen of the same
// card (Open), the Mic does not time a 30 min phase of reads 200 ms late that
// begins at once within 11 ms on a capture clock 100 ppm fast, by the rate it
// learned before; or if, after the card behind the Mic changed to one 100 ppm
// slow (Reopen), it does not learn the new rate within clockLearned. Right
// after the change, the old rate holds until the bounds exclude it: the
// times stay within the looks' bounds.
func TestMicStreamKeepsTheRateAcrossAnOpen(t *testing.T) {
	capture := audiotest.NewVirtualCapture(clockBase, clockRate*(1+100e-6), clockFrames)
	mic := clockMic(t, capture)
	w := &clockWriter{t: t, capture: capture, n: buffersIn(clockLearn), hold: noHold}
	runClock(t, mic, w)
	learned := audio.MicCaptureRate(mic)
	t.Run("the same card, reopened", func(t *testing.T) {
		if err := mic.Open(); err != nil {
			t.Fatalf("Open: %v", err)
		}
		if got := audio.MicCaptureRate(mic); got != learned {
			t.Fatalf("the rate after the Open is %.3f, want the %.3f learned before", got, learned)
		}
		w, _, _ := learnedPhase(t, mic, capture, 0)
		w.check(0)
		w.checkNoStepBack(0)
	})
	t.Run("another card", func(t *testing.T) {
		capture.Rate = clockRate * (1 - 100e-6)
		if err := mic.Reopen(); err != nil {
			t.Fatalf("Reopen: %v", err)
		}
		w, _, caught := learnedPhase(t, mic, capture, 0)
		w.checkRange(0, caught+1, clockBound+clockLength-clockPhase, clockBound)
		w.checkRange(caught+1, len(w.offs), clockBound, clockBound)
		w.checkSteps()
		if err := mic.Reopen(); err != nil {
			t.Fatalf("Reopen: %v", err)
		}
		relearned, from, _ := learnedPhase(t, mic, capture, clockLearned)
		relearned.check(0)
		relearned.checkNoStepBack(from)
		t.Logf("rate %.3f frames a second, want %.3f", audio.MicCaptureRate(mic), capture.Rate)
	})
}

// TestMicStreamKeepsTheCountsLagAcrossAnOpen fails if, after a reopen of the
// same card (Open), the Mic does not time a 10 min phase of reads 200 ms late
// within 11 ms, when 30 s of prompt reads come before it, on 250 ms periods
// counted in 2 ms packets with the looks 10 to 10.3 ms apart, on capture
// clocks 100 ppm slow and fast, after 20 min of prompt reads before the Open.
// The rate learned the count's lag then (see
// TestMicStreamTimesASustainedLateReadByTheRateItLearned); with the lag
// learned again from none after the Open, the bounds of the first seconds
// narrowed the range past the true rate, and the phase ran 43.5 ms early
// (-100 ppm) and 39.4 ms late (+100 ppm).
func TestMicStreamKeepsTheCountsLagAcrossAnOpen(t *testing.T) {
	for _, ppm := range []float64{-100, 100} {
		t.Run(fmt.Sprintf("%+.0f ppm", ppm), func(t *testing.T) {
			capture := stepCapture(clockRate*(1+ppm/1e6), clockFrames)
			capture.Packet = 2 * time.Millisecond
			r := rand.New(rand.NewPCG(0, 16))
			capture.Delay = time.Duration(r.IntN(10000)) * time.Microsecond
			capture.Waits = func(int) time.Duration {
				return 10*time.Millisecond + time.Duration(r.IntN(300))*time.Microsecond
			}
			mic := stepMic(t, capture, clockFrames)
			learn := &clockWriter{t: t, capture: capture, n: buffersIn(clockLearned), hold: noHold}
			runClock(t, mic, learn)
			if err := mic.Open(); err != nil {
				t.Fatalf("Open: %v", err)
			}
			w, _, _ := phase(t, mic, capture, 30*time.Second, 10*time.Minute)
			w.check(0)
		})
	}
}

// TestMicStreamLearnsTheRateOnPeriodsCountedInPackets fails if the rate the
// Mic learned is more than 10 ppm off (the most a learned rate can be off,
// half of captureRateSpread) after the reads kept up for 10 min on a capture
// clock 20 ppm slow or fast, or 5 min on one 50 ppm slow or fast, on 250 ms
// periods counted in 2, 4 and 6 ms packets (2 ms at 50 ppm), with the looks
// 10 to 10.3 ms apart, in 12 streams each. On a slow clock the bounds that
// allow no rate are mostly a new lower bound, which the count showed late,
// against the upper bounds before it, so the lag must double when the range
// with every lower bound 8 ms earlier would allow a rate on that side too.
// Had that range taken the new lower bound only the lag earlier, the range
// started again at such bounds with no more lag, and the rate stayed near
// nominal: on 2 ms packets at 20 ppm slow, 7 of the 12 streams 19.9 to 21.6
// ppm off after 10 min (reviewer round 17, L4).
func TestMicStreamLearnsTheRateOnPeriodsCountedInPackets(t *testing.T) {
	if inOwnProcess(t) {
		return
	}
	const ms = time.Millisecond
	for _, c := range []struct {
		packet time.Duration
		ppm    float64
		learn  time.Duration
	}{
		{2 * ms, -20, 10 * time.Minute},
		{2 * ms, 20, 10 * time.Minute},
		{4 * ms, -20, 10 * time.Minute},
		{4 * ms, 20, 10 * time.Minute},
		{6 * ms, -20, 10 * time.Minute},
		{6 * ms, 20, 10 * time.Minute},
		{2 * ms, -50, 5 * time.Minute},
		{2 * ms, 50, 5 * time.Minute},
	} {
		for seed := uint64(0); seed < 12; seed++ {
			t.Run(fmt.Sprintf("%v packets, %+.0f ppm, %v, stream %d", c.packet, c.ppm, c.learn, seed), func(t *testing.T) {
				r := rand.New(rand.NewPCG(seed, 20))
				capture := stepCapture(clockRate*(1+c.ppm/1e6), clockFrames)
				capture.Packet = c.packet
				capture.Delay = time.Duration(r.IntN(10000)) * time.Microsecond
				capture.Waits = func(int) time.Duration {
					return 10*ms + time.Duration(r.IntN(300))*time.Microsecond
				}
				mic := stepMic(t, capture, clockFrames)
				runClock(t, mic, &clockWriter{t: t, capture: capture, n: buffersIn(c.learn), hold: noHold})
				if off := (audio.MicCaptureRate(mic)/capture.Rate - 1) * 1e6; math.Abs(off) > 10 {
					t.Errorf("after %v of prompt reads the rate is %+.1f ppm off, want within 10 ppm", c.learn, off)
				}
			})
		}
	}
}

// TestMicStreamKeepsTheRateThroughGapsAndLateCounts fails if gaps of 300 ms
// and counts 50, 100 or 200 ms late, each two minutes for an hour while the
// reads keep up, move the rate the Mic times buffers by more than 2 ppm from
// a capture clock 100 ppm fast, once it learned it, or ever more than 0.5%
// from the nominal rate; or if a buffer is timed outside the bound, but for
// the buffer after each gap (which waits for the next rise of the count to
// agree with the gap, and may be early by up to the gap).
func TestMicStreamKeepsTheRateThroughGapsAndLateCounts(t *testing.T) {
	if inOwnProcess(t) {
		return
	}
	const ppm = 100
	truth := clockRate * (1 + ppm/1e6)
	capture := audiotest.NewVirtualCapture(clockBase, truth, clockFrames)
	mic := clockMic(t, capture)
	every := buffersIn(2 * time.Minute)
	events := map[int]string{}
	worst, worstAt := 0.0, -1
	w := &clockWriter{t: t, capture: capture, n: buffersIn(time.Hour), hold: func(k int) time.Duration {
		rate := audio.MicCaptureRate(mic)
		if off := math.Abs(rate/clockRate - 1); off > 0.005 {
			t.Errorf("buffer %d: rate %.3f, %.4f%% from the nominal rate, want at most 0.5%%", k, rate, off*100)
		}
		if k >= buffersIn(clockLearn) {
			if off := math.Abs(rate/truth-1) * 1e6; off > worst {
				worst, worstAt = off, k
			}
		}
		if k == 0 || k%every != 0 {
			return 0
		}
		next := capture.Taken() + clockFrames // the next buffer's end
		switch (k / every) % 4 {
		case 0:
			capture.Drop(300 * time.Millisecond)
			events[k] = "a 300ms gap"
		case 1:
			capture.CountLate(next, 50*time.Millisecond)
			events[k] = "a count 50ms late"
		case 2:
			capture.CountLate(next, 100*time.Millisecond)
			events[k] = "a count 100ms late"
		case 3:
			capture.CountLate(next, 200*time.Millisecond)
			events[k] = "a count 200ms late"
		}
		return 0
	}}
	runClock(t, mic, w)
	for k := range w.offs {
		if off := w.offs[k]; off < -clockBound || off > clockBound {
			if event, ok := events[k-1]; ok && event == "a 300ms gap" && off >= -300*time.Millisecond-clockStep && off <= clockBound {
				continue
			}
			t.Errorf("buffer %d timed %v after its capture, want within %v", k, off, clockBound)
		}
	}
	w.checkNoStepBack(buffersIn(clockLearn))
	if worst > 2 {
		t.Errorf("rate %.2f ppm from the capture clock's at buffer %d, want at most 2 ppm", worst, worstAt)
	}
	t.Logf("%d gaps and late counts; the rate at most %.3f ppm from the capture clock's once learned", len(events), worst)
}

// TestMicStreamKeepsTheRateThroughACountLateInABacklog fails if one period
// counted 200 ms late while the reads come 100 ms late (400 buffers, after
// the reads kept up for clockLearned, on a capture clock as fast as the
// system's or 100 ppm fast) moves the rate the Mic times buffers by more
// than 2 ppm from the rate at the start of the backlog, or a buffer's time
// more than a look (10 ms) and 1 ms from its capture. The look before the
// late count seems to bound the period's capture later than it came. Taken
// at once, that bound timed the buffers late by up to the count's lateness
// until the catch-up (190 ms; the reviewer's end-to-end probe, with the gate
// written before the hold, lost 90 ms after the wake word); taken into the
// rate as well, it moved the rate to the 0.5% clamp, and the buffers ran
// early to the edge of the looks (150 ms) by the end of the backlog.
func TestMicStreamKeepsTheRateThroughACountLateInABacklog(t *testing.T) {
	if inOwnProcess(t) {
		return
	}
	const late, buffers = 200 * time.Millisecond, 400
	from := buffersIn(clockLearned)
	event := from + 50
	for _, ppm := range []float64{0, 100} {
		t.Run(fmt.Sprintf("%+.0f ppm", ppm), func(t *testing.T) {
			truth := clockRate * (1 + ppm/1e6)
			capture := audiotest.NewVirtualCapture(clockBase, truth, clockFrames)
			mic := clockMic(t, capture)
			backlog := lateRead(capture, from, from+buffers, func(int) time.Duration { return 100 * time.Millisecond })
			worst, worstAt, learned := 0.0, -1, 0.0
			w := &clockWriter{t: t, capture: capture, n: from + buffers + 100, hold: func(k int) time.Duration {
				if k == from {
					learned = audio.MicCaptureRate(mic)
				}
				if k >= from {
					if off := math.Abs(audio.MicCaptureRate(mic)/learned-1) * 1e6; off > worst {
						worst, worstAt = off, k
					}
				}
				if k == event {
					capture.CountLate(capture.Taken()+clockFrames, late)
				}
				return backlog(k)
			}}
			runClock(t, mic, w)
			w.checkReadLate(from+10, 100*time.Millisecond)
			w.checkRange(0, len(w.offs), clockBound, clockBound)
			w.checkSteps()
			if worst > 2 {
				t.Errorf("rate %.2f ppm from the rate at the backlog's start at buffer %d, want at most 2 ppm", worst, worstAt)
			}
			t.Logf("the rate %.3f ppm from the capture clock's at the backlog's start, and at most %.3f ppm from that from the backlog on", math.Abs(learned/truth-1)*1e6, worst)
		})
	}
}

// TestMicStreamKeepsTheRateThroughTwoPeriodsCountedLateInARow fails if two
// periods in a row counted 50, 100 or 200 ms late while the reads keep up
// (after they kept up for clockLearned, on a capture clock 100 ppm slow, as
// fast as the system's or 100 ppm fast) move the rate the Mic times buffers
// by more than 2 ppm, or if a phase of reads clockPhase late for 10 min that
// begins 20 buffers later times a buffer more than a look (10 ms) and 1 ms
// from its capture. The second late rise agrees with the first, so the time
// takes it as a step in the capture; the rate must not learn from it (the
// rate does not learn from a jump). Learned from, those bounds put the rate
// 2,500 to 3,000 ppm off, and the phase ran early to the edge of the looks
// (50 ms).
func TestMicStreamKeepsTheRateThroughTwoPeriodsCountedLateInARow(t *testing.T) {
	if inOwnProcess(t) {
		return
	}
	for _, ppm := range []float64{-100, 0, 100} {
		for _, late := range []time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond} {
			t.Run(fmt.Sprintf("%+.0f ppm, counted %v late", ppm, late), func(t *testing.T) {
				capture := audiotest.NewVirtualCapture(clockBase, clockRate*(1+ppm/1e6), clockFrames)
				mic := clockMic(t, capture)
				event := buffersIn(clockLearned) - 20
				var before, moved float64
				w, from, caught := phaseLateWith(t, mic, capture, clockLearned, 10*time.Minute, clockPhase, func(k int) time.Duration {
					switch k {
					case event - 1:
						before = audio.MicCaptureRate(mic)
					case event, event + 1:
						capture.CountLate(capture.Taken()+clockFrames, late)
					case event + 10:
						moved = math.Abs(audio.MicCaptureRate(mic)/before-1) * 1e6
					}
					return 0
				})
				if moved > 2 {
					t.Errorf("the rate moved %.2f ppm over the two late counts, want at most 2 ppm", moved)
				}
				early, lateBy := time.Duration(0), time.Duration(0)
				for _, off := range w.offs[event:from] {
					early, lateBy = min(early, off), max(lateBy, off)
				}
				t.Logf("the rate moved %.3f ppm over the two late counts; the buffers from them to the phase from %v to %v off their capture", moved, early, lateBy)
				w.checkRange(from, caught, clockBound, clockBound)
			})
		}
	}
}

// TestMicStreamTimesACountLateAtTheStartInABacklog fails if, when the
// stream counts its first period 200 ms late and the reads then come 100 ms
// late for 400 buffers, a buffer is timed more than a look (10 ms) and 1 ms
// from its capture, or less than a buffer's length less 1 ms after the
// buffer before, even at its read. The start call returns at once, so it
// explains no jump of the time: the late count waits for the next rise, which
// does not agree. Moved at once, as a late start would be, it timed the first
// buffer 190 ms late and the buffers after it late until the catch-up.
func TestMicStreamTimesACountLateAtTheStartInABacklog(t *testing.T) {
	const late, from, buffers = 200 * time.Millisecond, 1, 400
	capture := audiotest.NewVirtualCapture(clockBase, clockRate, clockFrames)
	mic := clockMic(t, capture)
	capture.CountLate(clockFrames, late)
	backlog := lateRead(capture, from, from+buffers, func(int) time.Duration { return 100 * time.Millisecond })
	w := &clockWriter{t: t, capture: capture, n: from + buffers + 100, hold: backlog}
	runClock(t, mic, w)
	w.checkReadLate(10, 100*time.Millisecond)
	w.checkRange(0, len(w.offs), clockBound, clockBound)
	w.checkNoStepBack(0)
}

// TestMicStreamTimesAPeriodCountedLateAmongTheFirstReads fails if, when the
// stream counts its first, second or third period 50, 100 or 200 ms late
// and the Mic first reads 0, 100, 200 or 700 ms after the start (each of its
// first 8 writes held a quarter of that), a buffer is timed more than a look
// (10 ms) and 1 ms from its capture, or less than a buffer's length less
// 1 ms after the buffer before, even at its read; on 100, 250 and 375 ms
// periods (the tester's probe). A late count among the first rises since the
// start that moved the time at once timed buffer 0 late by the lateness less
// a look, and buffer 1, at its read, as much before its length after it: the
// replay lost that much of a wake word in buffer 1.
func TestMicStreamTimesAPeriodCountedLateAmongTheFirstReads(t *testing.T) {
	for _, step := range []int{framesIn(100 * time.Millisecond), clockFrames, framesIn(375 * time.Millisecond)} {
		for _, period := range []int{1, 2, 3} {
			for _, late := range []time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond} {
				for _, first := range []time.Duration{0, 100 * time.Millisecond, 200 * time.Millisecond, 700 * time.Millisecond} {
					t.Run(fmt.Sprintf("%v periods, period %d counted %v late, first read %v after the start", time.Duration(step)*time.Second/clockRate, period, late, first), func(t *testing.T) {
						capture := audiotest.NewVirtualCapture(clockBase, clockRate, step)
						mic := clockMic(t, capture)
						capture.CountLate((period-1)*step+1, late)
						capture.Advance(first)
						w := &clockWriter{t: t, capture: capture, n: 40, hold: func(k int) time.Duration {
							if k < 8 {
								return first / 4
							}
							return 0
						}}
						runClock(t, mic, w)
						w.checkRange(0, len(w.offs), clockBound, clockBound)
						w.checkNoStepBack(0)
					})
				}
			}
		}
	}
}

// TestMicStreamTimesEachFrameAfterASlowStartCallAndALateCount fails if, on a
// stream that counts each frame, when the card begins capturing 5 ms after a
// start call of 100 ms returned and the stream counts its first or second
// 100 ms 50 or 100 ms late, with the first read 0, 100, 200, 350 or 700 ms
// after the start, a buffer is timed more than the start's delay (105 ms)
// and 1 ms early or 11 ms late, or one from the third on more than a look
// (10 ms) and 1 ms from its capture, or less than a buffer's length less
// 1 ms after the one before (the tester's probe). A rise of two steps or
// more ends its first step no later than the count it shows: with the
// bound from the longest step alone, the third buffer was timed 55 or
// 105 ms early when the second 100 ms was counted 50 or 100 ms late and the
// first read came 0 or 100 ms after the start.
func TestMicStreamTimesEachFrameAfterASlowStartCallAndALateCount(t *testing.T) {
	const delay, takes = 5 * time.Millisecond, 100 * time.Millisecond
	for _, period := range []int{1, 2} {
		for _, late := range []time.Duration{50 * time.Millisecond, 100 * time.Millisecond} {
			for _, first := range []time.Duration{0, 100 * time.Millisecond, 200 * time.Millisecond, 350 * time.Millisecond, 700 * time.Millisecond} {
				t.Run(fmt.Sprintf("100 ms span %d counted %v late, first read %v after the start", period, late, first), func(t *testing.T) {
					capture := audiotest.NewVirtualCapture(clockBase, clockRate, 1)
					capture.Delay, capture.StartTakes = delay, takes
					mic := clockMic(t, capture)
					capture.CountLate((period-1)*framesIn(100*time.Millisecond)+1, late)
					capture.Advance(first)
					w := &clockWriter{t: t, capture: capture, n: 40, hold: noHold}
					runClock(t, mic, w)
					if got := capture.Captured(1).Sub(clockBase); got < delay+takes || got > delay+takes+time.Millisecond {
						t.Fatalf("control: the first frame captured %v after the start, want %v", got, delay+takes)
					}
					w.checkRange(0, 2, delay+takes+clockStep, clockBound)
					w.checkRange(2, len(w.offs), clockBound, clockBound)
					w.checkNoStepBack(0)
				})
			}
		}
	}
}

// TestMicStreamTimesACountLateWhenTheReadsNeverKeptUp fails if, when the
// reads come 100 ms late from the first buffer after the start for 400
// buffers, so that no look comes within a look of a period's end, a period
// counted 200 ms late in the middle of them moves a buffer's time more than
// a look (10 ms) and 1 ms from its capture; after a start call that returns
// at once, or one that takes 200 ms while the capture began as it began,
// which would explain the late count's jump at the start (about 190 ms: the
// Mic looks every 10 ms while it waits for the late period); with the first
// look 0, 350 or 600 ms after the start. Such reads never pin the time to a lower bound, so a start
// exemption keyed on that alone stayed open, and the late count moved the
// times late by up to its lateness until the catch-up, as the loopback's
// reads (one blocking read apart) would. A first look at the start reads
// buffer 0 as soon as the stream counts it, which pins the time, so only the
// later first looks guard the exemption's end. (A count 100 ms late, as late
// as the reads, shows at the read that would see it on time, and moves
// nothing; after a start call of 100 ms, a count 200 ms late jumps further
// than the start explains, and waits whatever the rises since the start.)
func TestMicStreamTimesACountLateWhenTheReadsNeverKeptUp(t *testing.T) {
	const buffers = 400
	for _, c := range []struct {
		late, takes time.Duration
	}{{200 * time.Millisecond, 0}, {200 * time.Millisecond, 200 * time.Millisecond}} {
		for _, first := range []time.Duration{0, 350 * time.Millisecond, 600 * time.Millisecond} {
			t.Run(fmt.Sprintf("a count %v late, a start call of %v, the first look %v after it", c.late, c.takes, first), func(t *testing.T) {
				capture := audiotest.NewVirtualCapture(clockBase, clockRate, clockFrames)
				capture.StartTakes, capture.Delay = c.takes, -c.takes
				mic := clockMic(t, capture)
				capture.Advance(first)
				backlog := lateRead(capture, 0, buffers, func(int) time.Duration { return 100 * time.Millisecond })
				w := &clockWriter{t: t, capture: capture, n: buffers + 100, hold: func(k int) time.Duration {
					if k == buffers/2 {
						capture.CountLate(capture.Taken()+clockFrames, c.late)
					}
					return backlog(k)
				}}
				runClock(t, mic, w)
				if got := capture.Captured(1).Sub(clockBase); got > time.Millisecond {
					t.Fatalf("control: the first frame captured %v after the start, want at it", got)
				}
				if started, looked := capture.Started(); looked.Sub(started) != c.takes+first {
					t.Fatalf("control: the first look came %v after the start, want %v", looked.Sub(started), c.takes+first)
				}
				w.checkReadLate(10, 100*time.Millisecond)
				w.checkRange(0, len(w.offs), clockBound, clockBound)
				w.checkSteps()
			})
		}
	}
}

// TestMicStreamTimesAPeriodCountedLateByTheOthers fails if, when the stream
// counts one period 50, 100 or 200 ms late, once, while the reads keep up, a
// buffer is timed more than a look (10 ms) and 1 ms from its capture, or less
// than a buffer's length less 1 ms after the buffer before (row (h)), on
// periods of 100, 250 or 375 ms, or of 250 ms that end a frame apart
// (unevenStep). The late count makes the look before it seem to bound the
// period's capture later than it came; taken at once, that bound times the
// buffer late by up to the lateness, and the step holds the buffers after it
// late.
func TestMicStreamTimesAPeriodCountedLateByTheOthers(t *testing.T) {
	const at = 100
	for _, c := range []struct {
		name string
		step int
	}{{"100 ms periods", framesIn(100 * time.Millisecond)}, {"250 ms periods", clockFrames}, {"375 ms periods", framesIn(375 * time.Millisecond)}, {"250 ms periods a frame apart", unevenStep}} {
		for _, late := range []time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond} {
			t.Run(fmt.Sprintf("%s, a period counted %v late", c.name, late), func(t *testing.T) {
				capture := stepCapture(clockRate, c.step)
				mic := stepMic(t, capture, c.step)
				period := c.step
				if period == unevenStep {
					period = clockFrames
				}
				var counted int // the frames counted with the late period
				w := &clockWriter{t: t, capture: capture, n: 200, hold: func(k int) time.Duration {
					if k == at {
						counted = capture.CountLate(capture.Taken()+clockFrames, late)
					}
					return 0
				}}
				runClock(t, mic, w)
				// The schedule: the Mic read the first buffer that needed the
				// late period late.
				lateBuffer := at + 1
				for w.ends[lateBuffer] <= counted-period {
					lateBuffer++
				}
				if got := w.readLate(lateBuffer); got < late-clockStep {
					t.Fatalf("control: buffer %d read %v after its capture, want at least %v", lateBuffer, got, late)
				}
				w.check(0)
				w.checkNoStepBack(0)
			})
		}
	}
}

// showCountAt is a capture stream that shows its count once (ShowCount, as
// a read of its /proc status does on Linux) at the Mic's first look from at
// on, just before the look: a status read between two looks.
type showCountAt struct {
	audio.InputStream
	capture *audiotest.VirtualCapture
	at      time.Time
	shown   int // the count shown; 0 before
}

func (s *showCountAt) AvailableToRead() (int, error) {
	if s.shown == 0 && !s.capture.Now().Before(s.at) {
		s.shown = s.capture.ShowCount()
	}
	return s.InputStream.AvailableToRead()
}

// statusReads is a capture stream whose status another program reads, as
// accept-voice.sh's capture_state reads each capture substream's /proc status
// (a read makes the stream count every frame it has captured: ShowCount):
// every first until switchAt, then every then, or none when it is 0. Each
// read shows the count at its own time, which the Mic sees at its next look.
type statusReads struct {
	audio.InputStream
	capture        *audiotest.VirtualCapture
	first, then    time.Duration
	next, switchAt time.Time
}

func (s *statusReads) AvailableToRead() (int, error) {
	now := s.capture.Now()
	for {
		every := s.first
		if !s.next.Before(s.switchAt) {
			every = s.then
		}
		if every <= 0 || now.Before(s.next) {
			break
		}
		s.capture.ShowCountAt(s.next)
		s.next = s.next.Add(every)
	}
	return s.InputStream.AvailableToRead()
}

// TestMicStreamTimesBuffersAfterStatusReadsStopAsTheReadsFallBehind fails if
// a buffer is timed more than a look (10 ms) and 1 ms from its capture, or
// less than a buffer's length less 1 ms after the buffer before, even at its
// read, when another program reads the stream's status from the start until
// buffer 100's capture and the Mic's reads come 100 or 200 ms late for 400
// buffers from buffer 100 or 200; on 250 ms periods with status reads every
// 10 or 100 ms, then none, every 500 ms or every 100 ms (the reviewer's rows,
// and none at all: the control), and on 100 and 250 ms periods every 10, 20,
// 50, 100 or 170 ms, then none (the tester's search). With the reads 20 ms
// late, between one and two looks, on 250 ms periods with status reads every
// 10 ms, then none (the reviewer's), a buffer may step back by up to a look
// and 1 ms at the catch-up, but no more. Each status read shows part of a
// period, so the longest single step seen between close looks is a
// part; when the reads stop as the Mic falls behind, the Mic sees no whole
// period rise between two close looks until it catches up, and the bounds
// from that part put each buffer in the backlog late by up to the reads'
// lateness: 398 buffers 190 ms late, then a step back of 190 ms at the
// catch-up, which a wake word in the overlap loses.
func TestMicStreamTimesBuffersAfterStatusReadsStopAsTheReadsFallBehind(t *testing.T) {
	type row struct {
		period, first, then, late time.Duration
		from                      int
	}
	var rows []row
	for _, s := range []struct{ first, then time.Duration }{{0, 0}, {10 * time.Millisecond, 0}, {10 * time.Millisecond, 500 * time.Millisecond}, {100 * time.Millisecond, 0}, {100 * time.Millisecond, 100 * time.Millisecond}} {
		for _, from := range []int{100, 200} {
			for _, late := range []time.Duration{200 * time.Millisecond, 100 * time.Millisecond} {
				rows = append(rows, row{250 * time.Millisecond, s.first, s.then, late, from})
			}
		}
	}
	for _, period := range []time.Duration{100 * time.Millisecond, 250 * time.Millisecond} {
		for _, first := range []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 50 * time.Millisecond, 100 * time.Millisecond, 170 * time.Millisecond} {
			if period == 250*time.Millisecond && (first == 10*time.Millisecond || first == 100*time.Millisecond) {
				continue // a row above
			}
			rows = append(rows, row{period, first, 0, 200 * time.Millisecond, 100})
		}
	}
	rows = append(rows, row{250 * time.Millisecond, 10 * time.Millisecond, 0, 20 * time.Millisecond, 100})
	for _, r := range rows {
		t.Run(fmt.Sprintf("%v periods, status reads every %v to buffer 100, then every %v, reads %v late from buffer %d", r.period, r.first, r.then, r.late, r.from), func(t *testing.T) {
			capture := stepCapture(clockRate, framesIn(r.period))
			status := &statusReads{InputStream: capture, capture: capture, first: r.first, then: r.then}
			status.next = capture.Now().Add(r.first)
			status.switchAt = capture.Captured(100 * clockFrames)
			mic := startClockMic(t, capture, status)
			w := &clockWriter{t: t, capture: capture, n: r.from + 500, hold: lateRead(capture, r.from, r.from+400, func(int) time.Duration { return r.late })}
			runClock(t, mic, w)
			w.checkRange(0, len(w.offs), clockBound, clockBound)
			if r.late >= 100*time.Millisecond {
				w.checkNoStepBack(0)
				return
			}
			// Reads between one and two looks late: a bound from the longest
			// single step may hold a time up to a look late, and the catch-up
			// steps back onto it by as much.
			w.checkStepBackWithin(clockBound)
		})
	}
}

// TestMicStreamTimesBuffersAfterPhasedStatusReadsStopOnAFastClock fails if a
// buffer is timed more than a look (10 ms) and 1 ms from its capture, or one
// timed at its read steps back onto the one before by more than that, when
// another program reads the stream's status once or twice a period, at a fixed
// time after the start, for 5 s or 60 s, and stops as the Mic's reads fall
// behind for 400 or 100 buffers, with no prompt read after it. The tester's
// round-9 search: 50 or 100 ppm fast, the reads 200 ms behind for 400 buffers,
// 100 ms periods with status reads every 100 or 50 ms and 250 ms periods every
// 250 or 125 ms. Its round-10 search, with the reads a little less than 200 ms
// behind: 100 ppm slow, 100 ms periods with status reads every 100 ms from 13
// ms after the start and the reads 145 or 195 ms behind (26 and 39 ms lost
// when the rate learned from a false bound); and 20 or 100 ppm fast, the
// phases and lateness where each schedule lost the most when a false bound
// only moved the time later by up to a look (up to 26 ms). A status read shows
// the count at its own time, up to a look before the Mic sees it, so the
// longest single step seen between close looks can be shorter than a period,
// and a bound from it between two looks further apart can hold a period's end
// later than it was. On a stream that counts in steps, whose count rose
// between two close looks by more than the time between them, such a bound
// falls back to the count the look shows if it moves the time later at all,
// and the rate does not learn from it: it would drift toward the 0.5% edge,
// and the times late with it for as long as the reads stay late (72 ms on the
// tester's card). In 60 s the rate is not learned yet (at 100 ppm it takes 2
// min of prompt reads), so the times may also drift by the clock's error over
// the late reads (the Limits): up to 10 ms at 100 ppm over 100 s, late on a
// fast clock and early on a slow one, which each row allows.
func TestMicStreamTimesBuffersAfterPhasedStatusReadsStopOnAFastClock(t *testing.T) {
	const ms = time.Millisecond
	for _, c := range []struct {
		period, every time.Duration
		ppms          []float64
		phases        []time.Duration
		late          time.Duration // the reads' lateness
		run           int           // the buffers read late
		packet        time.Duration // VirtualCapture.Packet
	}{
		{100 * ms, 100 * ms, []float64{50, 100}, []time.Duration{1 * ms, 3 * ms, 5 * ms, 7 * ms, 40 * ms, 80 * ms}, 200 * ms, 400, 0},
		{100 * ms, 50 * ms, []float64{100}, []time.Duration{3 * ms, 7 * ms, 30 * ms}, 200 * ms, 400, 0},
		{250 * ms, 250 * ms, []float64{100}, []time.Duration{5 * ms, 100 * ms, 171 * ms, 200 * ms, 245 * ms}, 200 * ms, 400, 0},
		{250 * ms, 125 * ms, []float64{100}, []time.Duration{5 * ms, 100 * ms, 181 * ms}, 200 * ms, 400, 0},
		{100 * ms, 100 * ms, []float64{-100}, []time.Duration{13 * ms}, 145 * ms, 400, 0},
		{100 * ms, 100 * ms, []float64{-100}, []time.Duration{13 * ms}, 195 * ms, 400, 0},
		{100 * ms, 100 * ms, []float64{100}, []time.Duration{73 * ms}, 145 * ms, 400, 0},
		{100 * ms, 50 * ms, []float64{100}, []time.Duration{73 * ms}, 145 * ms, 400, 0},
		{100 * ms, 100 * ms, []float64{20}, []time.Duration{57 * ms}, 120 * ms, 400, 0},
		{250 * ms, 250 * ms, []float64{20}, []time.Duration{61 * ms}, 200 * ms, 400, 0},
		{100 * ms, 100 * ms, []float64{100}, []time.Duration{45 * ms}, 120 * ms, 100, 0},
		{100 * ms, 50 * ms, []float64{100}, []time.Duration{53 * ms}, 120 * ms, 100, 0},
		{250 * ms, 250 * ms, []float64{100}, []time.Duration{181 * ms}, 200 * ms, 100, 0},
		{250 * ms, 125 * ms, []float64{100}, []time.Duration{191 * ms}, 200 * ms, 100, 0},
		{100 * ms, 100 * ms, []float64{20, 50, 100}, []time.Duration{1 * ms, 3 * ms, 5 * ms}, 200 * ms, 400, ms},
		{100 * ms, 100 * ms, []float64{50, 100}, []time.Duration{1 * ms, 3 * ms, 5 * ms}, 200 * ms, 100, ms},
	} {
		for _, ppm := range c.ppms {
			for _, phase := range c.phases {
				for _, from := range []int{20, 240} { // 5 s or 60 s of status reads
					name := fmt.Sprintf("%v periods, %+.0f ppm, status reads every %v from %v after the start for %v, reads %v late for %d buffers", c.period, ppm, c.every, phase, time.Duration(from)*clockLength, c.late, c.run)
					if c.packet > 0 {
						name += fmt.Sprintf(", counted in %v packets", c.packet)
					}
					t.Run(name, func(t *testing.T) {
						capture := stepCapture(clockRate*(1+ppm/1e6), framesIn(c.period))
						capture.Packet = c.packet
						status := &statusReads{InputStream: capture, capture: capture, first: c.every}
						status.next = capture.Now().Add(phase)
						status.switchAt = capture.Captured(from * clockFrames)
						mic := startClockMic(t, capture, status)
						w := &clockWriter{t: t, capture: capture, n: from + c.run + 100, hold: lateRead(capture, from, from+c.run, func(int) time.Duration { return c.late })}
						runClock(t, mic, w)
						early, late := clockBound, clockBound
						if drift := time.Duration(math.Abs(ppm) / 1e6 * float64(time.Duration(c.run)*clockLength)); ppm > 0 {
							late += drift
						} else {
							early += drift
						}
						w.checkRange(0, len(w.offs), early, late)
						w.checkStepsAtRead(late)
					})
				}
			}
		}
	}
}

// TestMicStreamTimesBuffersAfterAPartialCount fails if, when a status read
// makes the stream count part of a period once, a buffer is timed more than
// a look (10 ms) and 1 ms from its capture, or less than a buffer's length
// less 1 ms after the buffer before, even at its read, from the late reads on
// once the rate is learned, or less than its length less a look and 1 ms
// before (a clock 100 ppm off steps the times back by a few ms as the rate
// moves, without a partial count); on 100, 250 or 375 ms periods, or 250 ms
// periods a frame apart (unevenStep), on a capture clock as fast as the
// system's or 100 ppm slow or fast. The status read comes 20, 60, 125, 180
// or 240 ms after buffer 119's capture, 30 s in, with the reads 200 ms late
// for buffers 1200 to 1299; or 60 or 170 ms after the start, with the first
// look then or 730 ms after the start (part of a period on each stream), and
// the reads 200 ms late for buffers 1 to 100, 3 to 102 or 1200 to 1299 (the
// tester's probes). The part of a period is one step of the count and the
// least rise since the start. Bounded by the count before and the steps seen
// since that least rise, each later period's rise, two steps or more by it,
// bounded only the count before plus the part, and the Mic timed the buffers
// at the catch-up up to 140 ms late (finding C); kept from rises of one step
// alone, the longest single step stayed the part when it came before the
// first whole rise between two close looks, and the buffers came up to 57 ms
// late; taken from the first rises between two close looks, it was the part
// or the rest of its period when the reads came late before a whole period
// rose between two, and the buffers came up to 182 ms late.
func TestMicStreamTimesBuffersAfterAPartialCount(t *testing.T) {
	if inOwnProcess(t) {
		return
	}
	type partial struct {
		name     string
		after    int           // the buffer whose capture the status read comes after
		shown    time.Duration // how long after it
		first    time.Duration // when the Mic first looks, after the start
		from, to int           // the buffers read late
	}
	var partials []partial
	for _, shown := range []time.Duration{20 * time.Millisecond, 60 * time.Millisecond, 125 * time.Millisecond, 180 * time.Millisecond, 240 * time.Millisecond} {
		partials = append(partials, partial{fmt.Sprintf("part of a period shown %v after buffer 119, reads late from buffer 1200", shown), 120, shown, 0, 1200, 1300})
	}
	for _, shown := range []time.Duration{60 * time.Millisecond, 170 * time.Millisecond} {
		for _, first := range []time.Duration{0, 730 * time.Millisecond} {
			for _, from := range []int{1, 3, 1200} {
				partials = append(partials, partial{fmt.Sprintf("part of a period shown %v after the start, the first look %v after it, reads late from buffer %d", shown, first, from), 0, shown, first, from, from + 100})
			}
		}
	}
	for _, c := range []struct {
		name string
		step int
	}{{"100 ms periods", framesIn(100 * time.Millisecond)}, {"250 ms periods", clockFrames}, {"375 ms periods", framesIn(375 * time.Millisecond)}, {"250 ms periods a frame apart", unevenStep}} {
		period := c.step
		if period == unevenStep {
			period = clockFrames
		}
		for _, ppm := range []float64{0, 100, -100} {
			for _, p := range partials {
				if p.first > 0 && p.from == 1 && period < clockFrames {
					// The reads come late from the first look on, and a
					// period ends before the look after the late read: the
					// Mic never sees the part.
					continue
				}
				t.Run(fmt.Sprintf("%s, %+.0f ppm, %s", c.name, ppm, p.name), func(t *testing.T) {
					capture := stepCapture(clockRate*(1+ppm/1e6), c.step)
					var stream audio.InputStream = capture
					if c.step == unevenStep {
						stream = &unevenCount{capture}
					}
					shower := &showCountAt{InputStream: stream, capture: capture}
					mic := startClockMic(t, capture, shower)
					shower.at = capture.Captured(p.after * clockFrames).Add(p.shown)
					capture.Advance(p.first)
					late := lateRead(capture, p.from, p.to, func(int) time.Duration { return clockPhase })
					w := &clockWriter{t: t, capture: capture, n: p.to + 20, hold: late}
					runClock(t, mic, w)
					if r := shower.shown % period; shower.shown == 0 || r == 0 || r == 1 {
						t.Fatalf("control: the status read showed %d frames, want part of a period", shower.shown)
					}
					if least := audio.MicCaptureLeastRise(mic); least >= period {
						t.Fatalf("control: the least rise of the count was %d frames, want less than a period (%d): the Mic never saw the part", least, period)
					}
					// The schedule: the first buffer read late that ends at a
					// period's end was read the lateness after its capture.
					lateBuffer := p.from + 1
					for (lateBuffer+1)*clockFrames%period != 0 {
						lateBuffer++
					}
					w.checkReadLate(lateBuffer, clockPhase)
					w.checkRange(0, len(w.offs), clockBound, clockBound)
					if learned := buffersIn(clockLearn); p.from >= learned {
						w.checkNoStepBack(p.from)
					} else {
						w.checkStepBackWithin(clockBound)
					}
				})
			}
		}
	}
}

// TestMicStreamJournalsWhenTheCountShowedTheCaptureAfterEachStart fails if
// the Mic does not write one journal line for each start of its stream (Start
// and Open), after 10 s of capture, that gives how long the start call took
// (20 ms here), bounds the delay from the start to the capture (30 ms here:
// the card begins 10 ms after the call returns) and gives the frames the
// stream counts at a time: the numbers the stamps rest on, which only the
// unit's own card shows.
func TestMicStreamJournalsWhenTheCountShowedTheCaptureAfterEachStart(t *testing.T) {
	logged := logtest.Capture(t)
	capture := audiotest.NewVirtualCapture(clockBase, clockRate, clockFrames)
	capture.StartTakes, capture.Delay = 20*time.Millisecond, 10*time.Millisecond
	mic := clockMic(t, capture)
	w := &clockWriter{t: t, capture: capture, n: 50, hold: noHold}
	runClock(t, mic, w)
	if err := mic.Open(); err != nil {
		t.Fatalf("Open: %v", err)
	}
	runClock(t, mic, &clockWriter{t: t, capture: capture, n: 50, hold: noHold})
	var lines []logtest.Record
	for _, r := range logged.At(slog.LevelInfo) {
		if strings.HasPrefix(r.Message, "microphone capture after its start") {
			lines = append(lines, r)
		}
	}
	if len(lines) != 2 {
		t.Fatalf("%d journal lines on the capture after a start, want 2, one for Start and one for Open: %+v", len(lines), logged.Records())
	}
	for i, line := range lines {
		after, _ := line.Attrs["shown_after_ms"].(float64)
		by, _ := line.Attrs["shown_by_ms"].(float64)
		step, _ := line.Attrs["least_rise_frames"].(float64)
		call, _ := line.Attrs["start_call_ms"].(float64)
		if after > 30 || by < 30 || by-after > 10 || step != clockFrames || call != 20 {
			t.Errorf("line %d: %+v, want the 20 ms start call in start_call_ms, the 30 ms start delay between shown_after_ms and shown_by_ms, a look apart at most, and a least rise of %d frames", i, line.Attrs, clockFrames)
		}
	}
}

// TestMicStreamJournalsTheStreamsLeastAndLongestStep fails if the journal line
// on the capture after a start does not give the least rise of the count, the
// longest between two looks no more than two looks apart, and whether its
// steps are uneven (it counts in steps that differ by more than 1 ms). 250 ms
// periods rise by 400 frames each, even. A status read 100 ms into buffer 6
// makes one period count in two parts, so the least rise is a part (100 to 110
// ms, a look later at most) and the longest a whole period: uneven. A stream
// that counts each frame rises by what it captured between two looks, not in
// steps, so its steps are not uneven whatever they are. On a stream whose
// steps are uneven the times can run early through a long late read (the
// PR's Limits); the check after the release reads these fields on the unit.
func TestMicStreamJournalsTheStreamsLeastAndLongestStep(t *testing.T) {
	for _, c := range []struct {
		name        string
		step        int
		part        bool
		least, most int // the least rise's range
		longest     int // 0 for any
		uneven      bool
	}{
		{"250 ms periods", clockFrames, false, clockFrames, clockFrames, clockFrames, false},
		{"250 ms periods, a part shown 100 ms into buffer 6", clockFrames, true, 160, 176, clockFrames, true},
		{"each frame", 1, false, 1, clockFrames, 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			logged := logtest.Capture(t)
			capture := stepCapture(clockRate, c.step)
			mic := clockMic(t, capture)
			shown := false
			runClock(t, mic, &clockWriter{t: t, capture: capture, n: 50, hold: func(k int) time.Duration {
				if k == 6 && c.part {
					capture.Advance(100 * time.Millisecond)
					capture.ShowCount()
					shown = true
				}
				return 0
			}})
			if c.part && !shown {
				t.Fatal("control: no status read came")
			}
			var lines []logtest.Record
			for _, r := range logged.At(slog.LevelInfo) {
				if strings.HasPrefix(r.Message, "microphone capture after its start") {
					lines = append(lines, r)
				}
			}
			if len(lines) != 1 {
				t.Fatalf("%d journal lines on the capture after the start, want 1: %+v", len(lines), logged.Records())
			}
			least, _ := lines[0].Attrs["least_rise_frames"].(float64)
			longest, _ := lines[0].Attrs["longest_rise_frames"].(float64)
			uneven, ok := lines[0].Attrs["uneven_steps"].(bool)
			if !ok || least < float64(c.least) || least > float64(c.most) || c.longest > 0 && longest != float64(c.longest) || uneven != c.uneven {
				t.Errorf("%+v, want a least rise of %d to %d frames, a longest of %d (0 for any), uneven_steps %v", lines[0].Attrs, c.least, c.most, c.longest, c.uneven)
			}
		})
	}
}

// TestMicStreamJournalsTheLossBeforeTheRateIsLearned fails if the Mic does not
// write one journal line when its capture clock first learns its rate, if the
// line's loss_before_learning_ms is not the most a buffer's time stepped back
// onto the end of the buffer before (its time and length) until the reads keep
// up once the rate is learned, within 1 ms, or if its late_run_s is not the
// longest run of late reads, within 2 s. The reads come late from the 10th
// buffer, then keep up for 10 min (the rate is learned in 2 min at 100 ppm
// fast, 5 min at 100 ppm slow). 200 ms late for 10 min: at 100 ppm fast the
// times drift 60 ms late, and the first buffer read on time steps back that
// much; at 0.2% fast they drift until the read holds them, 200 ms; at 100 ppm
// slow they drift early, and nothing steps back more than the floor's 1 ms.
// Reads 30 ms late that fall later by the clock's lead for 6 min, at 0.05%
// fast (up to 210 ms late), step back by the times' drift, up to the clock's
// lead over the run (180 ms), though their lateness against those times stays
// near 30 ms; the rate is learned during that run, and the catch-up after it
// still steps back by the drift from before. Two runs of late reads give the
// larger step back and the longer run: 6 min, then 3 min after 10 s of prompt
// reads; or 4 min each, with an Open between them that starts the times again,
// and the reads late from the first after it, so that only the start ends the
// first run. With the reads keeping up throughout, through a Start and an
// Open, the line comes once, with no run and no step back past a look and 1 ms
// (the rate moves). A check after the release reads it on the unit: over 11 ms
// there, the loss the PR's Limits accept is real.
func TestMicStreamJournalsTheLossBeforeTheRateIsLearned(t *testing.T) {
	const from, late, ms = 10, 200 * time.Millisecond, time.Millisecond
	phase := buffersIn(10 * time.Minute)
	// stepBack is the most a buffer's time stepped back onto the end of the
	// buffer before in ws, each one Stream, and where.
	stepBack := func(ws ...*clockWriter) (most time.Duration, where string) {
		for i, w := range ws {
			for k := 1; k < len(w.stamps); k++ {
				length := time.Duration(w.ends[k]-w.ends[k-1]) * time.Second / clockRate
				if back := w.stamps[k-1].Add(length).Sub(w.stamps[k]); back > most {
					most, where = back, fmt.Sprintf("Stream %d, buffer %d", i+1, k)
				}
			}
		}
		return most, where
	}
	check := func(t *testing.T, logged *logtest.Log, ppm float64, least, most, run time.Duration, ws ...*clockWriter) {
		t.Helper()
		var lines []logtest.Record
		for _, r := range logged.At(slog.LevelInfo) {
			if strings.HasPrefix(r.Message, "microphone capture clock's rate learned") {
				lines = append(lines, r)
			}
		}
		if len(lines) != 1 {
			t.Fatalf("%d journal lines on the rate learned, want 1: %+v", len(lines), logged.Records())
		}
		attrs := lines[0].Attrs
		loss, _ := attrs["loss_before_learning_ms"].(float64)
		lateRun, _ := attrs["late_run_s"].(float64)
		drift, _ := attrs["drift_ppm"].(float64)
		got := time.Duration(loss * float64(ms))
		if got < least || got > most {
			t.Errorf("loss_before_learning_ms %v, want from %v to %v: %+v", got, least, most, attrs)
		}
		if want, _ := stepBack(ws...); got < want-ms || got > want+ms {
			t.Errorf("loss_before_learning_ms %v, want the most a buffer's time stepped back onto the buffer before, %v, within 1ms: %+v", got, want, attrs)
		}
		if ran := time.Duration(lateRun * float64(time.Second)); ran < run-2*time.Second || ran > run+2*time.Second {
			t.Errorf("late_run_s %v, want %v within 2s: %+v", ran, run, attrs)
		}
		if math.Abs(drift-ppm) > 10 {
			t.Errorf("drift_ppm %.1f, want %.0f within 10: %+v", drift, ppm, attrs)
		}
		most, where := stepBack(ws...)
		t.Logf("journal line: %+v; the most a buffer stepped back: %v (%s)", attrs, most, where)
	}
	fixed := func(int) time.Duration { return late }
	growing := func(k int) time.Duration { return 30*ms + time.Duration(float64(k-from)*float64(clockLength)*500e-6) }
	for _, c := range []struct {
		name        string
		ppm         float64
		late        func(k int) time.Duration // each read's lateness; nil: none
		run         time.Duration             // how long the reads come late
		least, most time.Duration             // the loss the line gives
	}{
		{"100 ppm fast, reads 200ms late for 10 min", 100, fixed, 10 * time.Minute, 53 * ms, 67 * ms},
		{"0.2% fast, reads 200ms late for 10 min", 2000, fixed, 10 * time.Minute, late, late + 11*ms},
		{"100 ppm slow, reads 200ms late for 10 min", -100, fixed, 10 * time.Minute, 0, ms},
		{"0.05% fast, reads 30ms late and later by the clock's lead for 6 min", 500, growing, 6 * time.Minute, 160 * ms, 181 * ms},
		{"0.05% fast, reads 30ms late and later by the clock's lead for 10 min", 500, growing, 10 * time.Minute, 22 * ms, 33 * ms},
		{"100 ppm fast, the reads keeping up, a Start and an Open", 100, nil, 0, 0, clockBound},
	} {
		t.Run(c.name, func(t *testing.T) {
			logged := logtest.Capture(t)
			capture := audiotest.NewVirtualCapture(clockBase, clockRate*(1+c.ppm/1e6), clockFrames)
			mic := clockMic(t, capture)
			if c.late == nil {
				w := &clockWriter{t: t, capture: capture, n: from + 2*phase, hold: noHold}
				runClock(t, mic, w)
				if err := mic.Open(); err != nil {
					t.Fatalf("Open: %v", err)
				}
				w2 := &clockWriter{t: t, capture: capture, n: phase, hold: noHold}
				runClock(t, mic, w2)
				check(t, logged, c.ppm, c.least, c.most, 0, w, w2)
				return
			}
			run := buffersIn(c.run)
			w := &clockWriter{t: t, capture: capture, n: from + run + phase, hold: lateRead(capture, from, from+run, c.late)}
			runClock(t, mic, w)
			if c.late(from) == late {
				w.checkReadLate(from+1, late)
			}
			check(t, logged, c.ppm, c.least, c.most, time.Duration(run)*clockLength, w)
		})
	}
	for _, c := range []struct {
		name        string
		first, then time.Duration // the two runs of late reads
		open        bool          // an Open between them, else 10 s of prompt reads
		least, most time.Duration
	}{
		{"100 ppm fast, reads 200ms late for 6 min, prompt for 10 s, late for 3 min", 6 * time.Minute, 3 * time.Minute, false, 30 * ms, 42 * ms},
		{"100 ppm fast, reads 200ms late for 4 min, an Open, late for 4 min", 4 * time.Minute, 4 * time.Minute, true, 18 * ms, 30 * ms},
	} {
		t.Run(c.name, func(t *testing.T) {
			logged := logtest.Capture(t)
			capture := audiotest.NewVirtualCapture(clockBase, clockRate*(1+100e-6), clockFrames)
			mic := clockMic(t, capture)
			first, then := buffersIn(c.first), buffersIn(c.then)
			if c.open {
				w := &clockWriter{t: t, capture: capture, n: from + first, hold: lateRead(capture, from, from+first, fixed)}
				runClock(t, mic, w)
				if err := mic.Open(); err != nil {
					t.Fatalf("Open: %v", err)
				}
				// Late from the first read after the Open: no prompt read
				// between the two runs, so only the start ends the first.
				capture.Advance(clockLength + late)
				w2 := &clockWriter{t: t, capture: capture, n: then + phase, hold: lateRead(capture, 0, then, fixed)}
				runClock(t, mic, w2)
				check(t, logged, 100, c.least, c.most, max(c.first, c.then), w, w2)
				return
			}
			second := from + first + buffersIn(10*time.Second)
			one, two := lateRead(capture, from, from+first, fixed), lateRead(capture, second, second+then, fixed)
			w := &clockWriter{t: t, capture: capture, n: second + then + phase, hold: func(k int) time.Duration { return max(one(k), two(k)) }}
			runClock(t, mic, w)
			check(t, logged, 100, c.least, c.most, max(c.first, c.then), w)
		})
	}
}

// TestMicStreamJournalsEachCatchUp fails if the Mic does not write one journal
// line each time its reads catch up from a run of late reads, in order, or if
// the line does not give how long they came late (within 2 s), how late after
// the buffers' times (within 1 ms), whether the rate was learned before the
// run, and the most a buffer's time moved later than the end of the buffer
// before (its time and length) and stepped back onto it, from the run through
// the first second after the catch-up: the stamps' own moves, within 1 ms, in
// each case's range, with the step back no less than the most a time there
// came after its capture, less a look. A check after the release reads the
// line on the unit: once the rate is learned, a move over 11 ms there makes
// the drift the PR's Limits accept a bug to fix at once.
//
// The reads come late from the 10th buffer. The slow clock's times drift
// early by its lag over the run, 60 ms, until the looks hold them 50 ms early
// (clockPhase), and move later by that much at the catch-up; the fast clock's
// drift late by its lead, 60 ms, and step back that much at the first read on
// time; at 0.2% fast they drift until the read holds them, 200 ms. Once the
// rate is learned, they drift by its error alone: 10 ppm at most, 6 ms over
// 10 min; at the nominal rate, the 1.6 kHz looks hold them within a look (the
// 16 kHz chain in cmd/ghost-wispr pins 11.9 ms after 30 min). On 100 ms
// periods, the count runs ahead of a buffer read late by a period or more,
// and the bounds hold each time within 1 ms of its capture. The reads keeping
// up, through a Start and an Open, give no line; two runs give two, also
// when the second starts in the first second after the catch-up. A Start
// drops a run whose reads never caught up, and ends the report of one that
// did in its first second.
func TestMicStreamJournalsEachCatchUp(t *testing.T) {
	const from, late, ms = 10, 200 * time.Millisecond, time.Millisecond
	fixed := func(int) time.Duration { return late }
	// span is a run of late reads: w read its buffers from to to-1 late, and
	// the reads caught up at buffer to.
	type span struct {
		w        *clockWriter
		from, to int
	}
	// seen is what the stamps of s show, from its first buffer read late to
	// a second and a buffer after the catch-up: the most a buffer's time
	// moved later than the end of the buffer before, and stepped back onto
	// it; the most a time came after its capture; and the most a buffer was
	// read after its time.
	seen := func(s span) (later, back, timeLate, readLate time.Duration) {
		w := s.w
		for k := s.from; k < min(s.to+buffersIn(time.Second)+1, len(w.stamps)); k++ {
			timeLate = max(timeLate, w.offs[k])
			readLate = max(readLate, w.reads[k].Sub(w.stamps[k]))
			if k == 0 {
				continue
			}
			length := time.Duration(w.ends[k]-w.ends[k-1]) * time.Second / clockRate
			end := w.stamps[k-1].Add(length)
			later = max(later, w.stamps[k].Sub(end))
			back = max(back, end.Sub(w.stamps[k]))
		}
		return later, back, timeLate, readLate
	}
	lines := func(logged *logtest.Log) []logtest.Record {
		var got []logtest.Record
		for _, r := range logged.At(slog.LevelInfo) {
			if strings.HasPrefix(r.Message, "microphone reads caught up") {
				got = append(got, r)
			}
		}
		return got
	}
	// within is a range of moves, from its first to its second.
	type within [2]time.Duration
	// check fails t if line does not give s, with the moves later and back
	// in their ranges and learned as the rate's.
	check := func(t *testing.T, line logtest.Record, s span, learned bool, later, back within) {
		t.Helper()
		a := line.Attrs
		num := func(key string) time.Duration {
			v, _ := a[key].(float64)
			return time.Duration(v * float64(ms))
		}
		gotLater, gotBack, gotRead := num("moved_later_ms"), num("moved_back_ms"), num("read_late_ms")
		sLater, sBack, sTime, sRead := seen(s)
		t.Logf("journal line: %+v; the stamps: moved later by up to %v, stepped back by up to %v, a time up to %v after its capture, a read up to %v after its time", a, sLater, sBack, sTime, sRead)
		if gotLater < later[0] || gotLater > later[1] {
			t.Errorf("moved_later_ms %v, want from %v to %v", gotLater, later[0], later[1])
		}
		if gotLater < sLater-ms || gotLater > sLater+ms {
			t.Errorf("moved_later_ms %v, want the most a buffer's time moved later than the end of the buffer before, %v, within 1ms", gotLater, sLater)
		}
		if gotBack < back[0] || gotBack > back[1] {
			t.Errorf("moved_back_ms %v, want from %v to %v", gotBack, back[0], back[1])
		}
		if gotBack < sBack-ms || gotBack > sBack+ms {
			t.Errorf("moved_back_ms %v, want the most a buffer's time stepped back onto the end of the buffer before, %v, within 1ms", gotBack, sBack)
		}
		if gotBack < sTime-clockBound {
			t.Errorf("moved_back_ms %v, want no less than the most a time came after its capture, %v, less %v", gotBack, sTime, clockBound)
		}
		if gotRead < sRead-ms || gotRead > sRead+ms {
			t.Errorf("read_late_ms %v, want the most a buffer was read after its time, %v, within 1ms", gotRead, sRead)
		}
		lateS, _ := a["late_s"].(float64)
		if ran, want := time.Duration(lateS*float64(time.Second)), time.Duration(s.to-s.from)*clockLength; ran < want-2*time.Second || ran > want+2*time.Second {
			t.Errorf("late_s %v, want %v within 2s", ran, want)
		}
		if got, ok := a["rate_learned"].(bool); !ok || got != learned {
			t.Errorf("rate_learned %v, want %v", a["rate_learned"], learned)
		}
	}
	for _, c := range []struct {
		name        string
		ppm         float64
		step        int           // the count's step; 0 for 250 ms periods
		learn       time.Duration // the reads keep up for learn before the run
		run         time.Duration
		learned     bool
		later, back within
	}{
		{"100 ppm slow, reads 200ms late for 10 min", -100, 0, from * clockLength, 10 * time.Minute, false, within{49 * ms, 51 * ms}, within{0, ms}},
		{"100 ppm fast, reads 200ms late for 10 min", 100, 0, from * clockLength, 10 * time.Minute, false, within{0, ms}, within{58 * ms, 62 * ms}},
		{"0.2% fast, reads 200ms late for 10 min", 2000, 0, from * clockLength, 10 * time.Minute, false, within{0, ms}, within{late - clockBound, late + ms}},
		{"100 ppm slow, the rate learned in 6 min, reads 200ms late for 10 min", -100, 0, 6 * time.Minute, 10 * time.Minute, true, within{0, 7 * ms}, within{0, ms}},
		{"nominal rate, the rate learned in 20 min, reads 200ms late for 30 min", 0, 0, 20 * time.Minute, 30 * time.Minute, true, within{0, clockBound}, within{0, ms}},
		{"100 ppm fast, 100 ms periods, reads 200ms late for 10 min", 100, 160, from * clockLength, 10 * time.Minute, false, within{0, ms}, within{0, ms}},
		{"100 ppm slow, 100 ms periods, reads 200ms late for 10 min", -100, 160, from * clockLength, 10 * time.Minute, false, within{0, ms}, within{0, ms}},
	} {
		t.Run(c.name, func(t *testing.T) {
			logged := logtest.Capture(t)
			step := clockFrames
			if c.step > 0 {
				step = c.step
			}
			capture := audiotest.NewVirtualCapture(clockBase, clockRate*(1+c.ppm/1e6), step)
			mic := clockMic(t, capture)
			w, first, caught := phaseLate(t, mic, capture, c.learn, c.run, late)
			got := lines(logged)
			if len(got) != 1 {
				t.Fatalf("%d journal lines on a catch-up, want 1: %+v", len(got), got)
			}
			check(t, got[0], span{w, first, caught}, c.learned, c.later, c.back)
		})
	}
	t.Run("the reads keeping up, a Start and an Open", func(t *testing.T) {
		logged := logtest.Capture(t)
		capture := audiotest.NewVirtualCapture(clockBase, clockRate*(1+100e-6), clockFrames)
		mic := clockMic(t, capture)
		runClock(t, mic, &clockWriter{t: t, capture: capture, n: buffersIn(10 * time.Minute), hold: noHold})
		if err := mic.Open(); err != nil {
			t.Fatalf("Open: %v", err)
		}
		runClock(t, mic, &clockWriter{t: t, capture: capture, n: buffersIn(time.Minute), hold: noHold})
		if got := lines(logged); len(got) != 0 {
			t.Errorf("%d journal lines on a catch-up, want none: %+v", len(got), got)
		}
	})
	t.Run("100 ppm fast, reads 200ms late for 6 min, prompt for 10 s, late for 3 min", func(t *testing.T) {
		logged := logtest.Capture(t)
		capture := audiotest.NewVirtualCapture(clockBase, clockRate*(1+100e-6), clockFrames)
		mic := clockMic(t, capture)
		first, then := buffersIn(6*time.Minute), buffersIn(3*time.Minute)
		second := from + first + buffersIn(10*time.Second)
		one, two := lateRead(capture, from, from+first, fixed), lateRead(capture, second, second+then, fixed)
		var rate float64 // the clock's rate as the second run starts
		w := &clockWriter{t: t, capture: capture, n: second + then + 100, hold: func(k int) time.Duration {
			if k == second-1 {
				rate = audio.MicCaptureRate(mic)
			}
			return max(one(k), two(k))
		}}
		runClock(t, mic, w)
		// The first run's bounds leave the clock at the capture's rate, though
		// their range is still wider than captureRateSpread (not learned), so
		// the second run drifts by less than 1 ms.
		if math.Abs(rate/capture.Rate-1) > 1e-6 {
			t.Fatalf("control: the rate as the second run starts is %.4f frames a second, want the capture's %.4f within 1 ppm", rate, capture.Rate)
		}
		got := lines(logged)
		if len(got) != 2 {
			t.Fatalf("%d journal lines on a catch-up, want 2: %+v", len(got), got)
		}
		check(t, got[0], span{w, from, from + first}, false, within{0, ms}, within{34 * ms, 38 * ms})
		check(t, got[1], span{w, second, second + then}, false, within{0, ms}, within{0, ms})
	})
	t.Run("100 ppm fast, reads 200ms late for 4 min, an Open, late for 2 min", func(t *testing.T) {
		logged := logtest.Capture(t)
		capture := audiotest.NewVirtualCapture(clockBase, clockRate*(1+100e-6), clockFrames)
		mic := clockMic(t, capture)
		first, then := buffersIn(4*time.Minute), buffersIn(2*time.Minute)
		runClock(t, mic, &clockWriter{t: t, capture: capture, n: from + first, hold: lateRead(capture, from, from+first, fixed)})
		if err := mic.Open(); err != nil {
			t.Fatalf("Open: %v", err)
		}
		// Late from the first read after the Open: the start drops the first
		// run, whose reads never caught up.
		capture.Advance(clockLength + late)
		w2 := &clockWriter{t: t, capture: capture, n: then + 100, hold: lateRead(capture, 0, then, fixed)}
		runClock(t, mic, w2)
		got := lines(logged)
		if len(got) != 1 {
			t.Fatalf("%d journal lines on a catch-up, want 1: %+v", len(got), got)
		}
		check(t, got[0], span{w2, 0, then}, false, within{0, ms}, within{10 * ms, 14 * ms})
	})
	t.Run("100 ppm fast, reads 200ms late for 4 min, two reads on time, an Open", func(t *testing.T) {
		logged := logtest.Capture(t)
		capture := audiotest.NewVirtualCapture(clockBase, clockRate*(1+100e-6), clockFrames)
		mic := clockMic(t, capture)
		first := buffersIn(4 * time.Minute)
		w := &clockWriter{t: t, capture: capture, n: from + first + 2, hold: lateRead(capture, from, from+first, fixed)}
		runClock(t, mic, w)
		if err := mic.Open(); err != nil {
			t.Fatalf("Open: %v", err)
		}
		runClock(t, mic, &clockWriter{t: t, capture: capture, n: buffersIn(time.Minute), hold: noHold})
		got := lines(logged)
		if len(got) != 1 {
			t.Fatalf("%d journal lines on a catch-up, want 1: %+v", len(got), got)
		}
		check(t, got[0], span{w, from, from + first}, false, within{0, ms}, within{22 * ms, 26 * ms})
	})
	t.Run("100 ppm fast, reads 200ms late for 4 min, two reads on time, late for 2 min", func(t *testing.T) {
		logged := logtest.Capture(t)
		capture := audiotest.NewVirtualCapture(clockBase, clockRate*(1+100e-6), clockFrames)
		mic := clockMic(t, capture)
		first, then := buffersIn(4*time.Minute), buffersIn(2*time.Minute)
		second := from + first + 2
		one, two := lateRead(capture, from, from+first, fixed), lateRead(capture, second, second+then, fixed)
		w := &clockWriter{t: t, capture: capture, n: second + then + 100, hold: func(k int) time.Duration { return max(one(k), two(k)) }}
		runClock(t, mic, w)
		got := lines(logged)
		if len(got) != 2 {
			t.Fatalf("%d journal lines on a catch-up, want 2: %+v", len(got), got)
		}
		check(t, got[0], span{w, from, from + first}, false, within{0, ms}, within{22 * ms, 26 * ms})
		// As in the runs 10 s apart, the first run's bounds leave the clock at
		// the capture's rate, so the second drifts by less than 1 ms.
		check(t, got[1], span{w, second, second + then}, false, within{0, ms}, within{0, ms})
	})
	// A look that comes 30 ms after the one before, while the reads keep up,
	// makes a run of late reads 30 ms long that moves no time: no line.
	for _, step := range []int{clockFrames, 160, 1} {
		t.Run(fmt.Sprintf("prompt reads, 1 look in 100 30ms after the one before, 10 min, a step of %d frames", step), func(t *testing.T) {
			logged := logtest.Capture(t)
			capture := audiotest.NewVirtualCapture(clockBase, clockRate*(1+100e-6), step)
			capture.Waits = func(n int) time.Duration {
				if n%100 == 99 {
					return 30 * ms
				}
				return 10 * ms
			}
			mic := clockMic(t, capture)
			runClock(t, mic, &clockWriter{t: t, capture: capture, n: buffersIn(10 * time.Minute), hold: noHold})
			if got := lines(logged); len(got) != 0 {
				t.Errorf("%d journal lines on a catch-up, want none: no run of late reads was a second long or moved a time by more than 1ms; the first: %+v", len(got), got[0].Attrs)
			}
		})
	}
}

// TestMicStreamJournalsAJumpWhileTheReadsKeepUp checks the journal line that a
// jump of the time writes while the reads keep up, with late_s 0, and counts
// the lines: one a report, not one a buffer, and none where no time moved. The
// line gives what the stamps show, within 1 ms. Two periods in a row counted
// late move the time later by the lateness less a look, and the next rise, on
// time, steps it back, which a wake word there loses: at once by as much on
// 100 and 250 ms periods; on 375 ms periods, where more buffers are timed
// late, by 2 ms less after counts 50 and 100 ms late, and in two steps after
// counts 200 ms late, the larger 129 ms. On 100 ms periods counts 100 or
// 200 ms late, and on a stream that counts each frame, move no time. A silent
// gap moves the time later by about the gap and steps nothing back. So
// moved_back_ms over 11 ms on a line with late_s under 1 s tells the late
// counts from a gap; with the looks 10 ms apart, as here, late_s is 0
// (TestMicStreamJournalsAStepBackAfterALateLookOrALongRunOfLateCounts has a
// look 30 ms late). The rate is not learned 50 s after the start.
func TestMicStreamJournalsAJumpWhileTheReadsKeepUp(t *testing.T) {
	const at, ms = 200, time.Millisecond
	// moves is what the stamps of w show from a few buffers before buffer at
	// to the last: the most a buffer's time moved later than the end of the
	// buffer before, and stepped back onto it.
	moves := func(w *clockWriter) (later, back time.Duration) {
		for k := at - 4; k < len(w.stamps); k++ {
			length := time.Duration(w.ends[k]-w.ends[k-1]) * time.Second / clockRate
			end := w.stamps[k-1].Add(length)
			later = max(later, w.stamps[k].Sub(end))
			back = max(back, end.Sub(w.stamps[k]))
		}
		return later, back
	}
	type within [2]time.Duration
	none := within{-1, -1} // no line
	gap := func(d time.Duration) func(capture *audiotest.VirtualCapture) {
		return func(capture *audiotest.VirtualCapture) { capture.Drop(d) }
	}
	p375, p100 := framesIn(375*ms), framesIn(100*ms)
	for _, c := range []struct {
		name        string
		step        int
		event       func(capture *audiotest.VirtualCapture)
		later, back within
	}{
		{"250 ms periods, two counted 50ms late", clockFrames, countedLateTwice(clockFrames, 50*ms), within{39 * ms, 41 * ms}, within{39 * ms, 41 * ms}},
		{"250 ms periods, two counted 100ms late", clockFrames, countedLateTwice(clockFrames, 100*ms), within{89 * ms, 91 * ms}, within{89 * ms, 91 * ms}},
		{"250 ms periods, two counted 200ms late", clockFrames, countedLateTwice(clockFrames, 200*ms), within{189 * ms, 191 * ms}, within{189 * ms, 191 * ms}},
		{"375 ms periods, two counted 50ms late", p375, countedLateTwice(p375, 50*ms), within{39 * ms, 41 * ms}, within{37 * ms, 39 * ms}},
		{"375 ms periods, two counted 100ms late", p375, countedLateTwice(p375, 100*ms), within{89 * ms, 91 * ms}, within{87 * ms, 89 * ms}},
		{"375 ms periods, two counted 200ms late", p375, countedLateTwice(p375, 200*ms), within{189 * ms, 191 * ms}, within{128 * ms, 130 * ms}},
		{"100 ms periods, two counted 50ms late", p100, countedLateTwice(p100, 50*ms), within{39 * ms, 41 * ms}, within{38 * ms, 40 * ms}},
		{"100 ms periods, two counted 100ms late", p100, countedLateTwice(p100, 100*ms), none, none},
		{"100 ms periods, two counted 200ms late", p100, countedLateTwice(p100, 200*ms), none, none},
		{"each frame, two counted 50ms late", 1, countedLateTwice(1, 50*ms), none, none},
		{"each frame, two counted 200ms late", 1, countedLateTwice(1, 200*ms), none, none},
		{"250 ms periods, a 50ms silent gap", clockFrames, gap(50 * ms), within{39 * ms, 51 * ms}, within{0, ms}},
		{"250 ms periods, a 300ms silent gap", clockFrames, gap(300 * ms), within{289 * ms, 301 * ms}, within{0, ms}},
		{"375 ms periods, a 600ms silent gap", p375, gap(600 * ms), within{589 * ms, 601 * ms}, within{0, ms}},
		{"100 ms periods, a 300ms silent gap", p100, gap(300 * ms), within{289 * ms, 301 * ms}, within{0, ms}},
	} {
		t.Run(c.name, func(t *testing.T) {
			logged := logtest.Capture(t)
			capture := audiotest.NewVirtualCapture(clockBase, clockRate, c.step)
			mic := clockMic(t, capture)
			w := &clockWriter{t: t, capture: capture, n: 2 * at, hold: func(k int) time.Duration {
				if k == at {
					c.event(capture)
				}
				return 0
			}}
			runClock(t, mic, w)
			var got []logtest.Record
			for _, r := range logged.At(slog.LevelInfo) {
				if strings.HasPrefix(r.Message, "microphone reads caught up") {
					got = append(got, r)
				}
			}
			sLater, sBack := moves(w)
			t.Logf("the stamps: moved later by up to %v, stepped back by up to %v", sLater, sBack)
			if c.later == none {
				if len(got) != 0 || sLater > ms || sBack > ms {
					t.Errorf("%d journal lines, and the stamps moved later by up to %v and back by up to %v; want no line and no move over 1ms: %+v", len(got), sLater, sBack, got)
				}
				return
			}
			if len(got) != 1 {
				t.Fatalf("%d journal lines, want 1, not one a buffer: %+v", len(got), got)
			}
			a := got[0].Attrs
			num := func(key string) time.Duration {
				v, _ := a[key].(float64)
				return time.Duration(v * float64(ms))
			}
			gotLater, gotBack := num("moved_later_ms"), num("moved_back_ms")
			t.Logf("journal line: %+v", a)
			if lateS, ok := a["late_s"].(float64); !ok || lateS != 0 {
				t.Errorf("late_s %v, want 0: the reads kept up", a["late_s"])
			}
			if gotLater < c.later[0] || gotLater > c.later[1] {
				t.Errorf("moved_later_ms %v, want from %v to %v", gotLater, c.later[0], c.later[1])
			}
			if gotLater < sLater-ms || gotLater > sLater+ms {
				t.Errorf("moved_later_ms %v, want the most a buffer's time moved later than the end of the buffer before, %v, within 1ms", gotLater, sLater)
			}
			if gotBack < c.back[0] || gotBack > c.back[1] {
				t.Errorf("moved_back_ms %v, want from %v to %v", gotBack, c.back[0], c.back[1])
			}
			if gotBack < sBack-ms || gotBack > sBack+ms {
				t.Errorf("moved_back_ms %v, want the most a buffer's time stepped back onto the end of the buffer before, %v, within 1ms", gotBack, sBack)
			}
			if lateCounts := c.back[1] > ms; lateCounts != (gotBack > clockBound) {
				t.Errorf("moved_back_ms %v over %v is %v, want %v: over it on a line with late_s under 1 s tells late counts from a silent gap", gotBack, clockBound, gotBack > clockBound, lateCounts)
			}
			if learned, ok := a["rate_learned"].(bool); !ok || learned {
				t.Errorf("rate_learned %v, want false: the rate is not learned 50 s after the start", a["rate_learned"])
			}
		})
	}
}

// TestMicStreamJournalsAStepBackAfterALateLookOrALongRunOfLateCounts checks
// that the journal gives the step back after periods counted late in a row,
// on a line with late_s under 1 s, when a look comes 30 ms late near them or
// more than two are counted late, and counts the lines. A look 30 ms late
// that sees the first period counted on time after them closes the jump's
// report and opens a run of late reads, which gives the step back with the
// look's 0.03 s late. A look 30 ms late 0.75 s before two late counts, or just
// before five, opens a run whose catch-up second ends before the step back:
// the jump takes the report on through the step back. Six or more counted
// late step back more than a second after the jump on 250 and 375 ms periods:
// the report waits for the step back up to 5 s after the jump. When a look
// 30 ms late sees the second late count, whose rise agrees with the jump, the
// run it opens waits for the step back, and when it sees the third, the run
// it opens waits in the report's place. Six counted 200 ms late on 375 ms
// periods step back in two parts, 65 then 129 ms: the line covers the second
// after the first. On a capture clock 1000 ppm fast, whose rate is not yet
// learned, the floor steps the times back by 0.25 ms before the real step
// back: a step back of no more than 1 ms does not end the wait. Past 5 s, the
// step back gives no line: 22 counted 100 ms late on 250 ms periods.
func TestMicStreamJournalsAStepBackAfterALateLookOrALongRunOfLateCounts(t *testing.T) {
	const at, ms = 200, time.Millisecond
	p375, p100 := framesIn(375*ms), framesIn(100*ms)
	for _, c := range []struct {
		name  string
		step  int
		ahead int // the first late count is the period ending ahead periods after the frames read
		steps int
		late  time.Duration
		far   int  // a look 30 ms late sees the count of the period ending far periods after the first late one's end (late itself if it is one of the late ones)
		slow  bool // whether far is set
		lines int
		seen  bool    // whether a line with late_s under 1 s gives the step back
		ppm   float64 // how far the capture clock is off the nominal rate, in parts per million
	}{
		{"250 ms periods, two counted 50ms late, a look 30 ms late sees the next period", clockFrames, 1, 2, 50 * ms, 2, true, 2, true, 0},
		{"375 ms periods, two counted 100ms late, a look 30 ms late sees the next period", p375, 1, 2, 100 * ms, 2, true, 2, true, 0},
		{"250 ms periods, a look 30 ms late 0.75 s before two counted 50ms late", clockFrames, 5, 2, 50 * ms, -4, true, 1, true, 0},
		{"250 ms periods, a look 30 ms late just before five counted 50ms late", clockFrames, 2, 5, 50 * ms, -1, true, 1, true, 0},
		{"250 ms periods, six counted 100ms late", clockFrames, 1, 6, 100 * ms, 0, false, 1, true, 0},
		{"375 ms periods, six counted 100ms late", p375, 1, 6, 100 * ms, 0, false, 1, true, 0},
		{"100 ms periods, six counted 50ms late", p100, 1, 6, 50 * ms, 0, false, 1, true, 0},
		{"375 ms periods, six counted 100ms late, a look 30 ms late sees the second", p375, 1, 6, 100 * ms, 1, true, 1, true, 0},
		{"250 ms periods, eight counted 100ms late, a look 30 ms late sees the second", clockFrames, 1, 8, 100 * ms, 1, true, 1, true, 0},
		{"375 ms periods, six counted 100ms late, a look 30 ms late sees the third", p375, 1, 6, 100 * ms, 2, true, 2, true, 0},
		{"250 ms periods, eight counted 100ms late, a look 30 ms late sees the third", clockFrames, 1, 8, 100 * ms, 2, true, 2, true, 0},
		{"250 ms periods, 20 counted 100ms late", clockFrames, 1, 20, 100 * ms, 0, false, 1, true, 0},
		{"375 ms periods, six counted 200ms late", p375, 1, 6, 200 * ms, 0, false, 1, true, 0},
		{"375 ms periods, six counted 100ms late, on a capture clock 1000 ppm fast", p375, 1, 6, 100 * ms, 0, false, 1, true, 1000},
		{"250 ms periods, 22 counted 100ms late", clockFrames, 1, 22, 100 * ms, 0, false, 1, false, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			logged := logtest.Capture(t)
			capture := audiotest.NewVirtualCapture(clockBase, clockRate*(1+c.ppm/1e6), c.step)
			// slowAt less 1 is the number of the one Wait that takes 30 ms, 0
			// for none; last is the last Wait's number, and slowed says the
			// 30 ms Wait came.
			var slowAt, last atomic.Int64
			var slowed atomic.Bool
			capture.Waits = func(n int) time.Duration {
				last.Store(int64(n))
				if int64(n)+1 == slowAt.Load() {
					slowed.Store(true)
					return 30 * ms
				}
				return 10 * ms
			}
			mic := clockMic(t, capture)
			var farAt time.Time
			w := &clockWriter{t: t, capture: capture, n: 2 * at, hold: func(k int) time.Duration {
				if k != at {
					return 0
				}
				first := capture.CountLateRun(capture.Taken()+c.ahead*c.step, c.steps, c.late)
				if c.slow {
					// The looks come 10 ms apart, so Wait last+j ends j looks
					// from now: the one that starts 10 to 20 ms before the
					// period's end, and takes 30 ms, spans it.
					farAt = capture.Captured(first + c.far*c.step)
					if c.far >= 0 && c.far < c.steps {
						farAt = farAt.Add(c.late) // a late period's count rises late
					}
					j := int64((farAt.Sub(capture.Now()) + 10*ms - 1) / (10 * ms))
					slowAt.Store(last.Load() + j)
				}
				return 0
			}}
			runClock(t, mic, w)
			var back time.Duration // the most a buffer's time stepped back from the event on
			for k := at; k < len(w.stamps); k++ {
				length := time.Duration(w.ends[k]-w.ends[k-1]) * time.Second / clockRate
				back = max(back, w.stamps[k-1].Add(length).Sub(w.stamps[k]))
			}
			if back <= clockBound {
				t.Fatalf("the stamps stepped back by up to %v, want over %v: the event did not make the step back", back, clockBound)
			}
			if c.slow != slowed.Load() {
				t.Fatalf("a look came 30 ms late: %v, want %v (for the count at %v)", slowed.Load(), c.slow, farAt)
			}
			var got []logtest.Record
			var seen time.Duration // the most moved_back_ms on a line with late_s under 1 s
			for _, r := range logged.At(slog.LevelInfo) {
				if !strings.HasPrefix(r.Message, "microphone reads caught up") {
					continue
				}
				got = append(got, r)
				t.Logf("journal line: %+v", r.Attrs)
				lateS, _ := r.Attrs["late_s"].(float64)
				moved, _ := r.Attrs["moved_back_ms"].(float64)
				if lateS >= 1 {
					t.Errorf("late_s %v, want under 1: no read came more than 30 ms late", lateS)
					continue
				}
				seen = max(seen, time.Duration(moved*float64(ms)))
			}
			t.Logf("the stamps stepped back by up to %v; the journal's most moved_back_ms on a line with late_s under 1 s: %v", back, seen)
			if len(got) != c.lines {
				t.Errorf("%d journal lines, want %d", len(got), c.lines)
			}
			switch {
			case c.seen && (seen < back-ms || seen > back+ms):
				t.Errorf("the most moved_back_ms on a line with late_s under 1 s is %v, want the stamps' largest step back, %v, within 1ms", seen, back)
			case !c.seen && seen > ms:
				t.Errorf("the most moved_back_ms on a line with late_s under 1 s is %v, want at most 1ms: the report waits for the step back only 5 s after the jump", seen)
			}
		})
	}
}

// countedLateTwice makes the capture, whose count rises in steps of step
// frames, count the next two periods late by late each.
func countedLateTwice(step int, late time.Duration) func(capture *audiotest.VirtualCapture) {
	return func(capture *audiotest.VirtualCapture) {
		capture.CountLateRun(capture.Taken()+step, 2, late)
	}
}
