package call

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

// The call mix's stream on the Pi (C2 stream 1) and the office stream on the
// bridge (stream 3): the two streams a jitter buffer holds.
const (
	mixRate, mixFrame       = 24000, 480
	officeRate, officeFrame = 16000, 320
)

// level is one frame of samples that all hold v, so a test can tell which
// frame each sample it reads came from.
func level(v int16, n int) []int16 {
	pcm := make([]int16, n)
	for i := range pcm {
		pcm[i] = v
	}
	return pcm
}

// frameLevels reads the buffer one frame at a time, k frames, and returns the
// value of each frame read, failing the test if a frame read holds more than
// one value: it must line up with the frames pushed.
func frameLevels(t *testing.T, b *JitterBuffer, frame, k int) []int16 {
	t.Helper()
	got := make([]int16, 0, k)
	buf := make([]int16, frame)
	for range k {
		b.Read(buf)
		for _, s := range buf {
			if s != buf[0] {
				t.Fatalf("a frame read holds %d and %d: the reads do not line up with the frames", buf[0], s)
			}
		}
		got = append(got, buf[0])
	}
	return got
}

// TestJitterBufferStartsAtTheTarget fails if the buffer plays a frame before
// it holds its target and a frame, so that the frame that came last waits the
// target before it plays, or does not play once it does. Reads before then
// give silence and do not move the read position: the frames wait.
func TestJitterBufferStartsAtTheTarget(t *testing.T) {
	for _, tc := range []struct {
		name          string
		rate, frame   int
		target        time.Duration
		framesToStart int
	}{
		{"the call mix at 80 ms", mixRate, mixFrame, 80 * time.Millisecond, 5},
		{"the call mix at 120 ms", mixRate, mixFrame, 120 * time.Millisecond, 7},
		{"the office stream at 40 ms", officeRate, officeFrame, 40 * time.Millisecond, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := NewJitterBuffer(tc.rate, tc.frame, tc.target)
			if got, want := b.MeanTarget(), tc.target+10*time.Millisecond; got != want {
				t.Fatalf("mean target = %v, want %v: the target and half a 20 ms frame", got, want)
			}
			for k := range tc.framesToStart - 1 {
				b.Push(uint32(k), level(int16(k+1), tc.frame))
				held := b.Depth()
				if got := frameLevels(t, b, tc.frame, 1); got[0] != 0 || b.Playing() {
					t.Fatalf("with %v held, under the %v target and a frame, a read gave %d and playing is %t; want silence and waiting", held, tc.target, got[0], b.Playing())
				}
			}
			b.Push(uint32(tc.framesToStart-1), level(int16(tc.framesToStart), tc.frame))
			if d := b.Depth(); d != tc.target+20*time.Millisecond {
				t.Fatalf("depth = %v after %d frames, want %v and a frame", d, tc.framesToStart, tc.target)
			}
			want := make([]int16, tc.framesToStart)
			for k := range want {
				want[k] = int16(k + 1)
			}
			if got := frameLevels(t, b, tc.frame, tc.framesToStart); !slices.Equal(got, want) || !b.Playing() {
				t.Fatalf("at the target the reads gave %v (playing %t), want every frame in order: %v", got, b.Playing(), want)
			}
		})
	}
}

// TestJitterBufferOrdersBySequence fails if frames that come out of order play
// in the order they came rather than by sequence number.
func TestJitterBufferOrdersBySequence(t *testing.T) {
	b := NewJitterBuffer(mixRate, mixFrame, 80*time.Millisecond)
	for _, seq := range []uint32{10, 12, 11, 14, 13} {
		b.Push(seq, level(int16(seq), mixFrame))
	}
	if got, want := frameLevels(t, b, mixFrame, 5), []int16{10, 11, 12, 13, 14}; !slices.Equal(got, want) {
		t.Fatalf("frames played %v, want %v", got, want)
	}
	if s := b.Stats(); s.Frames != 5 || s.Late != 0 || s.Repeated != 0 || s.Missing != 0 {
		t.Fatalf("stats = %+v, want 5 frames and nothing else counted", s)
	}
}

