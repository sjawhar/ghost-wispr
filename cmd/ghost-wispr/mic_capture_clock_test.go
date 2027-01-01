package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/audio/audiotest"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// markTimes is a writer behind the capture gate that keeps each time the gate
// marked a buffer captured.
type markTimes struct{ marks []time.Time }

func (r *markTimes) markCaptured(at time.Time) { r.marks = append(r.marks, at) }

func (r *markTimes) Write(p []byte) (int, error) { return len(p), nil }

// TestTheGateTimesNoBufferBeforeTheBufferBefore fails if the capture gate
// marks a buffer captured less than its length, less 1 ms, after the buffer
// before: a microphone time that steps back, by part of a buffer or by an
// hour, would put two buffers' audio at the same time, and a wake word in it
// in the wrong one. It fails too if, to keep that, the gate marks a buffer
// after its read: no buffer is timed in the future.
func TestTheGateTimesNoBufferBeforeTheBufferBefore(t *testing.T) {
	runParallel(t)
	capture := newCaptureGate(nil, nil, nil)
	capture.SetSampleRate(16000)
	dst := &markTimes{}
	w := capture.Writer(dst)
	buffer := make([]byte, 16000/4*2) // 250 ms
	at := time.Now().Add(-time.Hour)
	for i, captured := range []time.Time{
		at,
		at.Add(250 * time.Millisecond),
		at.Add(250 * time.Millisecond), // the same time again
		at.Add(300 * time.Millisecond), // 200 ms back
		at.Add(-time.Hour),             // an hour back
		at.Add(time.Second),
		{}, // none: the read time, an hour on
	} {
		if _, err := audio.WriteCaptured(w, buffer, captured); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	if len(dst.marks) != 7 {
		t.Fatalf("control: the gate marked %d buffers, want 7", len(dst.marks))
	}
	for i := 1; i < len(dst.marks); i++ {
		if step := dst.marks[i].Sub(dst.marks[i-1]); step < 249*time.Millisecond {
			t.Errorf("buffer %d marked %v after the buffer before, want at least 249ms", i, step)
		}
	}
	// A buffer timed a minute before the read time the buffer before was
	// marked at: 249 ms after that mark is after this read, so the gate marks
	// the read; never before the mark before, and never in the future.
	before := dst.marks[len(dst.marks)-1]
	if _, err := audio.WriteCaptured(w, buffer, before.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	read := time.Now()
	if last := dst.marks[len(dst.marks)-1]; last.Before(before) || last.After(read) {
		t.Errorf("a buffer timed a minute before the mark before was marked %v after it, want from 0 to %v (its read)", last.Sub(before), read.Sub(before))
	}
}

// heldTimedWriter passes each buffer from buffer from on, with its capture
// time, to dst, after holding the microphone up for hold(k) of capture's
// clock, as a slow write does.
type heldTimedWriter struct {
	dst     io.Writer
	capture *audiotest.VirtualCapture
	hold    func(k int) time.Duration
	from, k int
	// gateFirst writes each buffer on before the hold, as the microphone
	// loop gives the gate each buffer before the writes that can hold it.
	gateFirst bool
	// stamps is the time the microphone gave each buffer, and reads the
	// clock at its write.
	stamps, reads []time.Time
	// after, if set, runs once buffer k is written and its hold is over.
	after func(k int)
}

func (w *heldTimedWriter) Write(p []byte) (int, error) { return w.WriteCaptured(p, time.Time{}) }

func (w *heldTimedWriter) WriteCaptured(p []byte, at time.Time) (int, error) {
	k := w.k
	w.k++
	w.stamps, w.reads = append(w.stamps, at), append(w.reads, w.capture.Now())
	write := func() (int, error) {
		if k < w.from {
			return len(p), nil
		}
		return audio.WriteCaptured(w.dst, p, at)
	}
	var n int
	var err error
	if w.gateFirst {
		n, err = write()
		w.capture.Advance(w.hold(k))
	} else {
		w.capture.Advance(w.hold(k))
		n, err = write()
	}
	if w.after != nil {
		w.after(k)
	}
	return n, err
}

// errCaptureDone ends a Stream on a capture that has given all its frames.
var errCaptureDone = errors.New("capture done")

// endingCapture is a VirtualCapture whose stream ends, with errCaptureDone,
// once the Mic read frames frames. Its looks show the stream's whole count,
// as a real stream's do; the Mic reads one buffer a look, so it reads no
// more than frames. A count held at frames would end inside a period on
// 375 ms periods, which a stream that counts whole periods never shows, and
// the Mic would take it as a step and time the last buffer by it. With
// uneven set, it counts whole periods of unevenFrames that end a packet
// apart (unevenStep), and a count a status read showed (ShowCount).
type endingCapture struct {
	*audiotest.VirtualCapture
	frames int
	uneven bool
	// last and rises count the rises of the count the Mic's looks found,
	// and atRead how many each of its reads came after.
	last, rises int
	atRead      []int
}

// unevenStep, as a catchUp's step, is a stream that counts whole periods of
// unevenFrames but ends each odd period a 1 ms packet (16 frames) late: so a
// USB card's driver counts a card at its own rate, adding whole packets to
// its count and showing it at the packet that completes a period.
const (
	unevenStep   = -1
	unevenFrames = 4000
)

func (c *endingCapture) AvailableToRead() (int, error) {
	if c.Taken() >= c.frames {
		return 0, errCaptureDone
	}
	n, err := c.VirtualCapture.AvailableToRead()
	if c.uneven {
		counted := n + c.Taken()
		k := counted / unevenFrames
		if k*unevenFrames+k%2*16 > counted {
			k--
		}
		// A status read shows the count at once (ShowCount), here as on a
		// card that counts each period.
		n = max(k*unevenFrames+k%2*16, c.Shown()) - c.Taken()
	}
	if counted := c.Taken() + n; err == nil && counted > c.last {
		c.rises++
		c.last = counted
	}
	return n, err
}

func (c *endingCapture) Read() error {
	c.atRead = append(c.atRead, c.rises)
	return c.VirtualCapture.Read()
}

// from is the first buffer the Mic read once its looks had found the count
// risen n times since the start; the number of buffers read for none.
func (c *endingCapture) from(n int) int {
	for k, r := range c.atRead {
		if r >= n {
			return k
		}
	}
	return len(c.atRead)
}

// replayChain is the chain behind the microphone that the voice's replay
// reads: the capture gate, live transcription's sender and client, and the
// voice's tap, as main wires them, with room for every buffer of a test,
// on the clock of a VirtualCapture.
type replayChain struct {
	t       *testing.T
	capture *audiotest.VirtualCapture
	tap     *voice.Tap
	rc      *transcribe.ResilientClient
	writer  io.Writer // the gate's writer, which the microphone writes to
	marks   *markSpy
}

// markSpy passes the gate's writes and marks on to dst, and keeps each time
// the gate marked a buffer captured.
type markSpy struct {
	dst   captureTimedWriter
	marks []time.Time
}

func (s *markSpy) Write(p []byte) (int, error) { return s.dst.Write(p) }

func (s *markSpy) markCaptured(at time.Time) {
	s.marks = append(s.marks, at)
	s.dst.markCaptured(at)
}

func newReplayChain(t *testing.T, capture *audiotest.VirtualCapture, buffers, frames int) *replayChain {
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	tap := voice.NewTap()
	rc := transcribe.NewResilientClient(ctx, nil, transcribe.ResilientConfig{SampleRate: 16000, BufferSize: (buffers + 100) * 2 * frames}, nil, nil)
	sender := transcribe.NewAsyncSender(ctx, rc, buffers+100, nil)
	gate := newCaptureGate(nil, nil, nil)
	gate.SetSampleRate(16000)
	gate.now = capture.Now
	spy := &markSpy{dst: captureTimedWriter{dst: tappedWriter{dst: sender, tap: tap}, sender: sender, tap: tap}}
	return &replayChain{t: t, capture: capture, tap: tap, rc: rc, writer: gate.Writer(spy), marks: spy}
}

// checkMarks fails t if a buffer up to to was timed more than early before
// its capture (late from buffer settled on) or late after it, or less than
// its length less 1 ms after the buffer before unless
// at its read (reads); or if the gate, which got the buffers from first on,
// marked one other than at the time the microphone gave it (stamps): the
// gate passed the microphone's times on unchanged. A buffer before first is
// timed by the microphone's time. It gives the buffers' time furthest from
// their capture, less it (positive for late).
func (c *replayChain) checkMarks(stamps, reads []time.Time, frames, first, to, settled int, early, late time.Duration) time.Duration {
	t := c.t
	t.Helper()
	if len(c.marks.marks) != len(stamps)-first {
		t.Fatalf("the gate marked %d buffers, the microphone wrote %d from buffer %d on", len(c.marks.marks), len(stamps)-first, first)
	}
	marks := slices.Concat(stamps[:first], c.marks.marks)
	length := time.Duration(frames) * time.Second / 16000
	changed, atRead, worst, worstAt := 0, 0, time.Duration(0), -1
	earliest, latest, earliestAt, latestAt := time.Duration(0), time.Duration(0), -1, -1
	for k := 0; k < min(to, len(marks)); k++ {
		if !marks[k].Equal(stamps[k]) {
			changed++
		}
		off := marks[k].Sub(c.capture.Captured((k + 1) * frames))
		if off.Abs() > worst.Abs() {
			worst, worstAt = off, k
		}
		if off < earliest {
			earliest, earliestAt = off, k
		}
		if k >= settled && off < -late {
			t.Errorf("buffer %d marked %v before its capture, want at most %v before from buffer %d on", k, -off, late, settled)
		}
		if off > latest {
			latest, latestAt = off, k
		}
		if k > 0 && marks[k].Equal(reads[k]) {
			atRead++
		} else if k > 0 {
			if step := marks[k].Sub(marks[k-1]); step < length-time.Millisecond {
				t.Errorf("buffer %d marked %v after the buffer before, want at least %v", k, step, length-time.Millisecond)
			}
		}
	}
	if changed > 0 {
		t.Errorf("the gate marked %d buffers other than at the microphone's times, want none", changed)
	}
	if -earliest > early {
		t.Errorf("buffer %d marked %v before its capture, want at most %v before", earliestAt, -earliest, early)
	}
	if latest > late {
		t.Errorf("buffer %d marked %v after its capture, want at most %v after", latestAt, latest, late)
	}
	t.Logf("buffers 0 to %d: timed at most %v from their capture (buffer %d); %d timed at their read; the gate got buffers %d on and changed %d marks", min(to, len(marks))-1, worst, worstAt, atRead, first, changed)
	return worst
}

// heard checks what the voice's replay gets from a wake word into into
// buffer wakeBuffer of frames frames, each buffer's samples its number plus
// 1000, when the chain got the buffers from first on: it fails if the replay
// holds audio from before the wake word, or loses more than lose of the audio
// from it to the end of the buffer after it. It gives how much it lost.
func (c *replayChain) heard(wakeBuffer, first, frames int, into, lose time.Duration) time.Duration {
	t := c.t
	t.Helper()
	length := time.Duration(frames) * time.Second / 16000
	from, exact, ok := c.rc.CapturedAt(time.Duration(wakeBuffer-first)*length + into)
	if !exact || !ok {
		t.Fatalf("control: the live transcription has no capture time for the wake word %v into buffer %d: exact %v, ok %v", into, wakeBuffer, exact, ok)
	}
	out := c.tap.OpenFrom(from)
	var got []int16
	for len(out) > 0 {
		got = append(got, (<-out).PCM...)
	}
	c.tap.CloseOut()
	heard := map[int16]int{}
	for _, v := range got {
		heard[v]++
	}
	wake, next := int16(1000+wakeBuffer), int16(1000+wakeBuffer+1)
	before := 0
	for v, n := range heard {
		if v < wake {
			before += n
		}
	}
	tail := int((length - into) * 16000 / time.Second) // the wake word's buffer from the wake word on
	before += max(heard[wake]-tail, 0)
	lost := max(tail-heard[wake], 0) + max(frames-heard[next], 0)
	samples := func(n int) time.Duration { return time.Duration(n) * time.Second / 16000 }
	t.Logf("the wake word %v into buffer %d marked %v from its capture; the replay got %d samples: %d of the wake word's buffer, %d of the next, %v from before the wake word; %v lost", into, wakeBuffer, from.Sub(c.capture.Captured(wakeBuffer*frames+int(into*16000/time.Second))), len(got), heard[wake], heard[next], samples(before), samples(lost))
	if before > 0 {
		t.Errorf("the wake word %v into buffer %d: the replay got %v from before it, want none", into, wakeBuffer, samples(before))
	}
	if samples(lost) > lose {
		t.Errorf("the wake word %v into buffer %d: the replay lost %v of the audio from it on, want at most %v", into, wakeBuffer, samples(lost), lose)
	}
	return samples(lost)
}

// bufferValue gives each frame of buffer k of frames frames the sample
// k+1000.
func bufferValue(frames int) func(k int) int16 {
	return func(k int) int16 { return int16(1000 + k/frames) }
}

// catchUp is one run of the real Mic, on a VirtualCapture ppm off the
// system's that counts step frames at a time (unevenStep: periods a packet
// apart), into a replayChain: the microphone writes buffers buffers, each
// buffer's samples its number plus 1000, hold(k, capture) holding it up
// after buffer k, and the voice's replay opens at a wake word into into
// buffer wake, or at each of words, once the buffer after it is written. atStart, if set, runs once the capture has started, before
// the Mic's first read; first is how long after the start the Mic first
// reads, and bound how far from its capture the Mic may time a buffer, or
// with early set, how far after it (early: how far before; from buffer
// settleAt on, or the buffer read at the settle-th rise of the count since
// the start, no more than bound). The card captures its first frame delay
// after the start call returns. The
// chain gets
// the buffers from chainBefore before the wake word's on: the replay holds
// the last 2 s (the tap's ring), and the transcription times the wake word
// by its own buffer.
type catchUp struct {
	step          int
	ppm           float64
	words         []wakeWord
	buffers, wake int
	into, first   time.Duration
	bound, early  time.Duration
	settle        int // rises
	settleAt      int // a buffer
	delay, takes  time.Duration
	hold          func(k int, capture *audiotest.VirtualCapture) time.Duration
	atStart       func(capture *audiotest.VirtualCapture)
	gateFirst     bool
	// status is how often another program reads the stream's status, from
	// the start until buffer statusTo's capture (statusEnding); 0 for never.
	status   time.Duration
	statusTo int
}

// statusEnding is an endingCapture whose status another program reads, as
// accept-voice.sh's capture_state reads each capture substream's /proc status
// (a read makes the stream count every frame it has captured: ShowCount):
// every every until switchAt, none after. Each read shows the count at its
// own time, which the Mic sees at its next look.
type statusEnding struct {
	*endingCapture
	every          time.Duration
	next, switchAt time.Time
}

func (s *statusEnding) AvailableToRead() (int, error) {
	for now := s.Now(); s.every > 0 && s.next.Before(s.switchAt) && !now.Before(s.next); {
		s.ShowCountAt(s.next)
		s.next = s.next.Add(s.every)
	}
	return s.endingCapture.AvailableToRead()
}

// wakeWord is a wake word into into buffer at.
type wakeWord struct {
	at   int
	into time.Duration
}

// wakeWords is a wake word into each of intos into each of buffers.
func wakeWords(buffers []int, intos []time.Duration) []wakeWord {
	var words []wakeWord
	for _, at := range buffers {
		for _, into := range intos {
			words = append(words, wakeWord{at, into})
		}
	}
	return words
}

// run runs c, and fails t if the Mic timed a buffer outside c's bounds
// from its capture, the gate marked any buffer other than at the microphone's
// time, or the replay holds audio from before the wake word or loses more
// than lose of the audio from it on. It gives the time furthest from a
// buffer's capture, less it, and what the replay lost.
func (c *catchUp) run(t *testing.T, lose time.Duration) (worst, lost time.Duration) {
	t.Helper()
	const frames = 4000 // 250 ms at 16 kHz, as the unit's microphone reads
	step := c.step
	if step == unevenStep {
		step = 1
	}
	virtual := audiotest.NewVirtualCapture(time.Now().Add(-3*time.Hour), 16000*(1+c.ppm/1e6), step)
	virtual.Value = bufferValue(frames)
	virtual.Delay, virtual.StartTakes = c.delay, c.takes
	capture := &endingCapture{VirtualCapture: virtual, frames: c.buffers * frames, uneven: c.step == unevenStep}
	status := &statusEnding{endingCapture: capture, every: c.status}
	virtual.UseThrough(t, status)
	mic, err := audio.NewMic("", 16000, frames)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mic.Close() }()
	if err := mic.Start(); err != nil {
		t.Fatal(err)
	}
	status.next, status.switchAt = virtual.Now().Add(c.status), virtual.Captured(c.statusTo*frames)
	if c.atStart != nil {
		c.atStart(virtual)
	}
	virtual.Advance(c.first)
	words := c.words
	if len(words) == 0 {
		words = []wakeWord{{c.wake, c.into}}
	}
	first := words[0].at
	for _, w := range words {
		first = min(first, w.at)
	}
	first = max(first-chainBefore, 0)
	chain := newReplayChain(t, virtual, c.buffers-first, frames)
	opened := 0
	held := &heldTimedWriter{dst: chain.writer, capture: virtual, from: first, gateFirst: c.gateFirst, hold: func(k int) time.Duration {
		if c.hold == nil {
			return 0
		}
		return c.hold(k, virtual)
	}, after: func(k int) {
		for _, w := range words {
			if w.at+1 == k {
				opened++
				lost = max(lost, chain.heard(w.at, first, frames, w.into, lose))
			}
		}
	}}
	if err := mic.Stream(held); !errors.Is(err, errCaptureDone) {
		t.Fatalf("Stream: %v, want %v", err, errCaptureDone)
	}
	if opened != len(words) {
		t.Fatalf("control: the replay opened at %d of %d wake words", opened, len(words))
	}
	early := c.bound
	if c.early > 0 {
		early = c.early
	}
	settled := c.buffers
	switch {
	case c.settleAt > 0:
		settled = c.settleAt
	case c.settle > 0:
		settled = capture.from(c.settle)
		if settled >= c.buffers {
			t.Fatalf("control: the looks found the count risen %d times in %d buffers, want %d", capture.rises, c.buffers, c.settle)
		}
	}
	worst = chain.checkMarks(held.stamps, held.reads, frames, first, c.buffers, settled, early, c.bound)
	return worst, lost
}

// chainBefore is how many buffers before the wake word's a catchUp's chain
// gets: 3 s, more than the 2 s the tap keeps.
const chainBefore = 12

// lateFor holds the microphone up so it reads buffers from to to-1 late
// after their capture, then lets it catch up.
func lateFor(from, to int, late time.Duration) func(k int, capture *audiotest.VirtualCapture) time.Duration {
	return func(k int, capture *audiotest.VirtualCapture) time.Duration {
		if next := k + 1; next >= from && next < to {
			return max(capture.Captured((next+1)*4000).Add(late).Sub(capture.Now()), 0)
		}
		return 0
	}
}

// gapIn makes the capture drop gap of audio as the microphone writes buffer
// at, before into a hold of hold in all (none for 0).
func gapIn(at int, gap, before, hold time.Duration) func(k int, capture *audiotest.VirtualCapture) time.Duration {
	return func(k int, capture *audiotest.VirtualCapture) time.Duration {
		if k != at {
			return 0
		}
		capture.Advance(before)
		capture.Drop(gap)
		return hold - before
	}
}

// TestTheVoiceHearsFromTheWakeWordAfterTheMicCatchesUp fails if, after the
// microphone was read late by up to a period for a long while and then caught
// up, the voice's replay holds audio from before a wake word 20 ms before a
// buffer's end, or loses more than a look (10 ms) of the audio from the wake
// word on; or if the capture gate marked a buffer other than at the
// microphone's time. The audio runs through the real Mic, capture gate, live
// transcription's sender and client, and the voice's tap, which get the last
// 3 s before the wake word (the tap keeps 2 s); the capture stream counts
// each frame, whole 100, 250 or 375 ms periods, or 250 ms periods that end a
// packet apart (unevenStep). The Mic's time of every buffer is checked
// against the bounds its row states: a look and 1 ms once the reads catch
// up; in case 1, the looks' bounds and a look and 1 ms (a period less the
// lateness, 50 ms, early; the lateness, 200 ms, late); with a gap, the gap
// and 1 ms early, and a look and 1 ms late. Timed by the count and the buffer before
// plus a buffer's length and a margin, the buffers read late came to be timed
// as late as their reads, and the buffer read after the catch-up overlapped
// the one before by as much: the replay started in the later buffer, and
// lost the wake word's 20 ms and as much of the buffer after it as the reads
// had been late.
//
// The stated limits run too, with a wake word before and after the reads
// catch up, losing at most the look and 1 ms: case 1, reads 200 ms late for
// 30 min on a capture clock 0.2% slow or fast; case 2, a 300 or 600 ms gap
// inside a backlog. So do a wake word in the first buffer after a first read
// 450 ms after the start, and wake words before, across and after a 300 ms
// gap, with the reads caught up and in a 1 s hold.
func TestTheVoiceHearsFromTheWakeWordAfterTheMicCatchesUp(t *testing.T) {
	const into = 230 * time.Millisecond // 20 ms before the buffer's end
	const look = 11 * time.Millisecond  // a look and 1 ms
	steps := []struct {
		name string
		step int
	}{{"each frame", 1}, {"100 ms periods", 1600}, {"250 ms periods", 4000}, {"375 ms periods", 6000}, {"250 ms periods a packet apart", unevenStep}}
	for _, c := range steps {
		for _, late := range []time.Duration{0, 100 * time.Millisecond, 200 * time.Millisecond, 249 * time.Millisecond} {
			t.Run(fmt.Sprintf("%s, read %v late for buffers 100 to 999", c.name, late), func(t *testing.T) {
				(&catchUp{step: c.step, buffers: 1100, wake: 1098, into: into, bound: look, hold: lateFor(100, 1000, late)}).run(t, 10*time.Millisecond)
			})
		}
	}
	// The reviewer's late count in a backlog, with the gate written before
	// the hold, as the microphone loop writes: the period that completes
	// buffer 101 counted 200 ms late while the reads come 100 ms late. Taken
	// at once, its bound timed the buffers after it 100 ms late until the
	// catch-up, and the replay lost 90 ms of the wake word's.
	t.Run("250 ms periods, a period counted 200ms late while the reads are 100ms late, the gate written first, the wake word 170 or 230ms into its buffer", func(t *testing.T) {
		late := lateFor(20, 200, 100*time.Millisecond)
		(&catchUp{step: 4000, buffers: 103, words: wakeWords([]int{101}, []time.Duration{170 * time.Millisecond, into}), bound: look, gateFirst: true, hold: func(k int, capture *audiotest.VirtualCapture) time.Duration {
			if k == 100 {
				capture.CountLate(capture.Taken()+4000, 200*time.Millisecond)
			}
			return late(k, capture)
		}}).run(t, look)
	})
	const phaseFrom, phaseTo = 10, 10 + 7200 // 30 min
	for _, c := range []struct {
		name string
		step int
	}{{"each frame", 1}, {"250 ms periods", 4000}} {
		for _, ppm := range []float64{-2000, 2000} {
			t.Run(fmt.Sprintf("case 1, %s, a clock %+.1f%% off, 200ms late for 30 min, wake words before and after the catch-up", c.name, ppm/1e4), func(t *testing.T) {
				(&catchUp{step: c.step, ppm: ppm, buffers: phaseTo + 3, words: wakeWords([]int{phaseTo - 3, phaseTo + 1}, []time.Duration{into}), early: 50*time.Millisecond + look, bound: 200*time.Millisecond + look, hold: lateFor(phaseFrom, phaseTo, 200*time.Millisecond)}).run(t, 11*time.Millisecond)
			})
		}
		for _, gap := range []time.Duration{300 * time.Millisecond, 600 * time.Millisecond} {
			for _, before := range []time.Duration{0, 300 * time.Millisecond} {
				t.Run(fmt.Sprintf("case 2, %s, a %v gap %v into a 1s hold, wake words in the backlog and after the catch-up", c.name, gap, before), func(t *testing.T) {
					(&catchUp{step: c.step, buffers: 108, words: wakeWords([]int{101, 106}, []time.Duration{into}), early: gap + time.Millisecond, bound: look, hold: gapIn(100, gap, before, time.Second)}).run(t, 11*time.Millisecond)
				})
			}
		}
	}
	for _, c := range steps {
		t.Run(c.name+", the wake word in the first buffer, first read 450ms after the start", func(t *testing.T) {
			(&catchUp{step: c.step, buffers: 3, wake: 0, into: into, first: 450 * time.Millisecond, bound: look}).run(t, 11*time.Millisecond)
		})
		for _, hold := range []time.Duration{0, time.Second} {
			t.Run(fmt.Sprintf("%s, wake words before, across, after and two buffers after a 300ms gap, a %v hold", c.name, hold), func(t *testing.T) {
				words := []wakeWord{{100, 100 * time.Millisecond}, {100, into}, {101, 100 * time.Millisecond}, {102, 100 * time.Millisecond}}
				(&catchUp{step: c.step, buffers: 104, words: words, early: 300*time.Millisecond + time.Millisecond, bound: look, hold: gapIn(100, 300*time.Millisecond, 0, hold)}).run(t, 11*time.Millisecond)
			})
		}
	}
}

// TestTheVoiceHearsFromTheWakeWordAfterAPartialCount fails if, when a status
// read makes the stream count part of a period once (as a read of its /proc
// status does on Linux, which the acceptance runs do on the loopback
// microphone), the Mic times a buffer more than a look (10 ms) and 1 ms from
// its capture, or the voice's replay holds audio from before a wake word, or
// loses any of the audio from it on, with the wake word 20, 60, 125, 180 or
// 230 ms into a buffer; on 100, 250 or 375 ms periods, or 250 ms periods that
// end a packet apart, on a capture clock as fast as the system's or 100 ppm
// slow or fast, the gate written first. Two cases: the status read 20, 60,
// 125, 180 or 240 ms after buffer 119's capture, 30 s in, the reads then
// 200 ms late for buffers 1200 to 1299, and the wake word in buffer 1299 or
// 1300, read at the catch-up; and the status read 60, 170 or 730 ms after
// the start, at the Mic's first look, the reads 200 ms late for buffers 1 to
// 100, and the wake word in buffer 2, 3, 99, 100 or 101 (not 730 ms on
// 100 ms periods, where a period ends before the look after the late read
// and the Mic never sees the part). The part of a period became the least
// rise since the start, so each later period's rise, two steps or more by
// it, bounded only the count before plus the part: the Mic timed the buffers
// at the catch-up up to 140 ms late, and the replay lost up to 140 ms on
// 250 ms periods and 75 ms on 375 ms periods (finding C). Taken from the
// first rises between two close looks, the longest single step was the part
// or the rest of its period when the reads came late before a whole period
// rose between two, and the Mic timed buffers up to 182 ms late.
func TestTheVoiceHearsFromTheWakeWordAfterAPartialCount(t *testing.T) {
	const shownAt = 119
	intos := []time.Duration{20 * time.Millisecond, 60 * time.Millisecond, 125 * time.Millisecond, 180 * time.Millisecond, 230 * time.Millisecond}
	for _, c := range []struct {
		name   string
		step   int
		period int
	}{{"100 ms periods", 1600, 1600}, {"250 ms periods", 4000, 4000}, {"250 ms periods a packet apart", unevenStep, unevenFrames}, {"375 ms periods", 6000, 6000}} {
		for _, ppm := range []float64{0, 100, -100} {
			for _, shown := range []time.Duration{20 * time.Millisecond, 60 * time.Millisecond, 125 * time.Millisecond, 180 * time.Millisecond, 240 * time.Millisecond} {
				t.Run(fmt.Sprintf("%s, %+.0f ppm, part of a period shown %v after buffer %d", c.name, ppm, shown, shownAt), func(t *testing.T) {
					late := lateFor(1200, 1300, 200*time.Millisecond)
					counted := 0
					(&catchUp{step: c.step, ppm: ppm, buffers: 1302, words: wakeWords([]int{1299, 1300}, intos), bound: 11 * time.Millisecond, gateFirst: true, hold: func(k int, capture *audiotest.VirtualCapture) time.Duration {
						if k == shownAt {
							capture.Advance(shown)
							counted = capture.ShowCount()
						}
						return late(k, capture)
					}}).run(t, 0)
					if r := counted % c.period; r == 0 || r == 16 {
						t.Errorf("control: the status read showed %d frames, a period's end, want part of a period", counted)
					}
				})
			}
			for _, shown := range []time.Duration{60 * time.Millisecond, 170 * time.Millisecond, 730 * time.Millisecond} {
				if shown == 730*time.Millisecond && c.period == 1600 {
					continue // the Mic never sees the part (above)
				}
				t.Run(fmt.Sprintf("%s, %+.0f ppm, part of a period shown %v after the start, at the first look", c.name, ppm, shown), func(t *testing.T) {
					counted := 0
					(&catchUp{step: c.step, ppm: ppm, buffers: 104, words: wakeWords([]int{2, 3, 99, 100, 101}, intos), bound: 11 * time.Millisecond, gateFirst: true, hold: lateFor(1, 101, 200*time.Millisecond), atStart: func(capture *audiotest.VirtualCapture) {
						capture.Advance(shown)
						counted = capture.ShowCount()
					}}).run(t, 0)
					if r := counted % c.period; r == 0 || r == 16 {
						t.Errorf("control: the status read showed %d frames, a period's end, want part of a period", counted)
					}
				})
			}
		}
	}
}

// startSteps are the capture streams the start rows run on, with the
// buffers a period of each spans, rounded up.
var startSteps = []struct {
	name    string
	step    int
	buffers int
}{{"each frame", 1, 1}, {"100 ms periods", 1600, 1}, {"250 ms periods", 4000, 1}, {"375 ms periods", 6000, 2}, {"250 ms periods a packet apart", unevenStep, 1}}

// TestTheVoiceHearsFromTheWakeWordWhenTheCardBeginsLate fails if, when the
// card captures its first frame 50 ms after the stream's start call returned
// at once (a delay the start call does not explain), the Mic times a buffer
// more than the delay and 1 ms before its capture, more than a look (10 ms)
// and 1 ms after it, or, from the buffer read at the third rise of the count
// since the start, more than a look and 1 ms before it; or if the voice's
// replay holds audio from before a wake word, or loses any of the audio from
// it on, with the wake word 20, 60, 125, 180 or 230 ms into one of the first
// 6 buffers, the first read 0 or 700 ms after the start and the reads
// keeping up; on a stream that counts each frame, 100, 250 or 375 ms
// periods, or 250 ms periods that end a packet apart, the gate written
// first (option (ii) of the review, (g)). With the reads 100 ms
// behind for the first 20 buffers as well, no look pins the time until they
// catch up: the same holds with the buffers within a look and 1 ms from one
// period of the count after the first buffer read once they caught up, with
// the wake word in one of the first 3 buffers or around the catch-up.
func TestTheVoiceHearsFromTheWakeWordWhenTheCardBeginsLate(t *testing.T) {
	const (
		delay     = 50 * time.Millisecond
		look      = 11 * time.Millisecond
		behindFor = 20
	)
	intos := []time.Duration{20 * time.Millisecond, 60 * time.Millisecond, 125 * time.Millisecond, 180 * time.Millisecond, 230 * time.Millisecond}
	for _, c := range startSteps {
		for _, first := range []time.Duration{0, 700 * time.Millisecond} {
			t.Run(fmt.Sprintf("%s, first read %v after the start, wake words in buffers 0 to 5", c.name, first), func(t *testing.T) {
				(&catchUp{step: c.step, delay: delay, first: first, buffers: 8, words: wakeWords([]int{0, 1, 2, 3, 4, 5}, intos), early: delay + time.Millisecond, bound: look, settle: 3, gateFirst: true}).run(t, 0)
			})
		}
		t.Run(fmt.Sprintf("%s, the reads 100ms behind for %d buffers, wake words in buffers 0 to 2 and %d to %d", c.name, behindFor, behindFor-1, behindFor+2), func(t *testing.T) {
			words := wakeWords([]int{0, 1, 2, behindFor - 1, behindFor, behindFor + 1, behindFor + 2}, intos)
			(&catchUp{step: c.step, delay: delay, buffers: behindFor + max(c.buffers, 2) + 2, words: words, early: delay + time.Millisecond, bound: look, settleAt: behindFor + c.buffers, gateFirst: true, hold: lateFor(0, behindFor, 100*time.Millisecond)}).run(t, 0)
		})
	}
}

// lateStartLimit is the most of the audio from a wake word the voice's
// replay may lose when the card begins 20 ms or more after the start call
// and one of the first periods is counted late
// (TestTheVoiceLosesNoMoreThanTheLimitWhenTheCardBeginsLateAndCountsLate):
// the PR's Limits, by the stream's step and the count's lateness, each the
// loss measured at the head plus 1 ms. A stream that counts each frame, or
// whose periods end a packet apart, loses nothing; 100 ms periods lose 40 ms
// of a count 50 ms late, and nothing of a later one (the next period ends
// first); 250 ms periods lose 40, 90 and 190 ms of a count 50, 100 and 200 ms
// late, and 375 ms periods 44, 94 and 194 ms.
func lateStartLimit(step int, late time.Duration) time.Duration {
	lost := map[int]map[time.Duration]time.Duration{
		1600: {50 * time.Millisecond: 40 * time.Millisecond},
		4000: {50 * time.Millisecond: 40 * time.Millisecond, 100 * time.Millisecond: 90 * time.Millisecond, 200 * time.Millisecond: 190 * time.Millisecond},
		6000: {50 * time.Millisecond: 44 * time.Millisecond, 100 * time.Millisecond: 94 * time.Millisecond, 200 * time.Millisecond: 194 * time.Millisecond},
	}
	return lost[step][late] + time.Millisecond
}

// TestTheVoiceLosesNoMoreThanTheLimitWhenTheCardBeginsLateAndCountsLate
// fails if, when the card captures its first frame 20 or 50 ms after the
// stream's start call returned at once and the stream counts its second or
// third period 50, 100 or 200 ms late, with the first read 0, 200 or 700 ms
// after the start and the reads keeping up, the voice's replay holds audio from
// before a wake word 20, 125 or 230 ms into one of the first 6 buffers, or
// loses more of the audio from it on than lateStartLimit, the limit the PR
// states; on a stream that counts each frame, 100, 250 or 375 ms periods,
// or 250 ms periods that end a packet apart, the gate written first. The
// late begin is a jump the start call does not explain, so it waits for the
// next rise to agree; the late count is that rise, and the time moves late
// by up to the lateness, so the first buffer timed at its read overlaps the
// one before. It pins the limit: a change that loses more fails it.
func TestTheVoiceLosesNoMoreThanTheLimitWhenTheCardBeginsLateAndCountsLate(t *testing.T) {
	intos := []time.Duration{20 * time.Millisecond, 125 * time.Millisecond, 230 * time.Millisecond}
	for _, c := range startSteps {
		period := c.step
		if period == unevenStep {
			period = unevenFrames
		}
		for _, late := range []time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond} {
			limit := lateStartLimit(c.step, late)
			var most time.Duration
			mostAt := ""
			for _, delay := range []time.Duration{20 * time.Millisecond, 50 * time.Millisecond} {
				for _, counted := range []int{2, 3} {
					for _, first := range []time.Duration{0, 200 * time.Millisecond, 700 * time.Millisecond} {
						name := fmt.Sprintf("%s, the card %v late, period %d counted %v late, first read %v after the start", c.name, delay, counted, late, first)
						t.Run(name, func(t *testing.T) {
							r := catchUp{step: c.step, delay: delay, first: first, buffers: 8, words: wakeWords([]int{0, 1, 2, 3, 4, 5}, intos), bound: time.Second, gateFirst: true, atStart: func(capture *audiotest.VirtualCapture) {
								capture.CountLate((counted-1)*max(period, 1600)+1, late)
							}}
							if _, lost := r.run(t, limit); lost > most || mostAt == "" {
								most, mostAt = lost, name
							}
						})
					}
				}
			}
			t.Logf("LIMIT %s, a count %v late: at most %v lost (%s); limit %v", c.name, late, most, mostAt, limit)
		}
	}
}

