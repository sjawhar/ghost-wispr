package audio

import (
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"
)

// callMixFrame is one frame of the call mix: 20 ms at 24 kHz (C2 stream 1).
const callMixFrame = 480

// callEpoch is where a simulated call's clock starts.
var callEpoch = time.Unix(1_790_000_000, 0)

// callSim drives a call input through the Output's mixer on a simulated
// clock: one 10 ms frame at a time at rate, as a stream that never waits would
// take them, so that an hour of a call runs in seconds.
type callSim struct {
	o     *Output
	c     *CallInput
	rate  int
	frame []int16
	sum   []float32
	hist  int
	at    time.Duration // the simulated time of the next frame
}

func newCallSim(rate int, cfg CallInputConfig) *callSim {
	o := &Output{inputs: map[string]*outputInput{}, eventWake: make(chan struct{}, 1), wake: make(chan struct{}, 1)}
	n := rate * int(outputFrame/time.Millisecond) / 1000
	return &callSim{o: o, c: o.CallInput(cfg), rate: rate, frame: make([]int16, n), sum: make([]float32, n), hist: rate / 10}
}

// now is the simulated time of the next frame.
func (s *callSim) now() time.Time { return callEpoch.Add(s.at) }

// mix mixes the next frame and returns it.
func (s *callSim) mix() []int16 {
	s.o.mu.Lock()
	s.o.mixFrame(s.frame, s.sum, s.rate, s.hist, s.now())
	s.o.mu.Unlock()
	s.at += outputFrame
	return s.frame
}

// queue queues pcm, PCM16 at rate, on input as one playback, as a Write does
// but all at once.
func (s *callSim) queue(input string, pcm []byte, rate int) *outputInput {
	pb := s.o.Begin(input, nil)
	in := s.o.inputs[input]
	s.o.mu.Lock()
	defer s.o.mu.Unlock()
	in.setRate(rate)
	in.ring = make([]int16, len(pcm)/2)
	in.push(pb, pcm, 1, len(pcm)/2)
	return in
}

// callFrameOf is a frame of the call mix whose samples all hold v.
func callFrameOf(v int16) []int16 {
	f := make([]int16, callMixFrame)
	for i := range f {
		f[i] = v
	}
	return f
}

// callNoise is d of white Gaussian noise at 24 kHz whose RMS is dBFS, at a
// full scale of 32768; the same seed gives the same noise.
func callNoise(d time.Duration, dBFS float64, seed uint64) []int16 {
	r := rand.New(rand.NewPCG(seed, 2))
	sigma := 32768 * math.Pow(10, dBFS/20)
	pcm := make([]int16, int(24000*d/time.Second))
	for i := range pcm {
		pcm[i] = int16(max(math.MinInt16, min(math.MaxInt16, math.Round(r.NormFloat64()*sigma))))
	}
	return pcm
}

// TestCallInputStartsAtTheTargetDepth fails if the call plays before its
// jitter buffer holds the target and a frame, or waits once it does: each
// frame of the call, the first included, must wait the target from its
// arrival to its playback. The bridge's frames come every 20 ms from 0, so
// the speaker plays silence until the target, and the call's first sample at
// the start of the mix frame there.
func TestCallInputStartsAtTheTargetDepth(t *testing.T) {
	for _, target := range []time.Duration{80 * time.Millisecond, 120 * time.Millisecond} {
		t.Run(fmt.Sprint(target), func(t *testing.T) {
			s := newCallSim(48000, CallInputConfig{TargetDepth: target})
			var seq uint32
			started := false
			for s.at < time.Second {
				if s.at%(20*time.Millisecond) == 0 {
					s.c.Push(seq, callFrameOf(1000))
					seq++
				}
				held := s.c.Depth()
				at := s.at
				first := slices.IndexFunc(s.mix(), func(v int16) bool { return v != 0 })
				switch {
				case !started && first >= 0:
					if held != target+20*time.Millisecond {
						t.Fatalf("the call started at %v with %v held, want the %v target and a frame", at, held, target)
					}
					if at != target {
						t.Fatalf("the call started at %v, want %v: its first frame, which came at 0, waits the target", at, target)
					}
					if first > 64 {
						t.Fatalf("the call's first sample came %d samples into its first frame, want at its start", first)
					}
					started = true
				case !started && held >= target+20*time.Millisecond:
					t.Fatalf("at %v the buffer held %v, the %v target and a frame, and the mix gave silence", at, held, target)
				case started:
					if d := s.c.Depth(); d < target || d > target+20*time.Millisecond {
						t.Fatalf("at %v, after the start, the depth is %v; want from the %v target to it and a frame", at, d, target)
					}
				}
			}
			if !started {
				t.Fatal("the call never started")
			}
		})
	}
}

