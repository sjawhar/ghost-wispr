package call

import (
	"fmt"
	"math"
	"testing"
	"time"
)

// driftPlant runs a drift control against a buffer whose depth moves by the
// difference of two clocks: the sender's, skew faster than the player's, and
// the player's playback, corrected by the control. It plays dt at a time for
// d and calls each with the time played and the depth then.
func driftPlant(d *DriftControl, depth time.Duration, skew func(played time.Duration) float64, total, dt time.Duration, each func(played, depth time.Duration)) {
	D := depth.Seconds()
	for played := time.Duration(0); played < total; played += dt {
		D += (skew(played) - d.Correction()) * dt.Seconds()
		at := time.Duration(D * float64(time.Second))
		d.Observe(at, dt)
		each(played+dt, at)
	}
}

// TestDriftControlCorrectsOnceASecond fails if the correction changes other
// than once for each second of playback observed, from that second's mean
// depth, or has the wrong sign: a depth above the target must play faster.
// The depth is 1 ms off the target, so the correction stays under its bound
// and its integral moves it each second.
func TestDriftControlCorrectsOnceASecond(t *testing.T) {
	for _, tc := range []struct {
		name  string
		depth time.Duration
		sign  float64
	}{
		{"over the target", 81 * time.Millisecond, 1},
		{"under the target", 79 * time.Millisecond, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := NewDriftControl(80 * time.Millisecond)
			last := d.Correction()
			for k := 1; k <= 500; k++ {
				corrected := d.Observe(tc.depth, 10*time.Millisecond)
				if corrected != (k%100 == 0) {
					t.Fatalf("after %d observations of 10 ms the control reported a correction %t; want one each 100", k, corrected)
				}
				if c := d.Correction(); (c != last) != corrected {
					t.Fatalf("after %d observations the correction moved from %g to %g, reported %t", k, last, c, corrected)
				}
				last = d.Correction()
			}
			if last*tc.sign <= 0 {
				t.Fatalf("with the depth %v and the target 80 ms the correction is %g; want its sign %g", tc.depth, last, tc.sign)
			}
		})
	}

	// The mean, not the last depth: half a second 20 ms over and half a
	// second 20 ms under is no error.
	d := NewDriftControl(80 * time.Millisecond)
	for k := range 100 {
		depth := 100 * time.Millisecond
		if k >= 50 {
			depth = 60 * time.Millisecond
		}
		d.Observe(depth, 10*time.Millisecond)
	}
	if c := d.Correction(); math.Abs(c) > 1e-12 {
		t.Fatalf("a second whose mean depth is the target gave a correction of %g", c)
	}
}

// specBound is the spec's bound on the drift control's correction, 500 ppm,
// written out so that a wider MaxCorrection fails the tests that hold it.
const specBound = 500e-6

// TestDriftControlIsBoundedTo500ppm fails if the correction ever leaves
// ±500 ppm, or stays at its bound once the error turns: a bound that let the
// integral wind up would hold the wrong correction for minutes.
func TestDriftControlIsBoundedTo500ppm(t *testing.T) {
	for _, sign := range []float64{1, -1} {
		t.Run(fmt.Sprintf("sign %g", sign), func(t *testing.T) {
			d := NewDriftControl(80 * time.Millisecond)
			off := time.Duration(sign * float64(200*time.Millisecond))
			for range 1000 * 100 { // 1000 s at the bound
				d.Observe(80*time.Millisecond+off, 10*time.Millisecond)
				if c := d.Correction(); math.Abs(c) > specBound {
					t.Fatalf("correction %g, beyond ±%g", c, specBound)
				}
			}
			if c := d.Correction(); c != sign*specBound {
				t.Fatalf("after 1000 s %v off the target the correction is %g, want %g", off, c, sign*specBound)
			}
			for range 100 { // one second 5 ms off the other way
				d.Observe(80*time.Millisecond-off/40, 10*time.Millisecond)
			}
			if c := d.Correction(); c*sign >= 0 {
				t.Fatalf("one second after the error turned the correction is %g; want it turned too", c)
			}
		})
	}
}