// slowStartLimit is the most of the audio from a wake word the voice's
// replay may lose when the stream's start call takes takes, the card
// capturing from the call's start, and the first or second period is counted
// late by late
// (TestTheVoiceLosesNoMoreThanTheLimitAfterASlowStartCallAndALateCount): the
// PR's Limits, by the stream's step, the start call and the lateness, each the
// loss measured at the head plus 1 ms. A stream that counts each frame, or
// 100 ms periods, loses nothing; 250 ms periods lose 40, 50, 90 and 190 ms of
// a count 50, 60, 100 and 200 ms late after a start call of 50, 100, 100 and
// 300 ms, 375 ms periods 44, 54, 94 and 194 ms, and 250 ms periods that end a
// packet apart 49, 59 and 99 ms of the first three, and 49 ms of a count
// 200 ms late after a 100 ms call. The other rows lose nothing.
func slowStartLimit(step int, takes, late time.Duration) time.Duration {
	type call struct{ takes, late time.Duration }
	ms := time.Millisecond
	lost := map[int]map[call]time.Duration{
		4000:       {{50 * ms, 50 * ms}: 40 * ms, {100 * ms, 60 * ms}: 50 * ms, {100 * ms, 100 * ms}: 90 * ms, {300 * ms, 200 * ms}: 190 * ms},
		6000:       {{50 * ms, 50 * ms}: 44 * ms, {100 * ms, 60 * ms}: 54 * ms, {100 * ms, 100 * ms}: 94 * ms, {300 * ms, 200 * ms}: 194 * ms},
		unevenStep: {{50 * ms, 50 * ms}: 49 * ms, {100 * ms, 60 * ms}: 59 * ms, {100 * ms, 100 * ms}: 99 * ms, {100 * ms, 200 * ms}: 49 * ms},
	}
	return lost[step][call{takes, late}] + time.Millisecond
}

