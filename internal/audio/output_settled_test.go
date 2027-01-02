package audio

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"testing"
	"time"
)

type settlementReceipt interface {
	Settled() (int64, bool)
	WaitSettled(context.Context, int64) error
}

func receiptFor(t *testing.T, p *Playback) settlementReceipt {
	t.Helper()
	r, ok := any(p).(settlementReceipt)
	if !ok {
		t.Fatal("Playback does not provide a settled-sample receipt")
	}
	return r
}

func TestNothingSettlesBeforeTheWriteReturns(t *testing.T) {
	stream := newFakeStream(48000)
	stream.block = make(chan struct{})
	out := newTestOutput(t, OutputConfig{}, &fakeOpener{streams: []*fakeStream{stream}})
	p := out.Begin(InputVoice, nil)
	r := receiptFor(t, p)
	if err := p.Write(testContext(t), constant(48000, 20*time.Millisecond, 1000), AudioFormat{SampleRate: 48000, Channels: 1}); err != nil {
		t.Fatal(err)
	}
	stream.waitWriting(t)
	if n, gone := r.Settled(); n != 0 || gone {
		t.Fatalf("before the write returns: settled = %d, gone = %t", n, gone)
	}
	close(stream.block)
	if err := r.WaitSettled(testContext(t), 960); err != nil {
		t.Fatalf("waiting for the returned audio to settle: %v", err)
	}
}

func TestAPlaybackWithNoSamplesSettlesNothing(t *testing.T) {
	stream := newFakeStream(48000)
	out := newTestOutput(t, OutputConfig{}, &fakeOpener{streams: []*fakeStream{stream}})
	r := receiptFor(t, out.Begin(InputVoice, nil))
	if n, gone := r.Settled(); n != 0 || gone {
		t.Fatalf("empty playback: settled = %d, gone = %t", n, gone)
	}
}

func TestWaitSettledEndsWithItsGeneration(t *testing.T) {
	stream := newFakeStream(48000)
	out := newTestOutput(t, OutputConfig{}, &fakeOpener{streams: []*fakeStream{stream}})
	r := receiptFor(t, out.Begin(InputVoice, nil))
	out.Cancel(InputVoice)
	if n, gone := r.Settled(); n != 0 || !gone {
		t.Fatalf("cancelled playback: settled = %d, gone = %t", n, gone)
	}
	if err := r.WaitSettled(testContext(t), 1); !errors.Is(err, ErrCancelled) {
		t.Fatalf("waiting on cancelled playback: %v, want ErrCancelled", err)
	}
}

func TestWaitSettledReturnsContextAndOutputErrors(t *testing.T) {
	t.Run("context", func(t *testing.T) {
		stream := newFakeStream(48000)
		out := newTestOutput(t, OutputConfig{}, &fakeOpener{streams: []*fakeStream{stream}})
		r := receiptFor(t, out.Begin(InputVoice, nil))
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := r.WaitSettled(ctx, 1); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled context returned %v", err)
		}
	})
	t.Run("output", func(t *testing.T) {
		stream := newFakeStream(48000)
		stream.writeErr = errors.New("device failed")
		out := newTestOutput(t, OutputConfig{}, &fakeOpener{streams: []*fakeStream{stream}})
		p := out.Begin(InputVoice, nil)
		r := receiptFor(t, p)
		if err := p.Write(testContext(t), constant(48000, 10*time.Millisecond, 1000), mono48k); err != nil {
			t.Fatal(err)
		}
		if err := r.WaitSettled(testContext(t), 1); !errors.Is(err, ErrOutputClosed) {
			t.Fatalf("failed output returned %v, want ErrOutputClosed", err)
		}
		if n, gone := r.Settled(); n != 0 || !gone {
			t.Fatalf("failed output settled=%d gone=%t", n, gone)
		}
	})
}

func TestCancelWakesEverySettlementWaiter(t *testing.T) {
	stream := newFakeStream(48000)
	out := newTestOutput(t, OutputConfig{}, &fakeOpener{streams: []*fakeStream{stream}})
	r := receiptFor(t, out.Begin(InputVoice, nil))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- r.WaitSettled(ctx, 1) }()
	}
	registered := make(chan bool, 1)
	go func() {
		for ctx.Err() == nil {
			out.mu.Lock()
			ready := len(out.waiting) == 2
			out.mu.Unlock()
			if ready {
				out.Cancel(InputVoice)
				registered <- true
				return
			}
			runtime.Gosched()
		}
		registered <- false
	}()
	if !<-registered {
		t.Fatal("control: both settlement waiters did not register")
	}
	for range 2 {
		if err := <-results; !errors.Is(err, ErrCancelled) {
			t.Errorf("settlement waiter returned %v, want ErrCancelled", err)
		}
	}
}