// callSkewRun feeds a call input, at the speaker's rate, frames of noise at
// -40 dBFS from a bridge whose clock runs skew(t) faster than the speaker's,
// each frame delayed on the way by up to 10 ms but in order, as the link's
// TCP keeps them, for d of the speaker's clock. Each mix frame, it calls each
// with the time and the depth after the mix.
func callSkewRun(s *callSim, skew func(t time.Duration) float64, d time.Duration, each func(at, depth time.Duration)) {
	noise := callNoise(10*time.Second, -40, 1)
	jitter := rand.New(rand.NewPCG(3, 4))
	var seq uint32
	var send, arrive float64 // seconds of the speaker's clock
	// next is when the next frame arrives: its send time and its delay,
	// after the frame before it.
	next := func() float64 { return max(arrive, send+jitter.Float64()*0.010) }
	at := next()
	for s.at < d {
		for at <= s.at.Seconds() {
			off := int(seq) * callMixFrame % len(noise)
			s.c.Push(seq, noise[off:off+callMixFrame])
			seq++
			arrive = at
			send += 0.020 / (1 + skew(time.Duration(send*float64(time.Second))))
			at = next()
		}
		s.mix()
		each(s.at, s.c.Depth())
	}
}

// TestCallInputHoldsTheDepthUnderSkewInNoise fails if the drift control does
// not hold the call's jitter buffer within 40 ms of its target, after the
// first 10 s, through one hour of continuous noise at -40 dBFS from a bridge
// whose clock runs 300 ppm fast for half an hour and then 300 ppm slow, or if
// it holds it by dropping or repeating audio. Without drift control, 300 ppm
// moves the depth by 40 ms in 133 s.
func TestCallInputHoldsTheDepthUnderSkewInNoise(t *testing.T) {
	const target = 80 * time.Millisecond
	s := newCallSim(48000, CallInputConfig{TargetDepth: target})
	skew := func(at time.Duration) float64 {
		if at < 30*time.Minute {
			return 300e-6
		}
		return -300e-6
	}
	lo, hi := time.Duration(math.MaxInt64), time.Duration(0)
	var outside int
	var firstOutside time.Duration
	callSkewRun(s, skew, time.Hour, func(at, depth time.Duration) {
		if at <= 10*time.Second {
			return
		}
		lo, hi = min(lo, depth), max(hi, depth)
		if (depth - target).Abs() > 40*time.Millisecond {
			if outside == 0 {
				firstOutside = at
			}
			outside++
		}
	})
	t.Logf("after the first 10 s, the depth stayed within [%v, %v] of the %v target", lo, hi, target)
	if outside > 0 {
		t.Fatalf("the depth left %v ± 40 ms in %d mix frames, first at %v; it stayed within [%v, %v]", target, outside, firstOutside, lo, hi)
	}
	if st := s.c.Stats(); st.DroppedSamples != 0 || st.Underruns != 0 || st.Missing != 0 || st.Late != 0 || st.Restarts != 0 {
		t.Fatalf("stats = %+v; the drift control must hold the depth without dropping a sample, missing a frame or running out", st)
	}
}