// TestTheVoiceLosesNoMoreThanTheLimitAfterASlowStartCallAndALateCount fails
// if, when the stream's start call takes 2, 50, 100 or 300 ms, the card
// capturing from the call's start, and the stream counts its first or second
// period 20 to 200 ms late, with the reads keeping up from the call's return,
// the voice's replay holds audio from before a wake word 20, 125 or 230 ms
// into one of the first 6 buffers, or loses more of the audio from it on than
// slowStartLimit, the limit the PR states; on a stream that counts each
// frame, 100, 250 or 375 ms periods, or 250 ms periods that end a packet
// apart, the gate written first. On 250 ms periods it also fails so with the
// reads 100 ms late for buffers 1 to 400 and wake words in buffers 0 to 3,
// 400 and 401. Among the first rises since the start, a jump no larger than
// the start call and a look moves the time at once, as a card that began
// capturing during the call would show; a count late by no more than that is
// taken for one, and the buffer after it, timed at its read, overlaps it. It
// pins the limit: a change that loses more fails it, as one that lets a
// larger jump move the time at once does.
func TestTheVoiceLosesNoMoreThanTheLimitAfterASlowStartCallAndALateCount(t *testing.T) {
	const backlog = 400
	intos := []time.Duration{20 * time.Millisecond, 125 * time.Millisecond, 230 * time.Millisecond}
	calls := []struct{ takes, late time.Duration }{
		{2 * time.Millisecond, 20 * time.Millisecond},
		{50 * time.Millisecond, 50 * time.Millisecond},
		{100 * time.Millisecond, 60 * time.Millisecond},
		{100 * time.Millisecond, 100 * time.Millisecond},
		{100 * time.Millisecond, 200 * time.Millisecond},
		{300 * time.Millisecond, 200 * time.Millisecond},
	}
	for _, c := range startSteps {
		period := c.step
		if period == unevenStep {
			period = unevenFrames
		}
		for _, s := range calls {
			limit := slowStartLimit(c.step, s.takes, s.late)
			var most time.Duration
			mostAt := ""
			note := func(name string, lost time.Duration) {
				if lost > most || mostAt == "" {
					most, mostAt = lost, name
				}
			}
			for _, counted := range []int{1, 2} {
				countLate := func(capture *audiotest.VirtualCapture) {
					capture.CountLate((counted-1)*max(period, 1600)+1, s.late)
				}
				name := fmt.Sprintf("%s, a start call of %v, period %d counted %v late, the reads keeping up", c.name, s.takes, counted, s.late)
				t.Run(name, func(t *testing.T) {
					r := catchUp{step: c.step, delay: -s.takes, takes: s.takes, buffers: 8, words: wakeWords([]int{0, 1, 2, 3, 4, 5}, intos), bound: time.Second, gateFirst: true, atStart: countLate}
					_, lost := r.run(t, limit)
					note(name, lost)
				})
			}
			if c.step == 4000 && s.takes == 100*time.Millisecond && s.late <= 100*time.Millisecond {
				name := fmt.Sprintf("%s, a start call of %v, period 1 counted %v late, the reads 100ms late for buffers 1 to %d", c.name, s.takes, s.late, backlog)
				t.Run(name, func(t *testing.T) {
					r := catchUp{step: c.step, delay: -s.takes, takes: s.takes, buffers: backlog + 3, words: wakeWords([]int{0, 1, 2, 3, backlog, backlog + 1}, intos), bound: time.Second, gateFirst: true, hold: lateFor(1, 1+backlog, 100*time.Millisecond), atStart: func(capture *audiotest.VirtualCapture) {
						capture.CountLate(1, s.late)
					}}
					_, lost := r.run(t, limit)
					note(name, lost)
				})
			}
			t.Logf("LIMIT %s, a start call of %v, a count %v late: at most %v lost (%s); limit %v", c.name, s.takes, s.late, most, mostAt, limit)
		}
	}
}

