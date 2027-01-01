package voice

import (
	"encoding/binary"
	"fmt"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/fakeclock"
)

// pcmBytes is n samples of PCM16 LE, each sample its index plus base.
func pcmBytes(n int, base int16) []byte {
	b := make([]byte, 2*n)
	for i := range n {
		binary.LittleEndian.PutUint16(b[2*i:], uint16(base+int16(i%1000)))
	}
	return b
}

// TestTapPassesNothingWithoutAnExchange fails if the tap delivers audio
// while no exchange has it open, or after CloseOut.
func TestTapPassesNothingWithoutAnExchange(t *testing.T) {
	runParallel(t)
	clock := fakeclock.New(t, loopBase)
	tap := NewTapOn(clock)
	tap.SetRate(16000)
	if _, err := tap.Write(pcmBytes(4000, 0)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	frames := tap.Open(0)
	if _, err := tap.Write(pcmBytes(4000, 0)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	clock.Advance(time.Second)
	if n := len(frames); n != 4000/TapFrame {
		t.Fatalf("%d frames a second after one buffer written into the open exchange, want its %d whole 20 ms frames: audio from before Open passed, or not all of the buffer", n, 4000/TapFrame)
	}
	tap.CloseOut()
	if _, ok := <-frames; ok {
		t.Fatal("frames still open after CloseOut")
	}
	if _, err := tap.Write(pcmBytes(4000, 0)); err != nil {
		t.Fatalf("Write after CloseOut: %v", err)
	}
	clock.Advance(time.Second)
}

// TestTapPacesEachBufferIn20msFrames fails if the tap gives an open exchange
// the microphone's 250 ms buffers other than in 20 ms frames, one each 20 ms
// from the buffer's write: nothing at the write, one frame at each 20 ms, a
// frame across two buffers once its end is written and due, in order, at 16
// kHz mono; or if it holds a write's frames back more than the write's length
// and a frame from now (a backlog written at once).
func TestTapPacesEachBufferIn20msFrames(t *testing.T) {
	runParallel(t)
	clock := fakeclock.New(t, loopBase)
	tap := NewTapOn(clock)
	frames := tap.Open(0)
	var got []int16
	take := func() int {
		n := 0
		for len(frames) > 0 {
			f := <-frames
			if f.Rate != TapRate || f.Channels != 1 || len(f.PCM) != TapFrame {
				t.Fatalf("frame %d Hz, %d channels, %d samples; want %d Hz mono, %d (20 ms)", f.Rate, f.Channels, len(f.PCM), TapRate, TapFrame)
			}
			got = append(got, f.PCM...)
			n++
		}
		return n
	}
	if _, err := tap.Write(pcmBytes(4000, 0)); err != nil {
		t.Fatal(err)
	}
	if n := take(); n != 0 {
		t.Fatalf("%d frames at the write, want none before 20 ms", n)
	}
	for k := 1; k <= 12; k++ {
		clock.Advance(TapFrameEvery - time.Millisecond)
		if n := take(); n != 0 {
			t.Fatalf("frame %d came %v after the one before, want %v", k, (TapFrameEvery - time.Millisecond), TapFrameEvery)
		}
		clock.Advance(time.Millisecond)
		if n := take(); n != 1 {
			t.Fatalf("%d frames at %v, want frame %d alone", n, time.Duration(k)*TapFrameEvery, k)
		}
	}
	clock.Advance(10 * time.Millisecond) // 250 ms: the buffer's last 10 ms wait for the next
	if n := take(); n != 0 {
		t.Fatalf("%d frames of the buffer's last 10 ms alone, want none", n)
	}
	if _, err := tap.Write(pcmBytes(4000, 4000)); err != nil {
		t.Fatal(err)
	}
	if n := take(); n != 0 {
		t.Fatalf("%d frames at the second write, want none before the frame across the two buffers is due, 260 ms", n)
	}
	clock.Advance(10 * time.Millisecond)
	if n := take(); n != 1 {
		t.Fatalf("%d frames at 260 ms, want the one across the two buffers", n)
	}
	clock.Advance(240 * time.Millisecond)
	if n := take(); n != 12 {
		t.Fatalf("%d more frames by 500 ms, want the second buffer's 12", n)
	}
	if want := append(samplesOf(pcmBytes(4000, 0)), samplesOf(pcmBytes(4000, 4000))...); !slices.Equal(got, want) {
		t.Fatal("the frames do not hold the two buffers' audio in order")
	}

	// A backlog written at once goes within its last write's 250 ms and a
	// frame, its last frame not sooner.
	for range 8 { // 2 s
		if _, err := tap.Write(pcmBytes(4000, 0)); err != nil {
			t.Fatal(err)
		}
	}
	clock.Advance(250*time.Millisecond + TapFrameEvery - time.Millisecond)
	if n := take(); n != 8*4000/TapFrame-1 {
		t.Fatalf("%d frames 269 ms after 2 s written at once, want all but the last, %d", n, 8*4000/TapFrame-1)
	}
	clock.Advance(time.Millisecond)
	if n := take(); n != 1 {
		t.Fatalf("%d frames 270 ms after 2 s written at once, want the last", n)
	}
}

// samplesOf is p's PCM16 LE samples.
func samplesOf(p []byte) []int16 {
	out := make([]int16, len(p)/2)
	for i := range out {
		out[i] = int16(binary.LittleEndian.Uint16(p[2*i:]))
	}
	return out
}

// TestTapPacesAWriteAfterAGap fails if a write that comes after a gap between
// writes, while the tap holds part of a frame from before it, does not go one
// frame each 20 ms from the write, the part first with the write's start: no
// frame at the write, then frames exactly 20 ms apart, all of them in order.
// The control is a gap with no part of a frame held. Sol's review of PR #303,
// round 1: a write of 4,000 samples, two seconds, then another 4,000 went as
// 13 frames at once, the held part keeping its old, long past, schedule.
func TestTapPacesAWriteAfterAGap(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name   string
		before int // samples written before the gap
		first  time.Duration
		frames int
	}{
		// 160 samples held: the frame of them and the write's first 160 is
		// due once those have played, 10 ms after the write.
		{"part of a frame held", 4000, 10 * time.Millisecond, 13},
		{"control: no part of a frame held", 8000, TapFrameEvery, 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := fakeclock.New(t, loopBase)
			tap := NewTapOn(clock)
			frames := tap.Open(0)
			var got []int16
			take := func() int {
				n := 0
				for len(frames) > 0 {
					f := <-frames
					got = append(got, f.PCM...)
					n++
				}
				return n
			}
			if _, err := tap.Write(pcmBytes(tc.before, 0)); err != nil {
				t.Fatal(err)
			}
			clock.Advance(2 * time.Second)
			take()
			if _, err := tap.Write(pcmBytes(4000, 5000)); err != nil {
				t.Fatal(err)
			}
			var at []time.Duration
			for d := time.Duration(0); d <= 300*time.Millisecond; d += time.Millisecond {
				if d > 0 {
					clock.Advance(time.Millisecond)
				}
				for n := take(); n > 0; n-- {
					at = append(at, d)
				}
			}
			ok := len(at) == tc.frames && at[0] == tc.first
			for k := 1; ok && k < len(at); k++ {
				ok = at[k]-at[k-1] == TapFrameEvery
			}
			if !ok {
				t.Errorf("the write after the gap went as frames at %v after it, want %d, the first at %v, then each %v", at, tc.frames, tc.first, TapFrameEvery)
			}
			want := append(samplesOf(pcmBytes(tc.before, 0)), samplesOf(pcmBytes(4000, 5000))...)
			if want = want[:len(got)]; !slices.Equal(got, want) {
				t.Error("the frames do not hold the two writes' audio in order")
			}
		})
	}
}

