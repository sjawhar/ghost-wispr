package phone

import (
	"fmt"
	"math"
	"math/rand/v2"
	"testing"
	"time"
)

// The tests of the microphone's speech runs on the page clock (round 7 of
// sjawhar/ghost-wispr #361, lane C; the page clock is round 9's, lane AB,
// INFRA-10431). Their helpers start with on.

// onAt is the page time of sample i of a stream that began at 0.
func onAt(i int) pageTime {
	return pageTime(time.Duration(i) * time.Second / MicRate)
}

// onSamples is the number of samples in d.
func onSamples(d time.Duration) int {
	return int(d * MicRate / time.Second)
}

// onAdd adds white noise of db dBFS RMS to sig from sample from to sample
// to: speech, echo or a room's noise, as an RMS detector hears them.
func onAdd(sig []float64, rng *rand.Rand, db float64, from, to int) {
	amp := 32768 * math.Pow(10, db/20) * math.Sqrt(3) // uniform noise on [-a, a] has an RMS of a/√3
	for i := max(from, 0); i < to && i < len(sig); i++ {
		sig[i] += amp * (2*rng.Float64() - 1)
	}
}

// onFeed gives m sig in 20 ms frames, frame k stamped at(k): its first
// sample's page time, or none.
func onFeed(m *micSpeech, sig []float64, at func(k int) (pageTime, bool)) {
	for k := range len(sig) / micFrame {
		pcm := make([]int16, micFrame)
		for i := range pcm {
			pcm[i] = int16(max(-32768, min(32767, math.Round(sig[k*micFrame+i]))))
		}
		stamp, ok := at(k)
		m.take(stamp, ok, pcm)
	}
}

// onOnTime is the page's stamp of frame k of a stream that began at 0.
func onOnTime(k int) (pageTime, bool) {
	return onAt(k * micFrame), true
}

// onRoom is d of a room's noise at -60 dBFS, from rng.
func onRoom(rng *rand.Rand, d time.Duration) []float64 {
	sig := make([]float64, onSamples(d))
	onAdd(sig, rng, -60, 0, len(sig))
	return sig
}

// onStarts is the start of each run m found, stamped.
func onStarts(m *micSpeech) []pageTime {
	var out []pageTime
	for _, s := range m.spans() {
		out = append(out, s.start)
	}
	return out
}

// onEarly reports how far before want the one run m found starts, and an
// error when m found none or more than one.
func onEarly(m *micSpeech, want pageTime) (time.Duration, error) {
	starts := onStarts(m)
	if len(starts) != 1 {
		return 0, fmt.Errorf("found %d speech runs (%v); want one", len(starts), starts)
	}
	return want.sub(starts[0]), nil
}

// onWithin reports why early, how far before the true start a run was
// estimated to start, is not within the brief's bound: never later than
// the true start, and at most two frames earlier.
func onWithin(early time.Duration) string {
	switch {
	case early < 0:
		return fmt.Sprintf("%v after the true start", -early)
	case early > 2*micFrameTime:
		return fmt.Sprintf("%v before the true start, more than two frames", early)
	}
	return ""
}

// TestTheOnsetIsNeverLaterThanTheSpeech fails if speech at -20 dBFS after a
// room's noise at -60 dBFS is estimated to start after its first sample,
// or more than two frames before it, wherever in its 20 ms frame it
// begins (the brief's detector test). The control: a rule that walks a run
// back over any frame above the floor less 10 dB (walkDB -10) puts the
// start far earlier, so the bound can fail.
func TestTheOnsetIsNeverLaterThanTheSpeech(t *testing.T) {
	for _, offset := range []int{0, 80, 160, 240, 300} {
		t.Run(fmt.Sprintf("speech %d samples into its frame", offset), func(t *testing.T) {
			sig := func() []float64 {
				rng := rand.New(rand.NewPCG(1, uint64(offset)))
				sig := onRoom(rng, 2*time.Second)
				onAdd(sig, rng, -20, 50*micFrame+offset, len(sig))
				return sig
			}
			start := onAt(50*micFrame + offset)
			m := newMicSpeech(micRule)
			onFeed(m, sig(), onOnTime)
			early, err := onEarly(m, start)
			if err != nil {
				t.Fatal(err)
			}
			if why := onWithin(early); why != "" {
				t.Errorf("the run starts %s", why)
			}
			faulty := micRule
			faulty.walkDB = -10
			f := newMicSpeech(faulty)
			onFeed(f, sig(), onOnTime)
			if early, err := onEarly(f, start); err == nil && onWithin(early) == "" {
				t.Errorf("control: a run walked back over the room's noise starts %v before the speech, within the bound", early)
			}
		})
	}
}