// beforeLearningLimit is the most of the audio from a wake word the voice's
// replay may lose, with the reads 200 ms late for 30 min from the 10th
// buffer on a capture clock ppm fast, before the Mic learned its rate
// (TestTheVoiceLosesNoMoreThanTheLimitBeforeTheRateIsLearned): the PR's
// Limits, each the loss measured at the head, rounded up to a whole ms, and
// 1 ms. The times drift late by the clock's error, up to the lateness, and
// the first buffer read on time steps back onto the last one read late by as
// much: on 250 ms periods the replay loses 36.06, 90.13, 180.25, 200 and
// 200 ms of a wake word in that overlap at 20, 50, 100, 1000 and 2000 ppm,
// on 250 ms periods that end a packet apart 26.06, 80.13, 170.25, 189.06 and
// 189.06 ms. Other streams lose nothing, within a look and 1 ms.
func beforeLearningLimit(step int, ppm float64) time.Duration {
	ms := time.Millisecond
	lost := map[int]map[float64]time.Duration{
		4000:       {20: 37 * ms, 50: 91 * ms, 100: 181 * ms, 1000: 200 * ms, 2000: 200 * ms},
		unevenStep: {20: 27 * ms, 50: 81 * ms, 100: 171 * ms, 1000: 190 * ms, 2000: 190 * ms},
	}
	if l, ok := lost[step][ppm]; ok {
		return l + ms
	}
	return 11 * ms
}

