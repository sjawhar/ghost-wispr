package audio

import (
	"math"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"weak"
)

// The tests here cut playbacks where three or more share resampled stream
// positions (posOwners.more), with the duck changing inside the history,
// several cuts, and a cut racing a held Drop; and check that a history slot
// lets go of the playbacks it named (Sol's review of #285, round 7). Each cut
// case runs the real mixer twice on a cutStream: once with the cut, once
// with the cut playbacks' samples written as zeros and the same take-back
// asked for with no cut. What the stream takes after the held write, and the
// voice input's history once the cuts are in, must match to within the
// rounding of the others' parts (cutRounding).
//
// The voice input is 96 kHz on a 48 kHz stream: 64 taps, 2 input samples per
// position, 16 positions of lag. Pushed, at input samples:
//
//	q1 1400 samples   0..699    speech-like
//	cluster 0         700..714  a p b p c, 6 samples each (p twice, around b)
//	q2 1960 samples   715..1694 speech-like
//	cluster 1         1695..1709
//	q3 3250 samples   1710..3334
//	p  2880 samples   3335..4774 the cut playback's last run, queued last
//
// So positions ~704..731 hold [q1 a p b c q2] (p at index 2, b at 3: more),
// ~1699..1726 hold [q2 a p b c q3], and 3336..3359 hold [q3 p]. The chime,
// queued while the stream holds write 1, ducks the voice down over frame 2
// (480..959) and up over frame 4 (1440..1919): both clusters sit in a ramp.
// The stream holds write 7 (2880..3359). Then p has samples in the history
// (both clusters and frame 7, the frame in flight), in the resampler's filter
// (its first 50, beside q3's last 14) and in the queue (the other 2830), and
// the stream gives back all 7 frames at its first Drop.

const (
	ovfFrame = 480         // samples in one 10 ms frame of the 48 kHz cutStream
	ovfHeld  = 7           // the write the stream holds when the cut comes
	ovfAfter = ovfHeld + 4 // frames compared after it: the replay of all 7, then 4 new
	// ovfHistRounding is how far a history value may lie from the
	// reference's once the cuts are in: the others' parts add in another
	// order than the filter's sum, far less than half a PCM16 unit.
	ovfHistRounding = 0.5
)

type ovfCase struct {
	name        string
	zero        []string // written as zeros in the reference: every playback the cut run cuts
	atWrite     []string // one CancelPlaybacks while the stream holds write 7
	atWrite2    []string // a second CancelPlaybacks, still while write 7 is held
	atDrop      []string // one CancelPlaybacks while the stream holds its first Drop
	cancelChime bool     // both runs Cancel the chime while write 7 is held: the take-back the cut races
	inMore      []string // must sit at index >= 2 (posOwners.more) with |part| >= 1 before the cut
	atOne       []string // must sit at index 1 of a position with >= 3 owners before the cut
}

var ovfCases = []ovfCase{
	{name: "p in more, in flight, in the filter and queued", zero: []string{"p"}, atWrite: []string{"p"}, inMore: []string{"p"}},
	{name: "a at index 1, more shifts into own", zero: []string{"a"}, atWrite: []string{"a"}, atOne: []string{"a"}},
	{name: "p and b in one call", zero: []string{"p", "b"}, atWrite: []string{"p", "b"}, inMore: []string{"p", "b"}},
	{name: "b then p in two calls", zero: []string{"p", "b"}, atWrite: []string{"b"}, atWrite2: []string{"p"}, inMore: []string{"p", "b"}},
	{name: "b at the held write, p racing the held Drop", zero: []string{"p", "b"}, atWrite: []string{"b"}, atDrop: []string{"p"}, inMore: []string{"p", "b"}},
	{name: "chime Cancel, p racing its held Drop", zero: []string{"p"}, cancelChime: true, atDrop: []string{"p"}, inMore: []string{"p"}},
}