// TestCallInputWithAFixedCorrectionHasNoDriftControl fails if a call input
// made with a FixedCorrection ever plays at another correction: the Pi's
// callfault build's skew_no_drift plays the call mix 300 ppm slow with the
// drift control off, so that c-rate-drift's control sees the depth leave its
// bound (plan C8). From a bridge whose clock is the speaker's, its depth must
// leave the target ± 40 ms and reach the buffer's 300 ms bound, where the
// oldest audio drops, within 20 minutes (300 ppm moves it 220 ms in 12.2
// minutes). The control, the same call with no FixedCorrection, holds the
// depth and drops nothing.
func TestCallInputWithAFixedCorrectionHasNoDriftControl(t *testing.T) {
	const target = 80 * time.Millisecond
	sameClock := func(time.Duration) float64 { return 0 }
	for _, tc := range []struct {
		name  string
		fixed float64
	}{
		{"a fixed correction of -300 ppm", -300e-6},
		{"control: the drift control", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCallSim(48000, CallInputConfig{TargetDepth: target, FixedCorrection: tc.fixed})
			var hi, firstOutside time.Duration
			callSkewRun(s, sameClock, 20*time.Minute, func(at, depth time.Duration) {
				if tc.fixed != 0 && s.c.rs.Correction() != tc.fixed {
					t.Fatalf("at %v the correction is %+.1f ppm, want the fixed %+.1f ppm", at, s.c.rs.Correction()*1e6, tc.fixed*1e6)
				}
				hi = max(hi, depth)
				if at > 10*time.Second && firstOutside == 0 && (depth-target).Abs() > 40*time.Millisecond {
					firstOutside = at
				}
			})
			st := s.c.Stats()
			t.Logf("the depth rose to %v, first outside %v ± 40 ms at %v; %d samples (%d frames) of audio dropped", hi, target, firstOutside, st.DroppedSamples, st.Dropped)
			if tc.fixed == 0 {
				if firstOutside != 0 || st.DroppedSamples != 0 {
					t.Fatalf("with the drift control the depth left %v ± 40 ms at %v and %d samples dropped", target, firstOutside, st.DroppedSamples)
				}
				return
			}
			if firstOutside == 0 || hi < 290*time.Millisecond || st.DroppedSamples == 0 {
				t.Fatalf("with the fixed correction the depth rose to %v and %d samples dropped; want it past %v + 40 ms and at the 300 ms bound, dropping", hi, st.DroppedSamples, target)
			}
		})
	}
}

// TestCallInputCorrectsAtMost500ppm fails if the drift control ever sets the
// call input's correction beyond ±500 ppm, or the call input takes the call
// mix more than 500 ppm off the speaker's clock over any 10 s, through a
// bridge 5000 ppm fast and then 5000 ppm slow. It also fails if the
// correction never reaches its bound both ways, and if the buffer keeps up:
// a control without the bound would follow the bridge, and then the buffer
// would neither drop audio while fast nor run dry while slow.
func TestCallInputCorrectsAtMost500ppm(t *testing.T) {
	s := newCallSim(48000, CallInputConfig{})
	skew := func(at time.Duration) float64 {
		if at < 2*time.Minute {
			return 5000e-6
		}
		return -5000e-6
	}
	read := func() uint64 { st := s.c.Stats(); return st.Played + st.Waited }
	last := read()
	var hi, lo float64
	var dropped uint64
	callSkewRun(s, skew, 4*time.Minute, func(at, _ time.Duration) {
		c := s.c.rs.Correction()
		if math.Abs(c) > 500e-6 {
			t.Fatalf("at %v the correction is %+.1f ppm, beyond ±500 ppm", at, c*1e6)
		}
		hi, lo = max(hi, c), min(lo, c)
		if at == 2*time.Minute {
			dropped = s.c.Stats().DroppedSamples
		}
		if at%(10*time.Second) != 0 {
			return
		}
		took := read()
		rate := float64(took-last)/(10*24000) - 1
		last = took
		if math.Abs(rate) > 510e-6 {
			t.Fatalf("over the 10 s to %v the call input took the call mix at %+.0f ppm, beyond ±500 ppm", at, rate*1e6)
		}
	})
	if hi != 500e-6 || lo != -500e-6 {
		t.Fatalf("the correction ran from %+.1f to %+.1f ppm; want it at each 500 ppm bound", lo*1e6, hi*1e6)
	}
	if st := s.c.Stats(); dropped == 0 || st.Underruns == 0 {
		t.Fatalf("stats = %+v, %d samples dropped while fast; a bridge 5000 ppm off must outrun the bound both ways", st, dropped)
	}
}