// TestTheVoiceLosesNoMoreThanTheLimitBeforeTheRateIsLearned fails if the
// voice's replay holds audio from before a wake word 20, 125 or 230 ms into
// one of the last two buffers read late or the first two read on time, or
// loses more of the audio from it on than beforeLearningLimit, the limit the
// PR states: the reads 200 ms late for 30 min from the 10th buffer, on a
// capture clock 20, 50, 100, 1000 or 2000 ppm fast, before the Mic learned
// its rate, on 250 ms periods and 250 ms periods that end a packet apart,
// and at 2000 ppm on a stream that counts each frame, 100 or 375 ms
// periods. It also fails if, with the capture beginning 20 ms before the
// start and the first read 700 ms after it, a wake word in one of the first 6
// buffers loses more than 21 ms on 250 ms periods, the limit the PR states,
// or more than 11 ms on the other streams. The gate is written first, as the
// microphone loop writes. It pins the limit: a change that lets the times
// drift further fails it.
func TestTheVoiceLosesNoMoreThanTheLimitBeforeTheRateIsLearned(t *testing.T) {
	const from, to = 10, 10 + 7200 // 30 min
	const look = 11 * time.Millisecond
	intos := []time.Duration{20 * time.Millisecond, 125 * time.Millisecond, 230 * time.Millisecond}
	for _, c := range startSteps {
		ppms := []float64{2000}
		if c.step == 4000 || c.step == unevenStep {
			ppms = []float64{20, 50, 100, 1000, 2000}
		}
		for _, ppm := range ppms {
			limit := beforeLearningLimit(c.step, ppm)
			t.Run(fmt.Sprintf("%s, a clock %+.0f ppm off, 200ms late for 30 min, wake words in buffers %d to %d", c.name, ppm, to-2, to+1), func(t *testing.T) {
				r := catchUp{step: c.step, ppm: ppm, buffers: to + 3, words: wakeWords([]int{to - 2, to - 1, to, to + 1}, intos), early: 50*time.Millisecond + look, bound: 200*time.Millisecond + look, gateFirst: true, hold: lateFor(from, to, 200*time.Millisecond)}
				_, lost := r.run(t, limit)
				t.Logf("LIMIT %s, %+.0f ppm: %v lost; limit %v", c.name, ppm, lost, limit)
			})
		}
		limit := look
		if c.step == 4000 {
			limit = 21 * time.Millisecond
		}
		t.Run(c.name+", capture 20ms before the start, first read 700ms after it, wake words in buffers 0 to 5", func(t *testing.T) {
			r := catchUp{step: c.step, delay: -20 * time.Millisecond, first: 700 * time.Millisecond, buffers: 8, words: wakeWords([]int{0, 1, 2, 3, 4, 5}, intos), early: look, bound: 20*time.Millisecond + look, gateFirst: true}
			_, lost := r.run(t, limit)
			t.Logf("LIMIT %s, capture 20ms before the start: %v lost; limit %v", c.name, lost, limit)
		})
	}
}