// TestTapNeverBlocksTheGate fails if a full tap blocks the capture gate's
// writer, or drops without counting.
func TestTapNeverBlocksTheGate(t *testing.T) {
	runParallel(t)
	clock := fakeclock.New(t, loopBase)
	tap := NewTapOn(clock)
	tap.SetRate(16000)
	tap.Open(0)        // nobody reads
	const buffers = 80 // 20 s: 1,000 frames
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range buffers {
			if _, err := tap.Write(pcmBytes(4000, 0)); err != nil {
				t.Errorf("Write: %v", err)
				return
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(testWait):
		t.Fatal("a full tap blocked its writer")
	}
	clock.Advance(time.Second)
	if got, want := tap.Dropped(), uint64(buffers*4000/TapFrame-tapQueue); got != want {
		t.Fatalf("dropped %d frames, want %d", got, want)
	}
}

// TestTapFormat fails if room audio reaches a voice as anything but 16 kHz
// mono PCM16 in 20 ms frames, from a microphone at a fallback rate too.
func TestTapFormat(t *testing.T) {
	runParallel(t)
	clock := fakeclock.New(t, loopBase)
	tap := NewTapOn(clock)
	tap.SetRate(48000)
	frames := tap.Open(0)
	if _, err := tap.Write(pcmBytes(12000, 0)); err != nil { // 250 ms
		t.Fatal(err)
	}
	clock.Advance(250 * time.Millisecond)
	if n := len(frames); n != 4000/TapFrame {
		t.Fatalf("%d frames of a 250 ms buffer at 48 kHz, want %d", n, 4000/TapFrame)
	}
	f := <-frames
	if f.Rate != 16000 || f.Channels != 1 || len(f.PCM) != TapFrame {
		t.Fatalf("frame %d Hz, %d channels, %d samples; want 16000 Hz mono with %d (20 ms)", f.Rate, f.Channels, len(f.PCM), TapFrame)
	}
}

// TestTapReplayStartsNoEarlierThanAsked fails if Open replays more of the
// ring than asked, or more than 2 s.
func TestTapReplayStartsNoEarlierThanAsked(t *testing.T) {
	runParallel(t)
	tap := NewTap()
	tap.SetRate(16000)
	for i := range 12 { // 3 s, each buffer marked by its first sample
		if _, err := tap.Write(pcmBytes(4000, int16(i*1000))); err != nil {
			t.Fatal(err)
		}
	}
	frames := tap.Open(1200 * time.Millisecond)
	total := 0
	var first int16
	for len(frames) > 0 {
		f := <-frames
		if total == 0 {
			first = f.PCM[0]
		}
		total += len(f.PCM)
	}
	if total != 19200 {
		t.Fatalf("replayed %d samples, want 19200 (1.2 s)", total)
	}
	// 1.2 s back from the end of the last buffer (sample 48000) is sample
	// 28800: buffer 7, 800 samples in.
	if want := int16(7*1000 + 800); first != want {
		t.Fatalf("replay starts at sample value %d, want %d", first, want)
	}

	tap.CloseOut()
	frames = tap.Open(10 * time.Second)
	total = 0
	for len(frames) > 0 {
		total += len((<-frames).PCM)
	}
	if total != 32000 {
		t.Fatalf("replayed %d samples for 10 s asked, want the 2 s ring (32000)", total)
	}
}

// TestTapOpenFromStartsAtATime fails if OpenFrom replays audio captured before
// the time asked, or less than all since: with the ring's newest audio older
// than now, with a buffer written long after the microphone read it, and with a
// time after the newest audio, from which nothing is there to replay.
func TestTapOpenFromStartsAtATime(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name       string
		held, idle time.Duration // from the last buffer's read to its write, and from there to the opening
		from       time.Duration // before the last buffer's read
		want       int           // samples replayed
	}{
		{"at the write", 0, 0, 1200 * time.Millisecond, 19200},
		{"200 ms after the write", 0, 200 * time.Millisecond, 1200 * time.Millisecond, 19200},
		{"a write held 700 ms", 700 * time.Millisecond, 0, 1200 * time.Millisecond, 19200},
		{"older than the ring", 0, 200 * time.Millisecond, 10 * time.Second, 32000},
		{"after the newest audio", 0, 200 * time.Millisecond, -100 * time.Millisecond, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := fakeclock.New(t, loopBase)
			tap := NewTapOn(clock)
			var read time.Time
			for i := range 12 { // 3 s
				clock.Advance(250 * time.Millisecond)
				read = clock.Now()
				if i == 11 && tc.held > 0 {
					tap.MarkCaptured(read)
					clock.Advance(tc.held)
				}
				if _, err := tap.Write(pcmBytes(4000, int16(i*1000))); err != nil {
					t.Fatal(err)
				}
			}
			clock.Advance(tc.idle)
			frames, total := tap.OpenFrom(read.Add(-tc.from)), 0
			for len(frames) > 0 {
				total += len((<-frames).PCM)
			}
			if total != tc.want {
				t.Errorf("replayed %d samples (%v), want %d (%v)", total, samplesDuration(total), tc.want, samplesDuration(tc.want))
			}
		})
	}
	// With nothing written yet, there is nothing to replay.
	if n := len(NewTapOn(fakeclock.New(t, loopBase)).OpenFrom(loopBase.Add(-time.Second))); n != 0 {
		t.Errorf("an empty tap replayed %d frames", n)
	}
}

