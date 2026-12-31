package phone

import (
	"fmt"
	"math"
	"math/rand/v2"
	"testing"
	"time"
)

// The tests of the microphone onset (round 7 of sjawhar/ghost-wispr #361,
// lane C, INFRA-10431): the speech runs of the page's microphone audio, the
// clock that stamps them, and the rule that times a yes by them. Their
// helpers start with on.

// onT0 is when each test's microphone audio begins.
var onT0 = time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

// onAt is when sample i of a stream that began at onT0 was heard.
func onAt(i int) time.Time {
	return onT0.Add(time.Duration(i) * time.Second / MicRate)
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

// onFeed gives m sig in 20 ms frames, one a message, each arriving at
// arrive(k), k its index.
func onFeed(m *micOnset, sig []float64, arrive func(k int) time.Time) {
	for k := range len(sig) / micFrame {
		pcm := make([]int16, micFrame)
		for i := range pcm {
			pcm[i] = int16(max(-32768, min(32767, math.Round(sig[k*micFrame+i]))))
		}
		m.take(arrive(k), [][]int16{pcm})
	}
}

// onOnTime is the arrival of frame k of a page that sends each frame as
// soon as it is whole, with no delay: its stamps are its samples' times.
func onOnTime(k int) time.Time {
	return onT0.Add(time.Duration(k+1) * micFrameTime)
}

// onRoom is d of a room's noise at -60 dBFS, from rng.
func onRoom(rng *rand.Rand, d time.Duration) []float64 {
	sig := make([]float64, onSamples(d))
	onAdd(sig, rng, -60, 0, len(sig))
	return sig
}

// onStarts is the start of each run m found, stamped.
func onStarts(m *micOnset) []time.Time {
	var out []time.Time
	for _, s := range m.spans() {
		out = append(out, s.start)
	}
	return out
}

// onEarly reports how far before want the one run m found starts, and an
// error when m found none or more than one.
func onEarly(m *micOnset, want time.Time) (time.Duration, error) {
	starts := onStarts(m)
	if len(starts) != 1 {
		return 0, fmt.Errorf("found %d speech runs (%v); want one", len(starts), starts)
	}
	return want.Sub(starts[0]), nil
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
			m := newMicOnset(micRule)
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
			f := newMicOnset(faulty)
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
	m := newMicOnset(micRule)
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
	f := newMicOnset(flat)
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
	m := newMicOnset(micRule)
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
	f := newMicOnset(stiff)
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
			m := newMicOnset(micRule)
			onFeed(m, sig, onOnTime)
			starts := onStarts(m)
			if len(starts) != tc.runs {
				t.Fatalf("found %d speech runs (%v); want %d", len(starts), starts, tc.runs)
			}
			want := onAt(echo)
			if tc.runs == 2 {
				want = onAt(yes)
			}
			if why := onWithin(want.Sub(starts[len(starts)-1])); why != "" {
				t.Errorf("the last run starts %s", why)
			}
		})
	}
}

// TestALateBurstKeepsItsFramesStamps fails if frames that a 300 ms stall
// brings in one burst are stamped by when they came, not by their place in
// the stream (the brief's stamp test): the speech in them must start at
// the stream's start, 30 ms of delay, and 55 frames, exactly. The control,
// stamps by arrival (a base taken over no history, baseWindow 0), puts it
// 300 ms later.
func TestALateBurstKeepsItsFramesStamps(t *testing.T) {
	const delay, stall = 30 * time.Millisecond, 300 * time.Millisecond
	arrive := func(k int) time.Time {
		if k < 50 {
			return onT0.Add(time.Duration(k+1)*micFrameTime + delay)
		}
		return onT0.Add(70*micFrameTime + delay + stall)
	}
	sig := func() []float64 {
		rng := rand.New(rand.NewPCG(5, 5))
		sig := onRoom(rng, 70*micFrameTime)
		onAdd(sig, rng, -20, 55*micFrame, len(sig))
		return sig
	}
	want := onT0.Add(delay + 55*micFrameTime)
	m := newMicOnset(micRule)
	onFeed(m, sig(), arrive)
	starts := onStarts(m)
	if len(starts) != 1 || !starts[0].Equal(want) {
		t.Fatalf("the speech in the burst starts at %v; want one run at %v, its place in the stream", starts, want)
	}
	byArrival := micRule
	byArrival.baseWindow = 0
	f := newMicOnset(byArrival)
	onFeed(f, sig(), arrive)
	if got := onStarts(f); len(got) != 1 || got[0].Sub(want) != stall {
		t.Errorf("control: stamped by arrival, the speech starts at %v; want %v, %v later", got, want.Add(stall), stall)
	}
}

// onYes is the microphone of a call whose proposal was audible to its end
// at end: a room's noise from 3 s before end to now, sent as the page does
// (onOnTime, with arrive's changes), with speech at -20 dBFS over each of
// spans (from and to, relative to end).
func onYes(end, now time.Duration, spans [][2]time.Duration, arrive func(k int) time.Time) *micOnset {
	rng := rand.New(rand.NewPCG(6, 6))
	sig := onRoom(rng, now)
	for _, s := range spans {
		onAdd(sig, rng, -20, onSamples(end+s[0]), onSamples(end+s[1]))
	}
	if arrive == nil {
		arrive = onOnTime
	}
	m := newMicOnset(micRule)
	onFeed(m, sig, arrive)
	return m
}