// TestTheVoiceLosesNoMoreThanTheLimitWhenTwoPeriodsInARowAreCountedLate fails
// if, with the reads keeping up, the card counts two periods in a row late by
// 50, 100 or 200 ms each, and the voice's replay holds audio from before a
// wake word 20, 60, 125, 180 or 230 ms into one of the buffers written at
// and after the first late count, or loses more of the audio from it on than
// the limit the PR states: the lateness less 10 ms on 100 and 250 ms
// periods, less 5 ms on 375 ms periods, and none on a stream that counts each
// frame; or if the Mic times a buffer more than a look (10 ms) and 1 ms
// before its capture, or more than the lateness after it. The second late
// rise agrees with the first, so the clock takes the pair as a step and
// times the buffers late by the lateness less a look; the next rise, on time,
// steps the time back, and a wake word in the buffer it steps back onto loses
// that much. On 375 ms periods the chain's normal time is already up to 5 ms
// late, inside the look, so the loss there is the lateness less about 5 ms.
// The gate is written first, as the microphone loop writes. It pins the
// limit: a change that loses more fails it.
func TestTheVoiceLosesNoMoreThanTheLimitWhenTwoPeriodsInARowAreCountedLate(t *testing.T) {
	const at = 30
	const look = 11 * time.Millisecond
	intos := []time.Duration{20 * time.Millisecond, 60 * time.Millisecond, 125 * time.Millisecond, 180 * time.Millisecond, 230 * time.Millisecond}
	for _, c := range []struct {
		name string
		step int
		less time.Duration // the limit is the lateness less this; all of it for none
	}{{"each frame", 1, 0}, {"100 ms periods", 1600, 10 * time.Millisecond}, {"250 ms periods", 4000, 10 * time.Millisecond}, {"375 ms periods", 6000, 5 * time.Millisecond}} {
		for _, late := range []time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond} {
			limit := late - c.less
			if c.less == 0 {
				limit = 0
			}
			t.Run(fmt.Sprintf("%s, two periods counted %v late, wake words in buffers %d to %d", c.name, late, at, at+4), func(t *testing.T) {
				r := catchUp{step: c.step, buffers: at + 10, words: wakeWords([]int{at, at + 1, at + 2, at + 3, at + 4}, intos), early: look, bound: late, gateFirst: true, hold: func(k int, capture *audiotest.VirtualCapture) time.Duration {
					if k == at {
						capture.CountLateRun(capture.Taken()+c.step, 2, late)
					}
					return 0
				}}
				worst, lost := r.run(t, limit)
				t.Logf("LIMIT %s, two periods counted %v late: timed at most %v from the capture, %v lost; limit %v", c.name, late, worst, lost, limit)
			})
		}
	}
}