// TestCancelPlaybacksWhereThreeOrMoreShareAPositionMatchesSilence fails if a
// cut moves a sample a surviving playback plays after the frame in flight by
// more than cutRounding, or leaves a sample of a cut playback there, where
// three or more playbacks share resampled positions and the duck changes
// inside the history.
func TestCancelPlaybacksWhereThreeOrMoreShareAPositionMatchesSilence(t *testing.T) {
	for i := range ovfCases {
		c := &ovfCases[i]
		t.Run(c.name, func(t *testing.T) {
			want := ovfRun(t, c, false)
			got := ovfRun(t, c, true)
			st := got.stats
			t.Logf("before the cut: max %d owners, %d positions with >= 3; in more with a part: %v; at index 1 of >= 3: %v; duck gains there: %v",
				st.maxOwners, st.overflow, st.inMore, st.atOne, st.gains)
			t.Logf("when p was cut: %d samples queued, in the filter %v; drops: reference %d, cut %d; positions with >= 3 owners left after the cut: %d",
				got.pPending, got.pInFilter, want.drops, got.drops, got.statsAfter.overflow)

			// Controls: the test reaches what it claims to test.
			if st.maxOwners < 3 || st.overflow == 0 {
				t.Fatalf("control: no history position held 3 or more owners (max %d)", st.maxOwners)
			}
			if want.stats.maxOwners != st.maxOwners || want.stats.overflow != st.overflow {
				t.Fatalf("control: the reference's ownership differs: max %d, %d overflow positions; cut run max %d, %d",
					want.stats.maxOwners, want.stats.overflow, st.maxOwners, st.overflow)
			}
			for _, name := range c.inMore {
				if st.inMore[name] == 0 {
					t.Fatalf("control: %s never sat in posOwners.more with a part of 1 or more", name)
				}
			}
			for _, name := range c.atOne {
				if st.atOne[name] == 0 {
					t.Fatalf("control: %s never sat at index 1 of a position with 3 or more owners", name)
				}
			}
			for _, name := range append(slices.Clone(c.inMore), c.atOne...) {
				if !ovfRamps(st.gains[name]) {
					t.Fatalf("control: the duck does not change across %s's overflow positions: gains %v", name, st.gains[name])
				}
			}
			cutsP := slices.Contains(c.atWrite, "p") || slices.Contains(c.atWrite2, "p") || slices.Contains(c.atDrop, "p")
			if cutsP && (got.pPending == 0 || !got.pInFilter) {
				t.Fatalf("control: when p was cut it had %d samples queued, in the filter %v; want both", got.pPending, got.pInFilter)
			}
			if n, _, _ := ovfFloatDiff(got.histBefore, want.histBefore, 0); n == 0 {
				t.Fatal("control: before the cut, the history is the same as the reference's: the cut playbacks have no part in it")
			}
			if n := changedSamples(got.original, want.original); n == 0 {
				t.Fatal("control: before the cut, the stream took the same samples as the reference: the cut playbacks were silent")
			}
			if !c.cancelChime {
				if n := changedSamples(want.after[:ovfHeld*ovfFrame], want.original); n != 0 {
					t.Fatalf("control: the reference's take-back with no cut changed %d samples of the replay", n)
				}
			}
			if want.drops == 0 || got.drops == 0 {
				t.Fatalf("control: drops: reference %d, cut %d; want a take-back in both", want.drops, got.drops)
			}

			// Under test.
			for _, name := range c.zero {
				if got.leftHist[name] != 0 || got.leftQueue[name] != 0 || got.leftFilter[name] {
					t.Errorf("after the cut, %s still has a part at %d history positions, %d queued samples, in the filter %v",
						name, got.leftHist[name], got.leftQueue[name], got.leftFilter[name])
				}
				if got.holds[name] {
					t.Errorf("Holds is true for the cut playback %s", name)
				}
			}
			if !slices.Equal(got.gainAfter, got.gainBefore) {
				t.Error("the cut changed the history's duck gains")
			}
			n, worst, first := ovfFloatDiff(got.histAfter, want.histAfter, ovfHistRounding)
			_, exactWorst, _ := ovfFloatDiff(got.histAfter, want.histAfter, 0)
			t.Logf("once the cuts are in, the history's largest difference from the reference is %g; after the frame in flight %d of %d samples differ from it",
				exactWorst, changedSamples(got.after, want.after), len(want.after))
			if n != 0 {
				t.Errorf("once the cuts are in, %d voice history positions differ from the reference with the cut playbacks silent by more than %g (largest %g, first at index %d)", n, ovfHistRounding, worst, first)
			}
			if n := samplesOff(got.after, want.after, cutRounding); n != 0 {
				t.Errorf("after the frame in flight, %d of %d samples differ from the reference by more than %d (%d changed in all)",
					n, len(want.after), cutRounding, changedSamples(got.after, want.after))
			}
		})
	}
}