// TestTapOpenFromDropsWhatIsWrittenLaterFromBefore fails if a stream opened
// before the tap got the buffer that holds the time asked gets audio from
// before that time, or not all since: the microphone loop can hold the tap's
// copy of a buffer back past the wake.
func TestTapOpenFromDropsWhatIsWrittenLaterFromBefore(t *testing.T) {
	runParallel(t)
	clock := fakeclock.New(t, loopBase)
	tap := NewTapOn(clock)
	write := func(read time.Time, base int16) {
		tap.MarkCaptured(read)
		if _, err := tap.Write(pcmBytes(4000, base)); err != nil { // 250 ms
			t.Fatal(err)
		}
	}
	write(loopBase, 1000)
	clock.Advance(time.Second)
	// 150 ms into the third buffer, between two of its samples.
	from := loopBase.Add(400*time.Millisecond + 30*time.Microsecond)
	frames := tap.OpenFrom(from)
	write(loopBase.Add(250*time.Millisecond), 2000)
	write(loopBase.Add(500*time.Millisecond), 3000)
	write(loopBase.Add(750*time.Millisecond), 4000)
	clock.Advance(time.Second)
	var got []int16
	for len(frames) > 0 {
		got = append(got, (<-frames).PCM...)
	}
	// The third buffer from its first sample at or after the time asked, and
	// the fourth, in whole 20 ms frames.
	want := append(samplesOf(pcmBytes(4000, 3000))[2401:], samplesOf(pcmBytes(4000, 4000))...)[:17*TapFrame]
	if !slices.Equal(got, want) {
		t.Errorf("the stream holds %d samples, from %v, not the %d from the time asked, from %v", len(got), got[:min(3, len(got))], len(want), want[:3])
	}
}