// TestJitterBufferDropsTheOldestBeyondItsLimit fails if the buffer holds more
// than JitterLimit from its read position to its newest frame's end, or drops
// anything but the oldest audio to stay within it, or does not count it. The
// frames past the limit come while it plays: a burst at a start drops down to
// the target and a frame (TestJitterBufferStartsAgainAtItsTargetAfterAStall).
func TestJitterBufferDropsTheOldestBeyondItsLimit(t *testing.T) {
	b := NewJitterBuffer(mixRate, mixFrame, 80*time.Millisecond)
	for k := range 5 { // the target and a frame: playback starts
		b.Push(uint32(k), level(int16(k+1), mixFrame))
	}
	if got := frameLevels(t, b, mixFrame, 1); got[0] != 1 {
		t.Fatalf("the first frame read is %d, want frame 1", got[0])
	}
	for k := 5; k < 21; k++ { // 320 ms at once over the 80 ms held
		b.Push(uint32(k), level(int16(k+1), mixFrame))
		if d := b.Depth(); d > JitterLimit {
			t.Fatalf("depth = %v after frame %d, over the %v limit", d, k, JitterLimit)
		}
	}
	if d := b.Depth(); d != JitterLimit {
		t.Fatalf("depth = %v, want the %v limit", d, JitterLimit)
	}
	if s := b.Stats(); s.Dropped != 5 || s.DroppedSamples != 5*mixFrame {
		t.Fatalf("dropped = %d frames, %d samples; want the 5 oldest (100 ms), 2400 samples", s.Dropped, s.DroppedSamples)
	}
	want := make([]int16, 15)
	for k := range want {
		want[k] = int16(k + 7)
	}
	if got := frameLevels(t, b, mixFrame, 15); !slices.Equal(got, want) {
		t.Fatalf("frames played %v, want the newest 15: %v", got, want)
	}

	// Mid-frame: the read position inside a frame, the limit still counts
	// from it, and what goes is the rest of the frame being read: half a
	// frame of audio, no whole frame.
	b = NewJitterBuffer(mixRate, mixFrame, 80*time.Millisecond)
	for k := range 5 {
		b.Push(uint32(k), level(int16(k+1), mixFrame))
	}
	half := make([]int16, mixFrame/2)
	b.Read(half)
	for k := 5; k < 16; k++ {
		b.Push(uint32(k), level(int16(k+1), mixFrame))
	}
	if d := b.Depth(); d > JitterLimit {
		t.Fatalf("depth = %v with the read position mid-frame, over the %v limit", d, JitterLimit)
	}
	if s := b.Stats(); s.Dropped != 0 || s.DroppedSamples != mixFrame/2 {
		t.Fatalf("dropped = %d frames, %d samples; want the half of the frame being read not yet played: 0 frames, %d samples", s.Dropped, s.DroppedSamples, mixFrame/2)
	}
	if got := frameLevels(t, b, mixFrame, 1); got[0] != 2 {
		t.Fatalf("after the drop the next frame read is %d, want frame 2", got[0])
	}
}

