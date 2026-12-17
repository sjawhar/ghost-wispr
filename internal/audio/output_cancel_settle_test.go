package audio

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/logtest"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
)

// idleHeldStream holds the mixer in its idle close's first query of what the
// device still holds, and then reports nothing held, so the stream closes. It
// counts every query: a mixer that asks before the history has passed asks
// again on each idle frame. Its writes return at once, as a null PCM's.
type idleHeldStream struct {
	*fakeStream
	barrier *probeBarrier
	queries atomic.Int32
}

func (*idleHeldStream) Write([]int16) error { return nil }

func (s *idleHeldStream) queuedFrames() int {
	if s.queries.Add(1) == 1 {
		s.barrier.hold()
	}
	return 0
}

// TestACancelledDrainReturnsWhenTheStreamClosesIdle fails if Drain of a
// playback a Cancel ended waits on after the stream closed for being idle:
// the close ends the speech, which settles the Cancel, but woke no Drain,
// which then waited for audio that never came (Sol's review of #153 at
// 4b9830e). The Cancel comes while the mixer is in its idle close, after
// the input ran out of audio and before its speech ended. The Output's clock
// moves 1 ms each time the mixer reads it, not with real time: the idle close
// (IdleClose of 1 ms) asks the device after the history's ten silent frames,
// some twenty reads, while the speech's end hold needs a hundred. However
// long the mixer takes to reach the query, the speech ends only with the
// close. The clock also runs an hour ahead of real time: the mixer's pacer,
// which compares the clock with real time, then takes the stream as keeping
// time itself and never holds a write back (pacer.wrote), so no real delay,
// before the stream opens or while it plays, can pace the mixer behind a
// clock that does not move while it sleeps (Sol's third review of #274).
func TestACancelledDrainReturnsWhenTheStreamClosesIdle(t *testing.T) {
	logged := logtest.Capture(t)
	barrier := newProbeBarrier()
	stream := &idleHeldStream{fakeStream: newFakeStream(48000), barrier: barrier}
	closed := make(chan struct{})
	base := monoclock.Now()
	base.Wall, base.Mono = base.Wall.Add(time.Hour), base.Mono+int64(time.Hour)
	var reads atomic.Int64
	out := NewOutput(OutputConfig{
		IdleClose: time.Millisecond,
		Open:      func(string) (PlaybackStream, int, error) { return stream, 48000, nil },
		Closing:   func(closeStream func() error) { _ = closeStream(); close(closed) },
		Stamp: func() monoclock.Stamp {
			k := reads.Add(1)
			return monoclock.Stamp{Wall: base.Wall.Add(time.Duration(k) * time.Millisecond), Mono: base.Mono + k*int64(time.Millisecond)}
		},
	})
	t.Cleanup(func() {
		barrier.unblock()
		_ = out.Close()
	})
	ctx := testContext(t)
	pb := out.Begin(InputVoice, nil)
	if err := pb.WriteAll(ctx, constant(48000, 20*time.Millisecond, 1000), mono48k); err != nil {
		t.Fatal(err)
	}
	probeWait(t, barrier.entered, "the idle close's query of the device")
	out.Cancel(InputVoice)
	out.mu.Lock()
	settling := pb.gen.settling
	out.mu.Unlock()
	if !settling {
		t.Fatal("fixture: the Cancel did not wait for the speech it ended")
	}
	done := make(chan error, 1)
	go func() { done <- pb.Drain(ctx) }()
	waitFor(t, "Drain to return or wait", func() bool {
		out.mu.Lock()
		defer out.mu.Unlock()
		return len(done) > 0 || len(out.waiting) > 0
	})
	barrier.unblock()
	probeWait(t, closed, "the stream to close")
	select {
	case err := <-done:
		if !errors.Is(err, ErrCancelled) {
			t.Fatalf("Drain: %v, want ErrCancelled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Drain still waits after the idle close ended the cancelled speech")
	}
	if n := stream.queries.Load(); n != 1 {
		t.Errorf("the idle close asked the device what it holds %d times, want once, after the history passed", n)
	}
	for _, record := range logged.At(slog.LevelError) {
		t.Errorf("the mixer failed instead of closing idle: %s %v", record.Message, record.Attrs)
	}
}

// TestADrainOfAnEarlierCancelDoesNotWaitForALaterOne fails if Drain of a
// playback whose Cancel the mixer has taken in waits for a later Cancel of
// the same input, of a playback begun before the mixer took the first one
// in: it waited on the input's mark, not its own Cancel's (Sol's review of
// #153 at 4b9830e: context deadline exceeded). The control drains the first
// playback once its Cancel is taken in.
func TestADrainOfAnEarlierCancelDoesNotWaitForALaterOne(t *testing.T) {
	stream := &probeStream{fakeStream: newFakeStream(48000)}
	out, start, events := probeOutput(t, stream)
	first, second := newProbeBarrier(), newProbeBarrier()
	t.Cleanup(first.unblock)
	t.Cleanup(second.unblock)
	stream.before = func(n int, _ []int16) {
		switch n {
		case 2:
			first.hold()
		case 3:
			second.hold()
		}
	}
	ctx := testContext(t)
	a := out.Begin(InputVoice, nil)
	if err := a.WriteAll(ctx, constant(48000, 40*time.Millisecond, 1000), mono48k); err != nil {
		t.Fatal(err)
	}
	start()
	probeWait(t, first.entered, "the first playback's second write")
	probeVoiceEvent(t, events, true)
	out.Cancel(InputVoice)
	b := out.Begin(InputVoice, nil) // before the mixer takes the first Cancel in
	if err := b.WriteAll(ctx, constant(48000, 40*time.Millisecond, 1000), mono48k); err != nil {
		t.Fatal(err)
	}
	first.unblock()
	probeVoiceEvent(t, events, false) // the first Cancel taken in
	probeWait(t, second.entered, "the second playback's first write")
	if err := a.Drain(ctx); !errors.Is(err, ErrCancelled) {
		t.Fatalf("control: the first playback's Drain: %v, want ErrCancelled", err)
	}
	out.Cancel(InputVoice)
	bounded, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	err := a.Drain(bounded)
	second.unblock()
	if bErr := b.Drain(ctx); !errors.Is(bErr, ErrCancelled) {
		t.Fatalf("the second playback's Drain: %v, want ErrCancelled", bErr)
	}
	if !errors.Is(err, ErrCancelled) {
		t.Fatalf("the first playback's Drain waited for the later Cancel: %v", err)
	}
}

// TestALaterCancelsDrainDoesNotWaitForAnEarlierSpeech fails if Drain of a
// playback begun after a Cancel the mixer has not yet taken in, and then
// cancelled, waits for that earlier speech's take-back: its playback played
// none of it, and its Drain waited until the held write returned (Sol's
// review of #153 at 80418b0: context deadline exceeded). The new playback
// is empty, or holds 20 ms the held mixer cannot play. The control has no
// earlier speech.
func TestALaterCancelsDrainDoesNotWaitForAnEarlierSpeech(t *testing.T) {
	for _, tc := range []struct {
		earlier bool
		queued  time.Duration
	}{{false, 0}, {true, 0}, {true, 20 * time.Millisecond}} {
		t.Run(fmt.Sprintf("an earlier speech %v, %v queued", tc.earlier, tc.queued), func(t *testing.T) {
			stream := &probeStream{fakeStream: newFakeStream(48000)}
			out, start, _ := probeOutput(t, stream)
			held := newProbeBarrier()
			t.Cleanup(held.unblock)
			if tc.earlier {
				stream.before = func(n int, _ []int16) {
					if n == 2 {
						held.hold()
					}
				}
				a := out.Begin(InputVoice, nil)
				if err := a.WriteAll(testContext(t), constant(48000, 40*time.Millisecond, 1000), mono48k); err != nil {
					t.Fatal(err)
				}
				start()
				probeWait(t, held.entered, "the earlier speech's second write")
				out.Cancel(InputVoice)
			}
			b := out.Begin(InputVoice, nil)
			if tc.queued > 0 {
				if err := b.WriteAll(testContext(t), constant(48000, tc.queued, 1000), mono48k); err != nil {
					t.Fatal(err)
				}
			}
			out.Cancel(InputVoice)
			ctx, stop := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer stop()
			err := b.Drain(ctx)
			if got := b.Played(); got != 0 {
				t.Fatalf("the later playback played %v, want none", got)
			}
			held.unblock()
			if !errors.Is(err, ErrCancelled) {
				t.Fatalf("the later playback's Drain: %v, want ErrCancelled at once", err)
			}
		})
	}
}

// TestAPlaybackThatDidNotPlayDoesNotWaitForTheTakeBack fails if Drain of a
// playback begun before a Cancel, but whose audio the mixer never took, waits
// for the take-back of the playback that played before it in the same
// generation (Sol's review of #153 at 5606321: context deadline exceeded),
// or if that playback's own Drain does not wait. The later playback is
// empty, or holds 20 ms queued behind the first that the held mixer cannot
// reach.
func TestAPlaybackThatDidNotPlayDoesNotWaitForTheTakeBack(t *testing.T) {
	for _, queued := range []time.Duration{0, 20 * time.Millisecond} {
		t.Run(fmt.Sprintf("%v queued", queued), func(t *testing.T) {
			stream := &probeStream{fakeStream: newFakeStream(48000)}
			out, start, _ := probeOutput(t, stream)
			held := newProbeBarrier()
			t.Cleanup(held.unblock)
			stream.before = func(n int, _ []int16) {
				if n == 2 {
					held.hold()
				}
			}
			a := out.Begin(InputVoice, nil)
			if err := a.WriteAll(testContext(t), constant(48000, 40*time.Millisecond, 1000), mono48k); err != nil {
				t.Fatal(err)
			}
			start()
			probeWait(t, held.entered, "the first playback's second write")
			b := out.Begin(InputVoice, nil)
			if queued > 0 {
				if err := b.WriteAll(testContext(t), constant(48000, queued, 1000), mono48k); err != nil {
					t.Fatal(err)
				}
			}
			out.Cancel(InputVoice)
			ctx, stop := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer stop()
			bErr := b.Drain(ctx)
			actx, astop := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer astop()
			aErr := a.Drain(actx)
			held.unblock()
			if !errors.Is(bErr, ErrCancelled) {
				t.Fatalf("the playback that did not play: Drain %v, want ErrCancelled at once", bErr)
			}
			if !errors.Is(aErr, context.DeadlineExceeded) {
				t.Fatalf("control: the playback that played returned %v before its take-back, want it to wait", aErr)
			}
		})
	}
}