type ovfStats struct {
	maxOwners, overflow int
	inMore, atOne       map[string]int
	gains               map[string][]float32 // distinct histGain values at the counted positions
}

type ovfResult struct {
	original, after       []int16 // writes 1..7, and the 11 writes after write 7
	histBefore, histAfter []float32
	gainBefore, gainAfter []float32
	stats, statsAfter     ovfStats
	pPending              int
	pInFilter             bool
	leftHist, leftQueue   map[string]int
	leftFilter, holds     map[string]bool
	drops                 int
}

// ovfRun plays the audio described at the top of the file and returns what
// the stream took and what the voice input's history held. With cut, the
// case's playbacks are cut; else they are written as zeros and the same
// take-back comes with no cut.
func ovfRun(t *testing.T, c *ovfCase, cut bool) ovfResult {
	t.Helper()
	holds := map[int]*hold{1: newHold(), ovfHeld: newHold()}
	var drop *hold
	if len(c.atDrop) > 0 {
		drop = newHold()
	}
	// The second Drop, after a cut during the first, gives back nothing:
	// the replay then writes the rest it has left, and the sample count
	// matches the reference's single Drop.
	s, out := newCutOutput(t, holds, drop, []int{ovfHeld * ovfFrame, 0})
	f96 := AudioFormat{SampleRate: 96000, Channels: 1, Encoding: EncodingPCM16}
	pbs := map[string]*Playback{}
	for _, name := range strings.Fields("q1 a p b c q2 q3") {
		pbs[name] = out.Begin(InputVoice, name)
	}
	write := func(name string, samples []int16) {
		if !cut && slices.Contains(c.zero, name) {
			samples = make([]int16, len(samples))
		}
		writeAll(t, pbs[name], pcm16Bytes(samples), f96)
	}
	write("q1", ovfSpeech(1400, 1, 6000, 96000))
	ovfCluster(write, 0)
	write("q2", ovfSpeech(1960, 2, 6000, 96000))
	ovfCluster(write, 1)
	write("q3", ovfSpeech(3250, 3, 6000, 96000))
	write("p", ovfSpeech(2880, 4, 12000, 96000))
	out.mu.Lock()
	in := out.inputs[InputVoice]
	var queued []string
	for _, sg := range in.segments {
		queued = append(queued, sg.pb.owner.(string))
	}
	out.mu.Unlock()
	if wantQueue := strings.Fields("q1 a p b p c q2 a p b p c q3 p"); !slices.Equal(queued, wantQueue) {
		t.Fatalf("control: the voice queue holds %v, want %v", queued, wantQueue)
	}
	s.open()
	s.reach(t, holds[1].reached, "write 1")
	chime := out.Begin(InputChime, "chime")
	writeAll(t, chime, pcm16Bytes(ovfSpeech(480, 5, 7000, 48000)), mono48k)
	holds[1].release()
	s.reach(t, holds[ovfHeld].reached, "write 7")

	var r ovfResult
	snapshot := func() ([]float32, []float32, ovfStats) {
		out.mu.Lock()
		defer out.mu.Unlock()
		return slices.Clone(in.history), slices.Clone(in.histGain), ovfInspect(out, in)
	}
	r.histBefore, r.gainBefore, r.stats = snapshot()
	cutNow := func(names []string) {
		if !cut || len(names) == 0 {
			return
		}
		var ps []*Playback
		for _, name := range names {
			ps = append(ps, pbs[name])
		}
		if slices.Contains(names, "p") {
			out.mu.Lock()
			r.pPending = pbs["p"].pending
			r.pInFilter = slices.ContainsFunc(in.window, func(w windowRun) bool { return w.pb == pbs["p"] })
			out.mu.Unlock()
		}
		if ended := out.CancelPlaybacks(ps...); len(ended) != len(ps) {
			t.Fatalf("control: the cut of %v ended %d of them", names, len(ended))
		}
	}
	if c.cancelChime {
		out.Cancel(InputChime)
	}
	cutNow(c.atWrite)
	cutNow(c.atWrite2)
	if !c.cancelChime && (!cut || len(c.atWrite)+len(c.atWrite2) == 0) {
		// The same take-back, with no cut.
		out.mu.Lock()
		out.dropNow = true
		out.mu.Unlock()
	}
	// finish reads the history once every cut is in, before the mixer mixes
	// anything new: no frame is mixed between write 7 and the Drop.
	finish := func() {
		r.histAfter, r.gainAfter, r.statsAfter = snapshot()
		r.leftHist, r.leftQueue, r.leftFilter = map[string]int{}, map[string]int{}, map[string]bool{}
		out.mu.Lock()
		defer out.mu.Unlock()
		for _, name := range c.zero {
			pb := pbs[name]
			for i := range in.histOwn {
				if in.histOwn[i].has(pb) {
					r.leftHist[name]++
				}
			}
			r.leftQueue[name] = pb.pending
			r.leftFilter[name] = slices.ContainsFunc(in.window, func(w windowRun) bool { return w.pb == pb })
		}
	}
	if drop == nil {
		finish()
	}
	holds[ovfHeld].release()
	if drop != nil {
		s.reach(t, drop.reached, "the first Drop")
		cutNow(c.atDrop)
		finish()
		drop.release()
	}
	s.waitWrites(t, ovfHeld+ovfAfter)
	r.drops = s.dropCount()
	r.original = s.samplesFrom(1)[:ovfHeld*ovfFrame]
	r.after = s.samplesFrom(ovfHeld + 1)[:ovfAfter*ovfFrame]
	r.holds = map[string]bool{}
	for _, name := range c.zero {
		r.holds[name] = pbs[name].Holds()
	}
	return r
}