// TestDriftControlSettlesAClockSkew fails if the control does not find a
// sender's clock skew of 300 ppm, either way, and hold the depth at its
// target: within 10 ms of it throughout, from a start at the target, and
// within 1 ms once five minutes have played.
func TestDriftControlSettlesAClockSkew(t *testing.T) {
	for _, skew := range []float64{300e-6, -300e-6} {
		t.Run(fmt.Sprint(skew), func(t *testing.T) {
			const target = 80 * time.Millisecond
			d := NewDriftControl(target)
			var worst, late time.Duration
			driftPlant(d, target, func(time.Duration) float64 { return skew }, 10*time.Minute, 10*time.Millisecond, func(played, depth time.Duration) {
				off := (depth - target).Abs()
				worst = max(worst, off)
				if played > 5*time.Minute {
					late = max(late, off)
				}
			})
			if worst > 10*time.Millisecond || late > time.Millisecond {
				t.Fatalf("the depth was up to %v off the target, and %v after five minutes; want at most 10 ms and 1 ms", worst, late)
			}
			if c := d.Correction(); math.Abs(c-skew) > 5e-6 {
				t.Fatalf("the correction settled at %g, want the skew %g", c, skew)
			}
		})
	}
}

// TestDriftControlHoldDropsTheSecondUnderWay fails if a Hold, as when the
// buffer stops playing to wait for its target, keeps the part of a second
// observed before it or forgets the correction.
func TestDriftControlHoldDropsTheSecondUnderWay(t *testing.T) {
	d := NewDriftControl(80 * time.Millisecond)
	for range 100 {
		d.Observe(81*time.Millisecond, 10*time.Millisecond)
	}
	c := d.Correction()
	for range 99 {
		d.Observe(time.Second, 10*time.Millisecond)
	}
	d.Hold()
	if d.Correction() != c {
		t.Fatalf("a Hold changed the correction from %g to %g", c, d.Correction())
	}
	for k := range 100 {
		if d.Observe(81*time.Millisecond, 10*time.Millisecond) != (k == 99) {
			t.Fatalf("after a Hold, observation %d reported a correction; want the 100th alone", k+1)
		}
	}
	// Without the Hold the 99 observations a second off would have pushed
	// the correction to the bound.
	if d.Correction() >= specBound {
		t.Fatalf("correction %g: the second under way before the Hold counted", d.Correction())
	}
}

// fitTone fits a sine of freq Hz to samples at rate by least squares and
// returns its amplitude and the ratio, in dB, of its power to the residual's.
func fitTone(samples []float32, freq, rate float64) (amplitude, snr float64) {
	w := 2 * math.Pi * freq / rate
	var ss, cc, sc, ys, yc float64
	for n, y := range samples {
		s, c := math.Sin(w*float64(n)), math.Cos(w*float64(n))
		ss, cc, sc = ss+s*s, cc+c*c, sc+s*c
		ys, yc = ys+float64(y)*s, yc+float64(y)*c
	}
	det := ss*cc - sc*sc
	a, b := (ys*cc-yc*sc)/det, (yc*ss-ys*sc)/det
	var signal, residual float64
	for n, y := range samples {
		fit := a*math.Sin(w*float64(n)) + b*math.Cos(w*float64(n))
		signal += fit * fit
		residual += (float64(y) - fit) * (float64(y) - fit)
	}
	return math.Hypot(a, b), 10 * math.Log10(signal/residual)
}

// resampleTone runs a tone of freq Hz at from through r, frame output samples
// at a time, for d of output, and returns the output.
func resampleTone(r *Resampler, from int, freq, amp float64, frame int, d time.Duration) []float32 {
	total := int(int64(r.To()) * int64(d) / int64(time.Second))
	out := make([]float32, 0, total)
	buf := make([]float32, frame)
	in := make([]int16, r.MaxNeed(frame))
	next := 0
	for len(out) < total {
		need := r.Need(frame)
		for i := range in[:need] {
			in[i] = int16(math.Round(amp * math.Sin(2*math.Pi*freq*float64(next)/float64(from))))
			next++
		}
		r.Process(buf, in[:need])
		out = append(out, buf...)
	}
	return out
}