// TestCallInputDropsTheOldestBeyond300ms fails if the call input holds more
// than 300 ms, or drops anything but the oldest audio to stay within it. The
// call starts at its target and a frame, five frames of 20 ms; once 10 ms of
// the first has played, sixteen more come at once. The buffer keeps its
// newest 300 ms: the rest of the frame under way and the five after it go,
// and the speaker plays the newest fifteen in order, and then silence. (A
// burst at a start drops down to the target and a frame instead.)
func TestCallInputDropsTheOldestBeyond300ms(t *testing.T) {
	s := newCallSim(48000, CallInputConfig{})
	for k := range 5 {
		s.c.Push(uint32(k), callFrameOf(int16(100*(k+1))))
	}
	s.mix() // playback starts, and takes 10 ms of the first frame
	for k := 5; k < 21; k++ {
		s.c.Push(uint32(k), callFrameOf(int16(100*(k+1))))
	}
	if d := s.c.Depth(); d != 300*time.Millisecond {
		t.Fatalf("depth = %v after 320 ms came at once over the 90 ms held, want 300 ms", d)
	}
	if st := s.c.Stats(); st.Dropped != 5 || st.DroppedSamples != 5*callMixFrame+callMixFrame/2 {
		t.Fatalf("dropped = %d frames, %d samples; want the rest of the first frame and the five after it: 5 frames, 2640 samples", st.Dropped, st.DroppedSamples)
	}
	var stream []int16
	for range 50 {
		stream = append(stream, s.mix()...)
	}
	// Each frame of the call mix is 960 samples at 48 kHz: read each near
	// its middle, away from the filter's edges. The resampler's output lags
	// what it takes by half its 32 taps, so the stream after the burst
	// starts 32 samples before the first frame kept.
	for k := range 15 {
		if got, want := stream[480+960*k], int16(100*(k+7)); got != want {
			t.Fatalf("frame %d of what played after the burst holds %d, want %d: the oldest dropped and the rest in order", k, got, want)
		}
	}
	if tail := stream[960*15+96:]; slices.ContainsFunc(tail, func(v int16) bool { return v != 0 }) {
		t.Fatal("the call played on past the 300 ms it held")
	}
}

// TestCallInputPlaysSilenceWhenEmpty fails if the call input does not keep
// the speaker's stream open for the whole call, plays anything but silence
// when its jitter buffer is empty, or keeps the stream open after Close.
func TestCallInputPlaysSilenceWhenEmpty(t *testing.T) {
	stream := newFakeStream(48000)
	out := newTestOutput(t, OutputConfig{IdleClose: 50 * time.Millisecond}, &fakeOpener{streams: []*fakeStream{stream}})
	c := out.CallInput(CallInputConfig{})
	stream.waitWriting(t)
	time.Sleep(300 * time.Millisecond)
	if stream.isClosed() || !silent(stream.samples()) {
		t.Fatalf("with no frame yet, the stream is closed %t and silent %t; want open and silent", stream.isClosed(), silent(stream.samples()))
	}
	for k := range 5 { // 100 ms, over the 80 ms target
		c.Push(uint32(k), callFrameOf(1000))
	}
	waitFor(t, "the call to play and run out", func() bool {
		got := stream.samples()
		last := len(got) - 1
		for last >= 0 && got[last] == 0 {
			last--
		}
		return last >= 0 && len(got)-1-last > 48000*300/1000
	})
	got := stream.samples()
	if stream.isClosed() {
		t.Fatal("the stream closed while the call input was open")
	}
	if n := len(got) - len(slices.DeleteFunc(slices.Clone(got), func(v int16) bool { return v != 0 })); n < 4700 || n > 4900 {
		t.Fatalf("the stream played %d samples of the call, want its 100 ms (4800) once, and silence after", n)
	}
	if c.Depth() != 0 {
		t.Fatalf("depth = %v after the call ran out, want 0", c.Depth())
	}
	c.Close()
	waitFor(t, "the stream to close after Close", stream.isClosed)
}