// ovfInspect reads the input's history owners. The caller holds o.mu.
func ovfInspect(o *Output, in *outputInput) ovfStats {
	st := ovfStats{inMore: map[string]int{}, atOne: map[string]int{}, gains: map[string][]float32{}}
	h := len(in.histOwn)
	for i := range in.histOwn {
		d := ((in.histPos-i)%h + h) % h // how far before o.pos slot i's position lies
		if d == 0 {
			d = h
		}
		if o.pos < int64(d) {
			continue // no position of this stream yet
		}
		own := &in.histOwn[i]
		st.maxOwners = max(st.maxOwners, own.n)
		if own.n >= 3 {
			st.overflow++
		}
		for k := range own.n {
			sh := own.at(k)
			name, _ := sh.pb.owner.(string)
			switch {
			case k >= 2 && math.Abs(float64(sh.c)) >= 1:
				st.inMore[name]++
			case k == 1 && own.n >= 3:
				st.atOne[name]++
			default:
				continue
			}
			if g := in.histGain[i]; !slices.Contains(st.gains[name], g) {
				st.gains[name] = append(st.gains[name], g)
			}
		}
	}
	return st
}

// ovfRamps reports whether gains holds two or more values, one of them
// strictly between duckGain and 1: the duck moved across those positions.
func ovfRamps(gains []float32) bool {
	inside := false
	for _, g := range gains {
		inside = inside || g > duckGain+1e-3 && g < 1-1e-3
	}
	return inside && len(gains) >= 2
}

