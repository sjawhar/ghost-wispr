package call

import (
	"fmt"
	"math"
	"time"
)

// MaxCorrection bounds the drift control's correction of the playback rate:
// ±500 ppm, which moves the pitch by 0.9 cent. USB audio clocks differ by
// tens of ppm (spec, "Limits").
const MaxCorrection = 500e-6

// driftPeriod is how often the drift control corrects: once a second of
// playback, from the mean depth over that second, so that the depth's steps
// of a frame at each push and the network's delays average out.
const driftPeriod = time.Second

// driftGain and driftIntegral are the controller's gains, per second and per
// second squared: the correction is driftGain times the depth's error plus
// driftIntegral times its integral, in seconds. The depth moves at the
// difference between the sender's clock and the corrected playback, so the
// pair makes a critically damped loop whose rate is driftGain/2 = 0.025 s⁻¹,
// a time constant of 40 s. A skew that steps by 600 ppm, from 300 ppm fast to
// 300 ppm slow, moves the depth by at most 600 ppm / (e × 0.025 s⁻¹) = 8.8 ms
// before the integral has found it.
const (
	driftGain     = 0.05
	driftIntegral = driftGain * driftGain / 4
)

// DriftControl holds a jitter buffer's depth at its target by correcting the
// rate at which playback takes the buffer's samples: the sender's clock paces
// the frames, and the player's clock plays them, and the two differ. It never
// drops or repeats a frame, so it works in noise as well as in speech; the
// correction is a resampler's ratio (Resampler.SetCorrection). It corrects once
// a second of playback, from that second's mean depth, by at most
// MaxCorrection. A positive correction plays faster, for a depth above the
// target. It is not safe for concurrent use.
type DriftControl struct {
	target time.Duration
	// sum is the depth's error times the time it was held, over span, the
	// part of the second observed so far, in seconds squared.
	sum  float64
	span time.Duration
	// integral is the integral term, and correction the last correction.
	integral, correction float64
}

// NewDriftControl returns a control that holds the depth at target, with no
// correction yet.
func NewDriftControl(target time.Duration) *DriftControl {
	return &DriftControl{target: target}
}

// Observe takes the depth the buffer held over dt of playback. Once a second
// of playback has been observed since the last correction, it sets the
// correction from that second's mean depth and reports true.
func (d *DriftControl) Observe(depth, dt time.Duration) (corrected bool) {
	d.sum += (depth - d.target).Seconds() * dt.Seconds()
	d.span += dt
	if d.span < driftPeriod {
		return false
	}
	secs := d.span.Seconds()
	e := d.sum / secs
	d.sum, d.span = 0, 0
	i := clampCorrection(d.integral + driftIntegral*e*secs)
	c := driftGain*e + i
	if c > MaxCorrection || c < -MaxCorrection {
		// At its bound, the integral takes in no error that would push the
		// correction further, so it does not wind up and leaves the bound
		// as soon as the error turns.
		if (c > 0) == (e > 0) {
			i = d.integral
		}
		c = clampCorrection(c)
	}
	d.integral, d.correction = i, c
	return true
}

// Hold forgets the part of a second observed so far, as when the buffer stops
// playing to wait for its target depth: that depth says nothing of the clocks.
// The correction, and what the control learned of the clocks, stay.
func (d *DriftControl) Hold() {
	d.sum, d.span = 0, 0
}

// Correction is the correction last set: the fraction by which playback runs
// faster than the player's clock alone would take it.
func (d *DriftControl) Correction() float64 { return d.correction }

func clampCorrection(c float64) float64 {
	return min(max(c, -MaxCorrection), MaxCorrection)
}

// resampleTaps, resampleCutoff and resamplePhases are the resampler's filter,
// the Output's own (internal/audio/resample.go): a Blackman-windowed sinc of
// 32 input samples when upsampling, widened by the ratio when downsampling,
// whose cutoff is 0.92 of the lower rate's Nyquist frequency, so that what
// lies past it stays more than 70 dB down. Each output sample takes the
// phase at or before its position, less than 1/1024 of an input sample away,
// which leaves a 6 kHz tone at 24 kHz more than 60 dB over its error.
const (
	resampleTaps   = 32
	resampleCutoff = 0.92
	resamplePhases = 1024
	phaseShift     = 32 - 10 // log2(resamplePhases) = 10
)

// Resampler converts mono audio from one rate to another at a ratio that a
// drift control corrects: each output sample is a windowed sinc of the input
// around a fractional position, and every input sample is taken once, none
// dropped or repeated, so the audio stays whole whatever it is. It keeps its
// filter's state between calls, so that frame boundaries add nothing. It is
// not safe for concurrent use.
type Resampler struct {
	from, to   int
	taps       int
	coefs      []float32 // resamplePhases rows of taps
	correction float64
	// window holds the last taps input samples twice over, so that
	// window[pos:pos+taps] is the filter's input, oldest first; the output's
	// position is frac past the sample taps/2-1 after the oldest.
	window []float32
	pos    int
	// frac is the output's position past that sample, and step how far each
	// output sample moves it, both in units of 2^-32 input samples.
	frac, step uint64
}

