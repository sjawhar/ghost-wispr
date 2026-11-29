package audio

import (
	"slices"
	"sync"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/call"
)

// CallLevel tells whether the call was audible in the office: whether a
// 20 ms frame of it louder than -50 dBFS played between two times (C3). The
// voice supervisor's echo guard and the paused listener read it.
type CallLevel interface {
	AudibleBetween(from, to time.Time) bool
}

// CallInputConfig configures a CallInput.
type CallInputConfig struct {
	// TargetDepth is the jitter target, the setting call.jitter_target_ms:
	// the call plays once its jitter buffer holds this much, and the drift
	// control holds it there. 0 is call.DefaultJitterTarget.
	TargetDepth time.Duration
	// FixedCorrection, when not 0, turns the drift control off: the call
	// plays this fraction faster than the speaker's clock alone would take
	// it (call.Resampler.SetCorrection), from its start to its end. Only the
	// Pi's callfault build sets it, for its fault skew_no_drift, so that the
	// live check of the drift control (c-rate-drift) can be seen to fail.
	FixedCorrection float64
}

// callMixRate is the call mix's rate (C2 stream 1).
const callMixRate = 24000

// callDuckGain is the call's gain while the voice or the chime input plays:
// 10 dB down, so that Wispr stays clear over a remote voice, and a remote
// person who talks over Wispr stays audible (spec, "Limits").
const callDuckGain float32 = 0.31622777 // 10^(-10/20)

// callAudible is the RMS level, at PCM16's scale, over which a 20 ms frame of
// the call counts as audible: -50 dBFS, a first value that check
// c-never-wakes sets (spec, "Limits").
const callAudible = 32768 * 0.0031622777 // 10^(-50/20)

// callLevelFrame is the frame whose level CallLevel judges: 20 ms, two of the
// mixer's frames.
const callLevelFrame = 2 * outputFrame

// callLevelKept is how many audible 20 ms frames the call's level keeps: 30 s
// of audible call, far more than the 2 s the echo guard looks back.
const callLevelKept = 1500

// CallInput is the call's input of an Output (Output.CallInput): the call mix,
// which the link's reader pushes in frames of 20 ms, played on the speaker
// with the Output's other inputs. Its methods are safe to call from any
// goroutine.
type CallInput struct {
	out *Output
	// jmu guards jitter and closed: Push runs on the link's reader, and the
	// mixer reads the buffer.
	jmu    sync.Mutex
	jitter *call.JitterBuffer
	closed bool

	// The rest is the mixer's, under the Output's mu.
	drift   *call.DriftControl
	fixed   float64 // CallInputConfig.FixedCorrection; 0 runs the drift control
	rs      *call.Resampler
	in      []int16   // the input samples of the frame being mixed
	contrib []float32 // its part in the frame being mixed
	// history is its part in the stream's last positions, a ring that ends
	// at histPos, for a replay after a Cancel or a discard (retake).
	history []float32
	histPos int
	gain    float32 // its gain at the end of the last frame mixed: 1, or callDuckGain
	// sumSq adds up the squares of what it played in the 20 ms frame under
	// way, which began with the mixer's frame at levelAt; levelHalf says
	// that first half is in.
	sumSq     float64
	levelAt   time.Time
	levelHalf bool
	level     *callLevel
}

// CallInput adds the call's input to the Output. It is a pull input: at each
// 10 ms frame, the mixer takes 10 ms of the call from its jitter buffer
// (call.JitterBuffer), through a resampler from the call mix's 24 kHz to the
// stream's rate whose ratio a drift control corrects (call.DriftControl), so
// the Output's 200 ms input queue adds no delay and the speaker's clock never
// runs the buffer dry or full. An empty buffer plays silence. The input counts
// as queued until Close, so the stream stays open for the whole call. It plays
// 10 dB down while the voice or the chime input plays, with 10 ms ramps. A
// Cancel's replay plays its part again, as any input's; it starts no speech
// (SpeechEvent), since it is not Wispr's.
func (o *Output) CallInput(cfg CallInputConfig) *CallInput {
	jitter := call.NewJitterBuffer(callMixRate, call.FrameSamples(call.StreamCallMix), cfg.TargetDepth)
	c := &CallInput{
		out: o, jitter: jitter, drift: call.NewDriftControl(jitter.MeanTarget()), fixed: cfg.FixedCorrection,
		gain: 1, level: &callLevel{},
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		c.closed = true
		return c
	}
	o.calls = append(o.calls, c)
	signal(o.wake)
	return c
}

// Push takes the call mix's frame seq: 20 ms, 480 samples at 24 kHz (C2
// stream 1), copied, so the caller may reuse pcm. It never waits for the
// mixer. After Close it does nothing.
func (c *CallInput) Push(seq uint32, pcm []int16) {
	c.jmu.Lock()
	defer c.jmu.Unlock()
	if !c.closed {
		c.jitter.Push(seq, pcm)
	}
}

// Depth is how much of the call the jitter buffer holds ahead of what plays.
func (c *CallInput) Depth() time.Duration {
	c.jmu.Lock()
	defer c.jmu.Unlock()
	return c.jitter.Depth()
}