func TestCancelSettlementWakesEveryDrain(t *testing.T) {
	stream := newFakeStream(48000)
	out := newTestOutput(t, OutputConfig{}, &fakeOpener{streams: []*fakeStream{stream}})
	p := out.Begin(InputVoice, nil)
	out.mu.Lock()
	p.gen.err, p.gen.settling = ErrCancelled, true
	p.seq, p.in.startFrame = 1, 1
	out.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- p.Drain(ctx) }()
	}
	registered := make(chan bool, 1)
	go func() {
		for ctx.Err() == nil {
			out.mu.Lock()
			if len(out.waiting) == 2 {
				p.gen.settling = false
				out.changed()
				out.mu.Unlock()
				registered <- true
				return
			}
			out.mu.Unlock()
			runtime.Gosched()
		}
		registered <- false
	}()
	if !<-registered {
		t.Fatal("control: both drain waiters did not register")
	}
	for range 2 {
		if err := <-results; !errors.Is(err, ErrCancelled) {
			t.Errorf("drain returned %v, want ErrCancelled", err)
		}
	}
}

// stepStream lets the test choose exactly which writes have returned. Its
// device holds the last 100 ms it took unplayed: its Drop gives back 4800
// frames, and its Delay says 100 ms, unless delayErr makes it fail.
type stepStream struct {
	permits  chan struct{}
	returned chan struct{}
	delayErr error
}

func (s *stepStream) Write([]int16) error {
	<-s.permits
	s.returned <- struct{}{}
	return nil
}

func (*stepStream) Drop() (int, error) { return 4800, nil }
func (*stepStream) Close() error       { return nil }
func (s *stepStream) Delay() (time.Duration, error) {
	return 100 * time.Millisecond, s.delayErr
}

// unaccountedStream is a stepStream that gives no account of what it has
// played: it has no Delay.
type unaccountedStream struct{ s *stepStream }

func (u unaccountedStream) Write(frame []int16) error { return u.s.Write(frame) }
func (u unaccountedStream) Drop() (int, error)        { return u.s.Drop() }
func (u unaccountedStream) Close() error              { return u.s.Close() }

func newStepOutput(t *testing.T) (*Output, *stepStream) {
	t.Helper()
	s := &stepStream{permits: make(chan struct{}, 64), returned: make(chan struct{}, 64)}
	return newStepOutputOn(t, s, s), s
}

// newStepOutputOn is an Output on stream, whose writes s's permits step.
func newStepOutputOn(t *testing.T, stream PlaybackStream, s *stepStream) *Output {
	t.Helper()
	out := NewOutput(OutputConfig{Open: func(string) (PlaybackStream, int, error) { return stream, 48000, nil }})
	t.Cleanup(func() {
		close(s.permits)
		_ = out.Close()
	})
	return out
}

func advanceWrites(t *testing.T, s *stepStream, n int) {
	t.Helper()
	for range n {
		s.permits <- struct{}{}
		select {
		case <-s.returned:
		case <-time.After(5 * time.Second):
			t.Fatal("stream did not write")
		}
	}
}

func TestNothingSettlesWhileADropCanTakeItBack(t *testing.T) {
	out, stream := newStepOutput(t)
	p := out.Begin(InputVoice, nil)
	r := receiptFor(t, p)
	if err := p.Write(testContext(t), constant(48000, 10*time.Millisecond, 1000), mono48k); err != nil {
		t.Fatal(err)
	}
	advanceWrites(t, stream, 1)
	waitFor(t, "first write to be recorded", func() bool {
		_, _, ok := p.SampleTaken(0)
		return ok
	})
	if n, gone := r.Settled(); n != 0 || gone {
		t.Fatalf("within drop history: settled = %d, gone = %t", n, gone)
	}
	out.Cancel(InputVoice)
	if n, gone := r.Settled(); n != 0 || !gone {
		t.Fatalf("after cancellation: settled = %d, gone = %t", n, gone)
	}
}