// TestTapOpenFromStartsInABufferOnItsWay fails if a stream opened while the
// buffer that holds the time asked is on its way to the tap (read and marked,
// not written yet) gets audio from before that time, or not all since. The
// buffers are marked by their reads, as from a microphone that does not give
// capture times, and the one before it was read late, so the two overlap,
// and the ring's newest buffer seems to hold the time asked.
func TestTapOpenFromStartsInABufferOnItsWay(t *testing.T) {
	runParallel(t)
	for _, c := range []struct {
		late  time.Duration
		first int // the next buffer's first sample at or after the time asked
	}{{50 * time.Millisecond, 401}, {200 * time.Millisecond, 1601}} {
		late := c.late
		t.Run(late.String(), func(t *testing.T) {
			clock := fakeclock.New(t, loopBase)
			tap := NewTapOn(clock)
			write := func(read time.Duration, base int16) {
				tap.MarkCaptured(loopBase.Add(read))
				if _, err := tap.Write(pcmBytes(4000, base)); err != nil { // 250 ms
					t.Fatal(err)
				}
			}
			write(250*time.Millisecond, 1000)
			write(500*time.Millisecond+late, 2000)                 // read late
			tap.MarkCaptured(loopBase.Add(750 * time.Millisecond)) // the next, read on time, on its way
			clock.Advance(time.Second)
			// In the next buffer, before the late read: half of late into it,
			// between two of its samples (400.48 and 1600.48 samples in, so
			// the first at or after it is c.first).
			into := late/2 + 30*time.Microsecond
			frames := tap.OpenFrom(loopBase.Add(500*time.Millisecond + into))
			if _, err := tap.Write(pcmBytes(4000, 3000)); err != nil {
				t.Fatal(err)
			}
			clock.Advance(time.Second)
			var got []int16
			for len(frames) > 0 {
				got = append(got, (<-frames).PCM...)
			}
			if n := markerSamples(got, 2000); n > 0 {
				t.Errorf("the stream holds %v of the buffer before the time asked", samplesDuration(n))
			}
			// The next buffer from its first sample at or after the time
			// asked, in whole 20 ms frames.
			want := samplesOf(pcmBytes(4000, 3000))[c.first:]
			want = want[:len(want)/TapFrame*TapFrame]
			if !slices.Equal(got, want) {
				t.Errorf("the stream holds %d samples, from %v, not the %d from the time asked, from %v", len(got), got[:min(3, len(got))], len(want), want[:3])
			}
		})
	}
}