// ovfFloatDiff counts the positions where got and want differ by more than
// tol (-0 and +0 are equal), a longer slice's extra values included, with
// the largest difference and the first such index.
func ovfFloatDiff(got, want []float32, tol float64) (n int, worst float64, first int) {
	first = -1
	for i := range min(len(got), len(want)) {
		if d := math.Abs(float64(got[i]) - float64(want[i])); d > tol {
			n++
			if first < 0 {
				first = i
			}
			worst = max(worst, d)
		}
	}
	return n + max(len(got), len(want)) - min(len(got), len(want)), worst, first
}

// ovfCluster writes a, p, b, p and c, 6 samples each: p twice, around b.
func ovfCluster(write func(string, []int16), cluster int) {
	for run, name := range strings.Fields("a p b p c") {
		write(name, ovfBurst(name, cluster, run))
	}
}

// ovfBurst is 6 loud samples of one sign whose size varies, so that most of
// the burst passes the 48 kHz stream's low-pass.
func ovfBurst(name string, cluster, run int) []int16 {
	base := map[string]float64{"a": 9000, "p": 16000, "b": 11000, "c": 7000}[name]
	sign := 1.0
	if (cluster+run)%2 == 1 {
		sign = -1
	}
	burst := make([]int16, 6)
	for j := range burst {
		burst[j] = int16(sign * base * (0.7 + 0.3*math.Sin(1.3*float64(j)+2.1*float64(run)+0.9*float64(cluster))))
	}
	return burst
}

// ovfSpeech is n samples at rate of a deterministic speech-like signal: a
// voiced tone whose pitch drifts, two higher partials, a syllable envelope
// and a little noise, at most about amp. No sample is 0.
func ovfSpeech(n int, seed uint32, amp float64, rate int) []int16 {
	pcm := make([]int16, n)
	x := seed*2654435761 + 12345
	phase := 0.0
	for i := range pcm {
		t := float64(i) / float64(rate)
		f0 := 120 + 60*math.Sin(2*math.Pi*1.7*t+float64(seed))
		phase += 2 * math.Pi * f0 / float64(rate)
		env := 0.35 + 0.65*math.Abs(math.Sin(2*math.Pi*4.3*t+0.5*float64(seed)))
		v := math.Sin(phase) + 0.6*math.Sin(3.1*phase+0.4) + 0.35*math.Sin(7.3*phase+1.1)
		x = x*1664525 + 1013904223
		noise := float64(int32(x)) / math.MaxInt32 * 0.15
		s := math.Round(amp * env * (v/1.95 + noise))
		if s == 0 {
			s = 1
		}
		pcm[i] = int16(max(-32767, min(32767, s)))
	}
	return pcm
}