// TestCallInputDucksUnderTheVoiceAndTheChime fails if the call does not play
// 10 dB down while the voice or the chime plays, or if its gain moves faster
// than a 9 ms ramp or slower than a 10 ms one at either end.
func TestCallInputDucksUnderTheVoiceAndTheChime(t *testing.T) {
	const callLevel, otherLevel = 10000, 2000
	ducked := int(math.Round(callLevel * float64(callDuckGain)))
	for _, input := range []string{InputVoice, InputChime} {
		t.Run(input, func(t *testing.T) {
			s := newCallSim(48000, CallInputConfig{})
			var seq uint32
			var callPart []int
			var other *outputInput
			start := -1
			for s.at < time.Second {
				if s.at%(20*time.Millisecond) == 0 {
					s.c.Push(seq, callFrameOf(callLevel))
					seq++
				}
				if s.at == 500*time.Millisecond {
					other = s.queue(input, constant(48000, 100*time.Millisecond, otherLevel), 48000)
					start = len(callPart)
				}
				frame := s.mix()
				for i, v := range frame {
					p := int(v)
					if other != nil {
						p -= int(math.Round(float64(other.contrib[i])))
					}
					callPart = append(callPart, p)
				}
			}
			end := start + 4800 // the input's 100 ms
			before := callPart[start-4800 : start]
			if slices.ContainsFunc(before, func(v int) bool { return v != callLevel }) {
				t.Fatalf("before the %s the call played %v, want %d throughout", input, before[:8], callLevel)
			}
			if down := callPart[start+479]; down != ducked {
				t.Fatalf("10 ms into the %s the call plays at %d, want %d (10 dB down)", input, down, ducked)
			}
			if slices.ContainsFunc(callPart[start+480:end], func(v int) bool { return v != ducked }) {
				t.Fatalf("under the %s the call left %d (10 dB down)", input, ducked)
			}
			if callPart[start] == ducked {
				t.Fatalf("the call was all the way down at the %s's first sample: no ramp", input)
			}
			if up := callPart[end+479]; up != callLevel {
				t.Fatalf("10 ms after the %s the call plays at %d, want %d", input, up, callLevel)
			}
			if callPart[end] == callLevel {
				t.Fatalf("the call was all the way up at the first sample after the %s: no ramp", input)
			}
			step := (callLevel - ducked) / 432
			for i := start - 1; i < end+960; i++ {
				if d := callPart[i+1] - callPart[i]; d > step || d < -step {
					t.Fatalf("the call jumps from %d to %d at sample %d of the %s, more than the %d a 9 ms ramp allows: a click", callPart[i], callPart[i+1], i-start, input, step)
				}
			}
		})
	}
}