// TestJitterBufferStartsAgainAtItsTargetAfterAStall fails if, after a stall of
// the link longer than the depth the buffer holds, playback starts again at
// the depth the burst of held-back frames leaves, not at the target and a
// frame. The link is TCP, so a stall holds back the frames behind it and they
// come together when it ends: the buffer has run dry and waits, and the burst
// brings the stall's length of audio at once. Started from all of it, the
// call would play that much late until the drift control won it back at
// 500 ppm: 120 ms takes 4 minutes. Started at the target and a frame, the
// oldest of the burst, late already, goes and is counted. No stall, and a
// stall shorter than the depth (60 ms), change nothing: no run dry, nothing
// dropped. Frames are sent every 20 ms and read 10 ms at a time, on a
// simulated clock of 10 ms ticks; a stall from 10 s holds back the frames sent
// in it until its end.
func TestJitterBufferStartsAgainAtItsTargetAfterAStall(t *testing.T) {
	const target = 80 * time.Millisecond
	const stallAt = 1000 // ticks
	frameOf := func(seq uint32) int16 { return int16(seq%30000 + 1) }
	for _, stall := range []int{0, 6, 20, 29} { // ticks
		t.Run(fmt.Sprintf("a stall of %d ms", 10*stall), func(t *testing.T) {
			b := NewJitterBuffer(mixRate, mixFrame, target)
			read := make([]int16, mixRate/100)
			var seq uint32
			end := stallAt + stall
			var burst time.Duration
			for k := range 3000 { // 30 s
				for {
					at := 2 * int(seq) // sent at seq × 20 ms
					if at >= stallAt && at < end {
						at = end
					}
					if at > k {
						break
					}
					b.Push(seq, level(frameOf(seq), mixFrame))
					seq++
				}
				if k == end {
					burst = b.Depth()
				}
				b.Read(read)
				d := b.Depth()
				if k == end && stall > 0 {
					if d != target+10*time.Millisecond {
						t.Fatalf("the stall's frames came to %v, and playback started again at %v: after its first 10 ms read the depth is %v, want %v", burst, d+10*time.Millisecond, d, target+10*time.Millisecond)
					}
					if newest := seq - 1; read[0] != frameOf(newest-4) {
						t.Fatalf("playback started again with frame %d, want %d: the oldest of the newest five, the target and a frame", read[0], frameOf(newest-4))
					}
				}
				if k >= 8 && (k < stallAt || k >= end) && (d < target || d > target+20*time.Millisecond) {
					t.Fatalf("at %v the depth after a read is %v, want %v to %v: each frame waits the target", time.Duration(k)*10*time.Millisecond, d, target, target+20*time.Millisecond)
				}
			}
			st := b.Stats()
			if dry := stall*10 > 80; !dry {
				if st.Underruns != 0 || st.DroppedSamples != 0 {
					t.Fatalf("stats = %+v; a stall the depth covers runs nothing dry and drops nothing", st)
				}
				return
			}
			if want := samplesIn(burst-target-20*time.Millisecond, mixRate); st.Underruns != 1 || st.DroppedSamples != uint64(want) {
				t.Fatalf("stats = %+v; want one run dry, and the %d samples of the %v burst beyond the target and a frame dropped", st, want, burst)
			}
		})
	}
}

// TestJitterBufferCountsTheAudioItDrops fails if the dropped counts are not
// the audio the buffer lost to its bound. Frames come every 20 ms, every 50th
// lost on the way, and playback takes them 0.5 % slower, as a resampler at
// the bound of its correction against a bridge further off would: 10 ms reads
// of 238 or 239 samples, for a simulated minute. The buffer starts at its
// target and a frame, and ten more frames at once take it to 290 ms, near its
// 300 ms bound, while it plays. It loses about 0.5 % of a minute to the bound
// (7164 samples, 15 frames), less the lost frames' share. Each frame that
// comes then trims a few samples of the frame being read, so a count of the
// frames a trim touches reads thousands, and a count of the samples a trim
// passes counts the times of lost frames as audio. The audio lost is measured
// apart from the counts: every sample pushed, less every sample of a frame
// that played once the buffer is read out.
func TestJitterBufferCountsTheAudioItDrops(t *testing.T) {
	const slow = 1.005
	b := NewJitterBuffer(mixRate, mixFrame, 80*time.Millisecond)
	read := make([]int16, mixRate/100)
	var pushed, played int64
	var seq uint32
	push := func() {
		if seq < 15 || seq%50 != 49 {
			b.Push(seq, level(int16(seq%30000+1), mixFrame)) // never 0, so a played sample is told from silence
			pushed += mixFrame
		}
		seq++
	}
	readOut := func(n int) {
		b.Read(read[:n])
		for _, s := range read[:n] {
			if s != 0 {
				played++
			}
		}
	}
	// Playback starts at the target and a frame, and ten more frames at once
	// take the buffer near its bound while it plays.
	for range 5 {
		push()
	}
	readOut(len(read))
	for range 10 {
		push()
	}
	// Before read k, at k × 10 ms, every frame due by then has come: frame
	// seq, from the 16th, at (seq-14) × 20 ms.
	took := 0
	for k := range 6000 { // a minute
		for (int(seq)-14)*2 <= k {
			push()
		}
		next := int(float64(k+1) * float64(len(read)) / slow)
		readOut(next - took)
		took = next
	}
	if st := b.Stats(); st.Late != 0 || st.Restarts != 0 || st.Underruns != 0 || st.Missing == 0 {
		t.Fatalf("fixture: stats %+v after the minute, want no late frame, restart or run dry, and the lost frames missing", st)
	}
	for b.Depth() > 0 {
		readOut(len(read))
	}
	lost := pushed - played
	st := b.Stats()
	if lost < 10*mixFrame || lost > 20*mixFrame {
		t.Fatalf("fixture: %d samples of audio lost in the minute, want 10 to 20 frames' worth", lost)
	}
	if st.Dropped != uint64(lost)/mixFrame {
		t.Fatalf("dropped = %d frames, want %d: the %d samples of audio lost, in whole frames", st.Dropped, lost/mixFrame, lost)
	}
	if st.DroppedSamples != uint64(lost) {
		t.Fatalf("dropped = %d samples, want the %d samples of audio lost", st.DroppedSamples, lost)
	}
}