// Stats counts what the jitter buffer did with the call's frames: late,
// repeated and missing frames, the audio dropped at its 300 ms bound, in
// samples and whole frames, and runs dry.
func (c *CallInput) Stats() call.JitterStats {
	c.jmu.Lock()
	defer c.jmu.Unlock()
	return c.jitter.Stats()
}

// Level tells whether the call was audible between two times.
func (c *CallInput) Level() CallLevel { return c.level }

// Close takes the call's input out of the Output: what its jitter buffer
// holds does not play, and the stream closes once nothing else has been
// queued for IdleClose. It may be called more than once.
func (c *CallInput) Close() {
	c.jmu.Lock()
	c.closed = true
	c.jmu.Unlock()
	o := c.out
	o.mu.Lock()
	defer o.mu.Unlock()
	o.calls = slices.DeleteFunc(o.calls, func(x *CallInput) bool { return x == c })
}

// mix adds the call's next frame to sum, at rate: len(sum) samples, 10 ms of
// the stream. It takes the input samples the resampler needs from the jitter
// buffer, resamples them, and then gives the drift control the buffer's mean
// depth over the frame: a new correction applies from the next frame, so the
// resampler takes exactly what was read. With a fixed correction, no drift
// control runs. It moves its gain over the frame from where it was to 10 dB
// down while down, else to full. It keeps its part in history and the level
// of what it played. It allocates only when the stream's rate or frame
// changes. The caller holds the Output's mu.
func (c *CallInput) mix(sum []float32, rate, hist int, down bool, now time.Time) {
	n := len(sum)
	if c.rs == nil || c.rs.To() != rate {
		c.rs = call.NewResampler(callMixRate, rate)
		if c.fixed != 0 {
			c.rs.SetCorrection(c.fixed)
		} else {
			c.rs.SetCorrection(c.drift.Correction())
		}
		c.in = nil
	}
	if len(c.contrib) != n || len(c.history) != hist || c.in == nil {
		c.contrib, c.history, c.histPos = make([]float32, n), make([]float32, hist), 0
		c.in = make([]int16, c.rs.MaxNeed(n))
	}
	need := c.rs.Need(n)
	c.jmu.Lock()
	before := c.jitter.Depth()
	c.jitter.Read(c.in[:need])
	after, playing := c.jitter.Depth(), c.jitter.Playing()
	c.jmu.Unlock()
	c.rs.Process(c.contrib, c.in[:need])
	switch {
	case c.fixed != 0:
		// The fixed correction holds: no drift control (skew_no_drift).
	case !playing:
		// Waiting to start: the depth says nothing of the clocks.
		c.drift.Hold()
	case c.drift.Observe((before+after)/2, outputFrame):
		c.rs.SetCorrection(c.drift.Correction())
	}
	from, to := c.gain, float32(1)
	if down {
		to = callDuckGain
	}
	c.gain = to
	contrib, history, pos, sumSq := c.contrib, c.history, c.histPos, c.sumSq
	for i, s := range contrib {
		v := s * (from + (to-from)*float32(i+1)/float32(n))
		contrib[i] = v
		sum[i] += v
		sumSq += float64(v) * float64(v)
		history[pos] = v
		if pos++; pos == hist {
			pos = 0
		}
	}
	c.histPos, c.sumSq = pos, sumSq
	// A 20 ms frame is two of the mixer's: once both are in, it counts as
	// audible if its RMS is over callAudible.
	if !c.levelHalf {
		c.levelAt, c.levelHalf = now, true
		return
	}
	if c.sumSq > callAudible*callAudible*float64(2*n) {
		c.level.record(c.levelAt)
	}
	c.sumSq, c.levelHalf = 0, false
}

// callLevel keeps when the call was audible: the start of each of the latest
// callLevelKept audible 20 ms frames, in the order they played. The mixer
// records them, and any goroutine reads them.
type callLevel struct {
	mu      sync.Mutex
	at      [callLevelKept]int64 // Unix nanoseconds, a ring that ends at next
	next, n int
}

// record adds an audible frame that began at at.
func (l *callLevel) record(at time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.at[l.next] = at.UnixNano()
	l.next = (l.next + 1) % callLevelKept
	l.n = min(l.n+1, callLevelKept)
}

// AudibleBetween reports whether a 20 ms frame of the call above -50 dBFS
// played between from and to: whether one lies across any of that time,
// timed from when the mixer took it. The room hears it later than that, by
// what the device holds, at most alsaBuffer (80 ms). It knows the last
// callLevelKept audible frames: 30 s of audible call.
func (l *callLevel) AudibleBetween(from, to time.Time) bool {
	f, t := from.UnixNano(), to.UnixNano()
	l.mu.Lock()
	defer l.mu.Unlock()
	for k := 1; k <= l.n; k++ {
		at := l.at[(l.next-k+callLevelKept)%callLevelKept]
		if at+int64(callLevelFrame) <= f {
			return false // it, and every frame before it, ended before from
		}
		if at <= t {
			return true
		}
	}
	return false
}