// TestAnEchoBelowTheSpeechDoesNotHideItsStart fails if residual echo 30 dB
// below Sami's speech, playing since before he spoke, moves the estimated
// start of his speech earlier than two frames or later than its first
// sample (the brief's echo test): the floor rises to the echo, so the run
// is not walked back over it. The control: a floor that never rises
// (floorRise 0) walks the run back over the echo.
func TestAnEchoBelowTheSpeechDoesNotHideItsStart(t *testing.T) {
	sig := func() []float64 {
		rng := rand.New(rand.NewPCG(2, 2))
		sig := onRoom(rng, 3*time.Second)
		onAdd(sig, rng, -52, 25*micFrame, len(sig))
		onAdd(sig, rng, -22, 100*micFrame+120, len(sig))
		return sig
	}
	start := onAt(100*micFrame + 120)
	m := newMicSpeech(micRule)
	onFeed(m, sig(), onOnTime)
	early, err := onEarly(m, start)
	if err != nil {
		t.Fatal(err)
	}
	if why := onWithin(early); why != "" {
		t.Errorf("with echo 30 dB below the speech, the run starts %s", why)
	}
	flat := micRule
	flat.floorRise = 0
	f := newMicSpeech(flat)
	onFeed(f, sig(), onOnTime)
	if early, err := onEarly(f, start); err == nil && onWithin(early) == "" {
		t.Errorf("control: with a floor that never rises, the run starts %v before the speech, within the bound", early)
	}
}

// TestASoftRiseIsWalkedBack fails if the start of speech that rises from
// 9 dB above the floor for 60 ms (three frames below the speech threshold)
// is not walked back to the rise (the brief's soft-rise test). The control,
// the brief's planted fault: a rule that walks back over nothing (walkDB
// +Inf) reports the first loud frame, 60 ms after the rise.
func TestASoftRiseIsWalkedBack(t *testing.T) {
	sig := func() []float64 {
		rng := rand.New(rand.NewPCG(3, 3))
		sig := onRoom(rng, 2*time.Second)
		onAdd(sig, rng, -51, 50*micFrame, 53*micFrame)
		onAdd(sig, rng, -20, 53*micFrame, len(sig))
		return sig
	}
	rise := onAt(50 * micFrame)
	m := newMicSpeech(micRule)
	onFeed(m, sig(), onOnTime)
	early, err := onEarly(m, rise)
	if err != nil {
		t.Fatal(err)
	}
	if why := onWithin(early); why != "" {
		t.Errorf("the run starts %s of the soft rise", why)
	}
	stiff := micRule
	stiff.walkDB = math.Inf(1)
	f := newMicSpeech(stiff)
	onFeed(f, sig(), onOnTime)
	if early, err := onEarly(f, rise); err == nil && onWithin(early) == "" {
		t.Errorf("control: a run never walked back starts %v before the soft rise, within the bound", early)
	}
}

// TestAPauseLongerThanTheHangSplitsTheRuns fails if Sami's yes, 400 ms
// after the end of a loud sound (an echo at -35 dBFS for 500 ms), is not a
// run of its own that starts with it: a run stays open 300 ms after its
// last speech frame (micHang). The control: 200 ms after, the yes joins the
// sound's run, which starts with the sound.
func TestAPauseLongerThanTheHangSplitsTheRuns(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pause time.Duration
		runs  int
	}{
		{"a pause of 400 ms", 400 * time.Millisecond, 2},
		{"control: a pause of 200 ms", 200 * time.Millisecond, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rng := rand.New(rand.NewPCG(4, 4))
			sig := onRoom(rng, 3*time.Second)
			echo := onSamples(time.Second)
			yes := echo + onSamples(500*time.Millisecond+tc.pause)
			onAdd(sig, rng, -35, echo, echo+onSamples(500*time.Millisecond))
			onAdd(sig, rng, -20, yes, yes+onSamples(300*time.Millisecond))
			m := newMicSpeech(micRule)
			onFeed(m, sig, onOnTime)
			starts := onStarts(m)
			if len(starts) != tc.runs {
				t.Fatalf("found %d speech runs (%v); want %d", len(starts), starts, tc.runs)
			}
			want := onAt(echo)
			if tc.runs == 2 {
				want = onAt(yes)
			}
			if why := onWithin(want.sub(starts[len(starts)-1])); why != "" {
				t.Errorf("the last run starts %s", why)
			}
		})
	}
}