// TestTheVoiceTimesALongLateReadByTheLearnedRate fails if, after 20 min of
// reads that keep up on 250 ms periods, the reads 200 ms late for 30 min put
// a buffer further before its capture than the PR's Limits state, or more
// than a look and 1 ms after it, or the voice's replay holds audio from
// before a wake word 20, 125 or 230 ms into one of the last two buffers read
// late or the first two read on time, or loses any of the audio from it on;
// on a capture clock at its nominal rate and one 8 ppm slow, the gate
// written first. The rate is learned once the range of rates the bounds
// allow is 20 ppm wide and is then the middle of the range, up to 10 ppm
// off. The range narrows as the looks come to fall at other times in the
// period, and while they fall at one time it narrows only to about a look
// over the time the reads kept up: after 20 min it was 4.17 ppm off on the
// clock at its nominal rate, and still the nominal rate, 8 ppm off, on the
// clock 8 ppm slow. A late read adds no bound that narrows it, so the times
// drift by it until the looks' bound stops them: the last buffer read late
// was 11.88 and 24.00 ms early. The limits are those, rounded up to 0.1 ms:
// a rate further off makes the times drift further and fails it.
func TestTheVoiceTimesALongLateReadByTheLearnedRate(t *testing.T) {
	const from, to = 4800, 4800 + 7200 // 20 min, then 30 min
	const look = 11 * time.Millisecond
	intos := []time.Duration{20 * time.Millisecond, 125 * time.Millisecond, 230 * time.Millisecond}
	for _, c := range []struct {
		ppm   float64
		early time.Duration
	}{{0, 11900 * time.Microsecond}, {-8, 24100 * time.Microsecond}} {
		t.Run(fmt.Sprintf("250 ms periods, a clock %+.0f ppm off, 20 min on time, then 200ms late for 30 min", c.ppm), func(t *testing.T) {
			r := catchUp{step: 4000, ppm: c.ppm, buffers: to + 3, words: wakeWords([]int{to - 2, to - 1, to, to + 1}, intos), early: c.early, bound: look, gateFirst: true, hold: lateFor(from, to, 200*time.Millisecond)}
			worst, lost := r.run(t, 0)
			t.Logf("LEARNED %+.0f ppm: timed at most %v from the capture, %v lost; limit %v early", c.ppm, worst, lost, c.early)
		})
	}
}

// TestTheVoiceHearsFromTheWakeWordAfterACountLateAtTheStart fails if, when
// the stream counts one of the first periods after the start 50, 100 or
// 200 ms late, the Mic times a buffer more than a look (10 ms) and 1 ms from
// its capture, or the voice's replay holds audio from before a wake word, or
// loses any of the audio from it on, with the wake word 20, 60, 125, 180 or
// 230 ms into a buffer; on a stream that counts each frame, 100, 250 or
// 375 ms periods, or 250 ms periods that end a packet apart. The unit's
// microphone reads 250 ms buffers through PortAudio, which asks ALSA for
// 250 ms periods. Two cases, the gate written first, as the microphone loop
// writes: the reads keep up, with the first read 0, 100 or 200 ms after the
// start (the tester's probe), the wake word in one of the first 4 buffers;
// and the reads come 100 ms late from the second buffer for 400 buffers, the
// period that completes buffer 0, 1, 2 or 4 counted 200 ms late, the wake
// word in one of the 12 buffers from it on or around the catch-up. A late
// count among the first rises since the start that moved the time at once,
// as a late start would, timed buffer 0 late by up to the lateness, and the
// buffer after it, at its read, overlapped it by as much: on 250 ms periods
// the replay lost up to 190 ms of a wake word there.
func TestTheVoiceHearsFromTheWakeWordAfterACountLateAtTheStart(t *testing.T) {
	const (
		backlog = 400
		bound   = 11 * time.Millisecond
	)
	intos := []time.Duration{20 * time.Millisecond, 60 * time.Millisecond, 125 * time.Millisecond, 180 * time.Millisecond, 230 * time.Millisecond}
	type run struct {
		name string
		r    catchUp
	}
	countLate := func(r catchUp, buffer int, late time.Duration) catchUp {
		if buffer == 0 {
			r.atStart = func(capture *audiotest.VirtualCapture) { capture.CountLate(4000, late) }
			return r
		}
		hold := r.hold
		r.hold = func(k int, capture *audiotest.VirtualCapture) time.Duration {
			if k == buffer-1 {
				capture.CountLate(capture.Taken()+4000, late)
			}
			if hold == nil {
				return 0
			}
			return hold(k, capture)
		}
		return r
	}
	var runs []run
	for _, late := range []time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond} {
		for _, first := range []time.Duration{0, 100 * time.Millisecond, 200 * time.Millisecond} {
			runs = append(runs, run{fmt.Sprintf("reads that keep up, the first %v after the start, buffer 0 counted %v late, wake words in buffers 0 to 3", first, late),
				countLate(catchUp{buffers: 5, words: wakeWords([]int{0, 1, 2, 3}, intos), first: first, bound: bound, gateFirst: true}, 0, late)})
		}
	}
	for _, buffer := range []int{0, 1, 2, 4} {
		wakes := []int{backlog, backlog + 1}
		for k := buffer + 11; k >= buffer; k-- {
			wakes = append([]int{k}, wakes...)
		}
		runs = append(runs, run{fmt.Sprintf("reads 100ms late for buffers 1 to %d, buffer %d counted 200ms late, wake words in buffers %d to %d, %d and %d", backlog, buffer, buffer, buffer+11, backlog, backlog+1),
			countLate(catchUp{buffers: backlog + 3, words: wakeWords(wakes, intos), bound: bound, gateFirst: true, hold: lateFor(1, 1+backlog, 100*time.Millisecond)}, buffer, 200*time.Millisecond)})
	}
	for _, c := range []struct {
		name string
		step int
		lose time.Duration
	}{{"each frame", 1, 0}, {"100 ms periods", 1600, 0}, {"250 ms periods", 4000, 0}, {"250 ms periods a packet apart", unevenStep, 0}, {"375 ms periods", 6000, 0}} {
		t.Run(c.name, func(t *testing.T) {
			var latest, most time.Duration
			mostAt := ""
			for _, x := range runs {
				r := x.r
				r.step = c.step
				t.Run(x.name, func(t *testing.T) {
					worst, lost := r.run(t, c.lose)
					latest = max(latest, worst)
					if lost > most || mostAt == "" {
						most, mostAt = lost, x.name
					}
				})
			}
			t.Logf("the latest time %v after its capture; at most %v lost (%s)", latest, most, mostAt)
		})
	}
}

// TestTheVoiceHearsFromTheWakeWordAfterStatusReadsStop fails if the Mic
// times a buffer more than a look (10 ms) and 1 ms from its capture, or the
// voice's replay holds audio from before a wake word, or loses any of the
// audio from it on, with the wake word 230, 170 or 60 ms into the last buffer
// of a backlog or 20 ms into the buffer after it, when another program reads
// the stream's status every 10 or 100 ms from the start until buffer 20's
// capture (or never: the control) and the Mic's reads come 100 or 200 ms late
// for buffers 20 to 59; on 250 ms periods, the gate written first. Each status
// read shows part of a period, so the longest single step seen between close
// looks is a part; when the reads stop as the Mic falls behind, it sees no
// whole period rise between two close looks until it catches up, and the
// bounds from that part timed each buffer in the backlog late by up to the
// reads' lateness, and the buffer after it, at its read, overlapped it: in the
// reviewer's rows (a 400-buffer backlog), up to 190 ms lost.
func TestTheVoiceHearsFromTheWakeWordAfterStatusReadsStop(t *testing.T) {
	const from, to = 20, 60
	words := []wakeWord{{to - 1, 230 * time.Millisecond}, {to - 1, 170 * time.Millisecond}, {to - 1, 60 * time.Millisecond}, {to, 20 * time.Millisecond}}
	for _, every := range []time.Duration{0, 10 * time.Millisecond, 100 * time.Millisecond} {
		for _, late := range []time.Duration{200 * time.Millisecond, 100 * time.Millisecond} {
			t.Run(fmt.Sprintf("status reads every %v to buffer %d, reads %v late for buffers %d to %d", every, from, late, from, to-1), func(t *testing.T) {
				(&catchUp{step: 4000, buffers: to + 3, words: words, bound: 11 * time.Millisecond, gateFirst: true, hold: lateFor(from, to, late), status: every, statusTo: from}).run(t, 0)
			})
		}
	}
}