// TestPosOwnersRemoveKeepsTheOthers fails if taking one owner off a position
// of 1 to 6 owners, at any index, in own or in more, changes the others'
// order or parts, or makes the sum differ from the sum with that owner's
// part at zero; or if a copy shares room with its source.
func TestPosOwnersRemoveKeepsTheOthers(t *testing.T) {
	pbs := make([]*Playback, 6)
	for i := range pbs {
		pbs[i] = &Playback{}
	}
	parts := []float32{1234.5678, -987.125, 0.33333334, 4567.891, -2.5e-3, 31000.75}
	for n := 1; n <= len(pbs); n++ {
		for cut := range n {
			var src, zeroed posOwners
			for k := range n {
				src.share(pbs[k]).c = parts[k]
				zeroed.share(pbs[k]).c = parts[k]
				if k == cut {
					zeroed.share(pbs[k]).c = 0
				}
			}
			var hist posOwners
			hist.copyFrom(&src)
			for k := range src.n {
				src.at(k).c = 99999 // the source changes after the copy
			}
			src.reset()
			if !hist.remove(pbs[cut]) {
				t.Fatalf("%d owners: remove found no owner at index %d", n, cut)
			}
			if hist.n != n-1 || hist.has(pbs[cut]) || len(hist.more) != max(0, n-1-2) {
				t.Errorf("%d owners, index %d off: n=%d, has=%v, len(more)=%d", n, cut, hist.n, hist.has(pbs[cut]), len(hist.more))
			}
			for k, j := 0, 0; k < n; k++ {
				if k == cut {
					continue
				}
				if s := hist.at(j); s.pb != pbs[k] || s.c != parts[k] {
					t.Errorf("%d owners, index %d off: owner %d is (%p, %g), want (%p, %g)", n, cut, j, s.pb, s.c, pbs[k], parts[k])
				}
				j++
			}
			if got, want := hist.sum(), zeroed.sum(); got != want {
				t.Errorf("%d owners, index %d off: sum %g, want %g, the sum with its part at zero", n, cut, got, want)
			}
			if hist.remove(pbs[cut]) {
				t.Errorf("%d owners, index %d off: removed twice", n, cut)
			}
		}
	}
}

// ovfStale counts the playbacks a position's overflow room still names past
// its length: no method reads them, but they keep those playbacks, and their
// owners, reachable.
func ovfStale(o *posOwners) (n int, owners []any) {
	for _, s := range o.more[len(o.more):cap(o.more)] {
		if s.pb != nil {
			n++
			owners = append(owners, s.pb.owner)
		}
	}
	return n, owners
}

// TestPosOwnersCopyKeepsNoOldOwner fails if a history slot that held 5
// owners, overwritten by a position with one owner (copyFrom, as mixFrame
// does once the ring comes round) and then reset (resetOwners, as a stream's
// end does), still names any of the overflow owners in its room (Sol's
// review: three stayed).
func TestPosOwnersCopyKeepsNoOldOwner(t *testing.T) {
	pbs := []*Playback{{owner: "o0"}, {owner: "o1"}, {owner: "o2"}, {owner: "o3"}, {owner: "o4"}}
	var five, one posOwners
	for k, pb := range pbs {
		five.share(pb).c = float32(k + 1)
	}
	one.share(pbs[0]).c = 1
	var control posOwners
	control.copyFrom(&five)
	control.reset()
	if n, owners := ovfStale(&control); n != 0 {
		t.Fatalf("control: a reset straight after a copy of 5 owners leaves %d (%v) in the room", n, owners)
	}
	var slot posOwners
	slot.copyFrom(&five)
	if slot.n != 5 || len(slot.more) != 3 {
		t.Fatalf("control: the copy holds n=%d, len(more)=%d; want 5 and 3", slot.n, len(slot.more))
	}
	slot.copyFrom(&one)
	slot.reset()
	if n, owners := ovfStale(&slot); slot.n != 0 || n != 0 {
		t.Errorf("with %d owners left, the slot's room still names %d playbacks %v, which stay reachable", slot.n, n, owners)
	}
}