// TestJitterBufferCountsALateAndARepeatedFrame fails if a frame whose time has
// played, or a frame the buffer already holds, changes what plays or goes
// uncounted.
func TestJitterBufferCountsALateAndARepeatedFrame(t *testing.T) {
	b := NewJitterBuffer(mixRate, mixFrame, 40*time.Millisecond)
	for seq := uint32(0); seq < 3; seq++ {
		b.Push(seq, level(int16(seq+1), mixFrame))
	}
	if got := frameLevels(t, b, mixFrame, 2); !slices.Equal(got, []int16{1, 2}) {
		t.Fatalf("first two frames %v, want [1 2]", got)
	}
	b.Push(1, level(99, mixFrame)) // its time has played
	b.Push(2, level(98, mixFrame)) // held already
	b.Push(3, level(4, mixFrame))
	if got := frameLevels(t, b, mixFrame, 2); !slices.Equal(got, []int16{3, 4}) {
		t.Fatalf("next frames %v, want [3 4]: a late or repeated frame changed what played", got)
	}
	if s := b.Stats(); s.Late != 1 || s.Repeated != 1 || s.Frames != 4 {
		t.Fatalf("stats = %+v, want 4 frames taken, 1 late, 1 repeated", s)
	}
}

// TestJitterBufferPlaysSilenceForAMissingFrame fails if the buffer closes up a
// frame that never came (which would move every later frame early), plays
// anything but silence for it, or does not count it.
func TestJitterBufferPlaysSilenceForAMissingFrame(t *testing.T) {
	b := NewJitterBuffer(mixRate, mixFrame, 80*time.Millisecond)
	for _, seq := range []uint32{0, 1, 3, 4} {
		b.Push(seq, level(int16(seq+1), mixFrame))
	}
	if got, want := frameLevels(t, b, mixFrame, 5), []int16{1, 2, 0, 4, 5}; !slices.Equal(got, want) {
		t.Fatalf("frames played %v, want %v", got, want)
	}
	if s := b.Stats(); s.Missing != 1 {
		t.Fatalf("missing = %d, want 1", s.Missing)
	}
}

// TestJitterBufferWaitsForTheTargetAgainAfterRunningEmpty fails if a buffer
// that ran empty plays each frame as it comes, with no depth left for the next
// delay, rather than starting again at its target depth, or does not count
// the underrun.
func TestJitterBufferWaitsForTheTargetAgainAfterRunningEmpty(t *testing.T) {
	b := NewJitterBuffer(mixRate, mixFrame, 20*time.Millisecond)
	b.Push(0, level(1, mixFrame))
	b.Push(1, level(2, mixFrame))
	if got := frameLevels(t, b, mixFrame, 3); !slices.Equal(got, []int16{1, 2, 0}) {
		t.Fatalf("frames played %v, want [1 2 0]: the two frames, then silence", got)
	}
	if b.Playing() || b.Stats().Underruns != 1 {
		t.Fatalf("playing %t, underruns %d after running empty; want waiting and 1", b.Playing(), b.Stats().Underruns)
	}
	b.Push(2, level(3, mixFrame))
	if got := frameLevels(t, b, mixFrame, 1); got[0] != 0 {
		t.Fatalf("with one frame held, under the target, a read gave %d; want silence", got[0])
	}
	b.Push(3, level(4, mixFrame))
	if got := frameLevels(t, b, mixFrame, 2); !slices.Equal(got, []int16{3, 4}) {
		t.Fatalf("at the target again the reads gave %v, want [3 4]", got)
	}

	// After running empty, frames lost on the way leave a gap before the
	// next frame: the buffer starts again at that frame, not at the gap.
	b = NewJitterBuffer(mixRate, mixFrame, 20*time.Millisecond)
	b.Push(0, level(1, mixFrame))
	b.Push(1, level(2, mixFrame))
	frameLevels(t, b, mixFrame, 3)
	b.Push(5, level(6, mixFrame))
	b.Push(6, level(7, mixFrame))
	if got := frameLevels(t, b, mixFrame, 2); !slices.Equal(got, []int16{6, 7}) {
		t.Fatalf("after a gap the reads gave %v, want [6 7]: the gap is not played", got)
	}
	if s := b.Stats(); s.Missing != 0 {
		t.Fatalf("missing = %d, want 0: no frame time inside the played audio went missing", s.Missing)
	}
}

