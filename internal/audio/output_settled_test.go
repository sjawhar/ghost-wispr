package audio

import (
	"context"
	"errors"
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

// stepStream lets the test choose exactly which writes have returned.
type stepStream struct {
	permits  chan struct{}
	returned chan struct{}
}

func (s *stepStream) Write([]int16) error {
	<-s.permits
	s.returned <- struct{}{}
	return nil
}

func (*stepStream) Drop() (int, error) { return 4800, nil }
func (*stepStream) Close() error       { return nil }

func newStepOutput(t *testing.T) (*Output, *stepStream) {
	t.Helper()
	s := &stepStream{permits: make(chan struct{}, 64), returned: make(chan struct{}, 64)}
	out := NewOutput(OutputConfig{Open: func(string) (PlaybackStream, int, error) { return s, 48000, nil }})
	t.Cleanup(func() {
		close(s.permits)
		_ = out.Close()
	})
	return out, s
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