// TestTheHistoryLetsGoOfPlaybacks fails if, once the stream has played past
// an overflow cluster by more than the history and closed idle, the voice
// input's history room still names a playback, or the Output keeps one
// reachable (Sol's review: 112 stale references to four playbacks). A
// playback that never sat in posOwners.more is the control: it must be
// collected, so the check can see a release.
func TestTheHistoryLetsGoOfPlaybacks(t *testing.T) {
	gate, closed := make(chan struct{}), make(chan struct{}, 1)
	open := sync.OnceFunc(func() { close(gate) })
	held := newHold()
	s := &cutStream{holds: map[int]*hold{4: held}, wrote: make(chan struct{}, 1)}
	out := NewOutput(OutputConfig{
		Open:    func(string) (PlaybackStream, int, error) { <-gate; return s, 48000, nil },
		Closing: func(closeStream func() error) { _ = closeStream(); signal(closed) },
	})
	t.Cleanup(func() { open(); held.release(); _ = out.Close() })
	refs, inMore := ovfPlayOverflowAndIdle(t, out, s, held, open, closed)
	t.Logf("before the ring came round, these sat in posOwners.more: %v", inMore)
	if len(inMore) == 0 {
		t.Fatal("control: no playback sat in posOwners.more")
	}

	out.mu.Lock()
	in := out.inputs[InputVoice]
	logical, stale, frameStale := 0, 0, 0
	staleBy := map[string]int{}
	for i := range in.histOwn {
		logical += in.histOwn[i].n
		n, owners := ovfStale(&in.histOwn[i])
		stale += n
		for _, o := range owners {
			staleBy[o.(string)]++
		}
	}
	for i := range in.frameOwn {
		n, _ := ovfStale(&in.frameOwn[i])
		frameStale += n
	}
	out.mu.Unlock()
	t.Logf("after the idle close: %d history owners; %d playbacks named in the history's room past more's length %v; %d in the frame's",
		logical, stale, staleBy, frameStale)
	if logical != 0 {
		t.Fatalf("control: the idle close left %d history owners", logical)
	}

	for range 5 {
		runtime.GC()
	}
	var kept []string
	controls := 0
	for _, name := range strings.Fields("q1 a p b c q2") {
		if refs[name].Value() != nil {
			kept = append(kept, name)
		}
		if slices.Contains(inMore, name) {
			continue
		}
		controls++
		if refs[name].Value() != nil {
			t.Fatalf("control: %s, never in posOwners.more, is still reachable: the check cannot see a release", name)
		}
	}
	if controls == 0 {
		t.Fatal("control: every playback sat in posOwners.more; none shows the check can see a release")
	}
	if stale != 0 || frameStale != 0 {
		t.Errorf("the history's room still names %d playbacks after the idle close (%v), the frame's %d", stale, staleBy, frameStale)
	}
	if len(kept) != 0 {
		t.Errorf("the Output keeps playbacks %v reachable after they played, the stream played past the history, and it closed idle", kept)
	}
}

// ovfPlayOverflowAndIdle plays q1, the cluster a p b p c and q2 at 96 kHz,
// reads which playbacks sit in posOwners.more while the stream holds write
// 4 (before the 4800-position ring comes round), lets the stream play on
// until it closes idle, checks Holds is false for each, and returns weak
// references only.
func ovfPlayOverflowAndIdle(t *testing.T, out *Output, s *cutStream, held *hold, open func(), closed <-chan struct{}) (map[string]weak.Pointer[Playback], []string) {
	t.Helper()
	f96 := AudioFormat{SampleRate: 96000, Channels: 1, Encoding: EncodingPCM16}
	names := strings.Fields("q1 a p b c q2")
	pbs := map[string]*Playback{}
	for _, name := range names {
		pbs[name] = out.Begin(InputVoice, name)
	}
	write := func(name string, samples []int16) { writeAll(t, pbs[name], pcm16Bytes(samples), f96) }
	write("q1", ovfSpeech(1400, 1, 6000, 96000))
	ovfCluster(write, 0)
	write("q2", ovfSpeech(960, 2, 6000, 96000))
	open()
	s.reach(t, held.reached, "write 4")
	seen := map[string]bool{}
	out.mu.Lock()
	in := out.inputs[InputVoice]
	for i := range in.histOwn {
		own := &in.histOwn[i]
		for k := 2; k < own.n; k++ {
			seen[own.at(k).pb.owner.(string)] = true
		}
	}
	out.mu.Unlock()
	held.release()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("control: the stream did not close idle")
	}
	var inMore []string
	refs := map[string]weak.Pointer[Playback]{}
	for _, name := range names {
		if pbs[name].Holds() {
			t.Fatalf("control: Holds is true for %s after the idle close", name)
		}
		if seen[name] {
			inMore = append(inMore, name)
		}
		refs[name] = weak.Make(pbs[name])
	}
	return refs, inMore
}