// TestTapOpenFromStartsInTheRingBeforeABufferOnItsWay fails if a stream
// opened at a time in the ring's newest buffer, while the next buffer is on
// its way to the tap (marked, not written yet), does not get the newest
// buffer from that time on, then the next: the buffers were captured back to
// back, so the one on its way holds only audio from after the time asked,
// and the stream must not start in it (onItsWayLocked).
func TestTapOpenFromStartsInTheRingBeforeABufferOnItsWay(t *testing.T) {
	runParallel(t)
	clock := fakeclock.New(t, loopBase)
	tap := NewTapOn(clock)
	write := func(captured time.Duration, base int16) {
		tap.MarkCaptured(loopBase.Add(captured))
		if _, err := tap.Write(pcmBytes(4000, base)); err != nil { // 250 ms
			t.Fatal(err)
		}
	}
	write(250*time.Millisecond, 1000)
	write(500*time.Millisecond, 2000)
	tap.MarkCaptured(loopBase.Add(750 * time.Millisecond)) // the next, on time, on its way
	clock.Advance(time.Second)
	// 150 ms into the second buffer, between two of its samples.
	frames := tap.OpenFrom(loopBase.Add(400*time.Millisecond + 30*time.Microsecond))
	if _, err := tap.Write(pcmBytes(4000, 3000)); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Second)
	var got []int16
	for len(frames) > 0 {
		got = append(got, (<-frames).PCM...)
	}
	// The second buffer from its first sample at or after the time asked,
	// then the third, in whole 20 ms frames.
	want := slices.Concat(samplesOf(pcmBytes(4000, 2000))[2401:], samplesOf(pcmBytes(4000, 3000))[:12*TapFrame])
	if !slices.Equal(got, want) {
		t.Errorf("the stream holds %v of the second buffer and %v of the third, want %v and %v", samplesDuration(markerSamples(got, 2000)), samplesDuration(markerSamples(got, 3000)), samplesDuration(4000-2401), samplesDuration(12*TapFrame))
	}
}

// TestTapOpenFromTimesEachBufferByItsOwnRead fails if OpenFrom replays audio
// captured before the time asked, or less than all since, when the ring's
// buffers are not back to back in time: the microphone lost audio after the
// buffer of the time asked and was opened again, or its next read came late.
// The live transcription times the words of each buffer by that buffer's own
// mark (transcribe.ResilientClient.CapturedAt), here its read.
func TestTapOpenFromTimesEachBufferByItsOwnRead(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name string
		late time.Duration // how much later than back to back the last buffer was read
	}{
		{"the microphone lost 700 ms and was opened again", 700 * time.Millisecond},
		{"the last read came 100 ms late", 100 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := fakeclock.New(t, loopBase)
			tap := NewTapOn(clock)
			write := func(read time.Duration, base int16) {
				tap.MarkCaptured(loopBase.Add(read))
				if _, err := tap.Write(pcmBytes(4000, base)); err != nil { // 250 ms
					t.Fatal(err)
				}
			}
			for i := range 7 { // 0 to 1.75 s, back to back
				write(time.Duration(i+1)*250*time.Millisecond, int16(i*1000))
			}
			write(2*time.Second+tc.late, 7000)
			clock.Advance(3 * time.Second)
			// 200 ms into the seventh buffer, between two of its samples: its
			// last 50 ms but a sample, and all of the last.
			frames, got := tap.OpenFrom(loopBase.Add(1700*time.Millisecond+30*time.Microsecond)), []int16(nil)
			for len(frames) > 0 {
				got = append(got, (<-frames).PCM...)
			}
			want := slices.Concat(samplesOf(pcmBytes(4000, 6000))[3201:], samplesOf(pcmBytes(4000, 7000)))
			if !slices.Equal(got, want) {
				t.Errorf("the replay holds %v of audio, not the %v from the time asked", samplesDuration(len(got)), samplesDuration(len(want)))
			}
		})
	}
}