// virtualPCM is a capture PCM on a VirtualCapture's clock, as the loopback's
// ALSA PCM: its capture starts at its first Read, which waits until the PCM
// holds the frames it reads; it ends, with errCaptureDone, after frames
// frames. With queue set, it holds at most queue frames: past that it
// overruns, its looks fail until a Read recovers, and the Read drops what it
// held, as gw_read does, and says so (Restarted); overruns counts those.
// With overrunAt set, the first look that succeeds once the PCM gave
// overrunAt frames returns, and then the PCM overruns before the next read,
// as when the reader is held up between its look and its read.
type virtualPCM struct {
	*audiotest.VirtualCapture
	frames, queue, overruns int
	overrunAt               int
	started, restarted      bool
}

func (p *virtualPCM) overran() bool { return p.queue > 0 && p.Counted()-p.Taken() > p.queue }

func (p *virtualPCM) Read(pcm []int16) (int, error) {
	if !p.started {
		p.started = true
		_ = p.Start()
	}
	p.restarted = p.overran()
	if p.restarted {
		p.Overrun()
		p.overruns++
	}
	if p.Taken() >= p.frames {
		return 0, errCaptureDone
	}
	pcm = pcm[:min(len(pcm), p.frames-p.Taken())]
	for p.Counted()-p.Taken() < len(pcm) {
		p.Advance(time.Millisecond)
	}
	p.ReadInto(pcm)
	return len(pcm), nil
}

func (p *virtualPCM) Available() (int, error) {
	if !p.started {
		return 0, nil
	}
	if p.overran() {
		return 0, errors.New("broken pipe")
	}
	n := p.Counted() - p.Taken()
	if p.overrunAt > 0 && p.Taken() >= p.overrunAt {
		p.overrunAt = 0
		for !p.overran() {
			p.Advance(time.Millisecond)
		}
	}
	return n, nil
}

func (p *virtualPCM) Restarted() bool { return p.restarted }

func (p *virtualPCM) Close() error { return nil }

// TestTheReplayHearsFromTheWakeWordAfterALoopbackHold fails if, after a
// write held the voice replay's loopback capture up for 450 or 700 ms, the
// replay holds audio from before a wake word 187.5 ms into a buffer read
// after the hold, or loses any of the audio from it on. The audio runs from
// the real loopback capture, on a PCM that counts in 20 ms steps, through the
// capture gate, live transcription's sender and client, and the voice's tap.
// Timed by their reads, the buffers the PCM held during the hold, read back
// to back after it, overlapped, and the replay lost about 200 ms.
func TestTheReplayHearsFromTheWakeWordAfterALoopbackHold(t *testing.T) {
	const (
		frames  = 4000
		buffers = 8 // the tap keeps the last 2 s
		into    = 3000 * time.Second / 16000
	)
	for _, c := range []struct {
		hold time.Duration
		wake int
	}{{0, 5}, {450 * time.Millisecond, 4}, {700 * time.Millisecond, 5}} {
		t.Run(fmt.Sprintf("a %v hold of buffer 3", c.hold), func(t *testing.T) {
			virtual := audiotest.NewVirtualCapture(time.Now().Add(-time.Hour), 16000, 320)
			virtual.Value = bufferValue(frames)
			pcm := &virtualPCM{VirtualCapture: virtual, frames: buffers * frames}
			mic := &loopbackMic{device: "loopback", rate: 16000, frames: frames, lock: make(chan struct{}, 1),
				open: func(string, int) (capturePCM, error) { return pcm, nil }, now: virtual.Now, capture: audio.NewCaptureClock(16000)}
			if err := mic.Open(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = mic.Close() }()
			chain := newReplayChain(t, virtual, buffers, frames)
			held := &heldTimedWriter{dst: chain.writer, capture: virtual, hold: func(k int) time.Duration {
				if k == 3 {
					return c.hold
				}
				return 0
			}}
			if err := mic.Stream(held); !errors.Is(err, errCaptureDone) {
				t.Fatalf("Stream: %v, want %v", err, errCaptureDone)
			}
			chain.checkMarks(held.stamps, held.reads, frames, 0, buffers, buffers, 11*time.Millisecond, 11*time.Millisecond)
			chain.heard(c.wake, 0, frames, into, 0)
		})
	}
}

// TestTheReplayTimesTheBuffersAfterALoopbackOverrun fails if, after the
// voice replay's loopback capture overran the 400 ms its PCM holds, a
// buffer's mark is more than a look (10 ms) and 1 ms from its capture, or
// the replay holds audio from before a wake word 187.5 ms into buffer 4,
// after the overrun, or loses any of the audio from it on; on a PCM that
// counts in 20 ms and in 10 ms steps. The overrun comes from a write that
// held the capture up for 450 ms after buffer 3, which the next look finds,
// or after the look before buffer 4's second read succeeded, which the read
// alone finds. The
// PCM's read recovers from the overrun and drops what it held, so the
// capture starts again; taken as a silent gap, the times stayed 16 to 20 ms
// early for about 2 s, as the looks one blocking read apart bound the
// capture only to that read. Found by the read alone and not started again,
// the times stayed early by what the PCM dropped until the looks moved them.
func TestTheReplayTimesTheBuffersAfterALoopbackOverrun(t *testing.T) {
	const (
		frames  = 4000
		buffers = 10 // the tap keeps the last 2 s, from buffer 2 on
		into    = 3000 * time.Second / 16000
	)
	for _, c := range []struct {
		name      string
		step      int
		afterLook bool
	}{{"a 450ms hold", 320, false}, {"a 450ms hold", 160, false}, {"an overrun after a look, before the read", 320, true}, {"an overrun after a look, before the read", 160, true}} {
		step := c.step
		t.Run(fmt.Sprintf("%s, a PCM counting %v at a time", c.name, time.Duration(step)*time.Second/16000), func(t *testing.T) {
			virtual := audiotest.NewVirtualCapture(time.Now().Add(-time.Hour), 16000, step)
			virtual.Value = bufferValue(frames)
			pcm := &virtualPCM{VirtualCapture: virtual, frames: buffers * frames, queue: 6400}
			hold := 450 * time.Millisecond
			if c.afterLook {
				// The look before buffer 4's second read: the reads are
				// ALSACapturePeriod long.
				pcm.overrunAt, hold = 4*frames+1, 0
			}
			mic := &loopbackMic{device: "loopback", rate: 16000, frames: frames, lock: make(chan struct{}, 1),
				open: func(string, int) (capturePCM, error) { return pcm, nil }, now: virtual.Now, capture: audio.NewCaptureClock(16000)}
			if err := mic.Open(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = mic.Close() }()
			chain := newReplayChain(t, virtual, buffers, frames)
			held := &heldTimedWriter{dst: chain.writer, capture: virtual, hold: func(k int) time.Duration {
				if k == 3 {
					return hold
				}
				return 0
			}}
			if err := mic.Stream(held); !errors.Is(err, errCaptureDone) {
				t.Fatalf("Stream: %v, want %v", err, errCaptureDone)
			}
			if pcm.overruns != 1 {
				t.Fatalf("control: the PCM overran %d times, want once", pcm.overruns)
			}
			chain.checkMarks(held.stamps, held.reads, frames, 0, buffers, buffers, 11*time.Millisecond, 11*time.Millisecond)
			chain.heard(4, 0, frames, into, 0)
		})
	}
}