// NewResampler returns a resampler from rate from to rate to, with no
// correction, starting from silence.
func NewResampler(from, to int) *Resampler {
	r := &Resampler{from: from, to: to, taps: resampleTaps}
	if from > to {
		r.taps = resampleTaps * ((from + to - 1) / to)
	}
	cutoff := resampleCutoff * 0.5 * math.Min(1, float64(to)/float64(from)) // cycles per input sample
	half := float64(r.taps) / 2
	r.coefs = make([]float32, resamplePhases*r.taps)
	taps := make([]float64, r.taps)
	for p := range resamplePhases {
		delay := float64(p) / resamplePhases
		var sum float64
		for j := range taps {
			x := float64(j-(r.taps/2-1)) - delay // tap j's distance from the output, in input samples
			taps[j] = sinc(2*cutoff*x) * blackman(x/half)
			sum += taps[j]
		}
		for j, v := range taps {
			r.coefs[p*r.taps+j] = float32(v / sum) // unity gain at every phase
		}
	}
	r.window = make([]float32, 2*r.taps)
	r.SetCorrection(0)
	return r
}

// To is the output's rate.
func (r *Resampler) To() int { return r.to }

// SetCorrection sets the fraction by which the resampler takes its input
// faster than from per to, as a drift control's correction, bounded to
// ±MaxCorrection.
func (r *Resampler) SetCorrection(c float64) {
	r.correction = clampCorrection(c)
	r.step = uint64(math.Round(float64(r.from) / float64(r.to) * (1 + r.correction) * (1 << 32)))
}

// Correction is the correction set.
func (r *Resampler) Correction() float64 { return r.correction }

// Need is how many input samples Process takes to make n output samples, at
// the correction set. A correction set between Need and Process would change
// that count, so set it before Need.
func (r *Resampler) Need(n int) int {
	return int((r.frac + uint64(n)*r.step) >> 32)
}

// MaxNeed is the most input samples Process can take to make n output
// samples, at any correction: the size of a buffer for its input.
func (r *Resampler) MaxNeed(n int) int {
	return int(math.Ceil(float64(n)*float64(r.from)/float64(r.to)*(1+MaxCorrection))) + 1
}

// Process fills out with output samples, taking the input samples in, which
// must be exactly Need(len(out)): any other count would drop or repeat input,
// and Process panics on it, as on an index out of range.
func (r *Resampler) Process(out []float32, in []int16) {
	if need := r.Need(len(out)); len(in) != need {
		panic(fmt.Sprintf("call: Resampler.Process given %d input samples for %d output samples, which need %d", len(in), len(out), need))
	}
	// The state lives in locals for the loop, written back after it.
	frac, step, pos, taps := r.frac, r.step, r.pos, r.taps
	coefs, window := r.coefs, r.window
	took := 0
	for i := range out {
		phase := int(frac >> phaseShift)
		out[i] = dot(coefs[phase*taps:(phase+1)*taps], window[pos:pos+taps])
		frac += step
		for ; frac >= 1<<32; frac -= 1 << 32 {
			s := float32(in[took])
			took++
			window[pos], window[pos+taps] = s, s
			if pos++; pos == taps {
				pos = 0
			}
		}
	}
	r.frac, r.pos = frac, pos
}

// dot is the filter's output: the sum of each coefficient times its input
// sample. It is the resampler's one hot loop, 32 multiplications for each
// output sample at 48 kHz. Under the race detector each load of it would be a
// call into the detector's runtime, which makes an hour of a call take a
// minute to simulate, so it is not instrumented, as the standard library's
// own arithmetic loops are not (crypto/internal/fips140/bigmod/nat.go). It
// only reads: the coefficients, which nothing writes after NewResampler, and
// the resampler's window, whose every write in Process is instrumented. It is
// not inlined, since //go:norace does not carry into the caller.
//
//go:norace
//go:noinline
func dot(coefs, window []float32) float32 {
	window = window[:len(coefs)]
	var y float32
	for j, c := range coefs {
		y += c * window[j]
	}
	return y
}

func sinc(x float64) float64 {
	if x == 0 {
		return 1
	}
	return math.Sin(math.Pi*x) / (math.Pi * x)
}

// blackman is the Blackman window over (-1, 1).
func blackman(u float64) float64 {
	if u <= -1 || u >= 1 {
		return 0
	}
	return 0.42 + 0.5*math.Cos(math.Pi*u) + 0.08*math.Cos(2*math.Pi*u)
}