func TestTakeBackIsChargedToItsOwnPlayback(t *testing.T) {
	out, stream := newStepOutput(t)
	first := out.Begin(InputVoice, "first")
	second := out.Begin(InputVoice, "second")
	a, b := receiptFor(t, first), receiptFor(t, second)
	if err := first.Write(testContext(t), constant(48000, 20*time.Millisecond, 1000), mono48k); err != nil {
		t.Fatal(err)
	}
	if err := second.WriteAll(testContext(t), constant(48000, 120*time.Millisecond, 1000), mono48k); err != nil {
		t.Fatal(err)
	}
	advanceWrites(t, stream, 16)
	waitFor(t, "six frames beyond drop history", func() bool {
		n, _ := b.Settled()
		return n >= 1920
	})
	out.Cancel(InputVoice)
	if n, gone := a.Settled(); n != 960 || !gone {
		t.Errorf("first playback: settled = %d, gone = %t; want 960, true", n, gone)
	}
	if n, gone := b.Settled(); n != 1920 || !gone {
		t.Errorf("second playback: settled = %d, gone = %t; want 1920, true", n, gone)
	}
}

// TestACutKeepsWhatHadSettledAndSettlesNoMore fails unless CancelPlaybacks
// (#285) leaves the Settled prefix of a playback it cuts where it was when
// the cut came, and lets it grow no more, while another playback on the same
// input keeps its own: what the cut takes back never left the device, and
// what had passed the history a Drop can return had. first's 20 ms and
// second's 120 ms are queued; after 16 writes, 6 frames lie beyond the 100 ms
// history, first's 960 samples and 1,920 of second's. The cut of second keeps
// those 1,920, ends it, and wakes its settlement waiter with ErrCancelled;
// 12 more writes, the take-back's replay included, settle no more of it.
func TestACutKeepsWhatHadSettledAndSettlesNoMore(t *testing.T) {
	out, stream := newStepOutput(t)
	first := out.Begin(InputVoice, "first")
	second := out.Begin(InputVoice, "second")
	a, b := receiptFor(t, first), receiptFor(t, second)
	if err := first.Write(testContext(t), constant(48000, 20*time.Millisecond, 1000), mono48k); err != nil {
		t.Fatal(err)
	}
	if err := second.WriteAll(testContext(t), constant(48000, 120*time.Millisecond, 1000), mono48k); err != nil {
		t.Fatal(err)
	}
	advanceWrites(t, stream, 16)
	waitFor(t, "six frames beyond drop history", func() bool {
		n, _ := b.Settled()
		return n >= 1920
	})
	if n, gone := b.Settled(); n != 1920 || gone {
		t.Fatalf("control: before the cut, second settled = %d, gone = %t; want 1920, false", n, gone)
	}
	if ended := out.CancelPlaybacks(second); len(ended) != 1 || ended[0] != second {
		t.Fatalf("control: the cut ended %v, want second", ended)
	}
	if n, gone := b.Settled(); n != 1920 || !gone {
		t.Errorf("after the cut: second settled = %d, gone = %t; want 1920, true", n, gone)
	}
	if err := b.WaitSettled(testContext(t), 1921); !errors.Is(err, ErrCancelled) {
		t.Errorf("waiting past the cut playback's prefix: %v, want ErrCancelled", err)
	}
	advanceWrites(t, stream, 12)
	if n, gone := b.Settled(); n != 1920 || !gone {
		t.Errorf("12 writes after the cut: second settled = %d, gone = %t; want 1920, true", n, gone)
	}
	if n, gone := a.Settled(); n != 960 || gone {
		t.Errorf("first playback: settled = %d, gone = %t; want 960, false", n, gone)
	}
}

// TestNothingSettlesWithoutADeviceAccount fails unless a write settles only
// what the device's own account says it played: a stream with no account,
// and one whose account fails, settle nothing while they play, however far
// the stream moves past the history a Drop can return (the coordinator's decision on
// the review of #274 at ab91167f: unknown never counts as played). The
// control is the same stream with an account of 100 ms unplayed, which
// settles the playback's first six frames of 120 ms after 16 writes.
func TestNothingSettlesWithoutADeviceAccount(t *testing.T) {
	for _, tc := range []struct {
		name string
		open func(s *stepStream) PlaybackStream
		want int64
	}{
		{name: "control: an account of 100 ms unplayed", open: func(s *stepStream) PlaybackStream { return s }, want: 2880},
		{name: "no account", open: func(s *stepStream) PlaybackStream { return unaccountedStream{s} }},
		{name: "an account that fails", open: func(s *stepStream) PlaybackStream {
			s.delayErr = errors.New("the device's delay cannot be read")
			return s
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &stepStream{permits: make(chan struct{}, 64), returned: make(chan struct{}, 64)}
			out := newStepOutputOn(t, tc.open(s), s)
			p := out.Begin(InputVoice, nil)
			if err := p.WriteAll(testContext(t), constant(48000, 120*time.Millisecond, 1000), mono48k); err != nil {
				t.Fatal(err)
			}
			advanceWrites(t, s, 16)
			if tc.want > 0 {
				waitFor(t, "the accounted frames to settle", func() bool {
					n, _ := p.Settled()
					return n >= tc.want
				})
			} else {
				// The write's account is read after it returns: let the
				// mixer reach its next write before reading the receipt.
				s.permits <- struct{}{}
				<-s.returned
			}
			if n, gone := p.Settled(); n != tc.want || gone {
				t.Errorf("after 16 writes: settled = %d, gone = %t; want %d, false", n, gone, tc.want)
			}
		})
	}
}