// TestTheStampsPlaceEachFrame fails if a frame is placed by when it came,
// not by the page's stamp of it: frames that a 300 ms stall brings in one
// burst keep their place (Sol's eighth review, finding 1: the server's
// clock moved a yes that overlapped the end 480 ms late). Their speech
// starts at its sample's page time, and at places a sample by its frame's
// stamp. The control: a stamp 300 ms late moves the run 300 ms.
func TestTheStampsPlaceEachFrame(t *testing.T) {
	sig := func() []float64 {
		rng := rand.New(rand.NewPCG(5, 5))
		sig := onRoom(rng, 70*micFrameTime)
		onAdd(sig, rng, -20, 55*micFrame, len(sig))
		return sig
	}
	want := onAt(55 * micFrame)
	m := newMicSpeech(micRule)
	onFeed(m, sig(), onOnTime)
	if starts := onStarts(m); len(starts) != 1 || starts[0] != want {
		t.Fatalf("the speech starts at %v; want one run at %v, its page time", starts, want)
	}
	if at, ok := m.at(10, 160); !ok || at != onAt(10*micFrame+160) {
		t.Errorf("sample 160 of frame 10 is at %v (%t); want %v", at, ok, onAt(10*micFrame+160))
	}
	late := newMicSpeech(micRule)
	onFeed(late, sig(), func(k int) (pageTime, bool) { at, _ := onOnTime(k); return at.add(300 * time.Millisecond), true })
	if got := onStarts(late); len(got) != 1 || got[0].sub(want) != 300*time.Millisecond {
		t.Errorf("control: stamped 300 ms late, the speech starts at %v; want %v", got, want.add(300*time.Millisecond))
	}
}

// TestAPauseInTheStampsBreaksTheStream fails if the frames after a 5 s
// pause in the microphone audio (Sami muted) join a run from before it,
// if a frame with no stamp joins one, or if gapIn does not report the
// pause: a yes cannot be placed over audio that never came. The control:
// the same audio with no pause is one run, and gapIn reports nothing.
func TestAPauseInTheStampsBreaksTheStream(t *testing.T) {
	speech := func(pause time.Duration, unstamped bool) *micSpeech {
		rng := rand.New(rand.NewPCG(7, 7))
		sig := onRoom(rng, 2*time.Second)
		onAdd(sig, rng, -20, onSamples(1700*time.Millisecond), len(sig))
		m := newMicSpeech(micRule)
		onFeed(m, sig, onOnTime)
		after := onRoom(rng, time.Second)
		onAdd(after, rng, -20, 0, onSamples(300*time.Millisecond))
		onFeed(m, after, func(k int) (pageTime, bool) {
			if unstamped && k < 5 {
				return 0, false
			}
			at, _ := onOnTime(k + 100)
			return at.add(pause), true
		})
		return m
	}
	if n := len(speech(5*time.Second, false).spans()); n != 2 {
		t.Errorf("speech before and after a 5 s pause is %d runs, want 2", n)
	}
	if gap := speech(5*time.Second, false).gapIn(onAt(0), onAt(onSamples(7500*time.Millisecond))); gap == "" {
		t.Error("gapIn reports no pause over a 5 s pause in the microphone audio")
	}
	if n := len(speech(0, true).spans()); n != 2 {
		t.Errorf("speech on either side of frames with no stamp is %d runs, want 2", n)
	}
	m := speech(0, false)
	if n := len(m.spans()); n != 1 {
		t.Errorf("control: speech with no pause is %d runs, want 1", n)
	}
	if gap := m.gapIn(onAt(0), onAt(onSamples(2500*time.Millisecond))); gap != "" {
		t.Errorf("control: gapIn reports %q over audio with no pause", gap)
	}
}

// TestARunWhoseStartIsPrunedKeepsItsPlace fails if a speech run that began
// more than micKeep before the newest frame, and ended after that line,
// counts as speech in a window it never reached: in the live set on
// dd3bf86 (act w3) "Answer option two.", said 55 s before a proposal's end,
// counted as speech in the second before that end, and Sami's yes was asked
// again. The controls: the same run still counts in a window it lies in,
// and a run inside the second before the end counts.
func TestARunWhoseStartIsPrunedKeepsItsPlace(t *testing.T) {
	feed := func(extra bool) *micSpeech {
		rng := rand.New(rand.NewPCG(11, 11))
		sig := onRoom(rng, micKeep+1500*time.Millisecond)
		onAdd(sig, rng, -20, onSamples(time.Second), onSamples(2500*time.Millisecond))
		if extra {
			onAdd(sig, rng, -20, onSamples(micKeep+300*time.Millisecond), onSamples(micKeep+600*time.Millisecond))
		}
		m := newMicSpeech(micRule)
		onFeed(m, sig, onOnTime)
		return m
	}
	end := onAt(onSamples(micKeep + time.Second))
	m := feed(false)
	if s, ok := m.stampLocked(0); ok {
		t.Fatalf("setup: the first frame's stamp %v is still kept; the test needs it pruned", s)
	}
	if n := m.speechIn(end.add(-micLookback), end); n != 0 {
		t.Errorf("a run from 1.0 s to 2.5 s counts as speech in [%.1f s, %.1f s): %d runs, want 0", end.add(-micLookback).sec(), end.sec(), n)
	}
	if n := m.speechIn(onAt(onSamples(1200*time.Millisecond)), onAt(onSamples(2*time.Second))); n != 1 {
		t.Errorf("control: the run from 1.0 s to 2.5 s counts %d times in [1.2 s, 2.0 s), want 1", n)
	}
	if n := feed(true).speechIn(end.add(-micLookback), end); n == 0 {
		t.Error("control: speech 0.7 s before the end counts no run in the second before it")
	}
}