// TestTapCutsResampledAudioAtTheTime fails if, with a microphone at another
// rate than TapRate, a stream from a time gets a sample made from audio
// captured before that time: the resampler makes each sample from two of the
// microphone's samples, one of them behind it. The audio before the time is 0
// here, and from it on 1000.
func TestTapCutsResampledAudioAtTheTime(t *testing.T) {
	runParallel(t)
	for _, rate := range []int{8000, 22050, 44100, 48000} {
		for _, tc := range []struct {
			name  string
			zeros []time.Duration // in each 250 ms buffer, read 250 ms apart, the audio before 1000 starts
			from  time.Duration   // after loopBase
			open  int             // the buffers written before the stream opens
			want  int             // the samples of 1000 the stream holds, to a millisecond and a frame
		}{
			{"inside a buffer in the ring", []time.Duration{250 * time.Millisecond, 125 * time.Millisecond, 0}, 375 * time.Millisecond, 3, 6000},
			{"at a buffer's start in the ring", []time.Duration{250 * time.Millisecond, 250 * time.Millisecond, 0}, 500 * time.Millisecond, 3, 4000},
			{"inside a buffer written later", []time.Duration{250 * time.Millisecond, 125 * time.Millisecond, 0}, 375 * time.Millisecond, 1, 6000},
		} {
			t.Run(fmt.Sprintf("%d Hz, %s", rate, tc.name), func(t *testing.T) {
				clock := fakeclock.New(t, loopBase)
				tap := NewTapOn(clock)
				tap.SetRate(rate)
				var frames <-chan audio.Frame
				for i, zeros := range tc.zeros {
					if i == tc.open {
						frames = tap.OpenFrom(loopBase.Add(tc.from))
					}
					b := make([]byte, 2*(rate/4))
					for j := int(zeros.Seconds() * float64(rate)); j < rate/4; j++ {
						binary.LittleEndian.PutUint16(b[2*j:], 1000)
					}
					tap.MarkCaptured(loopBase.Add(time.Duration(i+1) * 250 * time.Millisecond))
					if _, err := tap.Write(b); err != nil {
						t.Fatal(err)
					}
				}
				if frames == nil {
					frames = tap.OpenFrom(loopBase.Add(tc.from))
				}
				clock.Advance(time.Second)
				var got []int16
				for len(frames) > 0 {
					got = append(got, (<-frames).PCM...)
				}
				if i := slices.IndexFunc(got, func(s int16) bool { return s != 1000 }); i >= 0 {
					t.Errorf("sample %d of the stream is %d: made from audio before the time asked", i, got[i])
				}
				if n, ms := len(got), TapRate/1000; n < tc.want-ms-TapFrame || n > tc.want+ms {
					t.Errorf("the stream holds %v of audio, want %v", samplesDuration(n), samplesDuration(tc.want))
				}
			})
		}
	}
}

// TestTapOpenAfterOpenFromDropsNothing fails if a stream opened with Open
// after one opened with OpenFrom still drops audio from before OpenFrom's
// time.
func TestTapOpenAfterOpenFromDropsNothing(t *testing.T) {
	runParallel(t)
	clock := fakeclock.New(t, loopBase)
	tap := NewTapOn(clock)
	tap.OpenFrom(loopBase.Add(time.Hour)) // the ring has nothing since then
	frames := tap.Open(0)
	tap.MarkCaptured(loopBase.Add(250 * time.Millisecond))
	if _, err := tap.Write(pcmBytes(4000, 0)); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Second)
	n := 0
	for len(frames) > 0 {
		n += len((<-frames).PCM)
	}
	if want := 12 * TapFrame; n != want { // 250 ms in whole 20 ms frames
		t.Errorf("the stream holds %v of the buffer written after it opened, want %v", samplesDuration(n), samplesDuration(want))
	}
}