// TestAYesIsTimedByItsOneRunAfterTheEnd fails if the rule that times a yes
// against the audible end of what it answers (micOnset.judge, a 300 ms
// window) commits a yes it must not, or asks again for one it may commit
// (VoiceAgentFull's change 2 and decision 4): exactly one speech run with a
// frame at or after 1 s before the end, begun the window after the end,
// with frames over all of [end, now], commits; a run begun inside the
// window asks again, and is a yes begun too early when it began at or
// after the end; a run begun before the end, two runs (a short yes that
// ended just before the end, and a cough after it), a pause in the frames
// after the end, no frames near now, a stream that began after the end,
// and runs a transcript spent, ask again. The controls are the rows that
// commit: one run at 350 ms, and a yes that ended 1.1 s before the end
// with a cough at 400 ms, which only the cough counts for.
func TestAYesIsTimedByItsOneRunAfterTheEnd(t *testing.T) {
	const (
		end    = 3 * time.Second
		now    = 4500 * time.Millisecond
		window = 300 * time.Millisecond
		ms     = time.Millisecond
	)
	at := func(d time.Duration) time.Time { return onT0.Add(d) }
	for _, tc := range []struct {
		name   string
		spans  [][2]time.Duration
		arrive func(k int) time.Time
		now    time.Duration
		spend  bool
		ok     bool
		early  bool
	}{
		{name: "control: one run at 350 ms", spans: [][2]time.Duration{{350 * ms, 650 * ms}}, ok: true},
		{name: "one run at 250 ms", spans: [][2]time.Duration{{250 * ms, 550 * ms}}, early: true},
		{name: "one run from 100 ms before the end", spans: [][2]time.Duration{{-100 * ms, 300 * ms}}},
		{name: "two runs after the end", spans: [][2]time.Duration{{350 * ms, 550 * ms}, {900 * ms, 1100 * ms}}},
		{name: "a yes that ended 50 ms before the end, and a cough at 400 ms", spans: [][2]time.Duration{{-350 * ms, -50 * ms}, {400 * ms, 600 * ms}}},
		{name: "control: a yes that ended 1.1 s before the end, and a cough at 400 ms", spans: [][2]time.Duration{{-1400 * ms, -1100 * ms}, {400 * ms, 600 * ms}}, ok: true},
		{name: "frames held up 300 ms after the end", spans: [][2]time.Duration{{350 * ms, 650 * ms}}, arrive: func(k int) time.Time {
			if on := onOnTime(k); on.Before(at(end+200*ms)) || on.After(at(end+500*ms)) {
				return on
			}
			return at(end + 500*ms)
		}},
		{name: "no frames in the last 300 ms", spans: [][2]time.Duration{{350 * ms, 650 * ms}}, now: now + 300*ms},
		{name: "a stream begun after the end", spans: [][2]time.Duration{{350 * ms, 650 * ms}}, arrive: func(k int) time.Time {
			return onOnTime(k).Add(end + 100*ms)
		}, now: now + end + 100*ms},
		{name: "a run a transcript spent", spans: [][2]time.Duration{{350 * ms, 650 * ms}}, spend: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := onYes(end, now, tc.spans, tc.arrive)
			if tc.spend {
				m.spend()
			}
			to := now
			if tc.now != 0 {
				to = tc.now
			}
			v := m.judge(at(end), at(to), window)
			if v.ok != tc.ok || v.early != tc.early {
				t.Fatalf("judge = %+v; want ok %v, early %v", v, tc.ok, tc.early)
			}
			if !tc.ok && v.why == "" {
				t.Errorf("judge asks again with no reason: %+v", v)
			}
		})
	}
}

// TestAnUnmutedStreamStartsAgain fails if the stream of a page Sami muted
// for 5 s keeps its clock across the pause (micOnset.restart): its frames
// after the pause, stamped from before it, put a yes begun 350 ms after
// the end 5 s early, so it asks again. The controls: with no restart the
// yes is stamped 5 s early, so the check can fail; and an end before the
// restart asks again, as the stream began after it.
func TestAnUnmutedStreamStartsAgain(t *testing.T) {
	const (
		pause  = 5 * time.Second
		window = 300 * time.Millisecond
	)
	play := func(restart bool) *micOnset {
		rng := rand.New(rand.NewPCG(7, 7))
		m := newMicOnset(micRule)
		onFeed(m, onRoom(rng, 2*time.Second), onOnTime)
		if restart {
			m.restart()
		}
		after := onRoom(rng, 3*time.Second)
		onAdd(after, rng, -20, onSamples(1350*time.Millisecond), onSamples(1650*time.Millisecond))
		onFeed(m, after, func(k int) time.Time { return onOnTime(k + 100).Add(pause) })
		return m
	}
	end := onT0.Add(2*time.Second + pause + time.Second)
	now := onT0.Add(5*time.Second + pause)
	yes := end.Add(350 * time.Millisecond)
	m := play(true)
	if v := m.judge(end, now, window); !v.ok {
		t.Fatalf("after the restart, a yes 350 ms after the end asks again: %+v", v)
	}
	if v := m.judge(onT0.Add(time.Second), now, window); v.ok {
		t.Errorf("control: an end before the restart commits: %+v", v)
	}
	spans := play(false).spans()
	if len(spans) == 0 || !spans[len(spans)-1].start.Before(yes.Add(-4*time.Second)) {
		t.Errorf("control: with no restart, the runs are %+v; want the yes, begun at %v, stamped 5 s early", spans, yes)
	}
}