// TestResamplerPlaysAToneCleanly fails if the resampler, at a corrected
// ratio, does not turn a tone into that tone at the corrected pitch, at its
// amplitude, with less than -50 dB of everything else, as the Output's own
// resampler does (TestOutputResamplesToTheStreamRate): the rates of the call
// mix to the Jabra's and the office stream to itself.
func TestResamplerPlaysAToneCleanly(t *testing.T) {
	for _, tc := range []struct {
		from, to   int
		tone       float64
		correction float64
	}{
		{24000, 48000, 6000, MaxCorrection},
		{24000, 48000, 1000, -MaxCorrection},
		{24000, 48000, 440, 0},
		{24000, 44100, 6000, 300e-6},
		{24000, 16000, 1000, -300e-6},
		{16000, 16000, 3000, 300e-6},
	} {
		t.Run(fmt.Sprintf("%d to %d, %g Hz at %g", tc.from, tc.to, tc.tone, tc.correction), func(t *testing.T) {
			const amp = 8000.0
			r := NewResampler(tc.from, tc.to)
			r.SetCorrection(tc.correction)
			out := resampleTone(r, tc.from, tc.tone, amp, tc.to/100, 500*time.Millisecond)
			edge := tc.to / 20 // the filter starts from silence
			amplitude, snr := fitTone(out[edge:], tc.tone*(1+tc.correction), float64(tc.to))
			if gain := 20 * math.Log10(amplitude/amp); math.Abs(gain) > 0.5 {
				t.Fatalf("the tone came out at amplitude %.0f (%.2f dB), want %.0f", amplitude, gain, amp)
			}
			if snr < 50 {
				t.Fatalf("the tone came out with %.1f dB of signal over everything else at %g Hz, want at least 50 dB", snr, tc.tone*(1+tc.correction))
			}
		})
	}
}

// TestResamplerTakesEveryInputSample fails if the resampler drops or repeats
// an input sample: over an hour of 10 ms frames whose correction changes each
// second, it must take exactly the input its ratio asks for.
func TestResamplerTakesEveryInputSample(t *testing.T) {
	for _, tc := range []struct{ from, to int }{{24000, 48000}, {24000, 44100}, {16000, 16000}, {24000, 16000}} {
		t.Run(fmt.Sprintf("%d to %d", tc.from, tc.to), func(t *testing.T) {
			r := NewResampler(tc.from, tc.to)
			frame := tc.to / 100
			in := make([]int16, r.MaxNeed(frame))
			out := make([]float32, frame)
			var took int64
			var want float64
			for s := range 3600 {
				c := MaxCorrection * math.Sin(float64(s)/37)
				r.SetCorrection(c)
				for range 100 {
					need := r.Need(frame)
					if need > len(in) {
						t.Fatalf("Need(%d) = %d over MaxNeed %d", frame, need, len(in))
					}
					r.Process(out, in[:need])
					took += int64(need)
					want += float64(frame) * float64(tc.from) / float64(tc.to) * (1 + r.Correction())
				}
			}
			if math.Abs(float64(took)-want) > 1 {
				t.Fatalf("in an hour the resampler took %d input samples, want %.1f: it dropped or repeated %.1f", took, want, float64(took)-want)
			}
		})
	}
}

// TestResamplerRefusesAnInputOfAnotherLength fails if Process takes other
// than the Need samples for its output, which would drop or repeat input, as
// a caller that set the correction between Need and Process would give it.
func TestResamplerRefusesAnInputOfAnotherLength(t *testing.T) {
	r := NewResampler(24000, 48000)
	out := make([]float32, 480)
	in := make([]int16, r.MaxNeed(480))
	need := r.Need(480)
	for _, n := range []int{need - 1, need + 1} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("Process took %d input samples for 480 output samples, which need %d", n, need)
				}
			}()
			r.Process(out, in[:n])
		}()
	}
	r.Process(out, in[:need]) // the count it needs is taken
}

// TestResamplerKeepsItsCorrectionInBounds fails if SetCorrection takes a
// correction past ±500 ppm, beyond what MaxNeed allows for.
func TestResamplerKeepsItsCorrectionInBounds(t *testing.T) {
	r := NewResampler(24000, 48000)
	for _, tc := range []struct{ set, want float64 }{
		{0.01, specBound}, {-0.01, -specBound}, {100e-6, 100e-6},
	} {
		r.SetCorrection(tc.set)
		if got := r.Correction(); got != tc.want {
			t.Fatalf("SetCorrection(%g) gave %g, want %g", tc.set, got, tc.want)
		}
	}
}