// TestTapTimesABufferWithNoMarkByItsWrite fails if a buffer written with no
// mark (MarkCaptured) takes the mark of the buffer before it, and not the
// time it was written.
func TestTapTimesABufferWithNoMarkByItsWrite(t *testing.T) {
	runParallel(t)
	clock := fakeclock.New(t, loopBase)
	tap := NewTapOn(clock)
	tap.MarkCaptured(loopBase)
	if _, err := tap.Write(pcmBytes(4000, 0)); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Second)
	if _, err := tap.Write(pcmBytes(4000, 1000)); err != nil { // no mark: written at 1 s
		t.Fatal(err)
	}
	// 150 ms into the second buffer: its last 100 ms.
	frames, got := tap.OpenFrom(loopBase.Add(900*time.Millisecond)), []int16(nil)
	for len(frames) > 0 {
		got = append(got, (<-frames).PCM...)
	}
	if want := samplesOf(pcmBytes(4000, 1000))[2400:]; !slices.Equal(got, want) {
		t.Errorf("the replay holds %v of audio, not the %v of the second buffer since the time asked", samplesDuration(len(got)), samplesDuration(len(want)))
	}
}

// TestTapResetEmptiesTheRing fails if audio from before a gate closing can
// be replayed after it.
func TestTapResetEmptiesTheRing(t *testing.T) {
	runParallel(t)
	tap := NewTap()
	tap.SetRate(16000)
	if _, err := tap.Write(pcmBytes(16000, 0)); err != nil {
		t.Fatal(err)
	}
	tap.Reset()
	frames := tap.Open(2 * time.Second)
	if n := len(frames); n != 0 {
		t.Fatalf("%d frames replayed after Reset, want none", n)
	}
}

// TestSolTapCloseOutConcurrentReader exercises the real CloseOut against a
// simultaneous vendor receive of its last queued frame.
func TestSolTapCloseOutConcurrentReader(t *testing.T) {
	was := runtime.GOMAXPROCS(4)
	t.Cleanup(func() { runtime.GOMAXPROCS(was) })
	done := make(chan struct{})
	var completed atomic.Int32
	go func() {
		for range 5000 {
			tap := NewTap()
			out := tap.Open(0)
			tap.out <- audio.Frame{PCM: []int16{123}}
			ready := make(chan struct{})
			readerDone := make(chan struct{})
			go func() {
				<-ready
				for range out {
				}
				close(readerDone)
			}()
			close(ready)
			tap.CloseOut()
			<-readerDone
			completed.Add(1)
		}
		close(done)
	}()
	select {
	case <-done:
		t.Logf("closed %d streams", completed.Load())
	case <-time.After(testWait):
		stack := make([]byte, 1<<20)
		n := runtime.Stack(stack, true)
		t.Fatalf("only %d closes completed; goroutine stacks:\n%s", completed.Load(), stack[:n])
	}
}

// TestTapOpenFromStartsAtTheBufferAfterAGap fails if a stream opened at a
// time in a gap in the audio (the ring holds nothing since that time, as
// after the microphone lost audio, or opened again) does not start at the
// first sample of the next buffer, which begins after that time: the part of
// that buffer before the time asked is none of it (simplifier, NOTE-2).
func TestTapOpenFromStartsAtTheBufferAfterAGap(t *testing.T) {
	runParallel(t)
	clock := fakeclock.New(t, loopBase)
	tap := NewTapOn(clock)
	tap.MarkCaptured(loopBase.Add(250 * time.Millisecond))
	if _, err := tap.Write(pcmBytes(4000, 1000)); err != nil { // 0 to 250 ms
		t.Fatal(err)
	}
	clock.Advance(time.Second)
	frames := tap.OpenFrom(loopBase.Add(400 * time.Millisecond)) // in the gap
	tap.MarkCaptured(loopBase.Add(time.Second))
	if _, err := tap.Write(pcmBytes(4000, 3000)); err != nil { // 750 ms to 1 s
		t.Fatal(err)
	}
	clock.Advance(time.Second)
	var got []int16
	for len(frames) > 0 {
		got = append(got, (<-frames).PCM...)
	}
	want := samplesOf(pcmBytes(4000, 3000))
	want = want[:len(want)/TapFrame*TapFrame]
	if !slices.Equal(got, want) {
		t.Errorf("the stream holds %d samples, from %v, not the %d of the buffer after the gap, from %v", len(got), got[:min(3, len(got))], len(want), want[:3])
	}
}