// TestJitterBufferStartsAgainAtASequenceJump fails if a frame whose sequence
// number lies further from the frames held than the buffer can hold, ahead or
// behind, as from a bridge that started again, silences the call: the buffer
// starts again from it, at its target depth, and counts it.
func TestJitterBufferStartsAgainAtASequenceJump(t *testing.T) {
	for _, tc := range []struct {
		name string
		next uint32
	}{
		{"ahead", 1000},
		{"behind", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := NewJitterBuffer(mixRate, mixFrame, 20*time.Millisecond)
			b.Push(500, level(1, mixFrame))
			b.Push(501, level(2, mixFrame))
			frameLevels(t, b, mixFrame, 2)
			b.Push(tc.next, level(7, mixFrame))
			b.Push(tc.next+1, level(8, mixFrame))
			if got := frameLevels(t, b, mixFrame, 2); !slices.Equal(got, []int16{7, 8}) {
				t.Fatalf("after the jump the reads gave %v, want [7 8]", got)
			}
			if s := b.Stats(); s.Restarts != 1 || s.Late != 0 {
				t.Fatalf("stats = %+v, want 1 restart and nothing late", s)
			}
		})
	}
}

// TestJitterBufferFollowsTheSequenceAcrossItsWrap fails if sequence numbers
// that wrap past 2^32 - 1 to 0 are taken as a jump rather than the next frames.
func TestJitterBufferFollowsTheSequenceAcrossItsWrap(t *testing.T) {
	b := NewJitterBuffer(mixRate, mixFrame, 60*time.Millisecond)
	for k, seq := range []uint32{1<<32 - 2, 1<<32 - 1, 0, 1} {
		b.Push(seq, level(int16(k+1), mixFrame))
	}
	if got, want := frameLevels(t, b, mixFrame, 4), []int16{1, 2, 3, 4}; !slices.Equal(got, want) {
		t.Fatalf("frames played %v, want %v", got, want)
	}
	if s := b.Stats(); s.Restarts != 0 {
		t.Fatalf("restarts = %d, want 0", s.Restarts)
	}
}

// TestJitterBufferRefusesAFrameOfAnotherLength fails if a frame of another
// length than the stream's 20 ms is taken.
func TestJitterBufferRefusesAFrameOfAnotherLength(t *testing.T) {
	b := NewJitterBuffer(mixRate, mixFrame, 20*time.Millisecond)
	for _, n := range []int{0, mixFrame - 1, mixFrame + 1, officeFrame} {
		b.Push(0, level(5, n))
	}
	if s := b.Stats(); s.Refused != 4 || s.Frames != 0 || b.Depth() != 0 {
		t.Fatalf("stats = %+v, depth %v; want 4 refused and nothing held", s, b.Depth())
	}
}

// TestJitterBufferKeepsItsTargetInBounds fails if a target outside what the
// buffer can hold is taken as given: no target is no depth, and a target at
// the limit would drop audio at every frame.
func TestJitterBufferKeepsItsTargetInBounds(t *testing.T) {
	for _, tc := range []struct {
		target, want time.Duration
	}{
		{0, DefaultJitterTarget},
		{-time.Second, DefaultJitterTarget},
		{5 * time.Millisecond, 20 * time.Millisecond},
		{JitterLimit, JitterLimit - 40*time.Millisecond},
		{time.Second, JitterLimit - 40*time.Millisecond},
		{100 * time.Millisecond, 100 * time.Millisecond},
	} {
		t.Run(fmt.Sprint(tc.target), func(t *testing.T) {
			if got := NewJitterBuffer(mixRate, mixFrame, tc.target).Target(); got != tc.want {
				t.Fatalf("target %v became %v, want %v", tc.target, got, tc.want)
			}
		})
	}
}