// TestCallInputReportsWhenItWasAudible fails if Level does not say whether a
// 20 ms frame of the call above -50 dBFS played between two times: noise at
// -40 dBFS for a second is audible, silence and noise at -60 dBFS are not,
// and a window that touches the end of the loud second is.
func TestCallInputReportsWhenItWasAudible(t *testing.T) {
	s := newCallSim(48000, CallInputConfig{})
	loud, quiet := callNoise(time.Second, -40, 5), callNoise(time.Second, -60, 6)
	var seq uint32
	for s.at < 4*time.Second {
		if s.at%(20*time.Millisecond) == 0 {
			k := int(seq%50) * callMixFrame
			switch {
			case s.at < time.Second:
				s.c.Push(seq, loud[k:k+callMixFrame])
			case s.at < 2*time.Second:
				s.c.Push(seq, make([]int16, callMixFrame))
			default:
				s.c.Push(seq, quiet[k:k+callMixFrame])
			}
			seq++
		}
		s.mix()
	}
	// Each frame plays the 80 ms target after it came.
	at := callEpoch.Add
	level := s.c.Level()
	for _, tc := range []struct {
		name     string
		from, to time.Duration
		want     bool
	}{
		{"in the loud second", 300 * time.Millisecond, 500 * time.Millisecond, true},
		{"in the silent second", 1300 * time.Millisecond, 1900 * time.Millisecond, false},
		{"in the quiet second, at -60 dBFS", 2300 * time.Millisecond, 3900 * time.Millisecond, false},
		{"across the loud second's end", 1050 * time.Millisecond, 1500 * time.Millisecond, true},
		{"before the call", -time.Second, 50 * time.Millisecond, false},
	} {
		if got := level.AudibleBetween(at(tc.from), at(tc.to)); got != tc.want {
			t.Errorf("%s (%v to %v): audible %t, want %t", tc.name, tc.from, tc.to, got, tc.want)
		}
	}
}

// TestCallInputPlaysAgainWhatACancelTookBack fails if a Cancel of the voice
// during a call leaves a gap in the call: the stream's take-back replays the
// call's part of what the device gave back, without the voice.
func TestCallInputPlaysAgainWhatACancelTookBack(t *testing.T) {
	const callLevel, voiceLevel = 1000, 2000
	s := newCallSim(48000, CallInputConfig{})
	var seq uint32
	for s.at < 300*time.Millisecond {
		if s.at%(20*time.Millisecond) == 0 {
			s.c.Push(seq, callFrameOf(callLevel))
			seq++
		}
		if s.at == 200*time.Millisecond {
			s.queue(InputVoice, constant(48000, 200*time.Millisecond, voiceLevel), 48000)
		}
		s.mix()
	}
	s.o.Cancel(InputVoice)
	redo := make([]int16, 1440) // the last 30 ms, under the voice
	s.o.retake(redo, s.sum)
	want := int16(math.Round(callLevel * float64(callDuckGain)))
	if slices.ContainsFunc(redo, func(v int16) bool { return v != want }) {
		t.Fatalf("the replay after the voice's Cancel played %v, want the call as it played under the voice, %d, without the voice", redo[:8], want)
	}
}

// TestCallInputRetriesAFailedStreamOnceASecond fails if a speaker that does
// not open during a call makes the Output try again at once, again and again:
// the call input stays queued for the whole call, so each try must wait. Once
// the speaker opens, the call plays.
func TestCallInputRetriesAFailedStreamOnceASecond(t *testing.T) {
	var mu sync.Mutex
	opens, fail := 0, true
	stream := newFakeStream(48000)
	out := NewOutput(OutputConfig{Open: func(string) (PlaybackStream, int, error) {
		mu.Lock()
		defer mu.Unlock()
		opens++
		if fail {
			return nil, 0, errors.New("no such device")
		}
		return stream, 48000, nil
	}})
	t.Cleanup(func() { _ = out.Close() })
	c := out.CallInput(CallInputConfig{})
	defer c.Close()
	time.Sleep(500 * time.Millisecond)
	mu.Lock()
	n := opens
	fail = false
	mu.Unlock()
	if n < 1 || n > 2 {
		t.Fatalf("in 500 ms the Output tried to open the speaker %d times, want 1 or 2: one try, then a wait", n)
	}
	stream.waitWriting(t)
}