func TestSettledCountsInputSamplesAcrossTheResampler(t *testing.T) {
	stream := newFakeStream(48000)
	out := newTestOutput(t, OutputConfig{}, &fakeOpener{streams: []*fakeStream{stream}})
	p := out.Begin(InputVoice, nil)
	r := receiptFor(t, p)
	if err := p.WriteAll(testContext(t), constant(24000, 100*time.Millisecond, 1000), AudioFormat{SampleRate: 24000, Channels: 1}); err != nil {
		t.Fatal(err)
	}
	if err := r.WaitSettled(testContext(t), 2400); err != nil {
		t.Fatal(err)
	}
	if n, gone := r.Settled(); n != 2400 || gone {
		t.Fatalf("resampled playback: settled = %d, gone = %t; want 2400, false", n, gone)
	}
}

type longBufferedStream struct {
	*fakeStream
	closedSignal chan struct{}
}

func (*longBufferedStream) BufferFrames() int { return 24000 }

func (s *longBufferedStream) Close() error {
	close(s.closedSignal)
	return s.fakeStream.Close()
}

func TestIdleCloseDoesNotSettleAudioInsideLongDeviceHistory(t *testing.T) {
	stream := &longBufferedStream{fakeStream: newFakeStream(48000), closedSignal: make(chan struct{})}
	out := NewOutput(OutputConfig{
		IdleClose: 20 * time.Millisecond,
		Open:      func(string) (PlaybackStream, int, error) { return stream, 48000, nil },
	})
	t.Cleanup(func() { _ = out.Close() })
	p := out.Begin(InputVoice, nil)
	r := receiptFor(t, p)
	if err := p.Write(testContext(t), constant(48000, 10*time.Millisecond, 1000), mono48k); err != nil {
		t.Fatal(err)
	}
	stream.waitWriting(t)
	select {
	case <-stream.closedSignal:
		t.Fatal("stream closed while its history could still contain the audio")
	case <-time.After(200 * time.Millisecond):
	}
	if len(stream.played()) < 2 {
		t.Fatal("control: the stream did not take subsequent silence frames")
	}
	if n, gone := r.Settled(); n != 0 || gone {
		t.Fatalf("inside long device history: settled=%d gone=%t", n, gone)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := r.WaitSettled(ctx, 480); err != nil {
		t.Fatalf("audio never settled after the history passed: %v", err)
	}
}

// fullMarks is a playback whose ring of marks is full of frames 1 to
// sampleMarks, one sample each, none of them settled yet.
func fullMarks() *Playback {
	marks := make([]sampleMark, sampleMarks)
	for i := range marks {
		marks[i] = sampleMark{frame: uint64(i + 1), end: int64(i + 1)}
	}
	return &Playback{out: &Output{}, gen: &playGen{}, marks: marks, markN: len(marks), taken: int64(len(marks))}
}

// The mixer calls mark under the Output's lock: a ring full of unsettled
// marks must take the next one without allocating. The control fills a ring
// whose oldest mark has settled.
func TestMarkHistoryOverflowDoesNotAllocate(t *testing.T) {
	for _, settled := range []bool{true, false} {
		name := "history_has_passed"
		if !settled {
			name = "history_still_retained"
		}
		t.Run(name, func(t *testing.T) {
			p := fullMarks()
			original := p.marks
			if settled {
				p.out.safeFrame = sampleMarks + 1
			}
			allocs := testing.AllocsPerRun(1, func() {
				p.marks, p.markHead, p.markN, p.taken, p.markFloor = original, 0, len(original), int64(len(original)), 0
				for i := range p.marks {
					p.marks[i] = sampleMark{frame: uint64(i + 1), end: int64(i + 1)}
				}
				p.mark(sampleMarks + 1)
			})
			if allocs != 0 || len(p.marks) != sampleMarks {
				t.Fatalf("mark allocated %v times; ring %d marks", allocs, len(p.marks))
			}
		})
	}
}

// TestSampleTakenTimesNoSampleOlderThanItsMarks fails if SampleTaken gives a
// time for a sample whose frame has left the playback's ring of marks (the
// review of #274 at 5334ea3c, ported). One playback is written and mixed for
// 2,048 frames of 480 samples, each write followed by its account: one that
// says all played, the control, or none, as from PortAudio's stream. Its ring
// holds the last 1,024 frames, so sample 0, in frame 1, is untimed either
// way. With no account, nothing settles and the settled floor stays at 0, as
// it must (markFloor); before ringFloor, SampleTaken read that floor and gave
// sample 0 frame 1,025's time.
func TestSampleTakenTimesNoSampleOlderThanItsMarks(t *testing.T) {
	for _, accounted := range []bool{true, false} {
		t.Run(fmt.Sprintf("accounted %v", accounted), func(t *testing.T) {
			o := &Output{inputs: map[string]*outputInput{}, wake: make(chan struct{}, 1), eventWake: make(chan struct{}, 1)}
			p := o.Begin(InputVoice, "answer")
			o.startStream(4800, 480)
			frame, sum := make([]int16, 480), make([]float32, 480)
			pcm := holdsTone(480, 1700)
			for range 2048 {
				if err := p.Write(context.Background(), pcm, mono48k); err != nil {
					t.Fatal(err)
				}
				o.mu.Lock()
				o.mixFrame(frame, sum, 48000, 4800, time.Now())
				seq := o.mixed
				o.mu.Unlock()
				o.wrote(seq, time.Now(), 0)
				var a deviceAccount
				if accounted {
					a = deviceAccount{read: true, ok: true}
				}
				o.settlePlayed(seq, a)
			}
			_, _, ok := p.SampleTaken(0)
			last, _, lastOK := p.SampleTaken(p.taken - 1)
			settled, _ := p.Settled()
			o.mu.Lock()
			oldest := p.marks[p.markHead].frame
			o.mu.Unlock()
			t.Logf("oldest mark frame %d, settled %d, SampleTaken(0) ok %v", oldest, settled, ok)
			if ok {
				t.Error("SampleTaken(0) gave a time, though frame 1 left the ring")
			}
			if !lastOK || last.IsZero() {
				t.Error("control: SampleTaken gave no time for the last sample")
			}
			if want := map[bool]int64{true: (2048 - 10) * 480, false: 0}[accounted]; settled != want {
				t.Errorf("settled %d, want %d", settled, want)
			}
		})
	}
}

// An overflowing ring may make its oldest samples settle later, never
// sooner: the settled prefix never passes a sample whose frame the stream can
// still take back, and it reaches every sample once all have passed.
func TestMarkHistoryOverflowSettlesConservatively(t *testing.T) {
	p := fullMarks()
	for frame := uint64(sampleMarks + 1); frame <= sampleMarks+5; frame++ {
		p.mark(frame) // one sample per frame
	}
	for safe := uint64(0); safe <= sampleMarks+5; safe++ {
		p.out.safeFrame = safe
		if got := p.settledLocked(); got > int64(safe) {
			t.Fatalf("safe frame %d: settled %d samples, more than the %d its frames hold", safe, got, safe)
		}
	}
	if got := p.settledLocked(); got != sampleMarks+5 {
		t.Fatalf("all frames passed: settled %d, want %d", got, sampleMarks+5)
	}
}

type veryLongBufferedStream struct{ *fakeStream }

// A history of 2*245760+480 samples at 48 kHz is 1025 frames, more than
// sampleMarks.
func (*veryLongBufferedStream) BufferFrames() int { return 245760 }

// Begin and the stream's start reserve the marks the stream's history needs,
// outside the mixer: a playback begun before the stream opened, one that
// writes later, and one begun after.
func TestPlaybacksReserveMarksForTheStreamsHistory(t *testing.T) {
	stream := &veryLongBufferedStream{newFakeStream(48000)}
	out := NewOutput(OutputConfig{Open: func(string) (PlaybackStream, int, error) { return stream, 48000, nil }})
	t.Cleanup(func() { _ = out.Close() })
	early := out.Begin(InputVoice, nil)
	if err := early.Write(testContext(t), constant(48000, 10*time.Millisecond, 1000), mono48k); err != nil {
		t.Fatal(err)
	}
	stream.waitWriting(t)
	late := out.Begin(InputChime, nil)
	out.mu.Lock()
	history := out.historyFrames
	sizes := []int{len(early.marks), len(late.marks)}
	out.mu.Unlock()
	if history <= sampleMarks {
		t.Fatalf("control: history %d frames fits the default ring", history)
	}
	for i, size := range sizes {
		if uint64(size) < history+markHeadroom {
			t.Errorf("playback %d holds %d marks for a history of %d frames", i, size, history)
		}
	}
}
